package commands

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/faizur/mybot/internal/music"
	"github.com/faizur/mybot/internal/quiz"
)

const (
	quizSetupTimeout = 10 * time.Minute
	quizMinClip      = 1
	quizMaxClip      = 10
	// quizHintExtraSec is how much longer the "replay" hint plays.
	quizHintExtraSec = 3
)

// quizSettings are chosen on the setup panel.
type quizSettings struct {
	ClipSec  int  // 1–10; sets difficulty
	Typed    bool // typed answers instead of 4 buttons
	Everyone bool // everyone can score (speed-based) instead of first correct wins
	Rounds   int
	RoundSec int
	Hints    bool
}

func defaultQuizSettings() quizSettings {
	return quizSettings{ClipSec: 7, Rounds: 10, RoundSec: 30, Hints: true}
}

func (q quizSettings) difficulty() int { return quiz.DifficultyForClip(q.ClipSec) }

// quizTemplate remembers a finished game's setup for "Play again".
type quizTemplate struct {
	genre    string
	playlist string
	settings quizSettings
}

const (
	quizPhaseSetup = iota
	quizPhaseLoading
	quizPhaseRunning
	quizPhaseDone
)

// quizSession is one /songquiz game in one guild.
type quizSession struct {
	id         string
	guildID    string
	channelID  string
	voiceID    string
	hostID     string
	hostName   string
	genre      string
	playlist   string
	panelMsgID string

	mu       sync.Mutex
	settings quizSettings
	phase    int
	players  map[string]*gamePlayer
	round    *quizRound
	played   int
	clipURLs []string

	endCh    chan struct{}
	endOnce  sync.Once
	stopName string
	skipCh   chan struct{}
}

func (q *quizSession) stop(by string) {
	q.endOnce.Do(func() {
		q.mu.Lock()
		q.stopName = by
		q.mu.Unlock()
		close(q.endCh)
	})
}

func (q *quizSession) sourceLabel() string {
	if q.playlist != "" {
		return "🎵 From your playlist"
	}
	return "🎵 Genre: **" + escapeName(q.genre) + "**"
}

func songQuizCommand(hub *GameHub) Command {
	return Command{
		Definition: &discordgo.ApplicationCommand{
			Name:        "songquiz",
			Description: "Guess the song from a short clip in voice — set it up, then everyone plays.",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "genre",
					Description: "e.g. bollywood 2000s, kpop, 90s rock, taylor swift (default: popular hits)",
				},
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "playlist",
					Description: "Or a YouTube or Spotify playlist/album link to quiz from",
				},
			},
		},
		Handler: hub.songQuizHandler,
	}
}

func (h *GameHub) songQuizHandler(_ context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
	tmpl := quizTemplate{
		genre:    strings.TrimSpace(optionString(i, "genre")),
		playlist: strings.TrimSpace(optionString(i, "playlist")),
		settings: defaultQuizSettings(),
	}
	return h.openQuizSetup(s, i, tmpl)
}

// openQuizSetup validates and posts a setup panel (from /songquiz or Play again).
func (h *GameHub) openQuizSetup(s *discordgo.Session, i *discordgo.InteractionCreate, tmpl quizTemplate) error {
	if i.GuildID == "" || h.svc == nil {
		return respondEphemeral(s, i, "The song quiz runs in servers with music enabled.")
	}
	voiceID := music.MemberVoiceChannel(s, i)
	if voiceID == "" {
		return respondEphemeral(s, i, "Join a voice channel first — the clips play there.")
	}
	if tmpl.playlist != "" {
		lower := strings.ToLower(tmpl.playlist)
		switch {
		case music.IsSpotifyList(tmpl.playlist):
		case strings.Contains(lower, "spotify.com"):
			return respondEphemeral(s, i, "That Spotify link isn't a playlist or album — paste a playlist or album link.")
		case !strings.Contains(lower, "list="):
			return respondEphemeral(s, i, "That doesn't look like a YouTube or Spotify playlist link.")
		}
	}
	if tmpl.genre == "" && tmpl.playlist == "" {
		tmpl.genre = "popular hits everyone knows"
	}
	if h.svc.HasActivePlayback(i.GuildID) {
		return respondEphemeral(s, i, "Music is playing — the quiz needs the voice player. Wait for the queue to finish or use `/clear` first.")
	}

	q := &quizSession{
		id:        randomSuggestID(4),
		guildID:   i.GuildID,
		channelID: i.ChannelID,
		voiceID:   voiceID,
		hostID:    requesterID(i),
		hostName:  interactionDisplayName(i),
		genre:     tmpl.genre,
		playlist:  tmpl.playlist,
		settings:  tmpl.settings,
		phase:     quizPhaseSetup,
		players:   make(map[string]*gamePlayer),
		endCh:     make(chan struct{}),
		skipCh:    make(chan struct{}, 1),
	}

	h.quizMu.Lock()
	if _, busy := h.quizByGuild[i.GuildID]; busy {
		h.quizMu.Unlock()
		return respondEphemeral(s, i, "A song quiz is already running (or being set up) in this server.")
	}
	h.quizByID[q.id] = q
	h.quizByGuild[i.GuildID] = q
	h.quizMu.Unlock()

	err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Embeds:     []*discordgo.MessageEmbed{quizSetupEmbed(q)},
			Components: quizSetupComponents(q),
		},
	})
	if err != nil {
		h.dropQuiz(q)
		return err
	}
	if msg, err := s.InteractionResponse(i.Interaction); err == nil {
		q.mu.Lock()
		q.panelMsgID = msg.ID
		q.mu.Unlock()
	}

	time.AfterFunc(quizSetupTimeout, func() {
		q.mu.Lock()
		stale := q.phase == quizPhaseSetup
		if stale {
			q.phase = quizPhaseDone
		}
		msgID := q.panelMsgID
		q.mu.Unlock()
		if !stale {
			return
		}
		h.dropQuiz(q)
		editChannelMessage(s, q.channelID, msgID, statusEmbed("Song quiz", "Setup expired — run `/songquiz` again.", colorIdle), nil)
	})
	return nil
}

func (h *GameHub) dropQuiz(q *quizSession) {
	h.quizMu.Lock()
	delete(h.quizByID, q.id)
	if h.quizByGuild[q.guildID] == q {
		delete(h.quizByGuild, q.guildID)
	}
	h.quizMu.Unlock()
}

func quizDifficultyBlurb(d int) string {
	switch d {
	case quiz.Easy:
		return "big hits"
	case quiz.Medium:
		return "well-known songs"
	case quiz.Hard:
		return "deeper picks, random part of the song"
	default:
		return "deep cuts, random part of the song"
	}
}

func quizSetupEmbed(q *quizSession) *discordgo.MessageEmbed {
	q.mu.Lock()
	st := q.settings
	q.mu.Unlock()
	d := st.difficulty()

	answers := "MCQ — tap one of 4 options"
	if st.Typed {
		answers = "Typed — type the song title"
	}
	scoring := "First correct wins the round"
	if st.Everyone {
		scoring = "Everyone can score — faster = more points"
	}
	hints := "Off"
	if st.Hints {
		if st.Typed {
			hints = "On — replay +3s → artist → letters (each lowers max points)"
		} else {
			hints = "On — replay +3s → 50/50 (each lowers max points)"
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", q.sourceLabel())
	fmt.Fprintf(&b, "🎚️ **Clip:** %ds → **%s** (%s · ×%s points)\n", st.ClipSec, quiz.DifficultyName(d), quizDifficultyBlurb(d), strconv.FormatFloat(quiz.DifficultyMultiplier(d), 'f', -1, 64))
	fmt.Fprintf(&b, "✍️ **Answers:** %s\n", answers)
	fmt.Fprintf(&b, "🏁 **Scoring:** %s\n", scoring)
	fmt.Fprintf(&b, "🔢 **Rounds:** %d · ⏱️ **Answer time:** %ds\n", st.Rounds, st.RoundSec)
	fmt.Fprintf(&b, "💡 **Hints:** %s\n", hints)
	b.WriteString("\nPick settings below, then press **Start**.")

	return withSiteFooter(&discordgo.MessageEmbed{
		Color:       colorQueued,
		Author:      &discordgo.MessageEmbedAuthor{Name: "SONG QUIZ · SETUP"},
		Description: b.String(),
	}, "Host: "+q.hostName+" · only the host can change settings")
}

func quizSetupComponents(q *quizSession) []discordgo.MessageComponent {
	q.mu.Lock()
	st := q.settings
	q.mu.Unlock()

	clipOpts := make([]discordgo.SelectMenuOption, 0, quizMaxClip)
	for sec := quizMinClip; sec <= quizMaxClip; sec++ {
		clipOpts = append(clipOpts, discordgo.SelectMenuOption{
			Label:   fmt.Sprintf("%ds clip — %s", sec, quiz.DifficultyName(quiz.DifficultyForClip(sec))),
			Value:   strconv.Itoa(sec),
			Default: sec == st.ClipSec,
		})
	}
	answerOpts := []discordgo.SelectMenuOption{
		{Label: "MCQ — 4 options", Value: "mcq", Default: !st.Typed, Description: "Tap the right song title"},
		{Label: "Typed — write the title", Value: "typed", Default: st.Typed, Description: "Spelling is forgiving"},
	}
	var roundOpts []discordgo.SelectMenuOption
	for _, n := range []int{5, 10, 15} {
		roundOpts = append(roundOpts, discordgo.SelectMenuOption{Label: fmt.Sprintf("%d rounds", n), Value: strconv.Itoa(n), Default: n == st.Rounds})
	}
	var timeOpts []discordgo.SelectMenuOption
	for _, n := range []int{20, 30, 45, 60} {
		timeOpts = append(timeOpts, discordgo.SelectMenuOption{Label: fmt.Sprintf("%ds to answer", n), Value: strconv.Itoa(n), Default: n == st.RoundSec})
	}

	scoringLabel := "Scoring: First correct"
	if st.Everyone {
		scoringLabel = "Scoring: Everyone"
	}
	hintsLabel, hintsStyle := "Hints: Off", discordgo.SecondaryButton
	if st.Hints {
		hintsLabel, hintsStyle = "Hints: On", discordgo.PrimaryButton
	}
	sel := func(field string, opts []discordgo.SelectMenuOption) discordgo.ActionsRow {
		return discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.SelectMenu{CustomID: "sq:set:" + q.id + ":" + field, Options: opts},
		}}
	}
	return []discordgo.MessageComponent{
		sel("clip", clipOpts),
		sel("answers", answerOpts),
		sel("rounds", roundOpts),
		sel("time", timeOpts),
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: scoringLabel, Style: discordgo.PrimaryButton, CustomID: "sq:tog:" + q.id + ":scoring"},
			discordgo.Button{Label: hintsLabel, Style: hintsStyle, CustomID: "sq:tog:" + q.id + ":hints"},
			discordgo.Button{Label: "Start", Style: discordgo.SuccessButton, CustomID: "sq:start:" + q.id, Emoji: &discordgo.ComponentEmoji{Name: "▶️"}},
			discordgo.Button{Label: "Cancel", Style: discordgo.DangerButton, CustomID: "sq:cancel:" + q.id},
		}},
	}
}

// handleQuizComponent routes every sq:* button and menu.
func (h *GameHub) handleQuizComponent(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, customID string) error {
	parts := strings.Split(customID, ":")
	if len(parts) < 3 {
		return respondEphemeral(s, i, "Invalid quiz control.")
	}
	if parts[1] == "again" {
		return h.handleQuizAgain(s, i, parts[2])
	}
	h.quizMu.Lock()
	q := h.quizByID[parts[2]]
	h.quizMu.Unlock()
	if q == nil {
		return respondEphemeral(s, i, "That song quiz has ended — start a new `/songquiz`.")
	}

	switch parts[1] {
	case "set", "tog":
		if len(parts) < 4 {
			return respondEphemeral(s, i, "Invalid quiz control.")
		}
		return h.handleQuizSetting(s, i, q, parts[1], parts[3])
	case "start":
		return h.handleQuizStart(s, i, q)
	case "cancel":
		if !canControlGame(i, q.hostID) {
			return respondEphemeral(s, i, "Only the host can cancel.")
		}
		q.mu.Lock()
		if q.phase != quizPhaseSetup {
			q.mu.Unlock()
			return respondEphemeral(s, i, "The game already started — use End game instead.")
		}
		q.phase = quizPhaseDone
		q.mu.Unlock()
		h.dropQuiz(q)
		return respondUpdate(s, i, statusEmbed("Song quiz", "Cancelled by "+escapeName(interactionDisplayName(i))+".", colorIdle), nil)
	case "end":
		if !canControlGame(i, q.hostID) {
			return respondEphemeral(s, i, "Only the host (or a server manager) can end the game.")
		}
		q.stop(interactionDisplayName(i))
		return respondEphemeral(s, i, "Ending the game…")
	case "skip":
		if !canControlGame(i, q.hostID) {
			return respondEphemeral(s, i, "Only the host (or a server manager) can skip a round.")
		}
		select {
		case q.skipCh <- struct{}{}:
		default:
		}
		return respondEphemeral(s, i, "Skipping this round…")
	case "ans":
		return h.handleQuizChoice(s, i, q, parts)
	case "hint":
		return h.handleQuizHint(ctx, s, i, q, parts)
	case "type":
		return h.openQuizAnswerModal(s, i, q, parts)
	default:
		return respondEphemeral(s, i, "Unknown quiz control.")
	}
}

func (h *GameHub) handleQuizSetting(s *discordgo.Session, i *discordgo.InteractionCreate, q *quizSession, kind, field string) error {
	if requesterID(i) != q.hostID {
		return respondEphemeral(s, i, "Only the host ("+escapeName(q.hostName)+") can change settings.")
	}
	q.mu.Lock()
	if q.phase != quizPhaseSetup {
		q.mu.Unlock()
		return respondEphemeral(s, i, "The game already started.")
	}
	value := ""
	if kind == "set" {
		if vals := i.MessageComponentData().Values; len(vals) > 0 {
			value = vals[0]
		}
	}
	n, _ := strconv.Atoi(value)
	switch field {
	case "clip":
		if n >= quizMinClip && n <= quizMaxClip {
			q.settings.ClipSec = n
		}
	case "answers":
		q.settings.Typed = value == "typed"
	case "rounds":
		if n == 5 || n == 10 || n == 15 {
			q.settings.Rounds = n
		}
	case "time":
		if n == 20 || n == 30 || n == 45 || n == 60 {
			q.settings.RoundSec = n
		}
	case "scoring":
		q.settings.Everyone = !q.settings.Everyone
	case "hints":
		q.settings.Hints = !q.settings.Hints
	}
	q.mu.Unlock()
	return respondUpdate(s, i, quizSetupEmbed(q), quizSetupComponents(q))
}

func (h *GameHub) handleQuizStart(s *discordgo.Session, i *discordgo.InteractionCreate, q *quizSession) error {
	if !canControlGame(i, q.hostID) {
		return respondEphemeral(s, i, "Only the host can start the game.")
	}
	voiceID := music.MemberVoiceChannel(s, i)
	if voiceID == "" {
		return respondEphemeral(s, i, "Join a voice channel first — the clips play there.")
	}
	q.mu.Lock()
	if q.phase != quizPhaseSetup {
		q.mu.Unlock()
		return respondEphemeral(s, i, "The game already started.")
	}
	if err := h.svc.BeginExclusive(q.guildID, "songquiz"); err != nil {
		q.mu.Unlock()
		if errors.Is(err, music.ErrMusicPlaying) {
			return respondEphemeral(s, i, "Music is playing — wait for the queue to finish or `/clear` it, then press Start again.")
		}
		return respondEphemeral(s, i, "The voice player is busy with another game.")
	}
	q.phase = quizPhaseLoading
	q.voiceID = voiceID
	q.mu.Unlock()

	h.quizMu.Lock()
	h.quizLast[q.guildID] = quizTemplate{genre: q.genre, playlist: q.playlist, settings: q.settings}
	h.quizMu.Unlock()

	loading := withSiteFooter(&discordgo.MessageEmbed{
		Color:       colorLoading,
		Author:      &discordgo.MessageEmbedAuthor{Name: "SONG QUIZ"},
		Description: q.sourceLabel() + "\n\n🎧 Picking songs and cutting the first clip…",
	}, "Host: "+q.hostName)
	if err := respondUpdate(s, i, loading, quizEndOnlyComponents(q)); err != nil {
		slog.Warn("quiz loading update failed", "error", err)
	}
	go h.runQuiz(s, q)
	return nil
}

func quizEndOnlyComponents(q *quizSession) []discordgo.MessageComponent {
	return []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		discordgo.Button{Label: "End game", Style: discordgo.DangerButton, CustomID: "sq:end:" + q.id},
	}}}
}

func (h *GameHub) handleQuizAgain(s *discordgo.Session, i *discordgo.InteractionCreate, guildID string) error {
	h.quizMu.Lock()
	tmpl, ok := h.quizLast[guildID]
	h.quizMu.Unlock()
	if !ok || guildID != i.GuildID {
		return respondEphemeral(s, i, "Start a new game with `/songquiz`.")
	}
	return h.openQuizSetup(s, i, tmpl)
}

// HandleMessage checks chat messages as typed guesses for a first-correct
// song quiz round. It returns true when the message was a quiz guess.
func (h *GameHub) HandleMessage(s *discordgo.Session, m *discordgo.MessageCreate) bool {
	if h == nil || m.Author == nil || m.Author.Bot || m.GuildID == "" {
		return false
	}
	h.quizMu.Lock()
	q := h.quizByGuild[m.GuildID]
	h.quizMu.Unlock()
	if q == nil || q.channelID != m.ChannelID {
		return false
	}
	guess := strings.TrimSpace(m.Content)
	if guess == "" || len([]rune(guess)) > 120 || strings.HasPrefix(guess, "/") {
		return false
	}

	q.mu.Lock()
	r := q.round
	if r == nil || r.closed || !q.settings.Typed || q.settings.Everyone {
		q.mu.Unlock()
		return false
	}
	if !quiz.Match(guess, r.song.Title) {
		q.mu.Unlock()
		_ = s.MessageReactionAdd(m.ChannelID, m.ID, "❌")
		return true
	}
	name := displayName(m.Member, m.Author)
	pts := q.awardLocked(r, m.Author.ID, name)
	q.mu.Unlock()
	r.finish()

	_ = s.MessageReactionAdd(m.ChannelID, m.ID, "✅")
	_, _ = s.ChannelMessageSendReply(m.ChannelID, fmt.Sprintf("✅ **%s** got it! +%d", escapeName(name), pts), m.Reference())
	return true
}

package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/faizur/mybot/internal/ai"
	"github.com/faizur/mybot/internal/quiz"
)

const (
	triviaAnswerWindow = 20 * time.Second
	triviaBreak        = 5 * time.Second
	triviaMaxQuestions = 15
)

var triviaLetters = []string{"A", "B", "C", "D"}

type triviaQuestion struct {
	Question string
	Choices  []string
	Correct  int
	Explain  string
}

type triviaAnswer struct {
	Choice  int
	Elapsed time.Duration
	Name    string
}

// triviaGame is one /trivia spree in one channel.
type triviaGame struct {
	id         string
	guildID    string
	channelID  string
	hostID     string
	topic      string
	difficulty string
	questions  []triviaQuestion

	mu       sync.Mutex
	current  int // index of the open question, -1 between questions
	opened   time.Time
	answers  map[string]triviaAnswer
	players  map[string]*gamePlayer
	endCh    chan struct{}
	endOnce  sync.Once
	stopped  bool
	stopName string
}

func (g *triviaGame) stop(by string) {
	g.endOnce.Do(func() {
		g.mu.Lock()
		g.stopped = true
		g.stopName = by
		g.mu.Unlock()
		close(g.endCh)
	})
}

func triviaCommand(hub *GameHub) Command {
	minQ := 1.0
	return Command{
		Definition: &discordgo.ApplicationCommand{
			Name:        "trivia",
			Description: "Trivia spree — pick a topic and how many questions; everyone plays.",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "topic",
					Description: "Any topic — e.g. kpop, 90s bollywood, football. Blank = song playing / music",
				},
				{
					Type:        discordgo.ApplicationCommandOptionInteger,
					Name:        "questions",
					Description: "How many questions (default 5)",
					MinValue:    &minQ,
					MaxValue:    triviaMaxQuestions,
				},
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "difficulty",
					Description: "Default medium",
					Choices: []*discordgo.ApplicationCommandOptionChoice{
						{Name: "Easy", Value: "easy"},
						{Name: "Medium", Value: "medium"},
						{Name: "Hard", Value: "hard"},
					},
				},
			},
		},
		Handler: hub.triviaHandler,
	}
}

func (h *GameHub) triviaHandler(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
	if i.GuildID == "" {
		return respondEphemeral(s, i, "Trivia runs in servers.")
	}
	h.triviaMu.Lock()
	_, busy := h.triviaByChannel[i.ChannelID]
	h.triviaMu.Unlock()
	if busy {
		return respondEphemeral(s, i, "A trivia game is already running in this channel.")
	}
	if ok, wait := h.client.Allow(requesterID(i)); !ok {
		return respondEphemeral(s, i, fmt.Sprintf("Easy — try again in %s.", wait))
	}

	count := optionInt(i, "questions")
	if count <= 0 {
		count = 5
	}
	count = min(count, triviaMaxQuestions)
	difficulty := optionString(i, "difficulty")
	if difficulty == "" {
		difficulty = "medium"
	}
	topic := strings.TrimSpace(optionString(i, "topic"))
	if topic == "" && h.svc != nil {
		if snap := h.svc.Snapshot(i.GuildID); snap.Now != nil {
			topic = "the song currently playing: " + snap.Now.Title
			if snap.Now.Artist != "" {
				topic += " by " + snap.Now.Artist
			}
		}
	}
	if topic == "" {
		topic = "popular music"
	}

	if err := deferChannel(s, i); err != nil {
		return err
	}
	_ = editDeferredEmbed(s, i, statusEmbed("Trivia", fmt.Sprintf("🧠 Writing **%d** %s questions about **%s**…", count, difficulty, escapeName(topic)), colorLoading))

	aiCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	questions, err := h.generateTrivia(aiCtx, topic, difficulty, count)
	if err != nil {
		slog.Warn("trivia generation failed", "error", err)
		return editDeferredEmbed(s, i, statusEmbed("Trivia", "Couldn't write questions for that — try again or pick another topic.", colorError))
	}

	game := &triviaGame{
		id:         randomSuggestID(4),
		guildID:    i.GuildID,
		channelID:  i.ChannelID,
		hostID:     requesterID(i),
		topic:      topic,
		difficulty: difficulty,
		questions:  questions,
		current:    -1,
		players:    make(map[string]*gamePlayer),
		endCh:      make(chan struct{}),
	}
	h.triviaMu.Lock()
	if _, busy := h.triviaByChannel[i.ChannelID]; busy {
		h.triviaMu.Unlock()
		return editDeferredEmbed(s, i, statusEmbed("Trivia", "Another trivia game just started here.", colorError))
	}
	h.triviaByID[game.id] = game
	h.triviaByChannel[i.ChannelID] = game
	h.triviaMu.Unlock()

	intro := withSiteFooter(&discordgo.MessageEmbed{
		Color:  colorFunFact,
		Author: &discordgo.MessageEmbedAuthor{Name: "TRIVIA"},
		Title:  truncateRunes(topic, 200),
		Description: fmt.Sprintf("**%d** questions · %s · %ds each\nEveryone gets **one** answer per question — it stays hidden until the reveal. Faster correct answers score more.\n\nFirst question %s",
			len(questions), strings.ToUpper(difficulty[:1])+difficulty[1:], int(triviaAnswerWindow.Seconds()), relativeTime(time.Now().Add(4*time.Second))),
	}, "Hosted by "+interactionDisplayName(i))
	if err := editDeferredAI(s, i, intro, nil); err != nil {
		slog.Warn("trivia intro failed", "error", err)
	}

	go h.runTrivia(s, game)
	return nil
}

func (h *GameHub) generateTrivia(ctx context.Context, topic, difficulty string, count int) ([]triviaQuestion, error) {
	system := `You write trivia for a Discord quiz game. Reply ONLY with JSON, no markdown:
{"questions":[{"question":"...","choices":["...","...","...","..."],"correct":0,"explain":"..."}]}
Rules:
- Write exactly the requested number of questions, each about a different fact.
- Exactly 4 choices; one correct; the 3 wrong ones must be plausible, same type as the answer (no joke options).
- correct is the 0-based index of the right choice.
- Question under 200 characters, each choice under 60 characters, explain is one short sentence.
- Only use facts you are certain of. If the topic is narrow, cover related facts rather than inventing.
- Difficulty easy = widely known facts; medium = fans would know; hard = deep knowledge.`
	user := fmt.Sprintf("Topic: %s\nDifficulty: %s\nNumber of questions: %d", topic, difficulty, count)
	tokens := 1200 + count*250
	var questions []triviaQuestion
	var err error
	for attempt := 0; attempt < 2; attempt++ { // one retry: replies occasionally aren't valid JSON
		var raw string
		raw, err = h.client.ChatJSON(ctx, system, user, tokens, 0.8)
		if err != nil {
			return nil, err
		}
		if questions, err = parseTriviaBatch(raw); err == nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	if len(questions) > count {
		questions = questions[:count]
	}
	return questions, nil
}

// parseTriviaBatch validates and shuffles the model's questions. Choices are
// shuffled here so the right answer isn't always where the model put it.
func parseTriviaBatch(raw string) ([]triviaQuestion, error) {
	body, err := ai.ExtractJSON(raw)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Questions []struct {
			Question string   `json:"question"`
			Choices  []string `json:"choices"`
			Correct  int      `json:"correct"`
			Explain  string   `json:"explain"`
		} `json:"questions"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		return nil, fmt.Errorf("decoding trivia: %w", err)
	}
	seen := make(map[string]bool)
	var out []triviaQuestion
	for _, q := range payload.Questions {
		q.Question = strings.TrimSpace(q.Question)
		if q.Question == "" || len(q.Choices) != 4 || q.Correct < 0 || q.Correct > 3 {
			continue
		}
		key := quiz.Normalize(q.Question)
		if seen[key] {
			continue
		}
		distinct := make(map[string]bool)
		valid := true
		for idx, c := range q.Choices {
			c = strings.TrimSpace(c)
			q.Choices[idx] = c
			n := quiz.Normalize(c)
			if c == "" || distinct[n] {
				valid = false
				break
			}
			distinct[n] = true
		}
		if !valid {
			continue
		}
		seen[key] = true
		answer := q.Choices[q.Correct]
		choices := append([]string(nil), q.Choices...)
		rand.Shuffle(len(choices), func(a, b int) { choices[a], choices[b] = choices[b], choices[a] })
		correct := 0
		for idx, c := range choices {
			if c == answer {
				correct = idx
			}
		}
		out = append(out, triviaQuestion{
			Question: truncateRunes(q.Question, 300),
			Choices:  choices,
			Correct:  correct,
			Explain:  truncateRunes(strings.TrimSpace(q.Explain), 300),
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no usable trivia questions")
	}
	return out, nil
}

func (h *GameHub) runTrivia(s *discordgo.Session, g *triviaGame) {
	defer func() {
		h.triviaMu.Lock()
		delete(h.triviaByID, g.id)
		if h.triviaByChannel[g.channelID] == g {
			delete(h.triviaByChannel, g.channelID)
		}
		h.triviaMu.Unlock()
	}()

	if !sleepOrEnd(4*time.Second, g.endCh) {
		h.finishTrivia(s, g, 0)
		return
	}
	asked := 0
	for idx, q := range g.questions {
		deadline := time.Now().Add(triviaAnswerWindow)
		g.mu.Lock()
		g.current = idx
		g.opened = time.Now()
		g.answers = make(map[string]triviaAnswer)
		g.mu.Unlock()

		msgID, err := sendChannelMessage(s, g.channelID, triviaQuestionEmbed(g, idx, deadline), triviaButtons(g, idx, nil, false))
		if err != nil {
			slog.Warn("posting trivia question failed", "error", err)
			break
		}
		asked++
		ended := !sleepOrEnd(triviaAnswerWindow, g.endCh)

		g.mu.Lock()
		g.current = -1
		answers := g.answers
		g.mu.Unlock()

		counts := make([]int, len(q.Choices))
		var winners []string
		maxPts := triviaBasePoints(g.difficulty)
		for uid, a := range answers {
			counts[a.Choice]++
			if a.Choice != q.Correct {
				continue
			}
			pts := quiz.SpeedPoints(maxPts, a.Elapsed, triviaAnswerWindow, 0.5)
			g.mu.Lock()
			p := g.players[uid]
			if p == nil {
				p = &gamePlayer{ID: uid, Name: a.Name}
				g.players[uid] = p
			}
			p.Points += pts
			p.Correct++
			standingsLine := fmt.Sprintf("**%s** +%d", escapeName(a.Name), pts)
			g.mu.Unlock()
			winners = append(winners, standingsLine)
		}
		g.mu.Lock()
		reveal := triviaRevealEmbed(g, idx, len(answers), winners)
		g.mu.Unlock()
		editChannelMessage(s, g.channelID, msgID, reveal, triviaButtons(g, idx, counts, true))

		if ended {
			break
		}
		if idx < len(g.questions)-1 && !sleepOrEnd(triviaBreak, g.endCh) {
			break
		}
	}
	h.finishTrivia(s, g, asked)
}

func (h *GameHub) finishTrivia(s *discordgo.Session, g *triviaGame, asked int) {
	g.mu.Lock()
	players := g.players
	stopped, stopName := g.stopped, g.stopName
	g.mu.Unlock()

	desc := standingsText(players, 10)
	if stopped && stopName != "" {
		desc = fmt.Sprintf("*Ended early by %s.*\n\n%s", escapeName(stopName), desc)
	}
	embed := withSiteFooter(&discordgo.MessageEmbed{
		Color:       colorNowPlaying,
		Author:      &discordgo.MessageEmbedAuthor{Name: "TRIVIA · FINAL SCORES"},
		Title:       truncateRunes(g.topic, 200),
		Description: desc,
	}, fmt.Sprintf("%d/%d questions · /leaderboard for all-time scores", asked, len(g.questions)))
	if _, err := sendChannelMessage(s, g.channelID, embed, nil); err != nil {
		slog.Warn("posting trivia results failed", "error", err)
	}
	recordStandings(h.book, g.guildID, gameTrivia, players)
}

func triviaBasePoints(difficulty string) int {
	switch difficulty {
	case "easy":
		return 10
	case "hard":
		return 20
	default:
		return 15
	}
}

func triviaQuestionEmbed(g *triviaGame, idx int, deadline time.Time) *discordgo.MessageEmbed {
	q := g.questions[idx]
	var b strings.Builder
	fmt.Fprintf(&b, "**%s**\n\n", q.Question)
	for c, choice := range q.Choices {
		fmt.Fprintf(&b, "**%s** · %s\n", triviaLetters[c], choice)
	}
	fmt.Fprintf(&b, "\n⏱️ Closes %s · one answer each", relativeTime(deadline))
	return withSiteFooter(&discordgo.MessageEmbed{
		Color:       colorFunFact,
		Author:      &discordgo.MessageEmbedAuthor{Name: fmt.Sprintf("TRIVIA · QUESTION %d/%d", idx+1, len(g.questions))},
		Description: b.String(),
	}, truncateRunes(g.topic, 60))
}

func triviaRevealEmbed(g *triviaGame, idx, answered int, winners []string) *discordgo.MessageEmbed {
	q := g.questions[idx]
	var b strings.Builder
	fmt.Fprintf(&b, "**%s**\n\n✅ **%s · %s**\n", q.Question, triviaLetters[q.Correct], q.Choices[q.Correct])
	if q.Explain != "" {
		fmt.Fprintf(&b, "-# %s\n", q.Explain)
	}
	b.WriteString("\n")
	switch {
	case answered == 0:
		b.WriteString("Nobody answered.")
	case len(winners) == 0:
		fmt.Fprintf(&b, "Nobody got it (%d answered).", answered)
	default:
		fmt.Fprintf(&b, "Got it: %s", strings.Join(winners, " · "))
	}
	return withSiteFooter(&discordgo.MessageEmbed{
		Color:       colorNowPlaying,
		Author:      &discordgo.MessageEmbedAuthor{Name: fmt.Sprintf("TRIVIA · QUESTION %d/%d · ANSWER", idx+1, len(g.questions))},
		Description: b.String(),
		Fields: []*discordgo.MessageEmbedField{
			{Name: "Standings", Value: standingsText(g.players, 5)},
		},
	}, truncateRunes(g.topic, 60))
}

// triviaButtons renders the answer buttons; after the reveal they are disabled,
// the correct one turns green and each shows how many picked it.
func triviaButtons(g *triviaGame, idx int, counts []int, revealed bool) []discordgo.MessageComponent {
	q := g.questions[idx]
	var answerRow []discordgo.MessageComponent
	for c := range q.Choices {
		label := triviaLetters[c]
		style := discordgo.PrimaryButton
		if revealed {
			label = fmt.Sprintf("%s · %d", triviaLetters[c], counts[c])
			style = discordgo.SecondaryButton
			if c == q.Correct {
				style = discordgo.SuccessButton
			}
		}
		answerRow = append(answerRow, discordgo.Button{
			Label:    label,
			Style:    style,
			Disabled: revealed,
			CustomID: fmt.Sprintf("tv:a:%s:%d:%d", g.id, idx, c),
		})
	}
	rows := []discordgo.MessageComponent{discordgo.ActionsRow{Components: answerRow}}
	if !revealed {
		rows = append(rows, discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: "End game", Style: discordgo.DangerButton, CustomID: "tv:end:" + g.id},
		}})
	}
	return rows
}

func (h *GameHub) handleTriviaComponent(s *discordgo.Session, i *discordgo.InteractionCreate, customID string) error {
	parts := strings.Split(customID, ":")
	if len(parts) < 3 {
		return respondEphemeral(s, i, "Invalid trivia control.")
	}
	h.triviaMu.Lock()
	g := h.triviaByID[parts[2]]
	h.triviaMu.Unlock()
	if g == nil {
		return respondEphemeral(s, i, "That trivia game has ended — start a new `/trivia`.")
	}

	switch parts[1] {
	case "end":
		if !canControlGame(i, g.hostID) {
			return respondEphemeral(s, i, "Only the host (or a server manager) can end the game.")
		}
		g.stop(interactionDisplayName(i))
		return respondEphemeral(s, i, "Ending the game…")
	case "a":
		if len(parts) < 5 {
			return respondEphemeral(s, i, "Invalid trivia button.")
		}
		qIdx, err1 := strconv.Atoi(parts[3])
		choice, err2 := strconv.Atoi(parts[4])
		if err1 != nil || err2 != nil || choice < 0 || choice > 3 {
			return respondEphemeral(s, i, "Invalid trivia button.")
		}
		uid := requesterID(i)
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.current != qIdx {
			return respondEphemeral(s, i, "That question is closed.")
		}
		if prev, ok := g.answers[uid]; ok {
			return respondEphemeral(s, i, fmt.Sprintf("You already locked in **%s**.", triviaLetters[prev.Choice]))
		}
		g.answers[uid] = triviaAnswer{Choice: choice, Elapsed: time.Since(g.opened), Name: interactionDisplayName(i)}
		return respondEphemeral(s, i, fmt.Sprintf("🔒 Locked in **%s · %s**", triviaLetters[choice], truncateRunes(g.questions[qIdx].Choices[choice], 80)))
	default:
		return respondEphemeral(s, i, "Unknown trivia control.")
	}
}

// sleepOrEnd waits d; it returns false early if end is closed.
func sleepOrEnd(d time.Duration, end <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-end:
		return false
	}
}

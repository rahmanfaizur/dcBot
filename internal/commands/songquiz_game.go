package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/faizur/mybot/internal/ai"
	"github.com/faizur/mybot/internal/music"
	"github.com/faizur/mybot/internal/quiz"
)

const (
	quizBreak         = 5 * time.Second
	quizSpareSongs    = 5
	quizMaxAttempts   = 3 // typed answers in everyone mode
	quizBasePoints    = 10.0
	quizRenderTimeout = 75 * time.Second
)

var quizLetters = []string{"A", "B", "C", "D"}

// Hint point factors: index = hints used.
var (
	mcqHintFactors   = []float64{1, 0.7, 0.5}
	typedHintFactors = []float64{1, 0.7, 0.5, 0.3}
)

type quizSong struct {
	Title       string
	Artist      string
	Query       string // genre mode: YouTube search to find it
	VideoID     string
	DurationSec int
	Decoys      []string
}

func (s quizSong) pageURL() string {
	if s.VideoID == "" {
		return ""
	}
	return "https://www.youtube.com/watch?v=" + s.VideoID
}

func (s quizSong) thumbnail() string {
	if s.VideoID == "" {
		return ""
	}
	return "https://i.ytimg.com/vi/" + s.VideoID + "/hqdefault.jpg"
}

type quizWinner struct {
	Name   string
	Points int
}

// quizRound is one clip. Fields are guarded by the session mutex.
type quizRound struct {
	num      int
	song     quizSong
	baseURL  string
	longURL  string
	choices  []string
	correct  int
	removed  map[int]bool
	hints    int
	opened   time.Time
	deadline time.Time
	answered map[string]bool // MCQ: answered; typed-everyone: done (correct or out of tries)
	attempts map[string]int
	winners  []quizWinner
	msgID    string
	closed   bool

	done     chan struct{}
	doneOnce sync.Once
}

func (r *quizRound) finish() {
	r.doneOnce.Do(func() { close(r.done) })
}

// awardLocked gives uid points for a correct answer on r. Caller holds q.mu.
// In first-correct mode it also closes the round.
func (q *quizSession) awardLocked(r *quizRound, uid, name string) int {
	maxPts := q.maxPointsLocked(r)
	pts := maxPts
	if q.settings.Everyone {
		pts = quiz.SpeedPoints(maxPts, time.Since(r.opened), time.Duration(q.settings.RoundSec)*time.Second, 0.3)
	} else {
		r.closed = true
	}
	p := q.players[uid]
	if p == nil {
		p = &gamePlayer{ID: uid, Name: name}
		q.players[uid] = p
	}
	p.Name = name
	p.Points += pts
	p.Correct++
	r.answered[uid] = true
	r.winners = append(r.winners, quizWinner{Name: name, Points: pts})
	return pts
}

func (q *quizSession) maxPointsLocked(r *quizRound) int {
	factors := mcqHintFactors
	if q.settings.Typed {
		factors = typedHintFactors
	}
	factor := factors[min(r.hints, len(factors)-1)]
	return int(math.Round(quizBasePoints * factor * quiz.DifficultyMultiplier(q.settings.difficulty())))
}

func (h *GameHub) runQuiz(s *discordgo.Session, q *quizSession) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-q.endCh
		cancel()
	}()
	defer func() {
		cancel()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		h.svc.StopClip(stopCtx, q.guildID)
		stopCancel()
		h.svc.EndExclusive(q.guildID)
		q.mu.Lock()
		q.phase = quizPhaseDone
		urls := q.clipURLs
		q.clipURLs = nil
		q.mu.Unlock()
		for _, u := range urls {
			h.svc.ReleaseClip(u)
		}
		h.dropQuiz(q)
	}()

	fail := func(msg string) {
		q.mu.Lock()
		panel := q.panelMsgID
		q.mu.Unlock()
		editChannelMessage(s, q.channelID, panel, statusEmbed("Song quiz", msg, colorError), nil)
	}

	loader := newQuizLoader(s, q)
	defer loader.stop()
	began := time.Now()

	voiceCtx, voiceCancel := context.WithTimeout(ctx, time.Minute)
	err := h.svc.EnsureVoice(voiceCtx, s, botUserID(s), q.guildID, q.voiceID)
	voiceCancel()
	if err != nil {
		loader.stop()
		fail("Couldn't join voice: " + music.FriendlyControlError(err))
		return
	}
	voiceTook := time.Since(began)
	loader.set(loadSongs)

	songs, err := h.quizSongs(ctx, q)
	if err != nil {
		loader.stop()
		slog.Warn("song quiz: picking songs failed", "error", err)
		fail(quizSongsError(err))
		return
	}
	songsTook := time.Since(began) - voiceTook
	loader.setSongs(len(songs))
	loader.set(loadClip)

	rounds := make(chan *quizRound, 1)
	go h.prepareRounds(ctx, q, songs, rounds, loader.skip)

	q.mu.Lock()
	q.phase = quizPhaseRunning
	panel := q.panelMsgID
	total := q.settings.Rounds
	q.mu.Unlock()

	first := true
	for r := range rounds {
		if first {
			first = false
			loader.stop()
			slog.Info("song quiz: first round ready", "voice", voiceTook.Round(time.Millisecond),
				"songs", songsTook.Round(time.Millisecond), "total", time.Since(began).Round(time.Millisecond))
			intro := withSiteFooter(&discordgo.MessageEmbed{
				Color:       colorQueued,
				Author:      &discordgo.MessageEmbedAuthor{Name: "SONG QUIZ · LIVE"},
				Description: q.sourceLabel() + "\n\n🔊 Listen in voice — round 1 is starting below.",
			}, "Host: "+q.hostName)
			editChannelMessage(s, q.channelID, panel, intro, quizEndOnlyComponents(q))
		}
		if !h.playQuizRound(ctx, s, q, r, total) {
			break
		}
		if r.num >= total || !sleepOrEnd(quizBreak, q.endCh) {
			break
		}
	}
	// Stop the clip renderer and let it exit.
	loader.stop()
	cancel()
	for range rounds {
	}
	if first {
		select {
		case <-q.endCh:
		default:
			fail("Couldn't load any of the songs (YouTube may be blocking the server). Try again or another genre.")
			return
		}
	}
	h.finishQuiz(s, q)
}

func quizSongsError(err error) string {
	switch {
	case errors.Is(err, music.ErrSpotifyUnreadable):
		return "Couldn't read that Spotify playlist — make sure it's public and has songs."
	case err == music.ErrSpotifyList:
		return "That Spotify link isn't a playlist or album."
	case strings.Contains(err.Error(), "playlist"):
		return "Couldn't read that playlist — make sure it's public (or unlisted) and has songs."
	default:
		return "Couldn't pick songs for that — try again or a different genre."
	}
}

// quizSongs builds the candidate list: AI picks for a genre, or a shuffled
// sample of a playlist with AI-written decoys.
func (h *GameHub) quizSongs(ctx context.Context, q *quizSession) ([]quizSong, error) {
	q.mu.Lock()
	st := q.settings
	q.mu.Unlock()
	want := st.Rounds + quizSpareSongs

	if q.playlist != "" {
		listCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		entries, err := h.svc.PlaylistEntries(listCtx, q.playlist, music.MaxPlaylistTracks)
		cancel()
		if err != nil {
			return nil, err
		}
		rand.Shuffle(len(entries), func(a, b int) { entries[a], entries[b] = entries[b], entries[a] })
		songs := make([]quizSong, 0, min(want, len(entries)))
		for _, e := range entries {
			if len(songs) >= want {
				break
			}
			song := quizSong{Title: quiz.CleanTitle(e.Title), Artist: e.Artist, VideoID: e.ID, DurationSec: e.DurationSec}
			if song.VideoID == "" {
				// Spotify songs are found on YouTube by name, like AI picks.
				song.Query = strings.TrimSpace(song.Title + " " + song.Artist + " audio")
			}
			songs = append(songs, song)
		}
		if !st.Typed {
			h.addPlaylistDecoys(ctx, songs)
		}
		return songs, nil
	}

	aiCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	return h.aiQuizSongs(aiCtx, q.genre, st.difficulty(), want)
}

func quizPopularity(d int) string {
	switch d {
	case quiz.Easy:
		return "chart-topping mega hits that nearly everyone into this genre would recognise instantly"
	case quiz.Medium:
		return "popular, well-known songs fans of the genre would know"
	case quiz.Hard:
		return "less obvious picks: album tracks and smaller hits by well-known artists"
	default:
		return "deep cuts and fan favourites, but still real songs that are easy to find on YouTube"
	}
}

func (h *GameHub) aiQuizSongs(ctx context.Context, genre string, difficulty, count int) ([]quizSong, error) {
	system := `You pick songs for a Discord "guess the song" audio quiz. Reply ONLY with JSON, no markdown:
{"songs":[{"title":"...","artist":"...","decoys":[{"title":"...","artist":"..."},{"title":"...","artist":"..."},{"title":"...","artist":"..."}]}]}
Rules:
- Real, officially released songs that are on YouTube. Use the common official title in Latin script (romanize non-English titles); no "(Official Video)", "(From ...)" or featured-artist credits in the title.
- Every song must fit the theme and the popularity level. No duplicate songs; at most 2 songs per artist.
- decoys = 3 wrong answers for a multiple-choice question about that song. Make them HARD to tell apart: real songs in the same language, same era (within ~5 years), same genre and mood, ideally by the same artist or close peers. Never the correct song, never a joke or obviously-wrong pick, no repeats within one question.`
	user := fmt.Sprintf("Theme: %s\nPopularity level: %s\nNumber of songs: %d", genre, quizPopularity(difficulty), count)
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ { // one retry: replies occasionally aren't valid JSON
		raw, err := h.client.ChatJSON(ctx, system, user, 1500+count*180, 0.9)
		if err != nil {
			return nil, err
		}
		songs, err := parseQuizSongs(raw)
		if err == nil {
			return songs, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

type quizSongJSON struct {
	Title  string `json:"title"`
	Artist string `json:"artist"`
}

func parseQuizSongs(raw string) ([]quizSong, error) {
	body, err := ai.ExtractJSON(raw)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Songs []struct {
			Title  string         `json:"title"`
			Artist string         `json:"artist"`
			Decoys []quizSongJSON `json:"decoys"`
		} `json:"songs"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		return nil, fmt.Errorf("decoding songs: %w (reply starts %q)", err, truncateRunes(body, 160))
	}
	seen := make(map[string]bool)
	var out []quizSong
	for _, s := range payload.Songs {
		title := quiz.CleanTitle(strings.TrimSpace(s.Title))
		artist := strings.TrimSpace(s.Artist)
		key := quiz.Normalize(title)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		song := quizSong{Title: title, Artist: artist, Query: strings.TrimSpace(artist + " " + title + " official audio")}
		for _, d := range s.Decoys {
			song.Decoys = append(song.Decoys, quiz.CleanTitle(strings.TrimSpace(d.Title)))
		}
		out = append(out, song)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no usable songs")
	}
	return out, nil
}

// addPlaylistDecoys asks the AI for believable wrong options; any gaps are
// later filled from other playlist titles.
func (h *GameHub) addPlaylistDecoys(ctx context.Context, songs []quizSong) {
	var list strings.Builder
	for idx, s := range songs {
		fmt.Fprintf(&list, "%d. %s — %s\n", idx+1, s.Title, s.Artist)
	}
	system := `You write wrong options for a multiple-choice "guess the song" quiz. Reply ONLY with JSON, no markdown:
{"decoys":[["title","title","title"], ...]} — one array of 3 song titles per input song, in the same order.
Decoys must be real songs that are hard to tell apart from the correct one: same language, era, genre and mood, ideally the same artist or close peers. Never the correct song; no joke options. Titles only, no artist names.`
	aiCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	raw, err := h.client.ChatJSON(aiCtx, system, list.String(), 600+len(songs)*80, 0.8)
	if err != nil {
		slog.Warn("song quiz: playlist decoys failed", "error", err)
		return
	}
	body, err := ai.ExtractJSON(raw)
	if err != nil {
		return
	}
	var payload struct {
		Decoys [][]string `json:"decoys"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		return
	}
	for idx := range songs {
		if idx < len(payload.Decoys) {
			for _, d := range payload.Decoys[idx] {
				songs[idx].Decoys = append(songs[idx].Decoys, quiz.CleanTitle(d))
			}
		}
	}
}

// quizPrepWorkers clips are prepared at once, so one song that isn't on
// YouTube (or is slow to download) doesn't hold up the round after it.
const quizPrepWorkers = 2

// prepareRounds resolves and renders clips ahead of play, skipping songs that
// can't be found or downloaded. onSkip is called for each skipped song.
func (h *GameHub) prepareRounds(ctx context.Context, q *quizSession, songs []quizSong, out chan<- *quizRound, onSkip func()) {
	defer close(out)
	q.mu.Lock()
	st := q.settings
	q.mu.Unlock()

	allTitles := make([]string, 0, len(songs))
	for _, s := range songs {
		allTitles = append(allTitles, s.Title)
	}

	workCtx, stopWork := context.WithCancel(ctx)
	defer stopWork()
	todo := make(chan quizSong)
	ready := make(chan *quizRound)
	var wg sync.WaitGroup
	for w := 0; w < quizPrepWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for song := range todo {
				r, err := h.prepareRound(workCtx, q, st, song, allTitles)
				if err != nil {
					if workCtx.Err() == nil {
						slog.Warn("song quiz: skipping song", "title", song.Title, "error", err)
						if onSkip != nil {
							onSkip()
						}
					}
					continue
				}
				select {
				case ready <- r:
				case <-workCtx.Done():
					return
				}
			}
		}()
	}
	go func() {
		defer close(todo)
		for _, song := range songs {
			select {
			case todo <- song:
			case <-workCtx.Done():
				return
			}
		}
	}()
	go func() {
		wg.Wait()
		close(ready)
	}()

	num := 0
	for r := range ready {
		if num >= st.Rounds {
			continue // extra prepared clips are released with the session
		}
		num++
		r.num = num
		select {
		case out <- r:
		case <-ctx.Done():
			stopWork()
			continue
		}
		if num >= st.Rounds {
			stopWork()
		}
	}
}

func (h *GameHub) prepareRound(ctx context.Context, q *quizSession, st quizSettings, song quizSong, allTitles []string) (*quizRound, error) {
	if song.VideoID == "" {
		searchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		results, err := h.svc.SearchTracks(searchCtx, song.Query, 5)
		cancel()
		if err != nil {
			return nil, err
		}
		// Only accept a result whose title really contains the song title, so
		// the clip can never be a different song than the answer.
		for _, r := range results {
			okLength := r.DurationSec == 0 || (r.DurationSec >= 60 && r.DurationSec <= 900)
			if r.ID != "" && okLength && quiz.TitleIn(song.Title, r.Title) {
				song.VideoID, song.DurationSec = r.ID, r.DurationSec
				break
			}
		}
		if song.VideoID == "" {
			return nil, fmt.Errorf("no YouTube result titled %q", song.Title)
		}
	}

	renderSec := float64(st.ClipSec)
	if st.Hints {
		renderSec += quizHintExtraSec
	}
	start := quizClipStart(song.DurationSec, renderSec, st.difficulty())

	renderCtx, cancel := context.WithTimeout(ctx, quizRenderTimeout)
	clip, err := h.svc.RenderClip(renderCtx, song.pageURL(), start, renderSec)
	cancel()
	if err != nil && start > 30 {
		// Duration may have been wrong; retry nearer the start.
		renderCtx, cancel = context.WithTimeout(ctx, quizRenderTimeout)
		clip, err = h.svc.RenderClip(renderCtx, song.pageURL(), 30, renderSec)
		cancel()
	}
	if err != nil {
		return nil, err
	}

	r := &quizRound{
		song:     song,
		removed:  make(map[int]bool),
		answered: make(map[string]bool),
		attempts: make(map[string]int),
		done:     make(chan struct{}),
	}
	r.baseURL = h.svc.RegisterClip(music.ClipPrefix(clip, float64(st.ClipSec)))
	if st.Hints {
		r.longURL = h.svc.RegisterClip(clip)
	}
	q.mu.Lock()
	q.clipURLs = append(q.clipURLs, r.baseURL)
	if r.longURL != "" {
		q.clipURLs = append(q.clipURLs, r.longURL)
	}
	q.mu.Unlock()

	if !st.Typed {
		r.choices, r.correct = quizChoices(song, allTitles)
	}
	return r, nil
}

// quizClipStart picks where the clip begins: the chorus area for easy/medium,
// anywhere past the intro and before the outro for hard/extreme.
func quizClipStart(durationSec int, clipSec float64, difficulty int) float64 {
	d := float64(durationSec)
	if d <= 0 {
		d = 200
	}
	latest := d - clipSec - 10
	if latest < 0 {
		return 0
	}
	var start float64
	if difficulty <= quiz.Medium {
		start = d * (0.30 + rand.Float64()*0.15)
	} else {
		lo := math.Min(15, latest)
		start = lo + rand.Float64()*(latest-lo)
	}
	return math.Max(0, math.Min(start, latest))
}

// quizChoices builds 4 distinct options: the answer, AI decoys, then other
// titles from the game as backup. Returns choices and the answer's index.
func quizChoices(song quizSong, pool []string) ([]string, int) {
	used := map[string]bool{quiz.Normalize(song.Title): true}
	choices := []string{song.Title}
	add := func(title string) {
		n := quiz.Normalize(title)
		if len(choices) >= 4 || n == "" || used[n] || quiz.Match(title, song.Title) {
			return
		}
		used[n] = true
		choices = append(choices, title)
	}
	for _, d := range song.Decoys {
		add(d)
	}
	backup := append([]string(nil), pool...)
	rand.Shuffle(len(backup), func(a, b int) { backup[a], backup[b] = backup[b], backup[a] })
	for _, t := range backup {
		add(t)
	}
	for len(choices) < 4 {
		choices = append(choices, fmt.Sprintf("(none of these) %d", len(choices)))
	}
	rand.Shuffle(len(choices), func(a, b int) { choices[a], choices[b] = choices[b], choices[a] })
	for idx, c := range choices {
		if c == song.Title {
			return choices, idx
		}
	}
	return choices, 0
}

// playQuizRound runs one round end to end. Returns false if the game should stop.
func (h *GameHub) playQuizRound(ctx context.Context, s *discordgo.Session, q *quizSession, r *quizRound, total int) bool {
	q.mu.Lock()
	st := q.settings
	r.opened = time.Now()
	r.deadline = r.opened.Add(time.Duration(st.RoundSec) * time.Second)
	q.round = r
	q.played = r.num
	embed := quizRoundEmbed(q, r, total)
	components := quizRoundComponents(q, r, false)
	q.mu.Unlock()

	msgID, err := sendChannelMessage(s, q.channelID, embed, components)
	if err != nil {
		slog.Warn("song quiz: posting round failed", "error", err)
		return false
	}
	q.mu.Lock()
	r.msgID = msgID
	q.mu.Unlock()

	playCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	err = h.svc.PlayClip(playCtx, q.guildID, r.baseURL)
	cancel()
	if err != nil {
		slog.Warn("song quiz: playing clip failed", "error", err)
		q.mu.Lock()
		r.closed = true
		q.mu.Unlock()
		editChannelMessage(s, q.channelID, msgID, statusEmbed("Song quiz", "Lost the voice connection — ending the game.", colorError), nil)
		return false
	}
	// Restart the clock once audio is actually starting.
	q.mu.Lock()
	r.opened = time.Now()
	r.deadline = r.opened.Add(time.Duration(st.RoundSec) * time.Second)
	q.mu.Unlock()

	timer := time.NewTimer(time.Until(r.deadline))
	defer timer.Stop()
	ended := false
	select {
	case <-timer.C:
	case <-r.done:
	case <-q.skipCh:
	case <-q.endCh:
		ended = true
	}

	q.mu.Lock()
	r.closed = true
	q.round = nil
	reveal := quizRevealEmbed(q, r, total)
	revealComponents := quizRoundComponents(q, r, true)
	q.mu.Unlock()

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
	h.svc.StopClip(stopCtx, q.guildID)
	stopCancel()
	editChannelMessage(s, q.channelID, msgID, reveal, revealComponents)
	return !ended
}

func quizRoundEmbed(q *quizSession, r *quizRound, total int) *discordgo.MessageEmbed {
	st := q.settings
	var b strings.Builder
	fmt.Fprintf(&b, "🎧 **Listen…** (%ds clip)\n⏱️ Answers close %s\n\n", st.ClipSec, relativeTime(r.deadline))
	switch {
	case !st.Typed:
		b.WriteString("Tap the song you hear — **one try** each.\n")
	case st.Everyone:
		fmt.Fprintf(&b, "Press **✍️ Answer** and type the title (%d tries, private).\n", quizMaxAttempts)
	default:
		b.WriteString("**Type the song title in chat** — first correct answer wins.\n")
	}
	if r.hints > 0 {
		b.WriteString("\n" + quizHintLines(q, r))
	}
	fmt.Fprintf(&b, "\n-# Worth up to **%d** pts", q.maxPointsLocked(r))
	return withSiteFooter(&discordgo.MessageEmbed{
		Color:       colorQueued,
		Author:      &discordgo.MessageEmbedAuthor{Name: fmt.Sprintf("SONG QUIZ · ROUND %d/%d", r.num, total)},
		Description: b.String(),
	}, quiz.DifficultyName(st.difficulty())+" · "+strings.TrimPrefix(q.sourceLabel(), "🎵 "))
}

func quizHintLines(q *quizSession, r *quizRound) string {
	var lines []string
	for n := 1; n <= r.hints; n++ {
		switch quizHintKind(q.settings.Typed, n) {
		case "replay":
			lines = append(lines, fmt.Sprintf("💡 Replayed with +%ds", quizHintExtraSec))
		case "fifty":
			lines = append(lines, "💡 Two wrong options removed")
		case "artist":
			artist := r.song.Artist
			if artist == "" {
				artist = "unknown"
			}
			lines = append(lines, "💡 Artist: **"+escapeName(artist)+"**")
		case "letters":
			lines = append(lines, "💡 Title: `"+quiz.LetterMask(r.song.Title)+"`")
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

// quizHintKind names the nth hint (1-based) for the answer mode.
func quizHintKind(typed bool, n int) string {
	if typed {
		switch n {
		case 1:
			return "replay"
		case 2:
			return "artist"
		case 3:
			return "letters"
		}
		return ""
	}
	switch n {
	case 1:
		return "replay"
	case 2:
		return "fifty"
	}
	return ""
}

func quizHintButtonLabel(kind string) string {
	switch kind {
	case "replay":
		return fmt.Sprintf("Hint: replay +%ds", quizHintExtraSec)
	case "fifty":
		return "Hint: 50/50"
	case "artist":
		return "Hint: artist"
	case "letters":
		return "Hint: letters"
	}
	return "No hints left"
}

func quizRoundComponents(q *quizSession, r *quizRound, revealed bool) []discordgo.MessageComponent {
	st := q.settings
	var rows []discordgo.MessageComponent
	if !st.Typed {
		var row []discordgo.MessageComponent
		for idx, choice := range r.choices {
			style := discordgo.PrimaryButton
			disabled := revealed || r.removed[idx]
			if revealed {
				style = discordgo.SecondaryButton
				if idx == r.correct {
					style = discordgo.SuccessButton
				}
			} else if r.removed[idx] {
				style = discordgo.SecondaryButton
			}
			row = append(row, discordgo.Button{
				Label:    truncateRunes(quizLetters[idx]+" · "+choice, 80),
				Style:    style,
				Disabled: disabled,
				CustomID: fmt.Sprintf("sq:ans:%s:%d:%d", q.id, r.num, idx),
			})
			if len(row) == 2 {
				rows = append(rows, discordgo.ActionsRow{Components: row})
				row = nil
			}
		}
	}
	if revealed {
		if url := r.song.pageURL(); url != "" {
			rows = append(rows, discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.Button{Label: "Listen on YouTube", Style: discordgo.LinkButton, URL: url},
			}})
		}
		return rows
	}
	var controls []discordgo.MessageComponent
	if st.Typed && st.Everyone {
		controls = append(controls, discordgo.Button{Label: "Answer", Style: discordgo.SuccessButton, CustomID: fmt.Sprintf("sq:type:%s:%d", q.id, r.num), Emoji: &discordgo.ComponentEmoji{Name: "✍️"}})
	}
	if st.Hints {
		kind := quizHintKind(st.Typed, r.hints+1)
		controls = append(controls, discordgo.Button{
			Label:    quizHintButtonLabel(kind),
			Style:    discordgo.SecondaryButton,
			Disabled: kind == "",
			CustomID: fmt.Sprintf("sq:hint:%s:%d", q.id, r.num),
			Emoji:    &discordgo.ComponentEmoji{Name: "💡"},
		})
	}
	controls = append(controls,
		discordgo.Button{Label: "Skip", Style: discordgo.SecondaryButton, CustomID: fmt.Sprintf("sq:skip:%s:%d", q.id, r.num)},
		discordgo.Button{Label: "End game", Style: discordgo.DangerButton, CustomID: "sq:end:" + q.id},
	)
	return append(rows, discordgo.ActionsRow{Components: controls})
}

func quizRevealEmbed(q *quizSession, r *quizRound, total int) *discordgo.MessageEmbed {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s\n", escapeName(r.song.Title))
	if r.song.Artist != "" {
		fmt.Fprintf(&b, "by **%s**\n", escapeName(r.song.Artist))
	}
	b.WriteString("\n")
	if len(r.winners) == 0 {
		b.WriteString("Nobody got it this time.")
	} else {
		parts := make([]string, 0, len(r.winners))
		for _, w := range r.winners {
			parts = append(parts, fmt.Sprintf("**%s** +%d", escapeName(w.Name), w.Points))
		}
		b.WriteString("✅ " + strings.Join(parts, " · "))
	}
	embed := withSiteFooter(&discordgo.MessageEmbed{
		Color:       colorNowPlaying,
		Author:      &discordgo.MessageEmbedAuthor{Name: fmt.Sprintf("SONG QUIZ · ROUND %d/%d · ANSWER", r.num, total)},
		Description: b.String(),
		Fields:      []*discordgo.MessageEmbedField{{Name: "Standings", Value: standingsText(q.players, 5)}},
	}, quiz.DifficultyName(q.settings.difficulty()))
	if thumb := r.song.thumbnail(); thumb != "" {
		embed.Thumbnail = &discordgo.MessageEmbedThumbnail{URL: thumb}
	}
	return embed
}

func (h *GameHub) finishQuiz(s *discordgo.Session, q *quizSession) {
	q.mu.Lock()
	players := q.players
	played := q.played
	total := q.settings.Rounds
	stopName := q.stopName
	q.mu.Unlock()

	q.mu.Lock()
	panel := q.panelMsgID
	q.mu.Unlock()
	editChannelMessage(s, q.channelID, panel, withSiteFooter(&discordgo.MessageEmbed{
		Color:       colorIdle,
		Author:      &discordgo.MessageEmbedAuthor{Name: "SONG QUIZ"},
		Description: q.sourceLabel() + "\n\nGame over — final scores below.",
	}, "Host: "+q.hostName), nil)

	desc := standingsText(players, 10)
	if stopName != "" {
		desc = fmt.Sprintf("*Ended early by %s.*\n\n%s", escapeName(stopName), desc)
	}
	embed := withSiteFooter(&discordgo.MessageEmbed{
		Color:       colorNowPlaying,
		Author:      &discordgo.MessageEmbedAuthor{Name: "SONG QUIZ · FINAL SCORES"},
		Description: desc,
	}, fmt.Sprintf("%d/%d rounds · /leaderboard for all-time scores", played, total))
	components := []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		discordgo.Button{Label: "Play again", Style: discordgo.SuccessButton, CustomID: "sq:again:" + q.guildID, Emoji: &discordgo.ComponentEmoji{Name: "🔁"}},
	}}}
	if _, err := sendChannelMessage(s, q.channelID, embed, components); err != nil {
		slog.Warn("song quiz: posting results failed", "error", err)
	}
	if played > 0 {
		recordStandings(h.book, q.guildID, gameSongQuiz, players)
	}
}

// openRoundLocked finds the open round named by a custom ID's round number.
func (q *quizSession) openRoundLocked(parts []string) (*quizRound, bool) {
	if len(parts) < 4 {
		return nil, false
	}
	num, err := strconv.Atoi(parts[3])
	if err != nil || q.round == nil || q.round.num != num || q.round.closed {
		return nil, false
	}
	return q.round, true
}

func (h *GameHub) handleQuizChoice(s *discordgo.Session, i *discordgo.InteractionCreate, q *quizSession, parts []string) error {
	if len(parts) < 5 {
		return respondEphemeral(s, i, "Invalid answer button.")
	}
	choice, err := strconv.Atoi(parts[4])
	if err != nil {
		return respondEphemeral(s, i, "Invalid answer button.")
	}
	uid := requesterID(i)
	name := interactionDisplayName(i)

	q.mu.Lock()
	r, ok := q.openRoundLocked(parts)
	if !ok {
		q.mu.Unlock()
		return respondEphemeral(s, i, "That round is over.")
	}
	if choice < 0 || choice >= len(r.choices) || r.removed[choice] {
		q.mu.Unlock()
		return respondEphemeral(s, i, "That option isn't available.")
	}
	if r.answered[uid] {
		q.mu.Unlock()
		return respondEphemeral(s, i, "You already answered this round.")
	}
	if choice != r.correct {
		r.answered[uid] = true
		allIn := h.everyoneAnsweredLocked(s, q, r)
		q.mu.Unlock()
		if allIn {
			r.finish()
		}
		if q.settings.Everyone {
			return respondEphemeral(s, i, "❌ Not it.")
		}
		return respondEphemeral(s, i, "❌ Not it — you're out for this round.")
	}
	pts := q.awardLocked(r, uid, name)
	everyone := q.settings.Everyone
	allIn := everyone && h.everyoneAnsweredLocked(s, q, r)
	q.mu.Unlock()

	if !everyone || allIn {
		r.finish()
	}
	if everyone {
		return respondEphemeral(s, i, fmt.Sprintf("✅ Correct! +%d", pts))
	}
	return s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Content: fmt.Sprintf("✅ **%s** got it! +%d", escapeName(name), pts)},
	})
}

// everyoneAnsweredLocked reports whether every human in the quiz voice channel
// has finished the round, so it can end early.
func (h *GameHub) everyoneAnsweredLocked(s *discordgo.Session, q *quizSession, r *quizRound) bool {
	guild, err := s.State.Guild(q.guildID)
	if err != nil || guild == nil {
		return false
	}
	humans := 0
	for _, vs := range guild.VoiceStates {
		if vs.ChannelID != q.voiceID || vs.UserID == botUserID(s) {
			continue
		}
		if m, err := s.State.Member(q.guildID, vs.UserID); err == nil && m.User != nil && m.User.Bot {
			continue
		}
		humans++
		if !r.answered[vs.UserID] {
			return false
		}
	}
	return humans > 0
}

func (h *GameHub) handleQuizHint(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, q *quizSession, parts []string) error {
	q.mu.Lock()
	r, ok := q.openRoundLocked(parts)
	if !ok || !q.settings.Hints {
		q.mu.Unlock()
		return respondEphemeral(s, i, "That round is over.")
	}
	kind := quizHintKind(q.settings.Typed, r.hints+1)
	if kind == "" {
		q.mu.Unlock()
		return respondEphemeral(s, i, "No hints left this round.")
	}
	r.hints++
	if kind == "fifty" {
		var wrong []int
		for idx := range r.choices {
			if idx != r.correct && !r.removed[idx] {
				wrong = append(wrong, idx)
			}
		}
		rand.Shuffle(len(wrong), func(a, b int) { wrong[a], wrong[b] = wrong[b], wrong[a] })
		for _, idx := range wrong[:min(2, len(wrong))] {
			r.removed[idx] = true
		}
	}
	embed := quizRoundEmbed(q, r, q.settings.Rounds)
	components := quizRoundComponents(q, r, false)
	longURL := r.longURL
	q.mu.Unlock()

	if kind == "replay" && longURL != "" {
		go func() {
			playCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := h.svc.PlayClip(playCtx, q.guildID, longURL); err != nil {
				slog.Warn("song quiz: hint replay failed", "error", err)
			}
		}()
	}
	return respondUpdate(s, i, embed, components)
}

func (h *GameHub) openQuizAnswerModal(s *discordgo.Session, i *discordgo.InteractionCreate, q *quizSession, parts []string) error {
	q.mu.Lock()
	r, ok := q.openRoundLocked(parts)
	var done bool
	var num int
	if ok {
		done = r.answered[requesterID(i)]
		num = r.num
	}
	q.mu.Unlock()
	if !ok {
		return respondEphemeral(s, i, "That round is over.")
	}
	if done {
		return respondEphemeral(s, i, "You're done for this round.")
	}
	return s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: fmt.Sprintf("sq:modal:%s:%d", q.id, num),
			Title:    fmt.Sprintf("Round %d — name that song", num),
			Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.TextInput{CustomID: "guess", Label: "Song title", Style: discordgo.TextInputShort, Required: true, MaxLength: 120, Placeholder: "Spelling doesn't have to be perfect"},
			}}},
		},
	})
}

// handleQuizModal checks a private typed answer (everyone-scores mode).
func (h *GameHub) handleQuizModal(s *discordgo.Session, i *discordgo.InteractionCreate) error {
	data := i.ModalSubmitData()
	parts := strings.Split(data.CustomID, ":")
	if len(parts) < 4 || parts[0] != "sq" || parts[1] != "modal" {
		return respondEphemeral(s, i, "That form has expired.")
	}
	guess := ""
	for _, row := range data.Components {
		if ar, ok := row.(*discordgo.ActionsRow); ok {
			for _, c := range ar.Components {
				if ti, ok := c.(*discordgo.TextInput); ok && ti.CustomID == "guess" {
					guess = ti.Value
				}
			}
		}
	}

	h.quizMu.Lock()
	q := h.quizByID[parts[2]]
	h.quizMu.Unlock()
	if q == nil {
		return respondEphemeral(s, i, "That song quiz has ended.")
	}
	uid := requesterID(i)
	q.mu.Lock()
	r, ok := q.openRoundLocked(parts)
	if !ok {
		q.mu.Unlock()
		return respondEphemeral(s, i, "Too late — that round is over.")
	}
	if r.answered[uid] {
		q.mu.Unlock()
		return respondEphemeral(s, i, "You're done for this round.")
	}
	if quiz.Match(guess, r.song.Title) {
		pts := q.awardLocked(r, uid, interactionDisplayName(i))
		allIn := h.everyoneAnsweredLocked(s, q, r)
		q.mu.Unlock()
		if allIn {
			r.finish()
		}
		return respondEphemeral(s, i, fmt.Sprintf("✅ Correct! +%d", pts))
	}
	r.attempts[uid]++
	left := quizMaxAttempts - r.attempts[uid]
	if left <= 0 {
		r.answered[uid] = true
	}
	allIn := left <= 0 && h.everyoneAnsweredLocked(s, q, r)
	q.mu.Unlock()
	if allIn {
		r.finish()
	}
	if left <= 0 {
		return respondEphemeral(s, i, "❌ Not it — out of tries this round.")
	}
	return respondEphemeral(s, i, fmt.Sprintf("❌ Not it — %d %s left.", left, plural(left, "try", "tries")))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

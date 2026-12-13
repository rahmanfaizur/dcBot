package commands

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Loading stages shown on the setup panel after Start.
const (
	loadVoice = iota
	loadSongs
	loadClip
	loadDone
)

const loaderTick = 2500 * time.Millisecond

// quizLoader keeps the panel visibly alive while the first round is prepared:
// a checklist of stages, a progress bar and a running timer.
type quizLoader struct {
	s     *discordgo.Session
	q     *quizSession
	start time.Time

	mu      sync.Mutex
	stage   int
	skipped int
	songs   int

	poke chan struct{}
	done chan struct{}
	once sync.Once
	wg   sync.WaitGroup
}

func newQuizLoader(s *discordgo.Session, q *quizSession) *quizLoader {
	l := &quizLoader{s: s, q: q, start: time.Now(), poke: make(chan struct{}, 1), done: make(chan struct{})}
	l.wg.Add(1)
	go l.run()
	return l
}

func (l *quizLoader) set(stage int) {
	l.mu.Lock()
	l.stage = stage
	l.mu.Unlock()
	l.nudge()
}

func (l *quizLoader) setSongs(n int) {
	l.mu.Lock()
	l.songs = n
	l.mu.Unlock()
}

func (l *quizLoader) skip() {
	l.mu.Lock()
	l.skipped++
	l.mu.Unlock()
	l.nudge()
}

func (l *quizLoader) nudge() {
	select {
	case l.poke <- struct{}{}:
	default:
	}
}

// stop ends the updates and waits for any in-flight edit, so the caller's
// next panel edit can't be overwritten by a late loader frame.
func (l *quizLoader) stop() {
	l.once.Do(func() { close(l.done) })
	l.wg.Wait()
}

func (l *quizLoader) run() {
	defer l.wg.Done()
	t := time.NewTicker(loaderTick)
	defer t.Stop()
	l.render()
	for {
		select {
		case <-l.done:
			return
		case <-l.poke:
		case <-t.C:
		}
		select {
		case <-l.done:
			return
		default:
		}
		l.render()
	}
}

func (l *quizLoader) render() {
	l.mu.Lock()
	stage, skipped, songs := l.stage, l.skipped, l.songs
	l.mu.Unlock()
	l.q.mu.Lock()
	panel := l.q.panelMsgID
	l.q.mu.Unlock()
	editChannelMessage(l.s, l.q.channelID, panel, quizLoadingEmbed(l.q, stage, skipped, songs, time.Since(l.start)), quizEndOnlyComponents(l.q))
}

func quizLoadingEmbed(q *quizSession, stage, skipped, songs int, elapsed time.Duration) *discordgo.MessageEmbed {
	pickLabel := "AI is picking songs"
	if q.playlist != "" {
		pickLabel = "Reading your playlist"
	}
	if songs > 0 {
		pickLabel += fmt.Sprintf(" — %d found", songs)
	}
	clipLabel := "Finding round 1 on YouTube & cutting the clip"
	if skipped > 0 {
		clipLabel += fmt.Sprintf(" (skipped %d that weren't on YouTube)", skipped)
	}
	steps := []string{"Joining your voice channel", pickLabel, clipLabel}

	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", q.sourceLabel())
	for idx, label := range steps {
		icon := "⬜"
		switch {
		case idx < stage:
			icon = "✅"
		case idx == stage:
			icon = "⏳"
		}
		fmt.Fprintf(&b, "%s %s\n", icon, label)
	}
	fmt.Fprintf(&b, "\n%s  `%ds`", loaderBar(stage, elapsed), int(elapsed.Seconds()))
	b.WriteString("\n-# Usually ready in 15–30 seconds — the first clip is the slow part.")

	return withSiteFooter(&discordgo.MessageEmbed{
		Color:       colorLoading,
		Author:      &discordgo.MessageEmbedAuthor{Name: "SONG QUIZ · GETTING READY"},
		Description: b.String(),
	}, "Host: "+q.hostName)
}

// loaderBar fills by stage and creeps forward within a stage, so it never
// looks frozen, but never reaches full before the quiz is actually ready.
func loaderBar(stage int, elapsed time.Duration) string {
	const width = 12
	base := []int{1, 3, 7, 12}[min(stage, loadDone)]
	next := []int{3, 7, 11, 12}[min(stage, loadDone)]
	creep := int(elapsed.Seconds()/3) % max(1, next-base+1)
	filled := min(base+creep, next)
	return strings.Repeat("▰", filled) + strings.Repeat("▱", width-filled)
}

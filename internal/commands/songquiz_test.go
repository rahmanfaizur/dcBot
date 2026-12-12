package commands

import (
	"testing"
	"time"

	"github.com/faizur/mybot/internal/quiz"
)

func TestParseQuizSongs(t *testing.T) {
	raw := "<think>hmm</think>" + `{"songs":[
		{"title":"Tum Hi Ho (From \"Aashiqui 2\")","artist":"Arijit Singh","decoys":[{"title":"Channa Mereya","artist":"Arijit Singh"},{"title":"Kabira","artist":"Tochi Raina"},{"title":"Agar Tum Saath Ho","artist":"Alka Yagnik"}]},
		{"title":"tum hi ho","artist":"Dupe","decoys":[]},
		{"title":"","artist":"Nobody"}
	]}`
	songs, err := parseQuizSongs(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(songs) != 1 {
		t.Fatalf("got %d songs, want 1 (duplicate and empty dropped)", len(songs))
	}
	if songs[0].Title != "Tum Hi Ho" {
		t.Errorf("title = %q, want decorations stripped", songs[0].Title)
	}
	if songs[0].Query == "" || len(songs[0].Decoys) != 3 {
		t.Errorf("song = %+v", songs[0])
	}
}

func TestQuizChoices(t *testing.T) {
	song := quizSong{Title: "Kesariya", Decoys: []string{"Kesariya (Remix)", "Deva Deva", "Deva Deva", "Apna Bana Le"}}
	pool := []string{"Kesariya", "Raataan Lambiyan", "Excuses"}
	for n := 0; n < 50; n++ {
		choices, correct := quizChoices(song, pool)
		if len(choices) != 4 {
			t.Fatalf("got %d choices", len(choices))
		}
		if choices[correct] != "Kesariya" {
			t.Fatalf("correct index points at %q", choices[correct])
		}
		seen := map[string]bool{}
		for _, c := range choices {
			n := quiz.Normalize(c)
			if seen[n] {
				t.Fatalf("duplicate option %q in %v", c, choices)
			}
			seen[n] = true
			if c != "Kesariya" && quiz.Match(c, "Kesariya") {
				t.Fatalf("decoy %q would match the answer", c)
			}
		}
	}
}

func TestQuizClipStartBounds(t *testing.T) {
	for d := quiz.Easy; d <= quiz.Extreme; d++ {
		for n := 0; n < 200; n++ {
			start := quizClipStart(180, 10, d)
			if start < 0 || start+10 > 180-10+0.001 {
				t.Fatalf("difficulty %d: start %.1f out of bounds", d, start)
			}
			if d <= quiz.Medium && (start < 180*0.30-0.001 || start > 180*0.45+0.001) {
				t.Fatalf("easy/medium start %.1f not in chorus area", start)
			}
		}
	}
	if got := quizClipStart(15, 10, quiz.Hard); got != 0 {
		t.Errorf("very short song start = %.1f, want 0", got)
	}
	if got := quizClipStart(0, 5, quiz.Easy); got <= 0 {
		t.Errorf("unknown duration should still pick a point, got %.1f", got)
	}
}

func TestQuizHintOrder(t *testing.T) {
	typed := []string{"replay", "artist", "letters", ""}
	mcq := []string{"replay", "fifty", ""}
	for n, want := range typed {
		if got := quizHintKind(true, n+1); got != want {
			t.Errorf("typed hint %d = %q, want %q", n+1, got, want)
		}
	}
	for n, want := range mcq {
		if got := quizHintKind(false, n+1); got != want {
			t.Errorf("mcq hint %d = %q, want %q", n+1, got, want)
		}
	}
}

func TestQuizAwardPoints(t *testing.T) {
	q := &quizSession{settings: quizSettings{ClipSec: 2, RoundSec: 30}, players: map[string]*gamePlayer{}}
	r := &quizRound{answered: map[string]bool{}, opened: time.Now()}
	// Extreme (2s) MCQ, no hints: 10 × 3 = 30, first correct closes the round.
	if got := q.awardLocked(r, "u1", "Tester"); got != 30 {
		t.Errorf("extreme no-hint points = %d, want 30", got)
	}
	if !r.closed {
		t.Error("first-correct mode should close the round")
	}
	// Two MCQ hints: factor 0.5 → 15.
	q2 := &quizSession{settings: quizSettings{ClipSec: 2, RoundSec: 30}, players: map[string]*gamePlayer{}}
	r2 := &quizRound{answered: map[string]bool{}, opened: time.Now(), hints: 2}
	if got := q2.awardLocked(r2, "u1", "Tester"); got != 15 {
		t.Errorf("two-hint points = %d, want 15", got)
	}
	// Everyone mode keeps the round open.
	q3 := &quizSession{settings: quizSettings{ClipSec: 9, RoundSec: 30, Everyone: true}, players: map[string]*gamePlayer{}}
	r3 := &quizRound{answered: map[string]bool{}, opened: time.Now()}
	if got := q3.awardLocked(r3, "u1", "Tester"); got != 10 {
		t.Errorf("easy instant everyone-mode points = %d, want 10", got)
	}
	if r3.closed {
		t.Error("everyone mode should keep the round open")
	}
}

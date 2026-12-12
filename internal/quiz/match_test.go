package quiz

import (
	"testing"
	"time"
)

func TestMatch(t *testing.T) {
	cases := []struct {
		guess, title string
		want         bool
	}{
		{"tum hi ho", "Tum Hi Ho (From \"Aashiqui 2\")", true},
		{"Tum hiho", "Tum Hi Ho", true},
		{"tum hi ho arijit", "Tum Hi Ho", true},
		{"tum ho", "Tum Hi Ho", false},
		{"blinding lights", "Blinding Lights [Official Video]", true},
		{"blinding lihgts", "Blinding Lights", true},
		{"lights", "Blinding Lights", false},
		{"dont stop me now", "Don't Stop Me Now - Remastered 2011", true},
		{"shape of you", "Shape of You (feat. Somebody)", true},
		{"bohemian rhapsody", "Bohemian Rhapsody", true},
		{"bohemain rapsody", "Bohemian Rhapsody", true},
		{"scientist", "The Scientist", true},
		{"hello", "Hallo", false},
		{"", "Anything", false},
		{"kesariya", "Kesariya - Lyrical | Brahmastra", true},
		{"rock and roll", "Rock & Roll", true},
		{"dynamite", "Dynamite / Butter", true},
		{"butter", "Dynamite / Butter", true},
		{"ditto", "Ditto", true},
		{"dito", "Ditto", false},
	}
	for _, c := range cases {
		if got := Match(c.guess, c.title); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.guess, c.title, got, c.want)
		}
	}
}

func TestLetterMask(t *testing.T) {
	cases := map[string]string{
		"Tum Hi Ho":                  "T__ H_ H_",
		"Don't Stop Me Now":          "D__'_ S___ M_ N__",
		"22 (Taylor's Version)":      "22",
		"Blinding Lights [Official]": "B_______ L_____",
	}
	for in, want := range cases {
		if got := LetterMask(in); got != want {
			t.Errorf("LetterMask(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSpeedPoints(t *testing.T) {
	w := 20 * time.Second
	if got := SpeedPoints(10, 0, w, 0.3); got != 10 {
		t.Errorf("instant answer = %d, want 10", got)
	}
	if got := SpeedPoints(10, 10*time.Second, w, 0.3); got != 5 {
		t.Errorf("half-time answer = %d, want 5", got)
	}
	if got := SpeedPoints(10, 30*time.Second, w, 0.3); got != 3 {
		t.Errorf("late answer = %d, want floor 3", got)
	}
	if got := SpeedPoints(1, 19*time.Second, w, 0); got != 1 {
		t.Errorf("minimum = %d, want 1", got)
	}
}

func TestDifficultyForClip(t *testing.T) {
	want := map[int]int{1: Extreme, 2: Extreme, 3: Hard, 4: Hard, 5: Medium, 7: Medium, 8: Easy, 10: Easy}
	for sec, d := range want {
		if got := DifficultyForClip(sec); got != d {
			t.Errorf("DifficultyForClip(%d) = %s, want %s", sec, DifficultyName(got), DifficultyName(d))
		}
	}
}

func TestTitleIn(t *testing.T) {
	cases := []struct {
		song, listing string
		want          bool
	}{
		{"Tum Hi Ho", "Tum Hi Ho - Aashiqui 2 | Full Video Song | Arijit Singh", true},
		{"Tum Hi Ho", "Kal Ho Naa Ho - Official Audio Song | Sonu Nigam", false},
		{"Don't Stop Me Now", "Queen - Dont Stop Me Now (Official Video)", true},
		{"Kesariya (From \"Brahmastra\")", "Kesariya - Brahmastra | Lyrical", true},
	}
	for _, c := range cases {
		if got := TitleIn(c.song, c.listing); got != c.want {
			t.Errorf("TitleIn(%q, %q) = %v, want %v", c.song, c.listing, got, c.want)
		}
	}
}

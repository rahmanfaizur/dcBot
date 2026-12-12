// Package quiz holds the pure game logic shared by /songquiz and /trivia:
// forgiving answer matching, letter hints and scoring.
package quiz

import (
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
)

var (
	bracketed = regexp.MustCompile(`\([^)]*\)|\[[^\]]*\]|\{[^}]*\}`)
	featuring = regexp.MustCompile(`(?i)\s+(feat\.?|ft\.?|featuring|prod\.?|with)\s+.*$`)
	noiseTail = regexp.MustCompile(`(?i)\s*[-|–—:]\s*(official\s*)?(music\s*)?(video|audio|lyrics?|lyrical|visuali[sz]er|full\s*song|hd|4k|remaster(ed)?)\b.*$`)
	noiseWord = regexp.MustCompile(`(?i)\b(official\s+(music\s+)?(video|audio)|lyric(al)?\s+video|full\s+video\s+song)\b`)
)

// CleanTitle strips decorations a player should never have to type:
// "(From \"Aashiqui 2\")", "[Official Video]", "feat. X", "- Lyrical".
func CleanTitle(title string) string {
	t := bracketed.ReplaceAllString(title, " ")
	t = noiseWord.ReplaceAllString(t, " ")
	t = noiseTail.ReplaceAllString(t, "")
	t = featuring.ReplaceAllString(t, "")
	t = strings.Join(strings.Fields(t), " ")
	if t == "" {
		return strings.TrimSpace(title)
	}
	return t
}

// Normalize lowercases, drops punctuation and collapses spaces, keeping
// letters and digits from any script.
func Normalize(s string) string {
	s = strings.ReplaceAll(s, "&", " and ")
	var b strings.Builder
	space := true
	for _, r := range strings.ToLower(s) {
		switch {
		case r == '\'' || r == '’' || r == '`':
			// "don't" == "dont"
		case unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r):
			b.WriteRune(r)
			space = false
		default:
			if !space {
				b.WriteByte(' ')
				space = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// Match reports whether a typed guess names the song title. It forgives case,
// punctuation, decorations, a leading "the", missing spaces and small typos,
// and accepts guesses that add the artist ("tum hi ho arijit").
func Match(guess, title string) bool {
	g := Normalize(guess)
	if g == "" {
		return false
	}
	for _, alt := range titleAlternatives(title) {
		if matchOne(g, alt) {
			return true
		}
	}
	return false
}

func titleAlternatives(title string) []string {
	var alts []string
	add := func(s string) {
		if n := Normalize(s); n != "" {
			alts = append(alts, n)
		}
	}
	clean := CleanTitle(title)
	add(clean)
	for _, sep := range []string{" / ", " | "} {
		if strings.Contains(clean, sep) {
			for _, part := range strings.Split(clean, sep) {
				add(part)
			}
		}
	}
	if !strings.EqualFold(clean, title) {
		add(title)
	}
	return alts
}

func matchOne(g, t string) bool {
	g = strings.TrimPrefix(g, "the ")
	t = strings.TrimPrefix(t, "the ")
	if g == t {
		return true
	}
	gc, tc := compact(g), compact(t)
	if gc == tc {
		return true
	}
	// Guess contains the whole title plus extra words (e.g. the artist).
	if len([]rune(tc)) >= 4 && (strings.Contains(" "+g+" ", " "+t+" ") || strings.Contains(gc, tc)) {
		return true
	}
	return levenshtein(gc, tc) <= allowedTypos(len([]rune(tc)))
}

// TitleIn reports whether a listing title (e.g. a YouTube video title like
// "Kesariya - Lyrical | Brahmastra | Arijit Singh") contains the song title.
// It guards against search returning a different song than the answer.
func TitleIn(songTitle, listing string) bool {
	t := compact(Normalize(CleanTitle(songTitle)))
	if t == "" {
		return false
	}
	return strings.Contains(compact(Normalize(listing)), t)
}

func compact(s string) string {
	return strings.ReplaceAll(s, " ", "")
}

func allowedTypos(n int) int {
	switch {
	case n <= 5:
		return 0
	case n <= 8:
		return 1
	case n <= 14:
		return 2
	default:
		return 3
	}
}

func levenshtein(a, b string) int {
	ar, br := []rune(a), []rune(b)
	prev := make([]int, len(br)+1)
	cur := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		cur[0] = i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(br)]
}

// LetterMask shows the first letter of each word and blanks the rest:
// "Tum Hi Ho" → "T__ H_ H_". Digits and punctuation stay visible.
func LetterMask(title string) string {
	words := strings.Fields(CleanTitle(title))
	out := make([]string, 0, len(words))
	for _, w := range words {
		var b strings.Builder
		first := true
		for _, r := range w {
			switch {
			case unicode.IsLetter(r) && first:
				b.WriteRune(r)
				first = false
			case unicode.IsLetter(r):
				b.WriteRune('_')
			default:
				b.WriteRune(r)
			}
		}
		out = append(out, b.String())
	}
	return strings.Join(out, " ")
}

// SpeedPoints scales max points by how quickly the answer came, never dropping
// below floor (0–1) of max and never below 1.
func SpeedPoints(max int, elapsed, window time.Duration, floor float64) int {
	frac := 1.0
	if window > 0 {
		frac = 1 - float64(elapsed)/float64(window)
	}
	frac = math.Max(floor, math.Min(1, frac))
	return max1(int(math.Round(float64(max) * frac)))
}

func max1(n int) int {
	if n < 1 {
		return 1
	}
	return n
}

// Difficulty levels derived from clip length.
const (
	Easy = iota
	Medium
	Hard
	Extreme
)

// DifficultyForClip maps a 1–10s clip to a difficulty: 8–10 Easy, 5–7 Medium,
// 3–4 Hard, 1–2 Extreme.
func DifficultyForClip(sec int) int {
	switch {
	case sec >= 8:
		return Easy
	case sec >= 5:
		return Medium
	case sec >= 3:
		return Hard
	default:
		return Extreme
	}
}

// DifficultyName is the display label for a difficulty level.
func DifficultyName(d int) string {
	switch d {
	case Easy:
		return "Easy"
	case Medium:
		return "Medium"
	case Hard:
		return "Hard"
	default:
		return "Extreme"
	}
}

// DifficultyMultiplier scales round points: Easy ×1, Medium ×1.5, Hard ×2, Extreme ×3.
func DifficultyMultiplier(d int) float64 {
	switch d {
	case Easy:
		return 1
	case Medium:
		return 1.5
	case Hard:
		return 2
	default:
		return 3
	}
}

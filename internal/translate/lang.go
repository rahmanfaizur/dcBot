package translate

import (
	"regexp"
	"sort"
	"strings"
)

// Language is a translation target.
type Language struct {
	Code string // short code shown to users, e.g. "en"
	Name string // English name sent to the model, e.g. "English"
}

type langEntry struct {
	Language
	aliases []string
}

// Only known names/codes trigger a translation, so chat like "tl bro" or
// "tl;dr" is never mistaken for a command.
var languages = []langEntry{
	{Language{"en", "English"}, []string{"eng", "english"}},
	{Language{"hi", "Hindi"}, []string{"hn", "hin", "hindi"}},
	{Language{"hinglish", "Hinglish (Hindi written in Latin letters)"}, []string{"hing", "romanhindi"}},
	{Language{"bn", "Bengali"}, []string{"ben", "bengali", "bangla"}},
	{Language{"ur", "Urdu"}, []string{"urdu"}},
	{Language{"pa", "Punjabi"}, []string{"punjabi"}},
	{Language{"mr", "Marathi"}, []string{"marathi"}},
	{Language{"gu", "Gujarati"}, []string{"gujarati"}},
	{Language{"ta", "Tamil"}, []string{"tamil"}},
	{Language{"te", "Telugu"}, []string{"telugu"}},
	{Language{"kn", "Kannada"}, []string{"kannada"}},
	{Language{"ml", "Malayalam"}, []string{"malayalam"}},
	{Language{"ne", "Nepali"}, []string{"nepali"}},
	{Language{"ar", "Arabic"}, []string{"arabic"}},
	{Language{"fa", "Persian"}, []string{"persian", "farsi"}},
	{Language{"tr", "Turkish"}, []string{"turkish"}},
	{Language{"es", "Spanish"}, []string{"spa", "spanish", "espanol"}},
	{Language{"fr", "French"}, []string{"french"}},
	{Language{"de", "German"}, []string{"german", "deutsch"}},
	{Language{"it", "Italian"}, []string{"italian"}},
	{Language{"pt", "Portuguese"}, []string{"portuguese"}},
	{Language{"ru", "Russian"}, []string{"russian"}},
	{Language{"ja", "Japanese"}, []string{"jp", "jpn", "japanese"}},
	{Language{"ko", "Korean"}, []string{"kr", "kor", "korean"}},
	{Language{"zh", "Chinese (Simplified)"}, []string{"cn", "chinese", "mandarin"}},
	{Language{"id", "Indonesian"}, []string{"indonesian", "bahasa"}},
	{Language{"ms", "Malay"}, []string{"malay"}},
	{Language{"th", "Thai"}, []string{"thai"}},
	{Language{"vi", "Vietnamese"}, []string{"vietnamese"}},
	{Language{"fil", "Filipino"}, []string{"tagalog", "filipino"}},
	{Language{"my", "Burmese"}, []string{"burmese", "myanmar"}},
}

// English is the default target.
var English = languages[0].Language

var lookup = func() map[string]Language {
	m := make(map[string]Language)
	for _, l := range languages {
		m[l.Code] = l.Language
		for _, a := range l.aliases {
			m[a] = l.Language
		}
	}
	return m
}()

// Lookup finds a language by code or name ("en", "hn", "Hindi", "korean").
func Lookup(token string) (Language, bool) {
	key := strings.ToLower(strings.TrimSpace(token))
	key = strings.NewReplacer(" ", "", "-", "", "_", "").Replace(key)
	l, ok := lookup[key]
	return l, ok
}

// Search returns up to limit languages whose code or name starts with/contains q,
// for slash-command autocomplete.
func Search(q string, limit int) []Language {
	q = strings.ToLower(strings.TrimSpace(q))
	var prefix, contains []Language
	for _, l := range languages {
		name := strings.ToLower(l.Name)
		switch {
		case q == "" || strings.HasPrefix(l.Code, q) || strings.HasPrefix(name, q):
			prefix = append(prefix, l.Language)
		case strings.Contains(name, q):
			contains = append(contains, l.Language)
		default:
			for _, a := range l.aliases {
				if strings.HasPrefix(a, q) {
					prefix = append(prefix, l.Language)
					break
				}
			}
		}
	}
	out := append(prefix, contains...)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Names lists every supported language name, sorted (for /help text).
func Names() []string {
	out := make([]string, 0, len(languages))
	for _, l := range languages {
		out = append(out, l.Name)
	}
	sort.Strings(out)
	return out
}

var triggerRe = regexp.MustCompile(`^tl(?:[\s:\-]*([a-z][a-z \-]{0,20}))?$`)

// ParseTrigger reads a reply like "tl en", "tlen", "TL hindi" or plain "tl"
// (English). ok is false for anything else.
func ParseTrigger(content string) (Language, bool) {
	s := strings.ToLower(strings.TrimSpace(content))
	match := triggerRe.FindStringSubmatch(s)
	if match == nil {
		return Language{}, false
	}
	if strings.TrimSpace(match[1]) == "" {
		return English, true
	}
	return Lookup(match[1])
}

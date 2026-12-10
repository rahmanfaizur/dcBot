package translate

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/joho/godotenv"
)

// TestLive calls the real providers. Skipped unless TRANSLATE_LIVE=1, so normal
// `go test` never uses your API quota. Run from the repo root:
//
//	TRANSLATE_LIVE=1 go test ./internal/translate -run TestLive -v
func TestLive(t *testing.T) {
	if os.Getenv("TRANSLATE_LIVE") != "1" {
		t.Skip("set TRANSLATE_LIVE=1 to call real translation APIs")
	}
	_ = godotenv.Load("../../.env")

	providers := map[string]Config{
		"Groq":   {GroqAPIKey: os.Getenv("GROQ_API_KEY"), GroqModel: os.Getenv("TRANSLATE_MODEL")},
		"Gemini": {GeminiAPIKey: os.Getenv("GEMINI_API_KEY"), GeminiModel: os.Getenv("GEMINI_MODEL")},
	}
	samples := []struct {
		text   string
		target Language
	}{
		{"kal milte hai sab log, bohot maza aaya aaj", English},
		{"আমি তোমাকে ভালোবাসি", English},
		{"오늘 노래 진짜 좋았어", English},
		{"good night everyone, sweet dreams", mustLookup(t, "hindi")},
	}

	for name, cfg := range providers {
		t.Run(name, func(t *testing.T) {
			svc := New(nil, cfg)
			if svc == nil {
				t.Skipf("%s key not set", name)
			}
			for _, sm := range samples {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				res, err := svc.Translate(ctx, "", sm.text, sm.target)
				cancel()
				if err != nil {
					t.Errorf("%q → %s: %v", sm.text, sm.target.Name, err)
					continue
				}
				t.Logf("[%s] %s → %s: %q", res.Provider, res.Source, sm.target.Name, res.Text)
			}
		})
	}
}

func mustLookup(t *testing.T, s string) Language {
	l, ok := Lookup(s)
	if !ok {
		t.Fatalf("unknown language %s", s)
	}
	return l
}

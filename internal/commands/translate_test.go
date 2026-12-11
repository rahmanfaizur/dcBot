package commands

import (
	"strings"
	"testing"

	"github.com/faizur/mybot/internal/translate"
)

func TestTranslationText(t *testing.T) {
	got := TranslationText(translate.Result{Source: "Hindi", Text: "Why", Provider: "Groq"}, translate.English)
	want := "Why\n-# 🌐 Hindi → English"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if strings.Contains(got, "Groq") || strings.Contains(got, "Requested") {
		t.Fatal("reply must not mention provider or requester")
	}

	hinglish, _ := translate.Lookup("hinglish")
	got = TranslationText(translate.Result{Text: "kya haal hai"}, hinglish)
	if !strings.HasSuffix(got, "-# 🌐 Auto → Hinglish") {
		t.Fatalf("unexpected label: %q", got)
	}

	long := TranslationText(translate.Result{Source: "Korean", Text: strings.Repeat("가", 3000)}, translate.English)
	if n := len([]rune(long)); n > 2000 {
		t.Fatalf("reply exceeds Discord limit: %d runes", n)
	}
}

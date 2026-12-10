package translate

import (
	"context"
	"errors"
	"testing"
)

func TestParseTrigger(t *testing.T) {
	ok := map[string]string{
		"tl":             "en",
		"tl en":          "en",
		"TL EN":          "en",
		"tlen":           "en",
		"tl hn":          "hi",
		"tl hi":          "hi",
		"tl hindi":       "hi",
		"tl-korean":      "ko",
		"tl: jp":         "ja",
		"  tl bangla ":   "bn",
		"tl hinglish":    "hinglish",
		"tl roman hindi": "hinglish",
	}
	for in, want := range ok {
		l, matched := ParseTrigger(in)
		if !matched || l.Code != want {
			t.Errorf("ParseTrigger(%q) = %q,%v want %q", in, l.Code, matched, want)
		}
	}
	for _, in := range []string{"tl;dr", "tl bro", "tl dr", "title", "translate this", "tl en please", "", "hello tl en"} {
		if l, matched := ParseTrigger(in); matched {
			t.Errorf("ParseTrigger(%q) should not match, got %q", in, l.Code)
		}
	}
}

func TestSearch(t *testing.T) {
	got := Search("ko", 25)
	if len(got) == 0 || got[0].Code != "ko" {
		t.Fatalf("Search(ko) first = %+v", got)
	}
	if n := len(Search("", 25)); n != 25 {
		t.Errorf("empty search should cap at 25, got %d", n)
	}
}

type fakeProvider struct {
	name  string
	out   string
	err   error
	calls int
}

func (f *fakeProvider) Name() string { return f.name }
func (f *fakeProvider) Complete(context.Context, string, string) (string, error) {
	f.calls++
	return f.out, f.err
}

func TestFallbackAndCache(t *testing.T) {
	groq := &fakeProvider{name: "Groq", err: errors.New("HTTP 429")}
	gem := &fakeProvider{name: "Gemini", out: `{"source":"Hindi","translation":"See you all tomorrow"}`}
	s := newService(nil, []Provider{groq, gem})

	res, err := s.Translate(context.Background(), "u1", "kal milte hai sab log", English)
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "Gemini" || res.Source != "Hindi" || res.Text != "See you all tomorrow" {
		t.Fatalf("unexpected result %+v", res)
	}

	// Same text from another user: served from cache, no new provider calls.
	res, err = s.Translate(context.Background(), "u2", "kal milte hai sab log", English)
	if err != nil || !res.Cached {
		t.Fatalf("expected cached result, got %+v err=%v", res, err)
	}
	if groq.calls != 1 || gem.calls != 1 {
		t.Errorf("providers called again: groq=%d gemini=%d", groq.calls, gem.calls)
	}
}

func TestCooldown(t *testing.T) {
	p := &fakeProvider{name: "Groq", out: `{"source":"Korean","translation":"hi"}`}
	s := newService(nil, []Provider{p})
	if _, err := s.Translate(context.Background(), "u1", "안녕", English); err != nil {
		t.Fatal(err)
	}
	_, err := s.Translate(context.Background(), "u1", "different text", English)
	var cd ErrCooldown
	if !errors.As(err, &cd) {
		t.Fatalf("expected cooldown error, got %v", err)
	}
}

func TestAllProvidersFail(t *testing.T) {
	s := newService(nil, []Provider{&fakeProvider{name: "Groq", err: errors.New("down")}})
	if _, err := s.Translate(context.Background(), "", "hola", English); !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy, got %v", err)
	}
}

func TestParseResultPlainText(t *testing.T) {
	res, err := parseResult("Good morning everyone")
	if err != nil || res.Text != "Good morning everyone" {
		t.Fatalf("plain text fallback failed: %+v %v", res, err)
	}
	res, err = parseResult("```json\n{\"source\":\"Spanish\",\"translation\":\"hello\"}\n```")
	if err != nil || res.Source != "Spanish" || res.Text != "hello" {
		t.Fatalf("fenced json failed: %+v %v", res, err)
	}
}

func TestNewNilWithoutKeys(t *testing.T) {
	if New(nil, Config{}) != nil {
		t.Fatal("expected nil service without keys")
	}
}

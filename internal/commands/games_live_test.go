package commands

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/faizur/mybot/internal/ai"
	"github.com/faizur/mybot/internal/music"
	"github.com/faizur/mybot/internal/quiz"
	"github.com/joho/godotenv"
)

// TestGamesLive calls the real AI (and YouTube for one clip). Skipped unless
// GAMES_LIVE=1, so normal `go test` never uses quota. Run from the repo root:
//
//	GAMES_LIVE=1 go test ./internal/commands -run TestGamesLive -v
func TestGamesLive(t *testing.T) {
	if os.Getenv("GAMES_LIVE") != "1" {
		t.Skip("set GAMES_LIVE=1 to call the real AI and YouTube")
	}
	_ = godotenv.Load("../../.env")
	model := os.Getenv("GAMES_MODEL")
	if m := os.Getenv("GAMES_TEST_MODEL"); m != "" {
		model = m
	}
	if model == "" {
		model = "openai/gpt-oss-120b" // same default as config.GamesModel
	}
	client := ai.New(os.Getenv("GROQ_API_KEY"), model)
	if client == nil {
		t.Skip("GROQ_API_KEY not set")
	}
	hub := NewGameHub(client, nil, nil)

	t.Run("trivia", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		qs, err := hub.generateTrivia(ctx, "90s bollywood music", "medium", 5)
		if err != nil {
			t.Fatalf("generateTrivia: %v", err)
		}
		for _, q := range qs {
			t.Logf("Q: %s | %v | answer=%s", q.Question, q.Choices, q.Choices[q.Correct])
		}
		if len(qs) < 4 {
			t.Errorf("got %d usable questions, want ~5", len(qs))
		}
	})

	var songs []quizSong
	t.Run("songs", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		var err error
		songs, err = hub.aiQuizSongs(ctx, "bollywood 2010s", quiz.Medium, 8)
		if err != nil {
			t.Fatalf("aiQuizSongs: %v", err)
		}
		for _, s := range songs {
			choices, correct := quizChoices(s, nil)
			t.Logf("%s — %s | options: %v (answer %d)", s.Title, s.Artist, choices, correct)
		}
		if len(songs) < 6 {
			t.Errorf("got %d songs, want ~8", len(songs))
		}
	})

	t.Run("clip", func(t *testing.T) {
		if len(songs) == 0 {
			t.Skip("no songs")
		}
		ytdlp := music.YTDLP{Binary: "yt-dlp", Proxy: os.Getenv("YTDLP_PROXY")}
		proxy, err := music.NewStreamProxy(slog.Default(), ytdlp, "ffmpeg")
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		results, err := music.NewResolver(ytdlp, proxy).Search(ctx, songs[0].Query, 3)
		if err != nil || len(results) == 0 {
			t.Fatalf("search %q: %v", songs[0].Query, err)
		}
		t.Logf("YouTube match: %s (%ds)", results[0].Title, results[0].DurationSec)
		start := quizClipStart(results[0].DurationSec, 5, quiz.Medium)
		clip, err := proxy.RenderClip(ctx, "https://www.youtube.com/watch?v="+results[0].ID, start, 5)
		if err != nil {
			t.Fatalf("RenderClip: %v", err)
		}
		t.Logf("rendered %d bytes from %.0fs (~%.1fs of audio)", len(clip), start, float64(len(clip))/16000)
	})
}

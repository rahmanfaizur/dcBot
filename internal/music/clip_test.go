package music

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestClipPrefixFrameAligned(t *testing.T) {
	full := make([]byte, 10*clipBytesPerSec)
	got := ClipPrefix(full, 2)
	if len(got)%clipFrameBytes != 0 {
		t.Errorf("prefix length %d not frame aligned", len(got))
	}
	want := int((2 + clipLeadIn) * clipBytesPerSec)
	if len(got) > want || want-len(got) >= clipFrameBytes {
		t.Errorf("prefix length %d, want just under %d", len(got), want)
	}
	if got := ClipPrefix(full, 60); len(got) != len(full) {
		t.Errorf("longer than clip should return full clip")
	}
}

// TestRenderClipOffline runs the real ffmpeg filter chain on a generated tone
// served by a fake yt-dlp, so no network is needed.
func TestRenderClipOffline(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	tone := filepath.Join(dir, "tone.webm")
	gen := exec.Command(ffmpeg, "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=60", "-c:a", "libopus", tone)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("cannot generate tone: %v %s", err, out)
	}
	fake := filepath.Join(dir, "yt-dlp")
	script := "#!/bin/sh\nexec cat " + tone + "\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	proxy, err := NewStreamProxy(slog.Default(), YTDLP{Binary: fake}, ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clip, err := proxy.RenderClip(ctx, "https://example.invalid/song", 20, 5)
	if err != nil {
		t.Fatalf("RenderClip: %v", err)
	}
	if got := probeDuration(t, dir, clip); got < 5.0 || got > 5.6 {
		t.Errorf("clip duration %.2fs, want ~5.3s (5s + lead-in)", got)
	}
	if got := probeDuration(t, dir, ClipPrefix(clip, 2)); got < 2.0 || got > 2.6 {
		t.Errorf("2s prefix duration %.2fs, want ~2.3s", got)
	}
	if _, err := proxy.RenderClip(ctx, "https://example.invalid/song", 120, 5); err == nil {
		t.Error("expected error when start is past the end")
	}
}

func probeDuration(t *testing.T, dir string, data []byte) float64 {
	t.Helper()
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	path := filepath.Join(dir, "probe.mp3")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	// Decode fully: header-based estimates are unreliable without a Xing tag.
	out, err := exec.Command(ffprobe, "-v", "error", "-count_packets", "-show_entries", "stream=nb_read_packets,sample_rate", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	fields := strings.Split(strings.TrimSpace(string(out)), ",")
	if len(fields) < 2 {
		t.Fatalf("ffprobe output %q", out)
	}
	rate, _ := strconv.ParseFloat(fields[0], 64)
	packets, _ := strconv.ParseFloat(fields[1], 64)
	if rate == 0 {
		t.Fatalf("ffprobe output %q", out)
	}
	return packets * 1152 / rate
}

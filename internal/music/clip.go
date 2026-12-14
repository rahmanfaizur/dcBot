package music

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"
)

// Errors returned when a voice game and the music queue compete for the player.
var (
	ErrGuildBusy    = errors.New("a song quiz is using the voice player")
	ErrMusicPlaying = errors.New("music is playing in this server")
	ErrSpotifyList  = errors.New("that Spotify link isn't a playlist or album")
)

const (
	// clipLeadIn is silence added before each clip so the start of playback
	// latency in voice doesn't swallow the first moments of a 1–2s clip.
	clipLeadIn = 0.3
	// clipBytesPerSec is 128 kbps CBR MP3.
	clipBytesPerSec = 16000
	// clipFrameBytes is one 128 kbps / 48 kHz MPEG-1 Layer III frame (never padded).
	clipFrameBytes = 384
	maxClipBytes   = 2 << 20
)

// RenderClip downloads target and returns durSec seconds of 128 kbps MP3
// starting at startSec, with a short fade-in and lead-in silence. Seeking runs
// inside ffmpeg on the yt-dlp pipe (see OpenAudioStream for why YouTube URLs
// can't be handed to ffmpeg directly).
func (p *StreamProxy) RenderClip(ctx context.Context, target string, startSec, durSec float64) ([]byte, error) {
	if startSec < 0 {
		startSec = 0
	}
	audio, err := p.ytdlp.OpenAudioStream(ctx, target)
	if err != nil {
		return nil, err
	}
	defer audio.Close()

	filter := fmt.Sprintf("atrim=start=%.2f:duration=%.2f,asetpts=PTS-STARTPTS,afade=t=in:d=0.08,adelay=%d:all=1",
		startSec, durSec, int(clipLeadIn*1000))
	ffmpeg := exec.CommandContext(ctx, p.ffmpegPath,
		"-loglevel", "error",
		"-i", "pipe:0",
		"-af", filter,
		"-t", fmt.Sprintf("%.2f", durSec+clipLeadIn),
		"-ac", "2",
		"-ar", "48000",
		"-c:a", "libmp3lame",
		"-b:a", "128k",
		"-write_xing", "0",
		"-id3v2_version", "0",
		"-f", "mp3",
		"pipe:1",
	)
	// Feed stdin ourselves: with cmd.Stdin = audio, Wait would block until the
	// whole song had downloaded, long after ffmpeg has its few seconds.
	stdin, err := ffmpeg.StdinPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	ffmpeg.Stderr = &stderr
	out, err := ffmpeg.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := ffmpeg.Start(); err != nil {
		return nil, fmt.Errorf("starting ffmpeg clip: %w", err)
	}
	go func() {
		_, _ = io.Copy(stdin, audio)
		_ = stdin.Close()
	}()
	data, readErr := io.ReadAll(io.LimitReader(out, maxClipBytes))
	_ = audio.Close() // stop the download; unblocks the copier
	waitErr := ffmpeg.Wait()
	// Lead-in silence alone is ~0.3s; demand at least half a second of song.
	if len(data) < int((clipLeadIn+0.5)*clipBytesPerSec) {
		detail := strings.TrimSpace(stderr.String())
		if readErr != nil {
			return nil, fmt.Errorf("rendering clip: %w", readErr)
		}
		if waitErr != nil {
			return nil, fmt.Errorf("rendering clip: %w (%s)", waitErr, detail)
		}
		return nil, fmt.Errorf("rendering clip: no audio (start %.0fs may be past the end)", startSec)
	}
	return data, nil
}

// ClipPrefix returns the first playSec seconds (plus lead-in) of a rendered
// clip, cut on an MP3 frame boundary, so a hint can replay a longer version of
// the same render without downloading again.
func ClipPrefix(full []byte, playSec float64) []byte {
	n := int((playSec + clipLeadIn) * clipBytesPerSec)
	n -= n % clipFrameBytes
	if n <= 0 || n >= len(full) {
		return full
	}
	return full[:n]
}

// RegisterClip serves rendered MP3 bytes at a localhost URL for Linkdave.
func (p *StreamProxy) RegisterClip(data []byte) string {
	id := randomStreamID()
	p.mu.Lock()
	p.clips[id] = data
	p.mu.Unlock()
	return p.baseURL + "/clip/" + id
}

// ReleaseClip frees a clip registered with RegisterClip.
func (p *StreamProxy) ReleaseClip(url string) {
	idx := strings.LastIndex(url, "/clip/")
	if idx < 0 {
		return
	}
	p.mu.Lock()
	delete(p.clips, url[idx+len("/clip/"):])
	p.mu.Unlock()
}

func (p *StreamProxy) handleClip(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/clip/")
	p.mu.Lock()
	data, ok := p.clips[id]
	p.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "audio/mpeg")
	http.ServeContent(w, r, "clip.mp3", time.Time{}, bytes.NewReader(data))
}

// BeginExclusive reserves the guild's voice player for a game. It fails if
// music is playing or queued, or another game already holds it.
func (s *Service) BeginExclusive(guildID, reason string) error {
	if s.HasActivePlayback(guildID) {
		return ErrMusicPlaying
	}
	if _, loaded := s.exclusive.LoadOrStore(guildID, reason); loaded {
		return ErrGuildBusy
	}
	return nil
}

// EndExclusive releases a reservation made by BeginExclusive.
func (s *Service) EndExclusive(guildID string) {
	s.exclusive.Delete(guildID)
}

func (s *Service) checkNotExclusive(guildID string) error {
	if _, busy := s.exclusive.Load(guildID); busy {
		return ErrGuildBusy
	}
	return nil
}

// RenderClip renders a clip of a track page (e.g. a YouTube watch URL).
func (s *Service) RenderClip(ctx context.Context, pageURL string, startSec, durSec float64) ([]byte, error) {
	if s.resolver == nil || s.resolver.proxy == nil {
		return nil, fmt.Errorf("music stream proxy is not configured")
	}
	return s.resolver.proxy.RenderClip(ctx, streamTargetForPlayback(pageURL, pageURL), startSec, durSec)
}

// RegisterClip serves clip bytes and returns the URL to pass to PlayClip.
func (s *Service) RegisterClip(data []byte) string {
	return s.resolver.proxy.RegisterClip(data)
}

// ReleaseClip frees a registered clip.
func (s *Service) ReleaseClip(url string) {
	if url != "" {
		s.resolver.proxy.ReleaseClip(url)
	}
}

// PlayClip plays a registered clip without touching the music queue. When it
// ends, the queue's track-end handler sees an inactive queue and does nothing.
func (s *Service) PlayClip(ctx context.Context, guildID, url string) error {
	player := s.linkdave.Player(guildID)
	s.wireGuild(guildID)
	if !player.Connected() {
		return fmt.Errorf("bot is not connected to voice")
	}
	return player.Play(ctx, url, "")
}

// StopClip stops whatever the player is doing (used between quiz rounds).
func (s *Service) StopClip(ctx context.Context, guildID string) {
	_ = s.linkdave.Player(guildID).Stop(ctx)
}

// SearchTracks returns YouTube matches for a query.
func (s *Service) SearchTracks(ctx context.Context, query string, limit int) ([]SearchResult, error) {
	return s.resolver.Search(ctx, query, limit)
}

// PlaylistEntries lists a playlist's tracks without resolving streams.
func (s *Service) PlaylistEntries(ctx context.Context, playlistURL string, limit int) ([]PlaylistEntry, error) {
	if IsSpotifyList(playlistURL) {
		return spotifyEntries(ctx, s.resolver.httpClient, playlistURL, limit)
	}
	if spotifyHostPattern.MatchString(strings.TrimSpace(playlistURL)) {
		return nil, ErrSpotifyList
	}
	return s.resolver.ytdlp.ListPlaylistEntries(ctx, playlistURL, limit)
}

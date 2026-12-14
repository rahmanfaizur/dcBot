package music

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// Spotify has no yt-dlp extractor, so playlist and album track lists are read
// from Spotify's public embed page (no API keys needed). Each song is then
// played from a YouTube search for "title artist".

var (
	spotifyListPattern = regexp.MustCompile(`(?i)spotify\.com/(?:intl-[a-z_-]+/)?(?:embed/)?(playlist|album)/([A-Za-z0-9]+)`)
	featPattern        = regexp.MustCompile(`(?i)\s*[(\[](?:feat\.?|ft\.?|with)\s[^)\]]*[)\]]`)
	nextDataPattern    = regexp.MustCompile(`(?s)<script id="__NEXT_DATA__"[^>]*>(.*?)</script>`)

	// ErrSpotifyUnreadable means the embed page had no track list: a private
	// or deleted playlist, a bad link, or Spotify changed the page.
	ErrSpotifyUnreadable = errors.New("couldn't read that Spotify playlist — make sure it's public")
)

const spotifyEmbedMaxBytes = 4 << 20

// spotifyListRef returns the kind ("playlist" or "album") and ID of a Spotify
// list link.
func spotifyListRef(raw string) (kind, id string, ok bool) {
	m := spotifyListPattern.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return "", "", false
	}
	return strings.ToLower(m[1]), m[2], true
}

// IsSpotifyList reports whether the link is a Spotify playlist or album.
func IsSpotifyList(raw string) bool {
	_, _, ok := spotifyListRef(raw)
	return ok
}

// spotifyEntries fetches up to limit tracks of a Spotify playlist or album.
func spotifyEntries(ctx context.Context, client *http.Client, listURL string, limit int) ([]PlaylistEntry, error) {
	kind, id, ok := spotifyListRef(listURL)
	if !ok {
		return nil, ErrSpotifyUnreadable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://open.spotify.com/embed/"+kind+"/"+id, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36")
	req.Header.Set("Accept-Language", "en")
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching spotify %s: %w", kind, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w (status %d)", ErrSpotifyUnreadable, res.StatusCode)
	}
	page, err := io.ReadAll(io.LimitReader(res.Body, spotifyEmbedMaxBytes))
	if err != nil {
		return nil, fmt.Errorf("reading spotify %s: %w", kind, err)
	}
	return parseSpotifyEmbed(page, limit)
}

type spotifyEmbedTrack struct {
	URI        string `json:"uri"`
	Title      string `json:"title"`
	Subtitle   string `json:"subtitle"`
	DurationMS int    `json:"duration"`
	IsPlayable *bool  `json:"isPlayable"`
}

func parseSpotifyEmbed(page []byte, limit int) ([]PlaylistEntry, error) {
	m := nextDataPattern.FindSubmatch(page)
	if m == nil {
		return nil, ErrSpotifyUnreadable
	}
	var data struct {
		Props struct {
			PageProps struct {
				State struct {
					Data struct {
						Entity struct {
							TrackList []spotifyEmbedTrack `json:"trackList"`
						} `json:"entity"`
					} `json:"data"`
				} `json:"state"`
			} `json:"pageProps"`
		} `json:"props"`
	}
	if err := json.Unmarshal(m[1], &data); err != nil {
		return nil, ErrSpotifyUnreadable
	}

	tracks := data.Props.PageProps.State.Data.Entity.TrackList
	entries := make([]PlaylistEntry, 0, min(len(tracks), max(limit, 0)))
	for _, t := range tracks {
		if limit > 0 && len(entries) >= limit {
			break
		}
		title := strings.TrimSpace(t.Title)
		if title == "" || (t.IsPlayable != nil && !*t.IsPlayable) {
			continue
		}
		e := PlaylistEntry{
			Title:       title,
			Artist:      firstArtist(t.Subtitle),
			DurationSec: t.DurationMS / 1000,
		}
		if id, ok := strings.CutPrefix(t.URI, "spotify:track:"); ok && id != "" {
			e.PageURL = "https://open.spotify.com/track/" + id
		}
		entries = append(entries, e)
	}
	if len(entries) == 0 {
		return nil, ErrSpotifyUnreadable
	}
	return entries, nil
}

// firstArtist keeps the main artist of a "A, B, C" credit line.
func firstArtist(credits string) string {
	first, _, _ := strings.Cut(credits, ",")
	return strings.TrimSpace(first)
}

// spotifySearchTarget is the yt-dlp source that plays a Spotify song from YouTube.
func spotifySearchTarget(e PlaylistEntry) string {
	q := strings.TrimSpace(featPattern.ReplaceAllString(e.Title, ""))
	if e.Artist != "" {
		q += " " + e.Artist
	}
	return "ytsearch1:" + q + " audio"
}

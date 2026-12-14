package music

import (
	"errors"
	"testing"
)

func TestSpotifyListRef(t *testing.T) {
	cases := []struct {
		in, kind, id string
		ok           bool
	}{
		{"https://open.spotify.com/playlist/abc123XYZ?si=zz", "playlist", "abc123XYZ", true},
		{"https://open.spotify.com/intl-de/album/Q9w8e7", "album", "Q9w8e7", true},
		{"https://open.spotify.com/embed/playlist/P1", "playlist", "P1", true},
		{"https://open.spotify.com/track/T1", "", "", false},
		{"https://www.youtube.com/playlist?list=PL1", "", "", false},
	}
	for _, c := range cases {
		kind, id, ok := spotifyListRef(c.in)
		if kind != c.kind || id != c.id || ok != c.ok {
			t.Errorf("spotifyListRef(%q) = %q %q %v", c.in, kind, id, ok)
		}
	}
}

const fakeEmbed = `<html><script id="__NEXT_DATA__" type="application/json">{"props":{"pageProps":{"state":{"data":{"entity":{"type":"playlist","trackList":[
{"uri":"spotify:track:AAA","title":"Paper Lanterns","subtitle":"Mira Vale, Juno Park","duration":201500,"isPlayable":true},
{"uri":"spotify:track:BBB","title":"Gone Song","subtitle":"Nobody","duration":100000,"isPlayable":false},
{"uri":"spotify:track:CCC","title":"Night Drive","subtitle":"Oak Street","duration":180000},
{"uri":"spotify:track:DDD","title":"Third One","subtitle":"Somebody","duration":150000}
]}}}}}}</script></html>`

func TestParseSpotifyEmbed(t *testing.T) {
	got, err := parseSpotifyEmbed([]byte(fakeEmbed), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2 (limit, unplayable skipped)", len(got))
	}
	first := got[0]
	if first.Title != "Paper Lanterns" || first.Artist != "Mira Vale" || first.DurationSec != 201 ||
		first.PageURL != "https://open.spotify.com/track/AAA" || first.ID != "" {
		t.Errorf("first entry = %+v", first)
	}
	if got[1].Title != "Night Drive" {
		t.Errorf("second entry = %+v, want the unplayable song skipped", got[1])
	}
	if target := spotifySearchTarget(first); target != "ytsearch1:Paper Lanterns Mira Vale audio" {
		t.Errorf("search target = %q", target)
	}
}

func TestSpotifySearchTargetDropsFeatures(t *testing.T) {
	e := PlaylistEntry{Title: "Bright Lights (feat. Juno Park) [with Oak Street]", Artist: "Mira Vale"}
	if got := spotifySearchTarget(e); got != "ytsearch1:Bright Lights Mira Vale audio" {
		t.Errorf("search target = %q", got)
	}
}

func TestParseSpotifyEmbedUnreadable(t *testing.T) {
	for _, page := range []string{"<html>no data</html>", `<script id="__NEXT_DATA__">{"props":{}}</script>`, `<script id="__NEXT_DATA__">{bad json</script>`} {
		if _, err := parseSpotifyEmbed([]byte(page), 10); !errors.Is(err, ErrSpotifyUnreadable) {
			t.Errorf("parseSpotifyEmbed(%q) err = %v", page, err)
		}
	}
}

func TestSpotifyListsArePlaylists(t *testing.T) {
	if !IsPlaylistURL("https://open.spotify.com/intl-de/album/Q9w8e7") || !IsSpotifyList("https://open.spotify.com/playlist/P1") {
		t.Fatal("spotify lists should route to the playlist path")
	}
}

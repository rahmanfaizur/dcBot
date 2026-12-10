package media

import (
	"testing"

	"github.com/bwmarrin/discordgo"
)

func TestNewGuardNilWhenEmpty(t *testing.T) {
	if g := NewGuard(nil, nil, []string{" ", ""}); g != nil {
		t.Fatal("expected nil guard when no channel IDs are set")
	}
}

func TestKindOf(t *testing.T) {
	g := NewGuard(nil, []string{"111"}, []string{" 222 "})
	cases := map[string]Kind{"111": KindVoice, "222": KindImage, "333": KindNone}
	for id, want := range cases {
		if got := g.KindOf(id); got != want {
			t.Errorf("KindOf(%s) = %v, want %v", id, got, want)
		}
	}
	var nilGuard *Guard
	if nilGuard.KindOf("111") != KindNone {
		t.Error("nil guard must manage nothing")
	}
}

func TestAllowedVoice(t *testing.T) {
	vm := &discordgo.Message{Flags: discordgo.MessageFlagsIsVoiceMessage}
	text := &discordgo.Message{Content: "hello"}
	audioFile := &discordgo.Message{Attachments: []*discordgo.MessageAttachment{{Filename: "song.mp3", ContentType: "audio/mpeg"}}}
	pic := &discordgo.Message{Attachments: []*discordgo.MessageAttachment{{Filename: "a.png", ContentType: "image/png"}}}

	if !Allowed(KindVoice, vm) {
		t.Error("voice message should be allowed in voice channel")
	}
	for name, m := range map[string]*discordgo.Message{"text": text, "audio file": audioFile, "picture": pic} {
		if Allowed(KindVoice, m) {
			t.Errorf("%s should not be allowed in voice channel", name)
		}
	}
}

func TestAllowedImage(t *testing.T) {
	cases := []struct {
		name string
		msg  *discordgo.Message
		want bool
	}{
		{"png by mime", &discordgo.Message{Attachments: []*discordgo.MessageAttachment{{ContentType: "image/png"}}}, true},
		{"jpg by extension", &discordgo.Message{Attachments: []*discordgo.MessageAttachment{{Filename: "ME.JPG"}}}, true},
		{"gif with caption", &discordgo.Message{Content: "new pfp", Attachments: []*discordgo.MessageAttachment{{Filename: "x.gif", ContentType: "image/gif"}}}, true},
		{"text only", &discordgo.Message{Content: "nice"}, false},
		{"pdf", &discordgo.Message{Attachments: []*discordgo.MessageAttachment{{Filename: "doc.pdf", ContentType: "application/pdf"}}}, false},
		{"voice message", &discordgo.Message{Flags: discordgo.MessageFlagsIsVoiceMessage, Attachments: []*discordgo.MessageAttachment{{Filename: "voice-message.ogg", ContentType: "audio/ogg"}}}, false},
		{"link only", &discordgo.Message{Content: "https://tenor.com/view/x"}, false},
	}
	for _, c := range cases {
		if got := Allowed(KindImage, c.msg); got != c.want {
			t.Errorf("%s: Allowed = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestDisplayName(t *testing.T) {
	m := &discordgo.Message{Author: &discordgo.User{Username: "mira", GlobalName: "Mira"}, Member: &discordgo.Member{Nick: "Mira🩵"}}
	if got := displayName(m); got != "Mira🩵" {
		t.Errorf("nick should win, got %q", got)
	}
	m.Member.Nick = ""
	if got := displayName(m); got != "Mira" {
		t.Errorf("global name should be next, got %q", got)
	}
}

func TestThreadNamesAndNotice(t *testing.T) {
	if got := ThreadName(KindVoice, "Mira"); got != "🎧 Replies to Mira" {
		t.Errorf("voice thread name = %q", got)
	}
	if got := ThreadName(KindImage, "Mira"); got != "🖼️ Mira's PFP suggestion" {
		t.Errorf("image thread name = %q", got)
	}
	if ThreadPrompt(KindVoice) != "Drop your reactions 🎧" || ThreadPrompt(KindImage) != "Rate it or drop your thoughts 💭" {
		t.Error("unexpected thread prompts")
	}
	long := ThreadName(KindImage, string(make([]rune, 200)))
	if n := len([]rune(long)); n > 100 {
		t.Errorf("thread name must fit Discord's 100 limit, got %d", n)
	}
	if got := DeletedNotice(KindVoice); got != "please only send voice messages here 💫 To chat about one, please reply in the thread under it." {
		t.Errorf("voice notice = %q", got)
	}
}

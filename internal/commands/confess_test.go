package commands

import (
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/faizur/mybot/internal/store"
)

func TestConfessWait(t *testing.T) {
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	cfg := &store.ConfessConfig{CooldownMin: 10, MinDays: 7}
	cases := []struct {
		name         string
		joined, last time.Time
		blocked      bool
	}{
		{"new member", now.Add(-48 * time.Hour), time.Time{}, true},
		{"old member, never confessed", now.Add(-30 * 24 * time.Hour), time.Time{}, false},
		{"just confessed", now.Add(-30 * 24 * time.Hour), now.Add(-2 * time.Minute), true},
		{"cooldown over", now.Add(-30 * 24 * time.Hour), now.Add(-11 * time.Minute), false},
	}
	for _, c := range cases {
		if got := confessWait(c.joined, c.last, now, cfg) != ""; got != c.blocked {
			t.Errorf("%s: blocked = %v, want %v", c.name, got, c.blocked)
		}
	}
	if confessWait(now, now, now, &store.ConfessConfig{}) != "" {
		t.Error("zero limits should never block")
	}
}

func TestConfessRuleHold(t *testing.T) {
	held := []string{"hey <@123456789012345678> i like you", "join discord.gg/abc", "see https://example.com", "call 98765 43210", "@everyone listen"}
	for _, text := range held {
		if confessRuleHold(text) == "" {
			t.Errorf("should hold %q", text)
		}
	}
	for _, text := range []string{"i still sleep with a nightlight", "my email is too long lol, 2 cats and 3 dogs"} {
		if why := confessRuleHold(text); why != "" {
			t.Errorf("should post %q (held: %s)", text, why)
		}
	}
}

func TestParseConfessVerdict(t *testing.T) {
	cases := []struct {
		raw      string
		hold, ok bool
	}{
		{`{"hold": false}`, false, true},
		{"```json\n{\"hold\": true, \"reason\": \"names a member\"}\n```", true, true},
		{`{"hold": true}`, true, true},
		{`{"reason": "x"}`, false, false},
		{`not json`, false, false},
	}
	for _, c := range cases {
		hold, why, ok := parseConfessVerdict(c.raw)
		if hold != c.hold || ok != c.ok || (hold && why == "") {
			t.Errorf("parseConfessVerdict(%q) = %v %q %v", c.raw, hold, why, ok)
		}
	}
}

func TestMergeOverwriteKeepsExisting(t *testing.T) {
	const other = discordgo.PermissionAddReactions
	allow, deny := mergeOverwrite(other, discordgo.PermissionAttachFiles, discordgo.PermissionViewChannel, discordgo.PermissionSendMessages, 0)
	if allow&other == 0 || deny&discordgo.PermissionAttachFiles == 0 {
		t.Fatal("existing bits were dropped")
	}
	if allow&discordgo.PermissionViewChannel == 0 || deny&discordgo.PermissionSendMessages == 0 {
		t.Fatal("new bits not applied")
	}
	_, deny = mergeOverwrite(0, discordgo.PermissionViewChannel|discordgo.PermissionSendMessages, 0, 0, discordgo.PermissionViewChannel)
	if deny&discordgo.PermissionViewChannel != 0 || deny&discordgo.PermissionSendMessages == 0 {
		t.Fatal("clear should only remove the given bit")
	}
}

func TestConfessRoles(t *testing.T) {
	cfg := &store.ConfessConfig{RevealRoleID: "mods", ReaderRoleID: "readers"}
	member := &discordgo.Member{Roles: []string{"readers"}}
	mod := &discordgo.Member{Roles: []string{"mods"}}
	admin := &discordgo.Member{Permissions: discordgo.PermissionManageServer}
	outsider := &discordgo.Member{}
	if !canRead(member, cfg) || canRead(outsider, cfg) || !canRead(admin, cfg) {
		t.Error("reader role check wrong")
	}
	if isConfessMod(member, cfg) || !isConfessMod(mod, cfg) || !isConfessMod(admin, cfg) {
		t.Error("mod check wrong")
	}
	if !canRead(outsider, &store.ConfessConfig{}) {
		t.Error("no reader role means everyone reads")
	}
}

func TestConfessLabels(t *testing.T) {
	if replyName(0) != "OP (the confessor)" || replyName(3) != "Anonymous #3" {
		t.Error("reply names wrong")
	}
	if got := itemLabel(&store.Confession{Kind: store.ConfessKindPost}); got != "New confession" {
		t.Errorf("held label = %q", got)
	}
	if got := itemLabel(&store.Confession{Kind: store.ConfessKindReply, Num: 4, Anon: 2}); got != "Reply (Anonymous #2) on Confession #4" {
		t.Errorf("reply label = %q", got)
	}
}

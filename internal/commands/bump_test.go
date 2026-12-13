package commands

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/faizur/mybot/internal/store"
)

func disboardMsg(desc string, bumper *discordgo.User) *discordgo.Message {
	m := &discordgo.Message{
		Author: &discordgo.User{ID: disboardBotID, Username: "BIS-BOARD"},
		Embeds: []*discordgo.MessageEmbed{{Title: "DISBOARD: The Public Server List", Description: desc}},
	}
	if bumper != nil {
		m.Interaction = &discordgo.MessageInteraction{Name: "bump", User: bumper}
	}
	return m
}

func TestBumpDone(t *testing.T) {
	user := &discordgo.User{ID: "111", Username: "testbumper", GlobalName: "Test Bumper"}

	uid, name, ok := bumpDone(disboardMsg("Bump done! :thumbsup:\nCheck it out on DISBOARD.", user))
	if !ok || uid != "111" || name != "Test Bumper" {
		t.Errorf("success reply: got (%q, %q, %v)", uid, name, ok)
	}
	if _, _, ok := bumpDone(disboardMsg("Please wait another 87 minutes until the server can be bumped", user)); ok {
		t.Error("cooldown reply must not count as a bump")
	}
	fake := disboardMsg("Bump done!", user)
	fake.Author = &discordgo.User{ID: "999", Username: "DISBOARD"}
	if _, _, ok := bumpDone(fake); ok {
		t.Error("a look-alike bot named DISBOARD must not count")
	}
	if _, _, ok := bumpDone(nil); ok {
		t.Error("nil message")
	}
}

func TestBumpReminderMessagePingsOnlyRole(t *testing.T) {
	cfg := store.BumpConfig{RoleID: "222", LastBumperID: "111", LastBumpAt: time.Now().Add(-2 * time.Hour)}
	msg := bumpReminderMessage(cfg)
	if !strings.Contains(msg.Content, "<@&222>") {
		t.Errorf("content %q should mention the role", msg.Content)
	}
	am := msg.AllowedMentions
	if am == nil || len(am.Roles) != 1 || am.Roles[0] != "222" || len(am.Users) != 0 || len(am.Parse) != 0 {
		t.Errorf("allowed mentions should be exactly the role, got %+v", am)
	}
}

func TestBumpScheduling(t *testing.T) {
	b := NewBumpReminder(slog.New(slog.NewTextHandler(io.Discard, nil)), &store.Store{})
	b.cfgs["g"] = &store.BumpConfig{GuildID: "g", ChannelID: "c", RoleID: "r"}
	at := time.Now().Add(-30 * time.Minute)

	b.onBump(nil, "g", "111", "Test Bumper", at, "m1")
	cfg := b.cfgs["g"]
	if !cfg.NextAt.Equal(at.Add(2*time.Hour)) || cfg.Reminded || cfg.LastBumperID != "111" {
		t.Fatalf("after bump: %+v", cfg)
	}
	if b.timers["g"] == nil {
		t.Fatal("timer should be armed")
	}

	// An older bump (e.g. found again by backfill) must not move the timer back.
	b.onBump(nil, "g", "333", "Other", at.Add(-time.Hour), "m0")
	if cfg.LastBumperID != "111" {
		t.Error("older bump overwrote the newer one")
	}

	// Once reminded, no new timer until the next bump.
	cfg.Reminded = true
	b.schedule("g")
	if b.timers["g"] != nil {
		t.Error("no timer expected after the reminder fired")
	}

	// Unconfigured guilds are ignored.
	b.onBump(nil, "other-guild", "111", "x", time.Now(), "m2")
	if b.cfgs["other-guild"] != nil {
		t.Error("unconfigured guild should be ignored")
	}
}

func TestBumpEventsIn(t *testing.T) {
	user := &discordgo.User{ID: "111", Username: "testbumper"}
	ok1 := disboardMsg("Bump done!", user)
	ok1.ID = "m1"
	ok1.Timestamp = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	wait := disboardMsg("Please wait another 30 minutes", user)
	noUser := disboardMsg("Bump done!", nil)
	chat := &discordgo.Message{Author: &discordgo.User{ID: "222"}, Content: "bump done lol"}

	evs := bumpEventsIn("g", []*discordgo.Message{ok1, wait, noUser, chat})
	if len(evs) != 1 {
		t.Fatalf("got %d events, want 1 (only the real, attributed bump)", len(evs))
	}
	ev := evs[0]
	if ev.UserID != "111" || ev.MsgID != "m1" || !ev.At.Equal(ok1.Timestamp) || ev.GuildID != "g" {
		t.Errorf("event = %+v", ev)
	}
}

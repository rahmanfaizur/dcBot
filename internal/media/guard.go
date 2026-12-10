// Package media keeps "media-only" channels clean: voice-message channels only
// keep voice messages, image channels only keep images, and every kept post gets
// its own thread so the conversation happens there instead of in the channel.
package media

import (
	"fmt"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Kind is what a media channel accepts.
type Kind int

const (
	// KindNone means the channel is not managed.
	KindNone Kind = iota
	// KindVoice accepts only Discord voice messages.
	KindVoice
	// KindImage accepts only messages with at least one image attachment.
	KindImage
)

const (
	noticeTTL        = 8 * time.Second
	noticeCooldown   = 30 * time.Second
	threadArchiveMin = 1440 // one day of inactivity before Discord auto-archives
)

// Guard enforces media-only rules for the configured channels.
type Guard struct {
	logger *slog.Logger
	kinds  map[string]Kind

	mu         sync.Mutex
	lastNotice map[string]time.Time
}

// NewGuard returns a guard for the given channel IDs, or nil when none are set.
func NewGuard(logger *slog.Logger, voiceChannelIDs, imageChannelIDs []string) *Guard {
	kinds := make(map[string]Kind)
	for _, id := range voiceChannelIDs {
		if id = strings.TrimSpace(id); id != "" {
			kinds[id] = KindVoice
		}
	}
	for _, id := range imageChannelIDs {
		if id = strings.TrimSpace(id); id != "" {
			kinds[id] = KindImage
		}
	}
	if len(kinds) == 0 {
		return nil
	}
	return &Guard{logger: logger, kinds: kinds, lastNotice: make(map[string]time.Time)}
}

// KindOf reports how a channel is managed. Threads have their own channel ID,
// so messages inside a post's thread are never managed.
func (g *Guard) KindOf(channelID string) Kind {
	if g == nil {
		return KindNone
	}
	return g.kinds[channelID]
}

// Allowed reports whether a message may stay in a channel of the given kind.
func Allowed(kind Kind, m *discordgo.Message) bool {
	switch kind {
	case KindVoice:
		return m.Flags&discordgo.MessageFlagsIsVoiceMessage != 0
	case KindImage:
		for _, a := range m.Attachments {
			if IsImage(a) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

// IsImage reports whether an attachment is a picture (by MIME type, then extension).
func IsImage(a *discordgo.MessageAttachment) bool {
	if a == nil {
		return false
	}
	if strings.HasPrefix(strings.ToLower(a.ContentType), "image/") {
		return true
	}
	switch strings.ToLower(path.Ext(a.Filename)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".heic", ".heif", ".bmp":
		return true
	}
	return false
}

// HandleMessage applies the channel rule. It returns true when the channel is
// managed (whether the message was kept or removed), so callers can stop there.
func (g *Guard) HandleMessage(s *discordgo.Session, m *discordgo.MessageCreate) bool {
	kind := g.KindOf(m.ChannelID)
	if kind == KindNone || m.Author == nil {
		return false
	}
	// Bots (including this one) and system messages are left alone.
	if m.Author.Bot || (m.Type != discordgo.MessageTypeDefault && m.Type != discordgo.MessageTypeReply) {
		return true
	}

	if Allowed(kind, m.Message) {
		g.startThread(s, m, kind)
		return true
	}

	// Moderators can still post notes or announcements in the channel.
	if isModerator(s, m.Message) {
		return true
	}

	if err := s.ChannelMessageDelete(m.ChannelID, m.ID); err != nil {
		g.logger.Warn("media guard: could not delete message (check Manage Messages)",
			"channel_id", m.ChannelID, "error", err)
		return true
	}
	g.notify(s, m, kind)
	return true
}

func (g *Guard) startThread(s *discordgo.Session, m *discordgo.MessageCreate, kind Kind) {
	thread, err := s.MessageThreadStartComplex(m.ChannelID, m.ID, &discordgo.ThreadStart{
		Name:                ThreadName(kind, displayName(m.Message)),
		AutoArchiveDuration: threadArchiveMin,
	})
	if err != nil {
		g.logger.Warn("media guard: could not create thread (check Create Public Threads)",
			"channel_id", m.ChannelID, "error", err)
		return
	}
	// Each thread gets one short prompt from the bot.
	_, _ = s.ChannelMessageSendComplex(thread.ID, &discordgo.MessageSend{
		Content:         ThreadPrompt(kind),
		AllowedMentions: &discordgo.MessageAllowedMentions{},
	})
}

const (
	imageThreadPrompt = "Rate it or drop your thoughts 💭"
	voiceThreadPrompt = "Drop your reactions 🎧"
)

// ThreadPrompt is the bot's first message inside a new thread.
func ThreadPrompt(kind Kind) string {
	if kind == KindImage {
		return imageThreadPrompt
	}
	return voiceThreadPrompt
}

// ThreadName is the title of the thread opened under a kept post.
func ThreadName(kind Kind, author string) string {
	if kind == KindImage {
		return truncate(fmt.Sprintf("🖼️ %s's PFP suggestion", author), 100)
	}
	return truncate(fmt.Sprintf("🎧 Replies to %s", author), 100)
}

// notify posts a short, self-deleting hint. One per user per channel every 30s
// so a burst of messages does not turn into a burst of notices.
func (g *Guard) notify(s *discordgo.Session, m *discordgo.MessageCreate, kind Kind) {
	key := m.ChannelID + ":" + m.Author.ID
	g.mu.Lock()
	if last, ok := g.lastNotice[key]; ok && time.Since(last) < noticeCooldown {
		g.mu.Unlock()
		return
	}
	g.lastNotice[key] = time.Now()
	g.mu.Unlock()

	content := fmt.Sprintf("<@%s> %s", m.Author.ID, DeletedNotice(kind))
	msg, err := s.ChannelMessageSendComplex(m.ChannelID, &discordgo.MessageSend{
		Content:         content,
		AllowedMentions: &discordgo.MessageAllowedMentions{Users: []string{m.Author.ID}},
	})
	if err != nil {
		return
	}
	time.AfterFunc(noticeTTL, func() {
		_ = s.ChannelMessageDelete(msg.ChannelID, msg.ID)
	})
}

// DeletedNotice is the short hint shown after a message is removed.
func DeletedNotice(kind Kind) string {
	what := "voice messages"
	if kind == KindImage {
		what = "pictures"
	}
	return "please only send " + what + " here 💫 To chat about one, please reply in the thread under it."
}

func isModerator(s *discordgo.Session, m *discordgo.Message) bool {
	if s == nil || s.State == nil || m.Member == nil {
		return false
	}
	perms, err := s.State.MessagePermissions(m)
	if err != nil {
		return false
	}
	return perms&(discordgo.PermissionAdministrator|discordgo.PermissionManageMessages) != 0
}

func displayName(m *discordgo.Message) string {
	if m.Member != nil && strings.TrimSpace(m.Member.Nick) != "" {
		return m.Member.Nick
	}
	if m.Author != nil {
		if strings.TrimSpace(m.Author.GlobalName) != "" {
			return m.Author.GlobalName
		}
		return m.Author.Username
	}
	return "someone"
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

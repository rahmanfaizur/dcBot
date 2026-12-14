package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"

	"github.com/faizur/mybot/internal/ai"
	"github.com/faizur/mybot/internal/store"
)

const (
	colorConfess = 0xC084FC

	confessMaxLen      = 1500
	confessReplyMaxLen = 1000
	confessReplyGap    = 20 * time.Second

	defaultConfessCooldownMin = 10
	defaultConfessMinDays     = 7
)

// Confessions runs anonymous confessions: /confess, anonymous thread replies,
// an AI check that holds risky posts for mods, reports, blocks and logged
// reveals.
type Confessions struct {
	logger *slog.Logger
	st     *store.Store
	ai     *ai.Client

	threadMu  sync.Mutex // one thread per confession, even with racing replies
	replyMu   sync.Mutex
	lastReply map[string]time.Time
}

// NewConfessions returns the confession feature; aiClient may be nil (no AI check).
func NewConfessions(logger *slog.Logger, st *store.Store, aiClient *ai.Client) *Confessions {
	if st == nil {
		return nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Confessions{logger: logger, st: st, ai: aiClient, lastReply: make(map[string]time.Time)}
}

// Start prepares database indexes.
func (c *Confessions) Start() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.st.EnsureConfessIndexes(ctx); err != nil {
		c.logger.Warn("confessions: creating indexes failed", "error", err)
	}
}

// ConfessCommands returns /confess, /confessmod and /confessionsetup.
func ConfessCommands(c *Confessions) []Command {
	if c == nil {
		return nil
	}
	manage := int64(discordgo.PermissionManageServer)
	numberOpt := &discordgo.ApplicationCommandOption{
		Type: discordgo.ApplicationCommandOptionInteger, Name: "number", Description: "Confession number", Required: true, MinValue: ptrFloat(1),
	}
	replyOpt := &discordgo.ApplicationCommandOption{
		Type: discordgo.ApplicationCommandOptionInteger, Name: "reply", Description: "For a reply: its Anonymous # in the thread", MinValue: ptrFloat(1),
	}
	return []Command{
		{
			Definition: &discordgo.ApplicationCommand{
				Name:        "confess",
				Description: "Send an anonymous confession.",
			},
			Handler: c.confessHandler,
		},
		{
			Definition: &discordgo.ApplicationCommand{
				Name:        "confessmod",
				Description: "Confession mod tools (reveal role only).",
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type: discordgo.ApplicationCommandOptionSubCommand, Name: "reveal", Description: "See who sent a confession or reply (logged)",
						Options: []*discordgo.ApplicationCommandOption{
							numberOpt,
							{Type: discordgo.ApplicationCommandOptionString, Name: "reason", Description: "Why you need to know (goes in the mod log)", Required: true, MaxLength: 200},
							replyOpt,
						},
					},
					{
						Type: discordgo.ApplicationCommandOptionSubCommand, Name: "block", Description: "Stop the sender confessing — without seeing who it is",
						Options: []*discordgo.ApplicationCommandOption{numberOpt, replyOpt},
					},
					{
						Type: discordgo.ApplicationCommandOptionSubCommand, Name: "unblock", Description: "Let a blocked sender confess again",
						Options: []*discordgo.ApplicationCommandOption{numberOpt, replyOpt},
					},
				},
			},
			Handler: c.modHandler,
		},
		{
			Definition: &discordgo.ApplicationCommand{
				Name:                     "confessionsetup",
				Description:              "Set up anonymous confessions.",
				DefaultMemberPermissions: &manage,
				Options: []*discordgo.ApplicationCommandOption{
					{Type: discordgo.ApplicationCommandOptionChannel, Name: "channel", Description: "Where confessions are posted", Required: true, ChannelTypes: []discordgo.ChannelType{discordgo.ChannelTypeGuildText}},
					{Type: discordgo.ApplicationCommandOptionChannel, Name: "log_channel", Description: "Private mod channel: held posts, reports, reveal log", Required: true, ChannelTypes: []discordgo.ChannelType{discordgo.ChannelTypeGuildText}},
					{Type: discordgo.ApplicationCommandOptionRole, Name: "reveal_role", Description: "Role that can reveal senders and moderate", Required: true},
					{Type: discordgo.ApplicationCommandOptionRole, Name: "reader_role", Description: "Only this role can read and confess (leave empty to keep current)"},
					{Type: discordgo.ApplicationCommandOptionBoolean, Name: "everyone_can_read", Description: "Remove the reader role limit — everyone can read and confess"},
					{Type: discordgo.ApplicationCommandOptionInteger, Name: "cooldown_minutes", Description: "Minutes between confessions per person (default 10)", MinValue: ptrFloat(0), MaxValue: 1440},
					{Type: discordgo.ApplicationCommandOptionInteger, Name: "min_days", Description: "Days in the server before someone can confess (default 7)", MinValue: ptrFloat(0), MaxValue: 365},
				},
			},
			Handler: c.setupHandler,
		},
	}
}

func ptrFloat(v float64) *float64 { return &v }

func (c *Confessions) config(guildID string) (*store.ConfessConfig, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return c.st.ConfessConfigFor(ctx, guildID)
}

// ---------- eligibility ----------

func memberHasRole(m *discordgo.Member, roleID string) bool {
	if m == nil || roleID == "" {
		return false
	}
	for _, r := range m.Roles {
		if r == roleID {
			return true
		}
	}
	return false
}

func canRead(m *discordgo.Member, cfg *store.ConfessConfig) bool {
	return cfg.ReaderRoleID == "" || memberHasRole(m, cfg.ReaderRoleID) || isConfessAdmin(m)
}

func isConfessAdmin(m *discordgo.Member) bool {
	return m != nil && m.Permissions&(discordgo.PermissionAdministrator|discordgo.PermissionManageServer) != 0
}

// isConfessMod may approve, reject, delete and block — none of which show the sender.
func isConfessMod(m *discordgo.Member, cfg *store.ConfessConfig) bool {
	return memberHasRole(m, cfg.RevealRoleID) || isConfessAdmin(m)
}

// confessWait explains why a member can't confess yet, or returns "".
func confessWait(joined, last, now time.Time, cfg *store.ConfessConfig) string {
	if cfg.MinDays > 0 && !joined.IsZero() {
		if ready := joined.Add(time.Duration(cfg.MinDays) * 24 * time.Hour); now.Before(ready) {
			return fmt.Sprintf("You can confess once you've been in the server %d days — %s.", cfg.MinDays, relativeTime(ready))
		}
	}
	if cfg.CooldownMin > 0 && !last.IsZero() {
		if ready := last.Add(time.Duration(cfg.CooldownMin) * time.Minute); now.Before(ready) {
			return "You can confess again " + relativeTime(ready) + "."
		}
	}
	return ""
}

// checkCanConfess returns a user-facing refusal, or "" when allowed.
func (c *Confessions) checkCanConfess(ctx context.Context, i *discordgo.InteractionCreate, cfg *store.ConfessConfig) string {
	m := i.Member
	if !canRead(m, cfg) {
		return "Confessions here are only for members with the confessions role."
	}
	blocked, err := c.st.ConfessBlocked(ctx, i.GuildID, m.User.ID)
	if err != nil {
		return "Couldn't check that right now — try again in a moment."
	}
	if blocked {
		return "You can't send confessions in this server."
	}
	last, err := c.st.LastConfessionAt(ctx, i.GuildID, m.User.ID)
	if err != nil {
		return "Couldn't check that right now — try again in a moment."
	}
	return confessWait(m.JoinedAt, last, time.Now(), cfg)
}

// ---------- AI check ----------

var (
	confessMentionRe = regexp.MustCompile(`<@[!&]?\d+>|@everyone|@here`)
	confessLinkRe    = regexp.MustCompile(`(?i)https?://|discord\.gg/|www\.`)
	confessPhoneRe   = regexp.MustCompile(`\+?\d[\d\s-]{8,}\d`)
)

// confessRuleHold catches what never needs the AI: pings, links, phone numbers.
func confessRuleHold(text string) string {
	switch {
	case confessMentionRe.MatchString(text):
		return "mentions someone"
	case confessLinkRe.MatchString(text):
		return "contains a link"
	case confessPhoneRe.MatchString(text):
		return "looks like it has a phone number"
	}
	return ""
}

const confessModerationPrompt = `You screen anonymous confessions for a small Discord server of friends before they are posted publicly.
Hold a confession for human review ONLY if it:
- names, describes or points at a specific real person (a name, nickname, username, or details that identify someone in the server) — including crushes;
- insults, bullies, threatens or harasses anyone;
- contains slurs or hate against a group;
- shares personal info (address, school, workplace, phone, socials, real full name) about anyone;
- is sexually explicit.
Everything else posts: feelings, secrets, opinions, jokes, swearing, sadness. Do not hold for mental health topics.
Reply with JSON only: {"hold": true|false, "reason": "<5-8 words, only when hold>"}`

// moderate decides whether text posts now. hold is "" to post, else why it's held.
func (c *Confessions) moderate(ctx context.Context, text string) string {
	if why := confessRuleHold(text); why != "" {
		return why
	}
	if c.ai == nil || !c.ai.Enabled() {
		return ""
	}
	aiCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	for attempt := 0; attempt < 2; attempt++ {
		raw, err := c.ai.ChatJSON(aiCtx, confessModerationPrompt, "Confession:\n\"\"\"\n"+text+"\n\"\"\"", 300, 0)
		if err != nil {
			c.logger.Warn("confessions: AI check failed", "error", err)
			break
		}
		if hold, why, ok := parseConfessVerdict(raw); ok {
			if hold {
				return why
			}
			return ""
		}
	}
	return "AI check unavailable"
}

func parseConfessVerdict(raw string) (hold bool, why string, ok bool) {
	body, err := ai.ExtractJSON(raw)
	if err != nil {
		return false, "", false
	}
	var v struct {
		Hold   *bool  `json:"hold"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal([]byte(body), &v) != nil || v.Hold == nil {
		return false, "", false
	}
	why = strings.TrimSpace(v.Reason)
	if *v.Hold && why == "" {
		why = "flagged by the AI check"
	}
	return *v.Hold, truncateRunes(why, 80), true
}

// ---------- /confess ----------

func (c *Confessions) confessHandler(_ context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
	if i.GuildID == "" || i.Member == nil || i.Member.User == nil {
		return respondEphemeral(s, i, "Confessions work in servers.")
	}
	cfg, err := c.config(i.GuildID)
	if errors.Is(err, store.ErrNotFound) {
		return respondEphemeral(s, i, "Confessions aren't set up here yet — an admin can run `/confessionsetup`.")
	}
	if err != nil {
		return respondEphemeral(s, i, "Couldn't reach the confession box — try again in a moment.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if msg := c.checkCanConfess(ctx, i, cfg); msg != "" {
		return respondEphemeral(s, i, msg)
	}
	return s.InteractionRespond(i.Interaction, confessModal("cf:m:new", "Anonymous confession", "Your confession", "Nobody will see who sent this.", confessMaxLen))
}

func confessModal(customID, title, label, placeholder string, maxLen int) *discordgo.InteractionResponse {
	return &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: customID,
			Title:    title,
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{Components: []discordgo.MessageComponent{
					discordgo.TextInput{
						CustomID: "text", Label: label, Style: discordgo.TextInputParagraph,
						Placeholder: placeholder, Required: true, MinLength: 2, MaxLength: maxLen,
					},
				}},
			},
		},
	}
}

func modalText(i *discordgo.InteractionCreate) string {
	for _, row := range i.ModalSubmitData().Components {
		r, ok := row.(*discordgo.ActionsRow)
		if !ok {
			continue
		}
		for _, comp := range r.Components {
			if ti, ok := comp.(*discordgo.TextInput); ok && ti.CustomID == "text" {
				return strings.TrimSpace(ti.Value)
			}
		}
	}
	return ""
}

func (c *Confessions) submitConfession(s *discordgo.Session, i *discordgo.InteractionCreate) error {
	text := modalText(i)
	if text == "" || i.Member == nil || i.Member.User == nil {
		return respondEphemeral(s, i, "That confession was empty.")
	}
	if err := deferEphemeral(s, i); err != nil {
		return err
	}
	cfg, err := c.config(i.GuildID)
	if err != nil {
		return editDeferredEphemeral(s, i, "Confessions aren't set up here.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if msg := c.checkCanConfess(ctx, i, cfg); msg != "" {
		return editDeferredEphemeral(s, i, msg)
	}

	conf := &store.Confession{
		GuildID: i.GuildID, Kind: store.ConfessKindPost, AuthorID: i.Member.User.ID,
		Text: truncateRunes(text, confessMaxLen), Status: store.ConfessHeld,
	}
	conf.HoldWhy = c.moderate(ctx, conf.Text)
	if err := c.st.InsertConfession(ctx, conf); err != nil {
		c.logger.Warn("confessions: saving failed", "error", err)
		return editDeferredEphemeral(s, i, "Couldn't send that — try again in a moment.")
	}
	if conf.HoldWhy != "" {
		c.sendHeld(s, cfg, conf)
	} else if err := c.publishConfession(ctx, s, cfg, conf); err != nil {
		c.logger.Warn("confessions: posting failed", "error", err)
		conf.HoldWhy = "couldn't post automatically"
		c.sendHeld(s, cfg, conf)
	}
	return editDeferredEphemeral(s, i, "✅ Sent!")
}

// publishConfession numbers a confession and posts it publicly.
func (c *Confessions) publishConfession(ctx context.Context, s *discordgo.Session, cfg *store.ConfessConfig, conf *store.Confession) error {
	num, err := c.st.NextConfessionNum(ctx, conf.GuildID)
	if err != nil {
		return err
	}
	msg, err := s.ChannelMessageSendComplex(cfg.ChannelID, &discordgo.MessageSend{
		Embeds:          []*discordgo.MessageEmbed{confessionEmbed(num, conf.Text)},
		Components:      confessionButtons(conf.ID.Hex()),
		AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}},
	})
	if err != nil {
		return err
	}
	conf.Num, conf.MsgID, conf.Status = num, msg.ID, store.ConfessPosted
	return c.st.UpdateConfession(ctx, conf.ID, bson.M{"num": num, "msg_id": msg.ID, "status": store.ConfessPosted})
}

func confessionEmbed(num int, text string) *discordgo.MessageEmbed {
	return &discordgo.MessageEmbed{
		Color:       colorConfess,
		Author:      &discordgo.MessageEmbedAuthor{Name: fmt.Sprintf("Anonymous Confession #%d", num)},
		Description: text,
		Footer:      &discordgo.MessageEmbedFooter{Text: "Send your own with /confess"},
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}
}

func confessionButtons(id string) []discordgo.MessageComponent {
	return []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		discordgo.Button{CustomID: "cf:reply:" + id, Label: "Reply anonymously", Style: discordgo.PrimaryButton, Emoji: &discordgo.ComponentEmoji{Name: "💬"}},
		discordgo.Button{CustomID: "cf:report:" + id, Label: "Report", Style: discordgo.SecondaryButton, Emoji: &discordgo.ComponentEmoji{Name: "🚩"}},
	}}}
}

// ---------- replies ----------

func (c *Confessions) openReply(s *discordgo.Session, i *discordgo.InteractionCreate, postID primitive.ObjectID) error {
	cfg, err := c.config(i.GuildID)
	if err != nil || i.Member == nil || i.Member.User == nil {
		return respondEphemeral(s, i, "Confessions aren't set up here.")
	}
	if !canRead(i.Member, cfg) {
		return respondEphemeral(s, i, "Replies are only for members with the confessions role.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if blocked, _ := c.st.ConfessBlocked(ctx, i.GuildID, i.Member.User.ID); blocked {
		return respondEphemeral(s, i, "You can't reply to confessions in this server.")
	}
	post, err := c.st.ConfessionByID(ctx, postID)
	if err != nil || post.Status != store.ConfessPosted {
		return respondEphemeral(s, i, "That confession isn't available anymore.")
	}
	return s.InteractionRespond(i.Interaction, confessModal("cf:m:reply:"+postID.Hex(),
		fmt.Sprintf("Reply to Confession #%d", post.Num), "Your anonymous reply", "Posted in the thread as Anonymous #…", confessReplyMaxLen))
}

func (c *Confessions) replyTooSoon(userID string) bool {
	c.replyMu.Lock()
	defer c.replyMu.Unlock()
	now := time.Now()
	if last, ok := c.lastReply[userID]; ok && now.Sub(last) < confessReplyGap {
		return true
	}
	c.lastReply[userID] = now
	for id, t := range c.lastReply {
		if now.Sub(t) > time.Hour {
			delete(c.lastReply, id)
		}
	}
	return false
}

func (c *Confessions) submitReply(s *discordgo.Session, i *discordgo.InteractionCreate, postID primitive.ObjectID) error {
	text := modalText(i)
	if text == "" || i.Member == nil || i.Member.User == nil {
		return respondEphemeral(s, i, "That reply was empty.")
	}
	if c.replyTooSoon(i.Member.User.ID) {
		return respondEphemeral(s, i, "Slow down a little — you can reply again in a few seconds.")
	}
	if err := deferEphemeral(s, i); err != nil {
		return err
	}
	cfg, err := c.config(i.GuildID)
	if err != nil {
		return editDeferredEphemeral(s, i, "Confessions aren't set up here.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if blocked, _ := c.st.ConfessBlocked(ctx, i.GuildID, i.Member.User.ID); blocked || !canRead(i.Member, cfg) {
		return editDeferredEphemeral(s, i, "You can't reply to confessions in this server.")
	}
	post, err := c.st.ConfessionByID(ctx, postID)
	if err != nil || post.Status != store.ConfessPosted {
		return editDeferredEphemeral(s, i, "That confession isn't available anymore.")
	}
	anon, err := c.st.ReplierNumber(ctx, postID, i.Member.User.ID)
	if err != nil {
		return editDeferredEphemeral(s, i, "Couldn't send that — try again in a moment.")
	}
	reply := &store.Confession{
		GuildID: i.GuildID, Kind: store.ConfessKindReply, Num: post.Num, Anon: anon,
		AuthorID: i.Member.User.ID, Text: truncateRunes(text, confessReplyMaxLen), Status: store.ConfessHeld,
	}
	reply.HoldWhy = c.moderate(ctx, reply.Text)
	if err := c.st.InsertConfession(ctx, reply); err != nil {
		return editDeferredEphemeral(s, i, "Couldn't send that — try again in a moment.")
	}
	if reply.HoldWhy != "" {
		c.sendHeld(s, cfg, reply)
	} else if err := c.publishReply(ctx, s, cfg, post, reply); err != nil {
		c.logger.Warn("confessions: posting reply failed", "error", err)
		reply.HoldWhy = "couldn't post automatically"
		c.sendHeld(s, cfg, reply)
	}
	return editDeferredEphemeral(s, i, "✅ Sent!")
}

func replyName(anon int) string {
	if anon == 0 {
		return "OP (the confessor)"
	}
	return fmt.Sprintf("Anonymous #%d", anon)
}

// ensureThread returns the confession's reply thread, creating it once.
func (c *Confessions) ensureThread(ctx context.Context, s *discordgo.Session, cfg *store.ConfessConfig, postID primitive.ObjectID) (*store.Confession, error) {
	c.threadMu.Lock()
	defer c.threadMu.Unlock()
	post, err := c.st.ConfessionByID(ctx, postID)
	if err != nil {
		return nil, err
	}
	if post.ThreadID != "" {
		return post, nil
	}
	th, err := s.MessageThreadStartComplex(cfg.ChannelID, post.MsgID, &discordgo.ThreadStart{
		Name: fmt.Sprintf("Confession #%d replies", post.Num), AutoArchiveDuration: 10080,
	})
	if err != nil {
		return nil, err
	}
	post.ThreadID = th.ID
	return post, c.st.UpdateConfession(ctx, post.ID, bson.M{"thread_id": th.ID})
}

func (c *Confessions) publishReply(ctx context.Context, s *discordgo.Session, cfg *store.ConfessConfig, post, reply *store.Confession) error {
	post, err := c.ensureThread(ctx, s, cfg, post.ID)
	if err != nil {
		return err
	}
	color := 0x94A3B8
	if reply.Anon == 0 {
		color = colorConfess
	}
	msg, err := s.ChannelMessageSendComplex(post.ThreadID, &discordgo.MessageSend{
		Embeds: []*discordgo.MessageEmbed{{
			Color:       color,
			Author:      &discordgo.MessageEmbedAuthor{Name: replyName(reply.Anon)},
			Description: reply.Text,
		}},
		Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{CustomID: "cf:reply:" + post.ID.Hex(), Label: "Reply", Style: discordgo.SecondaryButton, Emoji: &discordgo.ComponentEmoji{Name: "💬"}},
			discordgo.Button{CustomID: "cf:report:" + reply.ID.Hex(), Label: "Report", Style: discordgo.SecondaryButton, Emoji: &discordgo.ComponentEmoji{Name: "🚩"}},
		}}},
		AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}},
	})
	if err != nil {
		return err
	}
	reply.MsgID, reply.ThreadID, reply.Status = msg.ID, post.ThreadID, store.ConfessPosted
	return c.st.UpdateConfession(ctx, reply.ID, bson.M{"msg_id": msg.ID, "thread_id": post.ThreadID, "status": store.ConfessPosted})
}

// ---------- mod log ----------

func itemLabel(conf *store.Confession) string {
	switch {
	case conf.Kind == store.ConfessKindReply:
		return fmt.Sprintf("Reply (%s) on Confession #%d", replyName(conf.Anon), conf.Num)
	case conf.Num > 0:
		return fmt.Sprintf("Confession #%d", conf.Num)
	default:
		return "New confession"
	}
}

func logSend(s *discordgo.Session, cfg *store.ConfessConfig, data *discordgo.MessageSend) {
	data.AllowedMentions = &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
	if _, err := s.ChannelMessageSendComplex(cfg.LogChannelID, data); err != nil {
		slog.Warn("confessions: mod log post failed", "error", err)
	}
}

func logLine(s *discordgo.Session, cfg *store.ConfessConfig, line string) {
	logSend(s, cfg, &discordgo.MessageSend{Content: line})
}

// sendHeld puts an item in the mod queue. The sender is never shown.
func (c *Confessions) sendHeld(s *discordgo.Session, cfg *store.ConfessConfig, conf *store.Confession) {
	id := conf.ID.Hex()
	logSend(s, cfg, &discordgo.MessageSend{
		Embeds: []*discordgo.MessageEmbed{{
			Color:       colorLoading,
			Author:      &discordgo.MessageEmbedAuthor{Name: "🕒 HELD FOR REVIEW · " + strings.ToUpper(itemLabel(conf))},
			Description: conf.Text,
			Footer:      &discordgo.MessageEmbedFooter{Text: "Why: " + conf.HoldWhy + " · the sender is hidden"},
		}},
		Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{CustomID: "cf:ok:" + id, Label: "Approve", Style: discordgo.SuccessButton},
			discordgo.Button{CustomID: "cf:no:" + id, Label: "Reject", Style: discordgo.DangerButton},
			discordgo.Button{CustomID: "cf:block:" + id, Label: "Reject & block sender", Style: discordgo.SecondaryButton},
		}}},
	})
}

func (c *Confessions) jumpLink(guildID string, conf *store.Confession, cfg *store.ConfessConfig) string {
	channel := cfg.ChannelID
	if conf.Kind == store.ConfessKindReply {
		channel = conf.ThreadID
	}
	if conf.MsgID == "" || channel == "" {
		return ""
	}
	return fmt.Sprintf("https://discord.com/channels/%s/%s/%s", guildID, channel, conf.MsgID)
}

// ---------- components ----------

// HandleComponent handles every "cf:" button and modal.
func (c *Confessions) HandleComponent(s *discordgo.Session, i *discordgo.InteractionCreate) (bool, error) {
	if c == nil {
		return false, nil
	}
	var id string
	switch i.Type {
	case discordgo.InteractionMessageComponent:
		id = i.MessageComponentData().CustomID
	case discordgo.InteractionModalSubmit:
		id = i.ModalSubmitData().CustomID
	default:
		return false, nil
	}
	if !strings.HasPrefix(id, "cf:") {
		return false, nil
	}
	if i.GuildID == "" || i.Member == nil || i.Member.User == nil {
		return true, respondEphemeral(s, i, "Confessions work in servers.")
	}
	parts := strings.Split(id, ":")
	if id == "cf:m:new" {
		return true, c.submitConfession(s, i)
	}
	if len(parts) < 3 {
		return true, nil
	}
	oid, err := primitive.ObjectIDFromHex(parts[len(parts)-1])
	if err != nil {
		return true, respondEphemeral(s, i, "That button has expired.")
	}
	switch {
	case len(parts) == 4 && parts[1] == "m" && parts[2] == "reply":
		return true, c.submitReply(s, i, oid)
	case parts[1] == "reply":
		return true, c.openReply(s, i, oid)
	case parts[1] == "report":
		return true, c.report(s, i, oid)
	case parts[1] == "ok", parts[1] == "no", parts[1] == "block", parts[1] == "del":
		return true, c.modButton(s, i, parts[1], oid)
	}
	return true, nil
}

func (c *Confessions) report(s *discordgo.Session, i *discordgo.InteractionCreate, id primitive.ObjectID) error {
	cfg, err := c.config(i.GuildID)
	if err != nil {
		return respondEphemeral(s, i, "Confessions aren't set up here.")
	}
	if !canRead(i.Member, cfg) {
		return respondEphemeral(s, i, "Only members with the confessions role can report.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conf, err := c.st.ConfessionByID(ctx, id)
	if err != nil || conf.Status != store.ConfessPosted {
		return respondEphemeral(s, i, "That's already been removed.")
	}
	count, isNew, err := c.st.AddReporter(ctx, id, i.Member.User.ID)
	if err != nil {
		return respondEphemeral(s, i, "Couldn't send the report — try again in a moment.")
	}
	if !isNew {
		return respondEphemeral(s, i, "You've already reported this — the mods have it.")
	}
	plural := "report"
	if count != 1 {
		plural = "reports"
	}
	desc := conf.Text
	if link := c.jumpLink(i.GuildID, conf, cfg); link != "" {
		desc += "\n\n[Jump to it](" + link + ")"
	}
	hexID := id.Hex()
	logSend(s, cfg, &discordgo.MessageSend{
		Embeds: []*discordgo.MessageEmbed{{
			Color:       colorError,
			Author:      &discordgo.MessageEmbedAuthor{Name: fmt.Sprintf("🚩 REPORTED · %s · %d %s", strings.ToUpper(itemLabel(conf)), count, plural)},
			Description: desc,
			Footer:      &discordgo.MessageEmbedFooter{Text: "Reporter and sender are hidden"},
		}},
		Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{CustomID: "cf:del:" + hexID, Label: "Delete", Style: discordgo.DangerButton},
			discordgo.Button{CustomID: "cf:block:" + hexID, Label: "Delete & block sender", Style: discordgo.SecondaryButton},
		}}},
	})
	return respondEphemeral(s, i, "🚩 Reported to the mods anonymously — thanks.")
}

func (c *Confessions) modButton(s *discordgo.Session, i *discordgo.InteractionCreate, action string, id primitive.ObjectID) error {
	cfg, err := c.config(i.GuildID)
	if err != nil {
		return respondEphemeral(s, i, "Confessions aren't set up here.")
	}
	if !isConfessMod(i.Member, cfg) {
		return respondEphemeral(s, i, "Only confession mods can do that.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	mod := i.Member.User.ID

	conf, err := c.st.ConfessionByID(ctx, id)
	if err != nil {
		return respondEphemeral(s, i, "Couldn't find that one anymore.")
	}

	var outcome string
	switch {
	case action == "ok" && conf.Status == store.ConfessHeld:
		claimed, ok, err := c.st.ClaimHeld(ctx, id, store.ConfessPosted)
		if err != nil || !ok {
			return respondEphemeral(s, i, "Another mod already handled this.")
		}
		if err := c.publishItem(ctx, s, cfg, claimed); err != nil {
			_ = c.st.UpdateConfession(ctx, id, bson.M{"status": store.ConfessHeld})
			return respondEphemeral(s, i, "Couldn't post it — check my permissions in the confessions channel, then try again.")
		}
		outcome = fmt.Sprintf("✅ Approved by <@%s> → %s", mod, itemLabel(claimed))
		if link := c.jumpLink(i.GuildID, claimed, cfg); link != "" {
			outcome += " · [jump](" + link + ")"
		}
	case (action == "no" || action == "block") && conf.Status == store.ConfessHeld:
		if _, ok, err := c.st.ClaimHeld(ctx, id, store.ConfessRejected); err != nil || !ok {
			return respondEphemeral(s, i, "Another mod already handled this.")
		}
		outcome = fmt.Sprintf("❌ Rejected by <@%s>", mod)
	case (action == "del" || action == "block") && conf.Status == store.ConfessPosted:
		c.deletePosted(ctx, s, cfg, conf)
		outcome = fmt.Sprintf("🗑️ Deleted by <@%s>", mod)
	case action == "block":
		outcome = ""
	default:
		return respondUpdateLog(s, i, "Already handled.")
	}

	if action == "block" {
		if err := c.st.SetConfessBlock(ctx, i.GuildID, conf.AuthorID, true); err != nil {
			return respondEphemeral(s, i, "Couldn't block the sender — try again.")
		}
		if outcome != "" {
			outcome += " · "
		}
		outcome += "⛔ sender blocked (identity not shown)"
		c.logger.Info("confessions: sender blocked", "guild_id", i.GuildID, "item", itemLabel(conf))
	}
	return respondUpdateLog(s, i, outcome)
}

// publishItem posts an approved confession or reply.
func (c *Confessions) publishItem(ctx context.Context, s *discordgo.Session, cfg *store.ConfessConfig, conf *store.Confession) error {
	if conf.Kind == store.ConfessKindPost {
		return c.publishConfession(ctx, s, cfg, conf)
	}
	post, err := c.st.ConfessionByNum(ctx, conf.GuildID, conf.Num, 0)
	if err != nil || post.Status != store.ConfessPosted {
		return fmt.Errorf("parent confession is gone")
	}
	return c.publishReply(ctx, s, cfg, post, conf)
}

func (c *Confessions) deletePosted(ctx context.Context, s *discordgo.Session, cfg *store.ConfessConfig, conf *store.Confession) {
	channel := cfg.ChannelID
	if conf.Kind == store.ConfessKindReply {
		channel = conf.ThreadID
	}
	if conf.MsgID != "" {
		if err := s.ChannelMessageDelete(channel, conf.MsgID); err != nil {
			c.logger.Warn("confessions: delete failed", "error", err)
		}
	}
	if conf.Kind == store.ConfessKindPost && conf.ThreadID != "" {
		if _, err := s.ChannelDelete(conf.ThreadID); err != nil {
			locked, archived := true, true
			_, _ = s.ChannelEditComplex(conf.ThreadID, &discordgo.ChannelEdit{Locked: &locked, Archived: &archived})
		}
	}
	_ = c.st.UpdateConfession(ctx, conf.ID, bson.M{"status": store.ConfessDeleted})
}

// respondUpdateLog replaces the log message's buttons with the outcome.
func respondUpdateLog(s *discordgo.Session, i *discordgo.InteractionCreate, outcome string) error {
	var embeds []*discordgo.MessageEmbed
	if i.Message != nil {
		embeds = i.Message.Embeds
	}
	return s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Content:         outcome,
			Embeds:          embeds,
			Components:      []discordgo.MessageComponent{},
			AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}},
		},
	})
}

// ---------- /confessmod ----------

func (c *Confessions) modHandler(_ context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
	if i.GuildID == "" || i.Member == nil || i.Member.User == nil {
		return respondEphemeral(s, i, "Use this in a server.")
	}
	cfg, err := c.config(i.GuildID)
	if err != nil {
		return respondEphemeral(s, i, "Confessions aren't set up here.")
	}
	data := i.ApplicationCommandData()
	if len(data.Options) == 0 {
		return respondEphemeral(s, i, "Pick reveal, block or unblock.")
	}
	sub := data.Options[0]
	var num, anon int
	var reason string
	for _, o := range sub.Options {
		switch o.Name {
		case "number":
			num = int(o.IntValue())
		case "reply":
			anon = int(o.IntValue())
		case "reason":
			reason = strings.TrimSpace(o.StringValue())
		}
	}
	if sub.Name == "reveal" {
		if !memberHasRole(i.Member, cfg.RevealRoleID) {
			return respondEphemeral(s, i, fmt.Sprintf("Only members with <@&%s> can reveal senders.", cfg.RevealRoleID))
		}
	} else if !isConfessMod(i.Member, cfg) {
		return respondEphemeral(s, i, "Only confession mods can do that.")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conf, err := c.st.ConfessionByNum(ctx, i.GuildID, num, anon)
	if err != nil {
		if anon > 0 {
			return respondEphemeral(s, i, fmt.Sprintf("No reply from Anonymous #%d on Confession #%d.", anon, num))
		}
		return respondEphemeral(s, i, fmt.Sprintf("No Confession #%d.", num))
	}
	label := itemLabel(conf)
	mod := i.Member.User.ID

	switch sub.Name {
	case "reveal":
		logLine(s, cfg, fmt.Sprintf("👁️ <@%s> revealed the sender of **%s** — reason: %s", mod, label, escapeName(reason)))
		c.logger.Info("confessions: sender revealed", "guild_id", i.GuildID, "item", label, "by", mod)
		name := conf.AuthorID
		if u, err := s.User(conf.AuthorID); err == nil {
			name = u.Username
		}
		return respondEphemeral(s, i, fmt.Sprintf("**%s** was sent by <@%s> (`%s`).\nThis reveal was logged in <#%s>.", label, conf.AuthorID, escapeName(name), cfg.LogChannelID))
	case "block", "unblock":
		block := sub.Name == "block"
		if err := c.st.SetConfessBlock(ctx, i.GuildID, conf.AuthorID, block); err != nil {
			return respondEphemeral(s, i, "Couldn't save that — try again.")
		}
		verb := "blocked"
		if !block {
			verb = "unblocked"
		}
		logLine(s, cfg, fmt.Sprintf("⛔ <@%s> %s the sender of **%s** (identity not shown)", mod, verb, label))
		return respondEphemeral(s, i, fmt.Sprintf("Done — the sender of **%s** is %s. You weren't shown who it is.", label, verb))
	}
	return respondEphemeral(s, i, "Unknown option.")
}

// ---------- /confessionsetup ----------

func (c *Confessions) setupHandler(_ context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
	if i.GuildID == "" {
		return respondEphemeral(s, i, "Run this in a server.")
	}
	if err := deferEphemeral(s, i); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cfg := store.ConfessConfig{GuildID: i.GuildID, CooldownMin: defaultConfessCooldownMin, MinDays: defaultConfessMinDays}
	if old, err := c.st.ConfessConfigFor(ctx, i.GuildID); err == nil {
		cfg = *old
	} else if !errors.Is(err, store.ErrNotFound) {
		return editDeferredEphemeral(s, i, "Couldn't load the current setup — try again.")
	}
	oldReader := cfg.ReaderRoleID
	everyone := false
	for _, opt := range i.ApplicationCommandData().Options {
		switch opt.Name {
		case "channel":
			cfg.ChannelID = opt.ChannelValue(nil).ID
		case "log_channel":
			cfg.LogChannelID = opt.ChannelValue(nil).ID
		case "reveal_role":
			cfg.RevealRoleID = opt.RoleValue(nil, i.GuildID).ID
		case "reader_role":
			cfg.ReaderRoleID = opt.RoleValue(nil, i.GuildID).ID
		case "everyone_can_read":
			everyone = opt.BoolValue()
		case "cooldown_minutes":
			cfg.CooldownMin = int(opt.IntValue())
		case "min_days":
			cfg.MinDays = int(opt.IntValue())
		}
	}
	if everyone {
		cfg.ReaderRoleID = ""
	}
	if cfg.ChannelID == cfg.LogChannelID {
		return editDeferredEphemeral(s, i, "The log channel must be a different, private channel.")
	}
	if cfg.ReaderRoleID == i.GuildID {
		cfg.ReaderRoleID = "" // @everyone picked as reader role
	}
	if err := c.st.SaveConfessConfig(ctx, cfg); err != nil {
		c.logger.Warn("confessions: saving setup failed", "error", err)
		return editDeferredEphemeral(s, i, "Couldn't save the setup — try again in a moment.")
	}

	var out strings.Builder
	fmt.Fprintf(&out, "**Confessions on** — posting in <#%s>, mod log in <#%s>.\n", cfg.ChannelID, cfg.LogChannelID)
	fmt.Fprintf(&out, "Reveal role: <@&%s> · ", cfg.RevealRoleID)
	if cfg.ReaderRoleID != "" {
		fmt.Fprintf(&out, "Readers: only <@&%s>\n", cfg.ReaderRoleID)
	} else {
		out.WriteString("Readers: everyone\n")
	}
	fmt.Fprintf(&out, "Cooldown: **%d min** · Must be in the server: **%d days**\n", cfg.CooldownMin, cfg.MinDays)
	out.WriteString("\n**Channel permissions**\n")
	out.WriteString(c.applyConfessPerms(s, i.GuildID, cfg, oldReader))
	out.WriteString(confessLogCheck(s, i.GuildID, cfg.LogChannelID))
	return editDeferredEphemeral(s, i, out.String())
}

const (
	confessMemberDeny = discordgo.PermissionSendMessages | discordgo.PermissionSendMessagesInThreads |
		discordgo.PermissionCreatePublicThreads | discordgo.PermissionCreatePrivateThreads
	confessReadAllow = discordgo.PermissionViewChannel | discordgo.PermissionReadMessageHistory
	confessBotAllow  = discordgo.PermissionViewChannel | discordgo.PermissionReadMessageHistory | discordgo.PermissionSendMessages |
		discordgo.PermissionEmbedLinks | discordgo.PermissionCreatePublicThreads | discordgo.PermissionSendMessagesInThreads
)

func currentOverwrite(ch *discordgo.Channel, id string) (allow, deny int64) {
	if ch == nil {
		return 0, 0
	}
	for _, ow := range ch.PermissionOverwrites {
		if ow.ID == id {
			return ow.Allow, ow.Deny
		}
	}
	return 0, 0
}

// mergeOverwrite adds allow/deny bits to an existing overwrite without
// dropping anything else that was set on it.
func mergeOverwrite(oldAllow, oldDeny, allow, deny, clear int64) (int64, int64) {
	newAllow := (oldAllow | allow) &^ deny &^ clear
	newDeny := (oldDeny | deny) &^ allow &^ clear
	return newAllow, newDeny
}

// applyConfessPerms makes the confession channel bot-only for posting (people
// confess and reply through the bot), and private to the reader role if set.
// Existing overwrites are merged, never replaced.
func (c *Confessions) applyConfessPerms(s *discordgo.Session, guildID string, cfg store.ConfessConfig, oldReader string) string {
	ch, err := s.Channel(cfg.ChannelID)
	if err != nil {
		return "⚠️ Couldn't read the confessions channel.\n"
	}
	var out strings.Builder
	set := func(label, id string, kind discordgo.PermissionOverwriteType, allow, deny, clear int64) {
		oa, od := currentOverwrite(ch, id)
		na, nd := mergeOverwrite(oa, od, allow, deny, clear)
		if na == oa && nd == od {
			fmt.Fprintf(&out, "✅ %s already set\n", label)
			return
		}
		if err := s.ChannelPermissionSet(cfg.ChannelID, id, kind, na, nd); err != nil {
			fmt.Fprintf(&out, "⚠️ %s — couldn't set (I need **Manage Roles** / **Manage Channel** there)\n", label)
			return
		}
		fmt.Fprintf(&out, "✅ %s\n", label)
	}

	if bot := botUserID(s); bot != "" {
		set("I can post, embed and open reply threads", bot, discordgo.PermissionOverwriteTypeMember, confessBotAllow, 0, 0)
	}
	if cfg.ReaderRoleID != "" {
		set("@everyone can't see the channel", guildID, discordgo.PermissionOverwriteTypeRole, 0, discordgo.PermissionViewChannel|confessMemberDeny, 0)
		set("Reader role can read (but not type) there", cfg.ReaderRoleID, discordgo.PermissionOverwriteTypeRole, confessReadAllow, confessMemberDeny, 0)
	} else {
		clear := int64(0)
		if oldReader != "" {
			clear = discordgo.PermissionViewChannel // reopen what a reader role closed
		}
		set("Everyone can read, nobody types there directly", guildID, discordgo.PermissionOverwriteTypeRole, 0, confessMemberDeny, clear)
	}
	return out.String()
}

// confessLogCheck warns when the mod log isn't private or the bot can't post there.
func confessLogCheck(s *discordgo.Session, guildID, logID string) string {
	var out strings.Builder
	if perms, err := s.UserChannelPermissions(botUserID(s), logID); err != nil || perms&(discordgo.PermissionViewChannel|discordgo.PermissionSendMessages|discordgo.PermissionEmbedLinks) != discordgo.PermissionViewChannel|discordgo.PermissionSendMessages|discordgo.PermissionEmbedLinks {
		out.WriteString("⚠️ I can't post in the log channel — give me View, Send and Embed Links there.\n")
	} else {
		out.WriteString("✅ I can post in the log channel\n")
	}
	ch, err := s.Channel(logID)
	if err == nil {
		allow, deny := currentOverwrite(ch, guildID)
		everyoneSees := deny&discordgo.PermissionViewChannel == 0
		if g, gerr := s.State.Guild(guildID); gerr == nil && allow&discordgo.PermissionViewChannel == 0 {
			for _, r := range g.Roles {
				if r.ID == guildID && r.Permissions&discordgo.PermissionViewChannel == 0 {
					everyoneSees = false
				}
			}
		}
		if everyoneSees {
			out.WriteString("⚠️ Everyone can see the log channel — make it private to your mods.\n")
		} else {
			out.WriteString("✅ Log channel is private\n")
		}
	}
	return out.String()
}

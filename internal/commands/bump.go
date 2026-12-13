package commands

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/faizur/mybot/internal/store"
)

const (
	// disboardBotID is DISBOARD's public application/user ID. Matching on it
	// (not the display name) keeps working if the server renames the bot.
	disboardBotID = "302050872383242240"
	bumpCooldown  = 2 * time.Hour
	bumpRoleBtnID = "bump:role"
)

// ist is used for "this month" on the leaderboard (fixed zone: no tzdata needed).
var ist = time.FixedZone("IST", 5*3600+1800)

// BumpReminder pings a role when DISBOARD's 2-hour bump cooldown ends.
// The bot never bumps itself: bots can't run other bots' commands, and
// automating a user account to do it breaks Discord's terms.
type BumpReminder struct {
	logger *slog.Logger
	st     *store.Store

	mu      sync.Mutex
	session *discordgo.Session
	cfgs    map[string]*store.BumpConfig
	timers  map[string]*time.Timer
}

// NewBumpReminder needs MongoDB; it returns nil without a store.
func NewBumpReminder(logger *slog.Logger, st *store.Store) *BumpReminder {
	if st == nil {
		return nil
	}
	return &BumpReminder{
		logger: logger,
		st:     st,
		cfgs:   make(map[string]*store.BumpConfig),
		timers: make(map[string]*time.Timer),
	}
}

// Start loads saved setups, re-arms timers and catches up on bumps missed
// while the bot was offline.
func (b *BumpReminder) Start(s *discordgo.Session) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.session = s
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfgs, err := b.st.BumpConfigs(ctx)
	if err != nil {
		b.logger.Warn("bump reminder: loading setups failed", "error", err)
		return
	}
	for _, cfg := range cfgs {
		c := cfg
		b.mu.Lock()
		b.cfgs[c.GuildID] = &c
		b.mu.Unlock()
		b.backfill(s, c.GuildID)
		b.schedule(c.GuildID)
		b.importHistory(s, c.GuildID)
	}
	if len(cfgs) > 0 {
		b.logger.Info("bump reminder enabled", "guilds", len(cfgs))
	}
}

// bumpDone reports whether m is DISBOARD's successful-bump reply and who ran /bump.
func bumpDone(m *discordgo.Message) (userID, name string, ok bool) {
	if m == nil || m.Author == nil || m.Author.ID != disboardBotID {
		return "", "", false
	}
	text := strings.ToLower(m.Content)
	for _, e := range m.Embeds {
		if e != nil {
			text += " " + strings.ToLower(e.Title+" "+e.Description)
		}
	}
	if !strings.Contains(text, "bump done") {
		return "", "", false
	}
	if m.Interaction != nil && m.Interaction.User != nil {
		u := m.Interaction.User
		return u.ID, displayName(m.Interaction.Member, u), true
	}
	return "", "", true
}

// HandleMessage watches for DISBOARD's "Bump done!" in any channel of a
// configured guild. It never consumes the message.
func (b *BumpReminder) HandleMessage(s *discordgo.Session, m *discordgo.MessageCreate) {
	if b == nil || m == nil || m.Message == nil {
		return
	}
	uid, name, ok := bumpDone(m.Message)
	if !ok {
		return
	}
	b.onBump(s, m.GuildID, uid, name, m.Timestamp, m.ID)
}

func (b *BumpReminder) onBump(s *discordgo.Session, guildID, userID, name string, at time.Time, msgID string) {
	b.mu.Lock()
	cfg := b.cfgs[guildID]
	if cfg == nil || !at.After(cfg.LastBumpAt) {
		b.mu.Unlock()
		return
	}
	oldReminder := cfg.ReminderMsgID
	cfg.LastBumpAt = at
	cfg.LastBumperID = userID
	cfg.NextAt = at.Add(bumpCooldown)
	cfg.Reminded = false
	cfg.ReminderMsgID = ""
	snapshot := *cfg
	b.mu.Unlock()

	// Tidy channel: the old reminder is stale once someone bumps. Bots can
	// always delete their own messages, so no Manage Messages is needed.
	if oldReminder != "" {
		if err := s.ChannelMessageDelete(snapshot.ChannelID, oldReminder); err != nil {
			b.logger.Debug("bump reminder: deleting old reminder failed", "error", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.st.SaveBumpConfig(ctx, snapshot); err != nil {
		b.logger.Warn("bump reminder: saving failed", "error", err)
	}
	if userID != "" {
		ev := store.BumpEvent{GuildID: guildID, UserID: userID, Name: name, At: at, MsgID: msgID}
		if err := b.st.AddBumpEvent(ctx, ev); err != nil {
			b.logger.Warn("bump reminder: saving bump failed", "error", err)
		}
	}
	b.schedule(guildID)
}

// backfill finds the most recent bump in the bump channel, so a fresh setup
// or a restart knows when the cooldown ends.
func (b *BumpReminder) backfill(s *discordgo.Session, guildID string) {
	b.mu.Lock()
	cfg := b.cfgs[guildID]
	channelID := ""
	if cfg != nil {
		channelID = cfg.ChannelID
	}
	b.mu.Unlock()
	if channelID == "" {
		return
	}
	msgs, err := s.ChannelMessages(channelID, 50, "", "", "")
	if err != nil {
		b.logger.Warn("bump reminder: reading channel history failed", "error", err)
		return
	}
	for _, m := range msgs { // newest first
		if uid, name, ok := bumpDone(m); ok {
			b.onBump(s, guildID, uid, name, m.Timestamp, m.ID)
			return
		}
	}
}

// historyPageLimit caps the one-time import (200 × 100 = 20k messages).
const historyPageLimit = 200

// bumpEventsIn returns a bump record for every successful DISBOARD bump in
// msgs whose bumper is known.
func bumpEventsIn(guildID string, msgs []*discordgo.Message) []store.BumpEvent {
	var out []store.BumpEvent
	for _, m := range msgs {
		uid, name, ok := bumpDone(m)
		if !ok || uid == "" {
			continue
		}
		out = append(out, store.BumpEvent{GuildID: guildID, UserID: uid, Name: name, At: m.Timestamp, MsgID: m.ID})
	}
	return out
}

// importHistory counts past bumps in the bump channel once, so /bumps
// includes bumps from before the bot was watching. It only reads messages;
// each bump is keyed by DISBOARD's message ID, so nothing is counted twice.
func (b *BumpReminder) importHistory(s *discordgo.Session, guildID string) {
	b.mu.Lock()
	cfg := b.cfgs[guildID]
	if cfg == nil || cfg.HistoryImported || cfg.ChannelID == "" {
		b.mu.Unlock()
		return
	}
	channelID := cfg.ChannelID
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	before, found := "", 0
	for page := 0; page < historyPageLimit; page++ {
		msgs, err := s.ChannelMessages(channelID, 100, before, "", "")
		if err != nil {
			b.logger.Warn("bump history import: reading failed; will retry next start", "error", err)
			return
		}
		for _, ev := range bumpEventsIn(guildID, msgs) {
			if err := b.st.AddBumpEvent(ctx, ev); err != nil {
				b.logger.Warn("bump history import: saving failed; will retry next start", "error", err)
				return
			}
			found++
		}
		if len(msgs) < 100 {
			break
		}
		before = msgs[len(msgs)-1].ID // oldest on this page
	}

	b.mu.Lock()
	cfg = b.cfgs[guildID]
	if cfg == nil || cfg.ChannelID != channelID {
		b.mu.Unlock()
		return
	}
	cfg.HistoryImported = true
	snapshot := *cfg
	b.mu.Unlock()
	if err := b.st.SaveBumpConfig(ctx, snapshot); err != nil {
		b.logger.Warn("bump history import: saving state failed", "error", err)
	}
	b.logger.Info("bump history imported", "guild_id", guildID, "bumps", found)
}

func (b *BumpReminder) schedule(guildID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t := b.timers[guildID]; t != nil {
		t.Stop()
		delete(b.timers, guildID)
	}
	cfg := b.cfgs[guildID]
	if cfg == nil || cfg.NextAt.IsZero() || cfg.Reminded {
		return
	}
	wait := max(time.Until(cfg.NextAt), 0)
	b.timers[guildID] = time.AfterFunc(wait, func() { b.fire(guildID) })
}

func (b *BumpReminder) fire(guildID string) {
	b.mu.Lock()
	s := b.session
	cfg := b.cfgs[guildID]
	if s == nil || cfg == nil || cfg.Reminded || time.Now().Before(cfg.NextAt) {
		b.mu.Unlock()
		return
	}
	cfg.Reminded = true
	snapshot := *cfg
	b.mu.Unlock()

	msg, err := s.ChannelMessageSendComplex(snapshot.ChannelID, bumpReminderMessage(snapshot))
	if err != nil {
		b.logger.Warn("bump reminder: posting failed", "error", err)
	} else {
		b.mu.Lock()
		if cur := b.cfgs[guildID]; cur != nil && cur.Reminded {
			cur.ReminderMsgID = msg.ID
			snapshot = *cur
		}
		b.mu.Unlock()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.st.SaveBumpConfig(ctx, snapshot); err != nil {
		b.logger.Warn("bump reminder: saving failed", "error", err)
	}
}

func bumpReminderMessage(cfg store.BumpConfig) *discordgo.MessageSend {
	desc := "The 2-hour cooldown is over — type `/bump` to push the server up on DISBOARD."
	if cfg.LastBumperID != "" {
		desc += fmt.Sprintf("\n-# Last bump by <@%s> %s", cfg.LastBumperID, relativeTime(cfg.LastBumpAt))
	}
	return &discordgo.MessageSend{
		Content: fmt.Sprintf("<@&%s> ⏰ **Time to bump!**", cfg.RoleID),
		Embeds: []*discordgo.MessageEmbed{withSiteFooter(&discordgo.MessageEmbed{
			Color:       colorFunFact,
			Author:      &discordgo.MessageEmbedAuthor{Name: "BUMP REMINDER"},
			Description: desc,
		}, "Tap the bell to get or stop these pings")},
		Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: "Notify me", Style: discordgo.SecondaryButton, CustomID: bumpRoleBtnID, Emoji: &discordgo.ComponentEmoji{Name: "🔔"}},
		}}},
		// Only the bumper role is pinged; the "last bump by" mention stays silent.
		AllowedMentions: &discordgo.MessageAllowedMentions{Roles: []string{cfg.RoleID}},
	}
}

// BumpCommands returns /bumpsetup and /bumps.
func BumpCommands(b *BumpReminder) []Command {
	if b == nil {
		return nil
	}
	manage := int64(discordgo.PermissionManageServer)
	return []Command{
		{
			Definition: &discordgo.ApplicationCommand{
				Name:                     "bumpsetup",
				Description:              "Set the bump channel and the role to ping when DISBOARD can be bumped again.",
				DefaultMemberPermissions: &manage,
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type:         discordgo.ApplicationCommandOptionChannel,
						Name:         "channel",
						Description:  "Where reminders are posted (your #bump channel)",
						Required:     true,
						ChannelTypes: []discordgo.ChannelType{discordgo.ChannelTypeGuildText},
					},
					{
						Type:        discordgo.ApplicationCommandOptionRole,
						Name:        "role",
						Description: "Role to ping (e.g. @Bumper)",
						Required:    true,
					},
				},
			},
			Handler: b.setupHandler,
		},
		{
			Definition: &discordgo.ApplicationCommand{
				Name:        "bumps",
				Description: "Who bumps the server the most — all time and this month.",
			},
			Handler: b.leaderboardHandler,
		},
	}
}

func (b *BumpReminder) setupHandler(_ context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
	if i.GuildID == "" {
		return respondEphemeral(s, i, "Run this in a server.")
	}
	var channelID, roleID string
	for _, opt := range i.ApplicationCommandData().Options {
		switch opt.Name {
		case "channel":
			channelID = opt.ChannelValue(nil).ID
		case "role":
			roleID = opt.RoleValue(nil, i.GuildID).ID
		}
	}
	if channelID == "" || roleID == "" {
		return respondEphemeral(s, i, "Pick both a channel and a role.")
	}
	if err := deferEphemeral(s, i); err != nil {
		return err
	}

	b.mu.Lock()
	cfg := b.cfgs[i.GuildID]
	if cfg == nil {
		cfg = &store.BumpConfig{GuildID: i.GuildID}
		b.cfgs[i.GuildID] = cfg
	}
	cfg.ChannelID = channelID
	cfg.RoleID = roleID
	snapshot := *cfg
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.st.SaveBumpConfig(ctx, snapshot); err != nil {
		b.logger.Warn("bump setup: saving failed", "error", err)
		return editDeferredEphemeral(s, i, "Couldn't save the setup — try again in a moment.")
	}
	b.backfill(s, i.GuildID)
	b.schedule(i.GuildID)
	go b.importHistory(s, i.GuildID)

	b.mu.Lock()
	snapshot = *b.cfgs[i.GuildID]
	b.mu.Unlock()

	var out strings.Builder
	fmt.Fprintf(&out, "**Bump reminders on** — posting in <#%s>, pinging <@&%s>.\n", channelID, roleID)
	switch {
	case snapshot.LastBumpAt.IsZero():
		out.WriteString("No recent bump found — the timer starts with the next `/bump`.\n")
	case snapshot.Reminded:
		fmt.Fprintf(&out, "Last bump %s — it's bumpable now; the next reminder comes 2h after the next bump.\n", relativeTime(snapshot.LastBumpAt))
	default:
		fmt.Fprintf(&out, "Last bump %s — next reminder %s.\n", relativeTime(snapshot.LastBumpAt), relativeTime(snapshot.NextAt))
	}
	out.WriteString("\n**Permission check**\n")
	out.WriteString(bumpPermissionReport(s, i.GuildID, channelID, roleID))
	return editDeferredEphemeral(s, i, out.String())
}

// bumpPermissionReport lists what the bot can and can't do for reminders.
func bumpPermissionReport(s *discordgo.Session, guildID, channelID, roleID string) string {
	botID := botUserID(s)
	perms, err := s.State.UserChannelPermissions(botID, channelID)
	if err != nil {
		if perms, err = s.UserChannelPermissions(botID, channelID); err != nil {
			return "⚠️ Couldn't read my permissions in that channel.\n"
		}
	}
	has := func(p int64) bool {
		return perms&discordgo.PermissionAdministrator != 0 || perms&p == p
	}
	mark := func(ok bool) string {
		if ok {
			return "✅"
		}
		return "⚠️"
	}

	role, botTop := bumpRoleInfo(s, guildID, roleID, botID)
	canMention := has(discordgo.PermissionMentionEveryone) || (role != nil && role.Mentionable)
	aboveRole := role != nil && botTop > role.Position

	var b strings.Builder
	fmt.Fprintf(&b, "%s View channel + send messages\n", mark(has(discordgo.PermissionViewChannel|discordgo.PermissionSendMessages)))
	fmt.Fprintf(&b, "%s Ping the role — role must allow @mentions, or I need **Mention @everyone**\n", mark(canMention))
	fmt.Fprintf(&b, "%s 🔔 button gives the role — needs **Manage Roles** and my role **above** the bumper role\n", mark(has(discordgo.PermissionManageRoles) && aboveRole))
	return b.String()
}

func bumpRoleInfo(s *discordgo.Session, guildID, roleID, botID string) (*discordgo.Role, int) {
	roles, err := s.GuildRoles(guildID)
	if err != nil {
		return nil, 0
	}
	member, err := s.State.Member(guildID, botID)
	if err != nil {
		if member, err = s.GuildMember(guildID, botID); err != nil {
			member = nil
		}
	}
	var target *discordgo.Role
	top := 0
	for _, r := range roles {
		if r.ID == roleID {
			target = r
		}
		if member != nil {
			for _, mine := range member.Roles {
				if mine == r.ID && r.Position > top {
					top = r.Position
				}
			}
		}
	}
	return target, top
}

func (b *BumpReminder) leaderboardHandler(_ context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
	if i.GuildID == "" {
		return respondEphemeral(s, i, "Run this in a server.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	allTime, err1 := b.st.TopBumpers(ctx, i.GuildID, time.Time{}, 10)
	now := time.Now().In(ist)
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, ist)
	month, err2 := b.st.TopBumpers(ctx, i.GuildID, monthStart, 5)
	if err1 != nil || err2 != nil {
		return respondEphemeral(s, i, "Couldn't load bump stats — try again shortly.")
	}
	list := func(rows []store.BumpCount) string {
		if len(rows) == 0 {
			return "*No bumps yet.*"
		}
		var b strings.Builder
		for idx, r := range rows {
			fmt.Fprintf(&b, "%s **%s** — %d\n", rankBadge(idx), escapeName(r.Name), r.Count)
		}
		return b.String()
	}
	embed := withSiteFooter(&discordgo.MessageEmbed{
		Color:  colorFunFact,
		Author: &discordgo.MessageEmbedAuthor{Name: "TOP BUMPERS"},
		Fields: []*discordgo.MessageEmbedField{
			{Name: now.Format("January"), Value: list(month)},
			{Name: "All time", Value: list(allTime)},
		},
	}, "Counted from DISBOARD's \"Bump done!\" replies")
	return respondChannelEmbed(s, i, embed)
}

// HandleComponent toggles the bumper role from the reminder's bell button.
func (b *BumpReminder) HandleComponent(s *discordgo.Session, i *discordgo.InteractionCreate) (bool, error) {
	if b == nil || i.Type != discordgo.InteractionMessageComponent || i.MessageComponentData().CustomID != bumpRoleBtnID {
		return false, nil
	}
	b.mu.Lock()
	cfg := b.cfgs[i.GuildID]
	roleID := ""
	if cfg != nil {
		roleID = cfg.RoleID
	}
	b.mu.Unlock()
	if roleID == "" || i.Member == nil || i.Member.User == nil {
		return true, respondEphemeral(s, i, "Bump reminders aren't set up here.")
	}
	uid := i.Member.User.ID
	hasRole := false
	for _, r := range i.Member.Roles {
		if r == roleID {
			hasRole = true
		}
	}
	if hasRole {
		if err := s.GuildMemberRoleRemove(i.GuildID, uid, roleID); err != nil {
			return true, respondEphemeral(s, i, bumpRoleError)
		}
		return true, respondEphemeral(s, i, "🔕 Done — you won't be pinged for bumps anymore.")
	}
	if err := s.GuildMemberRoleAdd(i.GuildID, uid, roleID); err != nil {
		return true, respondEphemeral(s, i, bumpRoleError)
	}
	return true, respondEphemeral(s, i, fmt.Sprintf("🔔 You'll be pinged when it's time to bump (<@&%s>). Tap again to stop.", roleID))
}

const bumpRoleError = "I couldn't change your role — an admin needs to give me **Manage Roles** and put my role above the bumper role."

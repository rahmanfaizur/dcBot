package commands

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/faizur/mybot/internal/store"
)

// Game keys used for saved scores.
const (
	gameSongQuiz = "songquiz"
	gameTrivia   = "trivia"
)

// ScoreBook keeps per-guild game totals in MongoDB, or in memory when Mongo is
// not configured (totals then reset on restart).
type ScoreBook struct {
	st *store.Store

	mu  sync.Mutex
	mem map[string]*store.ScoreRow // guild::game::user
}

// NewScoreBook creates a scorebook; st may be nil.
func NewScoreBook(st *store.Store) *ScoreBook {
	return &ScoreBook{st: st, mem: make(map[string]*store.ScoreRow)}
}

// Record saves one finished game's results.
func (b *ScoreBook) Record(guildID, game string, deltas []store.ScoreDelta) {
	if b == nil || guildID == "" || len(deltas) == 0 {
		return
	}
	if b.st != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := b.st.AddScores(ctx, guildID, game, deltas); err != nil {
			slog.Warn("saving game scores failed", "game", game, "error", err)
		}
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, d := range deltas {
		key := guildID + "::" + game + "::" + d.UserID
		row := b.mem[key]
		if row == nil {
			row = &store.ScoreRow{UserID: d.UserID}
			b.mem[key] = row
		}
		row.Name = d.Name
		row.Points += d.Points
		row.Games++
		if d.Won {
			row.Wins++
		}
	}
}

// Top returns totals for a guild, best first. Empty game means all games.
func (b *ScoreBook) Top(ctx context.Context, guildID, game string) ([]store.ScoreRow, error) {
	if b == nil {
		return nil, nil
	}
	if b.st != nil {
		return b.st.TopScores(ctx, guildID, game)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	byUser := make(map[string]*store.ScoreRow)
	prefix := guildID + "::"
	for key, row := range b.mem {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if game != "" && !strings.HasPrefix(key, prefix+game+"::") {
			continue
		}
		agg := byUser[row.UserID]
		if agg == nil {
			agg = &store.ScoreRow{UserID: row.UserID}
			byUser[row.UserID] = agg
		}
		agg.Name = row.Name
		agg.Points += row.Points
		agg.Games += row.Games
		agg.Wins += row.Wins
	}
	rows := make([]store.ScoreRow, 0, len(byUser))
	for _, r := range byUser {
		rows = append(rows, *r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Points != rows[j].Points {
			return rows[i].Points > rows[j].Points
		}
		return rows[i].Wins > rows[j].Wins
	})
	return rows, nil
}

// LeaderboardCommand returns /leaderboard.
func LeaderboardCommand(book *ScoreBook) Command {
	return Command{
		Definition: &discordgo.ApplicationCommand{
			Name:        "leaderboard",
			Description: "Server leaderboard for /songquiz and /trivia.",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "game",
					Description: "Which game (default: all)",
					Choices: []*discordgo.ApplicationCommandOptionChoice{
						{Name: "All games", Value: "all"},
						{Name: "Song quiz", Value: gameSongQuiz},
						{Name: "Trivia", Value: gameTrivia},
					},
				},
			},
		},
		Handler: leaderboardHandler(book),
	}
}

func leaderboardHandler(book *ScoreBook) Handler {
	return func(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
		if i.GuildID == "" {
			return respondEphemeral(s, i, "Leaderboards live in servers.")
		}
		game := optionString(i, "game")
		label := "ALL GAMES"
		switch game {
		case gameSongQuiz:
			label = "SONG QUIZ"
		case gameTrivia:
			label = "TRIVIA"
		default:
			game = ""
		}
		qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		rows, err := book.Top(qctx, i.GuildID, game)
		if err != nil {
			slog.Warn("leaderboard failed", "error", err)
			return respondEphemeral(s, i, "Couldn't load the leaderboard — try again shortly.")
		}
		if len(rows) == 0 {
			return respondChannelEmbed(s, i, statusEmbed("Leaderboard · "+label, "No scores yet — start a `/songquiz` or `/trivia`!", colorQueueList))
		}

		var b strings.Builder
		limit := min(len(rows), 10)
		for idx, r := range rows[:limit] {
			fmt.Fprintf(&b, "%s **%s** — %d pts · %d games · %d wins\n", rankBadge(idx), escapeName(r.Name), r.Points, r.Games, r.Wins)
		}
		me := requesterID(i)
		for idx, r := range rows {
			if r.UserID == me && idx >= limit {
				fmt.Fprintf(&b, "\n…\n`#%d` **you** — %d pts", idx+1, r.Points)
				break
			}
		}
		embed := withSiteFooter(&discordgo.MessageEmbed{
			Color:       colorQueueList,
			Author:      &discordgo.MessageEmbedAuthor{Name: "LEADERBOARD · " + label},
			Description: b.String(),
		}, "")
		return respondChannelEmbed(s, i, embed)
	}
}

func rankBadge(idx int) string {
	switch idx {
	case 0:
		return "🥇"
	case 1:
		return "🥈"
	case 2:
		return "🥉"
	default:
		return fmt.Sprintf("`#%d`", idx+1)
	}
}

// escapeName stops display names from breaking markdown in embeds.
func escapeName(name string) string {
	if name == "" {
		return "someone"
	}
	r := strings.NewReplacer("*", "\\*", "_", "\\_", "`", "\\`", "~", "\\~", "|", "\\|", ">", "\\>")
	return r.Replace(name)
}

// displayName prefers server nickname, then global name, then username.
func displayName(member *discordgo.Member, user *discordgo.User) string {
	if member != nil && member.Nick != "" {
		return member.Nick
	}
	if user == nil && member != nil {
		user = member.User
	}
	if user != nil {
		if user.GlobalName != "" {
			return user.GlobalName
		}
		return user.Username
	}
	return ""
}

func interactionDisplayName(i *discordgo.InteractionCreate) string {
	if i.Member != nil {
		return displayName(i.Member, i.Member.User)
	}
	return displayName(nil, i.User)
}

// gamePlayer is one person's running score inside a game session.
type gamePlayer struct {
	ID      string
	Name    string
	Points  int
	Correct int
}

// standings returns players best first.
func standings(players map[string]*gamePlayer) []*gamePlayer {
	out := make([]*gamePlayer, 0, len(players))
	for _, p := range players {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Points != out[j].Points {
			return out[i].Points > out[j].Points
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func standingsText(players map[string]*gamePlayer, limit int) string {
	list := standings(players)
	if len(list) == 0 {
		return "*No points yet.*"
	}
	var b strings.Builder
	for idx, p := range list {
		if idx >= limit {
			fmt.Fprintf(&b, "*…and %d more*", len(list)-limit)
			break
		}
		fmt.Fprintf(&b, "%s **%s** — %d\n", rankBadge(idx), escapeName(p.Name), p.Points)
	}
	return strings.TrimSpace(b.String())
}

// recordStandings converts a finished session into saved score deltas; the
// top scorer (if any points were earned) gets a win.
func recordStandings(book *ScoreBook, guildID, game string, players map[string]*gamePlayer) {
	list := standings(players)
	deltas := make([]store.ScoreDelta, 0, len(list))
	for idx, p := range list {
		deltas = append(deltas, store.ScoreDelta{
			UserID: p.ID,
			Name:   p.Name,
			Points: p.Points,
			Won:    idx == 0 && p.Points > 0,
		})
	}
	book.Record(guildID, game, deltas)
}

// canControlGame lets the host or anyone with Manage Server run game controls.
func canControlGame(i *discordgo.InteractionCreate, hostID string) bool {
	if requesterID(i) == hostID {
		return true
	}
	if i.Member != nil {
		perms := i.Member.Permissions
		return perms&discordgo.PermissionManageServer != 0 || perms&discordgo.PermissionAdministrator != 0
	}
	return false
}

// relativeTime renders a Discord live countdown like "in 25 seconds".
func relativeTime(t time.Time) string {
	return fmt.Sprintf("<t:%d:R>", t.Unix())
}

func respondUpdate(s *discordgo.Session, i *discordgo.InteractionCreate, embed *discordgo.MessageEmbed, components []discordgo.MessageComponent) error {
	if components == nil {
		components = []discordgo.MessageComponent{}
	}
	return s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Embeds:     []*discordgo.MessageEmbed{embed},
			Components: components,
		},
	})
}

func editChannelMessage(s *discordgo.Session, channelID, messageID string, embed *discordgo.MessageEmbed, components []discordgo.MessageComponent) {
	if messageID == "" {
		return
	}
	if components == nil {
		components = []discordgo.MessageComponent{}
	}
	embeds := []*discordgo.MessageEmbed{embed}
	_, err := s.ChannelMessageEditComplex(&discordgo.MessageEdit{
		ID:         messageID,
		Channel:    channelID,
		Embeds:     &embeds,
		Components: &components,
	})
	if err != nil {
		slog.Warn("editing game message failed", "error", err)
	}
}

func sendChannelMessage(s *discordgo.Session, channelID string, embed *discordgo.MessageEmbed, components []discordgo.MessageComponent) (string, error) {
	msg, err := s.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Embeds:     []*discordgo.MessageEmbed{embed},
		Components: components,
	})
	if err != nil {
		return "", err
	}
	return msg.ID, nil
}

package commands

import (
	"context"

	"github.com/bwmarrin/discordgo"
)

// HelpCommand returns /help with command list and examples.
func HelpCommand() Command {
	return Command{
		Definition: &discordgo.ApplicationCommand{
			Name:        "help",
			Description: "Show FR Music commands with examples.",
		},
		Handler: handleHelp,
	}
}

func handleHelp(_ context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
	embed := withSiteFooter(&discordgo.MessageEmbed{
		Color:  colorNowPlaying,
		Author: &discordgo.MessageEmbedAuthor{Name: "FR MUSIC · HELP"},
		Fields: []*discordgo.MessageEmbedField{
			{
				Name: "Music",
				Value: "`/play query:` `chill kpop` — search, YouTube/Spotify, playlist\n" +
					"`/nowplaying` — player panel\n" +
					"`/queue` — remove / play-next / move up / move down\n" +
					"`/move from:2 to:5` — reorder upcoming\n" +
					"`/skip` · `/pause` · `/resume`\n" +
					"`/shuffle` · `/loop` · `/clear`\n" +
					"`/playlist save|load|list|delete` — named server queues\n" +
					"`/join` · `/leave`",
			},
			{
				Name: "AI",
				Value: "`/ask question:` — ask anything: meanings, facts, explanations (with **memory**)\n" +
					"`/musicask prompt:` — music chat + play buttons for picks\n" +
					"`/vibe prompt:` — vibe check / recs + buttons\n" +
					"`/forget` — clear your chat memory\n" +
					"Join voice, then tap ▶ under a reply to play.",
			},
			{
				Name: "Games",
				Value: "`/songquiz genre:` `bollywood 2000s` — guess the song from a clip in voice (or `playlist:` a YouTube playlist)\n" +
					"`/trivia topic:` `kpop` `questions:` `10` — trivia spree, everyone plays\n" +
					"`/guess topic:` `indie` — text riddle + Hint / Reveal\n" +
					"`/leaderboard` — all-time server scores",
			},
			{
				Name: "Translate",
				Value: "Reply to any message with `tl en` · `tl hi` · `tl korean` · `tlen` — bot replies with the translation\n" +
					"Right-click a message → **Apps → Translate to English** (only you see it)\n" +
					"`/tl text: lang:` — translate your own text before sending",
			},
			{
				Name: "Confessions",
				Value: "`/confess` — send an anonymous confession · 💬 reply anonymously in its thread\n" +
					"`/confessmod` — reveal (logged), block, unblock (mods) · `/confessionsetup` (admins)",
			},
			{
				Name: "Other",
				Value: "`/bumps` — top server bumpers · `/bumpsetup` — bump reminder setup (admins)\n" +
					"`/ping` — health check\n`/help` — this message\nhttps://music.frlabs.me",
			},
		},
	}, "Soft nights, shared voice channels")
	return respondChannelEmbed(s, i, embed)
}

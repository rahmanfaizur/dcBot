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
				Value: "`/ask prompt:` — chat with **memory** + play buttons for picks\n" +
					"`/vibe prompt:` — vibe check / recs + buttons\n" +
					"`/forget` — clear your chat memory\n" +
					"Join voice, then tap ▶ under a reply to play.",
			},
			{
				Name: "Games",
				Value: "`/trivia topic:` `kpop` — multiple choice (no voice interrupt)\n" +
					"`/guess topic:` `indie` — text riddle + Hint / Reveal",
			},
			{
				Name:  "Other",
				Value: "`/ping` — health check\n`/help` — this message\nhttps://music.frlabs.me",
			},
		},
	}, "Soft nights, shared voice channels")
	return respondChannelEmbed(s, i, embed)
}

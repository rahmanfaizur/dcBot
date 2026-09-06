package commands

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/faizur/mybot/internal/music"
	"github.com/faizur/mybot/internal/store"
)

// PlaylistCommands returns saved-playlist slash commands (requires Mongo).
func PlaylistCommands(svc *music.Service, st *store.Store) []Command {
	if st == nil || svc == nil {
		return nil
	}
	return []Command{
		{
			Definition: &discordgo.ApplicationCommand{
				Name:        "playlist",
				Description: "Save, load, list, or delete named server playlists.",
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type:        discordgo.ApplicationCommandOptionSubCommand,
						Name:        "save",
						Description: "Save the current queue as a named playlist.",
						Options: []*discordgo.ApplicationCommandOption{
							{Type: discordgo.ApplicationCommandOptionString, Name: "name", Description: "Playlist name", Required: true},
						},
					},
					{
						Type:        discordgo.ApplicationCommandOptionSubCommand,
						Name:        "load",
						Description: "Load a saved playlist into the queue.",
						Options: []*discordgo.ApplicationCommandOption{
							{Type: discordgo.ApplicationCommandOptionString, Name: "name", Description: "Playlist name", Required: true},
						},
					},
					{
						Type:        discordgo.ApplicationCommandOptionSubCommand,
						Name:        "list",
						Description: "List saved playlists for this server.",
					},
					{
						Type:        discordgo.ApplicationCommandOptionSubCommand,
						Name:        "delete",
						Description: "Delete a saved playlist.",
						Options: []*discordgo.ApplicationCommandOption{
							{Type: discordgo.ApplicationCommandOptionString, Name: "name", Description: "Playlist name", Required: true},
						},
					},
				},
			},
			Handler: playlistHandler(svc, st),
		},
	}
}

func playlistHandler(svc *music.Service, st *store.Store) Handler {
	return func(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
		data := i.ApplicationCommandData()
		if len(data.Options) == 0 {
			return respondEphemeral(s, i, "Use `/playlist save|load|list|delete`.")
		}
		sub := data.Options[0]
		switch sub.Name {
		case "save":
			return playlistSave(ctx, s, i, svc, st, subOptionString(sub, "name"))
		case "load":
			return playlistLoad(ctx, s, i, svc, st, subOptionString(sub, "name"))
		case "list":
			return playlistList(ctx, s, i, st)
		case "delete":
			return playlistDelete(ctx, s, i, st, subOptionString(sub, "name"))
		default:
			return respondEphemeral(s, i, "Unknown playlist action.")
		}
	}
}

func subOptionString(sub *discordgo.ApplicationCommandInteractionDataOption, name string) string {
	for _, opt := range sub.Options {
		if opt.Name == name {
			return strings.TrimSpace(opt.StringValue())
		}
	}
	return ""
}

func playlistSave(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, svc *music.Service, st *store.Store, name string) error {
	if name == "" {
		return respondEphemeral(s, i, "Give the playlist a name.")
	}
	snap := svc.Snapshot(i.GuildID)
	tracks := make([]store.Track, 0, len(snap.Upcoming)+1)
	if snap.Now != nil {
		tracks = append(tracks, queueItemToStore(*snap.Now))
	}
	for _, item := range snap.Upcoming {
		tracks = append(tracks, queueItemToStore(item))
	}
	if len(tracks) == 0 {
		return respondEphemeral(s, i, "Queue is empty — nothing to save.")
	}
	opCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if err := st.SavePlaylist(opCtx, i.GuildID, name, tracks); err != nil {
		return respondEphemeral(s, i, "Could not save playlist — is Mongo up?")
	}
	return respondChannelEmbed(s, i, statusEmbed("Playlist saved", fmt.Sprintf("Saved **%s** with **%d** tracks.", name, len(tracks)), colorQueued))
}

func playlistLoad(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, svc *music.Service, st *store.Store, name string) error {
	if name == "" {
		return respondEphemeral(s, i, "Which playlist should I load?")
	}
	channelID := music.MemberVoiceChannel(s, i)
	if channelID == "" {
		return respondEphemeral(s, i, "Join a voice channel first.")
	}
	if err := deferChannel(s, i); err != nil {
		return err
	}
	opCtx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	doc, err := st.GetPlaylist(opCtx, i.GuildID, name)
	if err != nil || doc == nil {
		return editDeferredEphemeral(s, i, "Playlist not found.")
	}
	if err := svc.EnsureVoice(opCtx, s, botUserID(s), i.GuildID, channelID); err != nil {
		return editDeferredEmbed(s, i, voiceErrorEmbed(music.FriendlyControlError(err)))
	}

	items := make([]music.QueueItem, 0, len(doc.Tracks))
	requester := requesterName(i)
	rid := requesterID(i)
	for _, t := range doc.Tracks {
		query := strings.TrimSpace(t.PageURL)
		if query == "" {
			query = strings.TrimSpace(t.Artist + " " + t.Title)
		}
		if query == "" {
			continue
		}
		result, err := svc.Enqueue(opCtx, i.GuildID, query, rid, requester)
		if err != nil || len(result.Tracks) == 0 {
			continue
		}
		// Enqueue already added; count successes via result
		_ = result
		items = append(items, music.QueueItem{Title: t.Title})
	}
	if len(items) == 0 {
		return editDeferredEphemeral(s, i, "Could not resolve any tracks from that playlist.")
	}
	return editDeferredEmbed(s, i, playlistQueuedEmbed(len(items), requester))
}

func playlistList(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, st *store.Store) error {
	opCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	list, err := st.ListPlaylists(opCtx, i.GuildID, 25)
	if err != nil {
		return respondEphemeral(s, i, "Could not list playlists.")
	}
	if len(list) == 0 {
		return respondEphemeral(s, i, "No saved playlists yet. Use `/playlist save name:`.")
	}
	var b strings.Builder
	for _, p := range list {
		fmt.Fprintf(&b, "• **%s** — %d tracks\n", p.Name, len(p.Tracks))
	}
	return respondChannelEmbed(s, i, statusEmbed("Playlists", b.String(), colorQueueList))
}

func playlistDelete(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, st *store.Store, name string) error {
	if name == "" {
		return respondEphemeral(s, i, "Which playlist should I delete?")
	}
	opCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ok, err := st.DeletePlaylist(opCtx, i.GuildID, name)
	if err != nil {
		return respondEphemeral(s, i, "Could not delete playlist.")
	}
	if !ok {
		return respondEphemeral(s, i, "Playlist not found.")
	}
	return respondChannelEmbed(s, i, statusEmbed("Playlist deleted", fmt.Sprintf("Removed **%s**.", name), colorIdle))
}

func queueItemToStore(item music.QueueItem) store.Track {
	return store.Track{
		Title:       item.Title,
		Artist:      item.Artist,
		Thumbnail:   item.Thumbnail,
		PageURL:     item.PageURL,
		DurationSec: item.DurationSec,
		Requester:   item.RequesterName,
	}
}

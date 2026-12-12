package commands

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/faizur/mybot/internal/ai"
	"github.com/faizur/mybot/internal/music"
)

// AICommands returns slash commands powered by Groq (when configured).
// /ask is plain Q&A; /musicask and /vibe are the music-flavored chats with play
// buttons. They keep separate memories so the JSON song-pick style of the music
// chats never leaks into plain answers.
func AICommands(client *ai.Client, svc *music.Service, panel *PlayerPanel, mem *ai.Memory) []Command {
	if client == nil || !client.Enabled() {
		return nil
	}
	if mem == nil {
		mem = ai.NewMemory()
	}
	askMem := ai.NewMemory()
	var store *SuggestStore
	if panel != nil {
		store = panel.SuggestStore()
	} else {
		store = NewSuggestStore()
	}
	return []Command{
		{
			Definition: &discordgo.ApplicationCommand{
				Name:        "ask",
				Description: "Ask anything — meanings, facts, explanations. Remembers your chat.",
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type:        discordgo.ApplicationCommandOptionString,
						Name:        "question",
						Description: "Your question — e.g. what does 'serendipity' mean?",
						Required:    true,
					},
				},
			},
			Handler: generalAskHandler(client, askMem),
		},
		{
			Definition: &discordgo.ApplicationCommand{
				Name:        "musicask",
				Description: "Ask FR about music — picks come with play buttons.",
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type:        discordgo.ApplicationCommandOptionString,
						Name:        "prompt",
						Description: "e.g. songs like Kesariya, best 90s rock, what should I play?",
						Required:    true,
					},
				},
			},
			Handler: askHandler(client, store, mem),
		},
		{
			Definition: &discordgo.ApplicationCommand{
				Name:        "vibe",
				Description: "AI vibe check / recs about what's playing (with play buttons).",
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type:        discordgo.ApplicationCommandOptionString,
						Name:        "prompt",
						Description: "Optional — e.g. roast the queue, what next, chill kpop",
						Required:    false,
					},
				},
			},
			Handler: vibeHandler(client, svc, store, mem),
		},
		{
			Definition: &discordgo.ApplicationCommand{
				Name:        "forget",
				Description: "Clear FR's memory of your /ask, /musicask and /vibe chats.",
			},
			Handler: forgetHandler(mem, askMem),
		},
	}
}

func generalAskHandler(client *ai.Client, mem *ai.Memory) Handler {
	return func(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
		question := strings.TrimSpace(optionString(i, "question"))
		if question == "" {
			return respondEphemeral(s, i, "Give me something to answer.")
		}
		uid := requesterID(i)
		if ok, wait := client.Allow(uid); !ok {
			return respondEphemeral(s, i, fmt.Sprintf("Easy — try again in %s.", wait))
		}
		if err := deferChannel(s, i); err != nil {
			return err
		}
		aiCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()

		raw, err := client.ChatMessages(aiCtx, generalAskSystem, mem.History(uid), question)
		if err != nil {
			slog.Warn("groq general ask failed", "error", err)
			return editDeferredEphemeral(s, i, "AI is taking a nap — try again in a moment.")
		}
		answer := ai.StripThinking(raw)
		if answer == "" {
			return editDeferredEphemeral(s, i, "I came up empty on that one — try rephrasing.")
		}
		mem.Append(uid, "user", question)
		mem.Append(uid, "assistant", answer)

		embed := aiEmbed("ASK", answer)
		embed.Title = truncateRunes(question, 250)
		return editDeferredEmbed(s, i, embed)
	}
}

const generalAskSystem = `You are FR, a helpful assistant in a Discord server.
Answer the user's question directly and accurately in plain text (Discord markdown is fine).
- For a word or phrase, give its meaning, a short example sentence, and the language/origin if it isn't English.
- Keep answers under 200 words unless the user asks for detail.
- If you are not sure of a fact, say so instead of guessing.
- Do not suggest songs unless asked.`

func askHandler(client *ai.Client, store *SuggestStore, mem *ai.Memory) Handler {
	return func(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
		prompt := strings.TrimSpace(optionString(i, "prompt"))
		if prompt == "" {
			return respondEphemeral(s, i, "Give me something to answer.")
		}
		uid := requesterID(i)
		if ok, wait := client.Allow(uid); !ok {
			return respondEphemeral(s, i, fmt.Sprintf("Easy — try again in %s.", wait))
		}
		if err := deferChannel(s, i); err != nil {
			return err
		}
		aiCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()

		history := mem.History(uid)
		raw, err := client.ChatMessages(aiCtx, askSuggestSystem(), history, prompt)
		if err != nil {
			slog.Warn("groq ask failed", "error", err)
			return editDeferredEphemeral(s, i, "AI is taking a nap — try again in a moment.")
		}
		reply, perr := parseSuggestReply(raw)
		if perr != nil {
			reply = ai.Reply{Message: raw}
		}
		mem.Append(uid, "user", prompt)
		mem.Append(uid, "assistant", reply.Message)
		return respondAIReply(s, i, "ASK", reply, store)
	}
}

func vibeHandler(client *ai.Client, svc *music.Service, store *SuggestStore, mem *ai.Memory) Handler {
	return func(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
		prompt := strings.TrimSpace(optionString(i, "prompt"))
		if prompt == "" {
			prompt = "Give a short vibe check on what's playing (or the queue). Suggest what to play next."
		}
		uid := requesterID(i)
		if ok, wait := client.Allow(uid); !ok {
			return respondEphemeral(s, i, fmt.Sprintf("Easy — try again in %s.", wait))
		}
		if err := deferChannel(s, i); err != nil {
			return err
		}

		var contextBits strings.Builder
		if svc != nil && i.GuildID != "" {
			snap := svc.Snapshot(i.GuildID)
			if snap.Now != nil {
				fmt.Fprintf(&contextBits, "Now playing: %s", snap.Now.Title)
				if snap.Now.Artist != "" {
					fmt.Fprintf(&contextBits, " by %s", snap.Now.Artist)
				}
				contextBits.WriteString("\n")
			} else {
				contextBits.WriteString("Nothing is currently playing.\n")
			}
			if len(snap.Upcoming) > 0 {
				contextBits.WriteString("Up next:\n")
				limit := len(snap.Upcoming)
				if limit > 8 {
					limit = 8
				}
				for idx, item := range snap.Upcoming[:limit] {
					fmt.Fprintf(&contextBits, "%d. %s\n", idx+1, item.Title)
				}
			}
			fmt.Fprintf(&contextBits, "Loop mode: %s\n", music.LoopModeLabel(svc.Loop(i.GuildID)))
		}

		user := prompt
		if contextBits.Len() > 0 {
			user = contextBits.String() + "\nUser: " + prompt
		}

		aiCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		history := mem.History(uid)
		raw, err := client.ChatMessages(aiCtx, vibeSuggestSystem(), history, user)
		if err != nil {
			slog.Warn("groq vibe failed", "error", err)
			return editDeferredEphemeral(s, i, "Couldn't vibe right now — try again shortly.")
		}
		reply, perr := parseSuggestReply(raw)
		if perr != nil {
			reply = ai.Reply{Message: raw}
		}
		mem.Append(uid, "user", prompt)
		mem.Append(uid, "assistant", reply.Message)
		return respondAIReply(s, i, "VIBE", reply, store)
	}
}

func forgetHandler(mems ...*ai.Memory) Handler {
	return func(_ context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
		for _, mem := range mems {
			mem.Clear(requesterID(i))
		}
		return respondEphemeral(s, i, "Forgot our chat history. Next `/ask` or `/musicask` starts fresh.")
	}
}

func parseSuggestReply(raw string) (ai.Reply, error) {
	// reuse ai package parser via Suggest's public types — local unwrap
	reply, err := ai.ParseReplyJSON(raw)
	if err != nil {
		return ai.Reply{}, err
	}
	if reply.Message == "" {
		reply.Message = strings.TrimSpace(raw)
	}
	cleaned := make([]ai.TrackPick, 0, len(reply.Tracks))
	for _, t := range reply.Tracks {
		t.Title = strings.TrimSpace(t.Title)
		t.Artist = strings.TrimSpace(t.Artist)
		t.Query = strings.TrimSpace(t.Query)
		if t.Query == "" {
			t.Query = strings.TrimSpace(t.Artist + " " + t.Title)
		}
		if t.Title == "" && t.Query == "" {
			continue
		}
		if t.Title == "" {
			t.Title = t.Query
		}
		cleaned = append(cleaned, t)
		if len(cleaned) >= 5 {
			break
		}
	}
	reply.Tracks = cleaned
	return reply, nil
}

func aiEmbed(title, body string) *discordgo.MessageEmbed {
	return withSiteFooter(&discordgo.MessageEmbed{
		Color:       colorFunFact,
		Author:      &discordgo.MessageEmbedAuthor{Name: title},
		Description: body,
	}, "Powered by Groq · FR Music")
}

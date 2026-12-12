package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/faizur/mybot/internal/ai"
	"github.com/faizur/mybot/internal/music"
)

// GameHub coordinates /trivia sprees, /songquiz sessions and /guess riddles.
type GameHub struct {
	client *ai.Client
	svc    *music.Service
	book   *ScoreBook

	mu    sync.Mutex
	guess map[string]guessRound

	triviaMu        sync.Mutex
	triviaByID      map[string]*triviaGame
	triviaByChannel map[string]*triviaGame

	quizMu      sync.Mutex
	quizByID    map[string]*quizSession
	quizByGuild map[string]*quizSession
	quizLast    map[string]quizTemplate // guild -> last game's setup, for Play again
}

type guessRound struct {
	Title   string
	Artist  string
	Hint    string
	Expires time.Time
}

// NewGameHub creates a game coordinator. svc may be nil (no voice games) and
// book may be nil (scores are not saved).
func NewGameHub(client *ai.Client, svc *music.Service, book *ScoreBook) *GameHub {
	if book == nil {
		book = NewScoreBook(nil)
	}
	return &GameHub{
		client:          client,
		svc:             svc,
		book:            book,
		guess:           make(map[string]guessRound),
		triviaByID:      make(map[string]*triviaGame),
		triviaByChannel: make(map[string]*triviaGame),
		quizByID:        make(map[string]*quizSession),
		quizByGuild:     make(map[string]*quizSession),
		quizLast:        make(map[string]quizTemplate),
	}
}

// GameCommands returns /trivia, /guess, /leaderboard and (with music) /songquiz.
func GameCommands(hub *GameHub) []Command {
	if hub == nil || !hub.client.Enabled() {
		return nil
	}
	client, svc := hub.client, hub.svc
	cmds := []Command{
		triviaCommand(hub),
		LeaderboardCommand(hub.book),
		{
			Definition: &discordgo.ApplicationCommand{
				Name:        "guess",
				Description: "Text guess-the-song — riddle + hint (no voice clip).",
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type:        discordgo.ApplicationCommandOptionString,
						Name:        "topic",
						Description: "Optional vibe — e.g. chill kpop, indie",
						Required:    false,
					},
				},
			},
			Handler: guessHandler(client, svc, hub),
		},
	}
	if svc != nil {
		cmds = append(cmds, songQuizCommand(hub))
	}
	return cmds
}

// HandleComponent routes game buttons, menus and modals. Returns false if the
// interaction is not a game control. Modal submits are always claimed so they
// never reach handlers that assume a message component.
func (h *GameHub) HandleComponent(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) (handled bool, err error) {
	if h == nil {
		return false, nil
	}
	if i.Type == discordgo.InteractionModalSubmit {
		return true, h.handleQuizModal(s, i)
	}
	if i.Type != discordgo.InteractionMessageComponent {
		return false, nil
	}
	id := i.MessageComponentData().CustomID
	switch {
	case id == "":
		return false, nil
	case strings.HasPrefix(id, "tv:"):
		return true, h.handleTriviaComponent(s, i, id)
	case strings.HasPrefix(id, "sq:"):
		return true, h.handleQuizComponent(ctx, s, i, id)
	case strings.HasPrefix(id, "music:trivia:"):
		return true, respondEphemeral(s, i, "That trivia question is from an older version — start a new `/trivia`.")
	case strings.HasPrefix(id, "music:guess:hint:"):
		return true, h.handleGuessHint(s, i, id)
	case strings.HasPrefix(id, "music:guess:reveal:"):
		return true, h.handleGuessReveal(s, i, id)
	default:
		return false, nil
	}
}

func guessHandler(client *ai.Client, svc *music.Service, hub *GameHub) Handler {
	return func(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
		if ok, wait := client.Allow(requesterID(i)); !ok {
			return respondEphemeral(s, i, fmt.Sprintf("Easy — try again in %s.", wait))
		}
		if err := deferChannel(s, i); err != nil {
			return err
		}
		topic := strings.TrimSpace(optionString(i, "topic"))
		if topic == "" {
			topic = "popular songs"
		}
		system := `You create a text-only "guess the song" riddle for Discord. Reply ONLY JSON:
{"title":"Song","artist":"Artist","riddle":"2-3 sentence clue without naming the song","hint":"one gentle hint"}
No voice clips. Never put the title in the riddle.`
		aiCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		raw, err := client.Chat(aiCtx, system, "Topic: "+topic)
		if err != nil {
			slog.Warn("guess failed", "error", err)
			return editDeferredEphemeral(s, i, "Couldn't start a round — try again.")
		}
		g, err := parseGuess(raw)
		if err != nil || g.Title == "" || g.Riddle == "" {
			return editDeferredEphemeral(s, i, "Bad riddle payload — try another topic.")
		}
		roundID := randomSuggestID(4)
		hub.mu.Lock()
		hub.guess[roundID] = guessRound{
			Title:   g.Title,
			Artist:  g.Artist,
			Hint:    g.Hint,
			Expires: time.Now().Add(10 * time.Minute),
		}
		hub.mu.Unlock()

		components := []discordgo.MessageComponent{
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.Button{Label: "Hint", Style: discordgo.SecondaryButton, CustomID: "music:guess:hint:" + roundID},
				discordgo.Button{Label: "Reveal", Style: discordgo.DangerButton, CustomID: "music:guess:reveal:" + roundID},
			}},
		}
		embed := withSiteFooter(&discordgo.MessageEmbed{
			Color:       colorQueued,
			Author:      &discordgo.MessageEmbedAuthor{Name: "GUESS THE SONG"},
			Description: g.Riddle + "\n\n*Reply in chat with your guess — or tap Hint / Reveal.*",
		}, "Text mode · playback stays untouched")
		return editDeferredAI(s, i, embed, components)
	}
}

type guessJSON struct {
	Title  string `json:"title"`
	Artist string `json:"artist"`
	Riddle string `json:"riddle"`
	Hint   string `json:"hint"`
}

func parseGuess(raw string) (guessJSON, error) {
	raw = strings.TrimSpace(raw)
	if i := strings.Index(raw, "{"); i >= 0 {
		if j := strings.LastIndex(raw, "}"); j > i {
			raw = raw[i : j+1]
		}
	}
	var g guessJSON
	if err := json.Unmarshal([]byte(raw), &g); err != nil {
		return guessJSON{}, err
	}
	return g, nil
}

func (h *GameHub) handleGuessHint(s *discordgo.Session, i *discordgo.InteractionCreate, customID string) error {
	id := strings.TrimPrefix(customID, "music:guess:hint:")
	h.mu.Lock()
	round, ok := h.guess[id]
	if ok && time.Now().After(round.Expires) {
		delete(h.guess, id)
		ok = false
	}
	hint := round.Hint
	h.mu.Unlock()
	if !ok {
		return respondEphemeral(s, i, "Round expired — `/guess` again.")
	}
	if hint == "" {
		hint = "Think about the era or the artist's biggest hit."
	}
	return respondEphemeral(s, i, "Hint: "+hint)
}

func (h *GameHub) handleGuessReveal(s *discordgo.Session, i *discordgo.InteractionCreate, customID string) error {
	id := strings.TrimPrefix(customID, "music:guess:reveal:")
	h.mu.Lock()
	round, ok := h.guess[id]
	if ok {
		delete(h.guess, id)
	}
	h.mu.Unlock()
	if !ok {
		return respondEphemeral(s, i, "Already revealed or expired.")
	}
	line := "**" + round.Title + "**"
	if round.Artist != "" {
		line += " — " + round.Artist
	}
	return respondChannelEmbed(s, i, statusEmbed("Answer", line, colorFunFact))
}

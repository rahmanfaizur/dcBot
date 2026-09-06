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

// GameHub holds in-flight trivia/guess rounds and session scores.
type GameHub struct {
	client *ai.Client
	svc    *music.Service

	mu     sync.Mutex
	trivia map[string]triviaRound
	guess  map[string]guessRound
	scores map[string]map[string]int // guild -> userID -> points
}

type triviaRound struct {
	Correct int
	Expires time.Time
	AskedBy string
}

type guessRound struct {
	Title   string
	Artist  string
	Hint    string
	Expires time.Time
}

// NewGameHub creates a game coordinator.
func NewGameHub(client *ai.Client, svc *music.Service) *GameHub {
	return &GameHub{
		client: client,
		svc:    svc,
		trivia: make(map[string]triviaRound),
		guess:  make(map[string]guessRound),
		scores: make(map[string]map[string]int),
	}
}

// GameCommands returns /trivia and /guess when Groq is configured.
func GameCommands(client *ai.Client, svc *music.Service, hub *GameHub) []Command {
	if client == nil || !client.Enabled() || hub == nil {
		return nil
	}
	return []Command{
		{
			Definition: &discordgo.ApplicationCommand{
				Name:        "trivia",
				Description: "Music trivia — multiple choice (doesn't interrupt playback).",
				Options: []*discordgo.ApplicationCommandOption{
					{
						Type:        discordgo.ApplicationCommandOptionString,
						Name:        "topic",
						Description: "Optional topic — e.g. kpop, 90s, jazz, or leave blank for now playing",
						Required:    false,
					},
				},
			},
			Handler: triviaHandler(client, svc, hub),
		},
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
}

// HandleComponent routes trivia/guess buttons. Returns false if not a game control.
func (h *GameHub) HandleComponent(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) (handled bool, err error) {
	if h == nil || i.MessageComponentData().CustomID == "" {
		return false, nil
	}
	id := i.MessageComponentData().CustomID
	switch {
	case strings.HasPrefix(id, "music:trivia:"):
		return true, h.handleTriviaAnswer(s, i, id)
	case strings.HasPrefix(id, "music:guess:hint:"):
		return true, h.handleGuessHint(s, i, id)
	case strings.HasPrefix(id, "music:guess:reveal:"):
		return true, h.handleGuessReveal(s, i, id)
	default:
		return false, nil
	}
}

func triviaHandler(client *ai.Client, svc *music.Service, hub *GameHub) Handler {
	return func(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) error {
		if ok, wait := client.Allow(requesterID(i)); !ok {
			return respondEphemeral(s, i, fmt.Sprintf("Easy — try again in %s.", wait))
		}
		if err := deferChannel(s, i); err != nil {
			return err
		}
		topic := strings.TrimSpace(optionString(i, "topic"))
		if topic == "" && svc != nil {
			if snap := svc.Snapshot(i.GuildID); snap.Now != nil {
				topic = "the song currently playing: " + snap.Now.Title
				if snap.Now.Artist != "" {
					topic += " by " + snap.Now.Artist
				}
			}
		}
		if topic == "" {
			topic = "popular music"
		}

		system := `You write Discord music trivia. Reply ONLY with JSON (no markdown):
{"question":"...","choices":["A","B","C","D"],"correct":0,"explain":"one short line"}
correct is 0-3. Keep question under 200 chars. Choices short.`
		aiCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		raw, err := client.Chat(aiCtx, system, "Topic: "+topic)
		if err != nil {
			slog.Warn("trivia failed", "error", err)
			return editDeferredEphemeral(s, i, "Trivia engine is napping — try again.")
		}
		q, err := parseTrivia(raw)
		if err != nil || len(q.Choices) != 4 || q.Correct < 0 || q.Correct > 3 {
			return editDeferredEphemeral(s, i, "Couldn't build a question — try another topic.")
		}

		roundID := randomSuggestID(4)
		hub.mu.Lock()
		hub.trivia[roundID] = triviaRound{
			Correct: q.Correct,
			Expires: time.Now().Add(5 * time.Minute),
			AskedBy: requesterID(i),
		}
		hub.mu.Unlock()

		labels := []string{"A", "B", "C", "D"}
		var rows []discordgo.MessageComponent
		var row []discordgo.MessageComponent
		for idx, choice := range q.Choices {
			row = append(row, discordgo.Button{
				Label:    truncateRunes(labels[idx]+" · "+choice, 80),
				Style:    discordgo.SecondaryButton,
				CustomID: fmt.Sprintf("music:trivia:%s:%d", roundID, idx),
			})
			if len(row) == 2 || idx == 3 {
				rows = append(rows, discordgo.ActionsRow{Components: row})
				row = nil
			}
		}
		embed := withSiteFooter(&discordgo.MessageEmbed{
			Color:       colorFunFact,
			Author:      &discordgo.MessageEmbedAuthor{Name: "TRIVIA"},
			Description: "**" + q.Question + "**",
		}, "Tap an answer · no voice interrupt")
		return editDeferredAI(s, i, embed, rows)
	}
}

type triviaJSON struct {
	Question string   `json:"question"`
	Choices  []string `json:"choices"`
	Correct  int      `json:"correct"`
	Explain  string   `json:"explain"`
}

func parseTrivia(raw string) (triviaJSON, error) {
	raw = strings.TrimSpace(raw)
	if i := strings.Index(raw, "{"); i >= 0 {
		if j := strings.LastIndex(raw, "}"); j > i {
			raw = raw[i : j+1]
		}
	}
	var q triviaJSON
	if err := json.Unmarshal([]byte(raw), &q); err != nil {
		return triviaJSON{}, err
	}
	return q, nil
}

func (h *GameHub) handleTriviaAnswer(s *discordgo.Session, i *discordgo.InteractionCreate, customID string) error {
	parts := strings.Split(customID, ":")
	// music:trivia:id:idx
	if len(parts) < 4 {
		return respondEphemeral(s, i, "Invalid trivia button.")
	}
	roundID := parts[2]
	idx := 0
	fmt.Sscanf(parts[3], "%d", &idx)

	h.mu.Lock()
	round, ok := h.trivia[roundID]
	if ok && time.Now().After(round.Expires) {
		delete(h.trivia, roundID)
		ok = false
	}
	h.mu.Unlock()
	if !ok {
		return respondEphemeral(s, i, "That round expired — start a new `/trivia`.")
	}

	uid := requesterID(i)
	name := requesterName(i)
	if idx == round.Correct {
		h.addScore(i.GuildID, uid, 1)
		score := h.getScore(i.GuildID, uid)
		_ = respondChannelEmbed(s, i, statusEmbed("Trivia", fmt.Sprintf("**%s** got it! (+1 · total **%d**)", name, score), colorNowPlaying))
		return nil
	}
	return respondEphemeral(s, i, "Not quite — try another option or start a new `/trivia`.")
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

func (h *GameHub) addScore(guildID, userID string, n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.scores[guildID] == nil {
		h.scores[guildID] = make(map[string]int)
	}
	h.scores[guildID][userID] += n
}

func (h *GameHub) getScore(guildID, userID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.scores[guildID][userID]
}

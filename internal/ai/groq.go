// Package ai provides a thin Groq chat client for Discord slash commands.
package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultModel = "qwen/qwen3.8-27b"
	apiURL       = "https://api.groq.com/openai/v1/chat/completions"
	maxTokens    = 700
	cooldown     = 10 * time.Second
)

// Client talks to Groq's OpenAI-compatible chat API.
type Client struct {
	apiKey string
	model  string
	http   *http.Client

	mu       sync.Mutex
	lastByID map[string]time.Time
}

// New returns a client when apiKey is set; otherwise nil (AI disabled).
func New(apiKey, model string) *Client {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil
	}
	if strings.TrimSpace(model) == "" {
		model = defaultModel
	}
	return &Client{
		apiKey:   apiKey,
		model:    model,
		http:     &http.Client{Timeout: 60 * time.Second},
		lastByID: make(map[string]time.Time),
	}
}

// Enabled reports whether AI features are available.
func (c *Client) Enabled() bool {
	return c != nil && c.apiKey != ""
}

// Allow enforces a simple per-user cooldown. Returns remaining wait if blocked.
func (c *Client) Allow(userID string) (ok bool, wait time.Duration) {
	if !c.Enabled() {
		return false, 0
	}
	if userID == "" {
		return true, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if last, hit := c.lastByID[userID]; hit {
		if rem := cooldown - time.Since(last); rem > 0 {
			return false, rem.Round(time.Second)
		}
	}
	c.lastByID[userID] = time.Now()
	return true, 0
}

// Chat sends a system + user message and returns the assistant reply.
func (c *Client) Chat(ctx context.Context, system, user string) (string, error) {
	return c.ChatMessages(ctx, system, nil, user)
}

// ChatMessages sends system + optional history + the latest user message.
func (c *Client) ChatMessages(ctx context.Context, system string, history []ChatMessage, user string) (string, error) {
	text, err := c.complete(ctx, system, history, user, maxTokens, 0.7)
	if err != nil {
		return "", err
	}
	return truncateDiscord(text), nil
}

// ChatJSON is for structured game payloads: a larger token budget and no
// Discord-length truncation, which would cut a JSON document in half.
func (c *Client) ChatJSON(ctx context.Context, system, user string, tokens int, temperature float64) (string, error) {
	if tokens <= 0 {
		tokens = maxTokens
	}
	text, err := c.complete(ctx, system, nil, user, tokens, temperature)
	if err != nil {
		return "", err
	}
	return StripThinking(text), nil
}

// StripThinking removes <think>…</think> blocks some reasoning models emit
// inline, so JSON extraction does not trip over braces inside them.
func StripThinking(text string) string {
	for {
		start := strings.Index(text, "<think>")
		if start < 0 {
			break
		}
		end := strings.Index(text[start:], "</think>")
		if end < 0 {
			text = text[:start]
			break
		}
		text = text[:start] + text[start+end+len("</think>"):]
	}
	return strings.TrimSpace(text)
}

func (c *Client) complete(ctx context.Context, system string, history []ChatMessage, user string, tokens int, temperature float64) (string, error) {
	if !c.Enabled() {
		return "", fmt.Errorf("AI is not configured")
	}
	system = strings.TrimSpace(system)
	user = strings.TrimSpace(user)
	if user == "" {
		return "", fmt.Errorf("empty prompt")
	}

	messages := make([]map[string]string, 0, len(history)+2)
	if system != "" {
		messages = append(messages, map[string]string{"role": "system", "content": system})
	}
	for _, msg := range history {
		role := strings.TrimSpace(msg.Role)
		content := strings.TrimSpace(msg.Content)
		if role == "" || content == "" {
			continue
		}
		if role != "user" && role != "assistant" && role != "system" {
			role = "user"
		}
		messages = append(messages, map[string]string{"role": role, "content": content})
	}
	messages = append(messages, map[string]string{"role": "user", "content": user})

	body := map[string]any{
		"model":       c.model,
		"messages":    messages,
		"temperature": temperature,
		"max_tokens":  tokens,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")

	res, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", fmt.Errorf("groq HTTP %d: %s", res.StatusCode, truncate(string(raw), 200))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				Reasoning string `json:"reasoning"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("empty AI response")
	}
	text := strings.TrimSpace(parsed.Choices[0].Message.Content)
	if text == "" {
		text = strings.TrimSpace(parsed.Choices[0].Message.Reasoning)
	}
	if text == "" {
		return "", fmt.Errorf("empty AI response")
	}
	return text, nil
}

// TrackPick is a playable song suggestion from the model.
type TrackPick struct {
	Title  string `json:"title"`
	Artist string `json:"artist"`
	Query  string `json:"query"`
}

// Reply is a chat message plus optional playable tracks.
type Reply struct {
	Message string      `json:"message"`
	Tracks  []TrackPick `json:"tracks"`
}

// Suggest asks the model for JSON: {message, tracks[]} so Discord can attach play buttons.
func (c *Client) Suggest(ctx context.Context, system, user string) (Reply, error) {
	raw, err := c.Chat(ctx, system, user)
	if err != nil {
		return Reply{}, err
	}
	reply, err := parseReplyJSON(raw)
	if err != nil {
		// Model ignored JSON — still show the text, no buttons.
		return Reply{Message: raw}, nil
	}
	reply.Message = truncateDiscord(strings.TrimSpace(reply.Message))
	if reply.Message == "" {
		reply.Message = raw
	}
	cleaned := make([]TrackPick, 0, len(reply.Tracks))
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

func parseReplyJSON(raw string) (Reply, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "```") {
		raw = strings.TrimPrefix(raw, "```json")
		raw = strings.TrimPrefix(raw, "```JSON")
		raw = strings.TrimPrefix(raw, "```")
		if i := strings.LastIndex(raw, "```"); i >= 0 {
			raw = raw[:i]
		}
		raw = strings.TrimSpace(raw)
	}
	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start < 0 || end <= start {
		return Reply{}, fmt.Errorf("no json object")
	}
	raw = raw[start : end+1]
	var reply Reply
	if err := json.Unmarshal([]byte(raw), &reply); err != nil {
		return Reply{}, err
	}
	return reply, nil
}

// ParseReplyJSON extracts a Suggest-style reply from model text.
func ParseReplyJSON(raw string) (Reply, error) {
	return parseReplyJSON(raw)
}

// PolishFact turns a Wikipedia/raw fact into a short Discord-friendly line.
func (c *Client) PolishFact(ctx context.Context, artist, title, raw string) (string, error) {
	system := "You polish song trivia for a Discord music bot. Reply with ONE short fun fact (max 2 sentences). No preamble, no hashtags."
	user := fmt.Sprintf("Artist: %s\nTitle: %s\nSource: %s", artist, title, raw)
	return c.Chat(ctx, system, user)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func truncateDiscord(s string) string {
	const limit = 1900
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "…"
}

// ExtractJSON returns the outermost JSON object in model text, tolerating
// code fences, reasoning blocks and chatter before or after it.
func ExtractJSON(raw string) (string, error) {
	raw = StripThinking(raw)
	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start < 0 || end <= start {
		return "", fmt.Errorf("no json object in AI reply")
	}
	return raw[start : end+1], nil
}

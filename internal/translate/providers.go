package translate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	// A separate model from /ask (qwen) so translations get their own free daily quota.
	defaultGroqModel   = "openai/gpt-oss-20b"
	defaultGeminiModel = "gemini-flash-lite-latest"
	groqURL            = "https://api.groq.com/openai/v1/chat/completions"
	geminiURLFormat    = "https://generativelanguage.googleapis.com/v1beta/models/%s:generateContent"
)

type groqProvider struct {
	http  *http.Client
	key   string
	model string
}

func newGroq(c *http.Client, key, model string) *groqProvider {
	if strings.TrimSpace(model) == "" {
		model = defaultGroqModel
	}
	return &groqProvider{http: c, key: key, model: model}
}

func (g *groqProvider) Name() string { return "Groq" }

func (g *groqProvider) Complete(ctx context.Context, system, user string) (string, error) {
	body := map[string]any{
		"model": g.model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"temperature": 0.2,
		"max_tokens":  1500,
	}
	if strings.HasPrefix(g.model, "openai/gpt-oss") {
		// Translation needs little thinking; keeps token use (and quota) low.
		body["reasoning_effort"] = "low"
	}
	raw, err := postJSON(ctx, g.http, groqURL, map[string]string{"Authorization": "Bearer " + g.key}, body)
	if err != nil {
		return "", fmt.Errorf("groq: %w", err)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("groq: decode: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("groq: no choices")
	}
	return parsed.Choices[0].Message.Content, nil
}

type geminiProvider struct {
	http  *http.Client
	key   string
	model string
}

func newGemini(c *http.Client, key, model string) *geminiProvider {
	if strings.TrimSpace(model) == "" {
		model = defaultGeminiModel
	}
	return &geminiProvider{http: c, key: key, model: model}
}

func (g *geminiProvider) Name() string { return "Gemini" }

func (g *geminiProvider) Complete(ctx context.Context, system, user string) (string, error) {
	body := map[string]any{
		"systemInstruction": map[string]any{"parts": []map[string]string{{"text": system}}},
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]string{{"text": user}}},
		},
		"generationConfig": map[string]any{
			"temperature":      0.2,
			"responseMimeType": "application/json",
		},
	}
	endpoint := fmt.Sprintf(geminiURLFormat, url.PathEscape(g.model))
	// Key goes in a header, never in the URL, so it cannot leak into logs.
	raw, err := postJSON(ctx, g.http, endpoint, map[string]string{"x-goog-api-key": g.key}, body)
	if err != nil {
		return "", fmt.Errorf("gemini: %w", err)
	}
	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("gemini: decode: %w", err)
	}
	if len(parsed.Candidates) == 0 {
		return "", fmt.Errorf("gemini: no candidates")
	}
	var sb strings.Builder
	for _, p := range parsed.Candidates[0].Content.Parts {
		sb.WriteString(p.Text)
	}
	return sb.String(), nil
}

func postJSON(ctx context.Context, c *http.Client, endpoint string, headers map[string]string, body any) ([]byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		snippet := string(raw)
		if len(snippet) > 200 {
			snippet = snippet[:200] + "…"
		}
		return nil, fmt.Errorf("HTTP %d: %s", res.StatusCode, snippet)
	}
	return raw, nil
}

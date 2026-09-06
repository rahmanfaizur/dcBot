package ai

import (
	"sync"
)

const maxHistoryTurns = 8 // user+assistant pairs roughly (16 messages)

// ChatMessage is one turn in a remembered conversation.
type ChatMessage struct {
	Role    string
	Content string
}

// Memory stores recent slash-command chat turns per Discord user.
type Memory struct {
	mu   sync.Mutex
	byID map[string][]ChatMessage
}

// NewMemory creates an empty conversation memory store.
func NewMemory() *Memory {
	return &Memory{byID: make(map[string][]ChatMessage)}
}

// History returns a copy of recent messages for a user.
func (m *Memory) History(userID string) []ChatMessage {
	if m == nil || userID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	src := m.byID[userID]
	out := make([]ChatMessage, len(src))
	copy(out, src)
	return out
}

// Append adds a message and trims to the recent window.
func (m *Memory) Append(userID, role, content string) {
	if m == nil || userID == "" || content == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	msgs := append(m.byID[userID], ChatMessage{Role: role, Content: content})
	const maxMsgs = maxHistoryTurns * 2
	if len(msgs) > maxMsgs {
		msgs = msgs[len(msgs)-maxMsgs:]
	}
	m.byID[userID] = msgs
}

// Clear removes memory for a user.
func (m *Memory) Clear(userID string) {
	if m == nil || userID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.byID, userID)
}

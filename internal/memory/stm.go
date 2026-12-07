package memory

import (
	"strings"
	"sync"
	"time"

	"github.com/marce555/pixel/internal/llm"
)

// STM (Short Term Memory) represents the active, immediate context (RAM).
type STM struct {
	mu           sync.RWMutex
	messages     []llm.Message
	limit        int // Max messages to keep in STM
	lastActivity time.Time
	deviceSTMs   map[string]*STM
}

func normalizeSTMDevice(device string) string {
	clean := strings.ToLower(strings.TrimSpace(device))
	if clean == "android" || clean == "mobile" || clean == "phone" || clean == "web-mobile" {
		return "android"
	}
	return "pc"
}

// ForDevice returns the isolated STM instance associated with the given client device ("pc" or "android").
func (s *STM) ForDevice(device string) *STM {
	if s == nil {
		return nil
	}
	if normalizeSTMDevice(device) != "android" {
		return s
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deviceSTMs == nil {
		s.deviceSTMs = make(map[string]*STM)
	}
	sub, ok := s.deviceSTMs["android"]
	if !ok || sub == nil {
		limit := 12
		if s.limit > limit {
			limit = s.limit
		}
		sub = NewSTM(limit)
		s.deviceSTMs["android"] = sub
	}
	return sub
}

// SetDeviceSTM associates an explicit STM instance with a client device (used in tests or custom wiring).
func (s *STM) SetDeviceSTM(device string, sub *STM) {
	if s == nil || sub == nil || normalizeSTMDevice(device) != "android" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deviceSTMs == nil {
		s.deviceSTMs = make(map[string]*STM)
	}
	s.deviceSTMs["android"] = sub
}

// AddMessageForDevice appends a message to the STM belonging to the given device.
func (s *STM) AddMessageForDevice(device string, msg llm.Message) {
	if target := s.ForDevice(device); target != nil {
		target.AddMessage(msg)
	}
}

// GetMessagesForDevice returns messages from the STM belonging to the given device.
func (s *STM) GetMessagesForDevice(device string) []llm.Message {
	if target := s.ForDevice(device); target != nil {
		return target.GetMessages()
	}
	return nil
}

func NewSTM(limit int) *STM {
	return &STM{
		messages:     make([]llm.Message, 0),
		limit:        limit,
		lastActivity: time.Now(),
	}
}

func (s *STM) AddMessage(msg llm.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now()
	}

	s.messages = append(s.messages, msg)
	s.lastActivity = time.Now()

	// If we exceed limit, we could trigger a "Sleep" or just drop oldest (FIFO)
	if len(s.messages) > s.limit {
		// Drop the oldest message (or ideally, summarize it later)
		s.messages = s.messages[1:]
	}
}

// AddPassiveMessage appends a message to STM without resetting lastActivity.
// Used for autonomous background reflections (e.g., Gemini exchange) so they don't reset idle timers.
func (s *STM) AddPassiveMessage(msg llm.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now()
	}

	s.messages = append(s.messages, msg)
	if len(s.messages) > s.limit {
		s.messages = s.messages[1:]
	}
}

func (s *STM) GetMessages() []llm.Message {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Return a copy to avoid race conditions
	msgs := make([]llm.Message, len(s.messages))
	copy(msgs, s.messages)
	return msgs
}

func (s *STM) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = make([]llm.Message, 0)
}

func (s *STM) RemoveOldest(count int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if count > len(s.messages) {
		count = len(s.messages)
	}
	s.messages = s.messages[count:]
}

// RemoveGeminiExchanges removes autonomous Gemini dialogues from the active chat discussion stream.
func (s *STM) RemoveGeminiExchanges() {
	s.mu.Lock()
	defer s.mu.Unlock()
	cleaned := make([]llm.Message, 0, len(s.messages))
	for _, m := range s.messages {
		if strings.Contains(m.Content, "[Échange autonome avec Gemini]") || strings.Contains(m.Content, "[Échange avec Gemini]") {
			continue
		}
		cleaned = append(cleaned, m)
	}
	s.messages = cleaned
}

func (s *STM) IsFull() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.messages) >= s.limit
}

func (s *STM) GetLastActivity() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastActivity
}

// TouchActivity refreshes the STM last-activity timestamp (e.g., while TTS is still being
// streamed/played to a Bluetooth car head-unit) so active dialog follow-ups are not rejected.
func (s *STM) TouchActivity() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActivity = time.Now()
}

// GetLastGlobalActivity returns the most recent activity timestamp across the primary (PC) STM
// and all isolated device STMs (e.g. Android), preventing background agents from firing while
// the user is actively chatting from a smartphone.
func (s *STM) GetLastGlobalActivity() time.Time {
	if s == nil {
		return time.Time{}
	}
	s.mu.RLock()
	latest := s.lastActivity
	subs := make([]*STM, 0, len(s.deviceSTMs))
	for _, sub := range s.deviceSTMs {
		if sub != nil {
			subs = append(subs, sub)
		}
	}
	s.mu.RUnlock()

	for _, sub := range subs {
		if t := sub.GetLastActivity(); t.After(latest) {
			latest = t
		}
	}
	return latest
}

package agent

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/marce555/pixel/internal/llm"
	"github.com/marce555/pixel/internal/memory"
	"github.com/marce555/pixel/internal/resourceagent"
)

type stubSleepLLM struct {
	err          error
	response     string
	calls        int
	lastMessages []llm.Message
}

func (s *stubSleepLLM) Generate(ctx context.Context, messages []llm.Message) (string, error) {
	s.calls++
	s.lastMessages = messages
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if s.err != nil {
		return "", s.err
	}
	return s.response, nil
}

func (s *stubSleepLLM) GenerateStream(ctx context.Context, messages []llm.Message) (<-chan string, <-chan error) {
	out := make(chan string)
	errs := make(chan error, 1)
	close(out)
	close(errs)
	return out, errs
}

func (s *stubSleepLLM) CreateEmbedding(ctx context.Context, text string) ([]float32, error) {
	return []float32{0.1, 0.2, 0.3}, nil
}

func populateSTM(stm *memory.STM, count int) {
	for i := 0; i < count; i++ {
		role := llm.RoleUser
		if i%2 == 1 {
			role = llm.RoleAssistant
		}
		stm.AddMessage(llm.Message{
			Role:      role,
			Content:   fmt.Sprintf("message-%d", i),
			Timestamp: time.Now(),
		})
	}
}

func TestSleepManager_CanceledContextKeepsSTMIntact(t *testing.T) {
	stm := memory.NewSTM(8)
	populateSTM(stm, 8)

	prov := &stubSleepLLM{}
	sm := NewSleepManager(stm, nil, nil, resourceagent.NewResourceAgent(stm), nil, prov)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	sm.TriggerSleepCycle(ctx)

	if got := len(stm.GetMessages()); got != 8 {
		t.Fatalf("expected all 8 STM messages preserved on canceled context, got %d", got)
	}
	if sm.isInBackoff() {
		t.Fatalf("canceled context should not trigger failure backoff")
	}
}

func TestSleepManager_NetworkErrorPreservesLast4AndSetsBackoff(t *testing.T) {
	stm := memory.NewSTM(8)
	populateSTM(stm, 8) // STM is full

	prov := &stubSleepLLM{err: errors.New("dial tcp 127.0.0.1:18082: connect: connection refused")}
	sm := NewSleepManager(stm, nil, nil, resourceagent.NewResourceAgent(stm), nil, prov)

	sm.TriggerSleepCycle(context.Background())

	msgs := stm.GetMessages()
	if len(msgs) < minActiveSTMRetention {
		t.Fatalf("expected at least %d recent messages preserved on LLM error, got %d", minActiveSTMRetention, len(msgs))
	}
	if msgs[len(msgs)-1].Content != "message-7" {
		t.Fatalf("expected newest message preserved, got %q", msgs[len(msgs)-1].Content)
	}
	if !sm.isInBackoff() {
		t.Fatalf("expected backoff to be armed after LLM network error")
	}
}

func TestSleepManager_NetworkErrorNonFullSTMDropsNothing(t *testing.T) {
	stm := memory.NewSTM(20)
	populateSTM(stm, 6) // Not full

	prov := &stubSleepLLM{err: errors.New("connection refused")}
	sm := NewSleepManager(stm, nil, nil, resourceagent.NewResourceAgent(stm), nil, prov)

	sm.TriggerSleepCycle(context.Background())

	if got := len(stm.GetMessages()); got != 6 {
		t.Fatalf("expected non-full STM untouched on LLM error, got %d messages", got)
	}
	if !sm.isInBackoff() {
		t.Fatalf("expected backoff armed after LLM error")
	}
}

func TestSleepManager_ActiveConversationOnlyConsolidatesOlderHalf(t *testing.T) {
	stm := memory.NewSTM(10)
	populateSTM(stm, 8) // Active conversation (lastActivity = now < 2m)

	prov := &stubSleepLLM{response: `{"volatile_updates":{},"volatile_deletions":[],"memory_entries":[]}`}
	sm := NewSleepManager(stm, nil, nil, resourceagent.NewResourceAgent(stm), nil, prov)

	sm.TriggerSleepCycle(context.Background())

	msgs := stm.GetMessages()
	if len(msgs) != 4 {
		t.Fatalf("expected active conversation to keep 4 recent messages after consolidating older half, got %d", len(msgs))
	}
	if msgs[0].Content != "message-4" || msgs[3].Content != "message-7" {
		t.Fatalf("unexpected retained messages: first=%q last=%q", msgs[0].Content, msgs[3].Content)
	}
	if sm.isInBackoff() {
		t.Fatalf("successful consolidation should keep backoff cleared")
	}
}

func TestSleepManager_GlobalActivityAndWaitForQuietCancel(t *testing.T) {
	stm := memory.NewSTM(10)
	// Simulate Android activity updating newer than PC STM
	time.Sleep(15 * time.Millisecond)
	stm.ForDevice("android").TouchActivity()

	if !stm.GetLastGlobalActivity().After(stm.GetLastActivity()) {
		t.Fatalf("expected GetLastGlobalActivity to reflect newer Android STM activity")
	}

	sm := NewSleepManager(stm, nil, nil, resourceagent.NewResourceAgent(stm), nil, &stubSleepLLM{})
	ctx := sm.SharedBackgroundContext()

	done := make(chan bool, 1)
	go func() {
		done <- sm.WaitForQuiet(ctx, 10*time.Second)
	}()

	time.Sleep(30 * time.Millisecond)
	sm.CancelBackgroundTasks()

	select {
	case ok := <-done:
		if ok {
			t.Fatalf("expected WaitForQuiet to return false when canceled by new user turn")
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("WaitForQuiet did not abort promptly on CancelBackgroundTasks")
	}
}

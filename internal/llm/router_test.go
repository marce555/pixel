package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockSystemd struct {
	mu      sync.Mutex
	actions []string
	active  map[string]bool
	onStart func(unit string)
	onStop  func(unit string)
}

func newMockSystemd() *mockSystemd {
	return &mockSystemd{active: make(map[string]bool)}
}

func (m *mockSystemd) Start(_ context.Context, unit string) error {
	m.mu.Lock()
	m.actions = append(m.actions, "start:"+unit)
	m.active[unit] = true
	cb := m.onStart
	m.mu.Unlock()
	if cb != nil {
		cb(unit)
	}
	return nil
}

func (m *mockSystemd) Stop(_ context.Context, unit string) error {
	m.mu.Lock()
	m.actions = append(m.actions, "stop:"+unit)
	m.active[unit] = false
	cb := m.onStop
	m.mu.Unlock()
	if cb != nil {
		cb(unit)
	}
	return nil
}

func (m *mockSystemd) IsActive(_ context.Context, unit string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active[unit] {
		return "active", nil
	}
	return "inactive", nil
}

func TestQwen4DynamicReasoningVisionAndTools(t *testing.T) {
	var lastPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastPayload = body

		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"pensée secrète\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Bonjour Marcelo !\"}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}

		if tools, ok := body["tools"]; ok && tools != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{
						"finish_reason": "tool_calls",
						"message": map[string]any{
							"role":              "assistant",
							"content":           "",
							"reasoning_content": "Je dois vérifier la météo via l'outil.",
							"tool_calls": []map[string]any{
								{
									"id":   "call_1",
									"type": "function",
									"function": map[string]any{
										"name":      "get_weather",
										"arguments": `{"city":"Lyon"}`,
									},
								},
							},
						},
					},
				},
				"usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 12},
			})
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"finish_reason": "stop",
					"message": map[string]any{
						"role":              "assistant",
						"reasoning_content": "Réflexion interne approfondie.",
						"content":           "<think>doublon</think>Réponse finale propre.",
					},
				},
			},
			"usage": map[string]any{"prompt_tokens": 15, "completion_tokens": 8},
		})
	}))
	defer srv.Close()

	p := NewOpenAICompatibleProvider(srv.URL, "", "qwen4-35b-a3b", "")
	p.SetSupportsReasoningEffort(true)

	// 1. Realtime mode -> reasoning_effort=off & enable_thinking=false & cache_prompt=true on local server
	resRT, err := p.GenerateDetailed(WithProfile(context.Background(), ProfileRealtime), []Message{
		{Role: RoleUser, Content: "Salut"},
	}, 128)
	if err != nil {
		t.Fatalf("realtime GenerateDetailed failed: %v", err)
	}
	if resRT.Content != "Réponse finale propre." {
		t.Fatalf("expected clean content without think tags, got %q", resRT.Content)
	}
	if !strings.Contains(resRT.ReasoningContent, "Réflexion interne approfondie.") {
		t.Fatalf("expected reasoning_content preserved separately, got %q", resRT.ReasoningContent)
	}
	if lastPayload["reasoning_effort"] != "off" {
		t.Fatalf("expected reasoning_effort=off for realtime, got %v", lastPayload["reasoning_effort"])
	}
	if lastPayload["cache_prompt"] != true {
		t.Fatalf("expected cache_prompt=true on local llama-server endpoint, got %v", lastPayload["cache_prompt"])
	}
	ctk, _ := lastPayload["chat_template_kwargs"].(map[string]any)
	if ctk["enable_thinking"] != false || ctk["reasoning_effort"] != "off" {
		t.Fatalf("expected enable_thinking=false & reasoning_effort=off for realtime, got %v", ctk)
	}

	// 1b. Balanced mode -> Qwen4 native "low" (never "medium" which triggers HTTP 400 on Qwen4 Jinja template)
	_, err = p.GenerateDetailed(WithProfile(context.Background(), ProfileBalanced), []Message{
		{Role: RoleUser, Content: "Explique-moi le KV cache"},
	}, 256)
	if err != nil {
		t.Fatalf("balanced GenerateDetailed failed: %v", err)
	}
	if lastPayload["reasoning_effort"] != "low" {
		t.Fatalf("expected reasoning_effort=low for balanced, got %v", lastPayload["reasoning_effort"])
	}
	ctk, _ = lastPayload["chat_template_kwargs"].(map[string]any)
	if ctk["enable_thinking"] != true || ctk["reasoning_effort"] != "low" {
		t.Fatalf("expected enable_thinking=true & reasoning_effort=low for balanced, got %v", ctk)
	}

	// 2. Analytical mode -> reasoning_effort=high & enable_thinking=true
	_, err = p.GenerateDetailed(WithProfile(context.Background(), ProfileAnalytical), []Message{
		{Role: RoleUser, Content: "Analyse scientifique"},
	}, 256)
	if err != nil {
		t.Fatalf("analytical GenerateDetailed failed: %v", err)
	}
	if lastPayload["reasoning_effort"] != "high" {
		t.Fatalf("expected reasoning_effort=high for analytical, got %v", lastPayload["reasoning_effort"])
	}
	ctk, _ = lastPayload["chat_template_kwargs"].(map[string]any)
	if ctk["enable_thinking"] != true {
		t.Fatalf("expected enable_thinking=true for analytical, got %v", ctk["enable_thinking"])
	}

	// 3. Streaming must suppress delta.reasoning_content and emit only delta.content
	outCh, errCh := p.GenerateStream(WithProfile(context.Background(), ProfileRealtime), []Message{
		{Role: RoleUser, Content: "Dis bonjour"},
	})
	var streamed strings.Builder
	for chunk := range outCh {
		streamed.WriteString(chunk)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if streamed.String() != "Bonjour Marcelo !" {
		t.Fatalf("expected streamed content without reasoning, got %q", streamed.String())
	}

	// 4. Native Vision payload
	visResp, err := p.GenerateVision(context.Background(), "Décris", "data:image/jpeg;base64,AAAA", 64)
	if err != nil {
		t.Fatalf("GenerateVision failed: %v", err)
	}
	if visResp != "Réponse finale propre." {
		t.Fatalf("unexpected vision reply: %q", visResp)
	}
	if lastPayload["reasoning_effort"] != "off" {
		t.Fatalf("vision should run in realtime/off reasoning mode, got %v", lastPayload["reasoning_effort"])
	}

	// 5. Strict Tool-Calling
	toolsRes, err := p.GenerateWithTools(WithProfile(context.Background(), ProfileAnalytical), []Message{
		{Role: RoleUser, Content: "Quel temps fait-il à Lyon ?"},
	}, []Tool{
		{
			Function: ToolFunction{
				Name:        "get_weather",
				Description: "Donne la météo",
				Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
			},
		},
	}, "auto", 256)
	if err != nil {
		t.Fatalf("GenerateWithTools failed: %v", err)
	}
	if len(toolsRes.ToolCalls) != 1 || toolsRes.ToolCalls[0].Function.Name != "get_weather" {
		t.Fatalf("expected 1 get_weather tool_call, got %+v", toolsRes.ToolCalls)
	}
	if toolsRes.ReasoningContent == "" {
		t.Fatalf("expected reasoning_content captured alongside tool_call")
	}
}

func TestLLMRouterHotSwapMemoryExclusivityAndCircuitBreaker(t *testing.T) {
	var qwen35Up atomic.Bool
	var qwen4Up atomic.Bool
	var qwen4ShouldFail atomic.Bool
	qwen35Up.Store(true)

	srv35 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !qwen35Up.Load() {
			http.Error(w, "stopped", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		// Ensure qwen35-9b receives NO Qwen4-specific reasoning_effort parameter
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, hasRE := body["reasoning_effort"]; hasRE {
			http.Error(w, "unexpected reasoning_effort on qwen35", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "from-qwen35"}},
			},
			"usage": map[string]any{"completion_tokens": 5},
		})
	}))
	defer srv35.Close()

	srv4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !qwen4Up.Load() {
			http.Error(w, "stopped", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if qwen4ShouldFail.Load() {
			http.Error(w, "CUDA out of memory", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "from-qwen4"}},
			},
			"usage": map[string]any{"completion_tokens": 6},
		})
	}))
	defer srv4.Close()

	mockSys := newMockSystemd()
	mockSys.active["pixel-llm-qwen35.service"] = true
	mockSys.onStop = func(unit string) {
		if unit == "pixel-llm-qwen35.service" || unit == "llama-cuda.service" {
			qwen35Up.Store(false)
		}
		if unit == "pixel-llm-qwen4.service" {
			qwen4Up.Store(false)
		}
	}
	mockSys.onStart = func(unit string) {
		if unit == "pixel-llm-qwen4.service" {
			qwen4Up.Store(true)
		}
		if unit == "pixel-llm-qwen35.service" {
			qwen35Up.Store(true)
		}
	}

	profiles := map[string]LLMProfileConfig{
		ProfileIDQwen35: {
			ID:                      ProfileIDQwen35,
			Label:                   "Qwen3.5-9B",
			BaseURL:                 srv35.URL + "/v1",
			Model:                   "qwen3.5:9b",
			SystemdUnit:             "pixel-llm-qwen35.service",
			SupportsReasoningEffort: false,
		},
		ProfileIDQwen4: {
			ID:                      ProfileIDQwen4,
			Label:                   "Qwen4-35B-A3B",
			BaseURL:                 srv4.URL + "/v1",
			Model:                   "qwen4-35b-a3b",
			SystemdUnit:             "pixel-llm-qwen4.service",
			SupportsReasoningEffort: true,
		},
	}

	router := NewLLMRouter(ProfileIDQwen35, profiles)
	router.ManageSystemd = true
	router.PauseVulkanOnQwen4 = true
	router.Systemd = mockSys
	router.SwitchWaitTimeout = 5 * time.Second

	var lastChangedID string
	var lastChangedReason string
	router.OnProfileChanged = func(newID string, _ LLMProfileConfig, reason string) {
		lastChangedID = newID
		lastChangedReason = reason
	}

	// 1. Initial call hits Qwen3.5 cleanly
	resp, err := router.Generate(context.Background(), []Message{{Role: RoleUser, Content: "hi"}})
	if err != nil || resp != "from-qwen35" {
		t.Fatalf("expected from-qwen35, got %q (err=%v)", resp, err)
	}

	// 2. Hot-swap to Qwen4 -> must stop Qwen3.5 + llama-vulkan BEFORE starting Qwen4
	if err := router.SwitchProfile(context.Background(), ProfileIDQwen4); err != nil {
		t.Fatalf("SwitchProfile to qwen4 failed: %v", err)
	}
	if router.ActiveProfileID() != ProfileIDQwen4 {
		t.Fatalf("expected active profile %s, got %s", ProfileIDQwen4, router.ActiveProfileID())
	}
	if lastChangedID != ProfileIDQwen4 {
		t.Fatalf("OnProfileChanged did not fire for %s", ProfileIDQwen4)
	}

	mockSys.mu.Lock()
	actions := strings.Join(mockSys.actions, ",")
	mockSys.mu.Unlock()
	stopIdx := strings.Index(actions, "stop:pixel-llm-qwen35.service")
	stopVulkanIdx := strings.Index(actions, "stop:llama-vulkan.service")
	startIdx := strings.Index(actions, "start:pixel-llm-qwen4.service")
	if stopIdx == -1 || stopVulkanIdx == -1 || startIdx == -1 || stopIdx > startIdx || stopVulkanIdx > startIdx {
		t.Fatalf("expected stop Qwen3.5 & Vulkan BEFORE start Qwen4; got sequence: %s", actions)
	}

	resp, err = router.Generate(context.Background(), []Message{{Role: RoleUser, Content: "hi"}})
	if err != nil || resp != "from-qwen4" {
		t.Fatalf("expected from-qwen4, got %q (err=%v)", resp, err)
	}

	// 3. Circuit-breaker: 3 consecutive 500 errors on Qwen4 -> auto-rollback to Qwen3.5!
	qwen4ShouldFail.Store(true)
	_, err1 := router.Generate(context.Background(), []Message{{Role: RoleUser, Content: "fail 1"}})
	if err1 == nil {
		t.Fatalf("expected error on failure 1")
	}
	if router.ActiveProfileID() != ProfileIDQwen4 {
		t.Fatalf("should still be on qwen4 after 1 failure")
	}
	_, err2 := router.Generate(context.Background(), []Message{{Role: RoleUser, Content: "fail 2"}})
	if err2 == nil {
		t.Fatalf("expected error on failure 2")
	}
	if router.ActiveProfileID() != ProfileIDQwen4 {
		t.Fatalf("should still be on qwen4 after 2 failures")
	}
	// 3rd failure triggers circuit-breaker rollback AND transparently retries on Qwen3.5!
	resp3, err3 := router.Generate(context.Background(), []Message{{Role: RoleUser, Content: "fail 3 -> rollback"}})
	if err3 != nil || resp3 != "from-qwen35" {
		t.Fatalf("expected transparent retry on qwen35 after 3rd failure, got %q (err=%v)", resp3, err3)
	}
	if router.ActiveProfileID() != ProfileIDQwen35 {
		t.Fatalf("expected automatic rollback to %s, got %s", ProfileIDQwen35, router.ActiveProfileID())
	}
	if !strings.HasPrefix(lastChangedReason, "circuit_breaker") {
		t.Fatalf("expected circuit_breaker rollback reason, got %q", lastChangedReason)
	}
}

func TestMultiSlotKVPinningIsolation(t *testing.T) {
	var mu sync.Mutex
	var recordedSlots []any
	var recordedCachePrompt []any
	var sawSlotOnSingleSlot bool

	srvQwen4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		recordedSlots = append(recordedSlots, body["id_slot"])
		recordedCachePrompt = append(recordedCachePrompt, body["cache_prompt"])
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}},
			},
		})
	}))
	defer srvQwen4.Close()

	srvSingle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["id_slot"]; ok {
			mu.Lock()
			sawSlotOnSingleSlot = true
			mu.Unlock()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "single-ok"}},
			},
		})
	}))
	defer srvSingle.Close()

	mockSys := newMockSystemd()
	mockSys.active["pixel-llm-qwen4.service"] = true

	router := NewLLMRouter(ProfileIDQwen4, map[string]LLMProfileConfig{
		ProfileIDQwen4: {
			ID:                      ProfileIDQwen4,
			Label:                   "Qwen4-35B-A3B",
			BaseURL:                 srvQwen4.URL + "/v1",
			Model:                   "Qwen4-35B-A3B",
			SystemdUnit:             "pixel-llm-qwen4.service",
			SupportsReasoningEffort: true,
		},
	})
	router.Systemd = mockSys

	// Two AdaptiveProviders sharing the same LLMRouter: chat -> slot 0, background -> slot 1
	chatProv := NewAdaptiveProvider("local", "", "", "", srvQwen4.URL+"/v1", "Qwen4-35B-A3B")
	chatProv.SetLocalRouter(router)
	chatProv.SetDefaultSlotID(SlotChat)

	bgProv := NewAdaptiveProvider("local", "", "", "", srvQwen4.URL+"/v1", "Qwen4-35B-A3B")
	bgProv.SetLocalRouter(router)
	bgProv.SetDefaultSlotID(SlotBackground)

	// 1. Chat request -> slot 0
	if _, err := chatProv.Generate(context.Background(), []Message{{Role: RoleUser, Content: "bonjour"}}); err != nil {
		t.Fatalf("chat Generate failed: %v", err)
	}
	// 2. Background request on shared router -> slot 1
	if _, err := bgProv.Generate(context.Background(), []Message{{Role: RoleUser, Content: "tache de fond"}}); err != nil {
		t.Fatalf("bg Generate failed: %v", err)
	}
	// 3. Explicit context override on chatProv -> slot 1
	if _, err := chatProv.Generate(WithSlotID(context.Background(), SlotBackground), []Message{{Role: RoleUser, Content: "helper"}}); err != nil {
		t.Fatalf("override Generate failed: %v", err)
	}
	// 4. Vision on chatProv -> slot 1 (must never evict chat slot 0)
	if _, err := chatProv.GenerateVision(context.Background(), "décris", "data:image/jpeg;base64,AAAA", 64); err != nil {
		t.Fatalf("vision failed: %v", err)
	}
	// 5. Unreachable NPU falling back to Qwen4 -> slot 1
	npuFallback := NewAdaptiveProvider("local", "", "", "", "http://127.0.0.1:1/v1", "qwen3.5:2b")
	npuFallback.SetLocalFallback(srvQwen4.URL+"/v1", "Qwen4-35B-A3B")
	npuFallback.SetDefaultSlotID(SlotBackground)
	if _, err := npuFallback.Generate(context.Background(), []Message{{Role: RoleUser, Content: "npu fallback"}}); err != nil {
		t.Fatalf("npu fallback Generate failed: %v", err)
	}

	mu.Lock()
	got := append([]any(nil), recordedSlots...)
	gotCache := append([]any(nil), recordedCachePrompt...)
	mu.Unlock()
	expected := []float64{0, 1, 1, 1, 1}
	expectedCache := []bool{true, false, false, false, false}
	if len(got) != len(expected) {
		t.Fatalf("expected %d requests, got %d (%v)", len(expected), len(got), got)
	}
	for i, want := range expected {
		v, ok := got[i].(float64)
		if !ok || v != want {
			t.Fatalf("request %d: expected id_slot=%v, got %v (all=%v)", i, want, got[i], got)
		}
		cv, cok := gotCache[i].(bool)
		if !cok || cv != expectedCache[i] {
			t.Fatalf("request %d: expected cache_prompt=%v for slot %v, got %v (all=%v)", i, expectedCache[i], want, gotCache[i], gotCache)
		}
	}

	// 6. Single-slot backend (qwen3.5:9b on -np 1) must NOT receive id_slot
	singleProv := NewOpenAICompatibleProvider(srvSingle.URL+"/v1", "", "qwen3.5:9b", "")
	singleProv.SetDefaultSlotID(SlotBackground)
	if _, err := singleProv.Generate(WithSlotID(context.Background(), SlotBackground), []Message{{Role: RoleUser, Content: "test"}}); err != nil {
		t.Fatalf("single-slot Generate failed: %v", err)
	}
	if sawSlotOnSingleSlot {
		t.Fatalf("id_slot must NOT be sent to single-slot local backends like qwen3.5:9b")
	}
}

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/marce555/pixel/internal/llm"
)

func TestAdminLLMEndpointsStatusSwitchTestAndAuth(t *testing.T) {
	srv35 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "Bonjour depuis Qwen3.5."}},
			},
			"usage": map[string]any{"completion_tokens": 6},
		})
	}))
	defer srv35.Close()

	srv4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"finish_reason": "stop", "message": map[string]any{
					"role":              "assistant",
					"content":           "Bonjour depuis Qwen4.",
					"reasoning_content": "Vérification rapide.",
				}},
			},
			"usage": map[string]any{"completion_tokens": 8},
		})
	}))
	defer srv4.Close()

	profiles := map[string]llm.LLMProfileConfig{
		llm.ProfileIDQwen35: {
			ID:      llm.ProfileIDQwen35,
			Label:   "Qwen3.5-9B",
			BaseURL: srv35.URL + "/v1",
			Model:   "qwen3.5:9b",
		},
		llm.ProfileIDQwen4: {
			ID:                      llm.ProfileIDQwen4,
			Label:                   "Qwen4-35B-A3B",
			BaseURL:                 srv4.URL + "/v1",
			Model:                   "qwen4-35b-a3b",
			SupportsReasoningEffort: true,
		},
	}

	router := llm.NewLLMRouter(llm.ProfileIDQwen35, profiles)
	router.ManageSystemd = false
	router.SwitchWaitTimeout = 3 * time.Second

	srv := &Server{}
	srv.SetLLMRouter(router)

	// 1. GET /api/admin/llm/status
	recStatus := httptest.NewRecorder()
	srv.handleAdminLLMStatus(recStatus, httptest.NewRequest(http.MethodGet, "/api/admin/llm/status", nil))
	if recStatus.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/llm/status code=%d body=%s", recStatus.Code, recStatus.Body.String())
	}
	var st llm.RouterStatus
	if err := json.Unmarshal(recStatus.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if st.ActiveProfile != llm.ProfileIDQwen35 {
		t.Fatalf("expected active profile %s, got %s", llm.ProfileIDQwen35, st.ActiveProfile)
	}
	if st.Profiles[llm.ProfileIDQwen4].Status != "online" || st.Profiles[llm.ProfileIDQwen35].Status != "online" {
		t.Fatalf("expected both mock backends online, got %+v", st.Profiles)
	}

	// 2. POST /api/admin/llm/switch -> qwen4-35b-a3b
	recSwitch := httptest.NewRecorder()
	reqSwitch := httptest.NewRequest(http.MethodPost, "/api/admin/llm/switch", bytes.NewBufferString(`{"profile":"qwen4-35b-a3b"}`))
	srv.handleAdminLLMSwitch(recSwitch, reqSwitch)
	if recSwitch.Code != http.StatusOK {
		t.Fatalf("POST /api/admin/llm/switch code=%d body=%s", recSwitch.Code, recSwitch.Body.String())
	}
	if router.ActiveProfileID() != llm.ProfileIDQwen4 {
		t.Fatalf("expected active profile %s after switch, got %s", llm.ProfileIDQwen4, router.ActiveProfileID())
	}

	// 3. POST /api/admin/llm/switch with invalid profile -> 400
	recBad := httptest.NewRecorder()
	srv.handleAdminLLMSwitch(recBad, httptest.NewRequest(http.MethodPost, "/api/admin/llm/switch", bytes.NewBufferString(`{"profile":"unknown-model"}`)))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid profile, got %d", recBad.Code)
	}

	// 4. POST /api/admin/llm/test on Qwen4
	recTest := httptest.NewRecorder()
	srv.handleAdminLLMTest(recTest, httptest.NewRequest(http.MethodPost, "/api/admin/llm/test", bytes.NewBufferString(`{"execution_profile":"analytical"}`)))
	if recTest.Code != http.StatusOK {
		t.Fatalf("POST /api/admin/llm/test code=%d body=%s", recTest.Code, recTest.Body.String())
	}
	var testRes llm.TestModelResult
	if err := json.Unmarshal(recTest.Body.Bytes(), &testRes); err != nil {
		t.Fatalf("decode test result: %v", err)
	}
	if testRes.Profile != llm.ProfileIDQwen4 || testRes.Reply != "Bonjour depuis Qwen4." || testRes.TokensPerSec <= 0 {
		t.Fatalf("unexpected test result: %+v", testRes)
	}

	// 5. External request without token is blocked by authMiddleware
	t.Setenv("PIXEL_API_TOKEN", "admin-secret-xyz")
	protected := srv.authMiddleware(http.HandlerFunc(srv.handleAdminLLMStatus))
	extReq := httptest.NewRequest(http.MethodGet, "/api/admin/llm/status", nil)
	extReq.RemoteAddr = "203.0.113.42:54321"
	recUnauth := httptest.NewRecorder()
	protected.ServeHTTP(recUnauth, extReq)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated external admin call, got %d", recUnauth.Code)
	}
}

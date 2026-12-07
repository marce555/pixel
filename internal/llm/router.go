package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ProfileIDQwen35 = "qwen35-9b"
	ProfileIDQwen4  = "qwen4-35b-a3b"
)

// LLMProfileConfig defines a named local LLM backend profile.
type LLMProfileConfig struct {
	ID                      string `json:"id"`
	Label                   string `json:"label"`
	BaseURL                 string `json:"base_url"`
	Model                   string `json:"model"`
	SystemdUnit             string `json:"systemd_unit"`
	SupportsReasoningEffort bool   `json:"supports_reasoning_effort"`
	ContextSize             int    `json:"context_size"`
}

// SystemdController abstracts user systemd operations so they can be disabled or mocked in tests.
type SystemdController interface {
	Start(ctx context.Context, unit string) error
	Stop(ctx context.Context, unit string) error
	IsActive(ctx context.Context, unit string) (string, error)
}

// UserSystemdController runs `systemctl --user` on CachyOS / Linux.
type UserSystemdController struct{}

func (u *UserSystemdController) Start(ctx context.Context, unit string) error {
	if strings.TrimSpace(unit) == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, "systemctl", "--user", "start", unit)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl --user start %s: %w (%s)", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (u *UserSystemdController) Stop(ctx context.Context, unit string) error {
	if strings.TrimSpace(unit) == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, "systemctl", "--user", "stop", unit)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// Stopping an already stopped or non-existent unit is not fatal.
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "not loaded") || strings.Contains(msg, "not found") {
			return nil
		}
		return fmt.Errorf("systemctl --user stop %s: %w (%s)", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (u *UserSystemdController) IsActive(ctx context.Context, unit string) (string, error) {
	if strings.TrimSpace(unit) == "" {
		return "unknown", nil
	}
	cmd := exec.CommandContext(ctx, "systemctl", "--user", "is-active", unit)
	out, err := cmd.Output()
	state := strings.TrimSpace(string(out))
	if state == "" && err != nil {
		return "inactive", nil
	}
	return state, nil
}

// BackendHealthStatus summarizes runtime status of one LLM profile.
type BackendHealthStatus struct {
	ID                      string  `json:"id"`
	Label                   string  `json:"label"`
	BaseURL                 string  `json:"base_url"`
	Model                   string  `json:"model"`
	SystemdUnit             string  `json:"systemd_unit"`
	SystemdState            string  `json:"systemd_state"`
	Status                  string  `json:"status"` // "online", "loading", "offline"
	SupportsReasoningEffort bool    `json:"supports_reasoning_effort"`
	AvgLatencyMs            float64 `json:"avg_latency_ms"`
	LastTokensPerSec        float64 `json:"last_tokens_per_sec"`
	RequestsTotal           int64   `json:"requests_total"`
}

// MemoryTelemetry reports live host RAM and NVIDIA GPU VRAM usage.
type MemoryTelemetry struct {
	RAMTotalMB  float64 `json:"ram_total_mb"`
	RAMUsedMB   float64 `json:"ram_used_mb"`
	RAMAvailMB  float64 `json:"ram_avail_mb"`
	RAMPercent  float64 `json:"ram_percent"`
	GPUName     string  `json:"gpu_name,omitempty"`
	VRAMTotalMB float64 `json:"vram_total_mb,omitempty"`
	VRAMUsedMB  float64 `json:"vram_used_mb,omitempty"`
	VRAMFreeMB  float64 `json:"vram_free_mb,omitempty"`
	VRAMPercent float64 `json:"vram_percent,omitempty"`
	GPUUtilPct  float64 `json:"gpu_util_percent,omitempty"`
}

// RouterStatus is returned by GET /api/admin/llm/status.
type RouterStatus struct {
	ActiveProfile       string                         `json:"active_profile"`
	Switching           bool                           `json:"switching"`
	ManageSystemd       bool                           `json:"manage_systemd"`
	PauseVulkanOnQwen4  bool                           `json:"pause_vulkan_on_qwen4"`
	ConsecutiveFailures int                            `json:"consecutive_failures"`
	FailureThreshold    int                            `json:"failure_threshold"`
	LastSwitchAt        string                         `json:"last_switch_at,omitempty"`
	LastRollbackAt      string                         `json:"last_rollback_at,omitempty"`
	LastRollbackReason  string                         `json:"last_rollback_reason,omitempty"`
	Profiles            map[string]BackendHealthStatus `json:"profiles"`
	Memory              MemoryTelemetry                `json:"memory"`
}

// TestModelResult is returned by POST /api/admin/llm/test.
type TestModelResult struct {
	Profile          string  `json:"profile"`
	Model            string  `json:"model"`
	ExecutionProfile string  `json:"execution_profile"`
	Reply            string  `json:"reply"`
	ReasoningPreview string  `json:"reasoning_preview,omitempty"`
	DurationMs       int64   `json:"duration_ms"`
	CompletionTokens int     `json:"completion_tokens"`
	TokensPerSec     float64 `json:"tokens_per_sec"`
}

type profileMetrics struct {
	requestsTotal    int64
	latencySumMs     float64
	lastTokensPerSec float64
}

// LLMRouter manages hot-swapping, systemd memory exclusivity, persistence callbacks,
// and automatic circuit-breaker rollback between qwen4-35b-a3b and qwen35-9b.
type LLMRouter struct {
	mu                  sync.RWMutex
	switchMu            sync.Mutex
	activeProfileID     string
	switching           bool
	profiles            map[string]LLMProfileConfig
	providers           map[string]*OpenAICompatibleProvider
	metrics             map[string]*profileMetrics
	consecutiveFailures int
	failureThreshold    int
	lastSwitchAt        time.Time
	lastRollbackAt      time.Time
	lastRollbackReason  string

	ManageSystemd      bool
	PauseVulkanOnQwen4 bool
	Systemd            SystemdController
	HealthClient       *http.Client
	SwitchWaitTimeout  time.Duration

	OnProfileChanged func(newProfileID string, cfg LLMProfileConfig, reason string)
	OnLog            func(tag, message string)
}

func envBoolDefault(key string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	if v == "" {
		return def
	}
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// DefaultProfiles constructs the standard qwen35-9b and qwen4-35b-a3b profiles honoring env overrides.
func DefaultProfiles(qwen35URL, qwen35Model string) map[string]LLMProfileConfig {
	if strings.TrimSpace(qwen35URL) == "" {
		qwen35URL = strings.TrimSpace(os.Getenv("PIXEL_QWEN35_URL"))
	}
	if strings.TrimSpace(qwen35URL) == "" {
		qwen35URL = "http://127.0.0.1:52625/v1"
	}
	if strings.TrimSpace(qwen35Model) == "" {
		qwen35Model = strings.TrimSpace(os.Getenv("PIXEL_QWEN35_MODEL"))
	}
	if strings.TrimSpace(qwen35Model) == "" {
		qwen35Model = "qwen3.5:9b"
	}

	qwen4URL := strings.TrimSpace(os.Getenv("PIXEL_QWEN4_URL"))
	if qwen4URL == "" {
		qwen4URL = "http://127.0.0.1:52627/v1"
	}
	qwen4Model := strings.TrimSpace(os.Getenv("PIXEL_QWEN4_MODEL"))
	if qwen4Model == "" {
		qwen4Model = "qwen4-35b-a3b"
	}

	return map[string]LLMProfileConfig{
		ProfileIDQwen35: {
			ID:                      ProfileIDQwen35,
			Label:                   "Qwen3.5-9B (Stable / Secours)",
			BaseURL:                 qwen35URL,
			Model:                   qwen35Model,
			SystemdUnit:             "pixel-llm-qwen35.service",
			SupportsReasoningEffort: false,
			ContextSize:             20480,
		},
		ProfileIDQwen4: {
			ID:                      ProfileIDQwen4,
			Label:                   "Qwen4-35B-A3B (Hybride RTX 5060 + 32Go RAM)",
			BaseURL:                 qwen4URL,
			Model:                   qwen4Model,
			SystemdUnit:             "pixel-llm-qwen4.service",
			SupportsReasoningEffort: true,
			ContextSize:             65536, // 2 slots x 32 768 tokens/slot
		},
	}
}

// NewLLMRouter creates a thread-safe router initialized on initialProfileID (defaults to qwen35-9b if invalid).
func NewLLMRouter(initialProfileID string, profiles map[string]LLMProfileConfig) *LLMRouter {
	if len(profiles) == 0 {
		profiles = DefaultProfiles("", "")
	}

	// Preserve backward compatibility with explicit PIXEL_LLM_PROFILE / PIXEL_LLM_URL / PIXEL_LLM_MODEL env vars.
	if envProf := strings.TrimSpace(os.Getenv("PIXEL_LLM_PROFILE")); envProf != "" {
		initialProfileID = envProf
	}
	if _, ok := profiles[initialProfileID]; !ok {
		initialProfileID = ProfileIDQwen35
	}

	if envURL := strings.TrimSpace(os.Getenv("PIXEL_LLM_URL")); envURL != "" {
		cfg := profiles[initialProfileID]
		cfg.BaseURL = envURL
		profiles[initialProfileID] = cfg
	}
	if envModel := strings.TrimSpace(os.Getenv("PIXEL_LLM_MODEL")); envModel != "" {
		cfg := profiles[initialProfileID]
		cfg.Model = envModel
		profiles[initialProfileID] = cfg
	}

	providers := make(map[string]*OpenAICompatibleProvider, len(profiles))
	metrics := make(map[string]*profileMetrics, len(profiles))
	for id, cfg := range profiles {
		p := NewOpenAICompatibleProvider(cfg.BaseURL, "", cfg.Model, "embed-gemma:300m")
		p.SetSupportsReasoningEffort(cfg.SupportsReasoningEffort)
		p.SetDefaultProfile(ProfileRealtime)
		providers[id] = p
		metrics[id] = &profileMetrics{}
	}

	return &LLMRouter{
		activeProfileID:    initialProfileID,
		profiles:           profiles,
		providers:          providers,
		metrics:            metrics,
		failureThreshold:   3,
		ManageSystemd:      envBoolDefault("PIXEL_LLM_MANAGE_SYSTEMD", true),
		PauseVulkanOnQwen4: envBoolDefault("PIXEL_QWEN4_PAUSE_VULKAN", true),
		Systemd:            &UserSystemdController{},
		HealthClient: &http.Client{
			Timeout: 2 * time.Second,
		},
		SwitchWaitTimeout: 120 * time.Second,
	}
}

func (r *LLMRouter) emitLog(tag, msg string) {
	if r.OnLog != nil {
		r.OnLog(tag, msg)
	}
	fmt.Printf("[%s] %s\n", tag, msg)
}

// ActiveProfileID returns the currently active profile ID.
func (r *LLMRouter) ActiveProfileID() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.activeProfileID
}

// ActiveProfileConfig returns a copy of the active profile's configuration.
func (r *LLMRouter) ActiveProfileConfig() LLMProfileConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.profiles[r.activeProfileID]
}

// UpdateProfileEndpoint updates the BaseURL/Model of an existing profile (e.g. from legacy LLMSettings save).
func (r *LLMRouter) UpdateProfileEndpoint(profileID, baseURL, model string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cfg, ok := r.profiles[profileID]
	if !ok {
		return
	}
	if strings.TrimSpace(baseURL) != "" {
		cfg.BaseURL = strings.TrimSpace(baseURL)
	}
	if strings.TrimSpace(model) != "" {
		cfg.Model = strings.TrimSpace(model)
	}
	r.profiles[profileID] = cfg
	p := NewOpenAICompatibleProvider(cfg.BaseURL, "", cfg.Model, "embed-gemma:300m")
	p.SetSupportsReasoningEffort(cfg.SupportsReasoningEffort)
	p.SetDefaultProfile(ProfileRealtime)
	r.providers[profileID] = p
}

// SetTemperature updates the sampling temperature across all managed profiles.
func (r *LLMRouter) SetTemperature(temp float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.providers {
		p.SetTemperature(temp)
	}
}

func (r *LLMRouter) activeProviderSnapshot() (string, *OpenAICompatibleProvider) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.activeProfileID, r.providers[r.activeProfileID]
}

// CheckBackendHealth probes llama-server's /health (and falls back to /v1/models).
// Returns "online", "loading", or "offline".
func (r *LLMRouter) CheckBackendHealth(ctx context.Context, baseURL string) string {
	root := strings.TrimSuffix(strings.TrimSpace(baseURL), "/")
	rootNoV1 := strings.TrimSuffix(root, "/v1")

	client := r.HealthClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	// 1. Try llama-server /health
	if req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, rootNoV1+"/health", nil); err == nil {
		if resp, err := client.Do(req); err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return "online"
			}
			if resp.StatusCode == http.StatusServiceUnavailable && strings.Contains(strings.ToLower(string(body)), "loading") {
				return "loading"
			}
		}
	}

	// 2. Fallback: OpenAI-compatible /v1/models
	if req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, root+"/models", nil); err == nil {
		if resp, err := client.Do(req); err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return "online"
			}
			if resp.StatusCode == http.StatusServiceUnavailable && strings.Contains(strings.ToLower(string(body)), "loading") {
				return "loading"
			}
		}
	}

	return "offline"
}

func (r *LLMRouter) waitForHealth(ctx context.Context, baseURL string, wantOnline bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		state := r.CheckBackendHealth(ctx, baseURL)
		if wantOnline && state == "online" {
			return true
		}
		if !wantOnline && state == "offline" {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// SwitchProfile performs a safe, memory-exclusive hot-swap to targetID ("qwen35-9b" or "qwen4-35b-a3b").
// When ManageSystemd is enabled, it stops the unused model service first and waits for VRAM/RAM release
// before starting the target service and verifying /health.
func (r *LLMRouter) SwitchProfile(ctx context.Context, targetID string) error {
	return r.switchProfileWithReason(ctx, targetID, "manual_switch")
}

// EnsureActiveBackend verifies on startup that the persisted active profile is online and that
// no conflicting model service is occupying VRAM/RAM. If offline, it starts it cleanly.
func (r *LLMRouter) EnsureActiveBackend(ctx context.Context) error {
	activeID := r.ActiveProfileID()
	cfg := r.ActiveProfileConfig()
	if r.CheckBackendHealth(ctx, cfg.BaseURL) == "online" {
		return nil
	}
	r.emitLog("LLMRouter", fmt.Sprintf("Démarrage automatique du moteur persisté %s (%s)...", activeID, cfg.SystemdUnit))
	return r.switchProfileWithReason(ctx, activeID, "startup_ensure")
}

func (r *LLMRouter) switchProfileWithReason(ctx context.Context, targetID, reason string) error {
	r.switchMu.Lock()
	defer r.switchMu.Unlock()

	targetID = strings.TrimSpace(targetID)
	r.mu.RLock()
	targetCfg, exists := r.profiles[targetID]
	prevID := r.activeProfileID
	prevCfg := r.profiles[prevID]
	r.mu.RUnlock()

	if !exists {
		return fmt.Errorf("profil LLM inconnu : %q (valeurs attendues : %s, %s)", targetID, ProfileIDQwen35, ProfileIDQwen4)
	}

	// Fast path: already active and healthy
	if prevID == targetID && r.CheckBackendHealth(ctx, targetCfg.BaseURL) == "online" {
		return nil
	}

	r.mu.Lock()
	r.switching = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.switching = false
		r.mu.Unlock()
	}()

	r.emitLog("LLMRouter", fmt.Sprintf("Bascule LLM demandée : %s -> %s (raison=%s, systemd=%v)", prevID, targetID, reason, r.ManageSystemd))

	if r.ManageSystemd && r.Systemd != nil {
		// Step 1: Stop the previously active / conflicting model(s) FIRST to free VRAM & RAM.
		if targetID == ProfileIDQwen4 {
			_ = r.Systemd.Stop(ctx, "pixel-llm-qwen35.service")
			_ = r.Systemd.Stop(ctx, "llama-cuda.service")
			if r.PauseVulkanOnQwen4 {
				r.emitLog("LLMRouter", "Libération RAM : mise en pause de llama-vulkan.service avant chargement de Qwen4-35B-A3B...")
				_ = r.Systemd.Stop(ctx, "llama-vulkan.service")
			}
			// Wait until Qwen3.5 port is genuinely closed (VRAM released)
			_ = r.waitForHealth(ctx, prevCfg.BaseURL, false, 15*time.Second)
		} else {
			_ = r.Systemd.Stop(ctx, "pixel-llm-qwen4.service")
			_ = r.waitForHealth(ctx, prevCfg.BaseURL, false, 20*time.Second)
		}

		// Step 2: Start target service
		if err := r.Systemd.Start(ctx, targetCfg.SystemdUnit); err != nil {
			// Attempt recovery of previous service
			r.emitLog("LLMRouter", fmt.Sprintf("Échec démarrage %s : %v. Restauration de %s...", targetCfg.SystemdUnit, err, prevCfg.SystemdUnit))
			_ = r.Systemd.Start(ctx, prevCfg.SystemdUnit)
			if prevID == ProfileIDQwen35 && r.PauseVulkanOnQwen4 {
				_ = r.Systemd.Start(ctx, "llama-vulkan.service")
			}
			return fmt.Errorf("impossible de démarrer %s : %w", targetCfg.SystemdUnit, err)
		}

		// Step 3: Wait for target /health to become ready
		waitTimeout := r.SwitchWaitTimeout
		if waitTimeout <= 0 {
			waitTimeout = 120 * time.Second
		}
		if !r.waitForHealth(ctx, targetCfg.BaseURL, true, waitTimeout) {
			r.emitLog("LLMRouter", fmt.Sprintf("Timeout healthcheck sur %s (%s). Arrêt du service défaillant et restauration de %s...", targetID, targetCfg.BaseURL, prevID))
			_ = r.Systemd.Stop(ctx, targetCfg.SystemdUnit)
			if prevID != targetID {
				_ = r.Systemd.Start(ctx, prevCfg.SystemdUnit)
				if prevID == ProfileIDQwen35 && r.PauseVulkanOnQwen4 {
					_ = r.Systemd.Start(ctx, "llama-vulkan.service")
				}
			}
			return fmt.Errorf("le backend %s (%s) n'est pas devenu prêt dans le délai imparti (%v)", targetID, targetCfg.BaseURL, waitTimeout)
		}

		// If rolling back to Qwen3.5, bring llama-vulkan back up if it was paused
		if targetID == ProfileIDQwen35 && r.PauseVulkanOnQwen4 {
			go func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				_ = r.Systemd.Start(bgCtx, "llama-vulkan.service")
			}()
		}
	} else {
		// Non-systemd mode: simply verify target backend responds on /health before switching pointer
		if r.CheckBackendHealth(ctx, targetCfg.BaseURL) != "online" {
			return fmt.Errorf("le backend cible %s (%s) est hors ligne (/health injoignable)", targetID, targetCfg.BaseURL)
		}
	}

	now := time.Now()
	r.mu.Lock()
	r.activeProfileID = targetID
	r.consecutiveFailures = 0
	r.lastSwitchAt = now
	if strings.HasPrefix(reason, "circuit_breaker") {
		r.lastRollbackAt = now
		r.lastRollbackReason = reason
	}
	onChanged := r.OnProfileChanged
	r.mu.Unlock()

	r.emitLog("LLMRouter", fmt.Sprintf("Bascule réussie : moteur actif = %s (%s @ %s)", targetID, targetCfg.Model, targetCfg.BaseURL))
	if onChanged != nil {
		onChanged(targetID, targetCfg, reason)
	}
	return nil
}

func isCircuitBreakerError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "api error 400") || strings.Contains(msg, "api error 401") || strings.Contains(msg, "api error 403") {
		return false
	}
	return strings.Contains(msg, "api error 5") ||
		strings.Contains(msg, "failed to contact llm") ||
		strings.Contains(msg, "failed to start stream") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "eof") ||
		strings.Contains(msg, "out of memory") ||
		strings.Contains(msg, "cuda")
}

func (r *LLMRouter) recordSuccess(profileID string, durationMs int64, completionTokens int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activeProfileID == profileID {
		r.consecutiveFailures = 0
	}
	m, ok := r.metrics[profileID]
	if !ok {
		m = &profileMetrics{}
		r.metrics[profileID] = m
	}
	m.requestsTotal++
	if durationMs > 0 {
		m.latencySumMs += float64(durationMs)
		if completionTokens > 0 {
			m.lastTokensPerSec = float64(completionTokens) / (float64(durationMs) / 1000.0)
		}
	}
}

func (r *LLMRouter) recordFailureAndMaybeRollback(profileID string, err error) bool {
	if !isCircuitBreakerError(err) {
		return false
	}

	r.mu.RLock()
	activeID := r.activeProfileID
	cfg := r.profiles[profileID]
	r.mu.RUnlock()

	if activeID != profileID || profileID != ProfileIDQwen4 {
		return false
	}

	// A short caller-side timeout (e.g., 2.8s DJ advisor or speculative call while slot 0 is busy)
	// must NOT trip the circuit-breaker if llama-server /health is still 200 OK.
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(strings.ToLower(err.Error()), "context deadline exceeded") {
		hCtx, hCancel := context.WithTimeout(context.Background(), 2*time.Second)
		health := r.CheckBackendHealth(hCtx, cfg.BaseURL)
		hCancel()
		if health == "online" {
			r.emitLog("LLMRouter", fmt.Sprintf("Timeout appelant sur %s ignoré par le circuit-breaker (backend sain sur /health).", profileID))
			return false
		}
	}

	r.mu.Lock()
	if r.activeProfileID != profileID || profileID != ProfileIDQwen4 {
		r.mu.Unlock()
		return false
	}
	r.consecutiveFailures++
	count := r.consecutiveFailures
	threshold := r.failureThreshold
	if threshold <= 0 {
		threshold = 3
	}
	r.mu.Unlock()

	r.emitLog("LLMRouter", fmt.Sprintf("Avertissement Qwen4 (%d/%d échecs consécutifs) : %v", count, threshold, err))
	if count < threshold {
		return false
	}

	reason := fmt.Sprintf("circuit_breaker (%d échecs consécutifs sur %s : %v)", count, profileID, err)
	r.emitLog("LLMRouter", fmt.Sprintf("CIRCUIT-BREAKER : %s -> déclenchement rollback automatique vers %s !", reason, ProfileIDQwen35))

	rbCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if rbErr := r.switchProfileWithReason(rbCtx, ProfileIDQwen35, reason); rbErr != nil {
		r.emitLog("LLMRouter", fmt.Sprintf("Échec du rollback automatique vers %s : %v", ProfileIDQwen35, rbErr))
		return false
	}
	return true
}

// --- llm.Provider / MaxTokensProvider / DetailedProvider / VisionProvider / ToolsProvider ---

func (r *LLMRouter) Generate(ctx context.Context, messages []Message) (string, error) {
	return r.GenerateWithMaxTokens(ctx, messages, 4096)
}

func (r *LLMRouter) GenerateWithMaxTokens(ctx context.Context, messages []Message, maxTokens int) (string, error) {
	res, err := r.GenerateDetailed(ctx, messages, maxTokens)
	if err != nil {
		return "", err
	}
	return res.Content, nil
}

func (r *LLMRouter) GenerateDetailed(ctx context.Context, messages []Message, maxTokens int) (GenerationResult, error) {
	profileID, prov := r.activeProviderSnapshot()
	start := time.Now()
	res, err := prov.GenerateDetailed(ctx, messages, maxTokens)
	if err == nil {
		dur := res.DurationMs
		if dur <= 0 {
			dur = time.Since(start).Milliseconds()
		}
		r.recordSuccess(profileID, dur, res.CompletionTokens)
		return res, nil
	}

	if r.recordFailureAndMaybeRollback(profileID, err) {
		fbID, fbProv := r.activeProviderSnapshot()
		fbStart := time.Now()
		fbRes, fbErr := fbProv.GenerateDetailed(ctx, messages, maxTokens)
		if fbErr == nil {
			r.recordSuccess(fbID, time.Since(fbStart).Milliseconds(), fbRes.CompletionTokens)
		}
		return fbRes, fbErr
	}
	return GenerationResult{}, err
}

func (r *LLMRouter) GenerateWithTools(ctx context.Context, messages []Message, tools []Tool, toolChoice any, maxTokens int) (GenerationResult, error) {
	profileID, prov := r.activeProviderSnapshot()
	start := time.Now()
	res, err := prov.GenerateWithTools(ctx, messages, tools, toolChoice, maxTokens)
	if err == nil {
		dur := res.DurationMs
		if dur <= 0 {
			dur = time.Since(start).Milliseconds()
		}
		r.recordSuccess(profileID, dur, res.CompletionTokens)
		return res, nil
	}
	if r.recordFailureAndMaybeRollback(profileID, err) {
		fbID, fbProv := r.activeProviderSnapshot()
		fbStart := time.Now()
		fbRes, fbErr := fbProv.GenerateWithTools(ctx, messages, tools, toolChoice, maxTokens)
		if fbErr == nil {
			r.recordSuccess(fbID, time.Since(fbStart).Milliseconds(), fbRes.CompletionTokens)
		}
		return fbRes, fbErr
	}
	return GenerationResult{}, err
}

func (r *LLMRouter) GenerateVision(ctx context.Context, prompt string, imageDataURL string, maxTokens int) (string, error) {
	profileID, prov := r.activeProviderSnapshot()
	start := time.Now()
	res, err := prov.GenerateVision(ctx, prompt, imageDataURL, maxTokens)
	if err == nil {
		r.recordSuccess(profileID, time.Since(start).Milliseconds(), 0)
		return res, nil
	}
	if r.recordFailureAndMaybeRollback(profileID, err) {
		fbID, fbProv := r.activeProviderSnapshot()
		fbStart := time.Now()
		fbRes, fbErr := fbProv.GenerateVision(ctx, prompt, imageDataURL, maxTokens)
		if fbErr == nil {
			r.recordSuccess(fbID, time.Since(fbStart).Milliseconds(), 0)
		}
		return fbRes, fbErr
	}
	return "", err
}

func (r *LLMRouter) GenerateStream(ctx context.Context, messages []Message) (<-chan string, <-chan error) {
	out := make(chan string, 64)
	errs := make(chan error, 1)

	go func() {
		defer close(out)
		defer close(errs)

		profileID, prov := r.activeProviderSnapshot()
		start := time.Now()
		srcOut, srcErrs := prov.GenerateStream(ctx, messages)

		emittedAny := false
		var streamErr error
		for srcOut != nil || srcErrs != nil {
			select {
			case chunk, ok := <-srcOut:
				if !ok {
					srcOut = nil
					continue
				}
				emittedAny = true
				select {
				case out <- chunk:
				case <-ctx.Done():
					return
				}
			case err, ok := <-srcErrs:
				if !ok {
					srcErrs = nil
					continue
				}
				if err != nil {
					streamErr = err
				}
			case <-ctx.Done():
				return
			}
		}

		if streamErr == nil {
			r.recordSuccess(profileID, time.Since(start).Milliseconds(), 0)
			return
		}

		rolledBack := r.recordFailureAndMaybeRollback(profileID, streamErr)
		if rolledBack && !emittedAny {
			fbID, fbProv := r.activeProviderSnapshot()
			fbStart := time.Now()
			fbOut, fbErrs := fbProv.GenerateStream(ctx, messages)
			var fbStreamErr error
			for fbOut != nil || fbErrs != nil {
				select {
				case chunk, ok := <-fbOut:
					if !ok {
						fbOut = nil
						continue
					}
					select {
					case out <- chunk:
					case <-ctx.Done():
						return
					}
				case err, ok := <-fbErrs:
					if !ok {
						fbErrs = nil
						continue
					}
					if err != nil {
						fbStreamErr = err
					}
				case <-ctx.Done():
					return
				}
			}
			if fbStreamErr == nil {
				r.recordSuccess(fbID, time.Since(fbStart).Milliseconds(), 0)
				return
			}
			errs <- fbStreamErr
			return
		}

		errs <- streamErr
	}()

	return out, errs
}

func (r *LLMRouter) CreateEmbedding(ctx context.Context, text string) ([]float32, error) {
	_, prov := r.activeProviderSnapshot()
	return prov.CreateEmbedding(ctx, text)
}

// GetStatus returns full status for GET /api/admin/llm/status.
func (r *LLMRouter) GetStatus(ctx context.Context) RouterStatus {
	r.mu.RLock()
	activeID := r.activeProfileID
	switching := r.switching
	failures := r.consecutiveFailures
	threshold := r.failureThreshold
	lastSwitch := r.lastSwitchAt
	lastRollback := r.lastRollbackAt
	lastRollbackReason := r.lastRollbackReason
	cfgs := make(map[string]LLMProfileConfig, len(r.profiles))
	mets := make(map[string]profileMetrics, len(r.metrics))
	for id, c := range r.profiles {
		cfgs[id] = c
	}
	for id, m := range r.metrics {
		if m != nil {
			mets[id] = *m
		}
	}
	r.mu.RUnlock()

	results := make(map[string]BackendHealthStatus, len(cfgs))
	var resMu sync.Mutex
	var wg sync.WaitGroup

	for id, cfg := range cfgs {
		wg.Add(1)
		go func(id string, cfg LLMProfileConfig) {
			defer wg.Done()
			health := r.CheckBackendHealth(ctx, cfg.BaseURL)
			sysState := "unmanaged"
			if r.ManageSystemd && r.Systemd != nil {
				st, _ := r.Systemd.IsActive(ctx, cfg.SystemdUnit)
				if st == "inactive" && id == ProfileIDQwen35 {
					if legSt, _ := r.Systemd.IsActive(ctx, "llama-cuda.service"); legSt == "active" {
						st = "active (llama-cuda)"
					}
				}
				sysState = st
			}
			m := mets[id]
			avgLat := 0.0
			if m.requestsTotal > 0 {
				avgLat = m.latencySumMs / float64(m.requestsTotal)
			}
			resMu.Lock()
			results[id] = BackendHealthStatus{
				ID:                      cfg.ID,
				Label:                   cfg.Label,
				BaseURL:                 cfg.BaseURL,
				Model:                   cfg.Model,
				SystemdUnit:             cfg.SystemdUnit,
				SystemdState:            sysState,
				Status:                  health,
				SupportsReasoningEffort: cfg.SupportsReasoningEffort,
				AvgLatencyMs:            avgLat,
				LastTokensPerSec:        m.lastTokensPerSec,
				RequestsTotal:           m.requestsTotal,
			}
			resMu.Unlock()
		}(id, cfg)
	}

	var mem MemoryTelemetry
	wg.Add(1)
	go func() {
		defer wg.Done()
		mem = CollectMemoryTelemetry(ctx)
	}()

	wg.Wait()

	st := RouterStatus{
		ActiveProfile:       activeID,
		Switching:           switching,
		ManageSystemd:       r.ManageSystemd,
		PauseVulkanOnQwen4:  r.PauseVulkanOnQwen4,
		ConsecutiveFailures: failures,
		FailureThreshold:    threshold,
		LastRollbackReason:  lastRollbackReason,
		Profiles:            results,
		Memory:              mem,
	}
	if !lastSwitch.IsZero() {
		st.LastSwitchAt = lastSwitch.Format(time.RFC3339)
	}
	if !lastRollback.IsZero() {
		st.LastRollbackAt = lastRollback.Format(time.RFC3339)
	}
	return st
}

// TestActiveModel executes a quick prompt on the currently active profile and measures tokens/s.
func (r *LLMRouter) TestActiveModel(ctx context.Context, execProfile ExecutionProfile) (TestModelResult, error) {
	if execProfile == ProfileDefault {
		execProfile = ProfileRealtime
	}
	cfg := r.ActiveProfileConfig()
	testCtx := WithProfile(ctx, execProfile)
	start := time.Now()
	maxTok := 96
	if execProfile != ProfileRealtime {
		maxTok = 512
	}
	res, err := r.GenerateDetailed(testCtx, []Message{
		{Role: RoleSystem, Content: "Tu es Pixel. Réponds en une seule phrase claire en français."},
		{Role: RoleUser, Content: "Dis simplement bonjour et confirme que ton moteur d'inférence répond bien."},
	}, maxTok)
	if err != nil {
		return TestModelResult{}, err
	}
	durMs := res.DurationMs
	if durMs <= 0 {
		durMs = time.Since(start).Milliseconds()
	}
	if durMs <= 0 {
		durMs = 1
	}
	tokens := res.CompletionTokens
	if tokens <= 0 {
		// Fallback approximation (~1.3 tokens per word) when a backend omits usage metadata
		words := len(strings.Fields(res.Content + " " + res.ReasoningContent))
		if words > 0 {
			tokens = int(float64(words)*1.3) + 1
		}
	}
	tps := float64(tokens) / (float64(durMs) / 1000.0)

	preview := res.ReasoningContent
	if len(preview) > 200 {
		preview = preview[:200] + "..."
	}

	return TestModelResult{
		Profile:          cfg.ID,
		Model:            cfg.Model,
		ExecutionProfile: string(execProfile),
		Reply:            res.Content,
		ReasoningPreview: preview,
		DurationMs:       durMs,
		CompletionTokens: tokens,
		TokensPerSec:     tps,
	}, nil
}

// CollectMemoryTelemetry reads Linux /proc/meminfo and nvidia-smi (if present).
func CollectMemoryTelemetry(ctx context.Context) MemoryTelemetry {
	var t MemoryTelemetry

	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		var memTotalKB, memAvailKB float64
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					memTotalKB, _ = strconv.ParseFloat(fields[1], 64)
				}
			} else if strings.HasPrefix(line, "MemAvailable:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					memAvailKB, _ = strconv.ParseFloat(fields[1], 64)
				}
			}
		}
		if memTotalKB > 0 {
			t.RAMTotalMB = memTotalKB / 1024.0
			t.RAMAvailMB = memAvailKB / 1024.0
			t.RAMUsedMB = t.RAMTotalMB - t.RAMAvailMB
			t.RAMPercent = (t.RAMUsedMB / t.RAMTotalMB) * 100.0
		}
	}

	smiCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(smiCtx, "nvidia-smi",
		"--query-gpu=name,memory.total,memory.used,memory.free,utilization.gpu",
		"--format=csv,noheader,nounits").Output()
	if err == nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) > 0 && strings.TrimSpace(lines[0]) != "" {
			parts := strings.Split(lines[0], ",")
			if len(parts) >= 5 {
				t.GPUName = strings.TrimSpace(parts[0])
				t.VRAMTotalMB, _ = strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
				t.VRAMUsedMB, _ = strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
				t.VRAMFreeMB, _ = strconv.ParseFloat(strings.TrimSpace(parts[3]), 64)
				t.GPUUtilPct, _ = strconv.ParseFloat(strings.TrimSpace(parts[4]), 64)
				if t.VRAMTotalMB > 0 {
					t.VRAMPercent = (t.VRAMUsedMB / t.VRAMTotalMB) * 100.0
				}
			}
		}
	}

	return t
}

// MarshalJSON helper check (compile-time interface assertions).
var (
	_ Provider          = (*LLMRouter)(nil)
	_ MaxTokensProvider = (*LLMRouter)(nil)
	_ DetailedProvider  = (*LLMRouter)(nil)
	_ VisionProvider    = (*LLMRouter)(nil)
	_ ToolsProvider     = (*LLMRouter)(nil)
	_ json.Marshaler    = (*json.RawMessage)(nil)
)

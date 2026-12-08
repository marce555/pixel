package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// OpenAICompatibleProvider is designed to work with llama-server, LM Studio, Ollama, or OpenAI.
type OpenAICompatibleProvider struct {
	BaseURL                 string
	FallbackBaseURL         string
	FallbackModel           string
	APIKey                  string
	ChatModel               string
	EmbeddingModel          string
	EmbeddingBaseURL        string
	Temperature             *float64
	SupportsReasoningEffort bool
	SupportsMultiSlot       bool
	DefaultSlotID           *int
	DefaultProfile          ExecutionProfile
	Client                  *http.Client
}

func isMultiSlotLocalModel(baseURL, model string) bool {
	if !isLocalLLMBaseURL(baseURL) {
		return false
	}
	modelLower := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(modelLower, "qwen4") || strings.Contains(baseURL, ":52627")
}

func NewOpenAICompatibleProvider(baseURL, apiKey, chatModel, embeddingModel string) *OpenAICompatibleProvider {
	defaultTemp := 0.2
	modelLower := strings.ToLower(strings.TrimSpace(chatModel))
	supportsReasoning := strings.Contains(modelLower, "qwen4")
	return &OpenAICompatibleProvider{
		BaseURL:                 baseURL,
		APIKey:                  apiKey,
		ChatModel:               chatModel,
		EmbeddingModel:          embeddingModel,
		Temperature:             &defaultTemp,
		SupportsReasoningEffort: supportsReasoning,
		SupportsMultiSlot:       isMultiSlotLocalModel(baseURL, chatModel),
		DefaultProfile:          ProfileRealtime,
		Client: &http.Client{
			// Long timeout to safely accommodate 32k-token prefills on hybrid VRAM+RAM/NVMe hardware.
			Timeout: 900 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:          10,
				MaxIdleConnsPerHost:   10,
				IdleConnTimeout:       90 * time.Second,
				ResponseHeaderTimeout: 600 * time.Second,
				DisableCompression:    true, // JSON payloads are not compressible
			},
		},
	}
}

func (p *OpenAICompatibleProvider) SetFallback(fallbackBaseURL, fallbackModel string) {
	p.FallbackBaseURL = fallbackBaseURL
	p.FallbackModel = fallbackModel
}

func (p *OpenAICompatibleProvider) SetTemperature(temp float64) {
	p.Temperature = &temp
}

func (p *OpenAICompatibleProvider) SetSupportsReasoningEffort(enabled bool) {
	p.SupportsReasoningEffort = enabled
}

func (p *OpenAICompatibleProvider) SetSupportsMultiSlot(enabled bool) {
	p.SupportsMultiSlot = enabled
}

func (p *OpenAICompatibleProvider) SetDefaultSlotID(slotID int) {
	if slotID < 0 {
		p.DefaultSlotID = nil
		return
	}
	s := slotID
	p.DefaultSlotID = &s
}

func (p *OpenAICompatibleProvider) SetDefaultProfile(profile ExecutionProfile) {
	p.DefaultProfile = profile
}

type apiChatMessage struct {
	Role       Role       `json:"role"`
	Content    any        `json:"content"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

type chatRequest struct {
	Model               string           `json:"model"`
	Messages            []apiChatMessage `json:"messages"`
	Stream              bool             `json:"stream,omitempty"`
	MaxTokens           int              `json:"max_tokens,omitempty"`
	MaxCompletionTokens int              `json:"max_completion_tokens,omitempty"`
	Temperature         *float64         `json:"temperature,omitempty"`
	CachePrompt         *bool            `json:"cache_prompt,omitempty"`
	IDSlot              *int             `json:"id_slot,omitempty"`
	ReasoningEffort     string           `json:"reasoning_effort,omitempty"`
	ChatTemplateKwargs  map[string]any   `json:"chat_template_kwargs,omitempty"`
	Tools               []Tool           `json:"tools,omitempty"`
	ToolChoice          any              `json:"tool_choice,omitempty"`
}

func isLocalLLMBaseURL(baseURL string) bool {
	lower := strings.ToLower(strings.TrimSpace(baseURL))
	return strings.Contains(lower, "127.0.0.1") || strings.Contains(lower, "localhost")
}

func DefaultOneMinModels() []string {
	return []string{
		"gpt-4.1-mini",
		"gpt-4.1",
		"gpt-4o",
		"gpt-4o-mini",
		"gpt-5",
		"gpt-5-mini",
		"gpt-5-nano",
		"gpt-5.1",
		"gpt-5.2",
		"gpt-5.4",
		"gpt-5.4-mini",
		"gpt-5.4-nano",
		"gpt-5.5",
		"gpt-5.6-luna",
		"gpt-5.6-sol",
		"gpt-5.6-terra",
		"gpt-6-astra",
		"gpt-6-luna",
		"gpt-6-sol",
		"o3",
		"deepseek-v4-pro",
		"deepseek-flash",
		"moonshotai/kimi-k2.7-code",
		"moonshotai/kimi-k2.6",
		"qwen3.7-max",
		"qwen3.7-plus",
		"qwen3.7-flash",
		"qwen3.6-plus",
		"qwen3.6-flash",
		"qwen-max",
		"qwen-plus",
		"qwen-flash",
		"mistral-large-latest",
		"mistral-large-2512",
		"mistral-medium-3-5",
		"mistral-medium-latest",
		"mistral-small-2603",
		"mistral-small-latest",
		"open-mistral-nemo",
		"ministral-14b-latest",
		"magistral-medium-latest",
		"magistral-small-latest",
		"meta/muse-spark-1.3",
		"meta/muse-spark-1.2",
		"meta/muse-spark-1.1",
		"glm-5.3",
		"glm-5.2",
		"glm-5.1",
		"glm-5",
	}
}

func FetchRemoteModels(ctx context.Context, baseURL, apiKey string) ([]string, error) {
	baseURL = strings.TrimSuffix(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = "https://api.1min.ai/openai/v1"
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, "GET", baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, parseAPIError(resp.StatusCode, body)
	}

	var listResp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listResp); err != nil {
		return nil, err
	}
	var models []string
	seen := make(map[string]bool)
	for _, m := range listResp.Data {
		id := strings.TrimSpace(m.ID)
		if id != "" && !seen[id] {
			seen[id] = true
			models = append(models, id)
		}
	}
	return models, nil
}

func toAPIMessages(messages []Message) []apiChatMessage {
	apiMsgs := make([]apiChatMessage, len(messages))
	for i, m := range messages {
		apiMsgs[i] = apiChatMessage{
			Role:       m.Role,
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
			ToolCalls:  m.ToolCalls,
		}
	}
	return apiMsgs
}

// normalizeTools enforces strict OpenAI/Qwen4 Jinja JSON Schema format on tool definitions.
func normalizeTools(tools []Tool) []Tool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]Tool, len(tools))
	for i, t := range tools {
		nt := t
		if strings.TrimSpace(nt.Type) == "" {
			nt.Type = "function"
		}
		if len(bytes.TrimSpace(nt.Function.Parameters)) == 0 {
			nt.Function.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out[i] = nt
	}
	return out
}

// applyReasoningPolicy configures reasoning_effort, chat_template_kwargs and local KV cache_prompt
// according to the active execution profile. Qwen4's native Jinja template supports strictly:
// "off", "low", "high", "xhigh" (sending "medium" triggers HTTP 400 and falls back to default "high").
func (p *OpenAICompatibleProvider) applyReasoningPolicy(ctx context.Context, req *chatRequest) {
	// Enable llama-server prompt KV-cache reuse (prefix cache hit) on local endpoints only.
	if isLocalLLMBaseURL(p.BaseURL) {
		cachePrompt := true
		// Pin llama-server KV-cache slot on multi-slot local backends (e.g. Qwen4 -np 2)
		// so interactive chat (slot 0) is never evicted by background agents (slot 1).
		// Also disable prompt-cache snapshotting on SlotBackground (slot 1) so one-shot
		// background prompts (SleepManager, Profiling, Router, Vision) never fill the shared
		// prompt-cache RAM pool and evict SlotChat's warm prefix cache.
		if p.SupportsMultiSlot {
			if slotID, ok := SlotIDFromContext(ctx); ok {
				s := slotID
				req.IDSlot = &s
				if s == SlotBackground {
					cachePrompt = false
				}
			} else if p.DefaultSlotID != nil && *p.DefaultSlotID >= 0 {
				s := *p.DefaultSlotID
				req.IDSlot = &s
				if s == SlotBackground {
					cachePrompt = false
				}
			}
		}
		req.CachePrompt = &cachePrompt
	}

	if !p.SupportsReasoningEffort {
		return
	}

	setEffort := func(effort string) {
		if effort == "off" {
			req.ReasoningEffort = "off"
			req.ChatTemplateKwargs = map[string]any{
				"enable_thinking":  false,
				"reasoning_effort": "off",
			}
			return
		}
		req.ReasoningEffort = effort
		req.ChatTemplateKwargs = map[string]any{
			"enable_thinking":  true,
			"reasoning_effort": effort,
		}
	}

	effortOverride := ReasoningEffortFromContext(ctx)
	if effortOverride != "" {
		switch effortOverride {
		case "off", "none", "false", "0":
			setEffort("off")
		case "low", "medium":
			// Qwen4 Jinja template supports low/high/xhigh/off (no "medium").
			setEffort("low")
		case "high", "xhigh":
			setEffort(effortOverride)
		}
		return
	}

	profile := ProfileFromContext(ctx)
	if profile == ProfileDefault {
		profile = p.DefaultProfile
	}
	switch profile {
	case ProfileBalanced:
		setEffort("low")
	case ProfileAnalytical:
		setEffort("high")
	case ProfileDeepAnalytical:
		setEffort("xhigh")
	case ProfileRealtime:
		setEffort("off")
	default:
		// Default safe fast behavior for interactive requests without an explicit profile.
		setEffort("off")
	}
}

type apiResponseMessage struct {
	Role             Role       `json:"role"`
	Content          string     `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message      apiResponseMessage `json:"message"`
		FinishReason string             `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

func parseAPIError(statusCode int, bodyBytes []byte) error {
	bodyStr := strings.TrimSpace(string(bodyBytes))
	if bodyStr == "" {
		return fmt.Errorf("API error %d", statusCode)
	}

	var errObj struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Status  string `json:"status"`
			Details []struct {
				Type       string `json:"@type"`
				RetryDelay string `json:"retryDelay"`
			} `json:"details"`
		} `json:"error"`
	}

	if jsonErr := json.Unmarshal(bodyBytes, &errObj); jsonErr == nil && errObj.Error.Message != "" {
		msg := errObj.Error.Message
		msg = strings.ReplaceAll(msg, "\n", " ")
		msg = strings.ReplaceAll(msg, "\r", "")

		retryDelay := ""
		for _, det := range errObj.Error.Details {
			if det.RetryDelay != "" {
				retryDelay = det.RetryDelay
				break
			}
		}

		if retryDelay != "" {
			return fmt.Errorf("API error %d (%s: %s, retry in %s)", statusCode, errObj.Error.Status, msg, retryDelay)
		}
		if errObj.Error.Status != "" {
			return fmt.Errorf("API error %d (%s: %s)", statusCode, errObj.Error.Status, msg)
		}
		return fmt.Errorf("API error %d: %s", statusCode, msg)
	}

	bodyClean := strings.ReplaceAll(bodyStr, "\n", " ")
	bodyClean = strings.ReplaceAll(bodyClean, "\r", "")
	if len(bodyClean) > 200 {
		bodyClean = bodyClean[:200] + "..."
	}
	return fmt.Errorf("API error %d: %s", statusCode, bodyClean)
}

func isRetryableHTTPStatus(statusCode int) bool {
	return statusCode == http.StatusBadGateway || statusCode == http.StatusServiceUnavailable || statusCode == http.StatusGatewayTimeout
}

func retryBackoff(attempt int) time.Duration {
	// Exponential backoff capped at 6s: 800ms, 1.6s, 3.2s, 6s...
	d := 800 * time.Millisecond << (attempt - 1)
	if d > 6*time.Second {
		return 6 * time.Second
	}
	return d
}

func (p *OpenAICompatibleProvider) Generate(ctx context.Context, messages []Message) (string, error) {
	return p.GenerateWithMaxTokens(ctx, messages, 4096)
}

func (p *OpenAICompatibleProvider) GenerateWithMaxTokens(ctx context.Context, messages []Message, maxTokens int) (string, error) {
	res, err := p.GenerateDetailed(ctx, messages, maxTokens)
	if err != nil {
		return "", err
	}
	return res.Content, nil
}

// GenerateDetailed implements DetailedProvider interface to expose FinishReason, ReasoningContent, ToolCalls and token usage.
func (p *OpenAICompatibleProvider) GenerateDetailed(ctx context.Context, messages []Message, maxTokens int) (GenerationResult, error) {
	return p.generateInternal(ctx, toAPIMessages(messages), nil, nil, maxTokens)
}

// GenerateWithTools implements ToolsProvider for strict OpenAI/Qwen4 Jinja tool-calling.
func (p *OpenAICompatibleProvider) GenerateWithTools(ctx context.Context, messages []Message, tools []Tool, toolChoice any, maxTokens int) (GenerationResult, error) {
	return p.generateInternal(ctx, toAPIMessages(messages), normalizeTools(tools), toolChoice, maxTokens)
}

// GenerateVision implements VisionProvider using OpenAI multimodal image_url payloads against the active model/mmproj.
func (p *OpenAICompatibleProvider) GenerateVision(ctx context.Context, prompt string, imageDataURL string, maxTokens int) (string, error) {
	if maxTokens <= 0 {
		maxTokens = 256
	}
	visionCtx := WithProfile(ctx, ProfileRealtime)
	if _, hasSlot := SlotIDFromContext(visionCtx); !hasSlot {
		// Isolate short multimodal camera scans onto SlotBackground so they never evict interactive chat KV-cache on SlotChat.
		visionCtx = WithSlotID(visionCtx, SlotBackground)
	}
	contentParts := []map[string]any{
		{
			"type": "text",
			"text": prompt,
		},
		{
			"type": "image_url",
			"image_url": map[string]string{
				"url": imageDataURL,
			},
		},
	}
	msgs := []apiChatMessage{
		{
			Role:    RoleUser,
			Content: contentParts,
		},
	}
	res, err := p.generateInternal(visionCtx, msgs, nil, nil, maxTokens)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Content), nil
}

func (p *OpenAICompatibleProvider) generateInternal(ctx context.Context, apiMsgs []apiChatMessage, tools []Tool, toolChoice any, maxTokens int) (GenerationResult, error) {
	start := time.Now()
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	isOneMin := strings.Contains(strings.ToLower(p.BaseURL), "1min.ai")
	modelLower := strings.ToLower(strings.TrimSpace(p.ChatModel))
	useMaxCompletion := isOneMin || strings.HasPrefix(modelLower, "gpt-4.1") || strings.HasPrefix(modelLower, "gpt-5") || strings.HasPrefix(modelLower, "o1") || strings.HasPrefix(modelLower, "o3") || strings.HasPrefix(modelLower, "o4")
	omitTemp := strings.HasPrefix(modelLower, "o1") || strings.HasPrefix(modelLower, "o3") || strings.HasPrefix(modelLower, "o4") ||
		(isOneMin && (strings.Contains(modelLower, "deepseek") || strings.Contains(modelLower, "flash") || strings.Contains(modelLower, "reasoner") || strings.Contains(modelLower, "thinking")))

	reqBody := chatRequest{
		Model:       p.ChatModel,
		Messages:    apiMsgs,
		Temperature: p.Temperature,
		Tools:       tools,
		ToolChoice:  toolChoice,
	}
	if omitTemp {
		reqBody.Temperature = nil
	}
	if useMaxCompletion {
		effectiveTokens := maxTokens
		if isOneMin && strings.Contains(modelLower, "flash") && effectiveTokens > 1024 {
			effectiveTokens = 1024
		} else if isOneMin && effectiveTokens > 2048 {
			effectiveTokens = 2048
		}
		reqBody.MaxCompletionTokens = effectiveTokens
	} else {
		reqBody.MaxTokens = maxTokens
	}

	p.applyReasoningPolicy(ctx, &reqBody)

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return GenerationResult{}, err
	}

	maxAttempts := 5
	if isOneMin {
		// Respect 1min.AI max_retries=0 recommendation (plus 1 fallback attempt if FallbackBaseURL is configured)
		if p.FallbackBaseURL != "" {
			maxAttempts = 2
		} else {
			maxAttempts = 1
		}
	}

	var resp *http.Response
	usedFallback := false
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return GenerationResult{}, ctxErr
		}
		baseURL := strings.TrimSuffix(p.BaseURL, "/")
		payload := jsonData
		apiKey := p.APIKey
		if attempt > 1 && p.FallbackBaseURL != "" {
			usedFallback = true
			baseURL = strings.TrimSuffix(p.FallbackBaseURL, "/")
			if strings.Contains(baseURL, "127.0.0.1") || strings.Contains(baseURL, "localhost") {
				apiKey = ""
			}
			fbReq := chatRequest{
				Model:       p.ChatModel,
				Messages:    apiMsgs,
				MaxTokens:   maxTokens,
				Temperature: p.Temperature,
				Tools:       tools,
				ToolChoice:  toolChoice,
			}
			if p.FallbackModel != "" {
				fbReq.Model = p.FallbackModel
			}
			// Appliquer cache_prompt, id_slot et la politique de raisonnement Qwen4 sur le fournisseur de repli
			// (ex: npuProvider -> Qwen4 :52627) pour éviter le défaut lent "high" et protéger le slot chat 0.
			fbProv := &OpenAICompatibleProvider{
				BaseURL:                 baseURL,
				ChatModel:               fbReq.Model,
				SupportsReasoningEffort: strings.Contains(strings.ToLower(fbReq.Model), "qwen4"),
				SupportsMultiSlot:       isMultiSlotLocalModel(baseURL, fbReq.Model),
				DefaultSlotID:           p.DefaultSlotID,
				DefaultProfile:          p.DefaultProfile,
			}
			fbProv.applyReasoningPolicy(ctx, &fbReq)
			if fbData, errM := json.Marshal(fbReq); errM == nil {
				payload = fbData
			}
		}
		req, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/chat/completions", bytes.NewBuffer(payload))
		if err != nil {
			return GenerationResult{}, err
		}

		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}

		resp, err = p.Client.Do(req)
		if err == nil {
			// Retry transient 502/503/504 (e.g. llama-server "Loading model" during warmup/prefill)
			if isRetryableHTTPStatus(resp.StatusCode) && attempt < maxAttempts && !isOneMin {
				bodyTmp, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				wait := retryBackoff(attempt)
				fmt.Printf("[LLM Warning] Transient HTTP %d from %s (attempt %d/%d): %s. Retrying in %v...\n",
					resp.StatusCode, baseURL, attempt, maxAttempts, strings.TrimSpace(string(bodyTmp)), wait)
				select {
				case <-ctx.Done():
					return GenerationResult{}, ctx.Err()
				case <-time.After(wait):
				}
				continue
			}
			break
		}

		if attempt == maxAttempts {
			return GenerationResult{}, fmt.Errorf("failed to contact LLM (%s): %w", baseURL, err)
		}

		if attempt == 1 && p.FallbackBaseURL != "" {
			fmt.Printf("[LLM Fallback] Fournisseur (%s) indisponible (%v), basculement immédiat sur %s...\n", p.BaseURL, err, p.FallbackBaseURL)
			continue
		}

		wait := retryBackoff(attempt)
		fmt.Printf("[LLM Warning] Connection error (attempt %d/%d): %v. Retrying in %v...\n", attempt, maxAttempts, err, wait)
		select {
		case <-ctx.Done():
			return GenerationResult{}, ctx.Err()
		case <-time.After(wait):
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		errBodyStr := strings.ToLower(string(bodyBytes))
		// Compatibilité automatique max_completion_tokens <-> max_tokens / temperature / reasoning_effort / cache_prompt / id_slot
		if resp.StatusCode == http.StatusBadRequest && !usedFallback &&
			(strings.Contains(errBodyStr, "max_tokens") || strings.Contains(errBodyStr, "max_completion_tokens") || strings.Contains(errBodyStr, "temperature") || strings.Contains(errBodyStr, "reasoning_effort") || strings.Contains(errBodyStr, "chat_template_kwargs") || strings.Contains(errBodyStr, "cache_prompt") || strings.Contains(errBodyStr, "id_slot") || strings.Contains(errBodyStr, "slot")) {
			altReq := chatRequest{
				Model:      p.ChatModel,
				Messages:   apiMsgs,
				Tools:      tools,
				ToolChoice: toolChoice,
			}
			if strings.Contains(errBodyStr, "reasoning_effort") || strings.Contains(errBodyStr, "chat_template_kwargs") || strings.Contains(errBodyStr, "cache_prompt") || strings.Contains(errBodyStr, "id_slot") || strings.Contains(errBodyStr, "slot") {
				altReq.Temperature = reqBody.Temperature
				altReq.MaxTokens = reqBody.MaxTokens
				altReq.MaxCompletionTokens = reqBody.MaxCompletionTokens
			} else if strings.Contains(errBodyStr, "temperature") {
				altReq.Temperature = nil
				if reqBody.MaxCompletionTokens > 0 {
					altReq.MaxCompletionTokens = reqBody.MaxCompletionTokens
				} else {
					altReq.MaxTokens = reqBody.MaxTokens
				}
			} else {
				if !omitTemp {
					altReq.Temperature = p.Temperature
				}
				if reqBody.MaxCompletionTokens > 0 {
					altReq.MaxTokens = maxTokens
				} else {
					altReq.MaxCompletionTokens = maxTokens
				}
			}
			if altData, errM := json.Marshal(altReq); errM == nil {
				baseURL := strings.TrimSuffix(p.BaseURL, "/")
				if req2, errR := http.NewRequestWithContext(ctx, "POST", baseURL+"/chat/completions", bytes.NewBuffer(altData)); errR == nil {
					req2.Header.Set("Content-Type", "application/json")
					if p.APIKey != "" {
						req2.Header.Set("Authorization", "Bearer "+p.APIKey)
					}
					if resp2, errDo := p.Client.Do(req2); errDo == nil {
						defer resp2.Body.Close()
						if resp2.StatusCode == http.StatusOK {
							bodyBytes2, _ := io.ReadAll(resp2.Body)
							return parseChatCompletionResult(bodyBytes2, time.Since(start))
						}
					}
				}
			}
		}
		// Si un serveur de repli local est configuré et que l'API Cloud a renvoyé une erreur HTTP (quota, clé, 5xx), basculer sur le modèle local
		if !usedFallback && p.FallbackBaseURL != "" {
			fbURL := strings.TrimSuffix(p.FallbackBaseURL, "/")
			fbModel := p.FallbackModel
			if fbModel == "" {
				fbModel = "qwen3.5:9b"
			}
			fmt.Printf("[LLM Fallback] API (%s / %s) a renvoyé HTTP %d, repli transparent sur %s (%s)...\n", p.BaseURL, p.ChatModel, resp.StatusCode, fbURL, fbModel)
			fbProvider := NewOpenAICompatibleProvider(fbURL, "", fbModel, "")
			if p.DefaultSlotID != nil {
				fbProvider.SetDefaultSlotID(*p.DefaultSlotID)
			}
			return fbProvider.generateInternal(ctx, apiMsgs, tools, toolChoice, maxTokens)
		}
		return GenerationResult{}, parseAPIError(resp.StatusCode, bodyBytes)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return GenerationResult{}, err
	}

	res, err := parseChatCompletionResult(bodyBytes, time.Since(start))
	if err != nil {
		return GenerationResult{}, fmt.Errorf("%w (raw: %s)", err, parseAPIError(resp.StatusCode, bodyBytes))
	}
	return res, nil
}

func parseChatCompletionResult(bodyBytes []byte, elapsed time.Duration) (GenerationResult, error) {
	var chatResp chatResponse
	if err := json.Unmarshal(bodyBytes, &chatResp); err != nil {
		return GenerationResult{}, err
	}
	if len(chatResp.Choices) == 0 {
		return GenerationResult{}, fmt.Errorf("no choices returned")
	}

	choice := chatResp.Choices[0]
	cleanContent, reasoning := ExtractReasoningAndContent(choice.Message.Content, choice.Message.ReasoningContent)

	return GenerationResult{
		Content:          cleanContent,
		ReasoningContent: reasoning,
		ToolCalls:        choice.Message.ToolCalls,
		FinishReason:     choice.FinishReason,
		PromptTokens:     chatResp.Usage.PromptTokens,
		CompletionTokens: chatResp.Usage.CompletionTokens,
		DurationMs:       elapsed.Milliseconds(),
	}, nil
}

func (p *OpenAICompatibleProvider) GenerateStream(ctx context.Context, messages []Message) (<-chan string, <-chan error) {
	out := make(chan string)
	errs := make(chan error, 1)

	go func() {
		defer close(out)
		defer close(errs)

		isOneMin := strings.Contains(strings.ToLower(p.BaseURL), "1min.ai")
		modelLower := strings.ToLower(strings.TrimSpace(p.ChatModel))
		useMaxCompletion := isOneMin || strings.HasPrefix(modelLower, "gpt-4.1") || strings.HasPrefix(modelLower, "gpt-5") || strings.HasPrefix(modelLower, "o1") || strings.HasPrefix(modelLower, "o3") || strings.HasPrefix(modelLower, "o4")
		omitTemp := strings.HasPrefix(modelLower, "o1") || strings.HasPrefix(modelLower, "o3") || strings.HasPrefix(modelLower, "o4") ||
			(isOneMin && (strings.Contains(modelLower, "deepseek") || strings.Contains(modelLower, "flash") || strings.Contains(modelLower, "reasoner") || strings.Contains(modelLower, "thinking")))

		reqBody := chatRequest{
			Model:       p.ChatModel,
			Messages:    toAPIMessages(messages),
			Stream:      true,
			Temperature: p.Temperature,
		}
		if omitTemp {
			reqBody.Temperature = nil
		}
		if useMaxCompletion {
			if isOneMin && strings.Contains(modelLower, "flash") {
				reqBody.MaxCompletionTokens = 1024
			} else if isOneMin {
				reqBody.MaxCompletionTokens = 2048
			} else {
				reqBody.MaxCompletionTokens = 4096
			}
		} else {
			reqBody.MaxTokens = 4096
		}
		p.applyReasoningPolicy(ctx, &reqBody)

		jsonData, err := json.Marshal(reqBody)
		if err != nil {
			errs <- err
			return
		}

		var resp *http.Response
		maxAttempts := 5
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			baseURL := strings.TrimSuffix(p.BaseURL, "/")
			req, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/chat/completions", bytes.NewBuffer(jsonData))
			if err != nil {
				errs <- err
				return
			}

			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "text/event-stream")
			if p.APIKey != "" {
				req.Header.Set("Authorization", "Bearer "+p.APIKey)
			}

			resp, err = p.Client.Do(req)
			if err == nil {
				if isRetryableHTTPStatus(resp.StatusCode) && attempt < maxAttempts && !isOneMin {
					resp.Body.Close()
					wait := retryBackoff(attempt)
					fmt.Printf("[LLM Warning] Transient stream HTTP %d (attempt %d/%d). Retrying in %v...\n", resp.StatusCode, attempt, maxAttempts, wait)
					select {
					case <-ctx.Done():
						errs <- ctx.Err()
						return
					case <-time.After(wait):
					}
					continue
				}
				break
			}

			if attempt == maxAttempts {
				errs <- fmt.Errorf("after %d attempts, failed to start stream: %w", maxAttempts, err)
				return
			}

			wait := retryBackoff(attempt)
			fmt.Printf("[LLM Warning] Connection error in stream (attempt %d/%d): %v. Retrying in %v...\n", attempt, maxAttempts, err, wait)
			select {
			case <-ctx.Done():
				errs <- ctx.Err()
				return
			case <-time.After(wait):
			}
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			bodyBytes, _ := io.ReadAll(resp.Body)
			errBodyStr := strings.ToLower(string(bodyBytes))
			if resp.StatusCode == http.StatusBadRequest && (strings.Contains(errBodyStr, "temperature") || strings.Contains(errBodyStr, "max_tokens") || strings.Contains(errBodyStr, "max_completion_tokens") || strings.Contains(errBodyStr, "reasoning_effort") || strings.Contains(errBodyStr, "chat_template_kwargs") || strings.Contains(errBodyStr, "cache_prompt") || strings.Contains(errBodyStr, "id_slot") || strings.Contains(errBodyStr, "slot")) {
				altReq := chatRequest{
					Model:    p.ChatModel,
					Messages: toAPIMessages(messages),
					Stream:   true,
				}
				if strings.Contains(errBodyStr, "reasoning_effort") || strings.Contains(errBodyStr, "chat_template_kwargs") || strings.Contains(errBodyStr, "cache_prompt") || strings.Contains(errBodyStr, "id_slot") || strings.Contains(errBodyStr, "slot") {
					altReq.Temperature = reqBody.Temperature
					altReq.MaxTokens = reqBody.MaxTokens
					altReq.MaxCompletionTokens = reqBody.MaxCompletionTokens
				} else if strings.Contains(errBodyStr, "temperature") {
					altReq.Temperature = nil
					if reqBody.MaxCompletionTokens > 0 {
						altReq.MaxCompletionTokens = reqBody.MaxCompletionTokens
					} else {
						altReq.MaxTokens = reqBody.MaxTokens
					}
				} else {
					if !omitTemp {
						altReq.Temperature = p.Temperature
					}
					if reqBody.MaxCompletionTokens > 0 {
						altReq.MaxTokens = 4096
					} else {
						altReq.MaxCompletionTokens = 4096
					}
				}
				if altData, errM := json.Marshal(altReq); errM == nil {
					baseURL := strings.TrimSuffix(p.BaseURL, "/")
					if req2, errR := http.NewRequestWithContext(ctx, "POST", baseURL+"/chat/completions", bytes.NewBuffer(altData)); errR == nil {
						req2.Header.Set("Content-Type", "application/json")
						req2.Header.Set("Accept", "text/event-stream")
						if p.APIKey != "" {
							req2.Header.Set("Authorization", "Bearer "+p.APIKey)
						}
						if resp2, errDo := p.Client.Do(req2); errDo == nil && resp2.StatusCode == http.StatusOK {
							resp = resp2
							defer resp.Body.Close()
							goto streamReader
						}
					}
				}
			}
			errs <- parseAPIError(resp.StatusCode, bodyBytes)
			return
		}

	streamReader:
		reader := bufio.NewReader(resp.Body)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				if err != io.EOF {
					errs <- err
				}
				break
			}
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, "data: ") {
				data := strings.TrimPrefix(line, "data: ")
				if data == "[DONE]" {
					break
				}
				var streamResp struct {
					Choices []struct {
						Delta struct {
							Content          string `json:"content"`
							ReasoningContent string `json:"reasoning_content"`
						} `json:"delta"`
					} `json:"choices"`
				}
				if err := json.Unmarshal([]byte(data), &streamResp); err != nil {
					continue
				}
				// Ignore delta.reasoning_content in user-facing output stream so thoughts are never spoken via TTS.
				if len(streamResp.Choices) > 0 && streamResp.Choices[0].Delta.Content != "" {
					select {
					case out <- streamResp.Choices[0].Delta.Content:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()

	return out, errs
}

type embeddingRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`
}

type embeddingResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

func (p *OpenAICompatibleProvider) resolveEmbeddingBaseURL() string {
	if strings.TrimSpace(p.EmbeddingBaseURL) != "" {
		return strings.TrimSuffix(strings.TrimSpace(p.EmbeddingBaseURL), "/")
	}
	baseURL := strings.TrimSuffix(p.BaseURL, "/")
	for _, port := range []string{"52625", "52627", "18081", "18082"} {
		if strings.Contains(baseURL, port) {
			return strings.Replace(baseURL, port, "52626", 1)
		}
	}
	return baseURL
}

func (p *OpenAICompatibleProvider) CreateEmbedding(ctx context.Context, text string) ([]float32, error) {
	reqBody := embeddingRequest{
		Model: p.EmbeddingModel,
		Input: text,
	}

	jsonData, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	var resp *http.Response
	for attempt := 1; attempt <= 5; attempt++ {
		baseURL := p.resolveEmbeddingBaseURL()
		req, err := http.NewRequestWithContext(ctx, "POST", baseURL+"/embeddings", bytes.NewBuffer(jsonData))
		if err != nil {
			return nil, err
		}

		req.Header.Set("Content-Type", "application/json")
		if p.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+p.APIKey)
		}

		resp, err = p.Client.Do(req)
		if err == nil {
			break
		}

		if attempt == 5 {
			return nil, fmt.Errorf("after 5 attempts, failed to create embedding: %w", err)
		}

		fmt.Printf("[LLM Warning] Connection error in embedding (attempt %d/5): %v. Retrying in 1.5s...\n", attempt, err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(1500 * time.Millisecond):
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		fmt.Printf("[LLM Warning] Le serveur n'a pas pu créer l'embedding : %s\n", string(bodyBytes))
		return []float32{}, nil
	}

	var embResp embeddingResponse
	if err := json.NewDecoder(resp.Body).Decode(&embResp); err != nil {
		return nil, err
	}

	if len(embResp.Data) > 0 {
		return embResp.Data[0].Embedding, nil
	}

	return []float32{}, nil
}

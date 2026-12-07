package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Role defines the role of a message sender.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ExecutionProfile controls latency vs. deep-reasoning trade-offs per request (e.g., Qwen4-35B-A3B).
type ExecutionProfile string

const (
	// ProfileDefault lets the provider choose its default behavior.
	ProfileDefault ExecutionProfile = ""
	// ProfileRealtime forces reasoning off / minimal latency (voice, fast chat, DJ open-musique, alerts, vision).
	ProfileRealtime ExecutionProfile = "realtime"
	// ProfileBalanced enables low reasoning effort (Qwen4 native "low") for moderately complex explanatory chat turns.
	ProfileBalanced ExecutionProfile = "balanced"
	// ProfileAnalytical enables high reasoning effort (scientific watch, fact-checking, sysops, introspection, complex chat).
	ProfileAnalytical ExecutionProfile = "analytical"
	// ProfileDeepAnalytical enables maximum reasoning effort ("xhigh") for final synthesis and long-form articles.
	ProfileDeepAnalytical ExecutionProfile = "deep_analytical"
)

const (
	// SlotChat reserves llama-server KV-cache slot 0 exclusively for interactive user chat turns.
	SlotChat = 0
	// SlotBackground isolates background agents, routers, vision, and NPU fallback onto slot 1 so they never evict chat KV cache.
	SlotBackground = 1
)

type ctxProfileKey struct{}
type ctxReasoningEffortKey struct{}
type ctxSlotIDKey struct{}

// WithProfile attaches an ExecutionProfile to ctx so downstream LLM providers can route reasoning dynamically.
func WithProfile(ctx context.Context, profile ExecutionProfile) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxProfileKey{}, profile)
}

// ProfileFromContext retrieves the ExecutionProfile from ctx, returning ProfileDefault if none was set.
func ProfileFromContext(ctx context.Context) ExecutionProfile {
	if ctx == nil {
		return ProfileDefault
	}
	if p, ok := ctx.Value(ctxProfileKey{}).(ExecutionProfile); ok {
		return p
	}
	return ProfileDefault
}

// WithReasoningEffort attaches an explicit reasoning_effort override ("off", "none", "low", "medium", "high", "xhigh") to ctx.
func WithReasoningEffort(ctx context.Context, effort string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxReasoningEffortKey{}, strings.ToLower(strings.TrimSpace(effort)))
}

// ReasoningEffortFromContext retrieves an explicit reasoning_effort override from ctx, if any.
func ReasoningEffortFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if e, ok := ctx.Value(ctxReasoningEffortKey{}).(string); ok {
		return e
	}
	return ""
}

// WithSlotID pins a request to a specific llama-server KV-cache slot (e.g. SlotChat=0, SlotBackground=1).
func WithSlotID(ctx context.Context, slotID int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ctxSlotIDKey{}, slotID)
}

// SlotIDFromContext returns the pinned llama-server slot ID from ctx, if any.
func SlotIDFromContext(ctx context.Context) (int, bool) {
	if ctx == nil {
		return 0, false
	}
	if s, ok := ctx.Value(ctxSlotIDKey{}).(int); ok && s >= 0 {
		return s, true
	}
	return 0, false
}

// Message represents a single message in a conversation.
type Message struct {
	Role             Role       `json:"role"`
	Content          string     `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	Name             string     `json:"name,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	Timestamp        time.Time  `json:"timestamp,omitempty"`
}

// Tool describes an OpenAI/Qwen4 Jinja-compatible function tool definition.
type Tool struct {
	Type     string       `json:"type"` // always "function"
	Function ToolFunction `json:"function"`
}

// ToolFunction describes the function signature and strict JSON Schema parameters.
type ToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// ToolCall represents a structured tool invocation returned by the model.
type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction carries the function name and JSON-encoded arguments.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Provider is the interface that any LLM engine (OpenAI, Ollama, llama-server, etc.) must implement.
type Provider interface {
	// Generate takes a context and a list of messages (history) and returns the assistant's response.
	Generate(ctx context.Context, messages []Message) (string, error)

	// GenerateStream returns channels to stream the response as it is being generated.
	GenerateStream(ctx context.Context, messages []Message) (<-chan string, <-chan error)

	// CreateEmbedding creates a vector representation of a text string (useful for LTM / RAG).
	CreateEmbedding(ctx context.Context, text string) ([]float32, error)
}

// MaxTokensProvider is an optional interface implemented by providers that support specifying max generated tokens.
type MaxTokensProvider interface {
	GenerateWithMaxTokens(ctx context.Context, messages []Message, maxTokens int) (string, error)
}

// GenerationResult represents the outcome of an LLM generation with metadata.
type GenerationResult struct {
	Content          string     `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	FinishReason     string     `json:"finish_reason"` // "stop", "length", "tool_calls", etc.
	PromptTokens     int        `json:"prompt_tokens,omitempty"`
	CompletionTokens int        `json:"completion_tokens,omitempty"`
	DurationMs       int64      `json:"duration_ms,omitempty"`
}

// DetailedProvider is an optional interface implemented by providers that support returning generation metadata.
type DetailedProvider interface {
	GenerateDetailed(ctx context.Context, messages []Message, maxTokens int) (GenerationResult, error)
}

// VisionProvider is an optional interface implemented by providers supporting native multimodal image inputs.
type VisionProvider interface {
	GenerateVision(ctx context.Context, prompt string, imageDataURL string, maxTokens int) (string, error)
}

// ToolsProvider is an optional interface implemented by providers supporting OpenAI/Jinja function calling.
type ToolsProvider interface {
	GenerateWithTools(ctx context.Context, messages []Message, tools []Tool, toolChoice any, maxTokens int) (GenerationResult, error)
}

var (
	reThinkPair  = regexp.MustCompile(`(?is)<think>.*?</think>`)
	reThinkOpen  = regexp.MustCompile(`(?is)<think>.*$`)
	reThinkClose = regexp.MustCompile(`(?is)^.*?</think>`)
)

// ExtractReasoningAndContent separates inline <think>...</think> blocks from final content
// while preserving any structured reasoning_content already returned by llama-server.
func ExtractReasoningAndContent(rawContent, structuredReasoning string) (content string, reasoning string) {
	reasoning = strings.TrimSpace(structuredReasoning)
	cleaned := rawContent

	if strings.Contains(strings.ToLower(cleaned), "<think>") {
		matches := reThinkPair.FindAllString(cleaned, -1)
		if len(matches) > 0 {
			var parts []string
			if reasoning != "" {
				parts = append(parts, reasoning)
			}
			for _, m := range matches {
				inner := strings.TrimSpace(m)
				if len(inner) >= len("<think></think>") {
					inner = inner[len("<think>") : len(inner)-len("</think>")]
				}
				if t := strings.TrimSpace(inner); t != "" {
					parts = append(parts, t)
				}
			}
			reasoning = strings.Join(parts, "\n")
			cleaned = reThinkPair.ReplaceAllString(cleaned, "")
		}
		if strings.Contains(strings.ToLower(cleaned), "<think>") {
			cleaned = reThinkOpen.ReplaceAllString(cleaned, "")
		}
	}
	if strings.Contains(strings.ToLower(cleaned), "</think>") {
		cleaned = reThinkClose.ReplaceAllString(cleaned, "")
	}

	return strings.TrimSpace(cleaned), reasoning
}

// GenerateWithTokens generates a completion using maxTokens if the provider implements MaxTokensProvider,
// or falls back to standard Generate.
func GenerateWithTokens(ctx context.Context, provider Provider, messages []Message, maxTokens int) (string, error) {
	if mtp, ok := provider.(MaxTokensProvider); ok {
		return mtp.GenerateWithMaxTokens(ctx, messages, maxTokens)
	}
	return provider.Generate(ctx, messages)
}

// GenerateDetailedWithFallback calls GenerateDetailed if supported, or falls back to GenerateWithTokens.
func GenerateDetailedWithFallback(ctx context.Context, provider Provider, messages []Message, maxTokens int) (GenerationResult, error) {
	if dp, ok := provider.(DetailedProvider); ok {
		return dp.GenerateDetailed(ctx, messages, maxTokens)
	}
	content, err := GenerateWithTokens(ctx, provider, messages, maxTokens)
	return GenerationResult{Content: content, FinishReason: "stop"}, err
}

// Token budgets tailored for Qwen4-35B-A3B (65 536 total context = 32 768 tokens/slot)
// where max_tokens covers BOTH reasoning_content (thinking) and final content.
const (
	DefaultArticleMaxTokens  = 16384
	DefaultReviewMaxTokens   = 16384
	DefaultAuditMaxTokens    = 8192
	DefaultVerdictMaxTokens  = 2048
	DefaultRefCheckMaxTokens = 1536
	DefaultBlockFixMaxTokens = 4096
)

// ContinuationOptions customizes multi-pass continuation when a generation hits token limits
// or finishes structurally incomplete.
type ContinuationOptions struct {
	ContinuationPrompt string
	MaxPasses          int
	// IsIncomplete optionally inspects content when finish_reason != "length" to detect
	// structural truncation (e.g. missing </article> or unclosed HTML block).
	IsIncomplete     func(content string) bool
	OnLengthDetected func(pass int)
}

// GenerateWithContinuation generates a completion. If finish_reason indicates token exhaustion ("length"),
// it triggers an automatic continuation loop (up to 4 passes) to seamlessly complete the output and conclusion.
// It also invokes onLengthDetected callback if provided, allowing callers to log an alert.
func GenerateWithContinuation(ctx context.Context, provider Provider, messages []Message, maxTokens int, onLengthDetected func(pass int)) (string, error) {
	return GenerateWithContinuationOptions(ctx, provider, messages, maxTokens, ContinuationOptions{
		OnLengthDetected: onLengthDetected,
	})
}

// GenerateWithCustomContinuation generates a completion with a specialized prompt for subsequent continuation turns.
func GenerateWithCustomContinuation(ctx context.Context, provider Provider, messages []Message, maxTokens int, continuationPrompt string, onLengthDetected func(pass int)) (string, error) {
	return GenerateWithContinuationOptions(ctx, provider, messages, maxTokens, ContinuationOptions{
		ContinuationPrompt: continuationPrompt,
		OnLengthDetected:   onLengthDetected,
	})
}

// GenerateWithContinuationOptions executes a completion with smart continuation:
//   - If Qwen4/reasoning exhausts maxTokens before emitting any content, retries with lower reasoning effort.
//   - Runs up to MaxPasses (default 4) continuation turns on finish_reason="length"/"max_tokens" or when
//     IsIncomplete(content) reports structural truncation.
//   - Downgrades reasoning effort from xhigh/high to balanced (low) on continuation turns so thinking
//     does not starve the remaining output tokens.
//   - Stitches continuation boundaries without splitting words/tags or duplicating repeated splice lines.
func GenerateWithContinuationOptions(ctx context.Context, provider Provider, messages []Message, maxTokens int, opts ContinuationOptions) (string, error) {
	res, err := GenerateDetailedWithFallback(ctx, provider, messages, maxTokens)
	if err != nil {
		return "", err
	}

	content := res.Content
	finishReason := res.FinishReason

	// Special case: thinking/reasoning consumed 100% of maxTokens and produced empty content.
	// Retry from scratch with balanced (low) reasoning effort so the actual output is written.
	if strings.TrimSpace(content) == "" && isLengthFinishReason(finishReason) {
		retryCtx := downgradeReasoningForContinuation(ctx, false)
		retryRes, retryErr := GenerateDetailedWithFallback(retryCtx, provider, messages, maxTokens)
		if retryErr == nil {
			content = retryRes.Content
			finishReason = retryRes.FinishReason
		}
	}

	continuationPrompt := opts.ContinuationPrompt
	if continuationPrompt == "" {
		continuationPrompt = "Continue immédiatement à l'endroit EXACT où ton texte a été coupé (sans répéter ce qui précède ni ajouter de préambule) pour achever complètement l'article et poser la conclusion. Ferme proprement toutes les balises HTML (dont </article>)."
	}

	maxPasses := opts.MaxPasses
	if maxPasses <= 0 {
		maxPasses = 4
	}

	pass := 0
	for pass < maxPasses {
		needsLengthCont := isLengthFinishReason(finishReason)
		needsStructCont := !needsLengthCont && opts.IsIncomplete != nil && strings.TrimSpace(content) != "" && opts.IsIncomplete(content)
		if !needsLengthCont && !needsStructCont {
			break
		}

		pass++
		if opts.OnLengthDetected != nil {
			opts.OnLengthDetected(pass)
		}

		continuationMessages := append([]Message{}, messages...)
		continuationMessages = append(continuationMessages,
			Message{Role: RoleAssistant, Content: content},
			Message{Role: RoleUser, Content: continuationPrompt},
		)

		// Lower reasoning effort on continuation passes so thinking tokens don't starve output.
		contCtx := downgradeReasoningForContinuation(ctx, pass >= 3)
		nextRes, nextErr := GenerateDetailedWithFallback(contCtx, provider, continuationMessages, maxTokens)
		if nextErr != nil {
			fmt.Printf("[LLM Warning] Continuation pass #%d failed: %v\n", pass, nextErr)
			break
		}

		// If reasoning still starved continuation content, retry this pass with reasoning off.
		if strings.TrimSpace(nextRes.Content) == "" && isLengthFinishReason(nextRes.FinishReason) {
			noThinkCtx := downgradeReasoningForContinuation(ctx, true)
			retryRes, retryErr := GenerateDetailedWithFallback(noThinkCtx, provider, continuationMessages, maxTokens)
			if retryErr == nil {
				nextRes = retryRes
			}
		}

		if strings.TrimSpace(nextRes.Content) == "" {
			break
		}

		content = StitchContinuation(content, nextRes.Content)
		finishReason = nextRes.FinishReason
	}

	return content, nil
}

func isLengthFinishReason(reason string) bool {
	r := strings.ToLower(strings.TrimSpace(reason))
	return r == "length" || r == "max_tokens"
}

// downgradeReasoningForContinuation steps down heavy analytical reasoning profiles on continuation
// turns so Qwen4 dedicates its token budget to finishing the cut-off text rather than re-planning.
func downgradeReasoningForContinuation(ctx context.Context, forceOff bool) context.Context {
	if forceOff {
		return WithProfile(ctx, ProfileRealtime)
	}
	switch ProfileFromContext(ctx) {
	case ProfileDeepAnalytical, ProfileAnalytical:
		return WithProfile(ctx, ProfileBalanced)
	default:
		return ctx
	}
}

var reBlockTagPrefix = regexp.MustCompile(`(?i)^<(?:article|section|h[1-6]|p|ul|ol|li|table|thead|tbody|tfoot|tr|div|pre|blockquote)\b|^</(?:article|section|ul|ol|table|thead|tbody|tfoot|tr|div|pre|blockquote)>`)

// StitchContinuation joins a truncated output with its continuation without duplicating an
// overlapped tail or inserting destructive newlines mid-word or mid-HTML-tag.
func StitchContinuation(prev, next string) string {
	if prev == "" {
		return next
	}
	if next == "" {
		return prev
	}

	// 1. Deduplicate overlap when the model repeats the last partial line or trailing phrase.
	next = trimContinuationOverlap(prev, next)
	if next == "" {
		return prev
	}

	prevTrimRight := strings.TrimRight(prev, " \t\r\n")
	nextTrimLeft := strings.TrimLeft(next, " \t\r\n")
	if prevTrimRight == "" {
		return next
	}
	if nextTrimLeft == "" {
		return prev
	}

	// 2. If prev ended inside an unclosed HTML tag (<tag attr...), join directly.
	lastLT := strings.LastIndexByte(prevTrimRight, '<')
	lastGT := strings.LastIndexByte(prevTrimRight, '>')
	if lastLT > lastGT {
		return prevTrimRight + nextTrimLeft
	}

	// 3. If next begins with a block-level HTML tag and prev ended on a tag or sentence boundary,
	// separate cleanly with a newline.
	lastByte := prevTrimRight[len(prevTrimRight)-1]
	if reBlockTagPrefix.MatchString(nextTrimLeft) && (lastByte == '>' || lastByte == '.' || lastByte == '!' || lastByte == '?' || lastByte == ':') {
		return prevTrimRight + "\n" + nextTrimLeft
	}

	// 4. If next begins with a closing inline tag (</strong>, </em>, </p>, etc.) or punctuation/hyphen,
	// attach directly without breaking the sentence or tag.
	firstByte := nextTrimLeft[0]
	if strings.HasPrefix(nextTrimLeft, "</") ||
		strings.HasPrefix(nextTrimLeft, "’") || strings.HasPrefix(nextTrimLeft, "»") ||
		firstByte == '>' || firstByte == ',' || firstByte == '.' || firstByte == ';' ||
		firstByte == ':' || firstByte == '!' || firstByte == '?' || firstByte == ')' ||
		firstByte == ']' || firstByte == '-' || firstByte == '\'' {
		return prevTrimRight + nextTrimLeft
	}

	// 5. If prev ended with an opening character or hyphen/apostrophe, attach directly.
	if strings.HasSuffix(prevTrimRight, "’") || strings.HasSuffix(prevTrimRight, "«") ||
		lastByte == '-' || lastByte == '(' || lastByte == '[' || lastByte == '\'' || lastByte == '/' || lastByte == '>' {
		if lastByte == '>' {
			// Keep newline between block elements, space before plain text after inline closing tag
			if strings.HasPrefix(nextTrimLeft, "<") {
				return prevTrimRight + "\n" + nextTrimLeft
			}
			return prevTrimRight + " " + nextTrimLeft
		}
		return prevTrimRight + nextTrimLeft
	}

	// 6. Default inline continuation: join with a single space (never a raw "\n" that breaks <p> blocks).
	return prevTrimRight + " " + nextTrimLeft
}

func trimContinuationOverlap(prev, next string) string {
	prevTrim := strings.TrimRight(prev, " \t\r\n")
	nextTrim := strings.TrimLeft(next, " \t\r\n")
	if prevTrim == "" || nextTrim == "" {
		return next
	}

	// Check exact match of the last partial line of prev at the start of next (e.g. code/HTML line repeat).
	if nlIdx := strings.LastIndexByte(prevTrim, '\n'); nlIdx != -1 {
		lastLine := strings.TrimSpace(prevTrim[nlIdx+1:])
		if len(lastLine) >= 8 && strings.HasPrefix(nextTrim, lastLine) {
			return nextTrim[len(lastLine):]
		}
	}

	// General longest suffix/prefix overlap (bounded to last 200 bytes, min 12 bytes to avoid false matches).
	maxCheck := 200
	if len(prevTrim) < maxCheck {
		maxCheck = len(prevTrim)
	}
	if len(nextTrim) < maxCheck {
		maxCheck = len(nextTrim)
	}
	for n := maxCheck; n >= 12; n-- {
		if prevTrim[len(prevTrim)-n:] == nextTrim[:n] {
			return nextTrim[n:]
		}
	}
	return next
}

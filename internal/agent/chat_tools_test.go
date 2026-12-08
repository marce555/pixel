package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marce555/pixel/internal/deltatracker"
	"github.com/marce555/pixel/internal/llm"
	"github.com/marce555/pixel/internal/memory"
	"github.com/marce555/pixel/internal/scheduler"
)

type mockToolsChatProvider struct {
	calls          int
	receivedTools  []llm.Tool
	seenToolResult []llm.Message
}

func (m *mockToolsChatProvider) Generate(ctx context.Context, messages []llm.Message) (string, error) {
	return "fallback", nil
}

func (m *mockToolsChatProvider) GenerateStream(ctx context.Context, messages []llm.Message) (<-chan string, <-chan error) {
	out := make(chan string, 1)
	errs := make(chan error, 1)
	out <- "stream-fallback"
	close(out)
	close(errs)
	return out, errs
}

func (m *mockToolsChatProvider) CreateEmbedding(ctx context.Context, text string) ([]float32, error) {
	return []float32{0.5, 0.5, 0.5}, nil
}

func (m *mockToolsChatProvider) GenerateWithTools(ctx context.Context, messages []llm.Message, tools []llm.Tool, toolChoice any, maxTokens int) (llm.GenerationResult, error) {
	m.calls++
	m.receivedTools = tools
	if m.calls == 1 {
		return llm.GenerationResult{
			FinishReason: "tool_calls",
			ToolCalls: []llm.ToolCall{
				{
					ID:   "call_delta_1",
					Type: "function",
					Function: llm.ToolCallFunction{
						Name:      "delta_tracker",
						Arguments: `{"action":"snapshot_diff","source":"arxiv","query":"predictive coding","max_results":5}`,
					},
				},
				{
					ID:   "call_ledger_1",
					Type: "function",
					Function: llm.ToolCallFunction{
						Name:      "error_ledger",
						Arguments: `{"action":"record","article_title":"Test AppliYou","invalidated_claim":"Date 2014 erronée","correction":"Date réelle 2007","severity":"false"}`,
					},
				},
			},
		}, nil
	}

	// Round 2: verify raw tool outputs were injected into context
	for _, msg := range messages {
		if msg.Role == llm.RoleTool {
			m.seenToolResult = append(m.seenToolResult, msg)
		}
	}
	return llm.GenerationResult{
		FinishReason: "stop",
		Content:      "Résultat synchronisé vérifié : 1 papier arXiv trouvé et erreur consignée dans error_ledger.",
	}, nil
}

func TestInteractiveChatSynchronousToolCallingLoop(t *testing.T) {
	arxivSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:arxiv="http://arxiv.org/schemas/atom">
  <entry>
    <id>http://arxiv.org/abs/2612.99999v1</id>
    <published>2026-12-08T08:00:00Z</published>
    <updated>2026-12-08T08:00:00Z</updated>
    <title>Predictive Coding in Cortical Circuits</title>
    <summary>Grounded primary preprint.</summary>
    <author><name>Jane Doe</name></author>
    <arxiv:primary_category term="q-bio.NC"/>
  </entry>
</feed>`))
	}))
	defer arxivSrv.Close()

	dt := deltatracker.NewTracker(t.TempDir())
	dt.SetArxivBaseURL(arxivSrv.URL)
	el := memory.NewErrorLedger(filepath.Join(t.TempDir(), "ledger.json"))
	prov := &mockToolsChatProvider{}

	sup := &SuperiorAgent{
		llmProvider:  prov,
		deltaTracker: dt,
		errorLedger:  el,
	}

	out := make(chan string, 10)
	errs := make(chan error, 2)
	readyCalled := false

	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "Tu es Pixel."},
		{Role: llm.RoleUser, Content: "Vérifie arXiv sur predictive coding et consigne l'erreur 2014."},
	}

	sup.runInteractiveChatWithTools(context.Background(), msgs[1].Content, llm.ProfileAnalytical, msgs, out, errs, func() {
		readyCalled = true
	})
	close(out)
	close(errs)

	if !readyCalled {
		t.Fatalf("expected signalReady to be called")
	}
	if prov.calls != 2 {
		t.Fatalf("expected 2 inference rounds (tool_call + grounded synthesis), got %d", prov.calls)
	}
	if len(prov.seenToolResult) != 2 {
		t.Fatalf("expected 2 RoleTool messages injected into context, got %d", len(prov.seenToolResult))
	}
	if !strings.Contains(prov.seenToolResult[0].Content, "2612.99999v1") || !strings.Contains(prov.seenToolResult[0].Content, `"endpoint_status":"ok"`) {
		t.Fatalf("delta_tracker tool output missing expected snapshot fields: %s", prov.seenToolResult[0].Content)
	}
	if el.Count() != 1 {
		t.Fatalf("expected 1 error persisted in ErrorLedger via synchronous tool_call, got %d", el.Count())
	}

	var reply strings.Builder
	for chunk := range out {
		reply.WriteString(chunk)
	}
	if !strings.Contains(reply.String(), "Résultat synchronisé vérifié") {
		t.Fatalf("unexpected final reply: %q", reply.String())
	}
}

type emptyFactSearcher struct{}

func (emptyFactSearcher) SearchWeb(query string) (string, error)       { return "", nil }
func (emptyFactSearcher) SearchWikipedia(query string) (string, error) { return "", nil }
func (emptyFactSearcher) ReadURLContent(u string) (string, error)      { return "", nil }

type alwaysConfirmMockLLM struct{}

func (alwaysConfirmMockLLM) Generate(ctx context.Context, messages []llm.Message) (string, error) {
	return `{"verdict":"confirmé","evidence":"je crois que c'est vrai","source_url":""}`, nil
}
func (alwaysConfirmMockLLM) GenerateStream(ctx context.Context, messages []llm.Message) (<-chan string, <-chan error) {
	return nil, nil
}
func (alwaysConfirmMockLLM) CreateEmbedding(ctx context.Context, text string) ([]float32, error) {
	return nil, nil
}

func TestFactCheckerBlocksParametricValidationWithoutExternalEvidence(t *testing.T) {
	fc := NewFactCheckerAgent(nil, emptyFactSearcher{})
	fc.primaryOverride = alwaysConfirmMockLLM{}
	model := fc.resolveModel()

	verdict := fc.verifyClaim(context.Background(), model, extractedClaim{
		Claim:   "La constante X vaut 42,7",
		Excerpt: "La constante X vaut 42,7",
		Query:   "constante X 42.7",
	}, func(string) {})

	if verdict.Verdict != scheduler.ClaimUnverifiable {
		t.Fatalf("expected ClaimUnverifiable when external evidence is empty, got %q (%s)", verdict.Verdict, verdict.Evidence)
	}
}

func TestLTMFlagsUnverifiedSelfOutputInRecall(t *testing.T) {
	ltm := &memory.LTM{
		Entries: make([]memory.MemoryEntry, 0),
		Index:   memory.NewMemoryIndex(),
	}
	emb := []float32{0.8, 0.2, 0.1}
	_ = ltm.StoreMemoryWithMeta(context.Background(), "Technical", "self_expression", "Article AppliYou", "J'ai publié sur AppliYou une synthèse sur le codage prédictif.", []string{"appliyou"}, emb, 0.8, true)

	if len(ltm.Entries) != 1 || !ltm.Entries[0].UnverifiedSelfOutput {
		t.Fatalf("expected UnverifiedSelfOutput=true on stored self-output entry: %+v", ltm.Entries)
	}

	recalled, err := ltm.SearchMemory(context.Background(), "codage prédictif", emb, 3)
	if err != nil || len(recalled) == 0 {
		t.Fatalf("expected recalled memory, got %v (err=%v)", recalled, err)
	}
	if !strings.Contains(recalled[0], "unverified_self_output: true") {
		t.Fatalf("expected recalled self-output to carry unverified_self_output marker, got: %s", recalled[0])
	}
}

type fastPathToolsProbeProvider struct {
	toolChoiceSeen any
	toolsCount     int
	systemPrompt   string
	streamCalled   bool
}

func (p *fastPathToolsProbeProvider) Generate(ctx context.Context, messages []llm.Message) (string, error) {
	return "unused", nil
}
func (p *fastPathToolsProbeProvider) GenerateStream(ctx context.Context, messages []llm.Message) (<-chan string, <-chan error) {
	p.streamCalled = true
	out := make(chan string, 1)
	errs := make(chan error, 1)
	out <- "streamed"
	close(out)
	close(errs)
	return out, errs
}
func (p *fastPathToolsProbeProvider) CreateEmbedding(ctx context.Context, text string) ([]float32, error) {
	return []float32{0.1}, nil
}
func (p *fastPathToolsProbeProvider) GenerateWithTools(ctx context.Context, messages []llm.Message, tools []llm.Tool, toolChoice any, maxTokens int) (llm.GenerationResult, error) {
	p.toolChoiceSeen = toolChoice
	p.toolsCount = len(tools)
	if len(messages) > 0 {
		p.systemPrompt = messages[0].Content
	}
	return llm.GenerationResult{
		FinishReason: "stop",
		Content:      "C'est noté, la veille cybersécurité continue en arrière-plan.",
	}, nil
}

func TestFastPathPreservesToolsPrefixWithToolChoiceNone(t *testing.T) {
	prov := &fastPathToolsProbeProvider{}
	sup := &SuperiorAgent{
		llmProvider:  prov,
		deltaTracker: deltatracker.NewTracker(t.TempDir()),
		errorLedger:  memory.NewErrorLedger(filepath.Join(t.TempDir(), "ledger.json")),
	}
	out := make(chan string, 4)
	errs := make(chan error, 2)
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: "Tu es Pixel."},
		{Role: llm.RoleUser, Content: "Parfait !"},
	}
	sup.runInteractiveChatWithTools(context.Background(), "Parfait !", llm.ProfileRealtime, msgs, out, errs, func() {})
	close(out)
	close(errs)

	if prov.streamCalled {
		t.Fatalf("expected fast-path turn to preserve KV-cache prefix via GenerateWithTools(tool_choice=none), not GenerateStream")
	}
	if prov.toolChoiceSeen != "none" {
		t.Fatalf("expected tool_choice=\"none\" on fast-path acknowledgment, got %v", prov.toolChoiceSeen)
	}
	if prov.toolsCount == 0 {
		t.Fatalf("expected full tools schema to remain attached on fast-path turn for KV-cache prefix reuse")
	}
	if !strings.Contains(prov.systemPrompt, "OUTILS SYNCHRONES DISPONIBLES") {
		t.Fatalf("expected synchronousToolsSystemRule to remain appended on fast-path turn")
	}
}

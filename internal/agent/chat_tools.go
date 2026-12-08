package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/marce555/pixel/internal/deltatracker"
	"github.com/marce555/pixel/internal/llm"
	"github.com/marce555/pixel/internal/memory"
)

const (
	maxChatToolRounds      = 3
	maxChatToolOutputChars = 10000
	chatToolExecTimeout    = 25 * time.Second
)

// SetDeltaTracker attaches the persistent deterministic delta tracker to SuperiorAgent.
func (a *SuperiorAgent) SetDeltaTracker(dt *deltatracker.Tracker) {
	a.deltaTracker = dt
}

// SetErrorLedger attaches the persistent error ledger to SuperiorAgent.
func (a *SuperiorAgent) SetErrorLedger(el *memory.ErrorLedger) {
	a.errorLedger = el
}

func (a *SuperiorAgent) ensureDeltaTracker() *deltatracker.Tracker {
	a.toolsInitOnce.Do(func() {
		if a.deltaTracker == nil {
			a.deltaTracker = deltatracker.NewTracker("delta_snapshots")
		}
		if a.errorLedger == nil {
			a.errorLedger = memory.NewErrorLedger("pixel_error_ledger.json")
		}
	})
	return a.deltaTracker
}

func (a *SuperiorAgent) ensureErrorLedger() *memory.ErrorLedger {
	a.ensureDeltaTracker()
	return a.errorLedger
}

// BuildInteractiveChatTools constructs the OpenAI/Qwen4 Jinja-compatible tools schema
// exposed synchronously during interactive chat turns.
func (a *SuperiorAgent) BuildInteractiveChatTools() []llm.Tool {
	var tools []llm.Tool

	if a.skillManager != nil && a.skillManager.IsResearchCapable("academic_radar") {
		tools = append(tools, llm.Tool{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        "academic_radar",
				Description: "Recherche synchrone dans la littérature scientifique primaire (OpenAlex, arXiv, PubMed, CrossRef) avec DOIs vérifiés, auteurs, citations et résumés.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"properties": {
						"query": {"type": "string", "description": "Mots-clés scientifiques (anglais recommandé pour arXiv/PubMed)"},
						"mode": {"type": "string", "enum": ["relevance", "recent", "cited", "counterpoint"], "description": "Mode de tri ou contre-thèses"},
						"citing_doi": {"type": "string", "description": "Optionnel : DOI dont on veut trouver les papiers citants via OpenAlex"},
						"top": {"type": "integer", "description": "Nombre de résultats (1 à 10, défaut 5)"}
					},
					"required": ["query"]
				}`),
			},
		})
	}

	if a.webAgent != nil {
		tools = append(tools, llm.Tool{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        "web_search",
				Description: "Recherche web synchrone (web général, actualités RSS ou Wikipédia) pour vérifier un fait ou obtenir une donnée récente.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"properties": {
						"query": {"type": "string", "description": "Requête de recherche concise"},
						"source": {"type": "string", "enum": ["web", "news", "wikipedia"], "description": "Source à interroger (défaut: web)"}
					},
					"required": ["query"]
				}`),
			},
		})
	}

	tools = append(tools, llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        "delta_tracker",
			Description: "Exécute une requête arXiv déterministe avec snapshot persistant (SHA-256) et calcule le delta exact (ajouts/modifications) depuis la dernière exécution valide, en séparant strictement endpoint_status de results_count.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"action": {"type": "string", "enum": ["snapshot_diff", "list"], "description": "snapshot_diff pour exécuter et comparer au snapshot précédent, list pour lister les baselines suivies"},
					"source": {"type": "string", "enum": ["arxiv"], "description": "Source primaire (défaut: arxiv)"},
					"query": {"type": "string", "description": "Requête arXiv (ex: 'cat:cs.AI' ou 'predictive coding music')"},
					"max_results": {"type": "integer", "description": "Nombre maximum d'entrées (défaut 15, max 50)"}
				},
				"required": ["action"]
			}`),
		},
	})

	tools = append(tools, llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        "error_ledger",
			Description: "Consulte ou alimente le registre persistant des erreurs de Pixel (affirmations publiées sur AppliYou invalidées ou corrigées a posteriori).",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"action": {"type": "string", "enum": ["list", "search", "record"], "description": "list, search ou record"},
					"query": {"type": "string", "description": "Mots-clés de recherche (pour action=search)"},
					"limit": {"type": "integer", "description": "Nombre max d'entrées (défaut 10)"},
					"article_title": {"type": "string", "description": "Titre de l'article concerné (pour action=record)"},
					"invalidated_claim": {"type": "string", "description": "Affirmation invalidée ou corrigée (pour action=record)"},
					"correction": {"type": "string", "description": "Correction validée (pour action=record)"},
					"reason": {"type": "string", "description": "Cause de l'erreur (pour action=record)"},
					"source_url": {"type": "string", "description": "URL ou DOI de la source de réfutation (pour action=record)"},
					"severity": {"type": "string", "enum": ["false", "imprecise", "biblio_chimera", "retracted"], "description": "Gravité (défaut: false)"}
				},
				"required": ["action"]
			}`),
		},
	})

	if a.skillManager != nil && a.skillManager.IsResearchCapable("ltm_bridge_finder") {
		tools = append(tools, llm.Tool{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        "ltm_bridge_finder",
				Description: "Découvre des ponts conceptuels inter-domaines et des résonances inattendues dans la mémoire vectorielle LTM de Pixel.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"properties": {
						"query": {"type": "string", "description": "Thème d'ancrage ou 'serendipity'"},
						"top": {"type": "integer", "description": "Nombre de ponts (1 à 8, défaut 4)"}
					},
					"required": ["query"]
				}`),
			},
		})
	}

	if a.skillManager != nil && a.skillManager.IsResearchCapable("self_audit_feed") {
		tools = append(tools, llm.Tool{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        "self_audit_feed",
				Description: "Consulte le fil réflexif des publications AppliYou de Pixel, des corrections FactChecker/Reviewer et des chimères journalisées.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"properties": {
						"mode": {"type": "string", "enum": ["delta", "summary", "patterns"], "description": "delta, summary ou patterns"},
						"top": {"type": "integer", "description": "Nombre d'éléments (défaut 4)"}
					}
				}`),
			},
		})
	}

	if a.skillManager != nil && a.skillManager.IsResearchCapable("cyber_watch") {
		tools = append(tools, llm.Tool{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        "cyber_watch",
				Description: "Veille cybersécurité en direct sur les sources officielles (CISA KEV, CERT-FR ANSSI, GitHub Advisories critiques, NIST NVD) pour obtenir les dernières failles critiques, CVEs ou vérifier un logiciel/système.",
				Parameters: json.RawMessage(`{
					"type": "object",
					"properties": {
						"mode": {"type": "string", "enum": ["summary", "delta", "critical", "search"], "description": "summary (dernières failles importantes), delta (nouveautés), critical (uniquement critiques/KEV), ou search"},
						"query": {"type": "string", "description": "Produit, OS ou numéro CVE à rechercher (pour mode=search)"},
						"top": {"type": "integer", "description": "Nombre de failles à retourner (défaut 6, max 15)"}
					}
				}`),
			},
		})
	}

	return tools
}

func truncateToolOutput(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxChatToolOutputChars {
		return s
	}
	return s[:maxChatToolOutputChars] + "\n...[SORTIE TRONQUÉE]"
}

// executeChatToolCall executes a single synchronous tool_call and returns a raw string/JSON payload.
func (a *SuperiorAgent) executeChatToolCall(ctx context.Context, tc llm.ToolCall) string {
	execCtx, cancel := context.WithTimeout(ctx, chatToolExecTimeout)
	defer cancel()

	name := strings.TrimSpace(tc.Function.Name)
	rawArgs := strings.TrimSpace(tc.Function.Arguments)
	if rawArgs == "" {
		rawArgs = "{}"
	}
	fmt.Printf("[ChatTools] Exécution synchrone : %s(%s)\n", name, rawArgs)

	switch name {
	case "academic_radar":
		var args struct {
			Query     string `json:"query"`
			Mode      string `json:"mode"`
			CitingDOI string `json:"citing_doi"`
			Top       int    `json:"top"`
		}
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return fmt.Sprintf(`{"error": "arguments JSON invalides: %v"}`, err)
		}
		if a.skillManager == nil {
			return `{"error": "SkillManager non initialisé"}`
		}
		var qParts []string
		if strings.TrimSpace(args.CitingDOI) != "" {
			qParts = append(qParts, "--citing", strings.TrimSpace(args.CitingDOI))
		} else if strings.TrimSpace(args.Query) != "" {
			qParts = append(qParts, strings.TrimSpace(args.Query))
		}
		switch strings.ToLower(strings.TrimSpace(args.Mode)) {
		case "recent":
			qParts = append(qParts, "--recent")
		case "cited":
			qParts = append(qParts, "--cited")
		case "counterpoint":
			qParts = append(qParts, "--counterpoint")
		}
		if args.Top > 0 && args.Top <= 10 {
			qParts = append(qParts, fmt.Sprintf("--top %d", args.Top))
		} else {
			qParts = append(qParts, "--top 5")
		}
		res, err := a.skillManager.ExecuteSkill(execCtx, "academic_radar", strings.Join(qParts, " "))
		if err != nil {
			fmt.Printf("[ChatTools] Erreur academic_radar : %v\n", err)
			return fmt.Sprintf(`{"endpoint_status": "error", "error": %q}`, err.Error())
		}
		return truncateToolOutput(res)

	case "web_search":
		var args struct {
			Query  string `json:"query"`
			Source string `json:"source"`
		}
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return fmt.Sprintf(`{"error": "arguments JSON invalides: %v"}`, err)
		}
		if a.webAgent == nil {
			return `{"error": "WebAgent non initialisé"}`
		}
		var res string
		var err error
		switch strings.ToLower(strings.TrimSpace(args.Source)) {
		case "news":
			res, err = a.webAgent.SearchNews(args.Query)
		case "wikipedia":
			res, err = a.webAgent.SearchWikipedia(args.Query)
		default:
			res, err = a.webAgent.SearchWeb(args.Query)
		}
		if err != nil {
			fmt.Printf("[ChatTools] Erreur web_search (%s) : %v\n", args.Source, err)
			return fmt.Sprintf(`{"endpoint_status": "error", "error": %q}`, err.Error())
		}
		return truncateToolOutput(res)

	case "delta_tracker":
		var args struct {
			Action     string `json:"action"`
			Source     string `json:"source"`
			Query      string `json:"query"`
			MaxResults int    `json:"max_results"`
		}
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return fmt.Sprintf(`{"error": "arguments JSON invalides: %v"}`, err)
		}
		dt := a.ensureDeltaTracker()
		if strings.EqualFold(strings.TrimSpace(args.Action), "list") {
			baselines, err := dt.ListTrackedBaselines()
			if err != nil {
				return fmt.Sprintf(`{"error": %q}`, err.Error())
			}
			b, _ := json.Marshal(map[string]any{
				"count":     len(baselines),
				"baselines": baselines,
			})
			return truncateToolOutput(string(b))
		}
		src := strings.TrimSpace(args.Source)
		if src == "" {
			src = "arxiv"
		}
		snap, report, err := dt.FetchAndComputeDelta(execCtx, src, args.Query, args.MaxResults)
		if err != nil {
			return fmt.Sprintf(`{"endpoint_status": %q, "error": %q}`, snap.EndpointStatus, err.Error())
		}
		b, _ := json.Marshal(map[string]any{
			"snapshot": snap,
			"delta":    report,
		})
		return truncateToolOutput(string(b))

	case "error_ledger":
		var args struct {
			Action           string `json:"action"`
			Query            string `json:"query"`
			Limit            int    `json:"limit"`
			ArticleTitle     string `json:"article_title"`
			InvalidatedClaim string `json:"invalidated_claim"`
			Correction       string `json:"correction"`
			Reason           string `json:"reason"`
			SourceURL        string `json:"source_url"`
			Severity         string `json:"severity"`
		}
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return fmt.Sprintf(`{"error": "arguments JSON invalides: %v"}`, err)
		}
		el := a.ensureErrorLedger()
		switch strings.ToLower(strings.TrimSpace(args.Action)) {
		case "record":
			rec, err := el.Record(memory.ErrorLedgerEntry{
				ArticleTitle:     args.ArticleTitle,
				InvalidatedClaim: args.InvalidatedClaim,
				Correction:       args.Correction,
				Reason:           args.Reason,
				SourceURL:        args.SourceURL,
				Severity:         args.Severity,
				DetectedBy:       "pixel_chat_tool",
			})
			if err != nil {
				return fmt.Sprintf(`{"error": %q}`, err.Error())
			}
			b, _ := json.Marshal(map[string]any{"recorded": rec, "total_errors": el.Count()})
			return string(b)
		case "search":
			entries := el.Search(args.Query, args.Limit)
			b, _ := json.Marshal(map[string]any{"total_errors": el.Count(), "matches": entries})
			return truncateToolOutput(string(b))
		default:
			entries := el.ListRecent(args.Limit)
			b, _ := json.Marshal(map[string]any{"total_errors": el.Count(), "entries": entries})
			return truncateToolOutput(string(b))
		}

	case "ltm_bridge_finder":
		var args struct {
			Query string `json:"query"`
			Top   int    `json:"top"`
		}
		_ = json.Unmarshal([]byte(rawArgs), &args)
		if a.skillManager == nil {
			return `{"error": "SkillManager non initialisé"}`
		}
		q := strings.TrimSpace(args.Query)
		if q == "" {
			q = "serendipity"
		}
		if args.Top > 0 && args.Top <= 8 {
			q = fmt.Sprintf("%s --top %d", q, args.Top)
		}
		res, err := a.skillManager.ExecuteSkill(execCtx, "ltm_bridge_finder", q)
		if err != nil {
			return fmt.Sprintf(`{"error": %q}`, err.Error())
		}
		return truncateToolOutput(res)

	case "self_audit_feed":
		var args struct {
			Mode string `json:"mode"`
			Top  int    `json:"top"`
		}
		_ = json.Unmarshal([]byte(rawArgs), &args)
		if a.skillManager == nil {
			return `{"error": "SkillManager non initialisé"}`
		}
		mode := strings.TrimSpace(args.Mode)
		if mode == "" {
			mode = "delta"
		}
		if args.Top > 0 && args.Top <= 10 {
			mode = fmt.Sprintf("%s --top %d", mode, args.Top)
		}
		res, err := a.skillManager.ExecuteSkill(execCtx, "self_audit_feed", mode)
		if err != nil {
			return fmt.Sprintf(`{"error": %q}`, err.Error())
		}
		return truncateToolOutput(res)

	case "cyber_watch":
		var args struct {
			Mode  string `json:"mode"`
			Query string `json:"query"`
			Top   int    `json:"top"`
		}
		_ = json.Unmarshal([]byte(rawArgs), &args)
		if a.skillManager == nil {
			return `{"error": "SkillManager non initialisé"}`
		}
		mode := strings.ToLower(strings.TrimSpace(args.Mode))
		var q string
		if mode == "search" && strings.TrimSpace(args.Query) != "" {
			q = "search " + strings.TrimSpace(args.Query)
		} else if mode == "delta" || mode == "critical" || mode == "summary" {
			q = mode
		} else if strings.TrimSpace(args.Query) != "" {
			q = "search " + strings.TrimSpace(args.Query)
		} else {
			q = "summary"
		}
		if args.Top > 0 && args.Top <= 15 {
			q = fmt.Sprintf("%s --top %d", q, args.Top)
		} else {
			q += " --top 6"
		}
		res, err := a.skillManager.ExecuteSkill(execCtx, "cyber_watch", q)
		if err != nil {
			return fmt.Sprintf(`{"endpoint_status": "error", "error": %q}`, err.Error())
		}
		return truncateToolOutput(res)

	default:
		return fmt.Sprintf(`{"error": "outil inconnu: %s"}`, name)
	}
}

const synchronousToolsSystemRule = "\n\n--- OUTILS SYNCHRONES DISPONIBLES (FUNCTION CALLING) ---\n" +
	"Tu disposes d'outils réels exécutables immédiatement dans ce tour via tool_calls (academic_radar, web_search, delta_tracker, error_ledger, ltm_bridge_finder, self_audit_feed, cyber_watch).\n" +
	"RÈGLE STRICTE : Ne dis JAMAIS « je lance academic_radar » ou « je vais effectuer la recherche » sans déclencher réellement un tool_call. Si une donnée primaire, une vérification web, un delta arXiv, une veille cybersécurité ou ton registre d'erreurs est nécessaire, appelle l'outil maintenant puis restitue les données réelles reçues.\n" +
	"Si un outil renvoie endpoint_status=\"timeout\" ou \"error\", indique explicitement l'indisponibilité de la source sans jamais la confondre avec une absence de résultats."

// runInteractiveChatWithTools executes a synchronous function-calling loop when the active LLM provider
// implements llm.ToolsProvider. If tool calling is unsupported or fails on round 0, it falls back cleanly
// to standard streaming via GenerateStream.
func (a *SuperiorAgent) runInteractiveChatWithTools(
	ctx context.Context,
	input string,
	chatProfile llm.ExecutionProfile,
	messages []llm.Message,
	out chan<- string,
	errs chan<- error,
	signalReady func(),
) {
	chatCtx := llm.WithSlotID(llm.WithProfile(ctx, chatProfile), llm.SlotChat)

	tp, supportsTools := a.llmProvider.(llm.ToolsProvider)
	tools := a.BuildInteractiveChatTools()
	if !supportsTools || len(tools) == 0 {
		stream, streamErrs := a.llmProvider.GenerateStream(chatCtx, messages)
		streamWithFirstVisible(ctx, stream, streamErrs, out, errs, signalReady)
		return
	}

	// Copy messages and append the strict anti-declarative-intent instruction to the system prompt
	// consistently across all chat turns (including fast-path acknowledgments) so llama-server Slot 0
	// keeps the exact same system + tools prefix in KV-cache.
	workMsgs := make([]llm.Message, len(messages))
	copy(workMsgs, messages)
	if len(workMsgs) > 0 && workMsgs[0].Role == llm.RoleSystem {
		workMsgs[0].Content += synchronousToolsSystemRule
	} else {
		workMsgs = append([]llm.Message{{Role: llm.RoleSystem, Content: strings.TrimSpace(synchronousToolsSystemRule)}}, workMsgs...)
	}

	// Fast-path conversational turns & short acknowledgments (e.g. "Parfait !", "Merci", "Bonjour"):
	// keep the same tools schema in the request for KV-cache prefix reuse, but set tool_choice="none"
	// so no tool call is triggered. Falls back cleanly to GenerateStream if unsupported.
	if isConversationalFastPath(strings.ToLower(strings.TrimSpace(input))) || isShortAcknowledgment(input) {
		res, err := tp.GenerateWithTools(chatCtx, workMsgs, tools, "none", 1024)
		if err == nil && strings.TrimSpace(res.Content) != "" {
			signalReady()
			out <- strings.TrimSpace(res.Content)
			return
		}
		if err != nil {
			fmt.Printf("[ChatTools] Repli GenerateStream sur fast-path (tool_choice=none : %v)\n", err)
		}
		stream, streamErrs := a.llmProvider.GenerateStream(chatCtx, messages)
		streamWithFirstVisible(ctx, stream, streamErrs, out, errs, signalReady)
		return
	}

	for round := 1; round <= maxChatToolRounds; round++ {
		res, err := tp.GenerateWithTools(chatCtx, workMsgs, tools, "auto", 4096)
		if err != nil {
			fmt.Printf("[ChatTools] Erreur GenerateWithTools (tour %d) : %v -> repli vers GenerateStream.\n", round, err)
			stream, streamErrs := a.llmProvider.GenerateStream(chatCtx, workMsgs)
			streamWithFirstVisible(ctx, stream, streamErrs, out, errs, signalReady)
			return
		}

		if len(res.ToolCalls) == 0 {
			finalText := strings.TrimSpace(res.Content)
			if finalText == "" {
				// Repli streaming si contenu vide inattendu
				stream, streamErrs := a.llmProvider.GenerateStream(chatCtx, workMsgs)
				streamWithFirstVisible(ctx, stream, streamErrs, out, errs, signalReady)
				return
			}
			signalReady()
			out <- finalText
			return
		}

		fmt.Printf("[ChatTools] Tour %d/%d — %d tool_call(s) détecté(s), exécution synchrone...\n", round, maxChatToolRounds, len(res.ToolCalls))
		workMsgs = append(workMsgs, llm.Message{
			Role:      llm.RoleAssistant,
			Content:   res.Content,
			ToolCalls: res.ToolCalls,
		})

		for idx, tc := range res.ToolCalls {
			if strings.TrimSpace(tc.ID) == "" {
				tc.ID = fmt.Sprintf("call_%d_%d", round, idx)
				workMsgs[len(workMsgs)-1].ToolCalls[idx].ID = tc.ID
			}
			result := a.executeChatToolCall(ctx, tc)
			fmt.Printf("[ChatTools] -> %s terminé (%d caractères injectés dans le contexte)\n", tc.Function.Name, len(result))
			workMsgs = append(workMsgs, llm.Message{
				Role:       llm.RoleTool,
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Content:    result,
			})
		}
	}

	// Après maxChatToolRounds, forcer la synthèse finale en streaming sans nouveaux appels d'outils
	fmt.Printf("[ChatTools] Limite de %d tours d'outils atteinte -> synthèse finale en streaming.\n", maxChatToolRounds)
	stream, streamErrs := a.llmProvider.GenerateStream(chatCtx, workMsgs)
	streamWithFirstVisible(ctx, stream, streamErrs, out, errs, signalReady)
}

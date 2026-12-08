package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marce555/pixel/internal/llm"
	"github.com/marce555/pixel/internal/memory"
	"github.com/marce555/pixel/internal/scheduler"
	"github.com/marce555/pixel/internal/skills"
)

// FactSearcher is the set of web tools the fact-checker uses to gather its OWN evidence.
// *WebAgent satisfies it.
type FactSearcher interface {
	SearchWeb(query string) (string, error)
	SearchWikipedia(query string) (string, error)
	ReadURLContent(targetURL string) (string, error)
}

// FactCheckerAgent is an independent verification cycle for Pixel's articles.
//
// Independence guarantees:
//   - it prefers a different model than the writer (cloud model, while Pixel writes locally);
//   - it only receives the final article, never Pixel's research context or reasoning;
//   - it only trusts evidence it retrieves itself from the web.
//
// Cycle: 1) claim extraction → 2) investigation (web) → 3) verdict per claim → 4) targeted corrections.
type FactCheckerAgent struct {
	provider     llm.Provider // writer's provider (adaptive), used to resolve the cloud model and as fallback
	searcher     FactSearcher
	skillManager *skills.SkillManager
	errorLedger  *memory.ErrorLedger
	maxClaims    int
	maxRefs      int
	rejectRatio  float64
	forceLocal   bool

	// overridable for tests
	primaryOverride llm.Provider
	labelOverride   string
	concurrency     int
}

// SetSkillManager attaches SkillManager so FactCheckerAgent can cross-check scientific claims via academic_radar.
func (f *FactCheckerAgent) SetSkillManager(sm *skills.SkillManager) {
	f.skillManager = sm
}

// SetErrorLedger attaches the persistent ErrorLedger to record invalidated/corrected claims automatically.
func (f *FactCheckerAgent) SetErrorLedger(el *memory.ErrorLedger) {
	f.errorLedger = el
}

// NewFactCheckerAgent builds the fact-checker. Configuration (env):
//   - PIXEL_FACTCHECK_MODEL=cloud|local (default cloud, for independence from the local writer model)
//   - PIXEL_FACTCHECK_CLOUD_MODEL (default gemini-3.6-flash)
//   - PIXEL_FACTCHECK_REJECT_RATIO (default 0.20): share of false claims above which the article is rejected
//   - PIXEL_FACTCHECK_MAX_CLAIMS (default 25)
func NewFactCheckerAgent(provider llm.Provider, searcher FactSearcher) *FactCheckerAgent {
	f := &FactCheckerAgent{
		provider:    provider,
		searcher:    searcher,
		maxClaims:   10,
		maxRefs:     8,
		rejectRatio: 0.20,
		concurrency: 1,
		forceLocal:  strings.EqualFold(strings.TrimSpace(os.Getenv("PIXEL_FACTCHECK_MODEL")), "local"),
	}
	if v, err := strconv.ParseFloat(os.Getenv("PIXEL_FACTCHECK_REJECT_RATIO"), 64); err == nil && v > 0 && v <= 1 {
		f.rejectRatio = v
	}
	if v, err := strconv.Atoi(os.Getenv("PIXEL_FACTCHECK_MAX_CLAIMS")); err == nil && v > 0 {
		f.maxClaims = v
	}
	return f
}

// ---------- model selection ----------

type fcModel struct {
	primary           llm.Provider
	secondaryCloud    llm.Provider
	secondaryLabel    string
	fallback          llm.Provider
	label             string
	mu                sync.Mutex
	primaryDegraded   bool
	secondaryDegraded bool
	degraded          bool
}

func (f *FactCheckerAgent) resolveModel() *fcModel {
	if f.primaryOverride != nil {
		label := f.labelOverride
		if label == "" {
			label = "modèle de test"
		}
		return &fcModel{primary: f.primaryOverride, label: label}
	}
	m := &fcModel{primary: f.provider, label: "modèle local de Pixel (indépendance réduite)"}
	if f.forceLocal {
		return m
	}

	var apiKey string
	var baseURL string
	var modelName string

	type cloudGetter interface{ GetCloudProvider() llm.Provider }
	if g, ok := f.provider.(cloudGetter); ok {
		if cp, ok := g.GetCloudProvider().(*llm.OpenAICompatibleProvider); ok && cp != nil {
			apiKey = cp.APIKey
			baseURL = cp.BaseURL
			modelName = cp.ChatModel
		}
	}

	isOneMin := strings.Contains(strings.ToLower(baseURL), "1min.ai")
	if apiKey == "" && isOneMin {
		if k := strings.TrimSpace(os.Getenv("ONEMIN_API_KEY")); k != "" {
			apiKey = k
		} else if k := strings.TrimSpace(os.Getenv("KEY_1MIN")); k != "" {
			apiKey = k
		} else if data, err := os.ReadFile(".key_1min.txt"); err == nil {
			apiKey = strings.TrimSpace(string(data))
		}
	}

	if apiKey == "" {
		// Priorité à 1min.AI si configuré par variable d'environnement ou fichier de clé
		if k := strings.TrimSpace(os.Getenv("ONEMIN_API_KEY")); k != "" {
			apiKey = k
			baseURL = "https://api.1min.ai/openai/v1"
			isOneMin = true
		} else if k := strings.TrimSpace(os.Getenv("KEY_1MIN")); k != "" {
			apiKey = k
			baseURL = "https://api.1min.ai/openai/v1"
			isOneMin = true
		} else if data, err := os.ReadFile(".key_1min.txt"); err == nil && strings.TrimSpace(string(data)) != "" {
			apiKey = strings.TrimSpace(string(data))
			baseURL = "https://api.1min.ai/openai/v1"
			isOneMin = true
		} else if k := os.Getenv("GEMINI_API_KEY"); k != "" {
			apiKey = k
		} else if data, err := os.ReadFile(".key_Gemini.txt"); err == nil {
			apiKey = strings.TrimSpace(string(data))
		}
	}
	if baseURL == "" {
		if isOneMin {
			baseURL = "https://api.1min.ai/openai/v1"
		} else {
			baseURL = "https://generativelanguage.googleapis.com/v1beta/openai"
		}
	}
	if envModel := strings.TrimSpace(os.Getenv("PIXEL_FACTCHECK_CLOUD_MODEL")); envModel != "" {
		modelName = envModel
	} else if isOneMin {
		if modelName == "" || strings.HasPrefix(modelName, "qwen3.5:") {
			modelName = "gpt-4.1-mini"
		}
	} else if modelName == "" || modelName == "gemini-2.5-flash" || modelName == "gemini-1.5-flash" || modelName == "gemini-3.6-flash" || modelName == "gemini-3.7-flash" || modelName == "gemini-3.8-flash" {
		modelName = "gemini-3.5-flash"
	}

	if apiKey != "" {
		own := llm.NewOpenAICompatibleProvider(baseURL, apiKey, modelName, "")
		own.SetTemperature(0.1)
		m.primary = own
		if isOneMin {
			secModel := "gpt-4o-mini"
			if modelName == "gpt-4o-mini" {
				secModel = "claude-3-5-haiku-20241022"
			}
			sec := llm.NewOpenAICompatibleProvider(baseURL, apiKey, secModel, "")
			sec.SetTemperature(0.1)
			m.secondaryCloud = sec
			m.secondaryLabel = secModel + " (1min.AI)"
			m.label = modelName + " (1min.AI)"
		} else {
			if modelName != "gemini-3.5-flash-lite" {
				sec := llm.NewOpenAICompatibleProvider(baseURL, apiKey, "gemini-3.5-flash-lite", "")
				sec.SetTemperature(0.1)
				m.secondaryCloud = sec
				m.secondaryLabel = "gemini-3.5-flash-lite"
			}
			m.label = modelName
		}
		m.fallback = f.provider
	}

	// Si aucun modèle cloud n'est disponible (ou si mode local), tenter d'abord un second modèle local
	// distinct (ex: Qwen3.5-9B sur :52625 quand le rédacteur est Qwen4-35B-A3B sur :52627) afin de briser
	// la circularité des poids.
	if altProv, altLabel := f.resolveDistinctLocalReviewer(); altProv != nil {
		if apiKey == "" || f.forceLocal {
			m.primary = altProv
			m.label = altLabel
			m.fallback = f.provider
		} else {
			// Utiliser le modèle local distinct comme repli prioritaire avant le modèle rédacteur
			m.fallback = altProv
		}
	}
	return m
}

func isLocalEndpointReachable(baseURL string) bool {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		return false
	}
	client := &http.Client{Timeout: 450 * time.Millisecond}
	resp, err := client.Get(u + "/models")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 500
}

func (f *FactCheckerAgent) resolveDistinctLocalReviewer() (llm.Provider, string) {
	altURL := strings.TrimSpace(os.Getenv("PIXEL_FACTCHECK_ALT_LOCAL_URL"))
	altModel := strings.TrimSpace(os.Getenv("PIXEL_FACTCHECK_ALT_LOCAL_MODEL"))

	// Auto-détection d'un second serveur local distinct si non explicitement configuré
	if altURL == "" && altModel == "" {
		writerURL := strings.TrimSpace(os.Getenv("PIXEL_QWEN4_URL"))
		if writerURL == "" {
			writerURL = "http://127.0.0.1:52627/v1"
		}
		candidateURL := strings.TrimSpace(os.Getenv("PIXEL_QWEN35_URL"))
		if candidateURL == "" {
			candidateURL = "http://127.0.0.1:52625/v1"
		}
		candidateModel := strings.TrimSpace(os.Getenv("PIXEL_QWEN35_MODEL"))
		if candidateModel == "" {
			candidateModel = "qwen3.5:9b"
		}
		if candidateURL != writerURL && isLocalEndpointReachable(candidateURL) {
			altURL = candidateURL
			altModel = candidateModel
		}
	} else if altURL != "" && !isLocalEndpointReachable(altURL) {
		fmt.Printf("[FactChecker] Modèle local alternatif configuré (%s) injoignable.\n", altURL)
		return nil, ""
	}

	if altURL == "" || altModel == "" {
		return nil, ""
	}
	p := llm.NewOpenAICompatibleProvider(altURL, "local", altModel, "")
	p.SetTemperature(0.1)
	label := fmt.Sprintf("%s (modèle local indépendant)", altModel)
	fmt.Printf("[FactChecker] Rupture de circularité : modèle local distinct sélectionné (%s @ %s).\n", altModel, altURL)
	return p, label
}

func (m *fcModel) generate(ctx context.Context, system, user string, maxTokens int) (string, error) {
	return m.generateWithProfile(ctx, llm.ProfileAnalytical, system, user, maxTokens)
}

func (m *fcModel) generateWithProfile(ctx context.Context, profile llm.ExecutionProfile, system, user string, maxTokens int) (string, error) {
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: system},
		{Role: llm.RoleUser, Content: user},
	}
	m.mu.Lock()
	primaryDegraded := m.primaryDegraded
	secondaryDegraded := m.secondaryDegraded
	useFallback := m.degraded && m.fallback != nil
	m.mu.Unlock()

	profileCtx := llm.WithProfile(ctx, profile)
	if !useFallback {
		var lastErr error
		if !primaryDegraded {
			for attempt := 0; attempt < 2; attempt++ {
				if profileCtx.Err() != nil {
					return "", profileCtx.Err()
				}
				res, err := llm.GenerateWithTokens(profileCtx, m.primary, msgs, maxTokens)
				if err == nil {
					return res, nil
				}
				lastErr = err
				errStr := strings.ToLower(err.Error())
				// Si quota épuisé (429 exceeded your current quota / limit: 0) ou 404, basculer immédiatement sans bloquer
				if strings.Contains(errStr, "exceeded your current quota") || strings.Contains(errStr, "limit: 0") || strings.Contains(errStr, "404") {
					break
				}
				if strings.Contains(errStr, "503") || strings.Contains(errStr, "429") || strings.Contains(errStr, "high demand") || strings.Contains(errStr, "rate limit") || strings.Contains(errStr, "timeout") {
					time.Sleep(time.Duration(1+attempt) * time.Second)
					continue
				}
				break
			}
			m.mu.Lock()
			m.primaryDegraded = true
			m.mu.Unlock()
		}

		// Essayer le second modèle cloud indépendant (gemini-3.5-flash-lite) avant le repli local
		if m.secondaryCloud != nil && !secondaryDegraded {
			for attempt := 0; attempt < 2; attempt++ {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				res, err := llm.GenerateWithTokens(ctx, m.secondaryCloud, msgs, maxTokens)
				if err == nil {
					return res, nil
				}
				lastErr = err
				errStr := strings.ToLower(err.Error())
				if strings.Contains(errStr, "exceeded your current quota") || strings.Contains(errStr, "limit: 0") || strings.Contains(errStr, "404") {
					break
				}
				if strings.Contains(errStr, "503") || strings.Contains(errStr, "429") || strings.Contains(errStr, "high demand") || strings.Contains(errStr, "rate limit") || strings.Contains(errStr, "timeout") {
					time.Sleep(time.Duration(1+attempt) * time.Second)
					continue
				}
				break
			}
			m.mu.Lock()
			m.secondaryDegraded = true
			m.mu.Unlock()
		}

		if m.fallback == nil {
			return "", lastErr
		}
		m.mu.Lock()
		m.degraded = true
		m.mu.Unlock()
		fmt.Printf("[FactChecker] Modèle distant %s indisponible (%v), repli transparent sur le modèle local pour poursuivre la validation.\n", m.label, lastErr)
	}
	return llm.GenerateWithTokens(profileCtx, m.fallback, msgs, maxTokens)
}

func (m *fcModel) isDegraded() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.degraded
}

func (m *fcModel) effectiveLabel() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.degraded {
		return m.label + " → repli local"
	}
	if m.primaryDegraded && m.secondaryLabel != "" {
		return m.secondaryLabel
	}
	return m.label
}

// ---------- prompts ----------

const factCheckerSystem = `Tu es un vérificateur de faits (fact-checker) professionnel, indépendant et sceptique.
Tu n'as PAS écrit l'article que tu audites et tu ne fais pas confiance à son auteur : la charge de la preuve repose sur l'article.
Tu juges uniquement sur la base de preuves concrètes. Tu réponds STRICTEMENT dans le format JSON demandé, sans aucun texte autour.`

const claimExtractionPrompt = `Voici un article à auditer.
TITRE : "%s"

TEXTE (balises HTML retirées) :
"""
%s
"""

Extrais au maximum %d AFFIRMATIONS FACTUELLES VÉRIFIABLES (les plus déterminantes pour la véracité et la rigueur scientifique de l'article) :
- causalités physiques, climatiques ou géophysiques majeures (mécanismes d'impact, dynamique des systèmes) ;
- terminologie spécialisée et vocabulaire disciplinaire exact (attention aux calques de l'anglais et aux néologismes hybrides erronés, ex. « niveau neutique » au lieu de « niveau neutre ») ;
- chiffres, statistiques, dates, unités, ordres de grandeur ;
- noms propres : organismes, projets, produits, études, titres exacts d'ouvrages (éditions françaises et anglaises), numéros de revues, albums et techniques de production musicale ;
- attributions (« X a démontré / publié Y en telle année ») et citations.
Ignore : opinions subjectives, transitions rhétoriques pures, et la section tableau de sources (traitée à part).

Pour chaque affirmation, sois TRÈS CONCIS :
- "claim" : l'affirmation précise (1 à 2 phrases max) ;
- "excerpt" : court extrait (8 à 20 mots) copié fidèlement du texte ;
- "kind" : "chiffre" | "date" | "nom" | "attribution" | "technique" | "scientifique" ;
- "query" : 2 à 4 mots-clés de recherche web essentiels ;
- "central" : true si l'affirmation porte la thèse principale, sinon false.

Réponds UNIQUEMENT avec un tableau JSON valide et concis :
[{"claim":"...","excerpt":"...","kind":"...","query":"...","central":false}]`

const claimVerdictPrompt = `AFFIRMATION À VÉRIFIER (tirée d'un article) :
"%s"
Contexte dans l'article : "%s"

PREUVES QUE TU AS COLLECTÉES TOI-MÊME SUR LE WEB :
"""
%s
"""

Rends un verdict parmi :
- "confirmé" : les preuves soutiennent l'affirmation telle qu'écrite. Pour les chiffres, statistiques, dates, noms propres, entreprises, théories et attributions de découvertes, des preuves documentaires écrites sont STRICTEMENT OBLIGATOIRES (un simple « fait notoire » sans preuve web ne suffit pas) ;
- "imprécis" : globalement juste mais un détail est inexact, exagéré, mal attribué, daté (ex. mauvaise année d'édition d'un livre, titre d'édition anglaise inventé, mauvais nom/numéro de revue, anachronisme sur un album ou une technique d'enregistrement), trompeur, ou utilise une terminologie impropre (calque de l'anglais comme « broutage de sel » pour « rejet de saumure », mot forgé comme « mergelé » pour « banquise » ou « neutique » pour « neutre », confusion entre plongée convective et remontée d'eau / upwelling, ou traduction approximative d'université comme « Université du Japon à Kyoto » au lieu de « Université de Kyoto ») ;
- "faux" : les preuves contredisent l'affirmation, OU affirmation physique/scientifique extraordinaire sans aucun fondement dans la littérature scientifique (hallucination de l'IA, ex: déplacement du pôle Nord géographique par arrêt océanique, dérive des plaques tectoniques induite par la circulation thermohaline), OU contradiction biologique majeure (ex: affirmer que le base editing ou le prime editing nécessitent des cassures double-brin / DSB, alors qu'ils utilisent une nCas9/dCas9 précisément pour NE PAS induire de DSB), OU entité d'entreprise fictive / chimérique (ex: « ExaCell Therapeutics » est une hallucination issue du médicament « exa-cel » / Casgevy dont les véritables promoteurs sont Vertex Pharmaceuticals et CRISPR Therapeutics) ;
- "non vérifiable" : affirmation d'ordre anecdotique où les preuves sont muettes. Si l'affirmation prétend décrire un fait scientifique, une entreprise, des chiffres ou une causalité technique sans aucune preuve tangible, exige son retrait impératif en fournissant une correction de suppression "[SUPPRIMER]" ou une formulation neutre sans chiffre invérifié.

Si le verdict est "imprécis" ou "faux", OU s'il est "non vérifiable" portant sur une causalité scientifique, une entité biotech, un chiffre ou une attribution technique :
rédige dans "correction" une formulation de remplacement en français, rigoureuse et sobre, qui :
- rectifie selon le consensus scientifique établi et les promoteurs réels (ex: remplacer « ExaCell Therapeutics » par « Vertex Pharmaceuticals et CRISPR Therapeutics (pour la thérapie Casgevy / exa-cel) », rectifier « Université du Japon à Kyoto » en « Université de Kyoto », rétablir que le base/prime editing n'induit AUCUNE cassure double-brin) ;
- OU, si l'affirmation est invérifiable ou une hallucination pseudo-scientifique (ex: mouvement des pôles ou des plaques tectoniques induit par les courants océaniques), demande expressément la SUPPRESSION du passage en indiquant "[SUPPRIMER]" ou en reformulant sobrement sur les seuls impacts documentés ;
- utilise le vocabulaire scientifique français exact (ex: « rejet de saumure », « banquise », « remontée d'eau / upwelling ») ;
- n'introduit AUCUN fait nouveau qui ne figure pas dans les preuves.
Sinon laisse "correction" vide.

Réponds UNIQUEMENT avec ce JSON :
{"verdict":"...","evidence":"citation ou résumé court de la preuve décisive (1-2 phrases)","source_url":"URL de la preuve ou vide","correction":"..."}`

const referenceVerdictPrompt = `Un article cite la référence documentaire suivante dans son tableau de sources :
"%s"

RÉSULTATS DE RECHERCHE QUE TU AS COLLECTÉS :
"""
%s
"""

Cette référence existe-t-elle réellement et correspond-elle à la description donnée ?
- "confirmé" : elle existe et la description est fidèle ;
- "imprécis" : elle existe mais la description/le type/l'auteur est inexact ;
- "faux" : elle n'existe pas ou ne correspond manifestement pas (référence inventée ou placeholder IT/RFC inapproprié) ;
- "non vérifiable" : les résultats ne permettent pas de conclure.

Réponds UNIQUEMENT avec ce JSON :
{"verdict":"...","evidence":"justification courte","source_url":"URL officielle trouvée ou vide"}`

const blockCorrectionPrompt = `Voici un bloc HTML extrait d'un article :
%s

Une vérification factuelle a établi que l'affirmation suivante est %s :
"%s"
Formulation corrigée validée par les sources :
"%s"

Réécris CE BLOC UNIQUEMENT en intégrant la correction :
- si la correction contient "[SUPPRIMER]" ou demande d'éliminer une affirmation hallucinée sans fondement, supprime la phrase ou l'allégation fautive tout en préservant la fluidité grammaticale du reste du bloc (si tout le paragraphe était halluciné, réponds simplement avec une balise vide ou une synthèse sobre des impacts réels) ;
- conserve exactement la même balise englobante, la structure HTML, le style et le reste du texte ;
- ne modifie que ce qui est nécessaire pour rendre le passage exact et scientifiquement rigoureux ;
- n'ajoute AUCUN fait nouveau.
Réponds UNIQUEMENT avec le bloc HTML corrigé, sans commentaire ni bloc de code Markdown.`

// ---------- data ----------

type extractedClaim struct {
	Claim   string `json:"claim"`
	Excerpt string `json:"excerpt"`
	Kind    string `json:"kind"`
	Query   string `json:"query"`
	Central bool   `json:"central"`
}

type verdictJSON struct {
	Verdict    string `json:"verdict"`
	Evidence   string `json:"evidence"`
	SourceURL  string `json:"source_url"`
	Correction string `json:"correction"`
}

type referenceRow struct {
	rowHTML string
	text    string
}

// ---------- main cycle ----------

// Check runs the full independent verification cycle and returns the report and the corrected HTML.
// Implements scheduler.ArticleFactChecker.
func (f *FactCheckerAgent) Check(ctx context.Context, title, content string, logf func(string)) (*scheduler.FactCheckReport, string, error) {
	if logf == nil {
		logf = func(string) {}
	}
	if strings.TrimSpace(content) == "" {
		return nil, content, fmt.Errorf("article vide")
	}
	if f.provider == nil && f.primaryOverride == nil {
		return nil, content, fmt.Errorf("aucun modèle disponible pour la vérification")
	}

	model := f.resolveModel()
	report := &scheduler.FactCheckReport{Model: model.label, CheckedAt: time.Now()}
	logf(fmt.Sprintf("🔎 Vérificateur indépendant démarré (modèle : %s).", model.label))

	ctx, cancel := context.WithTimeout(ctx, 25*time.Minute)
	defer cancel()

	// 1. Extraction
	plain := htmlToPlainText(content)
	claims, err := f.extractClaims(ctx, model, title, plain)
	if err != nil {
		report.Verdict = scheduler.FactCheckSkipped
		report.Summary = fmt.Sprintf("Extraction des affirmations impossible : %v", err)
		report.Warnings = append(report.Warnings, report.Summary)
		return report, content, nil
	}
	refs := extractReferenceRows(content)
	if len(refs) > f.maxRefs {
		refs = refs[:f.maxRefs]
	}
	logf(fmt.Sprintf("Étape 1/4 : %d affirmation(s) et %d référence(s) à vérifier.", len(claims), len(refs)))

	// 2 & 3. Investigation + verdicts (in parallel, bounded)
	verdicts := make([]scheduler.ClaimVerdict, len(claims)+len(refs))
	centralFlags := make([]bool, len(claims))
	var visitedMu sync.Mutex
	visited := map[string]bool{}
	addVisited := func(u string) {
		if u == "" {
			return
		}
		visitedMu.Lock()
		visited[u] = true
		visitedMu.Unlock()
	}

	conc := f.concurrency
	if conc <= 0 {
		conc = 3
		if model.fallback == nil { // local-only model: avoid saturating the NPU
			conc = 1
		}
	}
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	var doneMu sync.Mutex
	done := 0
	total := len(verdicts)
	progress := func(label string) {
		doneMu.Lock()
		done++
		n := done
		doneMu.Unlock()
		logf(fmt.Sprintf("Étape 2-3/4 : vérification %d/%d – %s", n, total, label))
	}

	for i, c := range claims {
		centralFlags[i] = c.Central
		wg.Add(1)
		go func(i int, c extractedClaim) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			v := f.verifyClaim(ctx, model, c, addVisited)
			verdicts[i] = v
			progress(fmt.Sprintf("[%s] %s", v.Verdict, fcTruncate(c.Claim, 80)))
		}(i, c)
	}
	for j, r := range refs {
		wg.Add(1)
		go func(idx int, r referenceRow) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			v := f.verifyReference(ctx, model, r, addVisited)
			verdicts[idx] = v
			progress(fmt.Sprintf("[%s] référence : %s", v.Verdict, fcTruncate(r.text, 70)))
		}(len(claims)+j, r)
	}
	wg.Wait()

	if ctx.Err() != nil {
		report.Warnings = append(report.Warnings, "Délai de vérification dépassé : certaines affirmations n'ont pas pu être contrôlées.")
	}

	// 4. Corrections
	corrected := content
	centralUncorrected := false
	for i := range verdicts {
		v := &verdicts[i]
		if v.IsReference {
			if v.Verdict == scheduler.ClaimFalse {
				row := refs[i-len(claims)].rowHTML
				if strings.Contains(corrected, row) {
					corrected = strings.Replace(corrected, row, "", 1)
					v.Applied = true
					report.RemovedRefs++
				}
			}
			continue
		}
		if strings.TrimSpace(v.Correction) == "" || v.Verdict == scheduler.ClaimConfirmed {
			if v.Verdict == scheduler.ClaimFalse && centralFlags[i] {
				centralUncorrected = true
			}
			continue
		}
		newContent, ok := f.applyCorrection(ctx, model, corrected, *v)
		if ok {
			corrected = newContent
			v.Applied = true
			report.Corrections++
		} else {
			report.Warnings = append(report.Warnings, fmt.Sprintf("Correction non appliquée (passage introuvable) : « %s »", fcTruncate(v.Claim, 90)))
			if v.Verdict == scheduler.ClaimFalse && centralFlags[i] {
				centralUncorrected = true
			}
		}
	}
	corrected = removeEmptyTables(corrected)
	corrected = SanitizeDeepContent(corrected, title)
	logf(fmt.Sprintf("Étape 4/4 : %d correction(s) appliquée(s), %d référence(s) retirée(s).", report.Corrections, report.RemovedRefs))

	// Report
	report.Claims = verdicts
	nonRef := 0
	unappliedFalseCount := 0
	for i, v := range verdicts {
		switch v.Verdict {
		case scheduler.ClaimConfirmed:
			report.Confirmed++
		case scheduler.ClaimImprecise:
			report.Imprecise++
		case scheduler.ClaimFalse:
			report.False++
			if !v.IsReference && !v.Applied {
				unappliedFalseCount++
			}
		default:
			report.Unverifiable++
		}
		if !v.IsReference {
			nonRef++
		}
		_ = i
	}
	for u := range visited {
		report.SourcesVisited = append(report.SourcesVisited, u)
	}

	falseClaims := 0
	for _, v := range verdicts {
		if !v.IsReference && v.Verdict == scheduler.ClaimFalse {
			falseClaims++
		}
	}
	ratio := 0.0
	if nonRef > 0 {
		ratio = float64(falseClaims) / float64(nonRef)
	}

	switch {
	case len(verdicts) == 0:
		report.Verdict = scheduler.FactCheckSkipped
		report.Summary = "Aucune affirmation vérifiable n'a pu être extraite."
	case (falseClaims > 0 && ratio >= f.rejectRatio) || centralUncorrected:
		report.Verdict = scheduler.FactCheckRejected
		if centralUncorrected {
			report.Summary = "La thèse centrale de l'article est contredite par les sources et n'a pas pu être corrigée."
		} else {
			report.Summary = fmt.Sprintf("%d affirmation(s) fausse(s) sur %d (%.0f%% ≥ seuil %.0f%%) : l'article est trop inexact pour être publié.", falseClaims, nonRef, ratio*100, f.rejectRatio*100)
		}
	case report.WasAdjusted():
		report.Verdict = scheduler.FactCheckCorrected
		report.Summary = fmt.Sprintf("%d correction(s) et %d référence(s) retirée(s) sur %d élément(s) vérifié(s).", report.Corrections, report.RemovedRefs, len(verdicts))
	default:
		report.Verdict = scheduler.FactCheckValidated
		report.Summary = fmt.Sprintf("%d élément(s) vérifié(s), aucun ajustement nécessaire.", len(verdicts))
	}
	report.Model = model.effectiveLabel()
	if strings.Contains(report.Model, "repli local") || (model.fallback == nil && f.primaryOverride == nil) {
		report.Warnings = append(report.Warnings, "Vérification effectuée avec le modèle local de Pixel suite au quota/indisponibilité du LLM externe.")
	}
	logf(fmt.Sprintf("🔎 Verdict du vérificateur : %s – %s", report.Verdict, report.Summary))

	// Consignation automatique des affirmations invalidées ou imprécises dans error_ledger
	if f.errorLedger != nil {
		for _, v := range verdicts {
			if v.Verdict == scheduler.ClaimFalse || v.Verdict == scheduler.ClaimImprecise {
				sev := "imprecise"
				if v.Verdict == scheduler.ClaimFalse {
					sev = "false"
				}
				status := "open"
				if v.Applied {
					status = "corrected"
				}
				_, _ = f.errorLedger.Record(memory.ErrorLedgerEntry{
					ArticleTitle:     title,
					InvalidatedClaim: v.Claim,
					Correction:       v.Correction,
					Reason:           v.Evidence,
					SourceURL:        v.SourceURL,
					DetectedBy:       "FactCheckerAgent (" + report.Model + ")",
					Severity:         sev,
					Status:           status,
				})
			}
		}
	}

	return report, corrected, nil
}

// ---------- step 1 ----------

func (f *FactCheckerAgent) extractClaims(ctx context.Context, model *fcModel, title, plain string) ([]extractedClaim, error) {
	text := plain
	if len([]rune(text)) > 24000 {
		text = string([]rune(text)[:24000])
	}
	res, err := model.generate(ctx, factCheckerSystem, fmt.Sprintf(claimExtractionPrompt, title, text, f.maxClaims), 8192)
	if err != nil {
		return nil, err
	}
	var claims []extractedClaim
	if err := json.Unmarshal([]byte(fcExtractJSON(res, '[', ']')), &claims); err != nil {
		// Seconde tentative avec extrait réduit si la sortie JSON a été tronquée ou mal formée
		shortText := text
		if len([]rune(shortText)) > 12000 {
			shortText = string([]rune(shortText)[:12000])
		}
		resRetry, errRetry := model.generate(ctx, factCheckerSystem, fmt.Sprintf(claimExtractionPrompt, title, shortText, f.maxClaims), 6144)
		if errRetry != nil {
			return nil, fmt.Errorf("réponse JSON invalide : %w", err)
		}
		if err2 := json.Unmarshal([]byte(fcExtractJSON(resRetry, '[', ']')), &claims); err2 != nil {
			return nil, fmt.Errorf("réponse JSON invalide : %w", err2)
		}
	}
	var out []extractedClaim
	for _, c := range claims {
		if strings.TrimSpace(c.Claim) == "" {
			continue
		}
		if c.Query == "" {
			c.Query = c.Claim
		}
		out = append(out, c)
		if len(out) >= f.maxClaims {
			break
		}
	}
	return out, nil
}

// ---------- step 2-3 ----------

func (f *FactCheckerAgent) gatherEvidence(query string, wiki bool, addVisited func(string)) (string, string) {
	if f.searcher == nil {
		return "", ""
	}
	var b strings.Builder
	var firstURL string
	if res, err := f.searcher.SearchWeb(query); err == nil && strings.TrimSpace(res) != "" {
		b.WriteString("[RECHERCHE WEB]\n" + fcTruncate(res, 3000) + "\n")
		urls := extractResultURLs(res)
		read := 0
		for _, u := range urls {
			if read >= 1 {
				break
			}
			page, err := f.searcher.ReadURLContent(u)
			if err != nil || len(strings.TrimSpace(page)) < 200 {
				continue
			}
			addVisited(u)
			if firstURL == "" {
				firstURL = u
			}
			b.WriteString(fmt.Sprintf("\n[CONTENU DE %s]\n%s\n", u, fcTruncate(page, 5000)))
			read++
		}
	}
	if wiki {
		if res, err := f.searcher.SearchWikipedia(query); err == nil && strings.TrimSpace(res) != "" {
			b.WriteString("\n[WIKIPÉDIA]\n" + fcTruncate(res, 2500) + "\n")
			addVisited("https://fr.wikipedia.org/ (" + query + ")")
		}
	}
	// Recoupement primaire académique (OpenAlex / arXiv / PubMed / CrossRef) si le skill est disponible
	if f.skillManager != nil && f.skillManager.IsResearchCapable("academic_radar") {
		acadCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		acadRes, err := f.skillManager.ExecuteSkill(acadCtx, "academic_radar", query+" --top 3")
		cancel()
		if err == nil && strings.TrimSpace(acadRes) != "" &&
			!strings.HasPrefix(strings.TrimSpace(acadRes), "Aucune étude") &&
			!strings.HasPrefix(strings.TrimSpace(acadRes), "Erreur") {
			b.WriteString("\n[SOURCES ACADÉMIQUES PRIMAIRES (academic_radar)]\n" + fcTruncate(acadRes, 3000) + "\n")
			addVisited("academic_radar://" + query)
			if firstURL == "" {
				firstURL = firstHTTPURL(acadRes)
			}
		}
	}
	return b.String(), firstURL
}

func (f *FactCheckerAgent) verifyClaim(ctx context.Context, model *fcModel, c extractedClaim, addVisited func(string)) scheduler.ClaimVerdict {
	v := scheduler.ClaimVerdict{Claim: c.Claim, Excerpt: c.Excerpt, Kind: c.Kind, Verdict: scheduler.ClaimUnverifiable}
	if ctx.Err() != nil {
		v.Evidence = "Non vérifiée (délai dépassé)."
		return v
	}
	evidence, firstURL := f.gatherEvidence(c.Query, true, addVisited)
	hasExternalEvidence := strings.TrimSpace(evidence) != ""
	if !hasExternalEvidence {
		// Garde-fou anti-circularité : sans aucune source primaire externe, il est interdit
		// de valider une affirmation uniquement sur les poids paramétriques du LLM.
		fmt.Printf("[FactChecker] Aucune source primaire externe pour %q -> validation bloquée (non vérifiable).\n", fcTruncate(c.Claim, 80))
		v.Verdict = scheduler.ClaimUnverifiable
		v.Evidence = "Recoupement externe impossible (aucune source primaire web/académique récupérée) : validation paramétrique refusée."
		return v
	}
	prompt := fmt.Sprintf(claimVerdictPrompt, c.Claim, c.Excerpt, evidence)
	res, err := model.generateWithProfile(ctx, llm.ProfileBalanced, factCheckerSystem, prompt, 3072)
	if err != nil {
		v.Evidence = fmt.Sprintf("Erreur du modèle : %v", err)
		return v
	}
	var vj verdictJSON
	if errUnmarshal := json.Unmarshal([]byte(fcExtractJSON(res, '{', '}')), &vj); errUnmarshal != nil {
		// Retry once with reasoning disabled so thinking tokens can never starve or break JSON output.
		retryRes, retryErr := model.generateWithProfile(ctx, llm.ProfileRealtime, factCheckerSystem, prompt, llm.DefaultVerdictMaxTokens)
		if retryErr != nil || json.Unmarshal([]byte(fcExtractJSON(retryRes, '{', '}')), &vj) != nil {
			v.Evidence = "Réponse du vérificateur illisible."
			return v
		}
	}
	v.Verdict = normalizeVerdict(vj.Verdict)
	v.Evidence = strings.TrimSpace(vj.Evidence)
	v.SourceURL = strings.TrimSpace(vj.SourceURL)
	if v.SourceURL == "" && v.Verdict != scheduler.ClaimUnverifiable {
		v.SourceURL = firstURL
	}
	if v.Verdict != scheduler.ClaimConfirmed {
		v.Correction = strings.TrimSpace(vj.Correction)
	}
	return v
}

func (f *FactCheckerAgent) verifyReference(ctx context.Context, model *fcModel, r referenceRow, addVisited func(string)) scheduler.ClaimVerdict {
	v := scheduler.ClaimVerdict{Claim: r.text, Kind: "référence", Verdict: scheduler.ClaimUnverifiable, IsReference: true}
	if ctx.Err() != nil || f.searcher == nil {
		return v
	}
	// Explicit URL in the row: check it actually resolves.
	if u := firstHTTPURL(r.rowHTML + " " + r.text); u != "" {
		if page, err := f.searcher.ReadURLContent(u); err == nil && len(strings.TrimSpace(page)) > 100 {
			addVisited(u)
		}
	}
	query := fcTruncate(r.text, 160)
	res, err := f.searcher.SearchWeb(query)
	if err != nil || strings.TrimSpace(res) == "" {
		// No search results: never remove a reference on the basis of a failed search.
		v.Evidence = "Recherche indisponible : référence conservée."
		return v
	}
	prompt := fmt.Sprintf(referenceVerdictPrompt, r.text, fcTruncate(res, 3500))
	out, err := model.generateWithProfile(ctx, llm.ProfileBalanced, factCheckerSystem, prompt, llm.DefaultVerdictMaxTokens)
	if err != nil {
		return v
	}
	var vj verdictJSON
	if errUnmarshal := json.Unmarshal([]byte(fcExtractJSON(out, '{', '}')), &vj); errUnmarshal != nil {
		retryOut, retryErr := model.generateWithProfile(ctx, llm.ProfileRealtime, factCheckerSystem, prompt, llm.DefaultRefCheckMaxTokens)
		if retryErr != nil || json.Unmarshal([]byte(fcExtractJSON(retryOut, '{', '}')), &vj) != nil {
			return v
		}
	}
	v.Verdict = normalizeVerdict(vj.Verdict)
	v.Evidence = strings.TrimSpace(vj.Evidence)
	v.SourceURL = strings.TrimSpace(vj.SourceURL)
	return v
}

// ---------- step 4 ----------

var blockTags = []string{"p", "li", "td", "h2", "h3", "h4", "blockquote", "figcaption", "dd"}

var blockRegexps = func() []*regexp.Regexp {
	var res []*regexp.Regexp
	for _, t := range blockTags {
		res = append(res, regexp.MustCompile(`(?is)<`+t+`\b[^>]*>.*?</`+t+`>`))
	}
	return res
}()

// findBlock locates the smallest HTML block whose visible text contains (or best overlaps) the excerpt.
func findBlock(content, excerpt string) string {
	target := normalizeText(excerpt)
	if target == "" {
		return ""
	}
	best, bestScore := "", 0.0
	for _, re := range blockRegexps {
		for _, blk := range re.FindAllString(content, -1) {
			txt := normalizeText(htmlToPlainText(blk))
			if txt == "" {
				continue
			}
			if strings.Contains(txt, target) {
				if best == "" || bestScore < 1 || len(blk) < len(best) {
					best, bestScore = blk, 1
				}
				continue
			}
			if bestScore >= 1 {
				continue
			}
			if s := wordOverlap(target, txt); s > bestScore {
				best, bestScore = blk, s
			}
		}
	}
	if bestScore >= 0.45 {
		return best
	}

	// Try with 4 consecutive words n-grams from target if direct overlap was low
	words := strings.Fields(target)
	if len(words) >= 4 {
		for i := 0; i <= len(words)-4; i++ {
			ngram := strings.Join(words[i:i+4], " ")
			for _, re := range blockRegexps {
				for _, blk := range re.FindAllString(content, -1) {
					txt := normalizeText(htmlToPlainText(blk))
					if strings.Contains(txt, ngram) {
						return blk
					}
				}
			}
		}
	}

	return ""
}

func (f *FactCheckerAgent) applyCorrection(ctx context.Context, model *fcModel, content string, v scheduler.ClaimVerdict) (string, bool) {
	excerpt := v.Excerpt
	if excerpt == "" {
		excerpt = v.Claim
	}
	block := findBlock(content, excerpt)
	if block == "" && v.Claim != "" && v.Claim != excerpt {
		block = findBlock(content, v.Claim)
	}
	if block == "" {
		return content, false
	}
	res, err := model.generate(ctx, factCheckerSystem+"\nPour cette tâche, tu réponds avec du HTML et non du JSON.",
		fmt.Sprintf(blockCorrectionPrompt, block, v.Verdict, v.Claim, v.Correction), llm.DefaultBlockFixMaxTokens)
	if err != nil {
		return content, false
	}
	newBlock := strings.TrimSpace(cleanMarkdownWraps(res))
	if newBlock == "" || newBlock == "<p></p>" || strings.EqualFold(newBlock, "[SUPPRIMER]") {
		return strings.Replace(content, block, "", 1), true
	}
	if !strings.HasPrefix(newBlock, "<") || len(newBlock) > len(block)*3+400 {
		return content, false
	}
	if newBlock == block {
		return content, false
	}
	return strings.Replace(content, block, newBlock, 1), true
}

// SanitizeDeepContent forwards to scheduler.SanitizeDeepContent.
func SanitizeDeepContent(content, title string) string {
	return scheduler.SanitizeDeepContent(content, title)
}

// ---------- reference table helpers ----------

var (
	reTable = regexp.MustCompile(`(?is)<table\b[^>]*>.*?</table>`)
	reTHead = regexp.MustCompile(`(?is)<thead\b[^>]*>.*?</thead>`)
	reTBody = regexp.MustCompile(`(?is)<tbody\b[^>]*>(.*?)</tbody>`)
	reTR    = regexp.MustCompile(`(?is)<tr\b[^>]*>.*?</tr>`)
	reTH    = regexp.MustCompile(`(?is)<th\b`)
)

func isReferenceTable(table string) bool {
	head := reTHead.FindString(table)
	if head == "" {
		if rows := reTR.FindAllString(table, 1); len(rows) > 0 {
			head = rows[0]
		}
	}
	h := strings.ToLower(htmlToPlainText(head))
	return strings.Contains(h, "référence") || strings.Contains(h, "reference") || strings.Contains(h, "source")
}

func extractReferenceRows(content string) []referenceRow {
	var rows []referenceRow
	for _, table := range reTable.FindAllString(content, -1) {
		if !isReferenceTable(table) {
			continue
		}
		body := table
		if m := reTBody.FindStringSubmatch(table); len(m) > 1 {
			body = m[1]
		}
		for _, tr := range reTR.FindAllString(body, -1) {
			if reTH.MatchString(tr) {
				continue
			}
			txt := strings.Join(strings.Fields(htmlToPlainText(strings.ReplaceAll(tr, "</td>", " — </td>"))), " ")
			txt = strings.TrimSuffix(strings.TrimSpace(txt), "—")
			if len(txt) < 5 {
				continue
			}
			rows = append(rows, referenceRow{rowHTML: tr, text: strings.TrimSpace(txt)})
		}
	}
	return rows
}

var (
	reEmptyTableWrapper = regexp.MustCompile(`(?is)<div\s+class=["']table-responsive["'][^>]*>\s*</div>`)
	reOrphanRefHeading  = regexp.MustCompile(`(?is)<h[2-4]\b[^>]*>[^<]*(?:référence|source|bibliographie)[^<]*</h[2-4]>\s*(</article>|$)`)
)

// removeEmptyTables drops tables whose body has no row left after reference removal
// along with any now-empty table-responsive wrapper or orphaned trailing references heading.
func removeEmptyTables(content string) string {
	cleaned := reTable.ReplaceAllStringFunc(content, func(table string) string {
		if m := reTBody.FindStringSubmatch(table); len(m) > 1 && len(reTR.FindAllString(m[1], -1)) == 0 {
			return ""
		}
		return table
	})
	cleaned = reEmptyTableWrapper.ReplaceAllString(cleaned, "")
	cleaned = reOrphanRefHeading.ReplaceAllString(cleaned, "$1")
	return cleaned
}

// ---------- generic helpers ----------

var (
	reAnyTag     = regexp.MustCompile(`(?s)<[^>]*>`)
	reBlockClose = regexp.MustCompile(`(?i)</(p|li|h[1-6]|tr|td|th|div|pre|blockquote)>|<br\s*/?>`)
	reURL        = regexp.MustCompile(`https?://[^\s"'<>)\]]+`)
	reLienLine   = regexp.MustCompile(`(?m)Lien:\s*(\S+)`)
	reNonWord    = regexp.MustCompile(`[^\p{L}\p{N}]+`)
)

func htmlToPlainText(s string) string {
	s = reBlockClose.ReplaceAllString(s, "$0\n")
	s = reAnyTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	lines := strings.Split(s, "\n")
	var out []string
	for _, l := range lines {
		l = strings.Join(strings.Fields(l), " ")
		if l != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func normalizeText(s string) string {
	s = strings.ToLower(html.UnescapeString(s))
	s = reNonWord.ReplaceAllString(s, " ")
	return strings.Join(strings.Fields(s), " ")
}

func wordOverlap(target, text string) float64 {
	tw := strings.Fields(target)
	if len(tw) == 0 {
		return 0
	}
	set := map[string]bool{}
	for _, w := range strings.Fields(text) {
		set[w] = true
	}
	hit := 0
	for _, w := range tw {
		if set[w] {
			hit++
		}
	}
	return float64(hit) / float64(len(tw))
}

// extractResultURLs pulls result links from WebAgent.SearchWeb output, decoding DuckDuckGo redirects.
func extractResultURLs(res string) []string {
	var urls []string
	seen := map[string]bool{}
	for _, m := range reLienLine.FindAllStringSubmatch(res, -1) {
		u := m[1]
		if strings.HasPrefix(u, "//") {
			u = "https:" + u
		}
		if parsed, err := url.Parse(u); err == nil {
			if real := parsed.Query().Get("uddg"); real != "" {
				u = real
			}
		}
		if !strings.HasPrefix(u, "http") || seen[u] {
			continue
		}
		seen[u] = true
		urls = append(urls, u)
	}
	return urls
}

func firstHTTPURL(s string) string {
	return strings.TrimRight(reURL.FindString(s), ".,;")
}

// extractJSON returns the substring between the first open and the last close delimiter,
// with graceful recovery if a JSON array was truncated before the closing bracket.
func fcExtractJSON(s string, open, close byte) string {
	s = cleanMarkdownWraps(s)
	i := strings.IndexByte(s, open)
	if i == -1 {
		return s
	}
	j := strings.LastIndexByte(s, close)
	if j != -1 && j > i {
		return s[i : j+1]
	}
	// Truncated array rescue: find last complete object brace and close the array
	if open == '[' && close == ']' {
		if lastBrace := strings.LastIndexByte(s[i:], '}'); lastBrace != -1 {
			return s[i:i+lastBrace+1] + "]"
		}
	}
	return s
}

func normalizeVerdict(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	switch {
	case strings.HasPrefix(v, "confirm"):
		return scheduler.ClaimConfirmed
	case strings.HasPrefix(v, "impr"), strings.Contains(v, "partiel"):
		return scheduler.ClaimImprecise
	case strings.HasPrefix(v, "faux"), strings.HasPrefix(v, "false"), strings.Contains(v, "inexact"):
		return scheduler.ClaimFalse
	default:
		return scheduler.ClaimUnverifiable
	}
}

func fcTruncate(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

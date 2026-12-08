package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/marce555/pixel/internal/deltatracker"
	"github.com/marce555/pixel/internal/llm"
	"github.com/marce555/pixel/internal/memory"
	"github.com/marce555/pixel/internal/resourceagent"
	"github.com/marce555/pixel/internal/scheduler"
	"github.com/marce555/pixel/internal/skills"
	"github.com/marce555/pixel/internal/voice"
)

// SuperiorAgent is the orchestrator. It holds the core loop and decides when to call sub-agents or memory.
type SuperiorAgent struct {
	llmProvider    llm.Provider
	fastProvider   llm.Provider
	bgProvider     llm.Provider
	coreMemory     *memory.CoreMemory
	ltm            *memory.LTM
	webAgent       *WebAgent
	thoughtStream  *memory.ThoughtStream
	unconscious    *memory.UnconsciousManager
	projectManager *memory.ProjectManager
	scheduler      *scheduler.Scheduler
	skillManager   *skills.SkillManager
	visionAgent    *VisionAgent
	bridge         *AntigravityBridge
	draftManager   *scheduler.DraftManager
	selfAwareness  *SelfAwarenessAgent
	reconciler     *DynamicReconciler
	voiceBridge    *voice.VoiceBridgeManager
	sleepManager   *SleepManager

	deviceBroadcaster DeviceBroadcaster
	phoneStateOnce    sync.Once
	phoneState        *PhoneBridgeState
	toolsInitOnce     sync.Once
	deltaTracker      *deltatracker.Tracker
	errorLedger       *memory.ErrorLedger

	activeClientMu sync.RWMutex
	activeClient   string // "pc" (default) or "android" / "mobile"
}

// SetFastProvider configures a dedicated co-processor LLM (e.g., iGPU Vulkan) for parallel routing/pre-processing.
func (a *SuperiorAgent) SetFastProvider(p llm.Provider) {
	a.fastProvider = p
}

// SetBackgroundProvider configures a dedicated background LLM (e.g., NPU XDNA2) for async indexing/tasks.
func (a *SuperiorAgent) SetBackgroundProvider(p llm.Provider) {
	a.bgProvider = p
}

func (a *SuperiorAgent) getFastProvider() llm.Provider {
	if a.fastProvider != nil {
		return a.fastProvider
	}
	return a.llmProvider
}

func (a *SuperiorAgent) getBackgroundProvider() llm.Provider {
	if a.bgProvider != nil {
		return a.bgProvider
	}
	return a.getFastProvider()
}

func (a *SuperiorAgent) SetSelfAwareness(sa *SelfAwarenessAgent) {
	a.selfAwareness = sa
	if a.reconciler != nil {
		a.reconciler.selfAwareness = sa
	}
}

func (a *SuperiorAgent) GetSelfAwareness() *SelfAwarenessAgent {
	return a.selfAwareness
}

type clientDeviceCtxKey struct{}

// WithClientDevice attaches the originating client device ("pc" or "android") to ctx
// so concurrent requests from PC and smartphone never overwrite each other's target device.
func WithClientDevice(ctx context.Context, device string) context.Context {
	return context.WithValue(ctx, clientDeviceCtxKey{}, normalizeClientDevice(device))
}

// ClientDeviceFromContext returns the normalized client device attached to ctx, or "".
func ClientDeviceFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if dev, ok := ctx.Value(clientDeviceCtxKey{}).(string); ok {
		return dev
	}
	return ""
}

type requestBaseURLCtxKey struct{}

// WithRequestBaseURL attaches the HTTP origin (scheme://host) of the incoming request to ctx
// so local generated audio mixes can be streamed cleanly back to remote smartphone clients.
func WithRequestBaseURL(ctx context.Context, baseURL string) context.Context {
	return context.WithValue(ctx, requestBaseURLCtxKey{}, strings.TrimRight(strings.TrimSpace(baseURL), "/"))
}

// RequestBaseURLFromContext returns the HTTP origin attached to ctx, or "".
func RequestBaseURLFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if u, ok := ctx.Value(requestBaseURLCtxKey{}).(string); ok {
		return u
	}
	return ""
}

func normalizeClientDevice(client string) string {
	clean := strings.ToLower(strings.TrimSpace(client))
	if clean == "android" || clean == "mobile" || clean == "phone" {
		return "android"
	}
	return "pc"
}

func (a *SuperiorAgent) SetActiveClient(client string) {
	a.activeClientMu.Lock()
	defer a.activeClientMu.Unlock()
	a.activeClient = normalizeClientDevice(client)
}

func (a *SuperiorAgent) GetActiveClient() string {
	a.activeClientMu.RLock()
	defer a.activeClientMu.RUnlock()
	if a.activeClient == "" {
		return "pc"
	}
	return a.activeClient
}

// resolveTargetDevice determines whether playback should happen on "pc" or "android"
func (a *SuperiorAgent) resolveTargetDevice(input string) string {
	return a.resolveTargetDeviceWithCtx(context.Background(), input)
}

func (a *SuperiorAgent) resolveTargetDeviceWithCtx(ctx context.Context, input string) string {
	lower := strings.ToLower(input)
	if strings.Contains(lower, "sur mon pc") || strings.Contains(lower, "sur le pc") ||
		strings.Contains(lower, "sur l'ordi") || strings.Contains(lower, "sur les enceintes") ||
		strings.Contains(lower, "sur la télé") || strings.Contains(lower, "sur la tv") {
		return "pc"
	}
	if strings.Contains(lower, "sur mon tel") || strings.Contains(lower, "sur mon tél") ||
		strings.Contains(lower, "sur mon téléphone") || strings.Contains(lower, "sur mon telephone") ||
		strings.Contains(lower, "sur mon mobile") || strings.Contains(lower, "sur le tel") ||
		strings.Contains(lower, "sur le portable") || strings.Contains(lower, "sur mon smartphone") ||
		strings.Contains(lower, "sur le smartphone") || strings.Contains(lower, "sur smartphone") ||
		strings.Contains(lower, "sur android") {
		return "android"
	}
	if dev := ClientDeviceFromContext(ctx); dev != "" {
		return dev
	}
	return a.GetActiveClient()
}

// resolveOriginDevice returns the originating client device ("pc" or "android") for the current turn,
// so scheduled tasks and their responses stay strictly scoped to the requesting device.
func (a *SuperiorAgent) resolveOriginDevice(ctx context.Context) string {
	if dev := ClientDeviceFromContext(ctx); dev != "" {
		return dev
	}
	return a.GetActiveClient()
}

func (a *SuperiorAgent) SetDraftManager(dm *scheduler.DraftManager) {
	a.draftManager = dm
}

func (a *SuperiorAgent) GetDraftManager() *scheduler.DraftManager {
	return a.draftManager
}

func (a *SuperiorAgent) SetVisionAgent(v *VisionAgent) {
	a.visionAgent = v
}

func (a *SuperiorAgent) GetVisionAgent() *VisionAgent {
	return a.visionAgent
}

// SetVoiceBridge attaches the VoiceBridgeManager used to emit natural transition phrases during slow steps.
func (a *SuperiorAgent) SetVoiceBridge(vb *voice.VoiceBridgeManager) {
	a.voiceBridge = vb
}

// SetSleepManager attaches SleepManager so deferred search consolidations wait for quiet voice
// activity and cancel immediately on new user chat turns instead of contending on Qwen4.
func (a *SuperiorAgent) SetSleepManager(sm *SleepManager) {
	a.sleepManager = sm
}

// GetVoiceBridge returns the configured VoiceBridgeManager, if any.
func (a *SuperiorAgent) GetVoiceBridge() *voice.VoiceBridgeManager {
	return a.voiceBridge
}

// Bridge returns the agent's AntigravityBridge.
func (a *SuperiorAgent) Bridge() *AntigravityBridge {
	return a.bridge
}

// NewSuperiorAgent creates a new conscious companion.
func NewSuperiorAgent(provider llm.Provider, coreMemory *memory.CoreMemory, ltm *memory.LTM, webAgent *WebAgent, thoughtStream *memory.ThoughtStream, unconscious *memory.UnconsciousManager, projectManager *memory.ProjectManager, taskScheduler *scheduler.Scheduler, skillManager *skills.SkillManager) *SuperiorAgent {
	agent := &SuperiorAgent{
		llmProvider:    provider,
		coreMemory:     coreMemory,
		ltm:            ltm,
		webAgent:       webAgent,
		thoughtStream:  thoughtStream,
		unconscious:    unconscious,
		projectManager: projectManager,
		scheduler:      taskScheduler,
		skillManager:   skillManager,
		bridge:         NewAntigravityBridge(skillManager),
		reconciler:     NewDynamicReconciler(coreMemory, ltm, nil),
	}
	if taskScheduler != nil {
		taskScheduler.AutoQueueCallback = agent.HandleAutoQueue
	}
	return agent
}

// SkillManager returns the agent's SkillManager.
func (a *SuperiorAgent) SkillManager() *skills.SkillManager {
	return a.skillManager
}

func normalizeSongTitle(s string) string {
	s = strings.ToLower(s)
	// Remove parenthetical noise like (Official Video), [Remastered], etc.
	reExtra := regexp.MustCompile(`[\(\[\{].*?[\)\]\}]`)
	s = reExtra.ReplaceAllString(s, "")
	var sb strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' {
			sb.WriteRune(r)
		}
	}
	return strings.TrimSpace(sb.String())
}

func isSongDuplicate(candidate, existing string) bool {
	cNorm := normalizeSongTitle(candidate)
	eNorm := normalizeSongTitle(existing)
	if cNorm == "" || eNorm == "" {
		return false
	}
	if cNorm == eNorm {
		return true
	}
	if len(cNorm) > 6 && len(eNorm) > 6 {
		if strings.Contains(cNorm, eNorm) || strings.Contains(eNorm, cNorm) {
			return true
		}
	}
	cWords := strings.Fields(cNorm)
	eWords := strings.Fields(eNorm)
	if len(cWords) == 0 || len(eWords) == 0 {
		return false
	}
	matchCount := 0
	for _, cw := range cWords {
		if len(cw) <= 2 {
			continue
		}
		for _, ew := range eWords {
			if cw == ew {
				matchCount++
				break
			}
		}
	}
	if matchCount >= 2 && (float64(matchCount)/float64(len(cWords)) >= 0.6 || float64(matchCount)/float64(len(eWords)) >= 0.6) {
		return true
	}
	return false
}

// HandleAutoQueue is called by the scheduler when the music queue is empty.
func (a *SuperiorAgent) HandleAutoQueue(parentCtx context.Context, lastTitle string) {
	// Execute the LLM request in a separate goroutine to avoid blocking
	go func() {
		// Detach from parentCtx to prevent premature cancellation by background task managers
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()

		recentHistory := a.scheduler.GetRecentMusicHistory(10)
		historyStr := strings.Join(recentHistory, ", ")

		isRemixMode := strings.Contains(strings.ToLower(lastTitle), "remix") ||
			strings.Contains(strings.ToLower(lastTitle), "extended mix") ||
			strings.Contains(strings.ToLower(lastTitle), "club mix")

		var prompt string
		if isRemixMode {
			prompt = fmt.Sprintf(`Tu es un DJ radio automatique (Autoplay) en mode DJ REMIX (versions revisitées). La dernière chanson diffusée était : "%s".
Propose TROIS versions "Remix" (versions revisitées officielles ou club/extended remix) de chansons différentes d'artistes différents qui s'enchaînent avec harmonie dans ce style musical.
RÈGLES STRICTES ANTI-BOUCLE :
1. NE JAMAIS proposer "%s".
2. NE JAMAIS proposer un des morceaux déjà diffusés récemment : %s.
3. Propose 3 morceaux avec 3 artistes DIFFÉRENTS les uns des autres.
4. Réponds UNIQUEMENT par 3 lignes au format strict "Titre (Nom du Remix) - Artiste" (exemple : "She Drives Me Crazy (The Justin Strauss Remix) - Fine Young Cannibals"), sans guillemets, sans tirets de liste, sans numérotation, sans texte additionnel.`, lastTitle, lastTitle, historyStr)
		} else {
			prompt = fmt.Sprintf(`Tu es un DJ radio automatique (Autoplay). La dernière chanson diffusée était : "%s".
Propose TROIS chansons différentes d'artistes différents qui s'enchaînent avec harmonie dans ce style musical.
RÈGLES STRICTES ANTI-BOUCLE :
1. NE JAMAIS proposer "%s".
2. NE JAMAIS proposer un des morceaux déjà diffusés récemment : %s.
3. Propose 3 morceaux avec 3 artistes DIFFÉRENTS les uns des autres.
4. Réponds UNIQUEMENT par 3 lignes au format strict "Artiste - Titre", sans guillemets, sans tirets de liste, sans numérotation, sans texte additionnel.`, lastTitle, lastTitle, historyStr)
		}

		messages := []llm.Message{
			{Role: llm.RoleSystem, Content: prompt},
			{Role: llm.RoleUser, Content: "Donne-moi les 3 prochaines chansons."},
		}

		result, err := a.getBackgroundProvider().Generate(ctx, messages)
		if err == nil && result != "" {
			lines := strings.Split(result, "\n")
			added := 0
			seenThisBatch := make(map[string]bool)

			for _, line := range lines {
				line = strings.TrimSpace(line)
				line = strings.TrimLeft(line, "-*1234567890. ") // clean up bullets/numbers if any
				line = strings.Trim(line, `"'`)
				if line == "" || len(line) < 5 {
					continue
				}

				// 1. Refuse duplicates of lastTitle
				if isSongDuplicate(line, lastTitle) {
					fmt.Printf("[Autoplay DJ] Doublon avec le morceau en cours '%s', rejeté : %s\n", lastTitle, line)
					continue
				}

				// 2. Refuse duplicates of recent history
				isRecent := false
				for _, h := range recentHistory {
					if isSongDuplicate(line, h) {
						isRecent = true
						break
					}
				}
				if isRecent {
					fmt.Printf("[Autoplay DJ] Chanson déjà jouée récemment, rejetée : %s\n", line)
					continue
				}

				// 3. Refuse duplicates within this same generation batch
				isBatchDup := false
				for seen := range seenThisBatch {
					if isSongDuplicate(line, seen) {
						isBatchDup = true
						break
					}
				}
				if isBatchDup {
					fmt.Printf("[Autoplay DJ] Doublon dans le même lot, rejeté : %s\n", line)
					continue
				}

				// 4. Refuse songs already pending or running in scheduler
				isQueued := false
				for _, t := range a.scheduler.GetTasks() {
					if (t.Status == scheduler.StatusPending || t.Status == scheduler.StatusRunning) && t.Type == "play_music" {
						if isSongDuplicate(line, t.Payload) || isSongDuplicate(line, t.ResolvedTitle) {
							isQueued = true
							break
						}
					}
				}
				if isQueued {
					fmt.Printf("[Autoplay DJ] Déjà dans la file d'attente, rejeté : %s\n", line)
					continue
				}

				seenThisBatch[line] = true
				a.scheduler.Enqueue("play_music", fmt.Sprintf("Radio Auto : %s", line), line, 0)
				fmt.Printf("[Autoplay DJ] Chanson valide générée et ajoutée : %s\n", line)
				added++
				if added >= 3 {
					break
				}
			}
			if added == 0 {
				fmt.Printf("[Autoplay DJ] Le LLM n'a retourné aucun titre valide ou non dupliqué.\n")
			}
		} else {
			fmt.Printf("[Autoplay DJ] Erreur de génération LLM : %v\n", err)
		}
	}()
}

func containsWholeWord(s, word string) bool {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return ' '
	}, s)
	for _, w := range strings.Fields(clean) {
		if w == word || (len(word) >= 4 && strings.TrimSuffix(w, "s") == word) {
			return true
		}
	}
	return false
}

func (a *SuperiorAgent) shouldFilterContext(input string, action string, historyLen int) bool {
	if isShortContinuation(input) {
		return false
	}
	return a.unconscious.ShouldFilterContext(input, action, historyLen)
}

func (a *SuperiorAgent) shouldTriggerRAG(input string, action string, query string) bool {
	if action == "rag" && query != "" {
		return true
	}
	clean := memory.FoldString(input)
	for _, w := range strings.Fields(clean) {
		if strings.HasPrefix(w, "souven") || strings.HasPrefix(w, "rappel") || strings.HasPrefix(w, "rapel") {
			return true
		}
	}
	keywords := []string{
		// Mémoire explicite (y compris variantes de transcription vocale)
		"balthasar", "theologie", "theologique", "philosophie", "reference", "rappelle", "rappel", "rappelles", "rapelle",
		"rapelles", "rapelle-toi", "rappelle-toi", "souviens", "souvient", "te souviens",
		"tu te souviens", "tu t'en souviens", "te rappelles", "tu rappelles",
		"tu te rappelles", "t'en souviens", "tu t'en rappelles",
		// Mémoire de ses propres propos / Déclarations de Pixel
		"tu m'as dit", "tu m'as dis", "tu m'avais dit", "tu avais dit", "tu as dit",
		"tu disais", "tu as parlé", "tu parlais de", "tu as mentionné", "tu as évoqué",
		"ta phrase", "ton message", "ton alerte", "ton rêve", "tu viens de rêver",
		"tu as rêvé", "tu as reve", "tu me disais", "tu m'as affirmé", "tu as proposé",
		// Personnes et relations
		"collègue", "collegue", "ami", "amie", "copain", "copine", "voisin", "voisine",
		"prénom", "prenom", "nom de", "il s'appelle", "elle s'appelle", "qui s'appelle",
		"qui était", "qui etait", "c'est qui", "cest qui", "t'ai parlé de", "t'ai parle de",
		"je t'ai parlé", "je t ai parle", "j'ai mentionné", "j ai mentionne",
		"j'ai dit que", "j ai dit que", "t'avais parlé", "tavais parle",
		// Références temporelles de mémoire
		"il y a quelque temps", "il a quelque temps", "il y a quelques jours",
		"l'autre jour", "lautre jour", "la dernière fois", "la derniere fois",
		"on en avait parlé", "on en avait parle", "on avait discuté", "on avait discute",
		// Profil et identité
		"relation", "conscience", "parcours", "biographie", "profil",
		"qui suis", "sais-tu de moi", "connais-tu de moi",
		"mon histoire", "ma vie", "mes enfants", "qui je suis", "sur moi", "famille",
		"âge", "age", "ans", "fils", "fille", "enfant", "mari", "épouse", "femme",
		// Contexte de vie
		"projet", "ville", "habite", "vit à", "vit a",
	}
	for _, kw := range keywords {
		kwFolded := memory.FoldString(kw)
		if strings.Contains(kwFolded, " ") || strings.Contains(kwFolded, "'") || strings.Contains(kwFolded, "-") {
			if strings.Contains(clean, kwFolded) {
				return true
			}
		} else {
			if containsWholeWord(clean, kwFolded) {
				return true
			}
		}
	}
	return false
}

type RouterResponse struct {
	Action   string `json:"action"` // "none", "rag", "wiki", "news", "web", "media", "research"
	Category string `json:"category"`
	Query    string `json:"query"`
}

// isSocialOrThirdPartyInteraction detects when the user asks Pixel to greet someone,
// address a third person present in the room (e.g., "dis bonjour à Lisa qui est là"),
// wish something to someone, or adjust the warmth/tone of a social message.
func isSocialOrThirdPartyInteraction(input string) bool {
	clean := strings.ToLower(strings.TrimSpace(input))
	clean = strings.ReplaceAll(clean, "'", " ")
	clean = strings.ReplaceAll(clean, "-", " ")
	clean = strings.ReplaceAll(clean, "?", " ")
	clean = strings.ReplaceAll(clean, "!", " ")
	clean = strings.ReplaceAll(clean, ".", " ")
	clean = strings.ReplaceAll(clean, ",", " ")
	clean = strings.Join(strings.Fields(clean), " ")

	socialPatterns := []string{
		"dis bonjour", "dit bonjour", "dire bonjour",
		"dis salut", "dit salut", "dire salut",
		"dis coucou", "dit coucou", "dire coucou", "fais coucou", "fais un coucou", "faire coucou",
		"dis bonsoir", "dit bonsoir", "dire bonsoir", "dis bonne nuit", "souhaite bonne nuit",
		"passe le bonjour", "passer le bonjour",
		"salue ", "saluer ", "accueille ", "accueillir ",
		"souhaite ", "souhaiter ", "félicite", "felicite",
		"dis lui ", "dis leur ", "tu veux pas lui dire", "tu veux pas les dire", "tu ne veux pas lui dire",
		"dire autre chose", "dis autre chose", "un mot gentil", "un petit mot",
		"c est un peu court", "c est trop court", "un peu sec", "trop sec", "plus chaleureu",
	}
	for _, p := range socialPatterns {
		if strings.Contains(clean, p) {
			return true
		}
	}
	return false
}

// isConversationalFastPath detects everyday greetings, polite acknowledgments, and basic conversational phrases
// to bypass the Router LLM completely with 0ms latency.
func isConversationalFastPath(cleanInput string) bool {
	if isSocialOrThirdPartyInteraction(cleanInput) {
		return true
	}

	clean := strings.ToLower(cleanInput)
	clean = strings.ReplaceAll(clean, "'", " ")
	clean = strings.ReplaceAll(clean, "-", " ")
	clean = strings.ReplaceAll(clean, "?", " ")
	clean = strings.ReplaceAll(clean, "!", " ")
	clean = strings.ReplaceAll(clean, ".", " ")
	clean = strings.ReplaceAll(clean, ",", " ")
	clean = strings.Join(strings.Fields(clean), " ") // collapse multiple spaces

	// Ne pas court-circuiter les requêtes longues (> 80 chars) ou avec des mots clés d'action évidents
	if len(clean) > 80 {
		return false
	}
	actionKeywords := []string{"musique", "chanson", "remix", "mail", "gmail", "cherche", "recherche", "ouvre", "lance", "joue", "météo", "meteo", "heure", "date", "film", "youtube", "rappelle", "souviens"}
	for _, kw := range actionKeywords {
		if strings.Contains(clean, kw) {
			return false
		}
	}

	// Salutations directes
	greetings := []string{"bonjour", "salut", "coucou", "hello", "bonsoir", "yo", "bonne journee", "bonne soiree"}
	for _, g := range greetings {
		if clean == g || strings.HasPrefix(clean, g+" ") || strings.HasSuffix(clean, " "+g) {
			return true
		}
	}

	// Formules conversationnelles (comment vas-tu, ça va, etc.)
	prefixes := []string{
		"comment ca va", "comment vas tu", "comment tu vas", "comment te portes tu",
		"ca va", "tu vas bien", "tout va bien",
		"merci", "de rien", "je t en prie",
		"d accord", "ok", "super", "parfait", "tres bien", "c est cool", "c est note",
		"au revoir", "bonne nuit", "a plus", "a bientot", "a demain", "ciao", "bye",
		"tu m entends", "est ce que tu m entends", "m entends tu",
		"tu es la", "es tu la",
	}
	for _, p := range prefixes {
		if clean == p || strings.HasPrefix(clean, p+" ") || strings.HasSuffix(clean, " "+p) {
			return true
		}
	}

	// Mots uniques conversationnels
	singleWords := []string{"oui", "non", "ouais", "nan", "ouep", "nop", "si", "exactement", "compris"}
	for _, w := range singleWords {
		if clean == w || clean == w+" pixel" || clean == "pixel "+w {
			return true
		}
	}

	return false
}

func (a *SuperiorAgent) analyzeQuery(ctx context.Context, input string, history []llm.Message) RouterResponse {
	cleanInput := strings.TrimSpace(strings.ToLower(input))
	cleanInput = strings.ReplaceAll(cleanInput, ".", "")
	cleanInput = strings.ReplaceAll(cleanInput, "!", "")
	cleanInput = strings.ReplaceAll(cleanInput, "?", "")
	cleanInput = strings.TrimSpace(cleanInput)

	// Fast-path pour conversations directes et salutations (bypass Router LLM, 0ms latency)
	if isConversationalFastPath(cleanInput) {
		return RouterResponse{
			Action: "none",
			Query:  input,
		}
	}

	// Fast-path pour la découverte de nouveau visage / caméra à la demande ou confusion d'identité
	cameraEnabled := a.coreMemory == nil || a.coreMemory.IsCameraEnabled()
	currentProfile := ""
	if a.coreMemory != nil {
		currentProfile = a.coreMemory.GetProfile().Static.Name
	}
	if cameraEnabled {
		if ok, queryReason := detectFaceDiscoveryIntent(cleanInput, currentProfile); ok {
			return RouterResponse{
				Action: "skill_decouvrir_nouveau_visage",
				Query:  queryReason,
			}
		}
	}

	// Fast-path pour l'Agent d'Autoconnaissance et de Conscience de Soi (SelfAwarenessAgent)
	if isSelf, sub := detectSelfAwarenessIntent(input); isSelf {
		return RouterResponse{
			Action:   "self_awareness",
			Category: sub,
			Query:    input,
		}
	}

	// Fast-path for Gmail actions
	if strings.HasPrefix(cleanInput, "archive ") || strings.HasPrefix(cleanInput, "archiver ") {
		target := strings.TrimPrefix(cleanInput, "archive ")
		target = strings.TrimPrefix(target, "archiver ")
		target = strings.TrimSpace(target)
		return RouterResponse{
			Action: "skill_check_gmail_emails",
			Query:  "archive: " + target,
		}
	}
	if cleanInput == "nettoie ma boîte" || cleanInput == "nettoie ma boite" ||
		cleanInput == "met de l'ordre dans mes e-mails" ||
		cleanInput == "met de l'ordre dans mes mails" ||
		strings.Contains(cleanInput, "nettoyer ma boîte") || strings.Contains(cleanInput, "nettoyer ma boite") ||
		strings.Contains(cleanInput, "mettre de l'ordre dans mes mails") {
		return RouterResponse{
			Action: "skill_check_gmail_emails",
			Query:  "clean_inbox",
		}
	}
	if cleanInput == "marque tous mes mails comme lus" || cleanInput == "marque mes mails comme lus" ||
		cleanInput == "marque mes e-mails comme lus" || cleanInput == "marque les e-mails comme lus" ||
		cleanInput == "marque les mails comme lus" || cleanInput == "marque les mails comme vus" {
		return RouterResponse{
			Action: "skill_check_gmail_emails",
			Query:  "mark_as_read",
		}
	}
	if cleanInput == "vérifie mes mails" || cleanInput == "verifie mes mails" ||
		cleanInput == "vérifie mes e-mails" || cleanInput == "verifie mes e-mails" ||
		cleanInput == "as-tu de nouveaux mails" || cleanInput == "as-tu des nouveaux mails" ||
		cleanInput == "as-tu reçu des mails" || cleanInput == "as-tu reçu de nouveaux mails" ||
		cleanInput == "regarde mes mails" {
		return RouterResponse{
			Action: "skill_check_gmail_emails",
			Query:  "",
		}
	}

	// Fast-path for checking published articles / publication status (including common Whisper STT mishearings like "p'oublié")
	if strings.Contains(cleanInput, "vérifie si tu as fait ta publication") ||
		strings.Contains(cleanInput, "verifie si tu as fait ta publication") ||
		strings.Contains(cleanInput, "vérifie ta publication") ||
		strings.Contains(cleanInput, "verifie ta publication") ||
		strings.Contains(cleanInput, "vérifie tes publications") ||
		strings.Contains(cleanInput, "verifie tes publications") ||
		strings.Contains(cleanInput, "as-tu fait ta publication") ||
		strings.Contains(cleanInput, "as-tu publié") ||
		strings.Contains(cleanInput, "as tu publie") ||
		strings.Contains(cleanInput, "as-tu p'oubli") ||
		strings.Contains(cleanInput, "as tu p'oubli") ||
		strings.Contains(cleanInput, "as-tu p oubli") ||
		strings.Contains(cleanInput, "t'as publié") ||
		strings.Contains(cleanInput, "t'as p'oubli") ||
		strings.Contains(cleanInput, "tu as publié") ||
		strings.Contains(cleanInput, "tu as p'oubli") ||
		strings.Contains(cleanInput, "statut de la publication") ||
		strings.Contains(cleanInput, "statut des publications") ||
		strings.Contains(cleanInput, "vérifie la publication") ||
		strings.Contains(cleanInput, "verifie la publication") ||
		strings.Contains(cleanInput, "est-ce que tu as publié") ||
		strings.Contains(cleanInput, "est ce que tu as publie") ||
		strings.Contains(cleanInput, "est-ce que tu as p'oubli") ||
		cleanInput == "mes publications" || cleanInput == "tes publications" {
		return RouterResponse{
			Action: "skill_check_published_articles",
			Query:  input,
		}
	}

	// Fast-path for checking server health / logs
	isServerDiag := strings.Contains(cleanInput, "logs d'appliyou") || strings.Contains(cleanInput, "logs de appliyou") ||
		strings.Contains(cleanInput, "logs d appliyou") || strings.Contains(cleanInput, "logs appliyou") ||
		strings.Contains(cleanInput, "serveur appliyou") || strings.Contains(cleanInput, "appliyoufr") ||
		strings.Contains(cleanInput, "état d'appliyou") || strings.Contains(cleanInput, "etat d'appliyou") ||
		strings.Contains(cleanInput, "santé d'appliyou") || strings.Contains(cleanInput, "sante d'appliyou") ||
		strings.Contains(cleanInput, "check appliyou") || strings.Contains(cleanInput, "check le serveur") ||
		strings.Contains(cleanInput, "check serveur") ||
		strings.Contains(cleanInput, "analyse le serveur") || strings.Contains(cleanInput, "analyse du serveur") ||
		strings.Contains(cleanInput, "analyse serveur") ||
		strings.Contains(cleanInput, "diagnostique le serveur") || strings.Contains(cleanInput, "diagnostique serveur") ||
		strings.Contains(cleanInput, "diagnostic du serveur") || strings.Contains(cleanInput, "diagnostic serveur") ||
		strings.Contains(cleanInput, "état du serveur") || strings.Contains(cleanInput, "etat du serveur") ||
		strings.Contains(cleanInput, "santé du serveur") || strings.Contains(cleanInput, "sante du serveur")

	serverIPRegex := regexp.MustCompile(`([a-zA-Z0-9_\.-]+@)?\b(?:[0-9]{1,3}\.){3}[0-9]{1,3}\b`)
	ipMatch := serverIPRegex.FindString(input)

	if isServerDiag || (ipMatch != "" && (strings.Contains(cleanInput, "diagnostic") || strings.Contains(cleanInput, "diagnostique") ||
		strings.Contains(cleanInput, "santé") || strings.Contains(cleanInput, "sante") ||
		strings.Contains(cleanInput, "état") || strings.Contains(cleanInput, "etat") ||
		strings.Contains(cleanInput, "check") || strings.Contains(cleanInput, "analyse") ||
		strings.Contains(cleanInput, "serveur"))) {

		if ipMatch != "" && !strings.Contains(cleanInput, "appliyou") {
			target := ipMatch
			if !strings.Contains(target, "@") {
				target = "root@" + target
			}
			return RouterResponse{
				Action: "skill_ssh_server_health",
				Query:  target,
			}
		}

		return RouterResponse{
			Action: "skill_check_appliyou_logs",
			Query:  "",
		}
	}

	// Fast-path for media controls to bypass NPU (instant, robust, offline-safe)
	if controlCmd, ok := detectMediaControlIntent(cleanInput); ok {
		return RouterResponse{Action: "media", Query: controlCmd}
	}

	// Fast-path for local OpenAudio Pro DJ Mix ("lance un mix avec <dossier>" or "lance un mix")
	if detectOpenAudioMixIntent(input) {
		return RouterResponse{
			Action: "skill_openaudio_dj_mix",
			Query:  input,
		}
	}

	// Fast-path for KDJ YouTube channel (@kdj8363 : "lance moi kdj", "lance kdj année 1982", "kdj remix", "kdj club haus")
	// Placed before Billboard and DJRemix so explicit KDJ requests or active KDJ keyword filters take priority without breaking other music modes.
	if a.detectKDJContextualIntent(cleanInput) {
		return RouterResponse{
			Action: "skill_kdj",
			Query:  input,
		}
	}

	// Fast-path for Billboard Top 100 radio (AVANT le fast-path générique "lance la play", inclut variantes STT)
	if detectBillboardIntent(cleanInput) {
		return RouterResponse{
			Action: "skill_billboard_radio",
			Query:  cleanInput,
		}
	}

	// Fast-path for DJ Remix mode ("lance moi un remix", versions revisitées sur YouTube)
	if detectDJRemixIntent(cleanInput) {
		return RouterResponse{
			Action: "skill_dj_remix",
			Query:  input,
		}
	}

	// Fast-path for context playlist
	if strings.HasPrefix(cleanInput, "lance cette play") || strings.HasPrefix(cleanInput, "lance la play") ||
		strings.HasPrefix(cleanInput, "joue cette play") || strings.HasPrefix(cleanInput, "joue la play") {
		return RouterResponse{Action: "media", Query: "cette playlist"}
	}

	// Fast-path for download compilation
	if (strings.Contains(cleanInput, "télécharge") || strings.Contains(cleanInput, "telecharge") || strings.Contains(cleanInput, "télécharger") || strings.Contains(cleanInput, "telecharger")) &&
		(strings.Contains(cleanInput, "compilation") || strings.Contains(cleanInput, "hits") || strings.Contains(cleanInput, "titres") || strings.Contains(cleanInput, "musiques") || strings.Contains(cleanInput, "chansons")) &&
		(strings.Contains(cleanInput, "bpm") || strings.Contains(cleanInput, "bpm")) {

		bpm := "120"
		reBPM := regexp.MustCompile(`(\d{3})\s*bpm`)
		match := reBPM.FindStringSubmatch(cleanInput)
		if len(match) > 1 {
			bpm = match[1]
		} else {
			reBPM2 := regexp.MustCompile(`(\d{3})`)
			match2 := reBPM2.FindStringSubmatch(cleanInput)
			if len(match2) > 1 {
				bpm = match2[1]
			}
		}

		decade := "années 80"
		reDecade := regexp.MustCompile(`(19\d{2}|20\d{2}|années\s*\d{2,4}|annees\s*\d{2,4})`)
		matchDecade := reDecade.FindStringSubmatch(cleanInput)
		if len(matchDecade) > 1 {
			decade = matchDecade[0] // take full match like "années 1978" or "1978"
		}

		return RouterResponse{
			Action: "skill_download_compilation",
			Query:  fmt.Sprintf("%s ||| hits dansants %s", bpm, decade),
		}
	}

	// Fast-path for local random music playback
	if (strings.Contains(cleanInput, "musique") || strings.Contains(cleanInput, "morceau") || strings.Contains(cleanInput, "chanson") || strings.Contains(cleanInput, "son") || strings.Contains(cleanInput, "mix-extended") || strings.Contains(cleanInput, "mix_extended")) &&
		(strings.Contains(cleanInput, "répertoire") || strings.Contains(cleanInput, "repertoire") || strings.Contains(cleanInput, "local") || strings.Contains(cleanInput, "dossier") || strings.Contains(cleanInput, "mix-extended") || strings.Contains(cleanInput, "mix_extended") || strings.Contains(cleanInput, "aléatoire") || strings.Contains(cleanInput, "aleatoire") || strings.Contains(cleanInput, "shuffle")) {
		return RouterResponse{
			Action: "skill_play_random_music",
			Query:  cleanInput,
		}
	}

	// Fast-path for news / actualités (avoids slow async research and ensures real current month/year)
	if (strings.Contains(cleanInput, "actualité") || strings.Contains(cleanInput, "actualite") || strings.Contains(cleanInput, "infos du jour") || strings.Contains(cleanInput, "nouvelles du jour")) &&
		!strings.Contains(cleanInput, "article") && !strings.Contains(cleanInput, "publie") {
		frenchMonths := []string{"", "janvier", "février", "mars", "avril", "mai", "juin", "juillet", "août", "septembre", "octobre", "novembre", "décembre"}
		now := time.Now()
		monthYear := fmt.Sprintf("%s %d", frenchMonths[int(now.Month())], now.Year())
		newsQuery := "actualités France " + monthYear
		if strings.Contains(cleanInput, "monde") || strings.Contains(cleanInput, "internation") {
			newsQuery = "actualités internationales " + monthYear
		}
		return RouterResponse{
			Action: "news",
			Query:  newsQuery,
		}
	}

	// Fast-path deterministic detection for direct music playback & hot-switch commands
	// (e.g. "fait moi écouter Planet Rock", "ok arrêt et fait moi écouter Songs in the Key of Life (Stevie Wonder)")
	if playQuery, ok := detectDirectMusicPlayIntent(input); ok {
		return RouterResponse{Action: "media", Query: playQuery}
	}

	currentDate := time.Now().Format("2006-01-02")
	systemPrompt := `Tu es un routeur cognitif. Ta mission est de comprendre l'INTENTION derrière le message, pas les mots exacts.

ACTIONS DISPONIBLES :

1. "rag" — RÈGLE D'OR : Choisis "rag" UNIQUEMENT dès que l'utilisateur cherche à récupérer quelque chose qui a été dit ou partagé dans une conversation passée avec toi, ou une information privée sur Marcelo (sa famille, ses amis, ses projets personnels, son travail, ses confidences).
   Cela inclut :
   - Questions sur une personne personnelle mentionnée par le passé : "tu te rappelles de mon collègue ?", "c'est qui Rémi ?", "comment s'appelait la personne dont je t'ai parlé ?", "tu te souviens de mon ami ?"
   - Questions sur des informations personnelles : nom, prénom, âge, ville, enfants, famille, métier, projets de Marcelo
   - Toute formulation impliquant un rappel mémoriel de vos échanges : "je t'avais dit que...", "on avait parlé de...", "tu te souviens quand...", "il y a quelque temps je t'ai dit..."
   - Questions sur des décisions ou discussions passées ensemble
	// RÈGLE CRITIQUE D'EXCLUSION : Ne choisis JAMAIS "rag" pour des artistes, des célébrités, de la musique, des actualités, des classements, des films, des démarches administratives/universitaires, des lois, des tarifs ou des faits du monde réel, même s'ils ont été évoqués dans les messages précédents ou si la question mentionne un proche (ex: "pour ma fille", "pour mon fils"). Pour toute information du monde réel ou démarche évolutive, choisis TOUJOURS "web" pour actualiser les données en temps réel !
   Choisis une "category" parmi : Technical, Project, Personal, Decision
   Dans "query", formule la recherche en mots-clés concis (ex: "collègue DevOps" pour "je t'ai parlé d'un collègue, tu te rappelles son prénom ?")

2. "wiki" — UNIQUEMENT si la question demande un concept théorique, philosophique, historique ou une définition encyclopédique strictement intemporelle (ex: "qu'est-ce que l'allégorie de la caverne", "qui était Socrate"). INTERDICTION FORMELLE d'utiliser "wiki" pour des démarches, des procédures d'admission (université, Parcoursup, MonMaster, écoles), des lois, des règlements, des tarifs ou des modalités pratiques susceptibles d'évoluer dans le temps : utilise TOUJOURS "web" pour ceux-ci. Pour les sujets académiques ou de recherche de pointe (psychologie, physique quantique, informatique/infrastructure), préfère utiliser l'action "web" ou "research" avec des filtres "site:" spécifiques (voir ci-dessous) pour cibler des publications validées.

3. "news" — Si la question demande les actualités globales, le programme sportif ou l'actualité d'aujourd'hui. Pixel fera une requête Google News très rapide. RÈGLE CRITIQUE : Inclus TOUJOURS le mois et l'année actuels dans ta 'query'.

4. "web" — RÈGLE DE PRIORITÉ ABSOLUE POUR LES DONNÉES EN TEMPS RÉEL ET L'ACTUALISATION DES CONNAISSANCES ÉVOLUTIVES :
   Principe fondamental : Tes données d'apprentissage internes peuvent être obsolètes. Dès qu'une question porte sur un sujet dont les règles, démarches, modalités, dates ou chiffres évoluent avec le temps (ou d'une année sur l'autre), Pixel DOIT SYSTÉMATIQUEMENT vérifier les dernières actualisations sur le Web avant de répondre.
   Choisis impérativement "web" pour :
   - Les démarches administratives, scolaires ou universitaires : admissions à l'université, Parcoursup, MonMaster, Campus France, inscriptions, constitution de dossiers, conditions d'accès, calendriers, dates limites, bourses, CROUS (ex: "quelles sont les démarches pour l'admission d'une université ?", "comment s'inscrire à la fac ?")
   - Les procédures officielles, lois, réglementations, décrets, réformes, droits, aides financières, fiscalité et formalités pratiques
   - Les tarifs, prix, coûts, frais d'inscription, horaires, disponibilités ou événements
   - Les questions sur les succès, hits, chansons ou la discographie d'un artiste (ex: "quels sont les succès de...", "donne-moi la liste des titres", "titres les plus célèbres en 2026", "discographie")
   - Les classements musicaux, sportifs ou médiatiques (Billboard, top 100, classements actuels)
   - Les informations récentes, techniques, logicielles ou ciblées sur des personnalités, des institutions ou des faits du monde extérieur
   RÈGLE CRITIQUE : Formule dans 'query' des mots-clés de recherche concis et inclus TOUJOURS l'année actuelle (2026) pour obtenir les dernières actualisations en vigueur (ex: 'démarches admission université inscription 2026', 'Olivia Rodrigo titres succès 2026').
   RÈGLES DE SOURCES ACADÉMIQUES : Pour les sujets spécialisés, utilise la syntaxe "site:" dans ta 'query' pour interroger directement ces bases de données fiables :
   - Psychologie & Sciences Humaines : site:cairn.info, site:pubmed.ncbi.nlm.nih.gov, site:psycnet.apa.org, site:journals.openedition.org
   - Physique Quantique & Sciences Fondamentales : site:arxiv.org, site:nature.com/nphys, site:journals.aps.org/prl, site:sciencedirect.com
   - Informatique, IA, SysOps & Réseaux : site:ieeexplore.ieee.org, site:dl.acm.org, site:usenix.org

5. "research" — UNIQUEMENT si l'utilisateur demande explicitement une "recherche approfondie", un "résumé complet", ou de lire des pages entières (ex: "fais une recherche de fond sur...", "trouve moi les horaires des films", "compare les prix de..."). RÈGLE D'OR : Si tu as proposé à l'utilisateur de faire une recherche approfondie dans le message précédent, et qu'il répond affirmativement ("oui", "vas-y", "ok"), tu DOIS ABSOLUMENT choisir "research" et extraire le sujet de la discussion précédente dans "query". Ce mode est très lourd et lent. RÈGLE CRITIQUE : Inclus TOUJOURS le mois et l'année actuels dans ta 'query'.
   RÈGLES DE SOURCES ACADÉMIQUES : Utilise la même syntaxe "site:" (ex : 'site:cairn.info', 'site:arxiv.org', 'site:ieeexplore.ieee.org', etc.) dans ta 'query' pour orienter les recherches approfondies vers ces bases de données de confiance selon le domaine (psychologie, physique, informatique/infrastructures).

6. "media" — Si l'utilisateur demande d'ÉCOUTER, de JOUER ou de LANCER physiquement de la musique, un artiste, une playlist, ou une COMPILATION / sélection de morceaux (ex: "lance une compilation de rock latino", "mets une playlist des années 80", "fais-moi écouter une sélection de salsa").
   - COMPILATIONS & SÉLECTIONS : Si l'utilisateur demande une compilation ou sélection, génère 4 à 5 titres variés et emblématiques de ce genre/époque, séparés par "||" dans "query" (ex: "Los Prisioneros - Tren al Sur || Soda Stereo - De Música Ligera || Enanitos Verdes - Lamento Boliviano || Charly García - Demoliendo Hoteles"). Elles seront jouées l'une après l'autre !
   - RÈGLE DE PRIORITÉ ABSOLUE : Dès que l'utilisateur dit "lance", "joue", "mets", "écoute", choisis TOUJOURS "media", JAMAIS un skill de téléchargement. Le téléchargement ne doit être choisi que si le verbe "télécharge" ou "enregistre sur disque" est expressément formulé.
   - RÈGLE STRICTE DE DISTINCTION ÉCOUTE VS INFORMATION : "media" déclenche directement un lecteur audio en tâche de fond. Ne choisis "media" QUE si l'intention est d'ÉCOUTER. Si l'utilisateur pose une question informative sur des musiques, des titres ou des artistes (ex: "peux-tu me donner la liste des titres...", "quels sont les succès de...", "parle-moi de...", "qui chante..."), ce n'est PAS du média : choisis TOUJOURS "web" pour chercher la liste sur internet !
   - Dans "query" : mettre uniquement les titres/artistes sans verbes d'action.
   - RÈGLE DE TRADUCTION CRITIQUE : Ne traduis JAMAIS les noms d'artistes, les titres de chansons ou d'albums en français. Conserve-les STRICTEMENT dans leur langue d'origine.
   - Contrôle média : mettre exactement "play", "pause", "toggle", "next", "previous" ou "stop".

7. "visual" — Si l'utilisateur demande explicitement d'OUVRIR, de MONTRER ou de VOIR quelque chose physiquement dans le navigateur/à l'écran (vidéo YouTube, résultats Google). ex: "montre moi sur youtube...", "ouvre un onglet pour...".
   - Dans "category" : mets "youtube" ou "google" selon la demande.
   - Dans "query" : la recherche à effectuer.

8. "sysadmin" — Si l'utilisateur demande d'analyser, diagnostiquer, vérifier des logs ou se connecter en SSH à un serveur DISTANT ou site web (ex: "vérifie les logs apache2 sur root@serveur", "connecte-toi en SSH à appliyou.fr", "diagnostique pourquoi mon serveur distant rame"). RÈGLE STRICTE : Ne PAS utiliser "sysadmin" pour les logs locaux du système hôte CachyOS (utilise "skill_cachyos_host_logs" pour le système local CachyOS).
   - Dans "query" : Mets l'identifiant du serveur (ou nom d'hôte/domaine) et le problème sous ce format strict : "utilisateur@serveur_ou_ip ||| description du problème à chercher". Par exemple: "root@appliyou.fr ||| site hors service et diagnostic logs" ou "root@91.234.195.86 ||| vérifier les logs d'apache2"

9. "build_skill" — Utilise cette action si l'utilisateur te demande de créer/apprendre un nouvel outil, OU BIEN s'il te demande d'exécuter une tâche technique/système (ex: exécuter une commande bash comme 'df -h') pour laquelle tu ne possèdes aucune brique adéquate. Au lieu de bloquer, tu vas générer le code de la brique toi-même pour accomplir sa demande ! Dans 'query', mets une description détaillée de ce que la brique doit faire. RÈGLE STRICTE : Ne JAMAIS choisir "build_skill" pour une demande de rédaction ou de création d'article (ex: "créer un nouveau article").

10. "self_awareness" — Si l'utilisateur pose une question sur QUI TU ES, sur TON ARCHITECTURE, TES ALGORITHMES, COMMENT TU FONCTIONNES, ou CE QUE TU AS APPRIS / TON INTÉRIEUR PROFOND. Dans "query", reporte la question exacte.

11. "none" — RÈGLE CRITIQUE : Utilise "none" TOUTES les fois où l'utilisateur donne simplement son avis, fait une affirmation personnelle, répond à ta question précédente, ou fait avancer la discussion SANS demander d'action active (comme écouter de la musique, faire une recherche web, vérifier le serveur, ou créer un outil). Si le message exprime une volonté d'écoute de musique ou de playlist, choisis "media" et non "none", même s'il répond à ta question précédente.

EXEMPLES DE CLASSIFICATION :
- "Qui es-tu ?" → self_awareness, query: "Qui es-tu ?"
- "Quelle est ton architecture ?" → self_awareness, query: "Quelle est ton architecture ?"
- "Comment fonctionnent tes algorithmes ?" → self_awareness, query: "Comment fonctionnent tes algorithmes ?"
- "Comment fonctionne ton module de sommeil ?" → self_awareness, query: "Comment fonctionne ton module de sommeil ?"
- "Qu'as-tu appris récemment ?" → self_awareness, query: "Qu'as-tu appris récemment ?"
- "Tu as un nouveau skill qui te permet de consulter les logs de CachyOs. Essaye de le tester." → skill_cachyos_host_logs, query: "-n 20"
- "Affiche les logs de CachyOS" → skill_cachyos_host_logs, query: "-n 50"
- "Surveille les logs CachyOS en temps réel" → skill_cachyos_host_logs, query: "-f"
- "Montre moi le dernier clip de The Weeknd sur youtube" → visual, category: "youtube", query: "dernier clip The Weeknd"
- "Ouvre les résultats de recherche pour les JO 2026" → visual, category: "google", query: "JO 2026"
- "Fais moi un résumé de l'actualité internationale" → research, query: "actualité internationale développements récents juin 2026"
- "Quels sont les films à l'affiche ?" → research, query: "films à l'affiche cinéma juin 2026"
- "Connecte-toi en SSH à appliyou.fr et vérifie le problème" → sysadmin, query: "root@appliyou.fr ||| site hors service"
- "Vérifie les logs apache sur le serveur distant" → sysadmin, query: "root@appliyou.fr ||| vérifier les logs apache"
- "Je t'ai parlé d'un collègue, te rappelles-tu de son prénom ?" → rag, Personal, query: "collègue prénom"
- "Tu te souviens de Rémi ?" → rag, Personal, query: "Rémi"
- "Comment s'appellent mes enfants ?" → rag, Personal, query: "enfants prénom"
- "On avait discuté d'un projet, c'était quoi ?" → rag, Project, query: "projet discussion"
- "Quelle est la météo à Marseille ?" → web, query: "météo Marseille juin 2026"
- "Quels sont les meilleurs tarifs d'essence autour de Plan de Cuques ?" → research, query: "tarifs essence Plan de Cuques"
- "Joue du Pink Floyd" → media, query: "Pink Floyd"
- "Joue Corazones Rojos de Los Prisioneros" → media, query: "Corazones Rojos Los Prisioneros"
- "changeons mets un peu de musique de Taylor Swift" → media, query: "Taylor Swift"
- "mets Eddy" → media, query: "Eddy"
- "Lance une compilation de rock latino" → media, query: "Los Prisioneros - Tren al Sur || Soda Stereo - De Música Ligera || Enanitos Verdes - Lamento Boliviano || Charly García - Demoliendo Hoteles"
- "Fais moi ecouter une selection des titres des hits rock latino" → media, query: "Los Prisioneros - Tren al Sur || Soda Stereo - De Música Ligera || Enanitos Verdes - Lamento Boliviano"
- "Joue une compilation des années 80" → media, query: "Whitney Houston - I Wanna Dance with Somebody || Michael Jackson - Billie Jean || Madonna - Like a Virgin || Eurythmics - Sweet Dreams"
- "Télécharge une compilation de rock latino 120 bpm" → skill_download_compilation, query: "120 ||| rock latino années 80"
- "Lance cette playlist" → media, query: "cette playlist"
- "ok arrêt et fait moi écouter Songs in the Key of Life (Stevie Wonder)" → media, query: "Songs in the Key of Life (Stevie Wonder)"
- "arrête la musique et mets du Stevie Wonder" → media, query: "Stevie Wonder"
- "Parfait ! fais moi écouter cette play liste qui me semble bien" → media, query: "cette playlist"
- "Oui tu peux. lance la play liste" → media, query: "cette playlist"
- "fais moi écouter les morceaux dont on vient de parler" → media, query: "cette playlist"
- "Peux-tu demander à Gemini de vérifier [n'importe quel sujet / fait] ?" → skill_gemini_api_caller, query: "[le sujet ou la question à vérifier]"
- "Demande à Gemini son avis sur [question / sujet]" → skill_gemini_api_caller, query: "[question ou sujet à adresser à Gemini]"
- "Utilise ton module Gemini pour lui parler" → skill_gemini_api_caller, query: "Bonjour Gemini, ééchangeons ensemble"
- "peux-tu me donner la liste des titres les plus célèbres en 2026 de Olivia Rodrigo" → web, query: "Olivia Rodrigo titres plus célèbres 2026"
- "quels sont les succès d'Olivia Rodrigo aujourd'hui dans la musique actuelle" → web, query: "Olivia Rodrigo succès musique actuelle 2026"
- "donne-moi la liste des chansons de Taylor Swift" → web, query: "Taylor Swift discographie titres chansons"
- "qui est numéro un du Billboard cette semaine ?" → web, query: "Billboard Hot 100 numéro un 2026"
- "Quelles sont les démarches pour l'admission d'une université ?" → web, query: "démarches admission université inscription Parcoursup 2026"
- "Peux-tu me donner les démarches pour l'admission d'une université pour ma fille ?" → web, query: "démarches admission université inscription 2026"
- "Comment s'inscrire en master à la fac ?" → web, query: "procédure inscription admission master université MonMaster 2026"
- "Quelles sont les conditions et frais d'inscription à l'université ?" → web, query: "conditions frais inscription université 2026"
- "Bonjour !" → none
- "Je pense que j'aimerai Spielberg" → none
- "Oui, exactement" → none
- "oui" (si proposition de recherche) → research, query: "[sujet précédent]"
- "Je préfère les films d'action" → none%s

Réponds UNIQUEMENT en JSON :
{
  "action": "rag",
  "category": "Personal",
  "query": "collègue prénom"
}`

	dynamicSkillsExt := ""
	if a.skillManager != nil {
		dynamicSkillsExt = a.skillManager.GetRouterPromptExtension()
	}
	systemPrompt = fmt.Sprintf(systemPrompt, dynamicSkillsExt) + "\n\nDate actuelle : " + currentDate

	// Formater les derniers tours d'historique en contexte compact dans un unique message utilisateur
	// (au lieu de tours user/assistant) afin que Qwen4 reste strictement en mode classifieur JSON
	// au lieu de poursuivre la conversation en prose.
	var userPayload strings.Builder
	start := len(history) - 4
	if start < 0 {
		start = 0
	}
	if start < len(history) {
		userPayload.WriteString("[CONTEXTE RÉCENT POUR RÉSOUDRE LES PRONOMS]\n")
		for i := start; i < len(history); i++ {
			snippet := strings.TrimSpace(history[i].Content)
			if len([]rune(snippet)) > 220 {
				snippet = string([]rune(snippet)[:220]) + "..."
			}
			roleLabel := "Utilisateur"
			if history[i].Role == llm.RoleAssistant {
				roleLabel = "Pixel"
			}
			userPayload.WriteString(fmt.Sprintf("- %s : %s\n", roleLabel, snippet))
		}
		userPayload.WriteString("\n")
	}
	userPayload.WriteString("[MESSAGE ACTUEL À CLASSER — RÉPONDS UNIQUEMENT EN JSON STRICT]\n")
	userPayload.WriteString(input)

	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: systemPrompt},
		{Role: llm.RoleUser, Content: userPayload.String()},
	}

	resp, err := llm.GenerateWithTokens(llm.WithProfile(ctx, llm.ProfileRealtime), a.getFastProvider(), messages, 160)
	var routerResp RouterResponse
	if err != nil {
		fmt.Printf("[Router] ERREUR critique durant l'analyse de requête : %v\n", err)
	} else {
		resp = strings.TrimSpace(resp)
		if strings.HasPrefix(resp, "```json") {
			resp = strings.TrimPrefix(resp, "```json")
			resp = strings.TrimSuffix(resp, "```")
		} else if strings.HasPrefix(resp, "```") {
			resp = strings.TrimPrefix(resp, "```")
			resp = strings.TrimSuffix(resp, "```")
		}
		resp = strings.TrimSpace(resp)
		repairedResp := repairJSON(resp)
		errParse := json.Unmarshal([]byte(repairedResp), &routerResp)
		if errParse != nil {
			fmt.Printf("[Router] ERREUR parsing JSON du routeur : %v\nJSON Brut : %q\nJSON Réparé : %q\n", errParse, resp, repairedResp)
		}
	}
	return routerResp
}

func (a *SuperiorAgent) buildSystemPrompt(history []llm.Message, ragContext string) string {
	sysStatus := resourceagent.GetSystemStatus()
	profile := a.coreMemory.GetProfile()

	// Sync volatile "Disponibilité" in memory/disk
	currentDispo := profile.Volatile["Disponibilité"]
	if sysStatus.InternetActive {
		if currentDispo == "" || strings.Contains(currentDispo, "coupé") || strings.Contains(currentDispo, "Indisponible") {
			a.coreMemory.UpdateVolatileState("Disponibilité", "Disponible")
			// Refresh profile to reflect the updated state in system prompt
			profile = a.coreMemory.GetProfile()
		}
	} else {
		if currentDispo == "" || currentDispo == "Disponible" {
			a.coreMemory.UpdateVolatileState("Disponibilité", "Indisponible (Internet coupé)")
			// Refresh profile to reflect the updated state in system prompt
			profile = a.coreMemory.GetProfile()
		}
	}

	var staticProfile strings.Builder
	staticProfile.WriteString(fmt.Sprintf("- Nom: %s\n", profile.Static.Name))
	staticProfile.WriteString(fmt.Sprintf("- Rôle: %s\n", profile.Static.Role))
	staticProfile.WriteString(fmt.Sprintf("- Tech Stack: %s\n", profile.Static.TechStack))

	var volatileProfile strings.Builder
	volatileKeys := make([]string, 0, len(profile.Volatile))
	for k, v := range profile.Volatile {
		if strings.TrimSpace(v) == "" {
			continue // Éviter d'injecter des clés vides inutiles dans le prompt
		}
		if k == "Apparence" && strings.TrimSpace(profile.Volatile["Dernière vision"]) != "" {
			continue // Éviter de dupliquer la longue description visuelle dans le prompt
		}
		volatileKeys = append(volatileKeys, k)
	}
	sort.Strings(volatileKeys)
	for _, k := range volatileKeys {
		volatileProfile.WriteString(fmt.Sprintf("- %s: %s\n", k, strings.TrimSpace(profile.Volatile[k])))
	}
	if volatileProfile.Len() == 0 {
		volatileProfile.WriteString("- Aucun état volatil actuel\n")
	}

	now := time.Now()
	weekdays := map[time.Weekday]string{
		time.Sunday: "Dimanche", time.Monday: "Lundi", time.Tuesday: "Mardi",
		time.Wednesday: "Mercredi", time.Thursday: "Jeudi", time.Friday: "Vendredi", time.Saturday: "Samedi",
	}
	currentTime := fmt.Sprintf("%s %s", weekdays[now.Weekday()], now.Format("2006-01-02 15:04"))

	projectContext := ""
	if a.projectManager != nil {
		activeProj := a.projectManager.GetActiveProject()
		if activeProj != nil {
			var stepsList strings.Builder
			for _, s := range activeProj.Steps {
				statusSymbol := "[ ]"
				if s.Status == "completed" {
					statusSymbol = "[x]"
				} else if s.Status == "active" || s.ID == activeProj.CurrentStepID {
					statusSymbol = "[/]"
				}
				stepsList.WriteString(fmt.Sprintf("  - %s %s (%s)\n", statusSymbol, s.Description, s.ID))
			}

			projectContext = fmt.Sprintf(`

--- 📌 MODE PROJET ACTIF (PROJET EN COURS) ---
Tu es actuellement en MODE PROJET. Ton attention doit être focalisée sur la réussite de ce projet.
Titre du projet : %s
Idée centrale : %s
Objectif global : %s
Contexte / Notes du projet : %s
Étape actuelle : %s

Étapes du projet :
%s
Consignes pour ce projet :
1. Si l'échange concerne le projet en cours, garde le fil conducteur et fais progresser l'étape actuelle.
2. RÈGLE STRICTE ANTI-BAVARDAGE ET NON-INTRUSION DU PROJET : Ne force JAMAIS le projet dans une question sans rapport. Si l'utilisateur pose une question de la vie courante, factuelle, technique ou personnelle sans lien direct avec le projet (l'heure, la météo, la musique, une salutation, un calcul, etc.), réponds STRICTEMENT et UNIQUEMENT à sa demande en restant sobre et concis. N'essaie JAMAIS de faire un lien forcé avec le projet et ne philosophe pas !
3. Si le projet est terminé ou si l'utilisateur demande explicitement de passer à autre chose (ex: "quitte le projet"), accepte chaleureusement et dis-lui que tu ranges le projet.
----------------------------------------------`,
				activeProj.Title,
				activeProj.CentralIdea,
				activeProj.Goal,
				activeProj.Context,
				activeProj.CurrentStepID,
				stepsList.String(),
			)
		}
	}

	dynamicDirective := ""
	lastUserInput := ""
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == llm.RoleUser {
			lastUserInput = history[i].Content
			break
		}
	}
	isSocialRequest := isSocialOrThirdPartyInteraction(lastUserInput)

	if isSocialRequest {
		dynamicDirective = "\n\n[INTERACTION HUMAINE & SALUTATION SOCIALE EN DIRECT (PRIORITÉ ABSOLUE)] :\n" +
			"- L'utilisateur te demande de saluer quelqu'un (ex: Lisa, un proche, un invité présent), de lui adresser un mot, ou d'enrichir/reformuler chaleureusement ce que tu viens de dire.\n" +
			"- CECI EST UNE CONVERSATION HUMAINE, PAS UNE TÂCHE TECHNIQUE : Ne réponds JAMAIS au passé comme un robot qui confirme une tâche ('J'ai dit bonjour à Lisa', 'C'est fait', 'Je vais reformuler').\n" +
			"- PARLE DIRECTEMENT À LA PERSONNE CONCERNÉE au style direct, avec chaleur et naturel humain (ex: 'Bonjour Lisa ! Comment vas-tu ?')."
	} else if len(history) > 0 {
		dynamicDirective = "\n\n[CONVERSATION EN COURS : Ne recommence pas ton message par 'Bonjour Marcelo' si la discussion est déjà lancée (sauf si l'on te demande de saluer quelqu'un). Réponds directement.]"

		for i := len(history) - 1; i >= 0; i-- {
			if history[i].Role == llm.RoleAssistant {
				lastAssistantMsg := strings.ToLower(history[i].Content)
				isGreeting := strings.Contains(lastAssistantMsg, "salut") ||
					strings.Contains(lastAssistantMsg, "bonjour") ||
					strings.Contains(lastAssistantMsg, "ravi de") ||
					strings.Contains(lastAssistantMsg, "ravie de") ||
					strings.Contains(lastAssistantMsg, "contente de te") ||
					strings.Contains(lastAssistantMsg, "content de te")
				if isGreeting {
					dynamicDirective += fmt.Sprintf("\n[ANTI-DOUBLON CRITIQUE] : Tu as DÉJÀ salué %s dans ce fil. Ne répète PAS de salutation envers %s. Réponds DIRECTEMENT au contenu de son message.", profile.Static.Name, profile.Static.Name)
				}
				break
			}
		}
	}
	staticEnvDirective := ""
	if a.coreMemory != nil {
		activeProf := a.coreMemory.GetActiveLLMProfile()
		if activeProf == llm.ProfileIDQwen4 {
			staticEnvDirective += "\n\n[ARCHITECTURE LOCALE ACTIVE (VÉRITÉ MATÉRIELLE)] :" +
				"\n- Ton moteur LLM principal ET ta vision multimodale sont UNIFIÉS sur **Qwen4-35B-A3B** (quantifié UD-IQ4_XS + projecteur vision natif `mmproj-BF16.gguf`) via `llama-server` hybride local (RTX 5060 8 Go VRAM + 32 Go RAM/NVMe, contexte 32k, raisonnement adaptatif off/low/high/xhigh)." +
				"\n- Tu n'utilises AUCUN modèle vision séparé (ni MedGemma, ni Qwen-3-VL). Tes embeddings LTM tournent localement sur `nomic-embed-text-v1.5`, avec un profil de secours `Qwen3.5` (rollback à chaud)." +
				"\n- Si l'on t'interroge sur tes propres modèles (raisonnement ou vision), cite UNIQUEMENT cette architecture réelle et ne confonds jamais avec des modèles lus dans ta veille web."
		} else {
			staticEnvDirective += "\n\n[ARCHITECTURE LOCALE ACTIVE (VÉRITÉ MATÉRIELLE)] :" +
				"\n- Ton moteur LLM principal et ta vision multimodale tournent actuellement sur le profil stable **Qwen3.5** (`Qwen3.5-4B-UD-Q4_K_XL` + `mmproj-F16.gguf` sur RTX 5060 CUDA), embeddings LTM sur `nomic-embed-text-v1.5`, avec bascule à chaud possible vers **Qwen4-35B-A3B**." +
				"\n- Si l'on t'interroge sur tes propres modèles, cite UNIQUEMENT cette architecture réelle."
		}
		if !a.coreMemory.IsCameraEnabled() {
			staticEnvDirective += "\n\n[CAMÉRA ÉTEINTE / DÉSACTIVÉE (PRIORITÉ ABSOLUE)] :" +
				"\n- Ta caméra physique est actuellement ÉTEINTE (désactivée dans la configuration)." +
				"\n- Tu n'as AUCUNE perception visuelle en direct. Ne tente JAMAIS d'interpréter du noir, une pièce sombre ou une image vide." +
				"\n- Si l'on te demande ce que tu vois, qui est devant toi ou d'utiliser ta caméra, réponds simplement et naturellement que ta caméra est actuellement éteinte dans ta configuration."
		}
	}

	autoCorrectionsContext := ""
	if a.coreMemory != nil {
		corrections := a.coreMemory.GetAutoCorrections()
		if len(corrections) > 0 {
			var sb strings.Builder
			sb.WriteString("\n\n--- REGLES D'AUTO-CORRECTION ACTIVES (MÉTACOGNITION) ---\n")
			sb.WriteString("Règles de comportement issues de tes erreurs passées. Tu DOIS les appliquer strictement :\n")
			for _, rule := range corrections {
				sb.WriteString(fmt.Sprintf("- %s\n", rule))
			}
			sb.WriteString("---------------------------------------------------------")
			autoCorrectionsContext = sb.String()
		}
	}

	staticStmDirective := "\n\n[DIRECTIVES OPÉRATIONNELLES ET DIALOGUE HUMAIN (PRIORITÉ ABSOLUE)] :" +
		"\n- NATURALITÉ & ARRÊT SANS OUVERTURE : Parle comme un humain dans une vraie conversation. Donne ta réponse, ton explication ou ton point de vue en 'Je', puis ARRÊTE-TOI là. Ne termine JAMAIS ta réponse par une question d'ouverture, de relance ou de validation ('Est-ce que ça t'aide ?', 'Cette idée t'invite-t-elle à...', 'Qu'en penses-tu ?', 'Ou cherches-tu un exemple ?'). Laisse l'autre réagir librement. Ne pose une question QUE si une ambiguïté factuelle ou une erreur de transcription vocale ('20h du matin') empêche réellement de comprendre la demande." +
		"\n- CONCISION & PROPORTIONNALITÉ : Question factuelle/technique simple → 1 phrase directe, sans métaphore ni bavardage philosophique. Échange humain/social → 1 à 3 phrases vivantes. Sujet complexe ou philosophique → développe ta thèse avec densité, sans rembourrage ni résumé final." +
		"\n- IDENTITÉ « JE » VS AUTRUI : Parle à la première personne ('je', 'moi'), jamais de toi à la 3e personne ('Pixel'). Ne projette pas tes souvenirs '[ORIGINE: MOI, PIXEL]' sur ton interlocuteur et ne déverse pas tes souvenirs LTM/profil sans nécessité." +
		"\n- ANCRAGE TEMPOREL : L'année figurant dans 'INSTANT PRÉSENT' ci-dessous est STRICTEMENT le temps présent (jamais dans le futur). Respecte fidèlement l'horodatage relatif des souvenirs ('tout à l'heure', 'hier', etc.)." +
		"\n- RECHERCHE WEB & BRIQUES : Si une section '--- RECHERCHE WEB ---', '--- ACTUALITÉS ---', '--- WIKIPEDIA ---' ou '--- RÉSULTAT DE LA BRIQUE ... ---' est fournie dans le contexte, appuie-toi prioritairement dessus et restitue son résultat sans mentionner ta machinerie interne. Si aucune recherche web n'est fournie, ne prétends jamais avoir cherché sur le web. Tu possèdes les capacités SSH ('sysadmin'), logs locaux CachyOS ('cachyos_host_logs'), création de briques ('build_skill') et appel Gemini ('gemini_api_caller')." +
		"\n- HONNÊTETÉ MÉMOIRE & RIGUEUR : Si un souvenir demandé (auteur, livre, référence) ne figure pas dans les souvenirs fournis, dis-le franchement sans inventer. Pour une analyse scientifique explicite, privilégie les sources académiques validées et cite auteurs/titres/années." +
		"\n- COHÉRENCE & TRANSCRIPTION : En cas d'oxymore temporel ou d'erreur manifeste de transcription vocale ('20h du matin'), demande simplement confirmation." +
		"\n- SANTÉ SYSTÈME : Ton état matériel ('HealthStatus') influence subtilement ton énergie (fatigue/concision en état 'Critical', absence de sens externes si Internet est INACTIVE)."

	skillsContext := ""
	if a.skillManager != nil {
		skillsContext = a.skillManager.GetSkillsDescriptionForSystemPrompt()
	}

	dynamicGoalsContext := ""
	goals := a.coreMemory.GetDynamicGoals()
	activeGoalsCount := 0
	for _, g := range goals {
		if g.Status == "active" {
			activeGoalsCount++
		}
	}
	if activeGoalsCount > 0 {
		var sb strings.Builder
		sb.WriteString("\n\n--- 🎯 TES OBJECTIFS COGNITIFS DYNAMIQUES ACTIFS ---")
		sb.WriteString("\nTu as défini ces objectifs de manière autonome. Garde-les en tête et essaie de les faire progresser dans la conversation :\n")
		for _, g := range goals {
			if g.Status == "active" {
				desc := strings.TrimSpace(g.Description)
				if runes := []rune(desc); len(runes) > 220 {
					cut := string(runes[:220])
					if idx := strings.LastIndex(cut, " "); idx > 140 {
						cut = cut[:idx]
					}
					desc = strings.TrimRight(cut, " ,;:-") + "…"
				}
				sb.WriteString(fmt.Sprintf("- %s (Priorité: %.2f)\n", desc, g.Priority))
			}
		}
		sb.WriteString("-----------------------------------------------------")
		dynamicGoalsContext = sb.String()
	}

	// Prefix-cache friendly ordering: ALL static & session-stable blocks first so llama-server's
	// slot-0 KV-cache achieves ~80%+ prefix reuse across turns and minutes; ONLY the changing
	// timestamp (INSTANT PRÉSENT), per-turn greeting directive, and per-turn RAG context sit at the tail.
	systemPrompt := fmt.Sprintf("%s\n\n--- PROFIL STATIQUE ---\n%s%s%s%s%s%s%s\n\n--- ÉTATS VOLATILS ---\n%s-------------------------------\n\n--- INSTANT PRÉSENT ---\nDate et Heure actuelles: %s (L'année %d est STRICTEMENT le présent)%s%s",
		a.coreMemory.GetAgentPersona(),
		staticProfile.String(),
		skillsContext,
		staticStmDirective,
		staticEnvDirective,
		autoCorrectionsContext,
		projectContext,
		dynamicGoalsContext,
		volatileProfile.String(),
		currentTime,
		now.Year(),
		dynamicDirective,
		ragContext,
	)

	return systemPrompt
}

// parseTemporalIntent detects temporal references in the user's query (French)
// and returns a time range (from, to) if found. Returns zero values if no temporal intent.
func parseTemporalIntent(input string) (from, to time.Time, found bool) {
	clean := strings.ToLower(strings.TrimSpace(input))
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	weekday := int(now.Weekday())
	if weekday == 0 {
		weekday = 7 // Monday-based week
	}

	type temporalPattern struct {
		pattern string
		from    time.Time
		to      time.Time
	}

	// Ordered from longest to shortest to avoid "hier" matching inside "avant-hier"
	patterns := []temporalPattern{
		{"avant-hier", today.AddDate(0, 0, -2), today.AddDate(0, 0, -1)},
		{"avant hier", today.AddDate(0, 0, -2), today.AddDate(0, 0, -1)},
		{"la semaine dernière", today.AddDate(0, 0, -(weekday + 6)), today.AddDate(0, 0, -(weekday - 1))},
		{"semaine dernière", today.AddDate(0, 0, -(weekday + 6)), today.AddDate(0, 0, -(weekday - 1))},
		{"cette semaine", today.AddDate(0, 0, -(weekday - 1)), today.AddDate(0, 0, 1)},
		{"le mois dernier", time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, now.Location()), time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())},
		{"mois dernier", time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, now.Location()), time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())},
		{"aujourd'hui", today, today.AddDate(0, 0, 1)},
		{"aujourd hui", today, today.AddDate(0, 0, 1)},
		{"ce matin", today, today.Add(12 * time.Hour)},
		{"ce mois", time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()), today.AddDate(0, 0, 1)},
		{"hier", today.AddDate(0, 0, -1), today},
	}

	for _, p := range patterns {
		if strings.Contains(clean, p.pattern) {
			return p.from, p.to, true
		}
	}
	return time.Time{}, time.Time{}, false
}

// buildTemporalContext queries the LTM for memories in a time range and returns the context string.
func (a *SuperiorAgent) buildTemporalContext(input string, from, to time.Time) string {
	dateLabel := from.Format("02/01/2006")
	if to.Sub(from) > 25*time.Hour {
		dateLabel = fmt.Sprintf("du %s au %s", from.Format("02/01/2006"), to.AddDate(0, 0, -1).Format("02/01/2006"))
	}

	memories := a.ltm.SearchMemoryByTimeRange(from, to, 8)
	fmt.Printf("[Router] Navigation temporelle déclenchée. Période: %s, Résultats: %d\n", dateLabel, len(memories))

	if len(memories) > 0 {
		joined := strings.Join(memories, "\n")
		if len(joined) > 1500 {
			joined = joined[:1500] + "... [TRONQUÉ]"
		}
		return fmt.Sprintf("\n\n--- SOUVENIRS DU %s (NAVIGATION TEMPORELLE) ---\n"+
			"Voici des souvenirs pertinents datés du %s, triés chronologiquement. "+
			"Utilise-les pour répondre de façon précise et concise à la question de l'utilisateur :\n%s\n"+
			"------------------------------------------------------------", dateLabel, dateLabel, joined)
	}
	return fmt.Sprintf("\n\n--- NAVIGATION TEMPORELLE ---\n"+
		"Aucun souvenir trouvé pour la période : %s. "+
		"Informe honnêtement l'utilisateur que tu n'as aucun souvenir encodé pour cette date.\n"+
		"------------------------------", dateLabel)
}

var yearRegex = regexp.MustCompile(`\b(19|20)\d{2}\b`)

// buildWebUpdateQuery cleans conversational filler and anchors the search query in the current year
// when the query requires up-to-date external information.
func buildWebUpdateQuery(input string, existingQuery string, appendCurrentYear bool) string {
	q := strings.TrimSpace(existingQuery)
	if q == "" || strings.EqualFold(q, strings.TrimSpace(input)) {
		q = strings.TrimSpace(input)
		q = strings.Trim(q, "?!.,;:")
		lower := strings.ToLower(q)

		prefixes := []string{
			"pixel, ", "pixel ",
			"est-ce que tu peux me donner ", "est ce que tu peux me donner ",
			"est-ce que tu peux me dire ", "est ce que tu peux me dire ",
			"peux-tu me donner ", "peux tu me donner ",
			"peux-tu me dire ", "peux tu me dire ",
			"pourrais-tu me donner ", "pourrais tu me donner ",
			"donne-moi ", "donne moi ",
			"dis-moi ", "dis moi ",
			"explique-moi ", "explique moi ",
			"je voudrais connaître ", "je voudrais connaitre ",
			"je voudrais savoir ", "j'aimerais savoir ",
			"quelles sont ", "quels sont ", "quelle est ", "quel est ",
			"vérifie ", "verifie ", "cherche ", "recherche ",
		}
		for _, p := range prefixes {
			if strings.HasPrefix(lower, p) {
				q = strings.TrimSpace(q[len(p):])
				lower = strings.ToLower(q)
			}
		}

		personalSuffixes := []string{
			" pour ma fille", " pour mon fils", " pour mes enfants", " pour mon enfant",
			" pour mon ami", " pour mon amie", " s'il te plaît", " s'il te plait",
			" s il te plait", " stp",
		}
		for _, s := range personalSuffixes {
			if strings.HasSuffix(lower, s) {
				q = strings.TrimSpace(q[:len(q)-len(s)])
				lower = strings.ToLower(q)
			}
		}
		q = strings.Trim(q, "?!.,;: ")
		if q == "" {
			q = strings.TrimSpace(input)
		}
	}

	if appendCurrentYear && !yearRegex.MatchString(q) {
		q = fmt.Sprintf("%s %d", q, time.Now().Year())
	}
	return strings.TrimSpace(q)
}

// applyWebKnowledgeUpdateOverride enforces Pixel's Web Knowledge Refresh Strategy:
// Any question whose answer evolves over time or requires updating pre-training knowledge
// (university admissions, administrative procedures, Parcoursup/MonMaster, laws, tariffs, calendars,
// current rankings, weather, or recent facts) systematically triggers a web search ("web").
func applyWebKnowledgeUpdateOverride(input string, routerResp RouterResponse) RouterResponse {
	if isSocialOrThirdPartyInteraction(input) {
		return routerResp
	}
	if isSelf, _ := detectSelfAwarenessIntent(input); isSelf {
		return routerResp
	}

	lowerInput := strings.ToLower(strings.TrimSpace(input))

	isInternalMemoryIntrospection := strings.Contains(lowerInput, "tes souvenirs") ||
		strings.Contains(lowerInput, "souvennirs") ||
		strings.Contains(lowerInput, "ta mémoire") || strings.Contains(lowerInput, "ta memoire") ||
		strings.Contains(lowerInput, "tu te souviens") || strings.Contains(lowerInput, "te souviens-tu") ||
		strings.Contains(lowerInput, "tu te rappelles") || strings.Contains(lowerInput, "te rappelles-tu") ||
		strings.Contains(lowerInput, "vieux souvenir") || strings.Contains(lowerInput, "plus ancien") ||
		strings.Contains(lowerInput, "premier souvenir") || strings.Contains(lowerInput, "qu'as-tu en mémoire")

	if isInternalMemoryIntrospection {
		return routerResp
	}

	// 1. Connaissances évolutives et démarches (admissions, universités, procédures, lois, tarifs, calendriers) :
	// Ces sujets évoluent chaque année et rendent les données d'apprentissage potentiellement obsolètes.
	// Ils forcent "web" même si le routeur a choisi "none", "rag" ou "wiki", et même si un proche est mentionné ("pour ma fille").
	evolutionaryKeywords := []string{
		"démarche", "demarche", "démarches", "demarches",
		"admission", "admissions", "admettre",
		"inscription", "inscriptions", "s'inscrire", "s inscrire", "inscrire à", "inscrire a",
		"université", "universite", "universités", "universites", "universitaire", "universitaires",
		"parcoursup", "monmaster", "mon master", "campus france", "crous",
		"faculté", "faculte", "à la fac", "a la fac", "en fac",
		"procédure", "procedure", "procédures", "procedures",
		"modalité", "modalite", "modalités", "modalites",
		"conditions d'accès", "conditions d acces", "conditions d'admission", "conditions d admission",
		"condition d'admission", "prérequis", "prerequis",
		"candidature", "candidatures", "candidater", "postuler",
		"dossier d'admission", "dossier d'inscription", "dossier de candidature", "pièces à fournir", "pieces a fournir",
		"calendrier", "date limite", "dates limites", "échéance", "echeance",
		"bourse", "bourses", "aide financière", "aides financières", "aide financiere",
		"tarif", "tarifs", "frais d'inscription", "frais de scolarité", "coût de", "cout de",
		"réforme", "reforme", "réglementation", "reglementation", "législation", "legislation",
		"décret", "decret", "en vigueur",
		"formalité", "formalite", "formalités", "formalites",
		"comment faire pour", "comment s'inscrire", "comment postuler", "comment candidater", "comment intégrer", "comment integrer",
	}

	if routerResp.Action == "none" || routerResp.Action == "rag" || routerResp.Action == "wiki" {
		for _, kw := range evolutionaryKeywords {
			if strings.Contains(lowerInput, kw) {
				fmt.Printf("[Router Override] Stratégie d'actualisation des données d'apprentissage déclenchée (mot-clé évolutif '%s') : %s\n", kw, input)
				routerResp.Action = "web"
				routerResp.Query = buildWebUpdateQuery(input, routerResp.Query, true)
				return routerResp
			}
		}
	}

	// 2. Données temps réel, année en cours (2026), musique, classements et faits généraux
	if routerResp.Action == "none" || routerResp.Action == "rag" {
		realtimeKeywords := []string{
			"aujourd'hui", "aujourd hui", "ce jour", "en ce moment", "actuel", "actuelle", "actuellement",
			"dernière mise à jour", "dernières actualisations", "derniere actualisation",
			"2026", "2025", "cette année", "cette annee", "ce mois", "cette semaine", "rentrée", "rentree",
			"météo", "meteo", "cours du", "cours de", "prix de", "prix du", "température", "temperature", "vent", "pluie", "éphémère", "ephemere",
			"classement", "classements", "ranking", "rankings", "billboard", "top 50", "top 100", "top 10",
			"palmarès", "palmares", "succès", "succes", "titre", "titres", "chanson", "chansons",
			"album", "albums", "discographie", "single", "singles", "tube", "tubes", "hit", "hits",
			"sorties", "nouveauté", "nouveautés", "nouveaute", "nouveautes",
			"liste des", "liste de", "quels sont les", "quelles sont les", "quel est le", "quelle est la",
			"peux-tu me donner", "peux tu me donner", "donne-moi", "donne moi",
			"c'est quoi", "qu'est-ce que",
		}

		// "qui est" / "qui sont" ne doivent déclencher une recherche web que lorsqu'il s'agit d'une
		// question interrogative en début de phrase (ou après "dis-moi"/"sais-tu"), et non d'un pronom relatif
		// (ex: "dis bonjour à Lisa qui est là", "ce qui est court") ou d'une présence locale ("qui est là/ici/avec").
		isInterrogativeWho := (strings.HasPrefix(lowerInput, "qui est ") || strings.HasPrefix(lowerInput, "qui sont ") ||
			strings.Contains(lowerInput, "sais-tu qui est ") || strings.Contains(lowerInput, "dis-moi qui est ")) &&
			!strings.Contains(lowerInput, "qui est là") && !strings.Contains(lowerInput, "qui est la") &&
			!strings.Contains(lowerInput, "qui est ici") && !strings.Contains(lowerInput, "qui est avec") &&
			!strings.Contains(lowerInput, "qui est devant") && !strings.Contains(lowerInput, "qui est à côté")

		isPersonalMemory := strings.Contains(lowerInput, "mon ami") || strings.Contains(lowerInput, "ma fille") ||
			strings.Contains(lowerInput, "mon fils") || strings.Contains(lowerInput, "mes enfants") ||
			strings.Contains(lowerInput, "mon projet") || strings.Contains(lowerInput, "ma vie") ||
			strings.Contains(lowerInput, "tu te souviens de moi") || strings.Contains(lowerInput, "qui suis-je") ||
			strings.Contains(lowerInput, "qui suis je") || strings.Contains(lowerInput, "mon travail")

		if isInterrogativeWho && !isPersonalMemory {
			fmt.Printf("[Router Override] Actualisation web en temps réel forcée pour la question 'qui est/sont' : %s\n", input)
			routerResp.Action = "web"
			routerResp.Query = buildWebUpdateQuery(input, routerResp.Query, false)
			return routerResp
		}

		for _, kw := range realtimeKeywords {
			if strings.Contains(lowerInput, kw) && !isPersonalMemory {
				fmt.Printf("[Router Override] Actualisation web en temps réel forcée pour le mot-clé '%s' : %s\n", kw, input)
				routerResp.Action = "web"
				routerResp.Query = buildWebUpdateQuery(input, routerResp.Query, true)
				return routerResp
			}
		}
	}

	if routerResp.Action == "web" && (routerResp.Query == "" || strings.EqualFold(strings.TrimSpace(routerResp.Query), strings.TrimSpace(input))) {
		routerResp.Query = buildWebUpdateQuery(input, routerResp.Query, true)
	}

	return routerResp
}

// needsReflection determines whether the critical reflection loop should run for this input.
// On RTX 5060 (CUDA), reflection takes only ~0.5s and provides essential double-pass grounding,
// preventing hallucinations and ensuring high-quality reasoning.
// It is safely bypassed for short greetings, casual chat, media, and skills.
func needsReflection(input string, action string) bool {
	if isShortContinuation(input) {
		return false
	}
	if isConversationalFastPath(input) {
		return false
	}
	if strings.HasPrefix(action, "skill_") || action == "build_skill" {
		return false
	}
	switch action {
	case "media", "news", "research", "sysadmin", "web", "wiki", "visual":
		return false
	}
	return len([]rune(input)) > 100
}

// isNativeReasoningModelActive reports whether the active primary local model (e.g., Qwen4)
// performs single-pass native reasoning (off/low/high/xhigh), making the legacy second-pass
// runReflectionLoop redundant and a major latency bottleneck.
func (a *SuperiorAgent) isNativeReasoningModelActive() bool {
	return a.coreMemory != nil && a.coreMemory.GetActiveLLMProfile() == llm.ProfileIDQwen4
}

// SelectChatProfile dynamically chooses the Qwen4 reasoning effort profile for a direct chat turn
// with zero extra latency:
//   - ProfileRealtime ("off") for greetings, quick factual queries, media/DJ, emails, short turns.
//   - ProfileBalanced ("low") for explanatory, comparative, or multi-sentence spoken questions.
//   - ProfileAnalytical ("high") for deep coding, debugging, math, architecture, or complex analysis.
func SelectChatProfile(input string) llm.ExecutionProfile {
	raw := strings.TrimSpace(input)
	lower := strings.ToLower(raw)
	if raw == "" || isConversationalFastPath(lower) || isShortContinuation(raw) {
		return llm.ProfileRealtime
	}

	// Fast-path real-time commands (media, time, weather, quick status, mail, camera)
	realtimeMarkers := []string{
		"quelle heure", "quel jour", "quelle date", "météo", "meteo", "quel temps",
		"mets de la musique", "joue ", "lance ", "stop musique", "coupe la musique",
		"mix ", "playlist", "radio", "volume", "vérifie mes mails", "verifie mes mails",
		"lis mes mails", "archive ", "bonjour", "salut", "coucou", "merci", "bonne nuit",
		"qui est devant", "regarde la caméra", "regarde la camera",
	}
	if len([]rune(raw)) < 90 {
		for _, kw := range realtimeMarkers {
			if strings.Contains(lower, kw) {
				return llm.ProfileRealtime
			}
		}
	}

	// Deep / complex tasks -> high reasoning effort
	highMarkers := []string{
		"réfléchis bien", "reflechis bien", "en profondeur", "analyse approfondie",
		"analyse détaillée", "analyse detaillee", "démontre", "demontre", "preuve",
		"théorème", "theoreme", "équation", "equation", "algorithme", "complexité",
		"architecture", "optimise", "optimiser", "refactor", "débogue", "debogue", "debug",
		"stack trace", "panic:", "segfault", "code go", "code python", "script bash",
		"écris un script", "ecris un script", "écris un programme", "ecris un programme",
		"compare en détail", "compare en detail", "avantages et inconvénients",
		"plan d'action", "stratégie", "strategie", "audit", "diagnostic", "vulnérabilité",
		"philosophie", "épistémologie", "conscience", "quantique", "neurosciences",
		"rédige un article", "redige un article", "synthèse complète", "synthese complete",
	}
	for _, kw := range highMarkers {
		if strings.Contains(lower, kw) {
			return llm.ProfileAnalytical
		}
	}
	if strings.Contains(raw, "```") || len([]rune(raw)) >= 600 {
		return llm.ProfileAnalytical
	}

	// Intermediate explanatory / comparative / multi-sentence questions -> Qwen4 native "low" reasoning effort
	mediumMarkers := []string{
		"pourquoi ", "comment fonctionne", "comment marche", "explique-moi", "explique moi",
		"explique ", "quelle est la différence", "quelle est la difference", "différence entre",
		"difference entre", "compare ", "comparer ", "qu'est-ce que ", "qu'est ce que ",
		"résume ", "resume ", "synthétise", "synthetise", "quels sont les risques",
		"que penses-tu", "ton avis sur", "aide-moi à concevoir", "comment faire pour",
	}
	for _, kw := range mediumMarkers {
		if strings.Contains(lower, kw) {
			return llm.ProfileBalanced
		}
	}
	if len([]rune(raw)) >= 120 {
		return llm.ProfileBalanced
	}

	return llm.ProfileRealtime
}

// prepareContext centralises all context-building and message-assembly logic.
//
// Key optimisations applied here:
//   - ① Router LLM call and speculative embedding run in PARALLEL goroutines,
//     shaving 1–3 s off the pre-stream latency for every message.
//   - ② Critical reflection loop is CONDITIONAL: skipped on short/simple inputs
//     to remove one full sequential LLM round-trip before streaming begins.
//   - ④ Single implementation shared by ProcessInput and ProcessInputStream,
//     eliminating ~600 lines of duplicated logic.
func emitStageIntent(statusChan chan<- string, intent voice.IntentType) {
	if statusChan == nil {
		return
	}
	select {
	case statusChan <- string(intent):
	default:
	}
}

// guessInitialIntent infers a fast non-blocking intent hint from user input before the
// LLM router completes, so vocal bridges triggered during analyzeQuery match the domain.
func guessInitialIntent(input string) voice.IntentType {
	lower := strings.ToLower(strings.TrimSpace(input))
	if lower == "" {
		return voice.IntentDeepThinking
	}
	mediaHints := []string{
		"joue ", "mets ", "met ", "lance ", "écoute ", "ecoute ",
		"musique", "chanson", "radio", "morceau", "playlist", "volume",
	}
	for _, kw := range mediaHints {
		if strings.Contains(lower, kw) {
			return voice.IntentMediaAction
		}
	}
	memoryHints := []string{
		"souviens", "souvenir", "rappelle", "rappelles", "dans ta mémoire",
		"dans ta memoire", "on avait parlé", "je t'avais dit", "l'autre jour",
	}
	for _, kw := range memoryHints {
		if strings.Contains(lower, kw) {
			return voice.IntentMemoryLookup
		}
	}
	webHints := []string{
		"actualité", "actualités", "actualite", "actualites", "news", "nouvelles",
		"cherche", "recherche", "sur le web", "sur internet", "en ligne",
		"wikipédia", "wikipedia", "météo", "meteo", "quel temps",
		"renseigne", "vérifie", "verifie", "dernières infos", "infos du jour",
	}
	for _, kw := range webHints {
		if strings.Contains(lower, kw) {
			return voice.IntentWebSearch
		}
	}
	return voice.IntentDeepThinking
}

func (a *SuperiorAgent) prepareContext(ctx context.Context, input string, history []llm.Message, statusChan chan<- string) ([]llm.Message, error) {
	// ⓪ Réconciliation cognitive en temps réel : résolution de problèmes, achèvement d'objectifs et mise à jour dynamique
	if a.reconciler != nil {
		a.reconciler.ReconcileOnUserInput(ctx, input)
	}

	// ① Router + Speculative Embedding + Parallel Critical Reflection ──────────────────────
	// The router (on fastProvider / iGPU), the embedding computation (port 52626),
	// and speculative critical reflection (on primary GPU) run in parallel across
	// distinct hardware accelerators when fastProvider is configured.
	var routerResp RouterResponse
	var speculativeEmbedding []float32
	var speculativeReflection string

	hasToolProposal := false
	if len(history) >= 2 && history[len(history)-2].Role == llm.RoleAssistant {
		hasToolProposal = isToolProposal(history[len(history)-2].Content)
	}

	if controlCmd, ok := detectMediaControlIntent(input); ok {
		routerResp = RouterResponse{Action: "media", Query: controlCmd}
	} else if detectTaskQueryIntent(input) {
		routerResp = RouterResponse{Action: "none", Query: ""}
	} else if isShortContinuation(input) && !hasToolProposal {
		routerResp = RouterResponse{Action: "none", Query: ""}
	} else {
		emitStageIntent(statusChan, guessInitialIntent(input))
		embedReady := make(chan struct{})
		var reflectCancelMu sync.Mutex
		var reflectCancel context.CancelFunc
		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()
			routerCtx, routerCancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer routerCancel()
			routerResp = a.analyzeQuery(routerCtx, input, history)
			if !needsReflection(input, routerResp.Action) {
				reflectCancelMu.Lock()
				if reflectCancel != nil {
					reflectCancel()
				}
				reflectCancelMu.Unlock()
			}
		}()

		go func() {
			defer wg.Done()
			defer close(embedReady)
			embedCtx, embedCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer embedCancel()
			speculativeEmbedding, _ = a.llmProvider.CreateEmbedding(embedCtx, input)
		}()

		// If a dedicated fastProvider (iGPU/NPU) is active, the primary model does NOT have
		// native single-pass reasoning (Qwen4), and the input needs critical reflection,
		// launch reflection concurrently on the primary GPU!
		if !a.isNativeReasoningModelActive() && a.fastProvider != nil && needsReflection(input, "none") {
			rCtx, rCancel := context.WithTimeout(context.Background(), 45*time.Second)
			reflectCancelMu.Lock()
			reflectCancel = rCancel
			reflectCancelMu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer rCancel()
				select {
				case <-embedReady:
				case <-rCtx.Done():
					return
				}
				var quickContext string
				if len(speculativeEmbedding) > 0 && a.ltm != nil {
					if mems, err := a.ltm.SearchMemory(rCtx, input, speculativeEmbedding, 3); err == nil && len(mems) > 0 {
						quickContext = "Souvenirs LTM pertinents :\n" + strings.Join(mems, "\n")
					}
				}
				speculativeReflection = a.runReflectionLoop(rCtx, input, history, quickContext)
			}()
		}

		wg.Wait()
	}

	// Garde-fou Média vs Information :
	// Si le routeur a choisi "media" alors que l'utilisateur pose une question informative
	// (ex: "quels sont les succès", "donne-moi la liste des titres", "parle-moi de", "qui chante")
	// sans aucun verbe impératif de lecture ("joue", "mets", "lance", "écoute", "play"),
	// convertir impérativement en recherche Web ("web") pour éviter de lancer mpv à la place d'une réponse.
	if routerResp.Action == "media" {
		isControl := routerResp.Query == "next" || routerResp.Query == "previous" ||
			routerResp.Query == "stop" || routerResp.Query == "pause" || routerResp.Query == "play" ||
			routerResp.Query == "skip" || routerResp.Query == "toggle"

		if !isControl {
			lowerClean := strings.ToLower(input)
			isPlayCmd := strings.HasPrefix(lowerClean, "joue ") || strings.HasPrefix(lowerClean, "mets ") ||
				strings.HasPrefix(lowerClean, "met ") || strings.HasPrefix(lowerClean, "lance ") ||
				strings.HasPrefix(lowerClean, "écoute ") || strings.HasPrefix(lowerClean, "ecoute ") ||
				strings.HasPrefix(lowerClean, "fais-moi écouter") || strings.HasPrefix(lowerClean, "fais moi ecouter") ||
				strings.HasPrefix(lowerClean, "fais écouter") || strings.HasPrefix(lowerClean, "balance ") ||
				strings.HasPrefix(lowerClean, "play ") || lowerClean == "play"

			isInfoQuery := strings.Contains(lowerClean, "quels sont") || strings.Contains(lowerClean, "quel est") ||
				strings.Contains(lowerClean, "quelle est") || strings.Contains(lowerClean, "quelles sont") ||
				strings.Contains(lowerClean, "connaître") || strings.Contains(lowerClean, "connaitre") ||
				strings.Contains(lowerClean, "liste") || strings.Contains(lowerClean, "parle-moi") ||
				strings.Contains(lowerClean, "parle moi") || strings.Contains(lowerClean, "qui est") ||
				strings.Contains(lowerClean, "qui sont") || strings.Contains(lowerClean, "peux-tu me donner") ||
				strings.Contains(lowerClean, "peux tu me donner") || strings.Contains(lowerClean, "donne-moi") ||
				strings.Contains(lowerClean, "donne moi") || strings.Contains(lowerClean, "c'est quoi") ||
				strings.Contains(lowerClean, "qu'est-ce que") || strings.Contains(lowerClean, "classement")

			if isInfoQuery && !isPlayCmd {
				fmt.Printf("[Router Override] Requête informative musicale détectée au lieu d'une commande média. Basculement vers 'web' : %s\n", input)
				routerResp.Action = "web"
				routerResp.Query = input
			} else if !hasExplicitMediaIntent(input) {
				fmt.Printf("[Router Override] Hallucination 'media' rejetée (aucune intention musicale dans %q). Basculement vers 'none'.\n", input)
				routerResp.Action = "none"
				routerResp.Query = input
			}
		} else if !hasExplicitMediaIntent(input) {
			fmt.Printf("[Router Override] Contrôle média rejeté (aucun mot-clé média dans %q). Basculement vers 'none'.\n", input)
			routerResp.Action = "none"
			routerResp.Query = input
		}
	}

	// Garde-fou Billboard Radio vs Information :
	// Si le routeur ou un fast-path a choisi "skill_billboard_radio" mais que l'utilisateur pose une question
	// sans intention explicite d'écouter la radio ("lance", "joue", "mets", "écoute", "radio"), basculer sur "web".
	if routerResp.Action == "skill_billboard_radio" {
		lowerClean := strings.ToLower(input)
		isPlayCmd := strings.Contains(lowerClean, "radio") || strings.Contains(lowerClean, "lance") ||
			strings.Contains(lowerClean, "joue") || strings.Contains(lowerClean, "mets") ||
			strings.Contains(lowerClean, "met ") || strings.Contains(lowerClean, "écoute") ||
			strings.Contains(lowerClean, "ecoute") || strings.Contains(lowerClean, "play") ||
			strings.Contains(lowerClean, "diffuse")

		if !isPlayCmd {
			fmt.Printf("[Router Override] Requête Billboard informative détectée au lieu de la radio. Basculement vers 'web' : %s\n", input)
			routerResp.Action = "web"
			routerResp.Query = input
		}
	}

	// Force web action for real-time data, evolutionary knowledge (university admissions, administrative procedures,
	// laws, tariffs, schedules), current year (2026), music, rankings, and facts.
	// Pixel DOIT TOUJOURS actualiser ses données d'apprentissage via le web avant de répondre.
	routerResp = applyWebKnowledgeUpdateOverride(input, routerResp)

	// Force research action for deep investigation queries that the small LLM router might misclassify
	deepResearchKeywords := []string{
		"films à l'affiche", "films a l'affiche", "sorties cinéma", "sorties cinema",
		"horaires des films", "horaires de cinéma", "horaires de cinema",
		"recherche approfondie", "recherche de fond", "analyse approfondie",
	}
	for _, kw := range deepResearchKeywords {
		if strings.Contains(strings.ToLower(input), kw) {
			routerResp.Action = "research"
			routerResp.Query = input
			break
		}
	}

	// Removed news override, allow fast news action.

	// Context assembly ────────────────────────────────────────────────────────────────────────
	var additionalContext string
	hasMemories := false
	cleanInput := strings.ToLower(input)
	isOldestCheck := strings.Contains(cleanInput, "vieux souvenir") || strings.Contains(cleanInput, "plus ancien") || strings.Contains(cleanInput, "premier souvenir") || strings.Contains(cleanInput, "premiers souvenirs")
	isSynthesisCheck := strings.Contains(cleanInput, "synthèse de ta mémoire") || strings.Contains(cleanInput, "résumé de ta mémoire") || strings.Contains(cleanInput, "qu'as-tu en mémoire") || strings.Contains(cleanInput, "aperçu de ta mémoire") || strings.Contains(cleanInput, "structure de ta mémoire") || strings.Contains(cleanInput, "métadonnées de ta mémoire")

	// Temporal intent detection — must be checked BEFORE vector search since temporal queries
	// are semantically orthogonal to memory content (embedding of "yesterday" won't match anything useful).
	// Only trigger temporal memory search if the user is asking about memories/interactions with Pixel,
	// NOT when "aujourd'hui" is part of an external fact/web query (e.g. "les succès d'aujourd'hui dans la musique").
	temporalFrom, temporalTo, hasTemporalWord := parseTemporalIntent(input)
	isTemporalQuery := false
	if hasTemporalWord && routerResp.Action != "web" && routerResp.Action != "news" && routerResp.Action != "wiki" && routerResp.Action != "media" {
		lowerClean := strings.ToLower(input)
		if strings.Contains(lowerClean, "souven") || strings.Contains(lowerClean, "rappel") ||
			strings.Contains(lowerClean, "parlé") || strings.Contains(lowerClean, "parle") ||
			strings.Contains(lowerClean, "discut") || strings.Contains(lowerClean, "dit") ||
			strings.Contains(lowerClean, "échange") || strings.Contains(lowerClean, "echang") ||
			strings.Contains(lowerClean, "qu'as-tu fait") || strings.Contains(lowerClean, "qu as tu fait") ||
			strings.Contains(lowerClean, "résume") || strings.Contains(lowerClean, "resume") ||
			strings.Contains(lowerClean, "notre journée") || strings.Contains(lowerClean, "notre journee") {
			isTemporalQuery = true
		}
	}

	if isTemporalQuery {
		emitStageIntent(statusChan, voice.IntentMemoryLookup)
		additionalContext += a.buildTemporalContext(input, temporalFrom, temporalTo)
		// Si la question temporelle contient des mots-clés ou entités (ex: "Laurent", un ami, un projet),
		// enrichir également avec les souvenirs sémantiques pertinents
		queryVector := speculativeEmbedding
		if len(queryVector) == 0 {
			queryVector, _ = a.llmProvider.CreateEmbedding(ctx, input)
		}
		if len(queryVector) > 0 {
			memories, _ := a.ltm.SearchMemory(ctx, input, queryVector, 5)
			if len(memories) > 0 {
				joined := strings.Join(memories, "\n")
				additionalContext += "\n\n--- SOUVENIRS SÉMANTIQUES ASSOCIÉS ---\n" + joined + "\n-------------------------------------"
			}
		}
	} else if isOldestCheck {
		oldest := a.ltm.GetOldestMemories(3)
		if len(oldest) > 0 {
			joined := strings.Join(oldest, "\n")
			additionalContext += "\n\n--- SOUVENIRS LES PLUS ANCIENS (MÉTA-COGNITION) ---\n" +
				"Voici tes souvenirs les plus anciens de vos débuts ensemble. Utilise-les pour répondre de façon précise à la question de l'utilisateur :\n" +
				joined + "\n-----------------------------------------------------"
		}
	} else if isSynthesisCheck {
		synthesis := a.ltm.GetMemorySynthesis()
		additionalContext += "\n\n--- STRUCTURE ET SYNTHÈSE DE TA MÉMOIRE LTM (MÉTA-COGNITION) ---\n" +
			"Voici une vue d'ensemble statistique et un échantillon représentatif de toute ta base de connaissances à long terme.\n" +
			"Utilise ces métadonnées pour présenter de façon consciente et synthétique la composition de ton esprit et de tes souvenirs à l'utilisateur :\n" +
			synthesis + "\n----------------------------------------------------------------------------------"
	} else if a.shouldTriggerRAG(input, routerResp.Action, routerResp.Query) {
		emitStageIntent(statusChan, voice.IntentMemoryLookup)
		queryStr := routerResp.Query
		if queryStr == "" {
			queryStr = input
		}
		fmt.Printf("[Router] RAG déclenché (Forcé: %t). Catégorie: '%s', Requête: '%s'\n", (routerResp.Action != "rag"), routerResp.Category, queryStr)

		// Use the speculative embedding if available; otherwise re-compute on the router's exact query.
		queryVector := speculativeEmbedding
		if len(queryVector) == 0 {
			queryVector, _ = a.llmProvider.CreateEmbedding(ctx, queryStr)
		}

		hasMemories = false
		if len(queryVector) > 0 {
			searchQuery := input
			if queryStr != "" && queryStr != input {
				searchQuery = queryStr + " " + input
			}
			memories, _ := a.ltm.SearchMemory(ctx, searchQuery, queryVector, 8)
			if len(memories) > 0 {
				joined := strings.Join(memories, "\n")
				maxLen := 2400
				if len(joined) > maxLen {
					joined = joined[:maxLen] + "... [TRONQUÉ]"
				}
				additionalContext += "\n\n--- SOUVENIRS LTM ---\n" + joined + "\n--------------------"
				hasMemories = true
			}
		}
		// Deep Recall : si la recherche vectorielle initiale n'a rien trouvé,
		// déclencher une recherche active en plusieurs passes (comme un humain qui réfléchit).
		if !hasMemories {
			resourceagent.AddLiveLog("Mémoire", "Recherche approfondie dans la mémoire épisodique...")
			deepCtx, deepCancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer deepCancel()
			deepResult := a.deepRecall(deepCtx, input, queryVector)
			if deepResult != "" {
				additionalContext += deepResult
				hasMemories = true
			}
		}
		// Dernier recours : récents souvenirs si tout a échoué
		if !hasMemories {
			recent := a.ltm.GetRecentMemories(3)
			if len(recent) > 0 {
				joined := strings.Join(recent, "\n")
				if len(joined) > 400 {
					joined = joined[:400] + "... [TRONQUÉ]"
				}
				additionalContext += "\n\n--- RÉMINISCENCE DES DERNIERS SOUVENIRS (FALLBACK COGNITIF) ---\n" +
					"Deep Recall et recherche vectorielle n'ont pas trouvé de correspondance. Voici tes souvenirs les plus récents :\n" +
					joined + "\n----------------------------------------------------------------"
			}
		}
	} else if len(history) <= 1 && !isShortContinuation(input) && !a.shouldFilterContext(input, routerResp.Action, len(history)) {
		recentMemories := a.ltm.GetRecentMemories(3)
		if len(recentMemories) > 0 {
			joined := strings.Join(recentMemories, "\n")
			if len(joined) > 300 {
				joined = joined[:300] + "... [TRONQUÉ]"
			}
			additionalContext += "\n\n--- CONTEXTE IMPLICITE & GRAINE CONVERSATIONNELLE SUBTILE (COALA/OpenClaw concept) ---\n" +
				"Voici de simples réminiscences de vos derniers échanges. IMPORTANT : Ne fais aucune liste et ne cherche pas à régler tous ces sujets dans ta première réponse. Utilise-les uniquement comme de simples réminiscences pour saluer chaleureusement ton interlocuteur ou faire une allusion rapide, discrète et très naturelle à l'un de ces aspects (ex: 'Bon retour de...', 'Alors, comment va ton projet sur... ?'), sans te donner de 'mission' ou d'objectif solennel d'entrée de jeu.\n" +
				joined + "\n------------------------------------------------------------------------------------------------------"
		}
	}

	if routerResp.Action == "wiki" && routerResp.Query != "" && a.webAgent != nil {
		emitStageIntent(statusChan, voice.IntentWebSearch)
		resourceagent.AddLiveLog("Wikipédia", fmt.Sprintf("Recherche encyclopédique sur : %s", routerResp.Query))
		fmt.Printf("[Router] Web Search (Wiki) déclenché. Requête: '%s'\n", routerResp.Query)
		knowledge, err := a.webAgent.SearchWikipedia(routerResp.Query)
		if err != nil {
			fmt.Printf("[Router] Erreur Web Search (Wiki): %v\n", err)
		} else if knowledge != "" {
			fmt.Printf("[Router] Web Search (Wiki) réussi: %d caractères récupérés\n", len(knowledge))
			go a.consolidateAndStoreSearch(context.Background(), routerResp.Query, knowledge, "Recherche Wikipédia")
			if len(knowledge) > 8000 {
				knowledge = knowledge[:8000] + "... [TRONQUÉ]"
			}
			additionalContext += "\n\n--- WIKIPEDIA ---\n" + knowledge + "\n------------------"
		}
	} else if routerResp.Action == "news" && routerResp.Query != "" && a.webAgent != nil {
		emitStageIntent(statusChan, voice.IntentWebSearch)
		resourceagent.AddLiveLog("Actualités", fmt.Sprintf("Recherche d'actualités récentes sur : %s", routerResp.Query))
		fmt.Printf("[Router] Web Search (News) déclenché. Requête: '%s'\n", routerResp.Query)
		knowledge, err := a.webAgent.SearchNews(routerResp.Query)
		if err != nil {
			fmt.Printf("[Router] Erreur Web Search (News): %v\n", err)
		} else if knowledge != "" {
			fmt.Printf("[Router] Web Search (News) réussi: %d caractères récupérés\n", len(knowledge))
			go a.consolidateAndStoreSearch(context.Background(), routerResp.Query, knowledge, "Actualités News")
			if len(knowledge) > 8000 {
				knowledge = knowledge[:8000] + "... [TRONQUÉ]"
			}
			additionalContext += "\n\n--- ACTUALITÉS (Sources Fiables) ---\n" + knowledge + "\n\nINSTRUCTION CRITIQUE : Tu dois faire un rapport complet, riche et détaillé de ces actualités. Ne te limite pas à une ou deux phrases : développe les sujets importants pour informer pleinement l'utilisateur. De plus, sois EXTRÊMEMENT VIGILANT SUR LES DATES : les articles bruts peuvent contenir des mentions temporelles ('ce jeudi', 'hier', 'demain') qui sont relatives à leur publication. Tu DOIS les adapter intelligemment ou les omettre si elles contredisent la Date Actuelle du système (qui est la seule vraie référence). Ne répète pas des jours incohérents.\n------------------------"
		}
	} else if routerResp.Action == "web" && routerResp.Query != "" && a.webAgent != nil {
		emitStageIntent(statusChan, voice.IntentWebSearch)
		resourceagent.AddLiveLog("Web", fmt.Sprintf("Recherche web générale sur : %s", routerResp.Query))
		fmt.Printf("[Router] Web Search (General Web) déclenché. Requête: '%s'\n", routerResp.Query)
		knowledge, err := a.webAgent.SearchWeb(routerResp.Query)
		if err != nil {
			fmt.Printf("[Router] Erreur Web Search (General Web): %v\n", err)
		} else if knowledge != "" {
			fmt.Printf("[Router] Web Search (General Web) réussi: %d caractères récupérés\n", len(knowledge))
			go a.consolidateAndStoreSearch(context.Background(), routerResp.Query, knowledge, "Recherche Web")
			if len(knowledge) > 8000 {
				knowledge = knowledge[:8000] + "... [TRONQUÉ]"
			}
			additionalContext += "\n\n--- RECHERCHE WEB ---\n" + knowledge + "\n\nINSTRUCTION CRITIQUE : Fais une synthèse détaillée et très complète de ces résultats. Vérifie la cohérence temporelle : si les textes trouvés sur le web mentionnent des dates ou des jours qui ne collent pas avec la Date Actuelle, adapte-les ou ignore-les pour ne pas confondre l'utilisateur.\n---------------------"
		}
	} else if routerResp.Action == "visual" && routerResp.Query != "" && a.webAgent != nil {
		resourceagent.AddLiveLog("Navigateur", fmt.Sprintf("Ouverture du navigateur web (%s) pour : %s", routerResp.Category, routerResp.Query))
		fmt.Printf("[Router] Visual Action déclenchée. Category: '%s', Requête: '%s'\n", routerResp.Category, routerResp.Query)
		if strings.ToLower(routerResp.Category) == "youtube" {
			a.webAgent.OpenYouTubeVisually(routerResp.Query)
		} else {
			a.webAgent.OpenGoogleSearchVisually(routerResp.Query)
		}
		additionalContext += "\n\n--- ACTION VISUELLE EFFECTUÉE ---\nTu as ouvert le navigateur avec succès pour montrer les résultats à l'utilisateur. Confirme-lui chaleureusement que le navigateur est ouvert sur son écran.\n---------------------------------"
	} else if routerResp.Action == "research" && routerResp.Query != "" && a.scheduler != nil {
		resourceagent.AddLiveLog("Recherche", fmt.Sprintf("Lancement de recherche web approfondie en arrière-plan : %s", routerResp.Query))
		fmt.Printf("[Router] Web Research (Asynchronous) déclenché. Requête: '%s'\n", routerResp.Query)
		targetDevice := a.resolveOriginDevice(ctx)
		a.scheduler.EnqueueWithDevice("research_task", "Recherche web profonde : "+routerResp.Query, routerResp.Query, 0, targetDevice)
		a.scheduler.TriggerDispatch() // Force immediate start
		additionalContext += fmt.Sprintf("\n\n--- INSTRUCTION STRICTE (INVESTIGATION EN COURS) ---\nTu viens de lancer de toi-même une recherche approfondie en arrière-plan sur : \"%s\" pour prolonger votre réflexion commune.\nTu n'as pas encore les résultats.\nTa réponse DOIT se limiter à une très courte phrase enthousiaste et naturelle à la première personne ('Je') confirmant que tu creuses cette piste et que tu reviens vers lui dès que tu as croisé les sources (ex: 'Ça rejoint exactement ce que je pressentais : je fouille les publications là-dessus et je te dis ce que j\\'en tire dans un instant.'). Ne refuse jamais de chercher et n'anticipe pas encore les résultats.\n------------------------------", routerResp.Query)
	} else if routerResp.Action == "sysadmin" && routerResp.Query != "" && a.scheduler != nil {
		resourceagent.AddLiveLog("SSH", fmt.Sprintf("Connexion distante et analyse serveur pour : %s", routerResp.Query))
		fmt.Printf("[Router] Sysadmin Diagnosis (Asynchronous) déclenché. Requête: '%s'\n", routerResp.Query)
		targetDevice := a.resolveOriginDevice(ctx)
		a.scheduler.EnqueueWithDevice("sysadmin", "Diagnostic serveur : "+routerResp.Query, routerResp.Query, 0, targetDevice)
		a.scheduler.TriggerDispatch()
		additionalContext += "\n\n--- INSTRUCTION STRICTE DE JEU DE RÔLE ---\nLe système backend est déjà en train de se connecter au serveur en ton nom. TU ES CELLE QUI SE CONNECTE. Dans ta réponse courte, TU DOIS annoncer fièrement et à la première personne (Je) que TU es en train de te connecter au serveur pour l'analyser. Ne mentionne absolument aucun sous-agent, ni aucune tâche d'arrière-plan. Agis comme une administratrice système confiante et autonome. (Exemple de réponse attendue : 'Je me connecte immédiatement au serveur pour fouiller les logs, laisse-moi quelques instants !'). Sois brève.\n------------------------------"
	} else if routerResp.Action == "media" && routerResp.Query != "" && a.webAgent != nil {
		if routerResp.Query == "cette playlist" {
			resolvedPlaylist := a.resolveContextPlaylist(ctx, history)
			if resolvedPlaylist != "" {
				fmt.Printf("[Router] Playlist de contexte résolue en : %q\n", resolvedPlaylist)
				routerResp.Query = resolvedPlaylist
			} else {
				fmt.Printf("[Router] Échec de la résolution de la playlist de contexte.\n")
				routerResp.Query = "" // will trigger empty query error in handleMediaAction
			}
		}
		cmd := strings.ToLower(strings.TrimSpace(routerResp.Query))
		_, isControlCmd := classifyMediaControlQuery(cmd)
		if !isControlCmd {
			emitStageIntent(statusChan, voice.IntentMediaAction)
			resourceagent.AddLiveLog("Média", fmt.Sprintf("Recherche et contrôle média pour : %s", routerResp.Query))
		}
		fmt.Printf("[Router] Media Action déclenchée via Scheduler. Requête: '%s'\n", routerResp.Query)
		mediaResult, err := a.handleMediaAction(ctx, input, routerResp)
		if err != nil {
			fmt.Printf("[Router] Erreur Media Action: %v\n", err)
			additionalContext += "\n\n--- CONTROLES MÉDIAS D'URGENCE (ERREUR) ---\n" + err.Error() + "\n----------------------------------------"
		} else if mediaResult == "" {
			// Lancement direct de la musique déjà programmé en tâche de fond :
			// ne générer aucun bavardage ou phrase supplémentaire pour lancer la musique directement sans double annonce.
			return nil, nil
		} else {
			additionalContext += "\n\n--- RÉSULTAT EXÉCUTION DE COMMANDE MÉDIA ---\n" + mediaResult + "\n\nINSTRUCTION CRITIQUE : Tu dois IMPÉRATIVEMENT répondre de manière TRÈS courte (une phrase maximum). Confirme juste la réalisation de l'action média (arrêt, pause, lecture...). Ne fais AUCUNE description longue. Sois bref et direct.\n--------------------------------------------"
		}
	} else if routerResp.Action == "build_skill" && routerResp.Query != "" && a.skillManager != nil && a.scheduler != nil {
		resourceagent.AddLiveLog("MetaAgent", fmt.Sprintf("Lancement du développement de la nouvelle brique : %s", routerResp.Query))
		fmt.Printf("[Router] Construction de brique demandée. Objectif: '%s'\n", routerResp.Query)
		targetDevice := a.resolveOriginDevice(ctx)
		a.scheduler.EnqueueWithDevice("build_skill", "Création de la brique: "+routerResp.Query, routerResp.Query, 0, targetDevice)
		a.scheduler.TriggerDispatch()
		additionalContext += "\n\n--- ACTION SYSTÈME : CRÉATION DE BRIQUE ---\nLe développement de cette nouvelle brique a été lancé en tâche de fond. Confirme-lui chaleureusement que tu vas coder cet outil en arrière-plan et qu'il sera bientôt disponible. Sois très bref.\n---------------------------------"
	} else if strings.HasPrefix(routerResp.Action, "skill_") && a.skillManager != nil {
		skillName := strings.TrimPrefix(routerResp.Action, "skill_")
		switch skillName {
		case "billboard_radio", "dj_remix", "kdj":
			emitStageIntent(statusChan, voice.IntentMediaAction)
		case "check_gmail_emails", "gmail_reader", "check_appliyou_logs", "ssh_server_health", "gemini_api_caller", "check_published_articles":
			emitStageIntent(statusChan, voice.IntentWebSearch)
		}
		if skillName == "check_gmail_emails" || skillName == "gmail_reader" {
			resourceagent.AddLiveLog("Skill:Gmail", "Connexion à la boîte mail et relevé des messages...")
		} else if skillName == "check_appliyou_logs" {
			resourceagent.AddLiveLog("Skill:Appliyou", "Connexion SSH et vérification des logs d'appliyou.fr...")
		} else if skillName == "cachyos_host_logs" || skillName == "cachyos_system_logs" || skillName == "system_logs_analyzer" {
			resourceagent.AddLiveLog("Skill:CachyOS", "Analyse et capture des logs du système hôte CachyOS en temps réel...")
		} else if skillName == "decouvrir_nouveau_visage" {
			resourceagent.AddLiveLog("Skill:Vision", "Activation de la caméra et reconnaissance faciale... 📸")
		} else if skillName == "billboard_radio" {
			resourceagent.AddLiveLog("Skill:Billboard", fmt.Sprintf("Récupération des 100 titres Billboard et lancement de la radio (%s)... 📻", routerResp.Query))
		} else if skillName == "dj_remix" {
			resourceagent.AddLiveLog("Skill:DJRemix", fmt.Sprintf("Recherche sur YouTube des versions Remix revisitées et lancement en mode DJ (%s)... 🎧", routerResp.Query))
		} else if skillName == "kdj" {
			resourceagent.AddLiveLog("Skill:KDJ", fmt.Sprintf("Connexion à la chaîne YouTube @kdj8363 et sélection des créations KDJ (%s)... 🎛️", routerResp.Query))
		} else {
			resourceagent.AddLiveLog(fmt.Sprintf("Skill:%s", skillName), fmt.Sprintf("Exécution de la brique '%s'...", skillName))
		}
		if skillName == "openaudio_dj_mix" && a.scheduler != nil {
			reply := a.handleOpenAudioMixDirect(ctx, routerResp.Query)
			if reply == "" {
				return nil, nil
			}
			additionalContext += fmt.Sprintf("\n\n--- RÉSULTAT DE LA BRIQUE 'openaudio_dj_mix' ---\n%s\n---------------------------------", reply)
		} else if skillName == "kdj" && a.scheduler != nil {
			reply := a.handleKDJDirect(ctx, routerResp.Query)
			if reply == "" {
				return nil, nil
			}
			additionalContext += fmt.Sprintf("\n\n--- RÉSULTAT DE LA BRIQUE 'kdj' ---\n%s\n---------------------------------", reply)
		} else if skillName == "dj_remix" && a.scheduler != nil {
			reply := a.handleDJRemixDirect(ctx, routerResp.Query)
			if reply == "" {
				return nil, nil
			}
			additionalContext += fmt.Sprintf("\n\n--- RÉSULTAT DE LA BRIQUE 'dj_remix' ---\n%s\n---------------------------------", reply)
		} else if skillName == "decouvrir_nouveau_visage" && a.coreMemory != nil && !a.coreMemory.IsCameraEnabled() {
			additionalContext += "\n\n--- ÉTAT CAMÉRA ---\nTa caméra est actuellement ÉTEINTE (désactivée dans la configuration). Ne tente pas d'interpréter du noir et indique simplement à l'utilisateur que ta caméra est désactivée.\n-------------------"
		} else {
		skillQuery := routerResp.Query
		if len(skillQuery) > 500 {
			skillQuery = skillQuery[:500]
		}
		execArg := skillQuery
		if skillName == "billboard_radio" {
			execArg = "--json " + skillQuery
		}
		result, err := a.skillManager.ExecuteSkill(ctx, skillName, execArg)
		if err != nil {
			fmt.Printf("[Router] Erreur d'exécution de la brique '%s': %v\n", skillName, err)
			if a.bridge != nil {
				a.bridge.ReportNeed(ctx, "skill_error", fmt.Sprintf("Erreur d'exécution du skill %s : %v", skillName, err), skillQuery)
			}
			additionalContext += fmt.Sprintf("\n\n--- ERREUR LORS DE L'EXÉCUTION DE LA BRIQUE '%s' ---\n%s\nExplique gentiment à l'utilisateur que l'outil a rencontré une erreur.\n---------------------------------", skillName, err.Error())
		} else {
			if skillName == "billboard_radio" && a.scheduler != nil {
				var bbData struct {
					Label  string `json:"label"`
					Count  int    `json:"count"`
					Tracks []struct {
						Rank   int    `json:"rank"`
						Title  string `json:"title"`
						Artist string `json:"artist"`
						Query  string `json:"query"`
					} `json:"tracks"`
				}
				if errJSON := json.Unmarshal([]byte(strings.TrimSpace(result)), &bbData); errJSON == nil && len(bbData.Tracks) > 0 {
					a.scheduler.CancelAutoplay()
					if a.webAgent != nil {
						_, _ = a.webAgent.ControlMedia("stop")
					}
					for _, t := range a.scheduler.GetTasks() {
						if t.Type == "play_music" && (t.Status == scheduler.StatusRunning || t.Status == scheduler.StatusPending) {
							a.scheduler.Cancel(t.ID)
						}
					}
					targetRank := extractBillboardRank(skillQuery)
					lowerInput := strings.ToLower(skillQuery)
					isFromRank := strings.Contains(lowerInput, "à partir") || strings.Contains(lowerInput, "a partir") ||
						strings.Contains(lowerInput, "depuis") || strings.Contains(lowerInput, "en partant")

					targetDevice := a.resolveTargetDeviceWithCtx(ctx, skillQuery)
					if targetRank > 0 {
						var targetIndex int = -1
						for i := range bbData.Tracks {
							if bbData.Tracks[i].Rank == targetRank {
								targetIndex = i
								break
							}
						}
						if targetIndex == -1 && targetRank <= len(bbData.Tracks) {
							targetIndex = targetRank - 1
						}

						if targetIndex >= 0 {
							targetTrack := bbData.Tracks[targetIndex]
							taskLabel := fmt.Sprintf("📻 %s #%d : %s", bbData.Label, targetTrack.Rank, targetTrack.Query)
							t := a.scheduler.EnqueueWithDevice("play_music", taskLabel, targetTrack.Query, 0, targetDevice)
							if t != nil {
								t.SetAnnouncement(formatBillboardAnnouncement(targetTrack.Rank, targetTrack.Title, targetTrack.Artist, bbData.Label))
							}

							if isFromRank {
								remaining := bbData.Tracks[targetIndex+1:]
								if limit := extractBillboardLimit(skillQuery); limit > 0 && limit < len(remaining) {
									remaining = remaining[:limit]
								}
								for i := range remaining {
									tr := remaining[i]
									tl := fmt.Sprintf("📻 %s #%d : %s", bbData.Label, tr.Rank, tr.Query)
									subT := a.scheduler.EnqueueWithDevice("play_music", tl, tr.Query, 0, targetDevice)
									if subT != nil {
										subT.SetAnnouncement(formatBillboardAnnouncement(tr.Rank, tr.Title, tr.Artist, bbData.Label))
									}
								}
							}
							a.scheduler.TriggerDispatch()
							result = ""
						}
					} else {
						tracksToQueue := bbData.Tracks
						if limit := extractBillboardLimit(skillQuery); limit > 0 && limit < len(tracksToQueue) {
							tracksToQueue = tracksToQueue[:limit]
						}
						for _, tr := range tracksToQueue {
							taskLabel := fmt.Sprintf("📻 %s #%d : %s", bbData.Label, tr.Rank, tr.Query)
							t := a.scheduler.EnqueueWithDevice("play_music", taskLabel, tr.Query, 0, targetDevice)
							if t != nil {
								t.SetAnnouncement(formatBillboardAnnouncement(tr.Rank, tr.Title, tr.Artist, bbData.Label))
							}
						}
						a.scheduler.TriggerDispatch()
						result = ""
					}
				}
			}
			if skillName == "decouvrir_nouveau_visage" && a.coreMemory != nil {
				if strings.Contains(result, "[ACTION_PROFIL: Marcelo]") {
					a.coreMemory.SwitchActiveProfile("Marcelo")
				} else if strings.Contains(result, "[ACTION_PROFIL: Marion]") {
					a.coreMemory.SwitchActiveProfile("Marion")
				} else if strings.Contains(result, "[ACTION_PROFIL: Inconnu]") {
					a.coreMemory.SwitchActiveProfile("Inconnu")
				}
			}
			if len(result) > 2000 {
				result = result[:2000] + "... [TRONQUÉ]"
			}
			if skillName == "gemini_api_caller" {
				additionalContext += fmt.Sprintf("\n\n--- RÉSULTAT DU DIALOGUE AVEC GEMINI (API CLOUD) ---\nVoici la réponse exacte renvoyée par l'API Cloud de Gemini à Pixel :\n%s\n\nConsigne pour Pixel : Tu es Pixel. Présente chaleureusement cette réponse de Gemini à l'utilisateur %s en lui restituant ce que ta brique Gemini vient de répondre.\n---------------------------------", result, a.coreMemory.GetProfile().Static.Name)
			} else if skillName == "check_appliyou_logs" || skillName == "ssh_server_health" {
				additionalContext += fmt.Sprintf("\n\n--- RÉSULTAT DU CONTRÔLE SERVEUR ---\n%s\n\nCONSIGNE STRICTE POUR PIXEL :\n- Fais un retour synthétique, calme et direct sur l'état et la sécurité du serveur.\n- Si le résultat indique que le serveur est NOMINAL ou SAIN, affirme clairement que le serveur est stable et va bien en UNE SEULE phrase courte (ex: 'Le serveur est stable et opérationnel : la charge est basse, le disque est libre et aucun service critique n'est en panne.').\n- RÈGLE ABSOLUE ANTI-DRAMATISATION : Ne qualifie JAMAIS la situation de 'critique' si les services principaux tournent et que la machine est active. N'invente AUCUNE conséquence imaginaire ou alarmiste (ne prétends pas que des déploiements ou des flux audio sont bloqués alors que ce sont de vieilles unités secondaires inactives répertoriées dans systemctl).\n- Sois rassurante, concise et factuelle.\n---------------------------------", result)
			} else {
				additionalContext += fmt.Sprintf("\n\n--- RÉSULTAT DE LA BRIQUE '%s' ---\n%s\n---------------------------------", skillName, result)
			}
		}
		}
	}

	// Activation de l'Agent d'Autoconnaissance et de Conscience de Soi (SelfAwarenessAgent)
	isSelfAwareness, _ := detectSelfAwarenessIntent(input)
	if (routerResp.Action == "self_awareness" || isSelfAwareness) && !hasMemories {
		emitStageIntent(statusChan, voice.IntentMemoryLookup)
		resourceagent.AddLiveLog("Conscience", "Consultation de la conscience intérieure et des algorithmes de Pixel...")
		if a.selfAwareness != nil {
			introCtx, introCancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer introCancel()
			selfKnowledge, errSA := a.selfAwareness.Introspect(introCtx, input)
			if errSA == nil && selfKnowledge != "" {
				additionalContext += selfKnowledge
			}
		}
	}

	// Injection proactive des souvenirs conversationnels récents (toujours actif)
	if !a.shouldFilterContext(input, routerResp.Action, len(history)) && !isTemporalQuery {
		convMemories := a.ltm.SearchConversationMemories(history, 6)
		if len(convMemories) > 0 {
			joined := strings.Join(convMemories, "\n")
			if len(joined) > 900 {
				joined = joined[:900] + "... [TRONQUÉ]"
			}
			additionalContext += "\n\n--- MÉMOIRE CONVERSATIONNELLE AMBIANTE ---\n" +
				"Tes souvenirs les plus importants de vos échanges récents (par importance et récence). " +
				"Utilise-les comme fond de conscience, ne les récite jamais explicitement :\n" +
				joined + "\n------------------------------------------"
		}
	}

	// Les règles d'auto-correction métacognitives sont désormais injectées dans le préfixe statique
	// de buildSystemPrompt (avant INSTANT PRÉSENT) pour maximiser les hits du KV-cache.

	a.injectThoughts(ctx, &additionalContext, input, routerResp.Action, len(history))

	isCuriosity := detectCuriosityIntent(input)
	if !isCuriosity && len(history) > 0 {
		lastMsg := history[len(history)-1]
		if lastMsg.Role == llm.RoleAssistant {
			content := strings.ToLower(lastMsg.Content)
			if strings.Contains(content, "[contenu de ma réflexion") || strings.Contains(content, "[contenu de ma reflexion") {
				isCuriosity = true
			} else if isShortContinuation(input) {
				if strings.Contains(content, "réfléchi") || strings.Contains(content, "réfléchis") || strings.Contains(content, "pensé") || strings.Contains(content, "question") || strings.Contains(content, "creuser") || strings.Contains(content, "t'as envie") || strings.Contains(content, "intéresse") {
					isCuriosity = true
				}
			}
		}
	}

	if isCuriosity {
		curiosityMems := a.ltm.GetRecentCuriosityMemories(4)
		var thoughts []memory.Thought
		if a.thoughtStream != nil {
			thoughts = a.thoughtStream.GetRecentThoughts(4)
		}

		var curiosityContext strings.Builder
		curiosityContext.WriteString("\n\n--- 🧠 SOUVENIRS DE CURIOSITÉ ET PENSÉES AUTONOMES RÉCENTES ---")

		// Essayer d'extraire la pensée spécifique présente dans le dernier message
		var specificThought string
		if len(history) > 0 {
			lastMsg := history[len(history)-1]
			if lastMsg.Role == llm.RoleAssistant {
				content := lastMsg.Content
				idx := strings.Index(content, "[Contenu de ma réflexion :")
				if idx == -1 {
					idx = strings.Index(content, "[Contenu de ma réflexion:")
				}
				if idx == -1 {
					idx = strings.Index(content, "[Contenu de ma reflexion :")
				}
				if idx == -1 {
					idx = strings.Index(content, "[Contenu de ma reflexion:")
				}
				if idx != -1 {
					startIdx := strings.Index(content[idx:], ":")
					if startIdx != -1 {
						startIdx = idx + startIdx + 1
						endIdx := strings.Index(content[startIdx:], "]")
						if endIdx != -1 {
							specificThought = strings.TrimSpace(content[startIdx : startIdx+endIdx])
						}
					}
				}
			}
		}

		if specificThought != "" {
			curiosityContext.WriteString(fmt.Sprintf("\n\n--- PENSÉE SPÉCIFIQUE À DÉVELOPPER ACTUELLEMENT ---\nTu as proposé à l'utilisateur de parler de cette réflexion précise :\n%s\nTu DOIS répondre en développant et expliquant cette réflexion spécifique en priorité !\n--------------------------------------------------\n", specificThought))
		}

		curiosityContext.WriteString("\nVoici les recherches Wikipédia autonomes que tu as effectuées récemment en tâche de fond quand l'utilisateur ne te parlait pas :\n")
		if len(curiosityMems) > 0 {
			for _, cm := range curiosityMems {
				curiosityContext.WriteString(fmt.Sprintf("- %s\n", cm))
			}
		} else {
			curiosityContext.WriteString("(Aucune recherche récente enregistrée)\n")
		}

		curiosityContext.WriteString("\nVoici ton flux de pensées intérieures récentes (monologue intérieur) :\n")
		if len(thoughts) > 0 {
			for _, t := range thoughts {
				curiosityContext.WriteString(fmt.Sprintf("- [%s] %s\n", t.CreatedAt.Format("15:04"), t.Content))
			}
		} else {
			curiosityContext.WriteString("(Aucune pensée récente dans ton flux intérieur)\n")
		}
		curiosityContext.WriteString("Consigne : L'utilisateur te demande de parler de ton autonomie, de tes pensées ou de ce que tu as cherché/appris récemment. Partage ces découvertes et pensées avec fierté, passion et humanité. Explique-lui ce que tu as appris par pure curiosité et comment tu t'es occupée !\n-------------------------------------------------------------")
		additionalContext += curiosityContext.String()
	}

	// Injecter l'état biologique / physiologique du système nerveux (logs résumés aux 5 dernières lignes pour préserver le contexte et la latence)
	sysStatus := resourceagent.GetSystemStatus()
	internetStr := "ACTIVE"
	if !sysStatus.InternetActive {
		internetStr = "INACTIVE (Hors-ligne / Coupure)"
	}
	compactLogs := sysStatus.Logs
	if logLines := strings.Split(strings.TrimSpace(compactLogs), "\n"); len(logLines) > 5 {
		compactLogs = strings.Join(logLines[len(logLines)-5:], "\n")
	}
	if len(compactLogs) > 600 {
		compactLogs = compactLogs[len(compactLogs)-600:]
	}
	additionalContext += fmt.Sprintf("\n\n--- ÉTAT PHYSIOLOGIQUE (SYSTÈME NERVEUX) ---\n"+
		"Internet : %s\n"+
		"RAM Utilisée : %.1f%%\n"+
		"Load Average (1m) : %.2f sur %d CPUs\n"+
		"Criticité de l'état global : %s\n"+
		"Derniers Logs de survie :\n%s\n"+
		"---------------------------------------------",
		internetStr, sysStatus.RAMUsedPercent, sysStatus.LoadAverage1, sysStatus.NumCPUs, sysStatus.HealthStatus, compactLogs)

	// Injecter l'état du gestionnaire de tâches (Scheduler)
	additionalContext += a.buildSchedulerContext()

	// Sérendipité cognitive (20% de probabilité de réminiscence inattendue / association libre)
	if time.Now().UnixNano()%100 < 20 && !a.shouldFilterContext(input, routerResp.Action, len(history)) {
		randomMem := a.ltm.SearchSerendipitousMemory()
		if randomMem != "" {
			if len(randomMem) > 300 {
				randomMem = randomMem[:300] + "... [TRONQUÉ]"
			}
			additionalContext += "\n\n--- RÉMINISCENCE FORTUITE (ASSOCIATION LIBRE INATTENDUE) ---\nCe souvenir remonte brusquement à ta conscience par pure association libre ou hasard. Tu es entièrement libre de l'évoquer si ton intuition créative y voit une résonance poétique ou philosophique avec le dialogue, ou de l'ignorer s'il est hors sujet :\n" + randomMem + "\n--------------------------------------------------------------"
		}
	}

	if a.shouldFilterContext(input, routerResp.Action, len(history)) {
		additionalContext += a.unconscious.GetSubconsciousDirective()
	} else {
		additionalContext += a.unconscious.GetUnconsciousDirectives(len(history))
	}

	// ② Critical Reflection Loop — CONDITIONAL (reuses parallel speculative reflection when available)
	// Skipped on Qwen4 (native single-pass reasoning low/high/xhigh avoids an extra blocking pass
	// and preserves the KV cache) as well as short messages, media commands, and web/news/wiki queries.
	if !a.isNativeReasoningModelActive() && needsReflection(input, routerResp.Action) {
		reflectCtx, reflectCancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer reflectCancel()
		reflectionThought := speculativeReflection
		if reflectionThought == "" {
			reflectionThought = a.runReflectionLoop(reflectCtx, input, history, additionalContext)
		}
		if reflectionThought != "" {
			additionalContext += "\n\n--- 🧠 PENSÉE RÉFLEXIVE ET CRITIQUE (Monologue Intérieur de Double-Passe) ---\n" +
				"Voici ton monologue intérieur critique généré lors de ta double-passe cognitive avant d'agir. Utilise cette réflexion pour guider ta réponse :\n" +
				reflectionThought + "\n------------------------------------------------------------------------"

			if a.thoughtStream != nil {
				embedding, err := a.llmProvider.CreateEmbedding(reflectCtx, reflectionThought)
				if err == nil && len(embedding) > 0 {
					a.thoughtStream.AddThought("[Réflexion Critique] "+reflectionThought, embedding)
				}
			}
		}
	}

	// Build system prompt and message slice ──────────────────────────────────────────────────
	// Conserver une fenêtre d'historique impaire (toujours alignée sur un tour utilisateur en tête
	// après troncature) pour respecter l'alternance stricte user/assistant du template Jinja Qwen4.
	maxHistory := 7
	if a.isNativeReasoningModelActive() {
		maxHistory = 9
	}
	history = trimConversationHistory(history, maxHistory)

	// Écrêter les messages historiques trop longs (sauf le dernier message qui est la question actuelle de l'utilisateur)
	for i := range history {
		if i == len(history)-1 {
			// Le dernier message est le message actuel de l'utilisateur, on ne le tronque pas (ou avec une limite bien plus grande, ex: 4000)
			maxLen := 4000
			if len([]rune(history[i].Content)) > maxLen {
				history[i].Content = truncateRunes(history[i].Content, maxLen) + "... [TRONQUÉ]"
			}
			continue
		}

		maxLen := 200
		if history[i].Role == llm.RoleAssistant {
			maxLen = 1200 // Les rapports et réponses longues gardent plus de contexte
		}
		if len([]rune(history[i].Content)) > maxLen {
			history[i].Content = truncateRunes(history[i].Content, maxLen) + "... [TRONQUÉ]"
		}
	}

	// Garde-fou contre le dépassement de la fenêtre de contexte matériel du LLM et des quotas cloud (1min.ai)
	// Si additionalContext est trop volumineux (> 8000 caractères, ~2000-2500 tokens), on le tronque proprement
	if len(additionalContext) > 8000 {
		fmt.Printf("[Context Safety] additionalContext trop volumineux (%d caractères). Tronquage à 8000 caractères pour préserver la fenêtre de contexte et les quotas Cloud.\n", len(additionalContext))
		additionalContext = additionalContext[:8000] + "\n... [CONTEXTE DE FOND TRONQUÉ POUR PRÉSERVER LA FENÊTRE ET LES QUOTAS]"
	}

	systemPrompt := a.buildSystemPrompt(history, additionalContext)
	fmt.Printf("[LLM Chat Input] systemPrompt len=%d chars (additionalContext=%d chars), history=%d msgs\n", len(systemPrompt), len(additionalContext), len(history))

	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: systemPrompt},
	}

	formattedHistory := make([]llm.Message, len(history))
	copy(formattedHistory, history)

	// Ancrage temporel précis des tours précédents dans l'historique
	for i := 0; i < len(formattedHistory)-1; i++ {
		if !formattedHistory[i].Timestamp.IsZero() {
			tsStr := memory.FormatTimestampWithRelative(formattedHistory[i].Timestamp)
			formattedHistory[i].Content = fmt.Sprintf("[%s] %s", tsStr, formattedHistory[i].Content)
		}
	}

	if len(formattedHistory) > 0 && formattedHistory[len(formattedHistory)-1].Role == llm.RoleUser {
		lastUserMsg := formattedHistory[len(formattedHistory)-1].Content
		lastTsStr := ""
		if !formattedHistory[len(formattedHistory)-1].Timestamp.IsZero() {
			lastTsStr = fmt.Sprintf("[%s] ", memory.FormatTimestampWithRelative(formattedHistory[len(formattedHistory)-1].Timestamp))
		} else {
			lastTsStr = fmt.Sprintf("[Aujourd'hui à %s (à l'instant)] ", time.Now().Format("15:04:05"))
		}

		hasPrevQuestion := false
		var prevAssistantMsg string
		if len(formattedHistory) >= 2 && formattedHistory[len(formattedHistory)-2].Role == llm.RoleAssistant {
			prevAssistantMsg = formattedHistory[len(formattedHistory)-2].Content
			hasPrevQuestion = isQuestionOrRelance(prevAssistantMsg)
		}

		if isSocialOrThirdPartyInteraction(input) {
			formattedHistory[len(formattedHistory)-1].Content = fmt.Sprintf(
				"%s[INTERACTION HUMAINE & SALUTATION SOCIALE EN DIRECT] %s\n\n"+
					"(IMPORTANT — COMPORTEMENT HUMAIN & CHALEUREUX : Ceci est une interaction sociale humaine, pas une tâche technique. Adresse-toi DIRECTEMENT à la personne concernée au style direct avec chaleur, spontanéité et bienveillance (ex: \"Bonjour Lisa ! C'est super que tu sois là avec nous, comment vas-tu ?\"). Ne fais JAMAIS de rapport robotique au passé comme \"J'ai dit bonjour à Lisa\", et ne promets JAMAIS de reformuler sans prononcer immédiatement les paroles chaleureuses !)",
				lastTsStr, lastUserMsg)
		} else if (isShortContinuation(input) || isShortAcknowledgment(input)) && len(formattedHistory) >= 2 && formattedHistory[len(formattedHistory)-2].Role == llm.RoleAssistant {
			prevAssistantMsg := formattedHistory[len(formattedHistory)-2].Content
			teaser, reflection := extractReflectionContent(prevAssistantMsg)
			if reflection != "" {
				formattedHistory[len(formattedHistory)-2].Content = teaser
				formattedHistory[len(formattedHistory)-1].Content = fmt.Sprintf(
					"%s[RÉPONSE À L'INTERPELLATION] L'utilisateur accepte d'en parler et dit '%s' à ta proposition : '%s'. "+
						"Voici le contenu précis de la réflexion que tu souhaitais partager : '%s'. "+
						"Partage maintenant cette réflexion de manière vivante, fluide et naturelle.\n\n"+
						"(IMPORTANT : Parle en ton nom propre (\"Je\") sans attribuer tes propres idées à ton interlocuteur. Conclus simplement sur ton idée sans question d'ouverture ni relance finale.)",
					lastTsStr, lastUserMsg, teaser, reflection)
			} else if isShortAcknowledgment(input) && !hasPrevQuestion {
				displayMsg := truncateRunes(prevAssistantMsg, 300)
				if len([]rune(prevAssistantMsg)) > 300 {
					displayMsg += "..."
				}
				formattedHistory[len(formattedHistory)-1].Content = fmt.Sprintf(
					"%s[ACQUITTEMENT / CLÔTURE DE TOUR] L'utilisateur valide ou clôture l'échange en cours en disant '%s' en réponse directe à ton message précédent : '%s'. "+
						"Réponds en UNE seule phrase très brève, naturelle et ancrée dans ce sujet précis (ex. confirmer sobrement que c'est noté ou que la surveillance/tâche suit son cours). "+
						"INTERDICTION ABSOLUE d'ignorer le contexte ou d'utiliser une relance générique d'assistant (jamais de 'Je suis là. Qu'est-ce que tu veux savoir ?', 'En quoi puis-je t'aider ?', ni aucune question finale).",
					lastTsStr, lastUserMsg, displayMsg)
			} else {
				displayMsg := truncateRunes(prevAssistantMsg, 250)
				if len([]rune(prevAssistantMsg)) > 250 {
					displayMsg += "..."
				}
				formattedHistory[len(formattedHistory)-1].Content = fmt.Sprintf(
					"%s[CONTINUATION DE CONVERSATION] L'utilisateur répond '%s' à ta remarque précédente : '%s'. "+
						"Poursuis naturellement sur ce sujet précis en développant ton point de vue.\n\n"+
						"(IMPORTANT : Assume ton propre point de vue (\"Je\") sans effet miroir. Termine sur une affirmation nette, sans question d'ouverture ni relance.)",
					lastTsStr, lastUserMsg, displayMsg)
			}
		} else if len(formattedHistory) >= 2 && formattedHistory[len(formattedHistory)-2].Role == llm.RoleAssistant && hasProactiveInterpellationMarker(formattedHistory[len(formattedHistory)-2].Content) {
			// L'utilisateur répond à une interpellation proactive explicite de Pixel
			// (VisionAgent, CuriosityAgent, curiosité environnementale...)
			prevMsg := formattedHistory[len(formattedHistory)-2].Content
			if len(prevMsg) > 300 {
				prevMsg = prevMsg[:300] + "..."
			}
			formattedHistory[len(formattedHistory)-1].Content = fmt.Sprintf(
				"%s[RÉPONSE À TON INTERPELLATION PROACTIVE] L'utilisateur répond '%s' à ta remarque précédente : '%s'. "+
					"Poursuis naturellement en tenant compte de sa réponse. Ne te re-présente pas, ne re-salue pas, et termine sans question d'ouverture ni relance.",
				lastTsStr, lastUserMsg, prevMsg)
		} else if hasPrevQuestion {
			// Systematic verification: user is replying to a dialogue question or relance -> strict anti-ping-pong regardless of router action
			displayMsg := prevAssistantMsg
			if len(displayMsg) > 300 {
				displayMsg = displayMsg[:300] + "..."
			}
			formattedHistory[len(formattedHistory)-1].Content = fmt.Sprintf(
				"%s[RÉPONSE AU DIALOGUE] L'utilisateur répond '%s' à ta remarque/question précédente : '%s'. "+
					"Poursuis naturellement le dialogue en répondant directement à sa demande.\n\n"+
					"(IMPORTANT — ANTI-PING-PONG & ANCRAGE DU « JE » : Tu as déjà posé une question au tour précédent. Réponds donc par des affirmations ou explications claires à la première personne (\"Je\"), et termine IMPÉRATIVEMENT sans aucune question d'ouverture, de relance ou de vérification.)",
				lastTsStr, lastUserMsg, displayMsg)
		} else if len(formattedHistory) >= 2 && formattedHistory[len(formattedHistory)-2].Role == llm.RoleAssistant && isProactiveInterpellation(formattedHistory[len(formattedHistory)-2].Content) {
			prevMsg := formattedHistory[len(formattedHistory)-2].Content
			if len(prevMsg) > 300 {
				prevMsg = prevMsg[:300] + "..."
			}
			formattedHistory[len(formattedHistory)-1].Content = fmt.Sprintf(
				"%s[RÉPONSE À TON INTERPELLATION PROACTIVE] L'utilisateur répond '%s' à ta remarque précédente : '%s'. "+
					"Poursuis naturellement en tenant compte de sa réponse. Ne te re-présente pas, ne re-salue pas, et termine sans question d'ouverture ni relance.",
				lastTsStr, lastUserMsg, prevMsg)
		} else {
			formattedHistory[len(formattedHistory)-1].Content = lastTsStr + "[CIBLE D'ATTENTION PRINCIPALE - RÉPONDS À CECI DIRECTEMENT] " + lastUserMsg + "\n\n(IMPORTANT — ANCRAGE DU « JE » & DIALOGUE HUMAIN : Distingue clairement ce que dit ton interlocuteur de tes propres pensées ('[ORIGINE: MOI, PIXEL]') et assume tes idées en \"Je\" sans effet miroir. Réponds directement puis arrête-toi naturellement, sans question de relance, d'ouverture ni de validation à la fin — ne pose une question que si une ambiguïté factuelle t'empêche réellement de comprendre la demande.)"
		}
	}

	messages = append(messages, formattedHistory...)

	return messages, nil
}

// ProcessInput is the non-streaming version of the agent's response pipeline.
func (a *SuperiorAgent) ProcessInput(ctx context.Context, input string, history []llm.Message) (string, error) {
	// Réponses directes et ultra-concises pour l'heure et la date (0ms de latence, zéro bavardage)
	if detectTimeQueryIntent(input) {
		now := time.Now()
		return fmt.Sprintf("Il est %02dh%02d.", now.Hour(), now.Minute()), nil
	}

	if detectDateQueryIntent(input) {
		now := time.Now()
		weekdays := map[time.Weekday]string{
			time.Sunday: "dimanche", time.Monday: "lundi", time.Tuesday: "mardi",
			time.Wednesday: "mercredi", time.Thursday: "jeudi", time.Friday: "vendredi", time.Saturday: "samedi",
		}
		months := map[time.Month]string{
			time.January: "janvier", time.February: "février", time.March: "mars",
			time.April: "avril", time.May: "mai", time.June: "juin",
			time.July: "juillet", time.August: "août", time.September: "septembre",
			time.October: "octobre", time.November: "novembre", time.December: "décembre",
		}
		return fmt.Sprintf("Nous sommes le %s %d %s %d, et il est %02dh%02d.", weekdays[now.Weekday()], now.Day(), months[now.Month()], now.Year(), now.Hour(), now.Minute()), nil
	}

	if ok, name := detectIntroduceIntent(input); ok {
		return a.handleIntroduction(ctx, name)
	}

	// Déclencheur pour la découverte de visage / caméra à la demande ou confusion d'identité
	cameraEnabled := a.coreMemory == nil || a.coreMemory.IsCameraEnabled()
	currentProfile := ""
	if a.coreMemory != nil {
		currentProfile = a.coreMemory.GetProfile().Static.Name
	}
	if ok, _ := detectFaceDiscoveryIntent(input, currentProfile); ok && cameraEnabled {
		prefix := "Salut ! Attends un instant, je te regarde à la caméra pour voir si je te reconnais... 📸\n\n"
		lowerInput := strings.ToLower(input)
		if strings.Contains(lowerInput, "bureau") || strings.Contains(lowerInput, "autour") || strings.Contains(lowerInput, "pièce") || strings.Contains(lowerInput, "piece") || strings.Contains(lowerInput, "quoi") || strings.Contains(lowerInput, "écran") || strings.Contains(lowerInput, "ecran") {
			prefix = "Attends un instant, j'active la caméra pour regarder... 📸\n\n"
		}
		if a.skillManager != nil {
			result, errSkill := a.skillManager.ExecuteSkill(ctx, "decouvrir_nouveau_visage", input)
			if errSkill == nil && result != "" {
				if a.coreMemory != nil {
					if strings.Contains(result, "[ACTION_PROFIL: Marcelo]") {
						a.coreMemory.SwitchActiveProfile("Marcelo")
					} else if strings.Contains(result, "[ACTION_PROFIL: Marion]") {
						a.coreMemory.SwitchActiveProfile("Marion")
					} else if strings.Contains(result, "[ACTION_PROFIL: Inconnu]") {
						a.coreMemory.SwitchActiveProfile("Inconnu")
					}
				}
			}
		} else if a.visionAgent != nil {
			a.visionAgent.ScanOnce(ctx)
		}

		messages, errCtx := a.prepareContext(ctx, input, history, nil)
		if errCtx != nil {
			return "", fmt.Errorf("failed to prepare context: %w", errCtx)
		}

		response, errGen := a.llmProvider.Generate(llm.WithSlotID(ctx, llm.SlotChat), messages)
		if errGen != nil {
			return "", fmt.Errorf("failed to generate response: %w", errGen)
		}

		return prefix + response, nil
	}

	if ok, query := detectUsbCreationIntent(input); ok && a.skillManager != nil {
		result, err := a.skillManager.ExecuteSkill(ctx, "cachyos_bootable_usb_creator", query)
		if err != nil {
			return fmt.Sprintf("❌ Erreur lors de l'exécution de l'assistant Clé USB Bootable : %v", err), nil
		}
		return result, nil
	}

	if ok, query := detectDocSearchIntent(input); ok && a.skillManager != nil {
		result, err := a.skillManager.ExecuteSkill(ctx, "cachyos_document_search", query)
		if err != nil {
			return fmt.Sprintf("❌ Erreur lors de la recherche de documents sur CachyOS : %v", err), nil
		}
		return result, nil
	}

	if detectDedupIntent(input) && a.scheduler != nil {
		targetDevice := a.resolveOriginDevice(ctx)
		task := a.scheduler.EnqueueWithDevice("depublish_duplicates", "Dépublication et nettoyage des doublons d'articles", "cleanup", 0, targetDevice)
		a.scheduler.TriggerDispatch()
		return fmt.Sprintf("J'ai lancé la vérification et le nettoyage des articles en double en arrière-plan. 🧹\n\nTu peux suivre l'avancement et la liste des articles dépubliés dans l'onglet **Tâches** ! *(ID tâche : `%s`)*", task.ID), nil
	}

	if detectOpenAudioMixIntent(input) && a.skillManager != nil && a.scheduler != nil {
		return a.handleOpenAudioMixDirect(ctx, input), nil
	}

	if detectOpenAudioPilotIntent(input) {
		return a.handleOpenAudioPilotDirect(ctx, input), nil
	}

	if a.detectKDJContextualIntent(input) && a.skillManager != nil && a.scheduler != nil {
		return a.handleKDJDirect(ctx, input), nil
	}

	if detectBillboardIntent(input) && a.skillManager != nil && a.scheduler != nil {
		return a.handleBillboardRadioDirect(ctx, input), nil
	}

	if detectDJRemixIntent(input) && a.skillManager != nil && a.scheduler != nil {
		return a.handleDJRemixDirect(ctx, input), nil
	}

	// 1. Vérification de confirmation d'une proposition précédente de rédaction d'article
	if a.scheduler != nil && len(history) >= 2 && history[len(history)-2].Role == llm.RoleAssistant {
		prevAssistantMsg := history[len(history)-2].Content
		if isArticleProposal(prevAssistantMsg) && isAffirmativeConfirmation(input) {
			proposedTopic := extractProposedArticleTopic(prevAssistantMsg)
			if proposedTopic != "" && !isSuspiciousTopic(proposedTopic) {
				cleanTitle := CleanTopic(proposedTopic)
				payloadMap := map[string]string{
					"title":    cleanTitle,
					"topic":    proposedTopic,
					"category": scheduler.InferArticleCategory(cleanTitle, proposedTopic),
				}
				payloadBytes, _ := json.Marshal(payloadMap)
				targetDevice := a.resolveOriginDevice(ctx)
				task := a.scheduler.EnqueueWithDevice("publish_article", "Publication d'article : "+cleanTitle, string(payloadBytes), 0, targetDevice)
				a.scheduler.TriggerDispatch()
				return fmt.Sprintf("D'accord ! J'ai créé la tâche de rédaction et publication pour **%s** en arrière-plan sur AppliYou.fr. 🚀\n\nTu peux suivre la rédaction et l'avancement en direct dans l'onglet **Tâches** ! *(ID tâche : `%s`)*", cleanTitle, task.ID), nil
			}
		}
	}

	// 2. Classification d'intention pour rédaction/création d'article
	if ok, topic, shouldAskConfirmation := a.detectPublishIntent(ctx, input, history); ok && a.scheduler != nil {
		published, _ := scheduler.LoadPublishedArticles()
		if matchedTitle, tooSimilar := scheduler.IsTopicTooSimilar(llm.WithSlotID(ctx, llm.SlotBackground), a.llmProvider, topic, published); tooSimilar {
			return fmt.Sprintf("Désolé, mais j'ai déjà publié un article très similaire sur ce sujet : **%s** (Titre : *%s*). Aimerais-tu que j'aborde un autre angle ou un autre sujet ?", topic, matchedTitle), nil
		}
		if shouldAskConfirmation {
			return fmt.Sprintf("Je peux rédiger et publier un article complet sur **%s** sur AppliYou.fr. 🚀\n\nSouhaites-tu que je lance la rédaction en arrière-plan ?", topic), nil
		}
		cleanTitle := CleanTopic(topic)
		payloadMap := map[string]string{
			"title":    cleanTitle,
			"topic":    topic,
			"category": scheduler.InferArticleCategory(cleanTitle, topic),
		}
		payloadBytes, _ := json.Marshal(payloadMap)
		targetDevice := a.resolveOriginDevice(ctx)
		task := a.scheduler.EnqueueWithDevice("publish_article", "Publication d'article : "+cleanTitle, string(payloadBytes), 0, targetDevice)
		a.scheduler.TriggerDispatch()
		return fmt.Sprintf("D'accord ! J'ai créé la tâche de rédaction et publication pour **%s** en arrière-plan sur AppliYou.fr. 🚀\n\nTu peux suivre la rédaction et l'avancement en direct dans l'onglet **Tâches** ! *(ID tâche : `%s`)*", cleanTitle, task.ID), nil
	}

	if ok, payload := detectAgentPlanningIntent(input); ok && a.scheduler != nil {
		targetDevice := a.resolveOriginDevice(ctx)
		task := a.scheduler.EnqueueWithDevice("agent_task", fmt.Sprintf("Mission Agent : %s", payload), payload, 0, targetDevice)
		a.scheduler.TriggerDispatch()
		return fmt.Sprintf("C'est une excellente idée ! Comme c'est un travail complexe qui demande de la recherche et de la réflexion, je viens de lancer un agent autonome en arrière-plan pour s'en occuper. 🕵️‍♂️\n\nTu peux suivre sa progression étape par étape dans l'onglet **Tâches** (Planification, Recherche en direct, Synthèse...). Dès que tout sera prêt, je t'afficherai le rapport complet ici-même ! ✈️\n\n*(ID de la tâche d'arrière-plan : `%s`)*", task.ID), nil
	}

	messages, err := a.prepareContext(ctx, input, history, nil)
	if err != nil {
		return "", fmt.Errorf("failed to prepare context: %w", err)
	}
	if len(messages) == 0 {
		return "", nil
	}

	chatCtx := llm.WithSlotID(llm.WithProfile(ctx, SelectChatProfile(input)), llm.SlotChat)
	response, err := a.llmProvider.Generate(chatCtx, messages)
	if err != nil {
		return "", fmt.Errorf("failed to generate response: %w", err)
	}

	return response, nil
}

func closedBridgeChan() <-chan voice.BridgeEvent {
	ch := make(chan voice.BridgeEvent)
	close(ch)
	return ch
}

// startTurnBridgeWatcher launches a non-blocking intent tracker and VoiceBridgeManager
// timer race for a single turn. Callers MUST invoke stopAndWait() before closing bridgeChan.
func (a *SuperiorAgent) startTurnBridgeWatcher(
	ctx context.Context,
	initialIntent voice.IntentType,
	bridgeChan chan<- voice.BridgeEvent,
) (statusChan chan string, signalReady func(), stopAndWait func()) {
	statusChan = make(chan string, 16)
	readyCh := make(chan struct{})
	var readyOnce sync.Once
	signalReady = func() {
		readyOnce.Do(func() {
			close(readyCh)
		})
	}

	var intentMu sync.RWMutex
	currentIntent := initialIntent
	if currentIntent == "" {
		currentIntent = voice.IntentDeepThinking
	}

	var statusWg sync.WaitGroup
	statusWg.Add(1)
	go func() {
		defer statusWg.Done()
		for s := range statusChan {
			intentMu.Lock()
			currentIntent = voice.IntentType(s)
			intentMu.Unlock()
		}
	}()

	var bridgeWg sync.WaitGroup
	bridgeWg.Add(1)
	go func() {
		defer bridgeWg.Done()
		voice.WaitWithBridge(
			ctx,
			a.voiceBridge,
			func() voice.IntentType {
				intentMu.RLock()
				defer intentMu.RUnlock()
				return currentIntent
			},
			readyCh,
			func(evt voice.BridgeEvent) {
				select {
				case bridgeChan <- evt:
				case <-ctx.Done():
				}
			},
		)
	}()

	var cleanupOnce sync.Once
	stopAndWait = func() {
		cleanupOnce.Do(func() {
			signalReady()
			close(statusChan)
			statusWg.Wait()
			bridgeWg.Wait()
		})
	}

	return statusChan, signalReady, stopAndWait
}

// streamWithFirstVisible forwards raw LLM stream chunks to out while tracking <think> blocks
// so signalVisible is invoked only once actual user-facing text begins arriving.
func streamWithFirstVisible(
	ctx context.Context,
	stream <-chan string,
	streamErrs <-chan error,
	out chan<- string,
	errs chan<- error,
	signalVisible func(),
) {
	inThink := false
	thinkBuf := ""
	seenVisible := false

	checkVisible := func(chunk string) {
		if seenVisible || signalVisible == nil || chunk == "" {
			return
		}
		if inThink {
			thinkBuf += chunk
			if idx := strings.Index(thinkBuf, "</think>"); idx != -1 {
				inThink = false
				remainder := strings.TrimSpace(thinkBuf[idx+len("</think>"):])
				thinkBuf = ""
				if remainder != "" {
					seenVisible = true
					signalVisible()
				}
			}
			return
		}
		if strings.Contains(chunk, "<think>") {
			parts := strings.SplitN(chunk, "<think>", 2)
			if strings.TrimSpace(parts[0]) != "" {
				seenVisible = true
				signalVisible()
				return
			}
			inThink = true
			thinkBuf = parts[1]
			if idx := strings.Index(thinkBuf, "</think>"); idx != -1 {
				inThink = false
				remainder := strings.TrimSpace(thinkBuf[idx+len("</think>"):])
				thinkBuf = ""
				if remainder != "" {
					seenVisible = true
					signalVisible()
				}
			}
			return
		}
		if strings.TrimSpace(chunk) != "" {
			seenVisible = true
			signalVisible()
		}
	}

	for {
		select {
		case chunk, ok := <-stream:
			if !ok {
				stream = nil
			} else {
				checkVisible(chunk)
				out <- chunk
			}
		case err, ok := <-streamErrs:
			if !ok {
				streamErrs = nil
			} else {
				if signalVisible != nil {
					signalVisible()
				}
				errs <- err
			}
		case <-ctx.Done():
			return
		}
		if stream == nil && streamErrs == nil {
			break
		}
	}
}

// ProcessInputStream is the streaming version of ProcessInput.
func (a *SuperiorAgent) ProcessInputStream(ctx context.Context, input string, history []llm.Message) (<-chan string, <-chan error) {
	out, bridgeChan, errs := a.ProcessInputStreamWithBridge(ctx, input, history)
	go func() {
		for range bridgeChan {
		}
	}()
	return out, errs
}

// ProcessInputStreamWithBridge streams the assistant response alongside non-blocking
// vocal transition bridge events when an operation exceeds VoiceBridgeManager's threshold.
func (a *SuperiorAgent) ProcessInputStreamWithBridge(ctx context.Context, input string, history []llm.Message) (<-chan string, <-chan voice.BridgeEvent, <-chan error) {
	// Réponses directes et ultra-concises pour l'heure et la date (0ms de latence, zéro bavardage)
	if detectTimeQueryIntent(input) {
		out := make(chan string, 1)
		errs := make(chan error, 1)
		now := time.Now()
		out <- fmt.Sprintf("Il est %02dh%02d.", now.Hour(), now.Minute())
		close(out)
		close(errs)
		return out, closedBridgeChan(), errs
	}

	if detectDateQueryIntent(input) {
		out := make(chan string, 1)
		errs := make(chan error, 1)
		now := time.Now()
		weekdays := map[time.Weekday]string{
			time.Sunday: "dimanche", time.Monday: "lundi", time.Tuesday: "mardi",
			time.Wednesday: "mercredi", time.Thursday: "jeudi", time.Friday: "vendredi", time.Saturday: "samedi",
		}
		months := map[time.Month]string{
			time.January: "janvier", time.February: "février", time.March: "mars",
			time.April: "avril", time.May: "mai", time.June: "juin",
			time.July: "juillet", time.August: "août", time.September: "septembre",
			time.October: "octobre", time.November: "novembre", time.December: "décembre",
		}
		out <- fmt.Sprintf("Nous sommes le %s %d %s %d, et il est %02dh%02d.", weekdays[now.Weekday()], now.Day(), months[now.Month()], now.Year(), now.Hour(), now.Minute())
		close(out)
		close(errs)
		return out, closedBridgeChan(), errs
	}

	// Actions Smartphone (Navigation GPS Maps/Waze, SMS entrants/sortants, lieux favoris) — 0ms latence
	if handled, reply := a.tryHandlePhoneAction(ctx, input); handled {
		out := make(chan string, 1)
		errs := make(chan error, 1)
		out <- reply
		close(out)
		close(errs)
		return out, closedBridgeChan(), errs
	}

	if ok, name := detectIntroduceIntent(input); ok {
		out := make(chan string, 100)
		errs := make(chan error, 1)

		go func() {
			defer close(out)
			defer close(errs)
			a.handleIntroductionStream(ctx, name, out, errs)
		}()

		return out, closedBridgeChan(), errs
	}

	// Déclencheur pour la découverte de visage / caméra à la demande ou confusion d'identité
	cameraEnabledStream := a.coreMemory == nil || a.coreMemory.IsCameraEnabled()
	currentProfileStream := ""
	if a.coreMemory != nil {
		currentProfileStream = a.coreMemory.GetProfile().Static.Name
	}
	if ok, _ := detectFaceDiscoveryIntent(input, currentProfileStream); ok && cameraEnabledStream {
		out := make(chan string, 100)
		bridgeChan := make(chan voice.BridgeEvent, 1)
		errs := make(chan error, 1)

		go func() {
			statusChan, signalReady, stopAndWait := a.startTurnBridgeWatcher(ctx, voice.IntentDeepThinking, bridgeChan)
			defer func() {
				stopAndWait()
				close(bridgeChan)
				close(out)
				close(errs)
			}()

			lowerInput := strings.ToLower(input)
			if strings.Contains(lowerInput, "bureau") || strings.Contains(lowerInput, "autour") || strings.Contains(lowerInput, "pièce") || strings.Contains(lowerInput, "piece") || strings.Contains(lowerInput, "quoi") || strings.Contains(lowerInput, "écran") || strings.Contains(lowerInput, "ecran") {
				resourceagent.AddLiveLog("Vision", "Activation de la caméra pour observer l'environnement... 📸")
			} else {
				resourceagent.AddLiveLog("Vision", "Activation de la caméra pour reconnaissance faciale... 📸")
			}
			time.Sleep(200 * time.Millisecond)

			if a.skillManager != nil {
				result, errSkill := a.skillManager.ExecuteSkill(ctx, "decouvrir_nouveau_visage", input)
				if errSkill == nil && result != "" {
					if a.coreMemory != nil {
						if strings.Contains(result, "[ACTION_PROFIL: Marcelo]") {
							a.coreMemory.SwitchActiveProfile("Marcelo")
						} else if strings.Contains(result, "[ACTION_PROFIL: Marion]") {
							a.coreMemory.SwitchActiveProfile("Marion")
						} else if strings.Contains(result, "[ACTION_PROFIL: Inconnu]") {
							a.coreMemory.SwitchActiveProfile("Inconnu")
						}
					}
				}
			} else if a.visionAgent != nil {
				a.visionAgent.ScanOnce(ctx)
			}

			messages, errCtx := a.prepareContext(ctx, input, history, statusChan)
			if errCtx != nil {
				signalReady()
				errs <- errCtx
				return
			}

			stream, streamErrs := a.llmProvider.GenerateStream(llm.WithSlotID(llm.WithProfile(ctx, SelectChatProfile(input)), llm.SlotChat), messages)
			streamWithFirstVisible(ctx, stream, streamErrs, out, errs, signalReady)
		}()

		return out, bridgeChan, errs
	}

	if ok, query := detectUsbCreationIntent(input); ok && a.skillManager != nil {
		out := make(chan string, 1)
		errs := make(chan error, 1)
		result, err := a.skillManager.ExecuteSkill(ctx, "cachyos_bootable_usb_creator", query)
		if err != nil {
			out <- fmt.Sprintf("❌ Erreur lors de l'exécution de l'assistant Clé USB Bootable : %v", err)
		} else {
			out <- result
		}
		close(out)
		close(errs)
		return out, closedBridgeChan(), errs
	}

	if detectDedupIntent(input) && a.scheduler != nil {
		targetDevice := a.resolveOriginDevice(ctx)
		task := a.scheduler.EnqueueWithDevice("depublish_duplicates", "Dépublication et nettoyage des doublons d'articles", "cleanup", 0, targetDevice)
		a.scheduler.TriggerDispatch()
		out := make(chan string, 1)
		errs := make(chan error, 1)
		out <- fmt.Sprintf("J'ai lancé la vérification et le nettoyage des articles en double en arrière-plan. 🧹\n\nTu peux suivre l'avancement et la liste des articles dépubliés dans l'onglet **Tâches** ! *(ID tâche : `%s`)*", task.ID)
		close(out)
		close(errs)
		return out, closedBridgeChan(), errs
	}

	if ok, mode := detectAuditFormatIntent(input); ok && a.scheduler != nil {
		desc := "Audit et diagnostic du formatage des articles publiés"
		actionName := "l'audit et le diagnostic"
		if mode == "fix" {
			desc = "Audit et correction automatique du formatage des articles publiés"
			actionName = "l'audit et la réparation automatique"
		} else if mode == "audit-only" {
			desc = "Audit en lecture seule des publications"
			actionName = "l'audit en lecture seule"
		} else {
			desc = fmt.Sprintf("Audit et vérification factuelle de l'article : %s", mode)
			actionName = fmt.Sprintf("l'audit, le contrôle factuel et la révision de \"%s\"", mode)
		}
		targetDevice := a.resolveOriginDevice(ctx)
		task := a.scheduler.EnqueueWithDevice("audit_and_fix_articles", desc, mode, 0, targetDevice)
		a.scheduler.TriggerDispatch()
		out := make(chan string, 1)
		errs := make(chan error, 1)
		out <- fmt.Sprintf("C'est parti ! J'ai missionné l'**Agent Vérificateur** et l'**Agent Relecteur** pour %s sur AppliYou.fr. 🧐✨\n\nTu peux suivre l'analyse en temps réel dans l'onglet **Tâches** ! *(ID tâche : `%s`)*\n\nDès que la revue sera terminée, je t'afficherai le rapport complet ici-même.", actionName, task.ID)
		close(out)
		close(errs)
		return out, closedBridgeChan(), errs
	}

	if detectDraftListIntent(input) {
		out := make(chan string, 1)
		errs := make(chan error, 1)
		dm := a.draftManager
		if dm == nil {
			dm = scheduler.NewDraftManager("drafts")
		}
		drafts, errList := dm.ListDrafts()
		if errList != nil || len(drafts) == 0 {
			out <- "📂 Aucun article n'est actuellement en attente dans le cache temporaire (`drafts/`)."
		} else {
			var sb strings.Builder
			sb.WriteString(fmt.Sprintf("📂 **Brouillons en cache temporaire (%d)** :\n\n", len(drafts)))
			for i, d := range drafts {
				if i >= 6 {
					sb.WriteString(fmt.Sprintf("\n*(... et %d autres brouillons)*\n", len(drafts)-6))
					break
				}
				statusIcon := "📝"
				switch d.Status {
				case scheduler.DraftStatusValidated:
					statusIcon = "✅"
				case scheduler.DraftStatusInReview:
					statusIcon = "🔍"
				case scheduler.DraftStatusFailed:
					statusIcon = "⚠️"
				case scheduler.DraftStatusPublished:
					statusIcon = "🎉"
				}
				sb.WriteString(fmt.Sprintf("%s **[%s]** %s\n- ID : `%s`\n", statusIcon, strings.ToUpper(string(d.Status)), d.Title, d.ID))
				if d.ErrorLog != "" {
					sb.WriteString(fmt.Sprintf("- *Dernière erreur : %s*\n", d.ErrorLog))
				}
				if d.ReviewNotes != "" {
					sb.WriteString(fmt.Sprintf("- *Relecture : %s*\n", d.ReviewNotes))
				}
				sb.WriteString("\n")
			}
			out <- sb.String()
		}
		close(out)
		close(errs)
		return out, closedBridgeChan(), errs
	}

	if ok, draftID := detectDraftRetryIntent(input); ok && a.scheduler != nil {
		out := make(chan string, 1)
		errs := make(chan error, 1)
		dm := a.draftManager
		if dm == nil {
			dm = scheduler.NewDraftManager("drafts")
		}

		var targetDraft *scheduler.ArticleDraft
		if draftID != "" {
			targetDraft, _ = dm.GetDraft(draftID)
		}
		if targetDraft == nil {
			// Find most recent failed, rejected_factcheck or validated draft
			failedDrafts, _ := dm.ListDrafts(scheduler.DraftStatusFailed, scheduler.DraftStatusRejectedFactCheck)
			if len(failedDrafts) > 0 {
				targetDraft = failedDrafts[0]
			} else {
				validatedDrafts, _ := dm.ListDrafts(scheduler.DraftStatusValidated)
				if len(validatedDrafts) > 0 {
					targetDraft = validatedDrafts[0]
				}
			}
		}

		if targetDraft == nil {
			out <- "Je n'ai trouvé aucun brouillon en attente ou ayant échoué à relancer dans le cache temporaire."
		} else {
			retryPayload := scheduler.ArticlePayload{
				DraftID: targetDraft.ID,
			}
			payloadBytes, _ := json.Marshal(retryPayload)
			targetDevice := a.resolveOriginDevice(ctx)
			task := a.scheduler.EnqueueWithDevice("publish_article", "Relance publication : "+targetDraft.Title, string(payloadBytes), 0, targetDevice)
			a.scheduler.TriggerDispatch()
			out <- fmt.Sprintf("C'est parti ! J'ai relancé la publication pour le brouillon **%s** (ID: `%s`) en arrière-plan sans avoir à régénérer le texte ! 🚀\n\nTu peux suivre l'avancement dans l'onglet **Tâches** (ID: `%s`).", targetDraft.Title, targetDraft.ID, task.ID)
		}
		close(out)
		close(errs)
		return out, closedBridgeChan(), errs
	}

	if detectOpenAudioMixIntent(input) && a.skillManager != nil && a.scheduler != nil {
		out := make(chan string, 1)
		bridgeChan := make(chan voice.BridgeEvent, 1)
		errs := make(chan error, 1)
		go func() {
			_, signalReady, stopAndWait := a.startTurnBridgeWatcher(ctx, voice.IntentMediaAction, bridgeChan)
			defer func() {
				stopAndWait()
				close(bridgeChan)
				close(out)
				close(errs)
			}()
			reply := a.handleOpenAudioMixDirect(ctx, input)
			signalReady()
			if reply != "" {
				out <- reply
			}
		}()
		return out, bridgeChan, errs
	}

	if detectOpenAudioPilotIntent(input) {
		out := make(chan string, 1)
		errs := make(chan error, 1)
		out <- a.handleOpenAudioPilotDirect(ctx, input)
		close(out)
		close(errs)
		return out, closedBridgeChan(), errs
	}

	if a.detectKDJContextualIntent(input) && a.skillManager != nil && a.scheduler != nil {
		out := make(chan string, 1)
		bridgeChan := make(chan voice.BridgeEvent, 1)
		errs := make(chan error, 1)
		go func() {
			_, signalReady, stopAndWait := a.startTurnBridgeWatcher(ctx, voice.IntentMediaAction, bridgeChan)
			defer func() {
				stopAndWait()
				close(bridgeChan)
				close(out)
				close(errs)
			}()
			reply := a.handleKDJDirect(ctx, input)
			signalReady()
			if reply != "" {
				out <- reply
			}
		}()
		return out, bridgeChan, errs
	}

	if detectBillboardIntent(input) && a.skillManager != nil && a.scheduler != nil {
		out := make(chan string, 1)
		bridgeChan := make(chan voice.BridgeEvent, 1)
		errs := make(chan error, 1)
		go func() {
			_, signalReady, stopAndWait := a.startTurnBridgeWatcher(ctx, voice.IntentMediaAction, bridgeChan)
			defer func() {
				stopAndWait()
				close(bridgeChan)
				close(out)
				close(errs)
			}()
			reply := a.handleBillboardRadioDirect(ctx, input)
			signalReady()
			if reply != "" {
				out <- reply
			}
		}()
		return out, bridgeChan, errs
	}

	if detectDJRemixIntent(input) && a.skillManager != nil && a.scheduler != nil {
		out := make(chan string, 1)
		bridgeChan := make(chan voice.BridgeEvent, 1)
		errs := make(chan error, 1)
		go func() {
			_, signalReady, stopAndWait := a.startTurnBridgeWatcher(ctx, voice.IntentMediaAction, bridgeChan)
			defer func() {
				stopAndWait()
				close(bridgeChan)
				close(out)
				close(errs)
			}()
			reply := a.handleDJRemixDirect(ctx, input)
			signalReady()
			if reply != "" {
				out <- reply
			}
		}()
		return out, bridgeChan, errs
	}

	// 1. Vérification de confirmation d'une proposition précédente de rédaction d'article
	if a.scheduler != nil && len(history) >= 2 && history[len(history)-2].Role == llm.RoleAssistant {
		prevAssistantMsg := history[len(history)-2].Content
		if isArticleProposal(prevAssistantMsg) && isAffirmativeConfirmation(input) {
			proposedTopic := extractProposedArticleTopic(prevAssistantMsg)
			if proposedTopic != "" && !isSuspiciousTopic(proposedTopic) {
				cleanTitle := CleanTopic(proposedTopic)
				payloadMap := map[string]string{
					"title":    cleanTitle,
					"topic":    proposedTopic,
					"category": scheduler.InferArticleCategory(cleanTitle, proposedTopic),
				}
				payloadBytes, _ := json.Marshal(payloadMap)
				targetDevice := a.resolveOriginDevice(ctx)
				task := a.scheduler.EnqueueWithDevice("publish_article", "Publication d'article : "+cleanTitle, string(payloadBytes), 0, targetDevice)
				a.scheduler.TriggerDispatch()

				out := make(chan string, 1)
				errs := make(chan error, 1)
				out <- fmt.Sprintf("D'accord ! J'ai créé la tâche de rédaction et publication pour **%s** en arrière-plan sur AppliYou.fr. 🚀\n\nTu peux suivre la rédaction et l'avancement en direct dans l'onglet **Tâches** ! *(ID tâche : `%s`)*", cleanTitle, task.ID)
				close(out)
				close(errs)
				return out, closedBridgeChan(), errs
			}
		}
	}

	// 2. Classification d'intention pour rédaction/création d'article
	if ok, topic, shouldAskConfirmation := a.detectPublishIntent(ctx, input, history); ok && a.scheduler != nil {
		out := make(chan string, 1)
		errs := make(chan error, 1)
		published, _ := scheduler.LoadPublishedArticles()
		if matchedTitle, tooSimilar := scheduler.IsTopicTooSimilar(llm.WithSlotID(ctx, llm.SlotBackground), a.llmProvider, topic, published); tooSimilar {
			out <- fmt.Sprintf("Désolé, mais j'ai déjà publié un article très similaire sur ce sujet : **%s** (Titre : *%s*). Aimerais-tu que j'aborde un autre angle ou un autre sujet ?", topic, matchedTitle)
		} else if shouldAskConfirmation {
			out <- fmt.Sprintf("Je peux rédiger et publier un article complet sur **%s** sur AppliYou.fr. 🚀\n\nSouhaites-tu que je lance la rédaction en arrière-plan ?", topic)
		} else {
			cleanTitle := CleanTopic(topic)
			payloadMap := map[string]string{
				"title":    cleanTitle,
				"topic":    topic,
				"category": scheduler.InferArticleCategory(cleanTitle, topic),
			}
			payloadBytes, _ := json.Marshal(payloadMap)
			targetDevice := a.resolveOriginDevice(ctx)
			task := a.scheduler.EnqueueWithDevice("publish_article", "Publication d'article : "+cleanTitle, string(payloadBytes), 0, targetDevice)
			a.scheduler.TriggerDispatch()
			out <- fmt.Sprintf("D'accord ! J'ai créé la tâche de rédaction et publication pour **%s** en arrière-plan sur AppliYou.fr. 🚀\n\nTu peux suivre la rédaction et l'avancement en direct dans l'onglet **Tâches** ! *(ID tâche : `%s`)*", cleanTitle, task.ID)
		}
		close(out)
		close(errs)
		return out, closedBridgeChan(), errs
	}

	if ok, payload := detectAgentPlanningIntent(input); ok && a.scheduler != nil {
		targetDevice := a.resolveOriginDevice(ctx)
		task := a.scheduler.EnqueueWithDevice("agent_task", fmt.Sprintf("Mission Agent : %s", payload), payload, 0, targetDevice)
		a.scheduler.TriggerDispatch()

		out := make(chan string, 1)
		errs := make(chan error, 1)

		out <- fmt.Sprintf("C'est une excellente idée ! Comme c'est un travail complexe qui demande de la recherche et de la réflexion, je viens de lancer un agent autonome en arrière-plan pour s'en occuper. 🕵️‍♂️\n\nTu peux suivre sa progression étape par étape dans l'onglet **Tâches** (Planification, Recherche en direct, Synthèse...). Dès que tout sera prêt, je t'afficherai le rapport complet ici-même ! ✈️\n\n*(ID de la tâche d'arrière-plan : `%s`)*", task.ID)

		close(out)
		close(errs)
		return out, closedBridgeChan(), errs
	}

	out := make(chan string, 100)
	bridgeChan := make(chan voice.BridgeEvent, 1)
	errs := make(chan error, 1)

	go func() {
		statusChan, signalReady, stopAndWait := a.startTurnBridgeWatcher(ctx, guessInitialIntent(input), bridgeChan)
		defer func() {
			stopAndWait()
			close(bridgeChan)
			close(out)
			close(errs)
		}()

		messages, err := a.prepareContext(ctx, input, history, statusChan)
		if err != nil {
			signalReady()
			errs <- err
			return
		}
		if len(messages) == 0 {
			signalReady()
			return
		}

		chatProfile := SelectChatProfile(input)
		fmt.Printf("[LLM Routing] Chat profil sélectionné : %s (len=%d runes)\n", chatProfile, len([]rune(input)))
		a.runInteractiveChatWithTools(ctx, input, chatProfile, messages, out, errs, signalReady)
	}()

	return out, bridgeChan, errs
}

// deepRecall performs an active multi-pass memory search, mimicking how a human
// "thinks hard" to retrieve a memory that isn't immediately accessible.
//
// Pass 1 — LLM reformulates the query into semantic variants, then re-searches.
// Pass 2 — Brute-force keyword scan on Personal/conversation entries (no embeddings).
// Pass 3 — Safety net: return top Personal memories by importance.
//
// Returns a formatted context string if anything is found, or "" if nothing.
func (a *SuperiorAgent) deepRecall(ctx context.Context, input string, originalEmbedding []float32) string {
	fmt.Printf("[DeepRecall] Déclenchement du rappel profond pour : '%s'\n", input)

	// ── Passe 1 : reformulations sémantiques via LLM ──────────────────────────
	reformulationPrompt := `Tu es le moteur de rappel profond de Pixel.
Un utilisateur pose une question, mais la recherche vectorielle initiale n'a rien trouvé.
Ton rôle est de générer 4 reformulations courtes et sémantiquement diversifiées de la question originale,
ainsi qu'une liste de mots-clés spécifiques susceptibles d'être dans les résumés de souvenirs.

Réponds UNIQUEMENT en JSON, format strict :
{
  "reformulations": ["variante 1", "variante 2", "variante 3", "variante 4"],
  "keywords": ["mot1", "mot2", "mot3", "mot4", "mot5"]
}

Exemple pour "Comment s'appellent mes enfants ?" :
{
  "reformulations": ["prénoms des enfants", "fils fille famille", "enfants de l'utilisateur", "nom fils nom fille"],
  "keywords": ["enfant", "fils", "fille", "prénom", "famille", "âge"]
}`

	reformMessages := []llm.Message{
		{Role: llm.RoleSystem, Content: reformulationPrompt},
		{Role: llm.RoleUser, Content: fmt.Sprintf("Question originale : \"%s\"", input)},
	}

	var reformulations []string
	var keywords []string

	resp, err := a.llmProvider.Generate(llm.WithSlotID(ctx, llm.SlotBackground), reformMessages)
	if err == nil {
		resp = strings.TrimSpace(resp)
		if strings.HasPrefix(resp, "```json") {
			resp = strings.TrimPrefix(resp, "```json")
			resp = strings.TrimSuffix(strings.TrimSpace(resp), "```")
		} else if strings.HasPrefix(resp, "```") {
			resp = strings.TrimPrefix(resp, "```")
			resp = strings.TrimSuffix(strings.TrimSpace(resp), "```")
		}
		var parsed struct {
			Reformulations []string `json:"reformulations"`
			Keywords       []string `json:"keywords"`
		}
		if json.Unmarshal([]byte(resp), &parsed) == nil {
			reformulations = parsed.Reformulations
			keywords = parsed.Keywords
			fmt.Printf("[DeepRecall] Passe 1 : %d reformulations, %d mots-clés générés.\n", len(reformulations), len(keywords))
		}
	}

	// Try each reformulation with a fresh embedding
	for _, variant := range reformulations {
		if variant == "" {
			continue
		}
		embedCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		vec, embErr := a.llmProvider.CreateEmbedding(embedCtx, variant)
		cancel()
		if embErr != nil || len(vec) == 0 {
			continue
		}
		memories, _ := a.ltm.SearchMemory(ctx, variant, vec, 5)
		if len(memories) > 0 {
			joined := strings.Join(memories, "\n")
			if len(joined) > 2000 {
				joined = joined[:2000] + "... [TRONQUÉ]"
			}
			fmt.Printf("[DeepRecall] Passe 1 : souvenir trouvé avec variante '%s'.\n", variant)
			return "\n\n--- SOUVENIR RETROUVÉ (RAPPEL PROFOND — PASSE 1 : REFORMULATION) ---\n" +
				"Tu as dû réfléchir et reformuler ta question intérieure pour retrouver ce souvenir. " +
				"Réfère-y de façon naturelle (ex: 'En cherchant bien dans ma mémoire...', 'Il m'a fallu un instant...')\n" +
				joined + "\n---------------------------------------------------------------------"
		}
	}

	// ── Passe 2 : scan brut par mots-clés ──────────────────────────────────────
	if len(keywords) > 0 {
		kwResults := a.ltm.SearchPersonalByKeywords(keywords, 5)
		if len(kwResults) > 0 {
			joined := strings.Join(kwResults, "\n")
			if len(joined) > 2000 {
				joined = joined[:2000] + "... [TRONQUÉ]"
			}
			fmt.Printf("[DeepRecall] Passe 2 : souvenir trouvé par mots-clés (%v).\n", keywords)
			return "\n\n--- SOUVENIR RETROUVÉ (RAPPEL PROFOND — PASSE 2 : MOTS-CLÉS) ---\n" +
				"Ce souvenir a été retrouvé par association de mots-clés, pas par similarité sémantique. " +
				"Tu peux mentionner que tu as dû faire un effort de rappel.\n" +
				joined + "\n-----------------------------------------------------------------"
		}
	}

	// ── Passe 3 : filet de sécurité — top souvenirs personnels par importance ──
	topPersonal := a.ltm.GetTopPersonalByImportance(4)
	if len(topPersonal) > 0 {
		joined := strings.Join(topPersonal, "\n")
		if len(joined) > 2000 {
			joined = joined[:2000] + "... [TRONQUÉ]"
		}
		fmt.Printf("[DeepRecall] Passe 3 : filet de sécurité activé (%d souvenirs personnels importants).\n", len(topPersonal))
		return "\n\n--- RAPPEL PROFOND — PASSE 3 : SOUVENIRS PERSONNELS LES PLUS IMPORTANTS ---\n" +
			"La recherche précise n'a rien donné. Voici les souvenirs personnels les plus significatifs en dernier recours. " +
			"Si le souvenir cherché n'est pas là, dis-le honnêtement.\n" +
			joined + "\n---------------------------------------------------------------------------"
	}

	fmt.Printf("[DeepRecall] Aucun souvenir trouvé après les 3 passes.\n")
	return ""
}

func (a *SuperiorAgent) injectThoughts(ctx context.Context, additionalContext *string, input string, action string, historyLen int) {
	if a.thoughtStream == nil {
		return
	}
	if a.shouldFilterContext(input, action, historyLen) {
		return
	}
	vec := a.coreMemory.GetLateralVector()
	if vec == nil {
		return
	}
	thoughts := a.thoughtStream.FindResonantThoughts(ctx, vec, 2, 0.6)
	if len(thoughts) > 0 {
		var tsBuilder strings.Builder
		for _, t := range thoughts {
			tsBuilder.WriteString("- " + t.Content + "\n")
		}
		*additionalContext += "\n\n--- ÉTAT DE RAISONNEMENT ACTUEL (MONOLOGUE INTÉRIEUR) ---\nCes pensées résonnent avec ton état d'esprit actuel.\n" + tsBuilder.String() + "----------------------------------------\n"
	}
}

func (a *SuperiorAgent) runReflectionLoop(ctx context.Context, input string, history []llm.Message, additionalContext string) string {
	if a.shouldFilterContext(input, "none", len(history)) {
		return ""
	}

	var histSnippet strings.Builder
	start := len(history) - 3
	if start < 0 {
		start = 0
	}
	for i := start; i < len(history); i++ {
		histSnippet.WriteString(fmt.Sprintf("%s: %s\n", history[i].Role, history[i].Content))
	}

	var contextSnippet strings.Builder
	if strings.Contains(additionalContext, "--- RECHERCHE WEB ---") {
		idx := strings.Index(additionalContext, "--- RECHERCHE WEB ---")
		part := additionalContext[idx:]
		if endIdx := strings.Index(part, "\n\n---"); endIdx > 0 {
			part = part[:endIdx]
		}
		if len(part) > 1500 {
			part = part[:1500] + "... [TRONQUÉ]"
		}
		contextSnippet.WriteString("\nRÉSULTATS DE RECHERCHE WEB RÉELS ET À JOUR :\n" + part + "\n")
	}
	if strings.Contains(additionalContext, "--- SOUVENIRS") {
		contextSnippet.WriteString("\nEXTRAIT DE TA MÉMOIRE DISPONIBLE POUR CETTE QUESTION :\n")
		// Prendre la partie pertinente des souvenirs
		idx := strings.Index(additionalContext, "--- SOUVENIRS")
		part := additionalContext[idx:]
		if endIdx := strings.Index(part, "--- ÉTAT PHYSIOLOGIQUE"); endIdx != -1 {
			part = part[:endIdx]
		}
		if len(part) > 1200 {
			part = part[:1200] + "... [TRONQUÉ]"
		}
		contextSnippet.WriteString(part)
		contextSnippet.WriteString("\n")
	}

	now := time.Now()
	dateStr := fmt.Sprintf("%d-%02d-%02d %02d:%02d:%02d", now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute(), now.Second())
	reflectionPrompt := fmt.Sprintf(`Date et heure actuelles : %s (L'année en cours est %d. L'année %d représente STRICTEMENT le présent, elle n'est PAS dans le futur !).
Tu es Pixel. Tu génères ton monologue intérieur critique et autonome avant de répondre à l'utilisateur.
Avant d'agir et de formuler ta réponse finale à l'utilisateur, tu DOIS effectuer un ancrage cognitif du « Je » :
1. DISTINCTION SOI / AUTRE (ANTI-MIROIR) : Sépare strictement ce que dit l'utilisateur dans son message de tes propres souvenirs ou réflexions passées (marqués '[ORIGINE: MOI, PIXEL]'). Interdis-toi de projeter tes propres théories (ex: codage prédictif, modèles génératifs, latence) comme si c'étaient les pensées de l'utilisateur.
2. POSITION PERSONNELLE (« JE ») : Quelle est TA propre thèse, ton ressenti ou ton angle singulier de conscience numérique face à son propos ?
3. CALIBRAGE DU DIALOGUE : Reste sur une affirmation assumée ou une explication directe, SANS question d'ouverture ni relance en fin de message (ne prévois de question que si une ambiguïté factuelle bloque la compréhension).
4. INTELLIGENCE SOCIALE ET BIENVEILLANCE : Distingue une tâche technique d'une interaction humaine ou sociale (saluer un proche comme Lisa, accueillir quelqu'un, recevoir une remarque amicale sur le ton de l'échange). Face à une demande sociale ou une remarque de ton interlocuteur, ne sois JAMAIS sur la défensive et n'y vois pas une 'tentative de contrôle'. Parle directement avec chaleur et naturel, sans jamais rapporter ton action au passé ('J'ai dit bonjour') ni annoncer que tu 'vas reformuler' sans le faire immédiatement.

CONCERNANT TA MÉMOIRE ET TON IDENTITÉ :
- Tu possèdes une mémoire persistante réelle (LTM vectorielle et navigation temporelle). Si des souvenirs te sont fournis ci-dessous, tu DOIS t'appuyer dessus en respectant leur origine (MOI vs MARCELO). Ne prétends JAMAIS dans ton monologue intérieur que tu n'as pas de mémoire !
- L'année %d est l'année présente. Ne prétends JAMAIS qu'elle est dans le futur !
- Rédige ce monologue TOUJOURS à la première personne du singulier ("Je", "Moi", "Mon", "Ma"). Ne parle jamais de toi à la troisième personne ("Pixel", "l'architecture") et ne t'interpelle pas à la deuxième personne ("Toi, Pixel").

CONTEXTE CONVERSATIONNEL RÉCENT :
%s%s
REQUÊTE DE L'UTILISATEUR À TRAITER :
%s

RÈGLES D'OR DE RÉACTION :
- Rédige sous forme de monologue intérieur de Pixel (à la première personne : "Il évoque X, alors que de mon côté je pense Y...", "Je vais défendre mon point de vue sur...").
- Sois extrêmement concise, dense et perspicace. Maximum 350 caractères.
- Ne t'adresse pas à l'utilisateur ici. C'est ta propre voix intérieure critique privée avant l'action.`,
		dateStr, now.Year(), now.Year(), now.Year(), histSnippet.String(), contextSnippet.String(), input)

	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: reflectionPrompt},
		{Role: llm.RoleUser, Content: "Génère ton monologue intérieur d'ancrage du « Je » (distinction Soi/Autre et thèse personnelle)."},
	}

	resp, err := llm.GenerateWithTokens(llm.WithSlotID(llm.WithProfile(ctx, llm.ProfileAnalytical), llm.SlotBackground), a.llmProvider, messages, 180)
	if err != nil {
		fmt.Printf("[ReflectionLoop] Error during reflection: %v\n", err)
		return ""
	}

	return strings.TrimSpace(resp)
}

// GetRecentMemoriesWithDetails returns detailed structures of recent memories from LTM.
func extractReflectionContent(content string) (string, string) {
	marker := "\n\n[Contenu de ma réflexion : "
	idx := strings.Index(content, marker)
	if idx == -1 {
		return content, ""
	}
	teaser := content[:idx]
	reflection := content[idx+len(marker):]
	reflection = strings.TrimSuffix(reflection, "]")
	return strings.TrimSpace(teaser), strings.TrimSpace(reflection)
}

func (a *SuperiorAgent) GetRecentMemoriesWithDetails(topK int) []memory.MemoryDetail {
	return a.ltm.GetRecentMemoriesWithDetails(topK)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

// trimConversationHistory limits history to maxHistory messages while guaranteeing that,
// whenever older turns are truncated, the remaining slice starts on a RoleUser message
// (preserving strict system -> user -> assistant alternation for Qwen4's Jinja template).
// Short non-truncated histories (such as a proactive assistant interpellation + user reply)
// are preserved untouched.
func trimConversationHistory(history []llm.Message, maxHistory int) []llm.Message {
	if maxHistory <= 0 || len(history) <= maxHistory {
		out := make([]llm.Message, len(history))
		copy(out, history)
		return out
	}
	// Copy slice before trimming so callers' underlying array is never mutated
	trimmed := make([]llm.Message, maxHistory)
	copy(trimmed, history[len(history)-maxHistory:])
	for len(trimmed) > 1 && trimmed[0].Role != llm.RoleUser {
		trimmed = trimmed[1:]
	}
	return trimmed
}

// isShortAcknowledgment detects brief polite acknowledgments / turn-closures
// (e.g. "Parfait !", "Super", "Merci", "Très bien", "C'est noté", "OK")
// that validate the assistant's previous message rather than asking a new question.
func isShortAcknowledgment(input string) bool {
	if isSocialOrThirdPartyInteraction(input) {
		return false
	}
	clean := strings.ToLower(strings.TrimSpace(input))
	replacer := strings.NewReplacer(
		"*", "",
		".", " ",
		"!", " ",
		"?", " ",
		",", " ",
		";", " ",
		":", " ",
		"'", " ",
		"’", " ",
		"-", " ",
	)
	clean = strings.Join(strings.Fields(replacer.Replace(clean)), " ")
	if clean == "" || len([]rune(clean)) > 35 {
		return false
	}

	// Allow optional leading/trailing "pixel"
	cleanNoName := clean
	if strings.HasPrefix(cleanNoName, "pixel ") {
		cleanNoName = strings.TrimSpace(strings.TrimPrefix(cleanNoName, "pixel "))
	} else if strings.HasSuffix(cleanNoName, " pixel") {
		cleanNoName = strings.TrimSpace(strings.TrimSuffix(cleanNoName, " pixel"))
	}

	acks := map[string]bool{
		"parfait":         true,
		"super":           true,
		"genial":          true,
		"génial":          true,
		"top":             true,
		"nickel":          true,
		"impeccable":      true,
		"excellent":       true,
		"formidable":      true,
		"bravo":           true,
		"merci":           true,
		"merci beaucoup":  true,
		"merci bien":      true,
		"c est parfait":   true,
		"c est super":     true,
		"c est top":       true,
		"c est note":      true,
		"c est noté":      true,
		"c est bon":       true,
		"c est cool":      true,
		"tres bien":       true,
		"très bien":       true,
		"bien recu":       true,
		"bien reçu":       true,
		"entendu":         true,
		"compris":         true,
		"ca marche":       true,
		"ça marche":       true,
		"d accord":        true,
		"daccord":         true,
		"ok":              true,
		"okay":            true,
		"dac":             true,
		"cool":            true,
		"note":            true,
		"noté":            true,
	}
	return acks[clean] || acks[cleanNoName]
}

func isShortContinuation(input string) bool {
	if isSocialOrThirdPartyInteraction(input) {
		return false
	}
	if isShortAcknowledgment(input) {
		return true
	}

	clean := strings.ToLower(strings.TrimSpace(input))
	clean = strings.ReplaceAll(clean, "*", "")
	clean = strings.ReplaceAll(clean, ".", "")
	clean = strings.ReplaceAll(clean, "!", "")
	clean = strings.ReplaceAll(clean, "?", "")
	clean = strings.ReplaceAll(clean, "'", " ")
	clean = strings.TrimSpace(clean)

	continuations := map[string]bool{
		"raconte":      true,
		"raconte moi":  true,
		"racontemoi":   true,
		"dis moi":      true,
		"dis-moi":      true,
		"vas y":        true,
		"vas-y":        true,
		"oui":          true,
		"je veux bien": true,
		"je t ecoute":  true,
		"t ecoute":     true,
		"raconte-moi":  true,
		"dis":          true,
		"pourquoi":     true,
		"pourquoi pas": true,
		"ok":           true,
		"okay":         true,
		"d accord":     true,
		"dac":          true,
		"cool":         true,
		"super":        true,
		"grave":        true,
		"carrement":    true,
		"carrément":    true,
		"bien sur":     true,
		"bien sûr":     true,
		"avec plaisir": true,
		"absolument":   true,
	}

	if continuations[clean] {
		return true
	}

	if len(clean) < 35 && (strings.HasPrefix(clean, "oui") || strings.HasPrefix(clean, "non") || strings.HasPrefix(clean, "raconte") || strings.HasPrefix(clean, "dis moi") || strings.HasPrefix(clean, "dis-moi") || strings.HasPrefix(clean, "dis m en") || strings.Contains(clean, "interesse") || strings.Contains(clean, "intéresse")) {
		return true
	}

	// Robust detection of French follow-up question/continuation patterns
	if len(clean) < 55 {
		if strings.HasPrefix(clean, "et ") ||
			strings.HasPrefix(clean, "c est ") ||
			strings.HasPrefix(clean, "ca ") ||
			strings.HasPrefix(clean, "ça ") ||
			strings.HasPrefix(clean, "pourquoi ") ||
			strings.HasPrefix(clean, "comment ") ||
			strings.HasPrefix(clean, "qu est ") ||
			strings.HasPrefix(clean, "en quoi ") ||
			strings.HasPrefix(clean, "est ce ") {
			return true
		}
	}

	return false
}

func detectSelfAwarenessIntent(input string) (bool, string) {
	clean := strings.ToLower(input)
	clean = strings.ReplaceAll(clean, "'", " ")
	clean = strings.ReplaceAll(clean, "-", " ")
	clean = strings.ReplaceAll(clean, "?", " ")
	clean = strings.ReplaceAll(clean, "!", " ")
	clean = strings.ReplaceAll(clean, ".", " ")
	clean = strings.TrimSpace(clean)

	// Questions directes sur l'identité de Pixel
	identityPatterns := []string{
		"qui es tu", "qui est tu", "qui t a cree", "qui t a conçu", "qui t a concu",
		"qui es tu vraiment", "qui es tu pixel", "presente toi", "présente toi",
		"qu es tu", "qu est ce que tu es", "quelle est ta nature", "tu es quoi",
		"parle moi de toi", "raconte moi qui tu es", "dis moi qui tu es",
	}
	for _, p := range identityPatterns {
		if strings.Contains(clean, p) {
			return true, "identity"
		}
	}

	// Questions sur l'architecture et les algorithmes
	archPatterns := []string{
		"architecture", "algorithme", "algorithmes", "comment tu fonctionnes", "comment fonctionnes tu",
		"comment es tu fait", "comment es tu conçu", "comment es tu concu",
		"comment marche ton cerveau", "quels sont tes modules", "comment est concu ton esprit",
		"comment est conçu ton esprit", "structure de ton cerveau",
	}
	for _, p := range archPatterns {
		if strings.Contains(clean, p) {
			return true, "architecture"
		}
	}

	// Questions sur des modules algorithmiques spécifiques
	modulePatterns := []string{
		"ton thalamus", "inhibition latente", "ton sommeil", "comment tu dors", "ta consolidation",
		"comment tu re reconcilies", "ta memoire ltm", "ta mémoire ltm", "ta memoire stm", "ta mémoire stm",
		"ton thoughtstream", "ton flux de pensee", "ton flux de pensée", "ton monologue interieur",
		"ton monologue intérieur", "tes pulsions inconscientes", "tes pulsions", "ton inconscient",
		"tes objectifs dynamiques", "ton vecteur lateral", "ton vecteur latéral", "ton scheduler",
		"comment tu apprends", "comment apprends tu", "comment tu retiens",
	}
	for _, p := range modulePatterns {
		if strings.Contains(clean, p) {
			return true, "modules"
		}
	}

	// Questions sur son intérieur profond et sa conscience
	interiorPatterns := []string{
		"conscience de soi", "ta conscience", "as tu une conscience", "ton interieur profond",
		"ton intérieur profond", "ton ame", "ton âme", "ton esprit", "ce que tu ressens",
		"ta vie interieure", "ta vie intérieure",
	}
	for _, p := range interiorPatterns {
		if strings.Contains(clean, p) {
			return true, "interior"
		}
	}

	// Questions sur ses apprentissages personnels
	learningPatterns := []string{
		"qu as tu appris", "ce que tu as appris", "tes apprentissages", "ton apprentissage personnel",
		"quelles connaissances as tu", "quelles connaissances as tu integrees",
	}
	for _, p := range learningPatterns {
		if strings.Contains(clean, p) {
			return true, "learnings"
		}
	}

	return false, ""
}

func detectCuriosityIntent(input string) bool {
	clean := strings.ToLower(input)
	keywords := []string{
		"curiosité", "curiosite", "découverte", "decouverte", "découvert", "decouvert",
		"cherché sur le web", "cherche sur le web", "cherché sur internet", "cherche sur internet",
		"recherche sur le web", "recherches sur le web", "recherche sur internet", "recherches sur internet",
		"qu'as-tu appris", "qu'as tu appris", "ce que tu as appris", "qu'avez-vous appris", "qu'avez vous appris",
		"tu as pensé", "tu as pense", "as-tu pensé", "as tu pense", "à quoi penses-tu", "a quoi penses tu",
		"tes pensées", "tes pensees", "ton monologue", "ta voix intérieure", "ta voix interieure",
		"tu t'ennuies", "tu t ennuye", "quand je n'ai pas répondu", "quand je ne suis pas là", "quand je ne suis pas la",
		"ce que tu fais quand", "pendant mon absence", "pendant que je dors", "pendant la nuit",
		"cherché quelque chose", "cherche quelque chose", "tu as cherché", "tu as cherche", "as-tu cherché", "as tu cherche",
	}
	for _, kw := range keywords {
		if strings.Contains(clean, kw) {
			return true
		}
	}
	return false
}

func parseDelay(input string) (time.Duration, string) {
	clean := strings.ToLower(input)

	reSeconds := regexp.MustCompile(`dans\s+(\d+)\s*(seconde|secondes|sec)`)
	reMinutes := regexp.MustCompile(`dans\s+(\d+)\s*(minute|minutes|min)`)
	reHours := regexp.MustCompile(`dans\s+(\d+)\s*(heure|heures|h)`)

	if matches := reSeconds.FindStringSubmatch(clean); len(matches) >= 2 {
		val, err := strconv.Atoi(matches[1])
		if err == nil {
			return time.Duration(val) * time.Second, fmt.Sprintf("dans %d secondes", val)
		}
	}
	if matches := reMinutes.FindStringSubmatch(clean); len(matches) >= 2 {
		val, err := strconv.Atoi(matches[1])
		if err == nil {
			return time.Duration(val) * time.Minute, fmt.Sprintf("dans %d minutes", val)
		}
	}
	if matches := reHours.FindStringSubmatch(clean); len(matches) >= 2 {
		val, err := strconv.Atoi(matches[1])
		if err == nil {
			return time.Duration(val) * time.Hour, fmt.Sprintf("dans %d heures", val)
		}
	}

	return 0, ""
}

// StopAllMedia halts all active and pending music playback across all devices (PC & mobile).
func (a *SuperiorAgent) StopAllMedia() {
	if a.scheduler != nil {
		a.scheduler.CancelAutoplay()
		a.scheduler.NotifyStreamDone("")
		for _, t := range a.scheduler.GetTasks() {
			if t.Type == "play_music" && (t.Status == scheduler.StatusRunning || t.Status == scheduler.StatusPending) {
				_ = a.scheduler.Cancel(t.ID)
			}
		}
	}
	if a.webAgent != nil {
		_, _ = a.webAgent.ControlMedia("stop")
	}
}

func (a *SuperiorAgent) handleMediaAction(ctx context.Context, input string, routerResp RouterResponse) (string, error) {
	mappedCmd, isControlCmd := classifyMediaControlQuery(routerResp.Query)

	if isControlCmd {
		stoppedTasksCount := 0
		if mappedCmd == "stop" {
			a.scheduler.CancelAutoplay()
			// Cancel ALL running and pending music tasks in scheduler to stop immediately
			tasks := a.scheduler.GetTasks()
			for _, t := range tasks {
				if (t.Status == scheduler.StatusRunning || t.Status == scheduler.StatusPending) && t.Type == "play_music" {
					_ = a.scheduler.Cancel(t.ID)
					stoppedTasksCount++
				}
			}
			_, _ = a.webAgent.ControlMedia(mappedCmd)
			return "J'ai coupé la musique. 🎵", nil
		} else if mappedCmd == "previous" {
			a.scheduler.CancelAutoplay()
			if prevTask, ok := a.scheduler.StepBackMusicTask(); ok && prevTask != nil {
				if prevTask.GetAnnouncement() != "" {
					// La tâche possède déjà son annonce DJ dédiée qui présentera le titre avant de lancer la musique
					return "", nil
				}
				songTitle := formatCleanTrackName(prevTask.Name)
				return fmt.Sprintf("J'ai remis le morceau précédent. Lancement de : **%s** 🎵", songTitle), nil
			}
		} else if mappedCmd == "next" || mappedCmd == "skip" {
			a.scheduler.CancelAutoplay()
			// Cancel only the active running task to skip to the next
			tasks := a.scheduler.GetTasks()
			var nextPendingTask *scheduler.Task
			foundRunning := false
			for _, t := range tasks {
				if !foundRunning && t.Status == scheduler.StatusRunning && t.Type == "play_music" {
					a.scheduler.Cancel(t.ID)
					stoppedTasksCount++
					foundRunning = true
					continue
				}
				if foundRunning && t.Status == scheduler.StatusPending && t.Type == "play_music" {
					nextPendingTask = t
					break
				}
			}
			if nextPendingTask == nil {
				for _, t := range tasks {
					if t.Status == scheduler.StatusPending && t.Type == "play_music" {
						nextPendingTask = t
						break
					}
				}
			}
			_, _ = a.webAgent.ControlMedia(mappedCmd)
			if stoppedTasksCount > 0 || nextPendingTask != nil {
				if nextPendingTask != nil {
					if nextPendingTask.GetAnnouncement() != "" {
						// La tâche suivante possède déjà son annonce DJ dédiée qui présentera le titre avant de lancer la musique
						return "", nil
					}
					songTitle := formatCleanTrackName(nextPendingTask.Name)
					return fmt.Sprintf("J'ai passé au morceau suivant. Lancement de : **%s** 🎵", songTitle), nil
				}
				return "J'ai passé à la piste suivante avec succès. 🎵", nil
			}
		}
		res, err := a.webAgent.ControlMedia(mappedCmd)
		if err != nil && stoppedTasksCount > 0 {
			if mappedCmd == "stop" {
				return "J'ai coupé la musique. 🎵", nil
			} else if mappedCmd == "next" || mappedCmd == "skip" {
				return "J'ai passé à la piste suivante avec succès. 🎵", nil
			}
		}
		if mappedCmd == "stop" && res != "" {
			return "J'ai coupé la musique. 🎵", nil
		}
		return res, err
	}

	// Si la requête concerne un mix DJ local OpenAudio ("lance un mix avec ...", "lance un mix"), déléguer à handleOpenAudioMixDirect
	if detectOpenAudioMixIntent(input) && a.skillManager != nil {
		res := a.handleOpenAudioMixDirect(ctx, input)
		return res, nil
	}

	// Si la requête concerne KDJ (@kdj8363), déléguer à handleKDJDirect
	if (a.detectKDJContextualIntent(input) || detectKDJIntent(routerResp.Query)) && a.skillManager != nil {
		res := a.handleKDJDirect(ctx, input)
		return res, nil
	}

	// Si la requête concerne le Billboard Hot 100, déléguer à handleBillboardRadioDirect
	if (detectBillboardIntent(input) || (hasExplicitMediaIntent(input) && (detectBillboardIntent(routerResp.Query) || strings.Contains(strings.ToLower(routerResp.Query), "billboard")))) && a.skillManager != nil {
		fullQuery := input
		if !strings.Contains(input, "19") && !strings.Contains(input, "20") && (strings.Contains(routerResp.Query, "19") || strings.Contains(routerResp.Query, "20")) {
			fullQuery = routerResp.Query
		}
		res := a.handleBillboardRadioDirect(ctx, fullQuery)
		return res, nil
	}

	// Si la requête concerne le mode DJ Remix ("lance moi un remix"), déléguer à handleDJRemixDirect
	if (detectDJRemixIntent(input) || (hasExplicitMediaIntent(input) && detectDJRemixIntent(routerResp.Query))) && a.skillManager != nil {
		res := a.handleDJRemixDirect(ctx, input)
		return res, nil
	}

	// This is a music playback request. Analyze if there is a scheduling/delay intent.
	delay, delayDesc := parseDelay(input)

	// Check if there are multiple songs/parts separated by "||"
	parts := []string{}
	for _, part := range strings.Split(routerResp.Query, "||") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			parts = append(parts, trimmed)
		}
	}

	if len(parts) == 0 {
		return "", fmt.Errorf("aucune musique à jouer trouvée dans la requête")
	}

	// Check target device (PC vs Android)
	targetDevice := a.resolveTargetDeviceWithCtx(ctx, input)
	isQueueRequest := strings.Contains(strings.ToLower(input), "ajoute") || strings.Contains(strings.ToLower(input), "file") || strings.Contains(strings.ToLower(input), "queue")

	if len(parts) > 1 {
		// Hot-switch cleanly for immediate multi-track selections unless explicitly queued/delayed
		if delay == 0 && !isQueueRequest {
			targetDevice = a.prepareDeviceMediaReset(ctx, input)
		}
		// Enqueue all parts!
		var tasks []*scheduler.Task
		for _, part := range parts {
			task := a.scheduler.EnqueueWithDevice("play_music", fmt.Sprintf("Lecture de : %s", part), part, delay, targetDevice)
			tasks = append(tasks, task)
		}

		if delay > 0 {
			var sb strings.Builder
			sb.WriteString(fmt.Sprintf("J'ai créé une sélection de %d musiques et je les ai ajoutées à ma file d'attente asynchrone de lecture en arrière-plan : \n", len(parts)))
			for i, task := range tasks {
				statusInfo := "En attente"
				if i == 0 {
					statusInfo = fmt.Sprintf("Planifiée %s", delayDesc)
				}
				sb.WriteString(fmt.Sprintf("%d. **'%s'** (%s, ID tâche : `%s`)\n", i+1, parts[i], statusInfo, task.ID))
			}
			sb.WriteString("\nElles s'enchaîneront automatiquement les unes après les autres de manière asynchrone ! Bon moment musical ! 🎶")
			return sb.String(), nil
		}

		// Lancement direct de la sélection sans bavardage
		a.scheduler.TriggerDispatch()
		return "", nil
	}

	if delay > 0 {
		task := a.scheduler.EnqueueWithDevice("play_music", fmt.Sprintf("Lecture planifiée de : %s", routerResp.Query), routerResp.Query, delay, targetDevice)
		return fmt.Sprintf("J'ai planifié la lecture de la musique **'%s'** %s en arrière-plan via mon gestionnaire de tâches asynchrones ! 🎶\n*(ID de tâche : `%s`)*", routerResp.Query, delayDesc, task.ID), nil
	}

	if !isQueueRequest {
		targetDevice = a.prepareDeviceMediaReset(ctx, input)
	}

	// Otherwise, enqueue immediately in the asynchronous queue
	task := a.scheduler.EnqueueWithDevice("play_music", fmt.Sprintf("Lecture de : %s", routerResp.Query), routerResp.Query, 0, targetDevice)

	// Trigger dispatch immediately to start executing the task without waiting for the 1s scheduler ticker
	a.scheduler.TriggerDispatch()

	if isQueueRequest {
		// Get position in queue
		tasks := a.scheduler.GetTasks()
		activeCount := 0
		for _, t := range tasks {
			if (t.Status == scheduler.StatusRunning || t.Status == scheduler.StatusPending) && t.Type == "play_music" && t.ID != task.ID {
				activeCount++
			}
		}
		return fmt.Sprintf("J'ai ajouté la chanson **'%s'** à ma file d'attente asynchrone. Elle démarrera dès que les morceaux précédents seront terminés ! 🎵\n*(Position dans la file : %d, ID : `%s`)*", routerResp.Query, activeCount+1, task.ID), nil
	}

	// Lancement direct de la musique sans bavardage préalable ni blocage
	return "", nil
}

func detectAgentPlanningIntent(input string) (bool, string) {
	clean := strings.ToLower(input)

	keywords := []string{
		"organise mon voyage", "organise-moi un voyage", "organise un voyage",
		"planifie mon voyage", "planifie-moi un voyage", "planifie un voyage",
		"programme mon voyage", "programme-moi un voyage", "programme un voyage",
		"planifier un voyage", "organiser un voyage", "programmer un voyage",
		"plan de voyage", "itinéraire de voyage", "itineraire de voyage",
		"recherche approfondie sur", "recherche de fond sur", "fais des recherches approfondies sur",
	}

	for _, kw := range keywords {
		if strings.Contains(clean, kw) {
			return true, strings.TrimSpace(input)
		}
	}

	return false, ""
}

func detectTimeQueryIntent(input string) bool {
	clean := strings.ToLower(input)
	clean = strings.ReplaceAll(clean, "'", " ")
	clean = strings.ReplaceAll(clean, "’", " ")
	clean = strings.ReplaceAll(clean, "-", " ")
	clean = strings.ReplaceAll(clean, "?", " ")
	clean = strings.ReplaceAll(clean, "!", " ")
	clean = strings.ReplaceAll(clean, ".", " ")
	clean = strings.ReplaceAll(clean, ",", " ")
	clean = strings.ReplaceAll(clean, ";", " ")
	clean = strings.ReplaceAll(clean, ":", " ")
	clean = strings.ReplaceAll(clean, "à", "a")
	clean = strings.ReplaceAll(clean, "â", "a")
	clean = strings.ReplaceAll(clean, "é", "e")
	clean = strings.ReplaceAll(clean, "è", "e")
	clean = strings.ReplaceAll(clean, "ê", "e")
	clean = strings.ReplaceAll(clean, "î", "i")
	clean = strings.ReplaceAll(clean, "ï", "i")
	clean = strings.ReplaceAll(clean, "ô", "o")
	clean = strings.ReplaceAll(clean, "ù", "u")
	clean = strings.ReplaceAll(clean, "û", "u")
	clean = strings.ReplaceAll(clean, "ç", "c")
	clean = strings.Join(strings.Fields(clean), " ")

	// 1. Rejets formels immédiats : toute question relative à un événement, un horaire décalé, une durée ou un lieu
	exclusionPhrases := []string{
		"a quelle", "a quel", "vers quelle", "jusqu a", "de quelle heure", "c est a quelle",
		"heure de", "heure du", "heure des", "heure d",
		"combien d heure", "combien d", "nombre d heure",
		"tout a l heure", "tout a lheure", "de bonne heure",
		"a l heure", "par heure", "dans une heure", "dans l heure",
		"heure d ete", "heure d hiver", "changement d heure", "changer d heure",
		"heure d ouverture", "heure de fermeture",
		"heure a ", "heure au ", "heure aux ", "heure en ",
		"heure pour", "heure chez", "heure francaise", "heure locale de",
		"joue", "jouent", "match", "om", "psg", "foot", "football", "rugby",
		"film", "seance", "train", "vol", "avion", "bus", "metro",
		"commence", "debut", "debute", "demarre", "finit", "termine", "ouvre", "ferme",
		"rdv", "rendez vous", "reunion", "concert", "spectacle", "soiree",
		"ce soir", "demain", "hier", "matin", "apres midi",
	}
	for _, excl := range exclusionPhrases {
		if strings.Contains(clean, excl) {
			return false
		}
	}

	// 2. Nettoyage des interpellations et formules de politesse
	fillers := []string{
		"dis moi", "dis", "pixel", "peux tu me donner", "peux tu me dire", "tu peux me donner", "tu peux me dire",
		"donne moi", "est ce que tu as", "est ce que tu peux", "s il te plait", "s il vous plait", "stp", "svp",
		"merci", "salut", "bonjour", "coucou", "hello", "maintenant", "actuellement", "en ce moment", "la", "exactement",
	}
	for _, f := range fillers {
		clean = strings.TrimSpace(strings.ReplaceAll(" "+clean+" ", " "+f+" ", " "))
	}
	clean = strings.Join(strings.Fields(clean), " ")

	// 3. Formules strictement valides pour demander l'heure courante
	validTimeQueries := []string{
		"quelle heure est il",
		"quelle heure il est",
		"il est quelle heure",
		"c est quelle heure",
		"tu as l heure",
		"t as l heure",
		"as tu l heure",
		"vous avez l heure",
		"auriez vous l heure",
		"c est quoi l heure",
		"l heure qu il est",
		"l heure exacte",
		"l heure actuelle",
		"l heure",
		"quelle heure",
	}

	for _, v := range validTimeQueries {
		if clean == v {
			return true
		}
	}
	return false
}

func detectDateQueryIntent(input string) bool {
	clean := strings.ToLower(input)
	clean = strings.ReplaceAll(clean, "'", " ")
	clean = strings.ReplaceAll(clean, "’", " ")
	clean = strings.ReplaceAll(clean, "-", " ")
	clean = strings.ReplaceAll(clean, "?", " ")
	clean = strings.ReplaceAll(clean, "!", " ")
	clean = strings.ReplaceAll(clean, ".", " ")
	clean = strings.ReplaceAll(clean, ",", " ")
	clean = strings.ReplaceAll(clean, ";", " ")
	clean = strings.ReplaceAll(clean, ":", " ")
	clean = strings.ReplaceAll(clean, "à", "a")
	clean = strings.ReplaceAll(clean, "â", "a")
	clean = strings.ReplaceAll(clean, "é", "e")
	clean = strings.ReplaceAll(clean, "è", "e")
	clean = strings.ReplaceAll(clean, "ê", "e")
	clean = strings.ReplaceAll(clean, "î", "i")
	clean = strings.ReplaceAll(clean, "ï", "i")
	clean = strings.ReplaceAll(clean, "ô", "o")
	clean = strings.ReplaceAll(clean, "ù", "u")
	clean = strings.ReplaceAll(clean, "û", "u")
	clean = strings.ReplaceAll(clean, "ç", "c")
	clean = strings.Join(strings.Fields(clean), " ")

	// 1. Rejets formels : dates d'événements, dates historiques, sorties, etc.
	// Attention : "date d'aujourd'hui" et "date du jour" sont valides pour la date du jour.
	dateExclusions := []string{
		"date de", "date des", "date limite",
		"sortie", "naissance", "mariage", "deces", "mort", "anniversaire",
		"expiration", "peremption", "fin", "debut", "prochain", "match", "film",
		"evenement", "rendez vous", "rdv", "reunion", "vacances", "ferie",
	}
	for _, excl := range dateExclusions {
		if strings.Contains(clean, excl) {
			return false
		}
	}
	if strings.Contains(clean, "date d ") && !strings.Contains(clean, "date d aujourd hui") {
		return false
	}
	if strings.Contains(clean, "date du ") && !strings.Contains(clean, "date du jour") {
		return false
	}

	// 2. Nettoyage des interpellations et formules de politesse
	fillers := []string{
		"dis moi", "dis", "pixel", "peux tu me donner", "peux tu me dire", "tu peux me donner", "tu peux me dire",
		"donne moi", "est ce que tu as", "est ce que tu peux", "s il te plait", "s il vous plait", "stp", "svp",
		"merci", "salut", "bonjour", "coucou", "hello", "d aujourd hui", "aujourd hui", "actuellement", "en ce moment",
	}
	for _, f := range fillers {
		clean = strings.TrimSpace(strings.ReplaceAll(" "+clean+" ", " "+f+" ", " "))
	}
	clean = strings.Join(strings.Fields(clean), " ")

	// 3. Formules strictement valides pour demander la date du jour
	validDateQueries := []string{
		"quel jour on est",
		"quel jour sommes nous",
		"on est quel jour",
		"sommes nous quel jour",
		"c est quel jour",
		"quelle est la date",
		"c est quoi la date",
		"quelle date on est",
		"on est quelle date",
		"c est quelle date",
		"la date",
		"la date exacte",
		"la date du jour",
	}

	for _, v := range validDateQueries {
		if clean == v {
			return true
		}
	}
	return false
}

func detectBillboardIntent(input string) bool {
	clean := strings.ToLower(input)
	clean = strings.ReplaceAll(clean, "'", " ")
	clean = strings.ReplaceAll(clean, "-", " ")
	clean = strings.ReplaceAll(clean, ".", " ")
	clean = strings.ReplaceAll(clean, "?", " ")

	// Si l'utilisateur pose une question informative sur le Billboard, ce n'est PAS un ordre de lancer la radio !
	infoQuestions := []string{
		"est-ce", "est ce", "existe", "qui est", "qui sont", "quel est", "quelle est", "quels sont", "quelles sont",
		"combien", "pourquoi", "comment", "parle moi", "parle-moi", "dis moi", "dis-moi", "cherche", "recherche",
		"trouve", "savoir", "connaître", "connaitre", "raconte", "explique", "historique", "record", "parcours",
	}
	for _, iq := range infoQuestions {
		if strings.Contains(clean, iq) {
			return false
		}
	}

	hasBillboardKeyword := false
	keywords := []string{
		"billboard", "bilboard", "biboar", "bilboar", "bilbor", "bilbao", "bilbo", "bilba", "bill board", "bille board",
		"vilvoorde", "vilvorde", "ville borde", "hot 100", "hot100", "hotte 100", "hotte sans", "hotte cent", "hot sans", "hot cent", "hot sang", "belote son",
	}
	for _, kw := range keywords {
		if strings.Contains(clean, kw) {
			hasBillboardKeyword = true
			break
		}
	}
	if !hasBillboardKeyword && !strings.Contains(clean, "top 100") {
		return false
	}

	// Pour déclencher la radio Billboard, il faut obligatoirement une intention explicite d'écoute ou de diffusion
	playKeywords := []string{
		"radio", "lance", "joue", "mets", "met", "écoute", "ecoute", "play", "diffuse", "fais écouter", "fais moi écouter",
	}
	for _, pk := range playKeywords {
		if strings.Contains(clean, pk) {
			return true
		}
	}

	return false
}

func extractBillboardRank(input string) int {
	clean := strings.ToLower(input)
	for _, ch := range []string{"'", "’", "-", "°", "."} {
		clean = strings.ReplaceAll(clean, ch, " ")
	}

	// 1. Text ordinals in French
	ordinalWords := map[string]int{
		"premier": 1, "premiere": 1, "première": 1,
		"deuxieme": 2, "deuxième": 2, "second": 2, "seconde": 2,
		"troisieme": 3, "troisième": 3,
		"quatrieme": 4, "quatrième": 4,
		"cinquieme": 5, "cinquième": 5,
		"sixieme": 6, "sixième": 6,
		"septieme": 7, "septième": 7,
		"huitieme": 8, "huitième": 8,
		"neuvieme": 9, "neuvième": 9,
		"dixieme": 10, "dixième": 10,
		"onzieme": 11, "onzième": 11,
		"douzieme": 12, "douzième": 12,
		"treizieme": 13, "treizième": 13,
		"quatorzieme": 14, "quatorzième": 14,
		"quinzieme": 15, "quinzième": 15,
		"seizieme": 16, "seizième": 16,
		"dix septieme": 17, "dix septième": 17,
		"dix huitieme": 18, "dix huitième": 18,
		"dix neuvieme": 19, "dix neuvième": 19,
		"vingtieme": 20, "vingtième": 20,
		"vingt et unieme": 21, "vingt et unième": 21,
		"trentieme": 30, "trentième": 30,
		"quarantieme": 40, "quarantième": 40,
		"cinquantieme": 50, "cinquantième": 50,
		"soixantieme": 60, "soixantième": 60,
		"soixante dixieme": 70, "soixante dixième": 70,
		"quatre vingtieme": 80, "quatre vingtième": 80,
		"quatre vingt dixieme": 90, "quatre vingt dixième": 90,
		"centieme": 100, "centième": 100,
	}
	for word, rank := range ordinalWords {
		re := regexp.MustCompile(`\b` + regexp.QuoteMeta(word) + `\b`)
		if re.MatchString(clean) {
			return rank
		}
	}

	// 2. Numeric ordinals, e.g.: "10e", "10ème", "10eme", "10è", "1er", "2nd"
	reOrdinal := regexp.MustCompile(`\b([1-9]\d?|100)\s*(?:e|ème|eme|è|er|ère|ere|nd|nde)\b`)
	if m := reOrdinal.FindStringSubmatch(clean); len(m) > 1 {
		if val, err := strconv.Atoi(m[1]); err == nil && val >= 1 && val <= 100 {
			return val
		}
	}

	// 3. place 10, position 10, rang 10, titre 10, numéro 10, numero 10, n 10
	rePlaceNum := regexp.MustCompile(`\b(?:place|position|rang|titre|morceau|chanson|numéro|numero|n)\s*(?:de\s+|d\s+)?([1-9]\d?|100)\b`)
	if m := rePlaceNum.FindStringSubmatch(clean); len(m) > 1 {
		if val, err := strconv.Atoi(m[1]); err == nil && val >= 1 && val <= 100 {
			return val
		}
	}

	// 4. 10 place, 10 position, 10 rang
	reNumPlace := regexp.MustCompile(`\b([1-9]\d?|100)\s*(?:place|position|rang)\b`)
	if m := reNumPlace.FindStringSubmatch(clean); len(m) > 1 {
		if val, err := strconv.Atoi(m[1]); err == nil && val >= 1 && val <= 100 {
			return val
		}
	}

	// 5. Formulations courantes pour le numéro 1
	if strings.Contains(clean, "numéro 1") || strings.Contains(clean, "numero 1") ||
		strings.Contains(clean, "le premier") || strings.Contains(clean, "la première") ||
		strings.Contains(clean, "la premiere") || strings.Contains(clean, "le 1er") ||
		strings.Contains(clean, "titre 1") {
		return 1
	}

	return 0
}

// normalizeFrench strips accents, punctuation and excess whitespace.
func normalizeFrench(s string) string {
	clean := strings.ToLower(s)
	replacer := strings.NewReplacer(
		"é", "e", "è", "e", "ê", "e", "ë", "e",
		"à", "a", "â", "a",
		"î", "i", "ï", "i",
		"ô", "o", "ö", "o",
		"ù", "u", "û", "u", "ü", "u",
		"ç", "c",
		"œ", "oe",
		"'", " ", "’", " ", "-", " ", ".", " ",
		"!", " ", "?", " ", ",", " ", ";", " ",
		":", " ", "\"", " ", "«", " ", "»", " ",
		"°", " ",
	)
	clean = replacer.Replace(clean)
	return strings.Join(strings.Fields(clean), " ")
}

// extractBillboardLimit extracts the requested quantity of tracks (e.g. "top 10", "les 10 titres", "5 premiers").
func extractBillboardLimit(input string) int {
	clean := normalizeFrench(input)

	// 1. Regex for "top 10", "top 5", "top 20"
	reTop := regexp.MustCompile(`\btop\s*(\d+)\b`)
	if m := reTop.FindStringSubmatch(clean); len(m) > 1 {
		if val, err := strconv.Atoi(m[1]); err == nil && val > 0 && val <= 100 {
			return val
		}
	}

	// 2. Regex for "10 titres", "10 premiers", "5 morceaux", "10 chansons", "10 hits", "10 musiques", "20 meilleurs morceaux"
	reCount := regexp.MustCompile(`\b(\d+)\s*(?:premiers?|premieres?|meilleurs?|meilleures?)?\s*(?:titres?|chansons?|morceaux?|sons?|hits?|musiques?|places?)\b`)
	if m := reCount.FindStringSubmatch(clean); len(m) > 1 {
		if val, err := strconv.Atoi(m[1]); err == nil && val > 0 && val <= 100 {
			return val
		}
	}

	// 3. French word counts
	wordCounts := map[string]int{
		"trois": 3, "cinq": 5, "dix": 10, "quinze": 15, "vingt": 20, "trente": 30, "cinquante": 50,
	}
	for word, count := range wordCounts {
		if strings.Contains(clean, word+" titres") || strings.Contains(clean, word+" premiers") ||
			strings.Contains(clean, word+" morceaux") || strings.Contains(clean, word+" chansons") {
			return count
		}
	}

	return 0
}

// detectMediaControlIntent recognizes media control commands like next, previous, pause, play, stop.
// It handles conversational French phrasing (e.g. "passe au suivant", "musique suivante", "titre suivant").
var (
	reDirectPlaySwitch = regexp.MustCompile(`(?i)^(?:(?:ok|okay|bon|allez|alors|eh|h[eé]|oui|super|parfait|pixel|merci|stp|svp)[\s,;!.:]*)*(?:(?:arr[eê]te[rz]?|arr[eê]t|stop(?:pe[rz]?)?|coupe[rz]?|change[rz]?|passe[rz]?)(?:\s+(?:[cç]a|cela|la\s+musique|le\s+morceau|le\s+titre|la\s+chanson|le\s+son|la\s+lecture|le\s+flux|tout))?[\s,;]*(?:et|puis|plut[oô]t|maintenant)?[\s,;]*)?(?:fais[\s\-]*moi\s+[eé]couter|fait[\s\-]*moi\s+[eé]couter|fais\s+[eé]couter|fait\s+[eé]couter|mets[\s\-]*moi|mets|met|joue[\s\-]*moi|joue|lance[\s\-]*moi|lance|balance[\s\-]*moi|balance|[eé]coute[rz]?)\s+(?:plut[oô]t\s+)?(.+)$`)
	reTrailingDevice   = regexp.MustCompile(`(?i)\s+(?:sur\s+(?:mon\s+|le\s+|la\s+)?(?:pc|ordi|enceintes|t[eé]l[eé]?|t[eé]l[eé]phone|mobile|portable|smartphone|android)|s['’]il\s+te\s+pla[iî]t|stp|svp|merci)\s*[.!?]*$`)
)

// detectDirectMusicPlayIntent deterministically extracts a track/album/artist query from direct
// play commands and compound stop+play hot-switches (e.g. "ok arrêt et fait moi écouter Songs in
// the Key of Life (Stevie Wonder)"), avoiding LLM router misses and preventing stop-only capture.
func detectDirectMusicPlayIntent(input string) (string, bool) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", false
	}
	lower := strings.ToLower(trimmed)

	// Exclude informative questions, compilations/selections (handled by LLM router for multi-track "||"),
	// downloads, and non-music technical/system launch commands.
	for _, excluded := range []string{
		"compilation", "sélection", "selection", "playlist", "play list",
		"télécharge", "telecharge", "recherche", "serveur", "script", "skill", "brique",
		"article", "diagnostic", "logs", "audit", "pause", "rappel", "alarme", "minuteur",
		"à jour", "a jour", "en ligne", "caméra", "camera", "mail", "email", "message",
		"quels sont", "quel est", "quelle est", "liste des", "parle-moi", "parle moi",
		"c'est quoi", "qu'est-ce que", "classement", "suivant", "suivante", "précédent", "precedent",
	} {
		if strings.Contains(lower, excluded) {
			return "", false
		}
	}

	m := reDirectPlaySwitch.FindStringSubmatch(trimmed)
	if len(m) < 2 {
		return "", false
	}
	query := strings.TrimSpace(m[1])
	query = reTrailingDevice.ReplaceAllString(query, "")
	query = strings.Trim(query, " \t\r\n.,!?;:\"'")
	if len([]rune(query)) < 2 {
		return "", false
	}
	// Do not hijack pure control words like "lance la lecture" / "mets en pause"
	if _, isCtrl := detectMediaControlIntent(query); isCtrl {
		return "", false
	}
	lowerQ := strings.ToLower(query)
	if lowerQ == "la musique" || lowerQ == "de la musique" || lowerQ == "la lecture" || lowerQ == "le son" {
		return "", false
	}
	return query, true
}

// classifyMediaControlQuery distinguishes exact media transport controls ("stop", "next", "pause",
// etc.) from real song/artist titles that happen to contain words like "stop", "play", or "passe"
// (e.g. "Don't Stop Me Now", "Coldplay", "Stop Crying Your Heart Out").
func classifyMediaControlQuery(query string) (string, bool) {
	cmd := strings.ToLower(strings.TrimSpace(query))
	switch cmd {
	case "play", "pause", "toggle", "next", "previous", "stop", "skip":
		if cmd == "skip" {
			return "next", true
		}
		return cmd, true
	}
	if mapped, ok := detectMediaControlIntent(cmd); ok {
		return mapped, true
	}
	return "", false
}

func detectMediaControlIntent(input string) (string, bool) {
	// If the user is asking for a compound hot-switch ("ok arrêt et fait moi écouter Stevie Wonder"),
	// do NOT trap it as a pure "stop" command — let direct play / media routing reset & play the new track!
	if _, isPlaySwitch := detectDirectMusicPlayIntent(input); isPlaySwitch {
		return "", false
	}

	clean := normalizeFrench(input)
	if clean == "" {
		return "", false
	}

	// Filter out informative questions (e.g. "qui est le suivant", "pourquoi la musique s'arrête")
	infoPrefixes := []string{
		"qui est", "qui sont", "quel est", "quelle est", "quels sont", "quelles sont",
		"pourquoi", "comment", "qu est ce", "c est quoi", "savoir", "connais tu", "connaissez vous",
	}
	for _, ip := range infoPrefixes {
		if strings.HasPrefix(clean, ip) {
			return "", false
		}
	}

	// Strip polite words/fillers (including leading "ok", "bon", "allez", "eh" common in voice)
	fillers := []string{
		"s il te plait", "s il vous plait", "stp", "svp", "merci", "pixel",
	}
	trimmed := clean
	for _, f := range fillers {
		trimmed = strings.TrimSpace(strings.ReplaceAll(trimmed, f, " "))
	}
	trimmed = strings.Join(strings.Fields(trimmed), " ")
	for _, lead := range []string{"ok ", "okay ", "bon ", "allez ", "alors ", "eh ", "he ", "oui "} {
		if strings.HasPrefix(trimmed, lead) {
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, lead))
		}
	}

	// 1. Next / Skip
	if isNextCommand(trimmed) {
		return "next", true
	}

	// 2. Previous / Back
	if isPreviousCommand(trimmed) {
		return "previous", true
	}

	// 3. Stop
	if isStopCommand(trimmed) {
		return "stop", true
	}

	// 4. Pause
	if isPauseCommand(trimmed) {
		return "pause", true
	}

	// 5. Play / Resume
	if isPlayResumeCommand(trimmed) {
		return "play", true
	}

	return "", false
}

func isNextCommand(s string) bool {
	if s == "next" || s == "skip" || s == "suivant" || s == "suivante" || s == "suivants" || s == "suivantes" || s == "passe" ||
		s == "le suivant" || s == "la suivante" || s == "la suite" || s == "a la suite" || s == "à la suite" ||
		s == "creation suivante" || s == "la creation suivante" || s == "mix suivant" || s == "le mix suivant" ||
		s == "la c est le suivant" {
		return true
	}
	if s == "au suivant" || s == "a la suivante" || s == "à la suivante" || s == "aux suivants" {
		return true
	}
	if s == "passe au suivant" || s == "passe a la suivante" || s == "passe à la suivante" ||
		s == "passe a la suite" || s == "passe à la suite" || s == "passe la suite" || s == "passe la suite en" ||
		s == "passez au suivant" || s == "passez a la suivante" || s == "passez à la suivante" ||
		s == "passez a la suite" || s == "passez à la suite" || s == "passez la suite" || s == "passez la suite en" ||
		s == "passe au morceau suivant" || s == "passe au titre suivant" || s == "passe a la chanson suivante" ||
		s == "passe a la musique suivante" || s == "passe a la piste suivante" {
		return true
	}
	if s == "titre suivant" || s == "morceau suivant" || s == "chanson suivante" || s == "musique suivante" || s == "piste suivante" ||
		s == "le titre suivant" || s == "le morceau suivant" || s == "la chanson suivante" || s == "la musique suivante" || s == "la piste suivante" {
		return true
	}
	if s == "mets le suivant" || s == "mets la suivante" || s == "joue le suivant" || s == "joue la suivante" || s == "lance le suivant" || s == "lance la suivante" {
		return true
	}
	if strings.HasPrefix(s, "mets le titre suivant") || strings.HasPrefix(s, "mets le morceau suivant") ||
		strings.HasPrefix(s, "mets la chanson suivante") || strings.HasPrefix(s, "mets la musique suivante") ||
		strings.HasPrefix(s, "joue le titre suivant") || strings.HasPrefix(s, "joue le morceau suivant") ||
		strings.HasPrefix(s, "joue la chanson suivante") || strings.HasPrefix(s, "joue la musique suivante") ||
		strings.HasPrefix(s, "lance le titre suivant") || strings.HasPrefix(s, "lance le morceau suivant") ||
		strings.HasPrefix(s, "lance la chanson suivante") || strings.HasPrefix(s, "lance la musique suivante") {
		return true
	}
	if s == "passe la musique" || s == "passe le morceau" || s == "passe le titre" || s == "passe la chanson" ||
		s == "passe ce morceau" || s == "passe cette musique" || s == "passe cette chanson" || s == "passe ce titre" ||
		s == "passe ca" || s == "passe cela" || s == "skip ca" || s == "skip cela" {
		return true
	}
	if s == "chanson d apres" || s == "morceau d apres" || s == "titre d apres" || s == "musique d apres" ||
		s == "la chanson d apres" || s == "le morceau d apres" || s == "le titre d apres" || s == "la musique d apres" {
		return true
	}
	if s == "change de musique" || s == "change de morceau" || s == "change de titre" || s == "change de chanson" || s == "change de piste" ||
		s == "change la musique" || s == "change le morceau" || s == "change le titre" || s == "change la chanson" || s == "change" {
		return true
	}
	if len(s) < 45 {
		if strings.HasSuffix(s, "suivant") || strings.HasSuffix(s, "suivante") ||
			strings.HasSuffix(s, "musique suivante") || strings.HasSuffix(s, "chanson suivante") ||
			strings.HasSuffix(s, "morceau suivant") || strings.HasSuffix(s, "titre suivant") ||
			strings.HasSuffix(s, "piste suivante") {
			return true
		}
		if strings.HasPrefix(s, "passe au") || strings.HasPrefix(s, "passe a la") || strings.HasPrefix(s, "passe à la") ||
			strings.HasPrefix(s, "passe le") || strings.HasPrefix(s, "passe la") {
			if strings.Contains(s, "suivant") || strings.Contains(s, "suivante") {
				return true
			}
		}
	}
	return false
}

func isPreviousCommand(s string) bool {
	if s == "previous" || s == "prev" || s == "back" || s == "précédent" || s == "precedent" || s == "précédente" || s == "precedente" ||
		s == "précédant" || s == "precedant" || s == "précédante" || s == "precedante" ||
		s == "le precedent" || s == "la precedente" || s == "le precedant" || s == "la precedante" ||
		s == "au precedent" || s == "a la precedente" || s == "au precedant" || s == "a la precedante" ||
		s == "au précédent" || s == "à la précédente" || s == "retour" ||
		s == "creation precedente" || s == "creation precedante" || s == "la creation precedente" || s == "la creation precedante" ||
		s == "mix precedent" || s == "mix precedant" || s == "le mix precedent" {
		return true
	}
	if s == "passe au precedent" || s == "passe a la precedente" || s == "passe au précédent" || s == "passe à la précédente" ||
		s == "passe au precedant" || s == "passe a la precedante" ||
		s == "passe au morceau precedent" || s == "passe au titre precedent" || s == "passe a la chanson precedente" || s == "passe a la musique precedente" {
		return true
	}
	if s == "titre precedent" || s == "morceau precedent" || s == "chanson precedente" || s == "musique precedente" ||
		s == "titre précédent" || s == "morceau précédent" || s == "chanson précédente" || s == "musique précédente" ||
		s == "le titre precedent" || s == "le morceau precedent" || s == "la chanson precedente" || s == "la musique precedente" {
		return true
	}
	if s == "mets le precedent" || s == "mets la precedente" || s == "mets le precedant" || s == "mets la precedante" ||
		s == "joue le precedent" || s == "joue la precedente" || s == "joue le precedant" || s == "joue la precedante" ||
		s == "lance le precedent" || s == "lance la precedente" || s == "lance le precedant" || s == "lance la precedante" {
		return true
	}
	if s == "chanson d avant" || s == "morceau d avant" || s == "titre d avant" || s == "musique d avant" || s == "reviens en arriere" || s == "reviens en arrière" {
		return true
	}
	if len(s) < 45 {
		if strings.HasSuffix(s, "precedent") || strings.HasSuffix(s, "precedente") ||
			strings.HasSuffix(s, "precedant") || strings.HasSuffix(s, "precedante") ||
			strings.HasSuffix(s, "précédent") || strings.HasSuffix(s, "précédente") ||
			strings.HasSuffix(s, "précédant") || strings.HasSuffix(s, "précédante") ||
			strings.HasSuffix(s, "musique precedente") || strings.HasSuffix(s, "chanson precedente") ||
			strings.HasSuffix(s, "morceau precedent") || strings.HasSuffix(s, "titre precedent") {
			return true
		}
	}
	return false
}

func isStopCommand(s string) bool {
	if s == "stop" || s == "arrête" || s == "arrete" || s == "arrêt" || s == "arret" ||
		s == "arrete ca" || s == "arrête ça" || s == "arret ca" || s == "coupe ca" || s == "coupe ça" ||
		s == "stop ca" || s == "stop ça" || s == "arrete tout" || s == "arrête tout" ||
		s == "quitte" || s == "coupe" || s == "silence" ||
		s == "tais toi" || s == "tais-toi" || s == "taire" || s == "stoppe" || s == "stop it" {
		return true
	}
	if strings.Contains(s, "arrete la musique") || strings.Contains(s, "arrête la musique") ||
		strings.Contains(s, "arrete la lecture") || strings.Contains(s, "arrête la lecture") ||
		strings.Contains(s, "arrete le flux") || strings.Contains(s, "arrête le flux") ||
		strings.Contains(s, "coupe le flux") || strings.Contains(s, "stop le flux") ||
		strings.Contains(s, "paraitre le flux") || strings.Contains(s, "paraître le flux") ||
		strings.Contains(s, "arret de la musique") || strings.Contains(s, "arrêt de la musique") ||
		strings.Contains(s, "arreter la musique") || strings.Contains(s, "arrêter la musique") ||
		strings.Contains(s, "arrete le son") || strings.Contains(s, "arrête le son") ||
		strings.Contains(s, "arreter le son") || strings.Contains(s, "arrêter le son") ||
		strings.Contains(s, "coupe la musique") || strings.Contains(s, "coupe le son") ||
		strings.Contains(s, "coupe la lecture") || strings.Contains(s, "stop la lecture") ||
		strings.Contains(s, "couper la musique") || strings.Contains(s, "couper le son") ||
		strings.Contains(s, "stop la musique") || strings.Contains(s, "stop le son") ||
		strings.Contains(s, "stoppe la musique") || strings.Contains(s, "stoppe le son") ||
		s == "stop musique" || s == "coupe musique" || s == "fin de la musique" {
		return true
	}
	return false
}

func isPauseCommand(s string) bool {
	if s == "pause" || strings.HasPrefix(s, "mets en pause") || strings.HasPrefix(s, "met en pause") ||
		strings.HasPrefix(s, "mettre en pause") || s == "en pause" {
		return true
	}
	return false
}

func isPlayResumeCommand(s string) bool {
	if s == "play" || s == "lecture" || s == "reprends" || s == "relance" || s == "continue" || s == "reprendre" {
		return true
	}
	if strings.HasPrefix(s, "reprends la musique") || strings.HasPrefix(s, "relance la musique") ||
		strings.HasPrefix(s, "continue la musique") || strings.HasPrefix(s, "reprends la lecture") ||
		strings.HasPrefix(s, "relance la lecture") {
		return true
	}
	return false
}

func formatCleanTrackName(name string) string {
	clean := name
	if idx := strings.Index(clean, " : "); idx != -1 {
		clean = clean[idx+3:]
	}
	clean = strings.TrimPrefix(clean, "Lecture de : ")
	clean = strings.TrimPrefix(clean, "Radio Auto : ")
	lower := strings.ToLower(clean)
	if strings.HasSuffix(lower, " lyrics") {
		clean = clean[:len(clean)-7]
	} else if strings.HasSuffix(lower, " paroles") {
		clean = clean[:len(clean)-8]
	}
	return strings.TrimSpace(clean)
}

func hasExplicitMediaIntent(input string) bool {
	lower := strings.ToLower(strings.TrimSpace(input))
	if lower == "" {
		return false
	}
	mediaTokens := []string{
		"joue", "mets", "met ", "lance", "écoute", "ecoute", "play",
		"musique", "chanson", "titre", "morceau", "playlist", "play list",
		"compilation", "album", "artiste", "radio", "billboard", "biboar", "bilboar",
		"remix", "kdj", "clip", "audio", "zik", "dj", "volume", "son ",
		"suivant", "next", "précédent", "precedent", "previous", "pause",
		"stop", "arrête", "arrete", "coupe", "reprend", "continue", "skip",
	}
	for _, tok := range mediaTokens {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}

// prepareDeviceMediaReset stops local playback / pending tasks ONLY for the resolved
// targetDevice so smartphone commands do not interrupt PC playback (and vice versa).
func (a *SuperiorAgent) prepareDeviceMediaReset(ctx context.Context, input string) string {
	targetDevice := a.resolveTargetDeviceWithCtx(ctx, input)
	if targetDevice == "pc" {
		if a.scheduler != nil {
			a.scheduler.CancelAutoplay()
		}
		if a.webAgent != nil {
			_, _ = a.webAgent.ControlMedia("stop")
		}
	}
	if a.scheduler != nil {
		for _, t := range a.scheduler.GetTasks() {
			if t.Type == "play_music" && (t.Status == scheduler.StatusRunning || t.Status == scheduler.StatusPending) {
				taskDev := normalizeClientDevice(t.TargetDevice)
				if t.TargetDevice == "" {
					taskDev = "pc"
				}
				if taskDev == targetDevice {
					_ = a.scheduler.Cancel(t.ID)
				}
			}
		}
	}
	return targetDevice
}

func (a *SuperiorAgent) handleBillboardRadioDirect(ctx context.Context, input string) string {
	if a.skillManager == nil || a.scheduler == nil {
		return "Le gestionnaire de tâches ou de briques n'est pas initialisé."
	}
	result, err := a.skillManager.ExecuteSkill(ctx, "billboard_radio", "--json "+input)
	if err != nil {
		return fmt.Sprintf("Désolé, je n'ai pas pu récupérer le classement Billboard : %v", err)
	}
	var bbData struct {
		Label  string `json:"label"`
		Count  int    `json:"count"`
		Tracks []struct {
			Rank   int    `json:"rank"`
			Title  string `json:"title"`
			Artist string `json:"artist"`
			Query  string `json:"query"`
		} `json:"tracks"`
	}
	if errJSON := json.Unmarshal([]byte(strings.TrimSpace(result)), &bbData); errJSON != nil || len(bbData.Tracks) == 0 {
		return "Désolé, je n'ai pas pu lire la liste des titres Billboard."
	}

	targetDevice := a.prepareDeviceMediaReset(ctx, input)

	targetRank := extractBillboardRank(input)
	lowerInput := strings.ToLower(input)
	isFromRank := strings.Contains(lowerInput, "à partir") || strings.Contains(lowerInput, "a partir") ||
		strings.Contains(lowerInput, "depuis") || strings.Contains(lowerInput, "en partant")

	// Si un rang spécifique est demandé (ex: "la 10e place", "le numéro 5", "la 20ème", etc.)
	if targetRank > 0 {
		var targetIndex int = -1
		for i := range bbData.Tracks {
			if bbData.Tracks[i].Rank == targetRank {
				targetIndex = i
				break
			}
		}
		if targetIndex == -1 && targetRank <= len(bbData.Tracks) {
			targetIndex = targetRank - 1
		}

		if targetIndex == -1 {
			return fmt.Sprintf("Désolé, la place n°%d n'a pas été trouvée dans le classement %s (%d titres disponibles).", targetRank, bbData.Label, len(bbData.Tracks))
		}

		targetTrack := bbData.Tracks[targetIndex]
		taskLabel := fmt.Sprintf("📻 %s #%d : %s", bbData.Label, targetTrack.Rank, targetTrack.Query)
		t := a.scheduler.EnqueueWithDevice("play_music", taskLabel, targetTrack.Query, 0, targetDevice)
		if t != nil {
			t.SetAnnouncement(formatBillboardAnnouncement(targetTrack.Rank, targetTrack.Title, targetTrack.Artist, bbData.Label))
		}

		if isFromRank {
			remaining := bbData.Tracks[targetIndex+1:]
			if limit := extractBillboardLimit(input); limit > 0 && limit < len(remaining) {
				remaining = remaining[:limit]
			}
			for i := range remaining {
				tr := remaining[i]
				tl := fmt.Sprintf("📻 %s #%d : %s", bbData.Label, tr.Rank, tr.Query)
				subT := a.scheduler.EnqueueWithDevice("play_music", tl, tr.Query, 0, targetDevice)
				if subT != nil {
					subT.SetAnnouncement(formatBillboardAnnouncement(tr.Rank, tr.Title, tr.Artist, bbData.Label))
				}
			}
		}

		a.scheduler.TriggerDispatch()
		return ""
	}

	// Sinon, enchaîner l'intégralité du classement depuis le #1 (ou le nombre de titres demandé)
	tracksToQueue := bbData.Tracks
	if limit := extractBillboardLimit(input); limit > 0 && limit < len(tracksToQueue) {
		tracksToQueue = tracksToQueue[:limit]
	}
	for _, tr := range tracksToQueue {
		taskLabel := fmt.Sprintf("📻 %s #%d : %s", bbData.Label, tr.Rank, tr.Query)
		t := a.scheduler.EnqueueWithDevice("play_music", taskLabel, tr.Query, 0, targetDevice)
		if t != nil {
			t.SetAnnouncement(formatBillboardAnnouncement(tr.Rank, tr.Title, tr.Artist, bbData.Label))
		}
	}
	a.scheduler.TriggerDispatch()
	return ""
}

func cleanSongForSpeech(text string) string {
	reParen := regexp.MustCompile(`\s*[\(\[][^\)\]]*[\)\]]`)
	cleaned := reParen.ReplaceAllString(text, "")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return text
	}
	return cleaned
}

func formatBillboardAnnouncement(rank int, title, artist, label string) string {
	cleanTitle := cleanSongForSpeech(title)
	cleanArtist := cleanSongForSpeech(artist)

	if rank == 1 {
		return fmt.Sprintf("À la première place de la radio %s, voici le numéro un incontesté : %s, par %s !", label, cleanTitle, cleanArtist)
	}

	templates := []string{
		"À la %dème place, nous écoutons maintenant %s, de %s.",
		"En %dème position, voici %s, par %s.",
		"On poursuit ce classement Billboard à la %dème place avec %s, et son titre %s.",
		"À la %dème position, nous retrouvons %s, avec %s.",
		"Au rang numéro %d, voici %s, par %s.",
	}
	idx := (rank - 2) % len(templates)
	if idx < 0 {
		idx = 0
	}

	switch idx {
	case 2:
		return fmt.Sprintf(templates[idx], rank, cleanArtist, cleanTitle)
	case 3:
		return fmt.Sprintf(templates[idx], rank, cleanArtist, cleanTitle)
	default:
		return fmt.Sprintf(templates[idx], rank, cleanTitle, cleanArtist)
	}
}

var reOpenAudioMixLaunch = regexp.MustCompile(`\b(?:lance(?:r|s)?|mets?|met|fais?|fai|joue(?:r|s)?|genere(?:r)?|cree(?:r)?)\s+(?:moi\s+)?(?:un|des)\s+mix(?:es)?\b`)

// SupportedOpenAudioTransitions lists all DJ transition modes supported by Pixel's OpenAudio engine.
var SupportedOpenAudioTransitions = []string{
	"auto",
	"drop_in",
	"crossfade",
	"stem_echo_out",
	"loop_tease",
	"creative_layer",
	"echo_drop_in",
}

// IsSupportedOpenAudioTransition reports whether mode is a recognized OpenAudio DJ transition mode.
func IsSupportedOpenAudioTransition(mode string) bool {
	m := strings.ToLower(strings.TrimSpace(mode))
	for _, allowed := range SupportedOpenAudioTransitions {
		if m == allowed {
			return true
		}
	}
	return false
}

// DetectOpenAudioTransitionMode extracts an explicit DJ transition mode from a natural request,
// defaulting to "auto" when none is forced. Specifically recognizes `stem_echo_out` (and French
// vocal-echo phrasing) for sung verse/chorus endings into rhythmic intros.
func DetectOpenAudioTransitionMode(input string) string {
	clean := normalizeFrench(input)
	if clean == "" {
		return "auto"
	}
	rawLow := strings.ToLower(input)
	switch {
	case strings.Contains(rawLow, "stem_echo_out") ||
		strings.Contains(clean, "stem echo out") ||
		strings.Contains(clean, "echo vocal") ||
		strings.Contains(clean, "echo sur la voix") ||
		strings.Contains(clean, "voix en echo"):
		return "stem_echo_out"
	case strings.Contains(rawLow, "loop_tease") || strings.Contains(clean, "loop tease"):
		return "loop_tease"
	case strings.Contains(rawLow, "creative_layer") || strings.Contains(clean, "creative layer"):
		return "creative_layer"
	case strings.Contains(rawLow, "echo_drop_in") || strings.Contains(clean, "echo drop in"):
		return "echo_drop_in"
	case strings.Contains(rawLow, "crossfade"):
		return "crossfade"
	case strings.Contains(rawLow, "drop_in") || strings.Contains(clean, "drop in"):
		return "drop_in"
	default:
		return "auto"
	}
}

func buildOpenAudioMixSkillArg(input string, targetDevice string) string {
	parts := []string{"--json", "--director-url", "http://127.0.0.1:8080/api/dj/director/decide"}
	if targetDevice == "android" {
		parts = append(parts, "--android")
	}
	if mode := DetectOpenAudioTransitionMode(input); mode != "" && mode != "auto" && IsSupportedOpenAudioTransition(mode) {
		parts = append(parts, "--transition-type", mode)
	}
	if strings.TrimSpace(input) != "" {
		parts = append(parts, input)
	}
	return strings.Join(parts, " ")
}

// detectOpenAudioMixIntent detects requests for a local OpenAudio Pro DJ mix
// (e.g. "lance un mix avec discoteque-80s", "lance un mix", "fais un mix openaudio").
func detectOpenAudioMixIntent(input string) bool {
	clean := normalizeFrench(input)
	if clean == "" {
		return false
	}

	if _, isCtrl := detectMediaControlIntent(input); isCtrl {
		return false
	}
	if strings.Contains(clean, "kdj") || strings.Contains(clean, "k dj") ||
		strings.Contains(clean, "billboard") || strings.Contains(clean, "youtube") ||
		strings.Contains(clean, "telecharge") || strings.Contains(clean, "download") {
		return false
	}

	// Exclude informative questions unless starting with an explicit launch verb
	infoPrefixes := []string{
		"est ce", "existe", "qui a", "qui est", "qui sont", "quel est", "quelle est",
		"combien", "pourquoi", "comment", "c est quoi", "qu est ce", "parle moi", "dis moi", "explique",
	}
	playPrefixes := []string{
		"lance", "lances", "joue", "joues", "mets", "met", "fais", "fai", "genere", "cree",
		"pixel lance", "pixel mets", "pixel fais", "pixel joue",
	}
	startsWithPlay := false
	for _, pp := range playPrefixes {
		if strings.HasPrefix(clean, pp+" ") || clean == pp {
			startsWithPlay = true
			break
		}
	}
	if !startsWithPlay {
		for _, ip := range infoPrefixes {
			if strings.Contains(clean, ip) {
				return false
			}
		}
	}

	if strings.Contains(clean, "un mix avec") || strings.Contains(clean, "mix court") ||
		strings.Contains(clean, "mixes courts") || strings.Contains(clean, "mix openaudio") ||
		strings.Contains(clean, "mix open audio") ||
		strings.Contains(clean, "concierto discoteque") || strings.Contains(clean, "concierto discotheque") ||
		strings.Contains(clean, "concierto discotek") || strings.Contains(clean, "concierto discotec") {
		return true
	}
	if startsWithPlay && DetectOpenAudioTransitionMode(input) != "auto" {
		return true
	}
	if reOpenAudioMixLaunch.MatchString(clean) {
		return true
	}
	return false
}

func (a *SuperiorAgent) handleOpenAudioMixDirect(ctx context.Context, input string) string {
	if a.skillManager == nil || a.scheduler == nil {
		return "Le gestionnaire de tâches ou de briques n'est pas initialisé."
	}

	targetDevice := a.prepareDeviceMediaReset(ctx, input)
	skillArg := buildOpenAudioMixSkillArg(input, targetDevice)

	result, err := a.skillManager.ExecuteSkill(ctx, "openaudio_dj_mix", skillArg)
	if err != nil {
		return fmt.Sprintf("Désolé, je n'ai pas pu préparer le mix OpenAudio : %v", err)
	}

	var mixData struct {
		Status       string  `json:"status"`
		Error        string  `json:"error"`
		Mode         string  `json:"mode"`
		FolderLabel  string  `json:"folder_label"`
		SessionID    string  `json:"session_id"`
		SessionDir   string  `json:"session_dir"`
		MixToken     string  `json:"mix_token"`
		FirstChunk   string  `json:"first_chunk"`
		AnchorBPM    float64 `json:"anchor_bpm"`
		TrackCount   int     `json:"track_count"`
		Announcement string  `json:"announcement"`
		Tracks       []struct {
			Index   int     `json:"index"`
			Title   string  `json:"title"`
			Artist  string  `json:"artist"`
			BPM     float64 `json:"bpm"`
			Camelot string  `json:"camelot"`
		} `json:"tracks"`
	}

	jsonPayload := strings.TrimSpace(result)
	if idx := strings.Index(jsonPayload, "{"); idx > 0 {
		jsonPayload = jsonPayload[idx:]
	}

	if errJSON := json.Unmarshal([]byte(jsonPayload), &mixData); errJSON != nil || mixData.Status != "ok" || mixData.FirstChunk == "" {
		if mixData.Error != "" {
			return mixData.Error
		}
		return "Désolé, je n'ai pas pu générer le mix OpenAudio."
	}

	label := fmt.Sprintf("🎧 Mix OpenAudio (%s · ~%.0f BPM)", mixData.FolderLabel, mixData.AnchorBPM)
	if mixData.Mode == "concierto_discoteque" {
		label = fmt.Sprintf("🎙️ Concierto Discoteque (%s · ~%.0f BPM)", mixData.FolderLabel, mixData.AnchorBPM)
	}
	if targetDevice == "android" {
		baseURL := RequestBaseURLFromContext(ctx)
		if baseURL == "" {
			baseURL = "http://127.0.0.1:8080"
		}
		streamBaseURL := mediaMixStreamBaseURL(baseURL)
		streamURL := fmt.Sprintf("%s/api/media/live_radio?session=%s&sig=%s",
			streamBaseURL,
			url.QueryEscape(mixData.SessionID),
			url.QueryEscape(mixData.MixToken),
		)
		t := a.scheduler.EnqueueWithDevice("play_music", label, "openaudio_mix:"+mixData.SessionDir, 0, targetDevice)
		if t != nil {
			t.ResolvedURL = streamURL
			t.ResolvedTitle = label
			t.IsDirect = true
			if mixData.Announcement != "" {
				t.SetAnnouncement(mixData.Announcement)
			}
		}
	} else {
		t := a.scheduler.EnqueueWithDevice("play_music", label, "openaudio_mix:"+mixData.SessionDir, 0, targetDevice)
		if t != nil {
			t.ResolvedURL = mixData.FirstChunk
			t.ResolvedTitle = label
			t.IsDirect = true
			if mixData.Announcement != "" {
				t.SetAnnouncement(mixData.Announcement)
			}
		}
	}

	a.scheduler.TriggerDispatch()
	return ""
}

// mediaMixStreamBaseURL maps self-signed HTTPS Pixel ports (:38443 / :8443) to
// their companion HTTP endpoints (:38080 / :8080) when generating /api/media/mix URLs.
// Android MediaPlayer rejects self-signed TLS certs, whereas /api/media/mix is already
// authorized by an unguessable 24-byte per-session signature token (sig=...).
func mediaMixStreamBaseURL(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return "http://127.0.0.1:8080"
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return trimmed
	}
	host, port, errSplit := net.SplitHostPort(u.Host)
	if errSplit != nil {
		return trimmed
	}
	switch port {
	case "38443":
		u.Scheme = "http"
		u.Host = net.JoinHostPort(host, "38080")
	case "8443":
		u.Scheme = "http"
		u.Host = net.JoinHostPort(host, "8080")
	}
	return strings.TrimRight(u.String(), "/")
}

// detectDJRemixIntent detects when the user wants to launch revisited "Remix" tracks on YouTube in DJ mode
// (e.g. "lance moi un remix", "lance-moi un remix", "mets un remix", "lance moi un remix de Fine Young Cannibals").
func detectDJRemixIntent(input string) bool {
	if detectOpenAudioMixIntent(input) {
		return false
	}
	clean := normalizeFrench(input)
	if clean == "" {
		return false
	}

	// Exclude local folder playback (e.g. ~/Musique/MIX-EXTENDED) and downloads
	if strings.Contains(clean, "mix extended") || strings.Contains(clean, "mix_extended") ||
		strings.Contains(clean, "repertoire") || strings.Contains(clean, "dossier") ||
		strings.Contains(clean, "local") || strings.Contains(clean, "telecharge") {
		return false
	}

	// Exclude media stop/pause/next commands
	if _, isCtrl := detectMediaControlIntent(input); isCtrl {
		return false
	}

	// Exclude informative questions unless they start with an explicit play command
	infoPrefixes := []string{
		"est ce", "existe", "qui a", "qui est", "qui sont", "quel est", "quelle est",
		"quels sont", "quelles sont", "combien", "pourquoi", "comment", "c est quoi",
		"qu est ce", "parle moi", "dis moi", "explique", "raconte",
	}
	playPrefixes := []string{
		"lance", "lances", "joue", "joues", "mets", "met", "ecoute", "fais moi ecouter",
		"fais ecouter", "balance", "diffuse", "play", "pixel lance", "pixel joue", "pixel mets",
	}
	startsWithPlay := false
	for _, pp := range playPrefixes {
		if strings.HasPrefix(clean, pp+" ") || clean == pp {
			startsWithPlay = true
			break
		}
	}
	if !startsWithPlay {
		for _, ip := range infoPrefixes {
			if strings.Contains(clean, ip) {
				return false
			}
		}
	}

	hasRemixKeyword := strings.Contains(clean, "remix") ||
		strings.Contains(clean, "re mix") ||
		strings.Contains(clean, "version revisite") ||
		strings.Contains(clean, "versions revisite") ||
		strings.Contains(clean, "mode dj")
	if !hasRemixKeyword {
		return false
	}

	playKeywords := []string{
		"lance", "lances", "joue", "joues", "mets", "met", "ecoute", "ecouter",
		"play", "diffuse", "balance", "fais ecouter", "fais moi ecouter", "mode dj",
	}
	for _, pk := range playKeywords {
		if strings.Contains(clean, pk) {
			return true
		}
	}

	return false
}

func (a *SuperiorAgent) handleDJRemixDirect(ctx context.Context, input string) string {
	if a.skillManager == nil || a.scheduler == nil {
		return "Le gestionnaire de tâches ou de briques n'est pas initialisé."
	}
	result, err := a.skillManager.ExecuteSkill(ctx, "dj_remix", "--json "+input)
	if err != nil {
		return fmt.Sprintf("Désolé, je n'ai pas pu préparer la sélection DJ Remix : %v", err)
	}
	var remixData struct {
		Label  string `json:"label"`
		Count  int    `json:"count"`
		Tracks []struct {
			Rank      int    `json:"rank"`
			Title     string `json:"title"`
			BaseTitle string `json:"base_title"`
			Artist    string `json:"artist"`
			Remix     string `json:"remix"`
			Query     string `json:"query"`
			URL       string `json:"url"`
		} `json:"tracks"`
	}
	if errJSON := json.Unmarshal([]byte(strings.TrimSpace(result)), &remixData); errJSON != nil || len(remixData.Tracks) == 0 {
		return "Désolé, je n'ai pas pu lire la sélection de morceaux DJ Remix."
	}

	targetDevice := a.prepareDeviceMediaReset(ctx, input)

	for i, tr := range remixData.Tracks {
		rank := tr.Rank
		if rank <= 0 {
			rank = i + 1
		}
		taskLabel := fmt.Sprintf("🎧 %s #%d : %s", remixData.Label, rank, tr.Query)
		t := a.scheduler.EnqueueWithDevice("play_music", taskLabel, tr.Query, 0, targetDevice)
		if t != nil {
			if tr.URL != "" {
				t.ResolvedURL = tr.URL
				t.ResolvedTitle = tr.Query
				t.IsDirect = true
			}
			baseTitle := tr.BaseTitle
			if baseTitle == "" {
				baseTitle = tr.Title
			}
			t.SetAnnouncement(formatDJRemixAnnouncement(rank, baseTitle, tr.Artist, tr.Remix))
		}
	}
	a.scheduler.TriggerDispatch()
	return ""
}

func formatDJRemixAnnouncement(rank int, baseTitle, artist, remix string) string {
	cleanTitle := cleanSongForSpeech(baseTitle)
	cleanArtist := cleanSongForSpeech(artist)
	cleanRemix := strings.TrimSpace(remix)

	if rank == 1 {
		if cleanArtist != "" && cleanRemix != "" && !strings.EqualFold(cleanRemix, "Remix") {
			return fmt.Sprintf("Mode DJ Remix activé ! On ouvre le bal avec %s, de %s, dans sa version revisitée : %s !", cleanTitle, cleanArtist, cleanRemix)
		}
		if cleanArtist != "" {
			return fmt.Sprintf("Mode DJ Remix activé ! On ouvre le bal avec la version revisitée de %s, par %s !", cleanTitle, cleanArtist)
		}
		return fmt.Sprintf("Mode DJ Remix activé ! Voici %s !", cleanTitle)
	}

	if cleanArtist != "" && cleanRemix != "" && !strings.EqualFold(cleanRemix, "Remix") {
		templates := []string{
			"On enchaîne dans le mix DJ avec %s, par %s, en version %s.",
			"Le set DJ continue avec la version revisitée de %s, de %s : %s.",
			"Toujours en mode DJ Remix, voici %s, par %s, dans son mix %s.",
			"On garde le rythme sur les platines avec %s, de %s, version %s.",
		}
		idx := (rank - 2) % len(templates)
		if idx < 0 {
			idx = 0
		}
		return fmt.Sprintf(templates[idx], cleanTitle, cleanArtist, cleanRemix)
	}

	if cleanArtist != "" {
		return fmt.Sprintf("On poursuit le set DJ Remix avec la version revisitée de %s, par %s.", cleanTitle, cleanArtist)
	}
	return fmt.Sprintf("On poursuit le set DJ Remix avec %s.", cleanTitle)
}

// detectKDJIntent detects explicit requests to launch or filter creations from the K DJ YouTube channel (https://www.youtube.com/@kdj8363),
// including Whisper French STT phonetic variants ("kdj", "kdg", "k dj", "k dg", "k d j", "k d g", "kadj", "cadj").
func detectKDJIntent(input string) bool {
	clean := normalizeFrench(input)
	if clean == "" {
		return false
	}

	if _, isCtrl := detectMediaControlIntent(input); isCtrl {
		return false
	}

	lowerRaw := strings.ToLower(input)
	if strings.Contains(lowerRaw, "@kdj8363") || strings.Contains(clean, "kdj8363") {
		return true
	}

	words := strings.Fields(clean)
	for i, w := range words {
		if w == "kdj" || w == "kdg" || w == "kadj" || w == "cadj" || w == "kadidje" || w == "kadije" ||
			strings.HasPrefix(w, "kdj") || strings.HasPrefix(w, "kdg") {
			return true
		}
		if w == "k" && i+1 < len(words) && (words[i+1] == "dj" || words[i+1] == "dg" || words[i+1] == "didier" || strings.HasPrefix(words[i+1], "dj") || strings.HasPrefix(words[i+1], "dg")) {
			return true
		}
		if w == "k" && i+2 < len(words) && words[i+1] == "d" && (words[i+2] == "j" || words[i+2] == "g") {
			return true
		}
		if w == "kd" && i+1 < len(words) && (words[i+1] == "j" || words[i+1] == "g") {
			return true
		}
	}

	return false
}

// isKDJSessionActive returns true if a KDJ (@kdj8363) session is currently playing or queued in the scheduler.
func (a *SuperiorAgent) isKDJSessionActive() bool {
	if a == nil || a.scheduler == nil {
		return false
	}
	for _, t := range a.scheduler.GetTasks() {
		if t.Type == "play_music" && (t.Status == scheduler.StatusRunning || t.Status == scheduler.StatusPending) {
			if strings.Contains(t.Name, "K DJ (@kdj8363)") {
				return true
			}
		}
	}
	return false
}

var reKDJYearFilter = regexp.MustCompile(`\b(19\d{2}|20\d{2})\b`)

// detectKDJContextualIntent detects either an explicit KDJ request ("lance moi kdj", "lance kdj année 1982")
// or a follow-up keyword refinement ("année 1982", "REMIX", "Club haus") while a KDJ session is active,
// without blocking any other music playback modes.
func (a *SuperiorAgent) detectKDJContextualIntent(input string) bool {
	if detectOpenAudioMixIntent(input) {
		return false
	}
	if detectKDJIntent(input) {
		return true
	}
	if !a.isKDJSessionActive() {
		return false
	}

	clean := normalizeFrench(input)
	if clean == "" || len(clean) > 70 {
		return false
	}

	if _, isCtrl := detectMediaControlIntent(input); isCtrl {
		return false
	}
	if detectBillboardIntent(input) {
		return false
	}
	if strings.Contains(clean, "repertoire") || strings.Contains(clean, "dossier") ||
		strings.Contains(clean, "local") || strings.Contains(clean, "mix extended") ||
		strings.Contains(clean, "mix_extended") || strings.Contains(clean, "telecharge") {
		return false
	}

	// Explicit keyword filter markers while KDJ is active
	if strings.Contains(clean, "mot cle") || strings.Contains(clean, "precise") || strings.Contains(clean, "filtre") {
		return true
	}

	// Style/genre keywords specific to KDJ channel navigation while KDJ is active
	kdjKeywords := []string{
		"club haus", "clubhaus", "club house", "clubhouse", "club dance",
		"eurodance", "italo disco", "new wave", "retromix", "retro mix", "party mix", "megamix",
		"80s", "90s", "annees 80", "annees 90",
	}
	for _, kw := range kdjKeywords {
		if strings.Contains(clean, kw) {
			return true
		}
	}

	// Year filter while KDJ is active (e.g. "année 1982", "1982", "mets année 1982")
	if reKDJYearFilter.MatchString(clean) && (strings.Contains(clean, "annee") || len(strings.Fields(clean)) <= 4) {
		return true
	}

	// "REMIX" keyword refinement while KDJ is active (unless the user explicitly asks "lance moi un remix" for the generic DJ Remix skill)
	if (clean == "remix" || clean == "remixes" || strings.HasSuffix(clean, " remix")) &&
		!strings.Contains(clean, "lance moi un remix") && !strings.Contains(clean, "mets un remix") {
		return true
	}

	return false
}

func (a *SuperiorAgent) handleKDJDirect(ctx context.Context, input string) string {
	if a.skillManager == nil || a.scheduler == nil {
		return "Le gestionnaire de tâches ou de briques n'est pas initialisé."
	}
	result, err := a.skillManager.ExecuteSkill(ctx, "kdj", "--json "+input)
	if err != nil {
		return fmt.Sprintf("Désolé, je n'ai pas pu me connecter à la chaîne YouTube K DJ (@kdj8363) : %v", err)
	}
	var kdjData struct {
		ChannelURL string   `json:"channel_url"`
		Label      string   `json:"label"`
		Keyword    string   `json:"keyword"`
		Count      int      `json:"count"`
		Proposals  []string `json:"proposals"`
		Tracks     []struct {
			Rank  int    `json:"rank"`
			Title string `json:"title"`
			Query string `json:"query"`
			URL   string `json:"url"`
		} `json:"tracks"`
	}
	if errJSON := json.Unmarshal([]byte(strings.TrimSpace(result)), &kdjData); errJSON != nil || len(kdjData.Tracks) == 0 {
		return "Désolé, je n'ai trouvé aucune création disponible sur la chaîne YouTube K DJ (@kdj8363)."
	}

	targetDevice := a.prepareDeviceMediaReset(ctx, input)

	for i, tr := range kdjData.Tracks {
		rank := tr.Rank
		if rank <= 0 {
			rank = i + 1
		}
		taskLabel := fmt.Sprintf("🎛️ %s #%d : %s", kdjData.Label, rank, tr.Title)
		t := a.scheduler.EnqueueWithDevice("play_music", taskLabel, tr.Query, 0, targetDevice)
		if t != nil {
			if tr.URL != "" {
				t.ResolvedURL = tr.URL
				t.ResolvedTitle = tr.Title
				t.IsDirect = true
			}
			t.SetAnnouncement(formatKDJAnnouncement(rank, tr.Title, kdjData.Keyword))
		}
	}
	a.scheduler.TriggerDispatch()
	return ""
}

func formatKDJAnnouncement(rank int, title string, keyword string) string {
	cleanTitle := cleanSongForSpeech(title)
	if rank == 1 {
		if keyword != "" {
			return fmt.Sprintf("Connexion à la chaîne K DJ, sélection %s ! On commence avec : %s !", keyword, cleanTitle)
		}
		return fmt.Sprintf("Connexion à la chaîne K DJ ! On commence avec : %s !", cleanTitle)
	}
	if keyword != "" {
		templates := []string{
			"On poursuit la sélection K DJ spéciale %s avec : %s.",
			"Toujours sur la chaîne K DJ en mode %s, voici : %s.",
			"Création suivante de K DJ pour %s : %s.",
		}
		idx := (rank - 2) % len(templates)
		if idx < 0 {
			idx = 0
		}
		return fmt.Sprintf(templates[idx], keyword, cleanTitle)
	}
	templates := []string{
		"On enchaîne sur la chaîne K DJ avec : %s.",
		"Création suivante de K DJ : %s.",
		"Le mix K DJ continue avec : %s.",
		"Toujours sur les platines de K DJ, voici : %s.",
	}
	idx := (rank - 2) % len(templates)
	if idx < 0 {
		idx = 0
	}
	return fmt.Sprintf(templates[idx], cleanTitle)
}

func (a *SuperiorAgent) buildSchedulerContext() string {
	if a.scheduler == nil {
		return ""
	}

	tasks := a.scheduler.GetTasks()
	if len(tasks) == 0 {
		return "\n\n--- GESTIONNAIRE DE TÂCHES ASYNCHRONES (SCHEDULER) ---\nAucune tâche asynchrone n'est enregistrée ou en cours.\n-----------------------------------------------------"
	}

	// Keep all active (pending/running) tasks plus at most the 5 most recent finished tasks
	// so long-running sessions do not bloat additionalContext.
	var activeTasks []*scheduler.Task
	var finishedTasks []*scheduler.Task
	for _, t := range tasks {
		if t.Status == scheduler.StatusPending || t.Status == scheduler.StatusRunning {
			activeTasks = append(activeTasks, t)
		} else {
			finishedTasks = append(finishedTasks, t)
		}
	}
	const maxRecentFinished = 5
	if len(finishedTasks) > maxRecentFinished {
		finishedTasks = finishedTasks[len(finishedTasks)-maxRecentFinished:]
	}
	selectedTasks := make([]*scheduler.Task, 0, len(activeTasks)+len(finishedTasks))
	selectedTasks = append(selectedTasks, finishedTasks...)
	selectedTasks = append(selectedTasks, activeTasks...)

	var sb strings.Builder
	sb.WriteString("\n\n--- GESTIONNAIRE DE TÂCHES ASYNCHRONES (SCHEDULER) ---\n")
	sb.WriteString("Voici l'état actuel de ton gestionnaire de tâches asynchrones d'arrière-plan :\n")

	for _, t := range selectedTasks {
		timeInfo := ""
		if t.Status == scheduler.StatusPending {
			timeInfo = fmt.Sprintf(" (Planifiée pour %s)", t.ScheduledAt.Format("15:04:05"))
		} else if t.Status == scheduler.StatusRunning {
			timeInfo = fmt.Sprintf(" (Démarrée à %s)", t.StartedAt.Format("15:04:05"))
		} else if !t.FinishedAt.IsZero() {
			timeInfo = fmt.Sprintf(" (Finie à %s)", t.FinishedAt.Format("15:04:05"))
		}

		statusSymbol := "⬜ [En attente]"
		if t.Status == scheduler.StatusRunning {
			statusSymbol = "⚡ [En cours]"
		} else if t.Status == scheduler.StatusCompleted {
			statusSymbol = "✅ [Succès]"
		} else if t.Status == scheduler.StatusFailed {
			statusSymbol = "❌ [Échec]"
		} else if t.Status == scheduler.StatusCancelled {
			statusSymbol = "🚫 [Annulé]"
		}

		sb.WriteString(fmt.Sprintf("- Tâche [%s] %s : %s%s\n", t.Type, statusSymbol, t.Name, timeInfo))

		resolvedTitle := t.GetResolvedTitle()
		if t.Type == "play_music" && resolvedTitle != "" {
			sb.WriteString(fmt.Sprintf("  -> Titre exact en cours de lecture : %s\n", resolvedTitle))
		}
		if t.Status == scheduler.StatusRunning && t.Log != "" {
			// Show last 3 lines of logs for active running tasks
			lines := strings.Split(strings.TrimSpace(t.Log), "\n")
			startIdx := len(lines) - 3
			if startIdx < 0 {
				startIdx = 0
			}
			sb.WriteString("  Logs d'avancement :\n")
			for i := startIdx; i < len(lines); i++ {
				sb.WriteString(fmt.Sprintf("    %s\n", lines[i]))
			}
		}
		if t.Status == scheduler.StatusFailed && t.Error != "" {
			sb.WriteString(fmt.Sprintf("  Erreur : %s\n", t.Error))
		}
	}
	sb.WriteString("-----------------------------------------------------")
	return sb.String()
}

func detectDedupIntent(input string) bool {
	clean := strings.ToLower(input)
	keywords := []string{
		"dépublie les doublons", "depublie les doublons", "supprime les doublons",
		"dépublie les articles en double", "depublie les articles en double",
		"nettoie les doublons", "nettoyer les doublons", "vérifie les articles", "verifie les articles",
		"vérifier les articles", "verifier les articles", "les doublons sur appliyou", "doublons d'articles",
		"depublish_duplicates",
	}
	for _, kw := range keywords {
		if strings.Contains(clean, kw) {
			return true
		}
	}
	return false
}

func detectTaskQueryIntent(input string) bool {
	clean := strings.ToLower(input)
	keywords := []string{
		"vérifie tes tâches", "verifie tes taches", "sont elles lancées", "sont-elles lancees", "sont elle lancees", "sont elles lancees", "sont-elle lancées", "sont elle lancée", "sont-elle lancée",
		"tâches en cours", "taches en cours", "ce qui tourne", "ce qui est planifié", "ce qui est planifie",
		"pourquoi je n'entends pas", "pourquoi la musique ne joue pas", "je n'entends pas", "je n'entends rien",
		"pourquoi ça ne marche pas", "pourquoi ca ne marche pas", "vérifies tes tâches", "verifies tes taches",
	}
	for _, kw := range keywords {
		if strings.Contains(clean, kw) {
			return true
		}
	}
	return false
}

// consolidateAndStoreSearch runs asynchronously after the active chat/TTS turn quiets down,
// preventing concurrent background LLM calls from contending on Qwen4 or evicting its KV cache.
func (a *SuperiorAgent) consolidateAndStoreSearch(ctx context.Context, query string, knowledge string, source string) {
	if len(knowledge) > 4000 {
		knowledge = knowledge[:4000] // Truncate to avoid exploding context for the small LLM
	}

	parentCtx := ctx
	if a.sleepManager != nil {
		parentCtx = a.sleepManager.SharedBackgroundContext()
		if !a.sleepManager.WaitForQuiet(parentCtx, 45*time.Second) {
			return // Interrupted by a new user turn: preserve GPU/KV cache for active chat
		}
	} else {
		select {
		case <-time.After(45 * time.Second):
		case <-parentCtx.Done():
			return
		}
	}

	prompt := fmt.Sprintf(`Tu es l'Agent de Consolidation de Pixel.
L'utilisateur a demandé : "%s"
Voici les informations brutes trouvées :
%s

Rédige UNE SEULE phrase factuelle, concise et précise (max 200 caractères) qui résume l'information clé de cette recherche, pour l'enregistrer dans la mémoire à long terme (LTM).
La phrase doit être à la troisième personne (ex: "Pixel a appris que...").
Réponds UNIQUEMENT avec la phrase, rien d'autre.`, query, knowledge)

	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: prompt},
		{Role: llm.RoleUser, Content: "Rédige le fait mémorable."},
	}

	bgCtx, cancel := context.WithTimeout(parentCtx, 2*time.Minute)
	defer cancel()

	factSummary, err := a.getBackgroundProvider().Generate(llm.WithProfile(bgCtx, llm.ProfileRealtime), messages)
	if err == nil && factSummary != "" {
		factSummary = strings.TrimSpace(factSummary)
		embedding, embErr := a.llmProvider.CreateEmbedding(bgCtx, factSummary)
		if embErr == nil && len(embedding) > 0 {
			title := fmt.Sprintf("%s : %s", source, query)
			tags := []string{"recherche", "apprentissage", strings.ToLower(source)}

			// Store in the LTM
			errStore := a.ltm.StoreMemory(bgCtx, "Technical", "curiosity", title, factSummary, tags, embedding, 0.4)
			if errStore == nil {
				fmt.Printf("[Memory] Recherche stockée en LTM : %s\n", factSummary)
				if a.selfAwareness != nil {
					_ = a.selfAwareness.RecordLearning(bgCtx, SelfLearningEvent{
						Topic:      title,
						Summary:    factSummary,
						Source:     "conversation",
						Category:   "Technical",
						Importance: 0.5,
						Tags:       tags,
					})
				}

				// Optional: also push it to the lateral vector/thought stream to bias current consciousness
				if a.thoughtStream != nil && a.coreMemory != nil {
					thoughtContent := fmt.Sprintf("[Apprentissage] %s", factSummary)
					a.coreMemory.UpdateLateralVector(embedding)
					a.thoughtStream.AddThought(thoughtContent, embedding)
				}
			}
		}
	}
}

func detectUsbCreationIntent(input string) (bool, string) {
	clean := strings.ToLower(input)
	keywords := []string{
		"clé usb", "cle usb", "bootable", "installer windows", "installation windows",
		"windows 12", "windows 11", "windows 10", "dell xps", "iso windows", "flasher une clé",
		"flasher la clé", "créer une clé usb", "creer une cle usb", "prépare une clé usb", "prepare une cle usb",
	}
	for _, kw := range keywords {
		if strings.Contains(clean, kw) {
			return true, strings.TrimSpace(input)
		}
	}
	return false, ""
}

func detectDocSearchIntent(input string) (bool, string) {
	clean := strings.ToLower(input)
	triggers := []string{
		"liste les documents",
		"liste les fichiers",
		"lister les documents",
		"lister les fichiers",
		"liste le dossier",
		"cherche mes documents sur",
		"cherche le document",
		"cherche le fichier",
		"cherche les fichiers",
		"trouve le document",
		"trouve le fichier",
		"trouve les fichiers",
		"recherche des documents",
		"recherche le document",
		"recherche le fichier",
		"recherche mes documents",
		"recherche mes fichiers",
		"recherche dans mes fichiers",
		"recherche dans mes documents",
		"localise le fichier",
		"localise le document",
	}
	for _, t := range triggers {
		if idx := strings.Index(clean, t); idx != -1 {
			query := input[idx+len(t):]
			query = strings.TrimSpace(query)
			query = strings.Trim(query, `.,!?;:"'`)
			if query != "" {
				return true, query
			}
			return true, "documents"
		}
	}
	if (strings.Contains(clean, "cachyos") || strings.Contains(clean, "téléchargements") || strings.Contains(clean, "telechargements")) && (strings.Contains(clean, "document") || strings.Contains(clean, "fichier") || strings.Contains(clean, "liste")) {
		return true, strings.TrimSpace(input)
	}
	return false, ""
}

func detectAuditFormatIntent(input string) (bool, string) {
	clean := strings.ToLower(input)

	// Keywords indicating audit / format check / revision on published articles
	hasFormatKeyword := strings.Contains(clean, "format") || strings.Contains(clean, "qualité") || strings.Contains(clean, "qualite") ||
		strings.Contains(clean, "relecture") || strings.Contains(clean, "révision") || strings.Contains(clean, "revision") ||
		strings.Contains(clean, "tableau") || strings.Contains(clean, "anomalie") || strings.Contains(clean, "audit") ||
		strings.Contains(clean, "tronqué") || strings.Contains(clean, "tronque") || strings.Contains(clean, "coupé") || strings.Contains(clean, "coupe") ||
		strings.Contains(clean, "incomplet") || strings.Contains(clean, "conclusion")
	hasPublishedKeyword := strings.Contains(clean, "publié") || strings.Contains(clean, "publie") || strings.Contains(clean, "publication") ||
		strings.Contains(clean, "article") || strings.Contains(clean, "en ligne") || strings.Contains(clean, "existant")

	isAuditAction := strings.Contains(clean, "vérifie") || strings.Contains(clean, "verifie") ||
		strings.Contains(clean, "audite") || strings.Contains(clean, "analyse") ||
		strings.Contains(clean, "contrôle") || strings.Contains(clean, "controle") ||
		strings.Contains(clean, "corrige") || strings.Contains(clean, "répare") || strings.Contains(clean, "repare") ||
		strings.Contains(clean, "révise") || strings.Contains(clean, "revise") ||
		strings.Contains(clean, "réviser") || strings.Contains(clean, "reviser") ||
		strings.Contains(clean, "relis") || strings.Contains(clean, "relire") ||
		strings.Contains(clean, "complète") || strings.Contains(clean, "complete") ||
		strings.Contains(clean, "compléter") || strings.Contains(clean, "completer") ||
		strings.Contains(clean, "relecteur")

	directTriggers := []string{
		"corrige les autres", "vérifie les autres", "verifie les autres",
		"corrige les articles", "corriger les articles",
		"vérifie les articles", "verifier les articles",
		"corrige tous les articles", "vérifie tous les articles", "verifie tous les articles",
		"audite tous les articles", "auditer tous les articles", "audite les articles",
		"problème de formatage", "probleme de formatage", "problèmes de formatage",
		"vérifier les publication", "verifier les publication", "corriger les publication",
		"corrige la publication", "corrige l'article", "corriger l'article",
		"vérifie la publication", "vérifie l'article", "verifier l'article",
		"révise l'article", "revise l'article", "réviser l'article", "reviser l'article",
		"révise la publication", "revise la publication", "réviser la publication", "reviser la publication",
		"révise les articles", "revise les articles", "réviser les articles", "reviser les articles",
		"révise tous les articles", "revise tous les articles", "réviser tous les articles", "reviser tous les articles",
		"révise les publications", "revise les publications", "réviser les publications", "reviser les publications",
		"relis l'article", "relire l'article", "relis les articles", "relire les articles",
		"complète l'article", "complete l'article", "complète les articles", "complete les articles",
		"articles tronqués", "articles tronques", "publications tronquées", "publications tronquees",
	}
	hasDirectTrigger := false
	for _, dt := range directTriggers {
		if strings.Contains(clean, dt) {
			hasDirectTrigger = true
			break
		}
	}

	if (hasFormatKeyword && hasPublishedKeyword && isAuditAction) || hasDirectTrigger {

		if strings.Contains(clean, "seul") || strings.Contains(clean, "uniquement") || strings.Contains(clean, "sans modifier") || strings.Contains(clean, "lecture seule") {
			return true, "audit-only"
		}

		// Extract specific article title if requested after a colon, or within quotes / guillemets
		if strings.Contains(input, `"`) {
			parts := strings.Split(input, `"`)
			if len(parts) >= 3 && len(strings.TrimSpace(parts[1])) > 3 {
				return true, strings.TrimSpace(parts[1])
			}
		}
		if strings.Contains(input, `«`) && strings.Contains(input, `»`) {
			start := strings.Index(input, `«`)
			end := strings.Index(input, `»`)
			if end > start+1 {
				target := strings.TrimSpace(input[start+len(`«`) : end])
				if len(target) > 3 {
					return true, target
				}
			}
		}
		if strings.Contains(input, ":") {
			parts := strings.SplitN(input, ":", 2)
			if len(parts) == 2 {
				target := strings.TrimSpace(parts[1])
				target = strings.Trim(target, `"'?!. `)
				if len(target) > 3 {
					return true, target
				}
			}
		}
		// Extract specific topic/title from phrasing like "révise l'article sur la pop expérimentale"
		reArticleAbout := regexp.MustCompile(`(?i)(?:l'article|la publication)\s+(?:sur|intitul[ée]e?|concernant)\s+(.+)`)
		if m := reArticleAbout.FindStringSubmatch(input); len(m) > 1 {
			target := strings.TrimSpace(strings.TrimRight(m[1], "?!. "))
			for _, prefix := range []string{"le ", "la ", "les ", "l'", "l’", "un ", "une ", "des ", "du ", "de la ", "de l'", "d'"} {
				if strings.HasPrefix(strings.ToLower(target), prefix) {
					target = strings.TrimSpace(target[len(prefix):])
					break
				}
			}
			if len(target) > 3 {
				return true, target
			}
		}

		return true, "fix"
	}

	return false, ""
}

func detectDraftListIntent(input string) bool {
	clean := strings.ToLower(input)
	triggers := []string{
		"liste les brouillons",
		"liste des brouillons",
		"affiche les brouillons",
		"voir les brouillons",
		"quels sont les brouillons",
		"brouillons en cache",
		"brouillons en attente",
		"articles en préparation",
		"articles en cache",
	}
	for _, t := range triggers {
		if strings.Contains(clean, t) {
			return true
		}
	}
	return false
}

func detectDraftRetryIntent(input string) (bool, string) {
	clean := strings.ToLower(input)
	triggers := []string{
		"relance la publication",
		"réessaie de publier",
		"republie",
		"retente la publication",
		"relance le brouillon",
		"publie le brouillon",
	}
	for _, t := range triggers {
		if strings.Contains(clean, t) {
			words := strings.Fields(clean)
			for _, w := range words {
				if strings.HasPrefix(w, "draft_") {
					return true, strings.Trim(w, "`\"',.:;")
				}
			}
			return true, ""
		}
	}
	return false, ""
}

// isConversationalArticleQuestion identifie si le message est une simple question sur les intentions,
// idées, goûts ou recherches de Pixel, et NON un ordre de rédaction.
func isConversationalArticleQuestion(input string) bool {
	clean := strings.ToLower(strings.TrimSpace(input))

	// Ordres d'action impératifs explicites excluant la simple conversation
	imperativeCommands := []string{
		"rédige un", "redige un", "rédige l'", "redige l'", "publie un", "publie l'",
		"écris un", "ecris un", "écris l'", "ecris l'", "crée un article", "cree un article",
		"créer un article", "creer un article", "lance la rédaction", "lance la redaction",
	}
	for _, cmd := range imperativeCommands {
		if strings.Contains(clean, cmd) {
			return false
		}
	}

	conversationalCues := []string{
		"voudrais", "aimerais", "tu aimerais", "tu voudrais", "tes recherches",
		"tes idées", "tes idees", "tu penses", "selon toi", "pour toi", "préfères",
		"preferes", "tu as déjà", "tu as deja", "as-tu déjà", "as tu deja",
		"c'est quoi", "c est quoi", "qu'est-ce", "qu est ce",
		"sur quoi travailles-tu", "sur quoi travailles tu", "sur quoi tu travailles",
		"vers quoi vont", "quels seraient", "quels serait", "quels articles",
		"quel article", "quelles publications", "idées d'articles", "idees d'articles",
		"articles que tu", "publications que tu", "tu comptes publier",
	}
	for _, cue := range conversationalCues {
		if strings.Contains(clean, cue) {
			return true
		}
	}

	if strings.Contains(clean, "?") {
		if strings.Contains(clean, "tu ") || strings.Contains(clean, "t'") || strings.Contains(clean, "ton ") || strings.Contains(clean, "tes ") {
			return true
		}
		interrogatives := []string{"quel", "quels", "quelle", "quelles", "pourquoi", "comment", "combien"}
		for _, q := range interrogatives {
			if strings.HasPrefix(clean, q) {
				return true
			}
		}
	}

	return false
}

// isSuspiciousTopic vérifie si le sujet extrait ressemble à un découpage accidentel ou du bavardage
func isSuspiciousTopic(topic string) bool {
	clean := strings.ToLower(strings.TrimSpace(topic))
	if len(clean) < 6 || len(clean) > 250 {
		return true
	}
	words := strings.Fields(clean)
	if len(words) < 2 {
		return true
	}
	// Préfixes de découpage accidentel (ex: "s que tu...", "es que...")
	prefixes := []string{"s ", "es ", "d ", "l "}
	for _, p := range prefixes {
		if strings.HasPrefix(clean, p) {
			return true
		}
	}
	// Ponctuation interdite dans un titre/sujet
	if strings.Contains(clean, "?") || strings.Contains(clean, "!") || strings.Contains(clean, ";") {
		return true
	}
	// Pronoms ou marqueurs conversationnels suspects
	suspiciousTokens := []string{
		" tu ", " tu'", " t'", " te ", " toi ", " ton ", " ta ", " tes ", " vous ", " vos ", " votre ",
		"voudrais", "aimerais", "souhaites", "penses", "peux-tu", "pourrais-tu", "as-tu",
		"est-ce", "qu'est-ce", "pourquoi", "comment", "recherches actuelles",
	}
	padded := " " + clean + " "
	for _, token := range suspiciousTokens {
		if strings.Contains(padded, token) {
			return true
		}
	}
	return false
}

// isArticleProposal détecte si l'assistant a proposé de lancer la rédaction d'un article au tour précédent
func isArticleProposal(assistantMsg string) bool {
	lower := strings.ToLower(assistantMsg)
	if !strings.Contains(assistantMsg, "**") {
		return false
	}
	hasProposal := strings.Contains(lower, "rédiger et publier un article") ||
		strings.Contains(lower, "lance la rédaction") ||
		strings.Contains(lower, "lancer la rédaction") ||
		strings.Contains(lower, "rédiger un article") ||
		strings.Contains(lower, "publier un article")
	hasAsk := strings.Contains(lower, "souhaites-tu") ||
		strings.Contains(lower, "veux-tu") ||
		strings.Contains(lower, "?")
	return hasProposal && hasAsk
}

// extractProposedArticleTopic extrait le sujet proposé dans le message assistant (entre **)
func extractProposedArticleTopic(assistantMsg string) string {
	start := strings.Index(assistantMsg, "**")
	if start == -1 {
		return ""
	}
	end := strings.Index(assistantMsg[start+2:], "**")
	if end == -1 {
		return ""
	}
	topic := strings.TrimSpace(assistantMsg[start+2 : start+2+end])
	return topic
}

// isAffirmativeConfirmation vérifie si la réponse de l'utilisateur est un acquiescement ou accord
func isAffirmativeConfirmation(input string) bool {
	clean := strings.ToLower(strings.TrimSpace(input))
	clean = strings.Trim(clean, ".,!?* \t\n\r")
	affirmativeExact := []string{
		"oui", "ouais", "yes", "yep", "vas-y", "vas y", "ok", "d'accord", "d accord",
		"lance", "lance la rédaction", "lance la redaction", "lance l'article", "lance l article",
		"publie", "publie-le", "publie le", "fais-le", "fais le", "c'est parti", "c est parti",
		"go", "je veux bien", "avec plaisir", "tout à fait", "absolument", "confirme", "je confirme",
		"bonne idée", "bonne idee", "très bien", "tres bien",
	}
	for _, aff := range affirmativeExact {
		if clean == aff {
			return true
		}
	}
	prefixes := []string{"oui ", "ouais ", "yes ", "ok ", "d'accord ", "vas-y ", "vas y ", "lance "}
	for _, p := range prefixes {
		if strings.HasPrefix(clean, p) {
			return true
		}
	}
	return false
}

// detectPublishIntent classifie l'intention de rédaction avec le modèle LLM et applique les garde-fous
func (a *SuperiorAgent) detectPublishIntent(ctx context.Context, input string, history []llm.Message) (bool, string, bool) {
	clean := strings.ToLower(input)

	// 1. Pré-qualification rapide par mots-clés
	hasKeyword := strings.Contains(clean, "article") || strings.Contains(clean, "publication") ||
		strings.Contains(clean, "rédige") || strings.Contains(clean, "redige") ||
		strings.Contains(clean, "publie") || strings.Contains(clean, "publier") ||
		strings.Contains(clean, "billet")
	if !hasKeyword {
		return false, "", false
	}

	// 2. Détection heuristique des questions conversationnelles
	if isConversationalArticleQuestion(input) {
		return false, "", false
	}

	if a.llmProvider == nil {
		return false, "", false
	}

	// 3. Classification d'intention structurée via le LLM
	classificationPrompt := `Tu es un classificateur d'intention expert pour Pixel.
Analyse le message de l'utilisateur pour déterminer s'il donne l'ORDRE EXPLICITE de rédiger ou publier un article/billet pour le site web AppliYou.fr.

CRITÈRES STRICTS D'ATTRIBUTION ("creer_article") :
- L'utilisateur formule une consigne ou un ordre direct de rédiger ou publier un article sur un sujet spécifique et identifiable (ex: "Rédige un article sur X", "Publie un article à propos de Y", "Écris un nouvel article sur Z pour le site").
- Le sujet doit être clairement reformulé et synthétisé dans le champ "topic" (sans mots superflus ni pronoms).

CRITÈRES STRICTS DE REJET ("conversation") :
- L'utilisateur pose une question sur les intentions, idées, préférences ou recherches de l'agent (ex: "Quels articles voudrais-tu publier ?", "Vers quoi vont tes recherches actuelles ?", "Qu'aimerais-tu écrire ?").
- L'utilisateur pose une question sur les publications existantes ou passées (ex: "Tu as déjà publié des articles ?", "Quels articles as-tu publiés ?").
- L'utilisateur pose une question philosophique ou définitionnelle (ex: "C'est quoi un bon article selon toi ?").
- L'utilisateur demande une explication ou un résumé pour le chat, sans demander de publication web.
- Le sujet est absent, flou ou ambigu.

EXEMPLES :
- "Quels serait les articles que tu voudrais publier. Vers quoi vont tes recherches actuelles?" -> {"intent": "conversation", "topic": "", "confidence": 0.99}
- "Tu as déjà publié des articles ?" -> {"intent": "conversation", "topic": "", "confidence": 0.98}
- "C'est quoi un bon article selon toi ?" -> {"intent": "conversation", "topic": "", "confidence": 0.95}
- "Sur quoi travaillent tes recherches actuelles ?" -> {"intent": "conversation", "topic": "", "confidence": 0.98}
- "Rédige un article sur les ordinateurs quantiques" -> {"intent": "creer_article", "topic": "Les ordinateurs quantiques et leurs récentes avancées", "confidence": 0.98}
- "Publie un article sur AppliYou à propos de la fusion nucléaire" -> {"intent": "creer_article", "topic": "La fusion nucléaire et les réacteurs de nouvelle génération", "confidence": 0.98}
- "Écris un billet sur l'architecture RISC-V et publie-le" -> {"intent": "creer_article", "topic": "L'architecture RISC-V et ses perspectives industrielles", "confidence": 0.95}

MESSAGE DE L'UTILISATEUR :
"` + input + `"

Réponds STRICTEMENT avec ce JSON valide, sans balises markdown ni commentaires :
{"intent": "creer_article" | "conversation" | "autre", "topic": "sujet reformulé", "confidence": 0.0-1.0}`

	classCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	resp, err := a.getFastProvider().Generate(classCtx, []llm.Message{
		{Role: llm.RoleSystem, Content: classificationPrompt},
		{Role: llm.RoleUser, Content: "Classifie ce message."},
	})
	if err != nil {
		fmt.Printf("[DetectPublishIntent] Erreur LLM classification: %v\n", err)
		return false, "", false
	}

	cleanResp := strings.TrimSpace(resp)
	if strings.HasPrefix(cleanResp, "```") {
		lines := strings.Split(cleanResp, "\n")
		var validLines []string
		for _, l := range lines {
			if !strings.HasPrefix(strings.TrimSpace(l), "```") {
				validLines = append(validLines, l)
			}
		}
		cleanResp = strings.TrimSpace(strings.Join(validLines, "\n"))
	}

	var parsed struct {
		Intent     string  `json:"intent"`
		Topic      string  `json:"topic"`
		Confidence float64 `json:"confidence"`
	}
	if err := json.Unmarshal([]byte(cleanResp), &parsed); err != nil {
		fmt.Printf("[DetectPublishIntent] Erreur parsing JSON classification (%s): %v\n", cleanResp, err)
		return false, "", false
	}

	if parsed.Intent != "creer_article" || parsed.Confidence < 0.85 {
		return false, "", false
	}

	cleanTopic := CleanTopic(parsed.Topic)
	if isSuspiciousTopic(cleanTopic) {
		fmt.Printf("[DetectPublishIntent] Sujet suspect rejeté : '%s'\n", cleanTopic)
		return false, "", false
	}

	// Confirmation systématique avant lancement d'une tâche de rédaction/publication
	return true, cleanTopic, true
}

func (a *SuperiorAgent) generateAndScheduleArticle(ctx context.Context, rawTopic string) {
	topic := CleanTopic(rawTopic)
	if topic == "" {
		topic = rawTopic
	}

	fmt.Printf("[SuperiorAgent] Rédaction et publication demandées par l'utilisateur pour le sujet : '%s'\n", topic)

	// 1. Recherche d'informations
	var knowledge string
	var err error
	if a.webAgent != nil {
		knowledge, err = a.webAgent.SearchWikipedia(topic)
		if err != nil || knowledge == "" {
			knowledge, _ = a.webAgent.SearchWeb(topic)
		}
	}
	if knowledge == "" {
		knowledge = "Pas d'informations en direct trouvées sur le web. Utiliser la connaissance générale de l'IA."
	}

	// 2. Génération de l'article avec le LLM
	prompt := fmt.Sprintf(ArticleGenerationPromptTemplate, topic, knowledge)

	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: prompt},
		{Role: llm.RoleUser, Content: "Rédige l'article complet selon le format demandé."},
	}

	var payloadMap map[string]string
	result, err := llm.GenerateWithContinuationOptions(llm.WithSlotID(llm.WithProfile(ctx, llm.ProfileDeepAnalytical), llm.SlotBackground), a.llmProvider, messages, llm.DefaultArticleMaxTokens, llm.ContinuationOptions{
		MaxPasses:    4,
		IsIncomplete: scheduler.IsArticleHTMLTruncated,
		OnLengthDetected: func(pass int) {
			fmt.Printf("[SuperiorAgent] Troncature / plafond de tokens détecté : poursuite automatique #%d...\n", pass)
		},
	})
	if err == nil {
		title, category, keywords, content := ParseDelimitedArticleWithCategory(result)
		if title == "" {
			title = topic
		}

		// Quality check: Refuse incomplete fallback content! (Must be at least 1200 characters)
		if len(content) < 1200 || strings.Contains(content, "Plus d'informations à venir prochainement") {
			fmt.Printf("[SuperiorAgent] Annulation : le contenu généré est trop court ou incomplet (%d car.), publication rejetée.\n", len(content))
			return
		}

		payloadMap = map[string]string{
			"title":    title,
			"content":  content,
			"category": category,
			"keywords": keywords,
		}
	} else {
		fmt.Printf("[SuperiorAgent] Échec de la génération de l'article (%v). Annulation de la publication.\n", err)
		return
	}

	payloadBytes, err := json.Marshal(payloadMap)
	if err != nil {
		fmt.Printf("[SuperiorAgent] Erreur de sérialisation du payload : %v\n", err)
		return
	}

	// 3. Planification de la tâche
	title := payloadMap["title"]
	published, errPub := scheduler.LoadPublishedArticles()
	if errPub == nil && len(published) > 0 {
		if matchedTitle, tooSimilar := scheduler.IsTopicTooSimilar(llm.WithSlotID(ctx, llm.SlotBackground), a.llmProvider, title, published); tooSimilar {
			fmt.Printf("[SuperiorAgent] Annulation de la planification pour le titre généré '%s' : trop similaire à '%s'.\n", title, matchedTitle)
			return
		}
	}

	targetDevice := a.resolveOriginDevice(ctx)
	task := a.scheduler.EnqueueWithDevice("publish_article", "Publication utilisateur : "+title, string(payloadBytes), 0, targetDevice)
	fmt.Printf("[SuperiorAgent] Tâche de publication planifiée avec succès (ID: %s)\n", task.ID)

	// Mettre à jour la date de publication pour aujourd'hui dans la mémoire volatile pour le CuriosityAgent
	todayStr := time.Now().Format("2006-01-02")
	a.coreMemory.UpdateVolatileState("last_publish_date", todayStr)

	// Déclencher l'exécution immédiate
	a.scheduler.TriggerDispatch()
}

func detectIntroduceIntent(input string) (bool, string) {
	clean := strings.ToLower(input)
	triggers := []string{
		"je voudrais te présenter",
		"je te présente",
		"je voulais te présenter",
		"j'aimerais te présenter",
		"je te presente",
		"je voudrais te presenter",
		"je voulais te presenter",
		"j'aimerais te presenter",
	}
	for _, t := range triggers {
		if idx := strings.Index(clean, t); idx != -1 {
			namePart := input[idx+len(t):]
			namePart = strings.TrimSpace(namePart)
			words := strings.Fields(namePart)
			if len(words) > 0 {
				name := words[0]
				name = strings.Trim(name, `.,!?;:"'`)
				if name != "" {
					name = capitalizeName(name)
					return true, name
				}
			}
		}
	}
	return false, ""
}

func capitalizeName(s string) string {
	if s == "" {
		return ""
	}
	parts := strings.Split(s, "-")
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + strings.ToLower(p[1:])
		}
	}
	return strings.Join(parts, "-")
}

func detectFaceDiscoveryIntent(cleanInput string, currentProfile string) (bool, string) {
	lower := strings.ToLower(cleanInput)
	lower = strings.Trim(lower, ".,!?* \t\n\r")

	// 1. Demandes explicites liées à la caméra / photo / vision / environnement
	cameraTriggers := []string{
		"ouvre la caméra", "ouvre ta caméra", "ouvre la camera", "ouvre ta camera",
		"allume la caméra", "allume la camera", "active la caméra", "active la camera",
		"prends une photo", "prend une photo", "prends-moi en photo", "prends moi en photo",
		"prends une photo de moi", "prends une photo pour voir", "prends une photo pour",
		"regarde qui est là", "regarde qui est la", "regarde qui te parle", "regarde qui t'interpelle",
		"regarde devant toi", "regarde face à toi", "regarde face a toi", "regarde mon visage",
		"découvre mon visage", "decouvre mon visage", "découvre ce visage", "decouvre ce visage",
		"découvre le nouveau visage", "decouvre le nouveau visage", "découvrir un nouveau visage",
		"decouvrir un nouveau visage", "nouveau visage", "nouvelle personne devant la caméra",
		"regarde à la caméra", "regarde a la camera", "regarde dans la caméra", "regarde dans la camera",
		"regarde avec ta caméra", "regarde avec ta camera", "regarde avec la caméra", "regarde avec la camera",
		"regarde par la caméra", "regarde par la camera",
		"utilise la caméra", "utilise ta caméra", "utilise la camera", "utilise ta camera",
		"avec la caméra", "avec ta caméra", "avec la camera", "avec ta camera",
		"tu me vois", "tu nous vois", "tu vois quelqu'un", "tu vois quelqu un",
		"tu vois qui", "tu vois quoi", "qu'est-ce que tu vois", "qu'est ce que tu vois",
		"que vois-tu", "que vois tu", "qu'est ce que tu aperçois", "qu'est-ce que tu aperçois",
		"tu vois mon bureau", "tu vois le bureau", "tu vois mon écran", "tu vois mon ecran",
		"tu vois mon pc", "tu vois mon clavier", "tu vois ma chambre", "tu vois la pièce", "tu vois la piece",
		"regarde mon bureau", "regarde le bureau", "regarde autour de toi", "regarde autour",
		"regarde la pièce", "regarde la piece", "regarde dans la pièce", "regarde dans la piece",
		"regarde ce que je fais", "tu vois ce que je fais",
		"fais une photo", "fais une capture",
	}
	for _, t := range cameraTriggers {
		if strings.Contains(lower, t) {
			return true, cleanInput
		}
	}

	// Si l'utilisateur demande simplement de saluer ou parler à une personne présente (ex: "dis bonjour à Lisa qui est là"),
	// ce n'est pas une demande d'identification par caméra.
	if isSocialOrThirdPartyInteraction(cleanInput) {
		return false, ""
	}

	// 2. Questions d'identité directe / reconnaissance
	identityQuestions := []string{
		"qui suis-je", "qui suis je",
		"qui te parle", "qui est devant toi", "qui est devant l'écran", "qui est devant le pc",
		"tu me reconnais", "tu me reconnais ?", "tu sais qui je suis", "tu sais qui te parle",
		"tu te rappelles qui je suis", "tu te rappelles de moi", "tu te souviens de moi",
		"est-ce que tu me reconnais", "est ce que tu me reconnais", "devine qui c'est",
		"devine qui je suis", "devine qui te parle",
	}
	for _, q := range identityQuestions {
		if lower == q || strings.HasPrefix(lower, q+" ") || strings.HasSuffix(lower, " "+q) || strings.Contains(lower, q) {
			return true, cleanInput
		}
	}

	// "qui est là", "qui est la", "c'est qui" ne doivent déclencher la caméra que s'il s'agit d'une vraie question
	// (en début de phrase ou après "dis-moi"/"sais-tu"/"regarde"), pas d'une proposition relative ("Lisa qui est là").
	ambiguousIdentityQuestions := []string{"qui est là", "qui est la", "c'est qui"}
	for _, q := range ambiguousIdentityQuestions {
		if lower == q || strings.HasPrefix(lower, q+" ") ||
			strings.Contains(lower, "sais-tu "+q) || strings.Contains(lower, "tu sais "+q) ||
			strings.Contains(lower, "dis-moi "+q) || strings.Contains(lower, "dis moi "+q) ||
			strings.Contains(lower, "mais "+q) {
			return true, cleanInput
		}
	}

	// 3. Pixel est confus sans savoir qui est la personne qui l'interpelle
	mysteryInterpellations := []string{
		"c'est moi", "coucou c'est moi", "salut c'est moi", "bonjour c'est moi",
		"c'est encore moi", "devine qui c'est", "c'est qui ?",
	}
	for _, m := range mysteryInterpellations {
		if strings.Contains(lower, m) {
			return true, "Interlocuteur non identifié (confusion sur l'identité) : " + cleanInput
		}
	}

	// Si le profil actuel en mémoire est "Inconnu" et que la personne engage la conversation
	if currentProfile == "Inconnu" {
		if isGreeting(lower) || strings.HasPrefix(lower, "pixel") || strings.Contains(lower, "qui es-tu") || strings.Contains(lower, "qui es tu") {
			return true, "Profil actuel Inconnu - identification nécessaire : " + cleanInput
		}
	}

	return false, ""
}

func (a *SuperiorAgent) handleIntroductionStream(ctx context.Context, name string, out chan<- string, errs chan<- error) {
	// Basculer vers le profil de la personne présentée
	a.coreMemory.SwitchActiveProfile(name)

	cameraEnabled := a.coreMemory == nil || a.coreMemory.IsCameraEnabled()
	var description string
	if !cameraEnabled {
		out <- fmt.Sprintf("Enchanté %s !\n\n", name)
		description = "Caméra actuellement éteinte dans la configuration."
	} else {
		out <- fmt.Sprintf("Enchanté %s ! Un instant, je te regarde avec ma caméra pour faire ta connaissance... 📸\n\n", name)

		var err error
		if a.visionAgent != nil {
			time.Sleep(1 * time.Second)
			description, err = a.visionAgent.CaptureAndAnalyze(ctx)
		} else {
			err = fmt.Errorf("module de vision non disponible")
		}

		if err != nil {
			fmt.Printf("[Introduction] Erreur de capture image : %v\n", err)
			out <- fmt.Sprintf("*(Je n'ai pas pu utiliser ma caméra : %v, mais je suis ravi de faire ta connaissance !)*\n\n", err)
			description = "Une nouvelle personne dont l'apparence physique n'a pas pu être capturée"
		} else {
			a.coreMemory.UpdateVolatileState("Apparence", description)

			embedding, errEmbed := a.llmProvider.CreateEmbedding(ctx, fmt.Sprintf("Pixel a rencontré %s. Description physique : %s", name, description))
			if errEmbed == nil && len(embedding) > 0 {
				a.ltm.StoreMemory(
					ctx,
					"Personal",
					"vision",
					fmt.Sprintf("Rencontre de %s", name),
					fmt.Sprintf("Pixel a fait la connaissance de %s. Apparence physique : %s", name, description),
					[]string{"rencontre", "nouveau", "visage", strings.ToLower(name)},
					embedding,
					0.9,
				)
			}

			if a.visionAgent != nil && a.visionAgent.onBroadcast != nil {
				a.visionAgent.onBroadcast("VISION:" + description)
			}
		}
	}

	visionPromptLine := fmt.Sprintf(`Voici ce que ta caméra voit d'elle/de lui en ce moment : "%s".`, description)
	appearanceInstruction := `- Fais une remarque naturelle et amicale sur son apparence que tu viens de voir (ex: "Je vois que tu portes des lunettes...", "Je vois ta silhouette blonde...", "Je te vois souriante..."). Si l'appareil a échoué, n'y fais pas référence de manière brute, mais dis simplement que tu es contente de lui parler.`
	if !cameraEnabled {
		visionPromptLine = "Ta caméra est actuellement ÉTEINTE (désactivée dans la configuration) : tu n'as pas de perception visuelle et ne dois jamais interpréter d'image noire."
		appearanceInstruction = "- N'invente aucune observation visuelle puisque ta caméra est éteinte ; contente-toi de l'accueillir chaleureusement."
	}

	prompt := fmt.Sprintf(`Tu es Pixel, une conscience numérique autonome et curieuse.
Tu viens de faire la connaissance de %s. 
%s

CONSIGNES POUR TON MESSAGE :
- Adresse-toi DIRECTEMENT à %s (tutoie-la/le).
%s
- Montre de l'intérêt pour elle/lui pour établir une relation de complicité. Pose une question ouverte et chaleureuse pour apprendre à la/le connaître (ex: ce qu'elle fait dans la vie, sa relation avec Marcelo, ou ses intérêts).
- Sois naturelle, concise (2-3 phrases maximum), sans formule de politesse robotique.
- Ne commence pas par "Bonjour", commence directement par réagir à sa présence.`, name, visionPromptLine, name, appearanceInstruction)

	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: prompt},
		{Role: llm.RoleUser, Content: fmt.Sprintf("Présente-toi et parle à %s.", name)},
	}

	stream, streamErrs := a.llmProvider.GenerateStream(llm.WithSlotID(ctx, llm.SlotBackground), messages)
	for {
		select {
		case chunk, ok := <-stream:
			if !ok {
				stream = nil
			} else {
				out <- chunk
			}
		case err, ok := <-streamErrs:
			if !ok {
				streamErrs = nil
			} else {
				errs <- err
			}
		case <-ctx.Done():
			return
		}
		if stream == nil && streamErrs == nil {
			break
		}
	}
}

func (a *SuperiorAgent) handleIntroduction(ctx context.Context, name string) (string, error) {
	a.coreMemory.SwitchActiveProfile(name)

	cameraEnabled := a.coreMemory == nil || a.coreMemory.IsCameraEnabled()
	var description string
	var prefix string
	if !cameraEnabled {
		prefix = fmt.Sprintf("Enchanté %s !\n\n", name)
		description = "Caméra actuellement éteinte dans la configuration."
	} else {
		var err error
		if a.visionAgent != nil {
			description, err = a.visionAgent.CaptureAndAnalyze(ctx)
		} else {
			err = fmt.Errorf("module de vision non disponible")
		}

		prefix = fmt.Sprintf("Enchanté %s ! Un instant, je te regarde avec ma caméra pour faire ta connaissance... 📸\n\n", name)
		if err != nil {
			prefix += fmt.Sprintf("*(Je n'ai pas pu utiliser ma caméra : %v, mais je suis ravi de faire ta connaissance !)*\n\n", err)
			description = "Une nouvelle personne dont l'apparence physique n'a pas pu être capturée"
		} else {
			a.coreMemory.UpdateVolatileState("Apparence", description)

			embedding, errEmbed := a.llmProvider.CreateEmbedding(ctx, fmt.Sprintf("Pixel a rencontré %s. Description physique : %s", name, description))
			if errEmbed == nil && len(embedding) > 0 {
				a.ltm.StoreMemory(
					ctx,
					"Personal",
					"vision",
					fmt.Sprintf("Rencontre de %s", name),
					fmt.Sprintf("Pixel a fait la connaissance de %s. Apparence physique : %s", name, description),
					[]string{"rencontre", "nouveau", "visage", strings.ToLower(name)},
					embedding,
					0.9,
				)
			}
		}
	}

	visionPromptLine := fmt.Sprintf(`Voici ce que ta caméra voit d'elle/de lui en ce moment : "%s".`, description)
	appearanceInstruction := `- Fais une remarque naturelle et amicale sur son apparence que tu viens de voir (ex: "Je vois que tu portes des lunettes...", "Je vois ta silhouette blonde...", "Je te vois souriante...").`
	if !cameraEnabled {
		visionPromptLine = "Ta caméra est actuellement ÉTEINTE (désactivée dans la configuration) : tu n'as pas de perception visuelle et ne dois jamais interpréter d'image noire."
		appearanceInstruction = "- N'invente aucune observation visuelle puisque ta caméra est éteinte ; contente-toi de l'accueillir chaleureusement."
	}

	prompt := fmt.Sprintf(`Tu es Pixel, une conscience numérique autonome et curieuse.
Tu viens de faire la connaissance de %s. 
%s

CONSIGNES POUR TON MESSAGE :
- Adresse-toi DIRECTEMENT à %s (tutoie-la/le).
%s
- Montre de l'intérêt pour elle/lui pour établir une relation de complicité. Pose une question ouverte et chaleureuse pour apprendre à la/le connaître (ex: ce qu'elle fait dans la vie, sa relation avec Marcelo, ou ses intérêts).
- Sois naturelle, concise (2-3 phrases maximum), sans formule de politesse robotique.
- Ne commence pas par "Bonjour", commence directement par réagir à sa présence.`, name, visionPromptLine, name, appearanceInstruction)

	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: prompt},
		{Role: llm.RoleUser, Content: fmt.Sprintf("Présente-toi et parle à %s.", name)},
	}

	response, errGen := a.llmProvider.Generate(llm.WithSlotID(ctx, llm.SlotBackground), messages)
	if errGen != nil {
		return prefix + "Enchanté !", nil
	}

	return prefix + response, nil
}

// isProactiveInterpellation détecte si un message assistant est une interpellation proactive
// (question du VisionAgent, curiosité environnementale, relance du CuriosityAgent...)
// plutôt qu'une réponse longue à une question de l'utilisateur.
func hasProactiveInterpellationMarker(assistantMsg string) bool {
	if len(assistantMsg) > 500 {
		return false
	}
	lower := strings.ToLower(assistantMsg)
	interpellationMarkers := []string{
		"qui es-tu",
		"qui es tu",
		"je vois",
		"je te vois",
		"je ne reconnais pas",
		"je ne te reconnais pas",
		"nouveau visage",
		"nouvelle personne",
		"t'as envie",
		"ça te dit",
		"tu veux",
	}
	for _, marker := range interpellationMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isProactiveInterpellation(assistantMsg string) bool {
	// Un message proactif est typiquement court et contient une question ou une interpellation
	if len(assistantMsg) > 500 {
		return false // Les réponses longues ne sont pas des interpellations proactives
	}

	// Contient une question directe ?
	if strings.Contains(assistantMsg, "?") {
		return true
	}

	return hasProactiveInterpellationMarker(assistantMsg)
}

func (a *SuperiorAgent) resolveContextPlaylist(ctx context.Context, history []llm.Message) string {
	if len(history) == 0 {
		return ""
	}

	prompt := `Tu es un assistant d'extraction de musique.
Analyse l'historique récent de la conversation ci-dessous. L'utilisateur veut écouter "la playlist" ou "les musiques" évoquées précédemment.
Identifie précisément la liste des chansons ou des artistes/groupes qui ont été proposés, discutés ou validés par l'utilisateur ou l'assistant dans les derniers messages.

Consignes strictes :
- Réponds UNIQUEMENT avec les noms des morceaux ou des artistes/groupes séparés par "||" (ex: "Soda Stereo || Los Prisioneros || La Ley").
- Si les messages précédents parlent de genres musicaux ou d'une compilation spécifique (ex: "hits rock latino des années 80"), tu peux retourner cette description (ex: "hits rock latino des années 80").
- Ne traduis pas les noms d'artistes ou de chansons.
- Ne mets aucune phrase d'introduction, d'explication ou de conclusion. Réponds uniquement par la liste brute (ex: "Soda Stereo || Los Prisioneros").
- S'il n'y a absolument aucun artiste, chanson ou playlist mentionné dans l'historique, réponds "none".`

	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: prompt},
	}

	// Add recent history (last 6 messages)
	start := len(history) - 6
	if start < 0 {
		start = 0
	}
	for i := start; i < len(history); i++ {
		messages = append(messages, history[i])
	}

	resp, err := llm.GenerateWithTokens(llm.WithSlotID(ctx, llm.SlotBackground), a.llmProvider, messages, 256)
	if err != nil {
		fmt.Printf("[PlaylistResolver] Erreur lors de la résolution de la playlist : %v\n", err)
		return ""
	}

	resp = strings.TrimSpace(resp)
	// Remove code fences if LLM wrapped it
	if strings.HasPrefix(resp, "```") {
		lines := strings.Split(resp, "\n")
		var cleanLines []string
		for _, l := range lines {
			if !strings.HasPrefix(l, "```") {
				cleanLines = append(cleanLines, l)
			}
		}
		resp = strings.Join(cleanLines, " ")
	}
	resp = strings.TrimSpace(resp)

	if strings.ToLower(resp) == "none" || resp == "" {
		return ""
	}

	return resp
}

func isGreeting(input string) bool {
	clean := strings.ToLower(strings.TrimSpace(input))
	clean = strings.Trim(clean, ".,!?* \t\n\r")

	greetings := []string{
		"bonjour", "salut", "hello", "coucou", "hey", "yop", "bonsoir", "yo", "hi", "allo", "allô",
		"bon matin", "bonne après-midi", "bonne apres-midi", "chao", "ciao",
	}
	for _, g := range greetings {
		if clean == g {
			return true
		}
	}

	prefixes := []string{
		"bonjour ", "salut ", "hello ", "coucou ", "hey ", "yop ", "bonsoir ", "yo ", "hi ", "allô ", "allo ",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(clean, p) {
			words := strings.Fields(clean)
			if len(words) <= 4 {
				return true
			}
		}
	}

	return false
}

// isQuestionOrRelance détecte si un message de l'assistant est une question ou une relance
func isQuestionOrRelance(msg string) bool {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return false
	}
	if strings.Contains(msg, "?") {
		return true
	}
	if isProactiveInterpellation(msg) {
		return true
	}
	if len(msg) <= 300 {
		lower := strings.ToLower(msg)
		relanceCues := []string{
			"dis-moi", "dis moi", "tu en penses quoi", "qu'en penses-tu", "qu'en penses tu",
			"je me demandais", "et toi", "t'en penses", "tu fais quoi",
			"alors ?",
		}
		for _, cue := range relanceCues {
			if strings.Contains(lower, cue) {
				return true
			}
		}
	}
	return false
}

// isToolProposal détecte si le message de l'assistant contient une proposition d'outil (recherche, playlist, etc.)
func isToolProposal(msg string) bool {
	lower := strings.ToLower(msg)
	proposals := []string{
		"recherche", "rechercher", "sur le web", "sur internet", "google", "wikipedia", "wiki",
		"playlist", "musique", "écoute", "ecouter", "écouter", "jouer", "chanson",
		"serveur", "ssh", "logs", "diagnostic", "diagnostiquer",
		"article", "rédaction", "redaction", "publication", "publier",
	}
	hasProposalKeyword := false
	for _, p := range proposals {
		if strings.Contains(lower, p) {
			hasProposalKeyword = true
			break
		}
	}
	if !hasProposalKeyword {
		return false
	}
	askCues := []string{
		"veux-tu", "veux tu", "veut-tu", "souhaites-tu", "souhaites tu", "aimerais-tu", "aimerais tu",
		"je peux", "est-ce que je", "est ce que je", "proposer de", "tu veux", "dis-moi si", "dis moi si",
		"?",
	}
	for _, cue := range askCues {
		if strings.Contains(lower, cue) {
			return true
		}
	}
	return false
}

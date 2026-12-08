package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marce555/pixel/internal/djstudio"
	"github.com/marce555/pixel/internal/llm"
	"github.com/marce555/pixel/internal/memory"
	"github.com/marce555/pixel/internal/scheduler"
	"github.com/marce555/pixel/internal/voice"
)

func TestIsSongDuplicate(t *testing.T) {
	tests := []struct {
		candidate string
		existing  string
		expected  bool
	}{
		{
			candidate: "Los Cierra Bares - Desde tu ventana (Official)",
			existing:  "Los Cierra Bares - desde tu ventana (Official)",
			expected:  true,
		},
		{
			candidate: "Los Cierra Bares - Desde tu ventana",
			existing:  "Los Cierra Bares - desde tu ventana (Official Video)",
			expected:  true,
		},
		{
			candidate: "Desde tu ventana",
			existing:  "Los Cierra Bares - Desde tu ventana",
			expected:  true,
		},
		{
			candidate: "Soda Stereo - De Música Ligera",
			existing:  "Los Cierra Bares - Desde tu ventana",
			expected:  false,
		},
		{
			candidate: "Whitney Houston - I Wanna Dance with Somebody",
			existing:  "Madonna - Material Girl",
			expected:  false,
		},
		{
			candidate: "Los Prisioneros - Tren al sur",
			existing:  "Los Prisioneros - Tren al Sur (Remastered)",
			expected:  true,
		},
	}

	for _, tt := range tests {
		got := isSongDuplicate(tt.candidate, tt.existing)
		if got != tt.expected {
			t.Errorf("isSongDuplicate(%q, %q) = %v; want %v", tt.candidate, tt.existing, got, tt.expected)
		}
	}
}

func TestIsConversationalArticleQuestion(t *testing.T) {
	tests := []struct {
		input    string
		expected bool
	}{
		// Exact screenshot case: conversational question, NOT an order
		{
			input:    "Quels serait les articles que tu voudrais publier. Vers quoi vont tes recherches actuelles?",
			expected: true,
		},
		{
			input:    "Tu as déjà publié des articles ?",
			expected: true,
		},
		{
			input:    "C'est quoi un bon article selon toi ?",
			expected: true,
		},
		{
			input:    "Sur quoi portent tes recherches actuelles ?",
			expected: true,
		},
		{
			input:    "Quels articles aimerais-tu écrire ?",
			expected: true,
		},
		{
			input:    "Est-ce que tu as des idées d'articles ?",
			expected: true,
		},
		// Imperative orders: NOT conversational questions
		{
			input:    "Rédige un article sur la fusion nucléaire",
			expected: false,
		},
		{
			input:    "Publie un article sur AppliYou à propos des qubits",
			expected: false,
		},
		{
			input:    "Écris un article sur l'architecture RISC-V",
			expected: false,
		},
		{
			input:    "Crée un article sur les nouveaux modèles d'IA",
			expected: false,
		},
	}

	for _, tt := range tests {
		got := isConversationalArticleQuestion(tt.input)
		if got != tt.expected {
			t.Errorf("isConversationalArticleQuestion(%q) = %v; want %v", tt.input, got, tt.expected)
		}
	}
}

func TestIsSuspiciousTopic(t *testing.T) {
	tests := []struct {
		topic    string
		expected bool // true = rejected / suspicious
	}{
		// The exact buggy extracted topic from the screenshot
		{
			topic:    "s que tu voudrais publier. Vers quoi vont tes recherches actuelles",
			expected: true,
		},
		{
			topic:    "tu",
			expected: true,
		},
		{
			topic:    "es que tu penses ?",
			expected: true,
		},
		{
			topic:    "pourquoi pas",
			expected: true,
		},
		{
			topic:    "articles que tu veux",
			expected: true,
		},
		// Legitimate, clean topics
		{
			topic:    "La fusion nucléaire et les réacteurs Tokamak",
			expected: false,
		},
		{
			topic:    "Les ordinateurs quantiques supraconducteurs",
			expected: false,
		},
		{
			topic:    "Architecture RISC-V et microprocesseurs ouverts",
			expected: false,
		},
	}

	for _, tt := range tests {
		got := isSuspiciousTopic(tt.topic)
		if got != tt.expected {
			t.Errorf("isSuspiciousTopic(%q) = %v; want %v", tt.topic, got, tt.expected)
		}
	}
}

func TestArticleProposalAndConfirmation(t *testing.T) {
	assistantMsg := "Je peux rédiger et publier un article complet sur **La fusion nucléaire et les réacteurs Tokamak** sur AppliYou.fr. 🚀\n\nSouhaites-tu que je lance la rédaction en arrière-plan ?"

	if !isArticleProposal(assistantMsg) {
		t.Errorf("Expected assistant message to be recognized as an article proposal")
	}

	topic := extractProposedArticleTopic(assistantMsg)
	expectedTopic := "La fusion nucléaire et les réacteurs Tokamak"
	if topic != expectedTopic {
		t.Errorf("extractProposedArticleTopic = %q; want %q", topic, expectedTopic)
	}

	confirmations := []string{"oui", "vas-y", "d'accord", "lance", "ok", "confirme", "c'est parti", "oui s'il te plaît"}
	for _, c := range confirmations {
		if !isAffirmativeConfirmation(c) {
			t.Errorf("Expected %q to be affirmative confirmation", c)
		}
	}

	rejections := []string{"non", "pas maintenant", "attends", "annule", "parle-moi d'autre chose"}
	for _, r := range rejections {
		if isAffirmativeConfirmation(r) {
			t.Errorf("Did not expect %q to be affirmative confirmation", r)
		}
	}
}

type mockPublishClassifierProvider struct {
	response string
}

func (m *mockPublishClassifierProvider) Generate(ctx context.Context, messages []llm.Message) (string, error) {
	return m.response, nil
}

func (m *mockPublishClassifierProvider) GenerateStream(ctx context.Context, messages []llm.Message) (<-chan string, <-chan error) {
	out := make(chan string, 1)
	errs := make(chan error, 1)
	out <- m.response
	close(out)
	close(errs)
	return out, errs
}

func (m *mockPublishClassifierProvider) CreateEmbedding(ctx context.Context, text string) ([]float32, error) {
	return []float32{0.1, 0.2, 0.3}, nil
}

func TestDetectPublishIntentWithLLM(t *testing.T) {
	ctx := context.Background()

	// 1. Screenshot case: Conversational question should be rejected immediately
	prov := &mockPublishClassifierProvider{
		response: `{"intent": "conversation", "topic": "", "confidence": 0.99}`,
	}
	agent := &SuperiorAgent{llmProvider: prov}

	ok, topic, shouldAsk := agent.detectPublishIntent(ctx, "Quels serait les articles que tu voudrais publier. Vers quoi vont tes recherches actuelles?", nil)
	if ok {
		t.Errorf("Expected false for conversational question, got ok=%v, topic=%q", ok, topic)
	}

	// 2. Explicit order: Should be classified as creer_article and ask for confirmation
	prov.response = `{"intent": "creer_article", "topic": "La fusion nucléaire et les réacteurs Tokamak", "confidence": 0.96}`
	ok, topic, shouldAsk = agent.detectPublishIntent(ctx, "Rédige un article sur la fusion nucléaire", nil)
	if !ok {
		t.Fatalf("Expected ok=true for explicit order, got false")
	}
	if topic != "La fusion nucléaire et les réacteurs Tokamak" {
		t.Errorf("Unexpected topic: %q", topic)
	}
	if !shouldAsk {
		t.Errorf("Expected shouldAskConfirmation=true")
	}

	// 3. Suspicious chopped topic from LLM should be rejected
	prov.response = `{"intent": "creer_article", "topic": "s que tu voudrais publier. Vers quoi vont tes recherches actuelles", "confidence": 0.95}`
	ok, _, _ = agent.detectPublishIntent(ctx, "Rédige un article", nil)
	if ok {
		t.Errorf("Expected suspicious topic to be rejected, got ok=true")
	}

	// 4. Low confidence should be rejected
	prov.response = `{"intent": "creer_article", "topic": "Informatique", "confidence": 0.60}`
	ok, _, _ = agent.detectPublishIntent(ctx, "Rédige un article", nil)
	if ok {
		t.Errorf("Expected low confidence to be rejected, got ok=true")
	}
}

func TestShouldTriggerRAG(t *testing.T) {
	agent := &SuperiorAgent{}

	tests := []struct {
		input    string
		action   string
		query    string
		expected bool
	}{
		// Screenshot case with typo "souvennirs": must trigger RAG!
		{
			input:    "Vraiment tu n'as aucun souvennirs de théologie ?",
			action:   "self_awareness", // even if router mistakenly returns self_awareness!
			query:    "",
			expected: true,
		},
		{
			input:    "Quels sont tes souvenirs concernant la theologie?",
			action:   "none",
			query:    "",
			expected: true,
		},
		{
			input:    "Tu te rappelles de Balthasar ?",
			action:   "none",
			query:    "",
			expected: true,
		},
		{
			input:    "Comment fonctionnent tes algorithmes ?",
			action:   "self_awareness",
			query:    "Comment fonctionnent tes algorithmes ?",
			expected: false,
		},
		{
			input:    "Qui es-tu ?",
			action:   "self_awareness",
			query:    "Qui es-tu ?",
			expected: false,
		},
	}

	for _, tt := range tests {
		got := agent.shouldTriggerRAG(tt.input, tt.action, tt.query)
		if got != tt.expected {
			t.Errorf("shouldTriggerRAG(%q, %q, %q) = %v; want %v", tt.input, tt.action, tt.query, got, tt.expected)
		}
	}
}

func TestAnalyzeQueryServerDiagnosticFastPath(t *testing.T) {
	agent := &SuperiorAgent{}
	ctx := context.Background()

	tests := []struct {
		input       string
		wantAction  string
		wantQuery   string
	}{
		{
			input:      "Pixel, fais un diagnostic du serveur 87.106.120.28",
			wantAction: "skill_ssh_server_health",
			wantQuery:  "root@87.106.120.28",
		},
		{
			input:      "check le serveur root@87.106.120.28",
			wantAction: "skill_ssh_server_health",
			wantQuery:  "root@87.106.120.28",
		},
		{
			input:      "diagnostique 87.106.120.28",
			wantAction: "skill_ssh_server_health",
			wantQuery:  "root@87.106.120.28",
		},
		{
			input:      "Pixel, fais un diagnostic du serveur",
			wantAction: "skill_check_appliyou_logs",
			wantQuery:  "",
		},
		{
			input:      "logs d'appliyou",
			wantAction: "skill_check_appliyou_logs",
			wantQuery:  "",
		},
	}

	for _, tt := range tests {
		resp := agent.analyzeQuery(ctx, tt.input, nil)
		if resp.Action != tt.wantAction {
			t.Errorf("analyzeQuery(%q) Action = %q, want %q", tt.input, resp.Action, tt.wantAction)
		}
		if resp.Query != tt.wantQuery {
			t.Errorf("analyzeQuery(%q) Query = %q, want %q", tt.input, resp.Query, tt.wantQuery)
		}
	}
}

func TestExtractBillboardRank(t *testing.T) {
	tests := []struct {
		input string
		want  int
	}{
		{"fais-moi écouter la 10e place de la Billboard son de 1990", 10},
		{"fais-moi écouter la 10ème place du billboard", 10},
		{"mets la dixième place du billboard 1983", 10},
		{"joue le numéro 5 du billboard", 5},
		{"fais-moi écouter la 20e place", 20},
		{"mets la place 7 du billboard hot 100", 7},
		{"joue le 3ème titre", 3},
		{"mets la deuxième place", 2},
		{"joue le numéro 1", 1},
		{"fais écouter le premier titre", 1},
		{"joue la radio billboard hot 100", 0},
		{"lance la radio billboard", 0},
		{"donne-moi la liste des 10 titres de la billboard", 0},
	}

	for _, tt := range tests {
		got := extractBillboardRank(tt.input)
		if got != tt.want {
			t.Errorf("extractBillboardRank(%q) = %d, want %d", tt.input, got, tt.want)
		}
	}
}

func TestDetectMediaControlIntent(t *testing.T) {
	tests := []struct {
		input      string
		wantCmd    string
		wantMatch  bool
	}{
		// User's exact case
		{"passe au suivant", "next", true},
		{"passe à la suivante", "next", true},
		{"passe a la suivante", "next", true},
		{"au suivant", "next", true},
		{"à la suivante", "next", true},
		{"titre suivant", "next", true},
		{"morceau suivant", "next", true},
		{"chanson suivante", "next", true},
		{"musique suivante", "next", true},
		{"piste suivante", "next", true},
		{"passe au morceau suivant", "next", true},
		{"passe au titre suivant", "next", true},
		{"passe à la musique suivante", "next", true},
		{"passe la musique", "next", true},
		{"passe le morceau", "next", true},
		{"passe le titre", "next", true},
		{"passe la chanson", "next", true},
		{"passe ce morceau", "next", true},
		{"passe cette chanson", "next", true},
		{"passe ça", "next", true},
		{"passe", "next", true},
		{"skip", "next", true},
		{"next", "next", true},
		{"suivant", "next", true},
		{"suivante", "next", true},
		{"chanson d'après", "next", true},
		{"morceau d'après", "next", true},
		{"titre d'après", "next", true},
		{"change de morceau", "next", true},
		{"change de chanson", "next", true},
		{"change de musique", "next", true},
		{"passe au suivant s'il te plaît", "next", true},
		{"pixel passe au suivant", "next", true},

		// Previous
		{"précédent", "previous", true},
		{"precedent", "previous", true},
		{"précédente", "previous", true},
		{"morceau précédent", "previous", true},
		{"titre précédent", "previous", true},
		{"chanson précédente", "previous", true},
		{"passe au précédent", "previous", true},
		{"previous", "previous", true},
		{"back", "previous", true},

		// Stop
		{"stop", "stop", true},
		{"arrête la musique", "stop", true},
		{"arrete la musique", "stop", true},
		{"coupe la musique", "stop", true},
		{"silence", "stop", true},

		// Pause
		{"pause", "pause", true},
		{"mets en pause", "pause", true},

		// Play / Resume
		{"play", "play", true},
		{"reprends la musique", "play", true},
		{"relance la musique", "play", true},

		// Non-control queries (should NOT match)
		{"qui est le suivant sur la liste ?", "", false},
		{"quel est le classement billboard ?", "", false},
		{"pourquoi la musique ne marche pas", "", false},
		{"comment fonctionne le lecteur", "", false},
	}

	for _, tt := range tests {
		cmd, ok := detectMediaControlIntent(tt.input)
		if ok != tt.wantMatch || cmd != tt.wantCmd {
			t.Errorf("detectMediaControlIntent(%q) = (%q, %v), want (%q, %v)", tt.input, cmd, ok, tt.wantCmd, tt.wantMatch)
		}
	}
}

func TestExtractBillboardLimit(t *testing.T) {
	tests := []struct {
		input string
		want  int
	}{
		{"fais-moi écouter les 10 titres des 1996 fais-moi", 10},
		{"mets le top 10 du billboard 1983", 10},
		{"lance les 5 premiers titres de 1984", 5},
		{"fais écouter les 20 meilleurs morceaux de 1990", 20},
		{"lance la radio billboard 1996", 0},
		{"mets la 10ème place du billboard", 0},
	}

	for _, tt := range tests {
		got := extractBillboardLimit(tt.input)
		if got != tt.want {
			t.Errorf("extractBillboardLimit(%q) = %d, want %d", tt.input, got, tt.want)
		}
	}
}

func TestFormatCleanTrackName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"📻 Billboard Hot 100 (1996) #2 : Mariah Carey and Boyz II Men - One Sweet Day lyrics", "Mariah Carey and Boyz II Men - One Sweet Day"},
		{"Lecture de : Daniel Powter - Bad Day lyrics", "Daniel Powter - Bad Day"},
		{"Radio Auto : Adele - Rolling in the Deep", "Adele - Rolling in the Deep"},
	}

	for _, tt := range tests {
		got := formatCleanTrackName(tt.input)
		if got != tt.want {
			t.Errorf("formatCleanTrackName(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestSocialGreetingAndHumanInteraction(t *testing.T) {
	ctx := context.Background()
	coreMem := memory.NewCoreMemory("")
	agent := &SuperiorAgent{
		coreMemory:  coreMem,
		unconscious: memory.NewUnconsciousManager(),
	}

	socialInputs := []string{
		"dis bonjour à Lisa qui est là",
		"alors dis bonjour à Lisa",
		"tu veux pas les dire autre chose juste bonjour C'est un peu court non",
		"passe le bonjour à Rémi",
		"fais un coucou à Lisa",
		"salue Laurent de ma part",
		"souhaite une bonne soirée à Lisa",
	}

	for _, inp := range socialInputs {
		if !isSocialOrThirdPartyInteraction(inp) {
			t.Errorf("isSocialOrThirdPartyInteraction(%q) = false, want true", inp)
		}
		if !isConversationalFastPath(inp) {
			t.Errorf("isConversationalFastPath(%q) = false, want true", inp)
		}
		if isShortContinuation(inp) {
			t.Errorf("isShortContinuation(%q) = true, want false", inp)
		}
		if needsReflection(inp, "none") {
			t.Errorf("needsReflection(%q) = true, want false", inp)
		}
		if ok, _ := detectFaceDiscoveryIntent(inp, "Marcelo"); ok {
			t.Errorf("detectFaceDiscoveryIntent(%q) = true, want false (should not trigger camera on social greeting)", inp)
		}
		routerResp := agent.analyzeQuery(ctx, inp, nil)
		if routerResp.Action != "none" {
			t.Errorf("analyzeQuery(%q).Action = %q, want \"none\"", inp, routerResp.Action)
		}
	}

	// Verify genuine camera / identity questions still trigger detectFaceDiscoveryIntent
	cameraQuestions := []string{
		"qui est là ?",
		"regarde qui est là",
		"tu me reconnais ?",
		"qui suis-je ?",
	}
	for _, q := range cameraQuestions {
		if ok, _ := detectFaceDiscoveryIntent(q, "Marcelo"); !ok {
			t.Errorf("detectFaceDiscoveryIntent(%q) = false, want true", q)
		}
	}

	// Verify buildSystemPrompt does NOT forbid saying Bonjour when user asks to greet Lisa
	history := []llm.Message{
		{Role: llm.RoleAssistant, Content: "Salut Marcelo ! Content de te revoir."},
		{Role: llm.RoleUser, Content: "dis bonjour à Lisa qui est là"},
	}
	sysPrompt := agent.buildSystemPrompt(history, "")
	if strings.Contains(sysPrompt, "NE DIS PAS BONJOUR") {
		t.Errorf("buildSystemPrompt should NOT contain 'NE DIS PAS BONJOUR' when user asks to greet Lisa")
	}
	if !strings.Contains(sysPrompt, "[INTERACTION HUMAINE & SALUTATION SOCIALE EN DIRECT") {
		t.Errorf("buildSystemPrompt should contain '[INTERACTION HUMAINE & SALUTATION SOCIALE EN DIRECT' when user asks to greet Lisa")
	}
}

func TestDJRemixIntentAndRouting(t *testing.T) {
	ctx := context.Background()
	agent := &SuperiorAgent{}

	positiveCases := []string{
		"lance moi un remix",
		"lance-moi un remix",
		"Pixel, lance moi un remix",
		"lance un remix",
		"mets moi un remix",
		"joue moi un remix",
		"lance moi un remix de Fine Young Cannibals",
		"lance moi un remix de She Drives Me Crazy",
		"lance moi un remix She Drives Me Crazy (The Justin Strauss Remix) - Fine Young Cannibals",
		"lance moi un remix des années 80",
		"fais-moi écouter un remix",
		"lance une version revisitée",
		"passe en mode dj remix",
	}

	for _, tc := range positiveCases {
		if !detectDJRemixIntent(tc) {
			t.Errorf("detectDJRemixIntent(%q) = false, want true", tc)
		}
		resp := agent.analyzeQuery(ctx, tc, nil)
		if resp.Action != "skill_dj_remix" {
			t.Errorf("analyzeQuery(%q).Action = %q, want \"skill_dj_remix\"", tc, resp.Action)
		}
	}

	negativeCases := []string{
		"lance la musique du répertoire mix-extended",
		"joue un morceau du dossier local",
		"c'est quoi un remix ?",
		"qui a fait le remix de She Drives Me Crazy ?",
		"télécharge un remix des années 80",
		"arrête la musique",
		"passe au suivant",
	}

	for _, tc := range negativeCases {
		if detectDJRemixIntent(tc) {
			t.Errorf("detectDJRemixIntent(%q) = true, want false", tc)
		}
	}

	ann1 := formatDJRemixAnnouncement(1, "She Drives Me Crazy", "Fine Young Cannibals", "The Justin Strauss Remix")
	if !strings.Contains(ann1, "Mode DJ Remix") || !strings.Contains(ann1, "She Drives Me Crazy") || !strings.Contains(ann1, "Fine Young Cannibals") || !strings.Contains(ann1, "The Justin Strauss Remix") {
		t.Errorf("unexpected rank 1 announcement: %q", ann1)
	}

	cleanTrack := formatCleanTrackName("🎧 DJ Remix (Versions Revisitées) #1 : She Drives Me Crazy (The Justin Strauss Remix) - Fine Young Cannibals")
	if cleanTrack != "She Drives Me Crazy (The Justin Strauss Remix) - Fine Young Cannibals" {
		t.Errorf("formatCleanTrackName got %q", cleanTrack)
	}
}

func TestWebKnowledgeUpdateStrategy(t *testing.T) {
	agent := &SuperiorAgent{}

	evolutionaryCases := []struct {
		input         string
		initialAction string
		initialQuery  string
		wantSubstr    string
		wantRAG       bool
	}{
		{
			input:         "Quelles sont les démarches pour l'admission d'une université ?",
			initialAction: "none",
			initialQuery:  "",
			wantSubstr:    "les démarches pour l'admission d'une université",
			wantRAG:       false,
		},
		{
			input:         "les démarches pour l'admission d'une université",
			initialAction: "wiki",
			initialQuery:  "Université",
			wantSubstr:    "Université",
			wantRAG:       false,
		},
		{
			input:         "Peux-tu me donner les démarches pour l'admission d'une université pour ma fille ?",
			initialAction: "rag",
			initialQuery:  "",
			wantSubstr:    "les démarches pour l'admission d'une université",
			wantRAG:       true, // Must also trigger RAG for "ma fille"
		},
		{
			input:         "Comment s'inscrire sur Parcoursup ou MonMaster ?",
			initialAction: "none",
			initialQuery:  "",
			wantSubstr:    "Comment s'inscrire sur Parcoursup ou MonMaster",
			wantRAG:       false,
		},
		{
			input:         "Quels sont les frais d'inscription à la fac ?",
			initialAction: "none",
			initialQuery:  "",
			wantSubstr:    "les frais d'inscription à la fac",
			wantRAG:       false,
		},
		{
			input:         "Quelles sont les conditions d'admission en master ?",
			initialAction: "wiki",
			initialQuery:  "",
			wantSubstr:    "les conditions d'admission en master",
			wantRAG:       false,
		},
	}

	for _, tc := range evolutionaryCases {
		got := applyWebKnowledgeUpdateOverride(tc.input, RouterResponse{
			Action: tc.initialAction,
			Query:  tc.initialQuery,
		})
		if got.Action != "web" {
			t.Errorf("applyWebKnowledgeUpdateOverride(%q, initial=%q).Action = %q, want \"web\"", tc.input, tc.initialAction, got.Action)
		}
		if !strings.Contains(got.Query, tc.wantSubstr) {
			t.Errorf("applyWebKnowledgeUpdateOverride(%q).Query = %q, want substring %q", tc.input, got.Query, tc.wantSubstr)
		}
		if !yearRegex.MatchString(got.Query) {
			t.Errorf("applyWebKnowledgeUpdateOverride(%q).Query = %q, expected current year to be appended", tc.input, got.Query)
		}
		gotRAG := agent.shouldTriggerRAG(tc.input, got.Action, got.Query)
		if gotRAG != tc.wantRAG {
			t.Errorf("shouldTriggerRAG(%q) = %v, want %v", tc.input, gotRAG, tc.wantRAG)
		}
	}

	// Ensure purely personal memory and internal introspection queries are NOT overridden to "web"
	nonWebCases := []struct {
		input         string
		initialAction string
	}{
		{"Comment s'appelle ma fille ?", "rag"},
		{"Quels sont les projets de mon fils ?", "rag"},
		{"Quels sont tes souvenirs concernant la théologie ?", "none"},
		{"Vraiment tu n'as aucun souvennirs de théologie ?", "self_awareness"},
		{"Dis bonjour à Lisa qui est là", "none"},
	}

	for _, tc := range nonWebCases {
		got := applyWebKnowledgeUpdateOverride(tc.input, RouterResponse{
			Action: tc.initialAction,
			Query:  tc.input,
		})
		if got.Action == "web" {
			t.Errorf("applyWebKnowledgeUpdateOverride(%q) unexpectedly forced Action=\"web\"", tc.input)
		}
	}
}

func TestKDJSkillIntentAndNavigation(t *testing.T) {
	sched := scheduler.NewScheduler()
	agent := &SuperiorAgent{
		scheduler: sched,
	}

	// 1. Explicit KDJ requests when no KDJ session is active (including Whisper STT variants like "KDG")
	explicitKDJ := []string{
		"lance moi kdj",
		"lance-moi kdj",
		"lancement à KDG.",
		"Pixel lancement à KDG.",
		"mets kdj",
		"joue kdj",
		"lance moi kdj année 1982",
		"lance moi kdj REMIX",
		"lance moi kdj Club haus",
		"connecte-toi sur https://www.youtube.com/@kdj8363",
	}
	for _, q := range explicitKDJ {
		if !agent.detectKDJContextualIntent(q) {
			t.Errorf("detectKDJContextualIntent(%q) = false, want true", q)
		}
	}

	// 2. Non-regression on other music modes when KDJ is NOT active
	if agent.detectKDJContextualIntent("lance moi un remix") {
		t.Errorf("detectKDJContextualIntent(\"lance moi un remix\") should be false when KDJ is inactive")
	}
	if !detectDJRemixIntent("lance moi un remix") {
		t.Errorf("detectDJRemixIntent(\"lance moi un remix\") = false, want true")
	}
	if !detectBillboardIntent("lance la radio billboard 1982") {
		t.Errorf("detectBillboardIntent(\"lance la radio billboard 1982\") = false, want true")
	}

	// 3. Next / Previous media control commands (including "la suivante", "la précédante", and STT variants)
	nextCmds := []string{"la suivante", "suivante", "passe à la suivante", "création suivante", "Pixel, passez la suite en.", "passe à la suite"}
	for _, c := range nextCmds {
		cmd, ok := detectMediaControlIntent(c)
		if !ok || cmd != "next" {
			t.Errorf("detectMediaControlIntent(%q) = (%q, %v), want (\"next\", true)", c, cmd, ok)
		}
	}

	stopCmds := []string{"stop", "arrête la musique", "coupe le son", "coupe la musique", "Paraitre le flux de musique", "arrêt de la musique"}
	for _, c := range stopCmds {
		cmd, ok := detectMediaControlIntent(c)
		if !ok || cmd != "stop" {
			t.Errorf("detectMediaControlIntent(%q) = (%q, %v), want (\"stop\", true)", c, cmd, ok)
		}
	}

	// Verify STT variants for KDJ from smartphone logs
	sttKDJ := []string{"lance KDJ1985", "Lance-moi un mix de Kadidjé.", "Lance-moi un mix de K. Didier."}
	for _, s := range sttKDJ {
		if !detectKDJIntent(s) {
			t.Errorf("detectKDJIntent(%q) = false, want true", s)
		}
	}

	prevCmds := []string{"la précédante", "la précédente", "précédente", "précédante", "passe à la précédente", "création précédente"}
	for _, c := range prevCmds {
		cmd, ok := detectMediaControlIntent(c)
		if !ok || cmd != "previous" {
			t.Errorf("detectMediaControlIntent(%q) = (%q, %v), want (\"previous\", true)", c, cmd, ok)
		}
	}

	// 4. Contextual keyword filtering while a KDJ session IS active + StepBackMusicTask navigation
	t1 := sched.Enqueue("play_music", "🎛️ K DJ (@kdj8363) #1 : 90S PARTY MIX KDJ 01", "90S PARTY MIX KDJ 01", 0)
	t1.SetStatus(scheduler.StatusCompleted)
	t2 := sched.Enqueue("play_music", "🎛️ K DJ (@kdj8363) #2 : 80S PARTY MIX KDJ 01", "80S PARTY MIX KDJ 01", 0)
	t2.SetStatus(scheduler.StatusRunning)
	_ = sched.Enqueue("play_music", "🎛️ K DJ (@kdj8363) #3 : Top of the Clubs 04 (KDJ 2026)", "Top of the Clubs 04 (KDJ 2026)", 0)

	if !agent.isKDJSessionActive() {
		t.Fatalf("isKDJSessionActive() = false, want true when KDJ tasks are running/pending")
	}

	contextualKeywords := []string{
		"année 1982",
		"REMIX",
		"Club haus",
		"mot clé année 1982",
		"mets du club house",
	}
	for _, kw := range contextualKeywords {
		if !agent.detectKDJContextualIntent(kw) {
			t.Errorf("detectKDJContextualIntent(%q) with active KDJ session = false, want true", kw)
		}
	}

	// Ensure Billboard and local music still work even while KDJ is active
	if agent.detectKDJContextualIntent("lance la radio billboard") {
		t.Errorf("detectKDJContextualIntent(\"lance la radio billboard\") should be false even when KDJ is active")
	}
	if agent.detectKDJContextualIntent("mets de la musique du répertoire local") {
		t.Errorf("detectKDJContextualIntent(\"mets de la musique du répertoire local\") should be false")
	}

	// 5. Verify StepBackMusicTask steps back from #2 to #1 and preserves #2 right after #1
	prevTask, ok := sched.StepBackMusicTask()
	if !ok || prevTask == nil {
		t.Fatalf("StepBackMusicTask() failed, expected previous task #1")
	}
	if !strings.Contains(prevTask.Name, "90S PARTY MIX KDJ 01") {
		t.Errorf("StepBackMusicTask() returned %q, expected #1 '90S PARTY MIX KDJ 01'", prevTask.Name)
	}
}

func TestDetectTimeAndDateQueryIntent(t *testing.T) {
	timeTests := []struct {
		input string
		want  bool
	}{
		// Non-current-time queries (MUST NOT trigger current time fast-path)
		{"a quelle heure joue l'om ce soir à Marseille?", false},
		{"à quelle heure joue l'om ce soir à Marseille?", false},
		{"a quelle heure commence le match ?", false},
		{"à quelle heure arrive le train de Paris ?", false},
		{"vers quelle heure tu penses qu'il sera là ?", false},
		{"jusqu'à quelle heure c'est ouvert ?", false},
		{"c'est à quelle heure ?", false},
		{"quelle heure est-il à Tokyo ?", false},
		{"quelle heure est-il à New York ?", false},
		{"l'heure du match", false},
		{"l'heure de départ du vol", false},
		{"combien d'heures de vol ?", false},
		{"dans combien d'heures ?", false},
		{"tout à l'heure on parlait de quoi ?", false},
		{"je serai là dans une heure", false},
		{"payer à l'heure", false},
		{"changement d'heure", false},
		{"heure d'été ou heure d'hiver ?", false},

		// Valid current-time queries (MUST trigger current time fast-path)
		{"quelle heure est-il ?", true},
		{"quelle heure est il", true},
		{"quelle heure il est", true},
		{"il est quelle heure", true},
		{"Pixel, tu as l'heure ?", true},
		{"as-tu l'heure stp", true},
		{"donne-moi l'heure", true},
		{"dis-moi l'heure s'il te plaît", true},
		{"c'est quoi l'heure ?", true},
		{"l'heure qu'il est", true},
		{"l'heure exacte", true},
		{"l'heure actuelle", true},
		{"l'heure stp", true},
		{"l'heure", true},
		{"quelle heure", true},
		{"Pixel quelle heure", true},
	}

	for _, tt := range timeTests {
		got := detectTimeQueryIntent(tt.input)
		if got != tt.want {
			t.Errorf("detectTimeQueryIntent(%q) = %v, want %v", tt.input, got, tt.want)
		}
	}

	dateTests := []struct {
		input string
		want  bool
	}{
		// Non-current-date queries
		{"quelle est la date de sortie du film Avatar ?", false},
		{"la date de naissance de Napoléon", false},
		{"la date du prochain match de l'om", false},
		{"date limite d'inscription", false},
		{"date de fin du contrat", false},

		// Valid current-date queries
		{"quel jour on est ?", true},
		{"quel jour sommes-nous ?", true},
		{"on est quel jour", true},
		{"c'est quel jour aujourd'hui ?", true},
		{"quelle est la date d'aujourd'hui ?", true},
		{"c'est quoi la date", true},
		{"on est quelle date", true},
		{"la date du jour", true},
		{"Pixel, quelle est la date ?", true},
	}

	for _, tt := range dateTests {
		got := detectDateQueryIntent(tt.input)
		if got != tt.want {
			t.Errorf("detectDateQueryIntent(%q) = %v, want %v", tt.input, got, tt.want)
		}
	}
}

type delayedBridgeProvider struct {
	delay time.Duration
	reply string
}

func (p *delayedBridgeProvider) Generate(ctx context.Context, messages []llm.Message) (string, error) {
	return `{"needs_memory": false, "needs_web": false, "needs_media": false}`, nil
}

func (p *delayedBridgeProvider) GenerateStream(ctx context.Context, messages []llm.Message) (<-chan string, <-chan error) {
	out := make(chan string, 2)
	errs := make(chan error, 1)
	go func() {
		defer close(out)
		defer close(errs)
		select {
		case <-time.After(p.delay):
			out <- p.reply
		case <-ctx.Done():
			errs <- ctx.Err()
		}
	}()
	return out, errs
}

func (p *delayedBridgeProvider) CreateEmbedding(ctx context.Context, text string) ([]float32, error) {
	return []float32{0.1, 0.2, 0.3}, nil
}

func TestSuperiorAgent_ProcessInputStreamWithBridge(t *testing.T) {
	coreMem := memory.NewCoreMemory(t.TempDir() + "/core.json")

	drainStream := func(tokCh <-chan string, bridgeCh <-chan voice.BridgeEvent, errCh <-chan error) (string, []voice.BridgeEvent, error) {
		var sb strings.Builder
		var bridges []voice.BridgeEvent
		var streamErr error
		for tokCh != nil || bridgeCh != nil || errCh != nil {
			select {
			case tok, ok := <-tokCh:
				if !ok {
					tokCh = nil
					continue
				}
				sb.WriteString(tok)
			case ev, ok := <-bridgeCh:
				if !ok {
					bridgeCh = nil
					continue
				}
				bridges = append(bridges, ev)
			case e, ok := <-errCh:
				if !ok {
					errCh = nil
					continue
				}
				if e != nil {
					streamErr = e
				}
			}
		}
		return sb.String(), bridges, streamErr
	}

	t.Run("fast response cancels bridge timer cleanly", func(t *testing.T) {
		cfg := voice.DefaultBridgeConfig()
		cfg.BaseThreshold = 1200 * time.Millisecond
		vb := voice.NewVoiceBridgeManager(cfg, nil)

		ag := NewSuperiorAgent(&delayedBridgeProvider{
			delay: 5 * time.Millisecond,
			reply: "Réponse rapide.",
		}, coreMem, &memory.LTM{Index: memory.NewMemoryIndex()}, nil, nil, nil, nil, nil, nil)
		ag.SetVoiceBridge(vb)

		tokCh, bridgeCh, errCh := ag.ProcessInputStreamWithBridge(context.Background(), "Bonjour Pixel", nil)
		reply, bridges, err := drainStream(tokCh, bridgeCh, errCh)
		if err != nil {
			t.Fatalf("unexpected stream error: %v", err)
		}
		if !strings.Contains(reply, "Réponse rapide.") {
			t.Fatalf("reply = %q, want Réponse rapide.", reply)
		}
		if len(bridges) != 0 {
			t.Fatalf("expected 0 bridges on fast response, got %+v", bridges)
		}
	})

	t.Run("slow response emits transition phrase before delayed reply", func(t *testing.T) {
		cfg := voice.DefaultBridgeConfig()
		cfg.BaseThreshold = 40 * time.Millisecond
		vb := voice.NewVoiceBridgeManager(cfg, nil)

		ag := NewSuperiorAgent(&delayedBridgeProvider{
			delay: 250 * time.Millisecond,
			reply: "Réponse après réflexion.",
		}, coreMem, &memory.LTM{Index: memory.NewMemoryIndex()}, nil, nil, nil, nil, nil, nil)
		ag.SetVoiceBridge(vb)

		tokCh, bridgeCh, errCh := ag.ProcessInputStreamWithBridge(context.Background(), "Explique-moi la gravité quantique en détail", nil)
		reply, bridges, err := drainStream(tokCh, bridgeCh, errCh)
		if err != nil {
			t.Fatalf("unexpected stream error: %v", err)
		}
		if !strings.Contains(reply, "Réponse après réflexion.") {
			t.Fatalf("reply = %q, want Réponse après réflexion.", reply)
		}
		if len(bridges) != 1 {
			t.Fatalf("expected 1 bridge event on slow response, got %d (%+v)", len(bridges), bridges)
		}
		if bridges[0].Phrase == "" {
			t.Fatalf("expected non-empty bridge phrase")
		}
	})
}

func TestGuessInitialIntent(t *testing.T) {
	tests := []struct {
		input string
		want  voice.IntentType
	}{
		{"Quelles sont les actualités aujourd'hui ?", voice.IntentWebSearch},
		{"Cherche sur internet les résultats de la ligue 1", voice.IntentWebSearch},
		{"Tu te souviens de ce qu'on avait parlé hier ?", voice.IntentMemoryLookup},
		{"Joue du Pink Floyd s'il te plaît", voice.IntentMediaAction},
		{"Explique-moi le paradoxe de Fermi", voice.IntentDeepThinking},
	}
	for _, tt := range tests {
		if got := guessInitialIntent(tt.input); got != tt.want {
			t.Errorf("guessInitialIntent(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestWhisperPublicationFastPathAndMediaHallucinationGuard(t *testing.T) {
	t.Run("Whisper mishearing 'As-tu p'oublié ?' routes to published articles", func(t *testing.T) {
		ag := &SuperiorAgent{}
		resp := ag.analyzeQuery(context.Background(), "As-tu p'oublié ?", nil)
		if resp.Action != "skill_check_published_articles" {
			t.Fatalf("Action = %q, want skill_check_published_articles", resp.Action)
		}
	})

	t.Run("rejects hallucinated media/Billboard action when input has no media intent", func(t *testing.T) {
		coreMem := memory.NewCoreMemory(t.TempDir() + "/core.json")
		sched := scheduler.NewScheduler()
		pcTask := sched.EnqueueWithDevice("play_music", "PC Song", "Boston - Amanda", 0, "pc")

		ag := NewSuperiorAgent(&mockPublishClassifierProvider{
			response: `{"action": "media", "query": "Billboard 1986 50e place"}`,
		}, coreMem, &memory.LTM{Index: memory.NewMemoryIndex()}, nil, nil, nil, nil, sched, nil)

		history := []llm.Message{
			{Role: llm.RoleUser, Content: "lance Billboard 1986 à partir de la 50e place"},
		}
		msgs, err := ag.prepareContext(WithClientDevice(context.Background(), "android"), "Qu'est-ce que tu penses de cet article ?", history, nil)
		if err != nil {
			t.Fatalf("prepareContext error: %v", err)
		}
		if len(msgs) == 0 {
			t.Fatalf("expected normal conversational messages instead of empty media intercept")
		}
		if pcTask.GetStatus() == scheduler.StatusCancelled {
			t.Fatalf("PC music task must not be cancelled by non-media smartphone query")
		}
	})

	t.Run("device isolation on media reset preserves PC task when Android plays", func(t *testing.T) {
		sched := scheduler.NewScheduler()
		pcTask := sched.EnqueueWithDevice("play_music", "PC Song", "Boston - Amanda", 0, "pc")
		androidTask := sched.EnqueueWithDevice("play_music", "Phone Song", "Old Track", 0, "android")

		ag := &SuperiorAgent{scheduler: sched}
		dev := ag.prepareDeviceMediaReset(WithClientDevice(context.Background(), "android"), "Joue du jazz")
		if dev != "android" {
			t.Fatalf("targetDevice = %q, want android", dev)
		}
		if pcTask.GetStatus() == scheduler.StatusCancelled {
			t.Fatalf("expected PC task to keep running when Android starts new music")
		}
		if androidTask.GetStatus() != scheduler.StatusCancelled {
			t.Fatalf("expected previous Android task to be cancelled, got %v", androidTask.GetStatus())
		}
	})
}

func TestSuperiorAgent_ScheduledResearchRespectsOriginDevice(t *testing.T) {
	t.Run("agent_task via ProcessInputStreamWithBridge inherits requesting device", func(t *testing.T) {
		coreMem := memory.NewCoreMemory(t.TempDir() + "/core.json")
		sched := scheduler.NewScheduler()
		ag := NewSuperiorAgent(&mockPublishClassifierProvider{response: "ok"}, coreMem, &memory.LTM{Index: memory.NewMemoryIndex()}, nil, nil, nil, nil, sched, nil)

		outAndroid, _, errsAndroid := ag.ProcessInputStreamWithBridge(WithClientDevice(context.Background(), "android"), "Fais une recherche approfondie sur la fusion nucléaire", nil)
		for range outAndroid {
		}
		for err := range errsAndroid {
			t.Fatalf("android stream error: %v", err)
		}

		outPC, _, errsPC := ag.ProcessInputStreamWithBridge(WithClientDevice(context.Background(), "pc"), "Fais une recherche approfondie sur la matière noire", nil)
		for range outPC {
		}
		for err := range errsPC {
			t.Fatalf("pc stream error: %v", err)
		}

		tasks := sched.GetTasks()
		if len(tasks) != 2 {
			t.Fatalf("expected 2 scheduled tasks, got %d", len(tasks))
		}
		if tasks[0].Type != "agent_task" || tasks[0].TargetDevice != "android" {
			t.Fatalf("task[0] = (%q, %q), want (agent_task, android)", tasks[0].Type, tasks[0].TargetDevice)
		}
		if tasks[1].Type != "agent_task" || tasks[1].TargetDevice != "pc" {
			t.Fatalf("task[1] = (%q, %q), want (agent_task, pc)", tasks[1].Type, tasks[1].TargetDevice)
		}
	})

	t.Run("research_task via router inherits requesting device", func(t *testing.T) {
		coreMem := memory.NewCoreMemory(t.TempDir() + "/core.json")
		sched := scheduler.NewScheduler()
		ag := NewSuperiorAgent(&mockPublishClassifierProvider{
			response: `{"action": "research", "query": "neuroplasticité novembre 2026"}`,
		}, coreMem, &memory.LTM{Index: memory.NewMemoryIndex()}, NewWebAgent(), nil, nil, nil, sched, nil)

		if _, err := ag.prepareContext(WithClientDevice(context.Background(), "android"), "Creuse le sujet de la neuroplasticité", nil, nil); err != nil {
			t.Fatalf("prepareContext android error: %v", err)
		}
		if _, err := ag.prepareContext(WithClientDevice(context.Background(), "pc"), "Creuse le sujet des trous noirs", nil, nil); err != nil {
			t.Fatalf("prepareContext pc error: %v", err)
		}

		tasks := sched.GetTasks()
		if len(tasks) != 2 {
			t.Fatalf("expected 2 research_task items, got %d", len(tasks))
		}
		if tasks[0].Type != "research_task" || tasks[0].TargetDevice != "android" {
			t.Fatalf("task[0] = (%q, %q), want (research_task, android)", tasks[0].Type, tasks[0].TargetDevice)
		}
		if tasks[1].Type != "research_task" || tasks[1].TargetDevice != "pc" {
			t.Fatalf("task[1] = (%q, %q), want (research_task, pc)", tasks[1].Type, tasks[1].TargetDevice)
		}
	})
}

func TestDetectOpenAudioMixIntent(t *testing.T) {
	shouldMatch := []string{
		"lance un mix avec discoteque-80s",
		"Lance un mix avec 125 BPM best 80's",
		"lance un mix avec Hits-Remix",
		"lance-moi un mix avec REMIX-80",
		"lance Concierto Discoteque Hits-Remix",
		"lance concierto discotheque avec discoteque-80s",
		"concierto discoteque",
		"concierto discothèque sur mon smartphone",
		"lance un mix",
		"lance-moi un mix",
		"fais un mix",
		"mets un mix openaudio",
		"lance un mix court",
		"lance des mix courts avec Hits-Remix",
	}
	for _, q := range shouldMatch {
		if !detectOpenAudioMixIntent(q) {
			t.Errorf("detectOpenAudioMixIntent(%q) = false, want true", q)
		}
		if detectDJRemixIntent(q) {
			t.Errorf("detectDJRemixIntent(%q) = true, must not hijack local OpenAudio mix", q)
		}
	}

	shouldNotMatch := []string{
		"lance moi un remix de Fine Young Cannibals",
		"lance moi kdj année 1982",
		"lance billboard 1986",
		"arrête la musique",
		"comment fonctionne un mix dj ?",
		"c'est quoi concierto discoteque ?",
	}
	for _, q := range shouldNotMatch {
		if detectOpenAudioMixIntent(q) {
			t.Errorf("detectOpenAudioMixIntent(%q) = true, want false", q)
		}
	}

	if dev := (&SuperiorAgent{}).resolveTargetDevice("concierto discoteque sur mon smartphone"); dev != "android" {
		t.Errorf("resolveTargetDevice('concierto discoteque sur mon smartphone') = %q, want android", dev)
	}

	cases := []struct {
		in   string
		want string
	}{
		{"https://88.190.169.40:38443", "http://88.190.169.40:38080"},
		{"https://192.168.1.50:8443", "http://192.168.1.50:8080"},
		{"http://192.168.1.50:8080", "http://192.168.1.50:8080"},
		{"https://pixel.example.com", "https://pixel.example.com"},
	}
	for _, tc := range cases {
		if got := mediaMixStreamBaseURL(tc.in); got != tc.want {
			t.Errorf("mediaMixStreamBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestOpenAudioStemEchoOutTransitionSupport(t *testing.T) {
	if !IsSupportedOpenAudioTransition("stem_echo_out") {
		t.Fatalf("expected stem_echo_out to be supported")
	}
	if IsSupportedOpenAudioTransition("unknown_fx_mode") {
		t.Fatalf("expected unknown_fx_mode to be rejected")
	}

	modeCases := []struct {
		query string
		want  string
	}{
		{"lance un mix avec Hits-Remix en stem_echo_out", "stem_echo_out"},
		{"fais une transition écho vocal sur Hits-Remix", "stem_echo_out"},
		{"lance un mix stem echo out", "stem_echo_out"},
		{"lance un mix avec discoteque-80s", "auto"},
		{"lance un mix crossfade Hits-Remix", "crossfade"},
	}
	for _, tc := range modeCases {
		if got := DetectOpenAudioTransitionMode(tc.query); got != tc.want {
			t.Errorf("DetectOpenAudioTransitionMode(%q) = %q, want %q", tc.query, got, tc.want)
		}
	}

	if !detectOpenAudioMixIntent("fais une transition stem_echo_out avec Hits-Remix") {
		t.Errorf("expected detectOpenAudioMixIntent to accept explicit stem_echo_out launch request")
	}
	if detectOpenAudioMixIntent("c'est quoi stem_echo_out ?") {
		t.Errorf("did not expect informational question about stem_echo_out to trigger mix launch")
	}

	arg := buildOpenAudioMixSkillArg("lance un mix en stem_echo_out", "android")
	if !strings.Contains(arg, "--android") || !strings.Contains(arg, "--transition-type stem_echo_out") {
		t.Errorf("unexpected skill arg built for stem_echo_out: %q", arg)
	}
}






type mockDJLLMProvider struct {
	reply string
}

func (m *mockDJLLMProvider) Generate(_ context.Context, _ []llm.Message) (string, error) {
	return m.reply, nil
}

func (m *mockDJLLMProvider) GenerateStream(_ context.Context, _ []llm.Message) (<-chan string, <-chan error) {
	ch := make(chan string, 1)
	errCh := make(chan error, 1)
	ch <- m.reply
	close(ch)
	close(errCh)
	return ch, errCh
}

func (m *mockDJLLMProvider) CreateEmbedding(_ context.Context, _ string) ([]float32, error) {
	return []float32{0.1, 0.2}, nil
}

func TestPixelOpenAudioDirectorAndLivePilot(t *testing.T) {
	tmp := t.TempDir()
	sessDir := filepath.Join(tmp, "aabbcc112233")
	if err := os.MkdirAll(sessDir, 0755); err != nil {
		t.Fatal(err)
	}
	musicDir := filepath.Join(tmp, "Musique")
	if err := os.MkdirAll(musicDir, 0755); err != nil {
		t.Fatal(err)
	}
	songPath := filepath.Join(musicDir, "Desireless - Voyage Voyage.mp3")
	_ = os.WriteFile(songPath, []byte("MP3"), 0644)

	_ = os.WriteFile(filepath.Join(sessDir, "plan.json"), []byte(`{"session_id":"aabbcc112233","anchor_bpm":122.0}`), 0644)
	_ = os.WriteFile(filepath.Join(sessDir, "consumed_pos.txt"), []byte("0"), 0644)
	_ = os.WriteFile(filepath.Join(sessDir, "queue.json"), []byte(`{
		"rendered_max_idx": 1,
		"discoteque": false,
		"short_mix": false,
		"tracks": [
			{"index":1,"title":"Self Control","artist":"Laura Branigan","bpm":122.0,"camelot":"8A"},
			{"index":2,"title":"Cheri Cheri Lady","artist":"Modern Talking","bpm":121.5,"camelot":"8B","transition_note":"stem_echo_out+echo_out","dj_rationale":"Voix active en sortie → Stem Echo Out"}
		]
	}`), 0644)

	ag := &SuperiorAgent{
		fastProvider: &mockDJLLMProvider{
			reply: `<think>analyse</think>{"transition_type":"stem_echo_out","effect":"echo_out","pace":"medium","target_sync_sec":11.5,"in_bar_offset":0,"allow_jingle":true,"dj_rationale":"Écho vocal calé sur le refrain sortant"}`,
		},
	}

	// 1. LLM transition advisor parses JSON cleanly and strips <think> blocks
	req := djstudio.DirectorDecideRequest{
		Stage:           "transition",
		TransitionIndex: 1,
		CurrentBPM:      122.0,
		CurrTrack:       djstudio.DirectorTrackSummary{Artist: "Laura Branigan", Title: "Self Control", BPM: 122.0, Camelot: "8A", Energy: 0.72},
		NextTrack:       &djstudio.DirectorTrackSummary{Artist: "Modern Talking", Title: "Cheri Cheri Lady", BPM: 121.5, Camelot: "8B", Energy: 0.75},
		Telemetry: &djstudio.DirectorTransitionTelemetry{
			OutTailSec:    16.0,
			RhythmicOK:    true,
			StemEchoOK:    true,
			OutVocalRatio: 0.45,
			KickLock:      0.90,
		},
	}
	base := djstudio.EvaluateHeuristicDirector(req)
	dec, err := ag.DecideOpenAudioTransition(context.Background(), req, base)
	if err != nil {
		t.Fatalf("DecideOpenAudioTransition failed: %v", err)
	}
	if dec.Source != "pixel_llm" || dec.TransitionType != "stem_echo_out" || !strings.Contains(dec.DJRationale, "Écho vocal") {
		t.Fatalf("unexpected LLM decision: %+v", dec)
	}

	// 2. Live pilot intent detection & telemetry inspection
	if !detectOpenAudioPilotIntentWithBase("quelle transition prépares-tu dans le mix ?", tmp) {
		t.Errorf("expected pilot status question to match when session is active")
	}
	if detectOpenAudioPilotIntentWithBase("lance un mix avec discoteque-80s", tmp) {
		t.Errorf("did not expect launch mix request to be intercepted by pilot intent")
	}
	statusReply := ag.handleOpenAudioPilotWithBase(context.Background(), "analyse le mix en cours", tmp, musicDir)
	if !strings.Contains(statusReply, "Self Control") || !strings.Contains(statusReply, "Cheri Cheri Lady") || !strings.Contains(statusReply, "Stem Echo Out") {
		t.Fatalf("unexpected status reply: %s", statusReply)
	}

	// 3. Live steering command writes director_directive.json + mode_rerender.json
	steerReply := ag.handleOpenAudioPilotWithBase(context.Background(), "monte l'énergie du mix et fais un loop tease sur la prochaine transition", tmp, musicDir)
	if !strings.Contains(steerReply, "loop_tease") {
		t.Fatalf("expected loop_tease confirmation in steerReply, got: %s", steerReply)
	}
	if _, err := os.Stat(filepath.Join(sessDir, "director_directive.json")); err != nil {
		t.Fatalf("expected director_directive.json to exist: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessDir, "mode_rerender.json")); err != nil {
		t.Fatalf("expected mode_rerender.json to exist: %v", err)
	}

	// 4. Live track imposition writes override_next.json
	impReply := ag.handleOpenAudioPilotWithBase(context.Background(), "programme Voyage Voyage ensuite dans le mix", tmp, musicDir)
	if !strings.Contains(impReply, "Voyage Voyage") {
		t.Fatalf("expected Voyage Voyage imposition confirmation, got: %s", impReply)
	}
	if _, err := os.Stat(filepath.Join(sessDir, "override_next.json")); err != nil {
		t.Fatalf("expected override_next.json to be created: %v", err)
	}
}

func TestDetectAuditFormatIntentRevisionPhrases(t *testing.T) {
	cases := []struct {
		input     string
		wantMatch bool
		wantMode  string
	}{
		{"révise l'article", true, "fix"},
		{"revise les articles", true, "fix"},
		{"révise tous les articles tronqués", true, "fix"},
		{"révise l'article sur la pop expérimentale", true, "pop expérimentale"},
		{"révise l'article : Stress Financier", true, "Stress Financier"},
		{"révise l'article \"L'Écho des Fréquences\"", true, "L'Écho des Fréquences"},
		{"relis les articles publiés sans modifier", true, "audit-only"},
		{"lance un mix de musique 80s", false, ""},
	}
	for _, tc := range cases {
		gotMatch, gotMode := detectAuditFormatIntent(tc.input)
		if gotMatch != tc.wantMatch || gotMode != tc.wantMode {
			t.Errorf("detectAuditFormatIntent(%q) = (%v, %q), want (%v, %q)", tc.input, gotMatch, gotMode, tc.wantMatch, tc.wantMode)
		}
	}
}

func TestBuildSystemPromptPrefixCacheOrderingAndCompaction(t *testing.T) {
	tmp := t.TempDir()
	cm := memory.NewCoreMemory(filepath.Join(tmp, "core.json"))
	cm.SetActiveLLMProfile(llm.ProfileIDQwen4, "http://127.0.0.1:52627/v1", "Qwen4-35B-A3B")
	cm.AddAutoCorrection("Toujours vérifier les dates.")
	cm.UpdateVolatileState("VideTest", "")
	cm.UpdateVolatileState("Ville", "Colombes")
	longDesc := strings.Repeat("Objectif de recherche détaillé sur la cognition musicale et la phénoménologie de l'écoute ", 10)
	cm.UpdateDynamicGoals([]memory.DynamicGoal{
		{
			ID:          "g1",
			Description: longDesc,
			Source:      strings.Repeat("Narration d'origine très verbeuse qui ne doit pas gonfler le prompt système ", 5),
			Priority:    0.9,
			Status:      "active",
		},
	})

	ag := &SuperiorAgent{coreMemory: cm}
	prompt := ag.buildSystemPrompt([]llm.Message{{Role: llm.RoleUser, Content: "Salut"}}, "\n\n--- RAG ---\ncontexte du tour")

	idxArch := strings.Index(prompt, "[ARCHITECTURE LOCALE ACTIVE")
	idxAuto := strings.Index(prompt, "REGLES D'AUTO-CORRECTION ACTIVES")
	idxGoals := strings.Index(prompt, "TES OBJECTIFS COGNITIFS DYNAMIQUES ACTIFS")
	idxVol := strings.Index(prompt, "--- ÉTATS VOLATILS ---")
	idxNow := strings.Index(prompt, "--- INSTANT PRÉSENT ---")
	idxRag := strings.Index(prompt, "--- RAG ---")

	if idxArch == -1 || idxAuto == -1 || idxGoals == -1 || idxVol == -1 || idxNow == -1 || idxRag == -1 {
		t.Fatalf("missing expected section(s): arch=%d auto=%d goals=%d vol=%d now=%d rag=%d", idxArch, idxAuto, idxGoals, idxVol, idxNow, idxRag)
	}
	if !(idxArch < idxNow && idxAuto < idxNow && idxGoals < idxNow && idxVol < idxNow && idxNow < idxRag) {
		t.Fatalf("expected all static/session-stable sections BEFORE INSTANT PRÉSENT and RAG AFTER; got arch=%d auto=%d goals=%d vol=%d now=%d rag=%d",
			idxArch, idxAuto, idxGoals, idxVol, idxNow, idxRag)
	}
	if strings.Contains(prompt, "VideTest") {
		t.Fatalf("empty volatile keys must be omitted from systemPrompt")
	}
	if strings.Contains(prompt, "Narration d'origine très verbeuse") {
		t.Fatalf("verbose dynamic goal Origine essay should be omitted to keep prompt compact")
	}
	if !strings.Contains(prompt, "… (Priorité: 0.90)") {
		t.Fatalf("long dynamic goal description should be truncated cleanly with ellipsis")
	}
}

func TestShortAcknowledgmentAndHistoryTrimming(t *testing.T) {
	for _, ack := range []string{"Parfait !", "parfait", "Super !", "Merci beaucoup", "Très bien.", "C'est noté", "OK Pixel"} {
		if !isShortAcknowledgment(ack) {
			t.Errorf("isShortAcknowledgment(%q) = false, want true", ack)
		}
		if !isShortContinuation(ack) {
			t.Errorf("isShortContinuation(%q) = false, want true", ack)
		}
	}
	for _, nonAck := range []string{"Quelles sont les dernières failles critiques ?", "Maintien la veille", "Dis bonjour à Lisa", "Parfait, maintenant cherche OpenSSH"} {
		if isShortAcknowledgment(nonAck) {
			t.Errorf("isShortAcknowledgment(%q) = true, want false", nonAck)
		}
	}

	// Verify trimConversationHistory never starts with an orphaned assistant message after truncation
	longHist := []llm.Message{
		{Role: llm.RoleUser, Content: "u1"},
		{Role: llm.RoleAssistant, Content: "a1"},
		{Role: llm.RoleUser, Content: "u2"},
		{Role: llm.RoleAssistant, Content: "a2"},
		{Role: llm.RoleUser, Content: "u3"},
	}
	// Even limit (4) on 5 messages must drop orphaned a1 and start on u2
	trimmedEven := trimConversationHistory(longHist, 4)
	if len(trimmedEven) != 3 || trimmedEven[0].Role != llm.RoleUser || trimmedEven[0].Content != "u2" {
		t.Fatalf("trimConversationHistory(5, 4) = %+v, want [u2 a2 u3]", trimmedEven)
	}
	// Odd limit (9) on 5 messages keeps all 5 messages intact
	trimmedOdd := trimConversationHistory(longHist, 9)
	if len(trimmedOdd) != 5 || trimmedOdd[0].Content != "u1" {
		t.Fatalf("trimConversationHistory(5, 9) = %+v, want all 5 messages", trimmedOdd)
	}
	// Short non-truncated proactive history [Assistant, User] is preserved untouched
	proactive := []llm.Message{
		{Role: llm.RoleAssistant, Content: "Salut Marcelo, j'ai remarqué quelque chose."},
		{Role: llm.RoleUser, Content: "Parfait !"},
	}
	trimmedProactive := trimConversationHistory(proactive, 9)
	if len(trimmedProactive) != 2 || trimmedProactive[0].Role != llm.RoleAssistant {
		t.Fatalf("expected non-truncated proactive history to be preserved, got %+v", trimmedProactive)
	}

	// Verify prepareContext frames "Parfait !" after a non-question assistant reply as [ACQUITTEMENT / CLÔTURE DE TOUR]
	tmp := t.TempDir()
	cm := memory.NewCoreMemory(filepath.Join(tmp, "core.json"))
	cm.SetActiveLLMProfile(llm.ProfileIDQwen4, "http://127.0.0.1:52627/v1", "Qwen4-35B-A3B")
	ag := &SuperiorAgent{
		coreMemory:  cm,
		unconscious: memory.NewUnconsciousManager(),
		ltm:         &memory.LTM{Entries: make([]memory.MemoryEntry, 0), Index: memory.NewMemoryIndex()},
	}
	msgs, err := ag.prepareContext(context.Background(), "Parfait !", []llm.Message{
		{Role: llm.RoleUser, Content: "Quelles sont les dernières failles critiques ?"},
		{Role: llm.RoleAssistant, Content: "Deux failles critiques dominent le moment : CVE-2026-145693 et CVE-2026-80325."},
		{Role: llm.RoleUser, Content: "Maintien la veille"},
		{Role: llm.RoleAssistant, Content: "Marcelo, je maintiens la veille cybersécurité en arrière-plan. Je continue à surveiller les deltas."},
		{Role: llm.RoleUser, Content: "Parfait !"},
	}, nil)
	if err != nil {
		t.Fatalf("prepareContext error: %v", err)
	}
	// system + 5 history msgs = 6 messages, first non-system must be RoleUser
	if len(msgs) != 6 {
		t.Fatalf("expected 6 messages (system + 5 turns preserved under Qwen4 maxHistory=9), got %d", len(msgs))
	}
	if msgs[1].Role != llm.RoleUser {
		t.Fatalf("first non-system message must be RoleUser, got %s", msgs[1].Role)
	}
	lastContent := msgs[len(msgs)-1].Content
	if !strings.Contains(lastContent, "[ACQUITTEMENT / CLÔTURE DE TOUR]") {
		t.Fatalf("expected acknowledgment framing for 'Parfait !', got: %s", lastContent)
	}
	if strings.Contains(lastContent, "[CIBLE D'ATTENTION PRINCIPALE") {
		t.Fatalf("acknowledgment must NOT fall into generic [CIBLE D'ATTENTION PRINCIPALE], got: %s", lastContent)
	}
}

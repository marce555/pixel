package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marce555/pixel/internal/llm"
	"github.com/marce555/pixel/internal/skills"
)

type MockAdaptiveProvider struct {
	llm.Provider
	CloudProvider llm.Provider
}

func (m *MockAdaptiveProvider) GetCloudProvider() llm.Provider {
	return m.CloudProvider
}

type MockLLM struct {
	Response string
}

func (m *MockLLM) Generate(ctx context.Context, messages []llm.Message) (string, error) {
	// First check system prompt of the messages
	systemMsg := ""
	if len(messages) > 0 && messages[0].Role == llm.RoleSystem {
		systemMsg = messages[0].Content
	}

	if strings.Contains(systemMsg, "Pilote de l'Agent de Recherche") {
		// If history is longer than 2, it means we already completed one step, so finish.
		if len(messages) > 3 {
			return `{"type": "finish"}`, nil
		}
		return `{"type": "consult_gemini", "target": "Explain quantum decoherence"}`, nil
	}
	if strings.Contains(systemMsg, "IA cloud Gemini") {
		return "Quantum decoherence is the loss of quantum coherence.", nil
	}
	if strings.Contains(systemMsg, "assistant strict d'extraction de données") {
		return "Extracted: Quantum decoherence is the loss of quantum coherence.", nil
	}
	if strings.Contains(systemMsg, "Analyste de Données Expert") {
		return "Rapport final: decoherence.", nil
	}

	return m.Response, nil
}

func (m *MockLLM) GenerateStream(ctx context.Context, messages []llm.Message) (<-chan string, <-chan error) {
	return nil, nil
}

func (m *MockLLM) CreateEmbedding(ctx context.Context, text string) ([]float32, error) {
	return []float32{0.1}, nil
}

func TestWebResearcherConsultGemini(t *testing.T) {
	mockBase := &MockLLM{Response: "test"}
	mockCloud := &MockLLM{Response: "Gemini Response"}

	adaptive := &MockAdaptiveProvider{
		Provider:      mockBase,
		CloudProvider: mockCloud,
	}

	researcher := NewWebResearcherAgent(adaptive, nil)
	report := researcher.RunResearch(context.Background(), "quantum decoherence")

	if !strings.Contains(report, "Rapport final") {
		t.Errorf("Expected final report, got: %s", report)
	}
}

type skillResearchMockLLM struct {
	sawResearchSkill bool
	extractedInput   string
	step             int
}

func (m *skillResearchMockLLM) Generate(ctx context.Context, messages []llm.Message) (string, error) {
	systemMsg := ""
	if len(messages) > 0 && messages[0].Role == llm.RoleSystem {
		systemMsg = messages[0].Content
	}

	if strings.Contains(systemMsg, "Pilote de l'Agent de Recherche") {
		if strings.Contains(systemMsg, "skill_mock_academic") {
			m.sawResearchSkill = true
		}
		m.step++
		switch m.step {
		case 1:
			return `{"type": "skill_mock_academic", "target": "predictive coding music"}`, nil
		case 2:
			return `{"type": "skill_forbidden_ops", "target": "danger"}`, nil
		default:
			return `{"type": "finish", "target": ""}`, nil
		}
	}
	if strings.Contains(systemMsg, "assistant strict d'extraction de données") {
		lastUser := messages[len(messages)-1].Content
		if strings.Contains(lastUser, "PAPER_RESULT:predictive coding music") {
			m.extractedInput = lastUser
			return "Fait extrait : étude clé sur le predictive coding musical.", nil
		}
		return "Rien de pertinent.", nil
	}
	if strings.Contains(systemMsg, "Analyste de Données Expert") {
		return "Rapport final enrichi par skill.", nil
	}
	return "", nil
}

func (m *skillResearchMockLLM) GenerateStream(ctx context.Context, messages []llm.Message) (<-chan string, <-chan error) {
	return nil, nil
}

func (m *skillResearchMockLLM) CreateEmbedding(ctx context.Context, text string) ([]float32, error) {
	return []float32{0.1}, nil
}

func TestWebResearcherExecutesResearchSkillAndBlocksNonResearchSkill(t *testing.T) {
	tempDir := t.TempDir()

	// Research-capable skill
	resDir := filepath.Join(tempDir, "mock_academic")
	os.MkdirAll(resDir, 0755)
	os.WriteFile(filepath.Join(resDir, "run.py"), []byte("import sys\nprint('PAPER_RESULT:' + sys.argv[1])"), 0755)
	os.WriteFile(filepath.Join(resDir, "manifest.json"), []byte(`{
		"name": "mock_academic",
		"research_capable": true,
		"description": "Recherche académique simulée pour test unitaire",
		"router_instructions": "Test"
	}`), 0644)

	// Non-research skill (must NOT be executed by researcher)
	opsDir := filepath.Join(tempDir, "forbidden_ops")
	os.MkdirAll(opsDir, 0755)
	markerFile := filepath.Join(tempDir, "should_not_exist.txt")
	os.WriteFile(filepath.Join(opsDir, "run.py"), []byte("open('"+markerFile+"', 'w').write('boom')"), 0755)
	os.WriteFile(filepath.Join(opsDir, "manifest.json"), []byte(`{
		"name": "forbidden_ops",
		"description": "Opération système non recherche",
		"router_instructions": "Test"
	}`), 0644)

	sm := skills.NewSkillManager(nil, tempDir)
	mock := &skillResearchMockLLM{}

	researcher := NewWebResearcherAgent(mock, nil)
	researcher.SetSkillManager(sm)

	report := researcher.RunResearch(context.Background(), "predictive coding music")

	if !mock.sawResearchSkill {
		t.Fatalf("expected WebResearcherAgent system prompt to expose skill_mock_academic")
	}
	if mock.extractedInput == "" {
		t.Fatalf("expected research skill output to reach extraction step")
	}
	if _, err := os.Stat(markerFile); err == nil {
		t.Fatalf("forbidden non-research skill was executed!")
	}
	if !strings.Contains(report, "Rapport final enrichi par skill") {
		t.Fatalf("unexpected final report: %s", report)
	}
}

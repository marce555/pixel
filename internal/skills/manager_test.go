package skills

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestExecuteSkill(t *testing.T) {
	// Create a temporary skills directory
	tempDir := t.TempDir()

	// Create a dummy skill
	skillName := "test_skill"
	skillDir := filepath.Join(tempDir, skillName)
	os.MkdirAll(skillDir, 0755)

	// Write run.py
	pythonCode := `import sys
print("Hello from test skill! Query:", sys.argv[1])`
	os.WriteFile(filepath.Join(skillDir, "run.py"), []byte(pythonCode), 0755)

	// Write manifest.json
	manifestJSON := `{"name": "test_skill", "description": "A test skill", "router_instructions": "Utilise ceci."}`
	os.WriteFile(filepath.Join(skillDir, "manifest.json"), []byte(manifestJSON), 0644)

	// Initialize SkillManager
	sm := NewSkillManager(nil, tempDir)

	// Test execution
	result, err := sm.ExecuteSkill(context.Background(), "test_skill", "World")
	if err != nil {
		t.Fatalf("ExecuteSkill failed: %v", err)
	}

	expected := "Hello from test skill! Query: World"
	if result != expected {
		t.Errorf("Expected %q, got %q", expected, result)
	}

	// Test GetSkillsDescriptionForSystemPrompt
	sysPromptDesc := sm.GetSkillsDescriptionForSystemPrompt()
	if sysPromptDesc == "" {
		t.Errorf("Expected non-empty system prompt skills description")
	}
}

func TestResearchCapableSkillsAndStubGuard(t *testing.T) {
	tempDir := t.TempDir()

	// Create one research-capable skill
	researchDir := filepath.Join(tempDir, "academic_radar")
	os.MkdirAll(researchDir, 0755)
	os.WriteFile(filepath.Join(researchDir, "run.py"), []byte("import sys\nprint('Paper found:', sys.argv[1])"), 0755)
	os.WriteFile(filepath.Join(researchDir, "manifest.json"), []byte(`{
		"name": "academic_radar",
		"category": "research",
		"research_capable": true,
		"description": "Recherche académique OpenAlex/arXiv",
		"router_instructions": "Utilise pour chercher des articles scientifiques."
	}`), 0644)

	// Create one non-research skill
	opsDir := filepath.Join(tempDir, "usb_flasher")
	os.MkdirAll(opsDir, 0755)
	os.WriteFile(filepath.Join(opsDir, "run.py"), []byte("print('ops')"), 0755)
	os.WriteFile(filepath.Join(opsDir, "manifest.json"), []byte(`{
		"name": "usb_flasher",
		"description": "Flash USB",
		"router_instructions": "Utilise pour flasher une clé USB."
	}`), 0644)

	sm := NewSkillManager(nil, tempDir)

	if !sm.IsResearchCapable("academic_radar") {
		t.Fatalf("expected academic_radar to be research-capable")
	}
	if sm.IsResearchCapable("usb_flasher") {
		t.Fatalf("expected usb_flasher NOT to be research-capable")
	}

	researchList := sm.ListResearchSkills()
	if len(researchList) != 1 || researchList[0].Name != "academic_radar" {
		t.Fatalf("unexpected research skills list: %+v", researchList)
	}

	ext := sm.GetResearchSkillsPromptExtension()
	if ext == "" || !containsAll(ext, "skill_academic_radar", "OpenAlex/arXiv") {
		t.Fatalf("unexpected research prompt extension: %s", ext)
	}
	if containsAll(ext, "usb_flasher") {
		t.Fatalf("non-research skill leaked into research prompt extension: %s", ext)
	}

	if !isSimulatedStubCode("print('Simulation de navigation headless')") {
		t.Fatalf("expected simulated stub to be rejected")
	}
	if isSimulatedStubCode("import urllib.request\nprint(urllib.request.urlopen('https://example.org').status)") {
		t.Fatalf("expected real script to be accepted")
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) == 0 {
			continue
		}
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

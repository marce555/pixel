package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marce555/pixel/internal/memory"
	"github.com/marce555/pixel/internal/skills"
)

type recordingCyberBroadcaster struct {
	messages []string
}

func (r *recordingCyberBroadcaster) Broadcast(msg string) {
	r.messages = append(r.messages, msg)
}

func TestCyberWatchAgentBaselineAlertAndDedup(t *testing.T) {
	skillsDir := t.TempDir()
	cwDir := filepath.Join(skillsDir, "cyber_watch")
	_ = os.MkdirAll(cwDir, 0755)
	_ = os.WriteFile(filepath.Join(cwDir, "manifest.json"), []byte(`{
		"name": "cyber_watch",
		"category": "research",
		"research_capable": true,
		"description": "Mock cyber watch",
		"router_instructions": "Test"
	}`), 0644)

	stateFile := filepath.Join(skillsDir, "mock_step.txt")
	pyScript := `import json, os, sys
step_file = ` + "`" + stateFile + "`" + `
`
	_ = pyScript
	// Write stateful mock run.py returning baseline -> 1 critical CVE -> same CVE (dedup) -> error
	mockPy := `import json, os
sf = os.environ["MOCK_CYBER_STEP_FILE"]
step = int(open(sf).read().strip()) if os.path.exists(sf) else 0
open(sf, "w").write(str(step + 1))

if step == 0:
    print(json.dumps({
        "endpoint_status": "ok",
        "is_baseline": True,
        "total_fetched": 25,
        "new_count": 25,
        "alert_worthy_count": 5,
        "alert_worthy": [{"id": "kev:CVE-2026-0001", "cve": "CVE-2026-0001", "severity": "CRITICAL", "exploited": True, "title": "Old KEV", "url": "https://nvd.nist.gov/vuln/detail/CVE-2026-0001"}]
    }))
elif step in (1, 2):
    print(json.dumps({
        "endpoint_status": "ok",
        "is_baseline": False,
        "total_fetched": 26,
        "new_count": 1,
        "alert_worthy_count": 1,
        "alert_worthy": [{
            "id": "kev:CVE-2026-88888",
            "cve": "CVE-2026-88888",
            "severity": "CRITICAL",
            "exploited": True,
            "ransomware": True,
            "cvss": 9.8,
            "stack_tags": ["openssh", "linux"],
            "title": "CVE-2026-88888 — OpenSSH Pre-Auth RCE",
            "action": "Mettre à jour OpenSSH immédiatement.",
            "url": "https://nvd.nist.gov/vuln/detail/CVE-2026-88888"
        }]
    }))
else:
    print(json.dumps({"endpoint_status": "error", "is_baseline": False, "alert_worthy": []}))
`
	_ = os.WriteFile(filepath.Join(cwDir, "run.py"), []byte(mockPy), 0755)
	t.Setenv("MOCK_CYBER_STEP_FILE", stateFile)

	sm := skills.NewSkillManager(nil, skillsDir)
	stm := memory.NewSTM(10)
	ts := memory.NewThoughtStream(10)
	hub := &recordingCyberBroadcaster{}

	agent := NewCyberWatchAgent(stm, ts, hub, sm, nil)

	// 1. Baseline -> silent (0 alerts broadcasted!)
	if n := agent.ScanOnce(context.Background()); n != 0 {
		t.Fatalf("expected 0 alerts on baseline, got %d", n)
	}
	if len(hub.messages) != 0 {
		t.Fatalf("baseline must not spam broadcast, got %v", hub.messages)
	}

	// 2. Real-time critical delta -> immediate broadcast + STM entry!
	if n := agent.ScanOnce(context.Background()); n != 1 {
		t.Fatalf("expected 1 alert on new critical CVE, got %d", n)
	}
	if len(hub.messages) != 1 || !strings.Contains(hub.messages[0], "CVE-2026-88888") || !strings.Contains(hub.messages[0], "🚨 [Veille Cyber]") {
		t.Fatalf("unexpected broadcast alert: %v", hub.messages)
	}
	if len(stm.GetMessages()) != 1 {
		t.Fatalf("expected alert injected into STM, got %d messages", len(stm.GetMessages()))
	}

	// 3. Same CVE returned again -> deduplicated in memory (no spam!)
	if n := agent.ScanOnce(context.Background()); n != 0 {
		t.Fatalf("expected 0 alerts on duplicate CVE, got %d", n)
	}
	if len(hub.messages) != 1 {
		t.Fatalf("duplicate CVE should not broadcast again, got %d messages", len(hub.messages))
	}

	// 4. Endpoint failure -> graceful 0 alerts, no panic
	if n := agent.ScanOnce(context.Background()); n != 0 {
		t.Fatalf("expected 0 alerts on endpoint error, got %d", n)
	}
}

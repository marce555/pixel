package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marce555/pixel/internal/llm"
	"github.com/marce555/pixel/internal/memory"
	"github.com/marce555/pixel/internal/resourceagent"
	"github.com/marce555/pixel/internal/skills"
	"github.com/marce555/pixel/internal/timeagent"
)

// CyberVuln mirrors the structured JSON item returned by skills/cyber_watch/run.py --json.
type CyberVuln struct {
	ID         string   `json:"id"`
	CVE        string   `json:"cve"`
	Source     string   `json:"source"`
	Sources    []string `json:"sources"`
	Severity   string   `json:"severity"`
	CVSS       *float64 `json:"cvss"`
	Exploited  bool     `json:"exploited"`
	Ransomware bool     `json:"ransomware"`
	Date       string   `json:"date"`
	Product    string   `json:"product"`
	Title      string   `json:"title"`
	Summary    string   `json:"summary"`
	Action     string   `json:"action"`
	URL        string   `json:"url"`
	StackTags  []string `json:"stack_tags"`
}

type cyberWatchJSON struct {
	EndpointStatus   string      `json:"endpoint_status"`
	IsBaseline       bool        `json:"is_baseline"`
	TotalFetched     int         `json:"total_fetched"`
	NewCount         int         `json:"new_count"`
	AlertWorthyCount int         `json:"alert_worthy_count"`
	AlertWorthy      []CyberVuln `json:"alert_worthy"`
}

// CyberWatchAgent runs a lightweight, strictly non-blocking background cybersecurity monitor.
// It uses ZERO LLM/GPU/NPU inference during polling (pure network I/O via the cyber_watch skill)
// and immediately broadcasts verified critical/high vulnerabilities in real time over EventHub.
type CyberWatchAgent struct {
	stm           *memory.STM
	thoughtStream *memory.ThoughtStream
	eventHub      EventBroadcaster
	skillManager  *skills.SkillManager
	timeAgent     *timeagent.TimeAgent

	interval time.Duration
	enabled  bool

	mu            sync.Mutex
	running       bool
	lastScanTime  time.Time
	alertedIDs    map[string]time.Time
	initialDelay  time.Duration
}

// NewCyberWatchAgent creates a non-blocking real-time cybersecurity watch agent.
// Env configuration:
//   - PIXEL_CYBER_WATCH=on|off (default: on)
//   - PIXEL_CYBER_WATCH_INTERVAL_MIN=15 (default: 15 minutes, minimum 5)
func NewCyberWatchAgent(
	stm *memory.STM,
	thoughtStream *memory.ThoughtStream,
	eventHub EventBroadcaster,
	skillManager *skills.SkillManager,
	timeAgent *timeagent.TimeAgent,
) *CyberWatchAgent {
	enabled := !strings.EqualFold(strings.TrimSpace(os.Getenv("PIXEL_CYBER_WATCH")), "off")
	intervalMins := 15
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("PIXEL_CYBER_WATCH_INTERVAL_MIN"))); err == nil && v >= 5 {
		intervalMins = v
	}
	return &CyberWatchAgent{
		stm:           stm,
		thoughtStream: thoughtStream,
		eventHub:      eventHub,
		skillManager:  skillManager,
		timeAgent:     timeAgent,
		interval:      time.Duration(intervalMins) * time.Minute,
		enabled:       enabled,
		alertedIDs:    make(map[string]time.Time),
		initialDelay:  45 * time.Second,
	}
}

// Start launches the continuous non-blocking monitoring goroutine.
func (c *CyberWatchAgent) Start(ctx context.Context) {
	c.mu.Lock()
	if c.running || !c.enabled {
		c.mu.Unlock()
		if !c.enabled {
			log.Println("[CyberWatchAgent] Désactivé (PIXEL_CYBER_WATCH=off).")
		}
		return
	}
	c.running = true
	c.mu.Unlock()

	go func() {
		log.Printf("[CyberWatchAgent] Veille cybersécurité temps réel démarrée (intervalle : %v, 0%% GPU/NPU).", c.interval)

		// Initial baseline / delta check shortly after boot (non-blocking)
		select {
		case <-ctx.Done():
			return
		case <-time.After(c.initialDelay):
			if !resourceagent.IsDJStudioActive() {
				c.ScanOnce(ctx)
			}
		}

		ticker := time.NewTicker(1 * time.Minute)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				log.Println("[CyberWatchAgent] Arrêt de la veille cybersécurité.")
				return
			case <-ticker.C:
				if resourceagent.IsDJStudioActive() {
					continue
				}
				c.mu.Lock()
				elapsed := time.Since(c.lastScanTime)
				c.mu.Unlock()
				if elapsed < c.interval {
					continue
				}
				c.ScanOnce(ctx)
			}
		}
	}()
}

// ScanOnce runs one non-blocking differential check via skills/cyber_watch and broadcasts real-time alerts
// only for newly discovered critical or stack-relevant high vulnerabilities.
func (c *CyberWatchAgent) ScanOnce(ctx context.Context) int {
	c.mu.Lock()
	c.lastScanTime = time.Now()
	c.mu.Unlock()

	if c.skillManager == nil {
		return 0
	}

	scanCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	raw, err := c.skillManager.ExecuteSkill(scanCtx, "cyber_watch", "delta --json --top 8")
	if err != nil {
		log.Printf("[CyberWatchAgent] Échec temporaire du scan (non bloquant) : %v", err)
		return 0
	}

	var payload cyberWatchJSON
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		log.Printf("[CyberWatchAgent] JSON cyber_watch illisible : %v", err)
		return 0
	}

	if payload.EndpointStatus != "ok" {
		log.Printf("[CyberWatchAgent] Sources cyber temporairement indisponibles (endpoint_status=%s).", payload.EndpointStatus)
		return 0
	}

	if payload.IsBaseline {
		log.Printf("[CyberWatchAgent] Baseline cybersécurité initialisée (%d failles indexées). Veille temps réel active.", payload.TotalFetched)
		return 0
	}

	if len(payload.AlertWorthy) == 0 {
		return 0
	}

	// Déduplication en mémoire pour ne jamais alerter deux fois sur la même CVE
	var toAlert []CyberVuln
	now := time.Now()
	c.mu.Lock()
	for _, v := range payload.AlertWorthy {
		key := v.CVE
		if key == "" {
			key = v.ID
		}
		if prev, seen := c.alertedIDs[key]; seen && now.Sub(prev) < 24*time.Hour {
			continue
		}
		c.alertedIDs[key] = now
		toAlert = append(toAlert, v)
	}
	c.mu.Unlock()

	if len(toAlert) == 0 {
		return 0
	}

	alertMsg := formatCyberAlertMessage(toAlert)
	log.Printf("[CyberWatchAgent] 🚨 ALERTE CYBER TEMPS RÉEL (%d faille(s)) : %s", len(toAlert), alertMsg)

	if c.thoughtStream != nil {
		c.thoughtStream.AddThought(alertMsg, nil)
	}
	if c.stm != nil {
		c.stm.AddMessage(llm.Message{
			Role:      llm.RoleAssistant,
			Content:   alertMsg,
			Timestamp: now,
		})
		if androidSTM := c.stm.ForDevice("android"); androidSTM != nil {
			androidSTM.AddMessage(llm.Message{
				Role:      llm.RoleAssistant,
				Content:   alertMsg,
				Timestamp: now,
			})
		}
	}

	// Respecter le sommeil nocturne pour les avis HIGH non-exploités ; les failles exploitées/CRITICAL passent toujours (ou silence si nuit ?).
	isNight := c.timeAgent != nil && c.timeAgent.ShouldSleep()
	hasExploitedOrCrit := false
	for _, v := range toAlert {
		if v.Exploited || strings.EqualFold(v.Severity, "CRITICAL") {
			hasExploitedOrCrit = true
			break
		}
	}

	if c.eventHub != nil && (!isNight || hasExploitedOrCrit) {
		c.eventHub.Broadcast(alertMsg)
	}

	return len(toAlert)
}

func formatCyberAlertMessage(vulns []CyberVuln) string {
	if len(vulns) == 1 {
		v := vulns[0]
		flags := []string{v.Severity}
		if v.Exploited {
			flags = append(flags, "exploitée activement")
		}
		if v.Ransomware {
			flags = append(flags, "ransomware")
		}
		if v.CVSS != nil && *v.CVSS > 0 {
			flags = append(flags, fmt.Sprintf("CVSS %.1f", *v.CVSS))
		}
		stackNote := ""
		if len(v.StackTags) > 0 {
			stackNote = fmt.Sprintf(" [Stack : %s]", strings.Join(v.StackTags, ", "))
		}
		actionNote := ""
		if strings.TrimSpace(v.Action) != "" {
			actionNote = " Action : " + strings.TrimSpace(v.Action)
		}
		return fmt.Sprintf("🚨 [Veille Cyber] Nouvelle faille (%s)%s — %s.%s (%s)",
			strings.Join(flags, ", "), stackNote, v.Title, actionNote, v.URL)
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("🚨 [Veille Cyber] %d nouvelles failles critiques détectées :\n", len(vulns)))
	maxShow := 3
	if len(vulns) < maxShow {
		maxShow = len(vulns)
	}
	for i := 0; i < maxShow; i++ {
		v := vulns[i]
		tag := v.Severity
		if v.Exploited {
			tag += " · EXPLOITÉE"
		}
		sb.WriteString(fmt.Sprintf("- [%s] %s (%s)\n", tag, v.Title, v.URL))
	}
	if len(vulns) > maxShow {
		sb.WriteString(fmt.Sprintf("(+%d autre(s) — demande-moi un bilan cybersécurité pour le détail)", len(vulns)-maxShow))
	}
	return strings.TrimSpace(sb.String())
}

package resourceagent

import (
	"log"
	"sync"
	"time"
)

// DefaultDJStudioLease is how long DJ Studio Focus Mode stays active after the last heartbeat.
const DefaultDJStudioLease = 55 * time.Second

// DJStudioFocusStatus summarizes whether Pixel background agents are suspended for DJ Studio.
type DJStudioFocusStatus struct {
	Active       bool     `json:"active"`
	ExpiresInSec int      `json:"expires_in_sec"`
	PausedAgents []string `json:"paused_agents"`
}

var (
	djModeMu          sync.Mutex
	djModeActive      bool
	djModeExpiresAt   time.Time
	djModeEnterHooks  []func()
	djModeExitHooks   []func()
	djModeWatchTicker bool
)

var djPausedAgentsList = []string{
	"CuriosityAgent (recherches & rédaction autonome)",
	"VisionAgent (caméra & inférence vision GPU)",
	"SleepManager (consolidation mémoire)",
	"GmailAgent (relevé e-mails périodique)",
	"ServerMonitorAgent (surveillance SSH)",
	"Scheduler (tâches de fond LLM/articles/recherches)",
}

// RegisterOnDJStudioEnter registers a callback executed immediately when DJ Studio Focus Mode activates.
func RegisterOnDJStudioEnter(fn func()) {
	if fn == nil {
		return
	}
	djModeMu.Lock()
	djModeEnterHooks = append(djModeEnterHooks, fn)
	djModeMu.Unlock()
}

// RegisterOnDJStudioExit registers a callback executed when DJ Studio Focus Mode ends.
func RegisterOnDJStudioExit(fn func()) {
	if fn == nil {
		return
	}
	djModeMu.Lock()
	djModeExitHooks = append(djModeExitHooks, fn)
	djModeMu.Unlock()
}

func startDJModeWatcherLocked() {
	if djModeWatchTicker {
		return
	}
	djModeWatchTicker = true
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			var exitHooks []func()
			djModeMu.Lock()
			if djModeActive && !djModeExpiresAt.IsZero() && time.Now().After(djModeExpiresAt) {
				djModeActive = false
				djModeExpiresAt = time.Time{}
				exitHooks = append([]func(){}, djModeExitHooks...)
				log.Println("[DJMode] Studio DJ fermé ou inactif (lease expiré) — reprise normale des tâches d'arrière-plan de Pixel.")
			}
			djModeMu.Unlock()
			for _, fn := range exitHooks {
				fn()
			}
		}
	}()
}

// SetDJStudioActive updates DJ Studio Focus Mode. When active=true, extends the lease by ttl
// (default 55s) and triggers enter hooks if transitioning from inactive -> active.
// When active=false, immediately ends Focus Mode and triggers exit hooks.
func SetDJStudioActive(active bool, ttl time.Duration) (transitioned bool, nowActive bool) {
	if ttl <= 0 {
		ttl = DefaultDJStudioLease
	}
	var enterHooks []func()
	var exitHooks []func()

	djModeMu.Lock()
	startDJModeWatcherLocked()
	wasActive := djModeActive && (djModeExpiresAt.IsZero() || time.Now().Before(djModeExpiresAt))

	if active {
		djModeActive = true
		djModeExpiresAt = time.Now().Add(ttl)
		if !wasActive {
			transitioned = true
			enterHooks = append([]func(){}, djModeEnterHooks...)
			log.Println("[DJMode] 🎛 Pixel DJ Studio actif — suspension immédiate des agents d'arrière-plan (CPU/GPU libérés).")
		}
		nowActive = true
	} else {
		djModeActive = false
		djModeExpiresAt = time.Time{}
		if wasActive {
			transitioned = true
			exitHooks = append([]func(){}, djModeExitHooks...)
			log.Println("[DJMode] Studio DJ fermé — reprise normale des tâches d'arrière-plan de Pixel.")
		}
		nowActive = false
	}
	djModeMu.Unlock()

	for _, fn := range enterHooks {
		fn()
	}
	for _, fn := range exitHooks {
		fn()
	}
	return transitioned, nowActive
}

// IsDJStudioActive returns true while Pixel DJ Studio has an active focus lease.
func IsDJStudioActive() bool {
	djModeMu.Lock()
	defer djModeMu.Unlock()
	if !djModeActive {
		return false
	}
	if !djModeExpiresAt.IsZero() && time.Now().After(djModeExpiresAt) {
		djModeActive = false
		djModeExpiresAt = time.Time{}
		return false
	}
	return true
}

// GetDJStudioStatus returns current Focus Mode status and remaining lease seconds.
func GetDJStudioStatus() DJStudioFocusStatus {
	djModeMu.Lock()
	defer djModeMu.Unlock()
	if !djModeActive || (!djModeExpiresAt.IsZero() && time.Now().After(djModeExpiresAt)) {
		djModeActive = false
		djModeExpiresAt = time.Time{}
		return DJStudioFocusStatus{Active: false, ExpiresInSec: 0, PausedAgents: nil}
	}
	rem := int(time.Until(djModeExpiresAt).Seconds())
	if rem < 0 {
		rem = 0
	}
	return DJStudioFocusStatus{
		Active:       true,
		ExpiresInSec: rem,
		PausedAgents: append([]string(nil), djPausedAgentsList...),
	}
}

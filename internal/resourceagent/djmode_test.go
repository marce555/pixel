package resourceagent

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestDJStudioFocusModeLifecycle(t *testing.T) {
	// Ensure clean state
	SetDJStudioActive(false, 0)

	var entered atomic.Int32
	var exited atomic.Int32
	RegisterOnDJStudioEnter(func() { entered.Add(1) })
	RegisterOnDJStudioExit(func() { exited.Add(1) })

	if IsDJStudioActive() {
		t.Fatalf("expected inactive initially")
	}

	// Activate
	changed, active := SetDJStudioActive(true, 2*time.Second)
	if !changed || !active || !IsDJStudioActive() {
		t.Fatalf("expected transition to active, got changed=%v active=%v", changed, active)
	}
	if entered.Load() != 1 {
		t.Fatalf("expected enter hook called once, got %d", entered.Load())
	}

	// Renew heartbeat -> should NOT re-fire enter hook
	changed2, active2 := SetDJStudioActive(true, 2*time.Second)
	if changed2 || !active2 {
		t.Fatalf("expected no transition on renewal, got changed=%v active=%v", changed2, active2)
	}
	if entered.Load() != 1 {
		t.Fatalf("expected enter hook still 1, got %d", entered.Load())
	}

	st := GetDJStudioStatus()
	if !st.Active || len(st.PausedAgents) == 0 {
		t.Fatalf("unexpected status: %+v", st)
	}

	// Deactivate explicitly
	changed3, active3 := SetDJStudioActive(false, 0)
	if !changed3 || active3 || IsDJStudioActive() {
		t.Fatalf("expected transition to inactive, got changed=%v active=%v", changed3, active3)
	}
	if exited.Load() != 1 {
		t.Fatalf("expected exit hook called once, got %d", exited.Load())
	}

	// Test TTL auto-expiration
	SetDJStudioActive(true, 40*time.Millisecond)
	time.Sleep(60 * time.Millisecond)
	if IsDJStudioActive() {
		t.Fatalf("expected focus mode to expire after TTL")
	}
}

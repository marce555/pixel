package deltatracker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const sampleAtomDay1 = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:arxiv="http://arxiv.org/schemas/atom">
  <entry>
    <id>http://arxiv.org/abs/2612.10001v1</id>
    <published>2026-12-07T08:00:00Z</published>
    <updated>2026-12-07T08:00:00Z</updated>
    <title>Sparse KV Attention Error Bounds</title>
    <summary>Initial abstract about sparse KV caches.</summary>
    <author><name>Alice Dupont</name></author>
    <author><name>Bob Martin</name></author>
    <arxiv:primary_category term="cs.LG"/>
  </entry>
</feed>`

const sampleAtomDay2 = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:arxiv="http://arxiv.org/schemas/atom">
  <entry>
    <id>http://arxiv.org/abs/2612.10002v1</id>
    <published>2026-12-08T09:00:00Z</published>
    <updated>2026-12-08T09:00:00Z</updated>
    <title>External Refutation in Autonomous Agents</title>
    <summary>Brand new paper published today.</summary>
    <author><name>Claire Moreau</name></author>
    <arxiv:primary_category term="cs.AI"/>
  </entry>
  <entry>
    <id>http://arxiv.org/abs/2612.10001v1</id>
    <published>2026-12-07T08:00:00Z</published>
    <updated>2026-12-08T10:00:00Z</updated>
    <title>Sparse KV Attention Error Bounds</title>
    <summary>Revised abstract with tighter error bounds.</summary>
    <author><name>Alice Dupont</name></author>
    <author><name>Bob Martin</name></author>
    <arxiv:primary_category term="cs.LG"/>
  </entry>
</feed>`

func TestDeltaTrackerStrictSchemaAndComputeDelta(t *testing.T) {
	payload := sampleAtomDay1
	statusCode := http.StatusOK
	delay := time.Duration(0)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delay > 0 {
			time.Sleep(delay)
		}
		w.WriteHeader(statusCode)
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()

	tracker := NewTracker(t.TempDir())
	tracker.SetArxivBaseURL(srv.URL)
	day1 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tracker.SetNowFunc(func() time.Time { return day1 })

	// 1. Baseline snapshot
	snap1, rep1, err := tracker.FetchAndComputeDelta(context.Background(), "arxiv", "sparse attention", 10)
	if err != nil {
		t.Fatalf("pass 1 failed: %v", err)
	}
	if !snap1.DeltaBaseline || snap1.EndpointStatus != StatusOK || snap1.ResultsCount != 1 {
		t.Fatalf("unexpected baseline snapshot: %+v", snap1)
	}
	if !strings.HasPrefix(snap1.QueryID, "arxiv_") || len(snap1.RawResponseSHA256) != 64 || len(snap1.Entries[0].AbstractSHA256) != 64 {
		t.Fatalf("schema hashes invalid: %+v", snap1)
	}
	if !rep1.IsBaseline || len(rep1.Added) != 1 {
		t.Fatalf("unexpected baseline report: %+v", rep1)
	}

	// Verify strict JSON fields serialize cleanly
	rawJSON, _ := json.Marshal(snap1)
	for _, field := range []string{`"query_id"`, `"endpoint_status"`, `"raw_response_sha256"`, `"results_count"`, `"arxiv_id"`, `"abstract_sha256"`, `"delta_baseline"`} {
		if !strings.Contains(string(rawJSON), field) {
			t.Fatalf("missing required JSON field %s in %s", field, string(rawJSON))
		}
	}

	// 2. Identical response -> raw_response_sha256 short-circuit -> unchanged
	_, rep2, err := tracker.FetchAndComputeDelta(context.Background(), "arxiv", "sparse attention", 10)
	if err != nil {
		t.Fatalf("pass 2 failed: %v", err)
	}
	if !rep2.Comparable || !rep2.Unchanged || len(rep2.Added) != 0 || len(rep2.Modified) != 0 {
		t.Fatalf("expected unchanged delta on pass 2, got %+v", rep2)
	}

	// 3. Simulated timeout -> endpoint_status == timeout, Comparable == false, baseline preserved!
	statusCode = http.StatusGatewayTimeout
	snapTimeout, repTimeout, err := tracker.FetchAndComputeDelta(context.Background(), "arxiv", "sparse attention", 10)
	if err != nil {
		t.Fatalf("timeout pass returned unexpected error: %v", err)
	}
	if snapTimeout.EndpointStatus != StatusTimeout || snapTimeout.ResultsCount != 0 {
		t.Fatalf("expected timeout status with 0 results, got %+v", snapTimeout)
	}
	if repTimeout.Comparable {
		t.Fatalf("timeout delta MUST NOT be comparable")
	}

	// 4. Day 2 recovers -> compares against Day 1 valid baseline (NOT the timeout!) and detects 1 add + 1 modification!
	statusCode = http.StatusOK
	payload = sampleAtomDay2
	day2 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tracker.SetNowFunc(func() time.Time { return day2 })

	snap2, rep3, err := tracker.FetchAndComputeDelta(context.Background(), "arxiv", "sparse attention", 10)
	if err != nil {
		t.Fatalf("day 2 failed: %v", err)
	}
	if snap2.DeltaBaseline {
		t.Fatalf("day 2 should not be baseline")
	}
	if !rep3.Comparable || rep3.Unchanged {
		t.Fatalf("expected comparable changed delta, got %+v", rep3)
	}
	if len(rep3.Added) != 1 || rep3.Added[0].ArxivID != "2612.10002v1" {
		t.Fatalf("expected 1 added entry 2612.10002v1, got %+v", rep3.Added)
	}
	if len(rep3.Modified) != 1 || rep3.Modified[0].ArxivID != "2612.10001v1" {
		t.Fatalf("expected 1 modified entry 2612.10001v1, got %+v", rep3.Modified)
	}
}

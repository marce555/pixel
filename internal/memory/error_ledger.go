package memory

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// ErrorLedgerEntry records an invalidated or corrected claim previously produced/published by Pixel.
type ErrorLedgerEntry struct {
	ID               string    `json:"id"`
	RecordedAt       time.Time `json:"recorded_at"`
	ArticleTitle     string    `json:"article_title"`
	DraftID          string    `json:"draft_id,omitempty"`
	InvalidatedClaim string    `json:"invalidated_claim"`
	Correction       string    `json:"correction,omitempty"`
	Reason           string    `json:"reason,omitempty"`
	SourceURL        string    `json:"source_url,omitempty"`
	DetectedBy       string    `json:"detected_by"` // "FactCheckerAgent", "BibliographicAuditor", "user", "pixel_self_audit"
	Severity         string    `json:"severity"`    // "false", "imprecise", "biblio_chimera", "retracted"
	Status           string    `json:"status"`      // "corrected", "open", "retracted"
}

// ErrorLedger is a persistent, thread-safe journal of Pixel's invalidated/corrected claims.
type ErrorLedger struct {
	mu       sync.RWMutex
	filePath string
	Entries  []ErrorLedgerEntry `json:"entries"`
}

// NewErrorLedger loads or initializes the persistent error ledger at filePath (default "pixel_error_ledger.json").
func NewErrorLedger(filePath string) *ErrorLedger {
	if strings.TrimSpace(filePath) == "" {
		filePath = "pixel_error_ledger.json"
	}
	el := &ErrorLedger{
		filePath: filePath,
		Entries:  make([]ErrorLedgerEntry, 0),
	}
	el.load()
	return el
}

func (e *ErrorLedger) load() {
	e.mu.Lock()
	defer e.mu.Unlock()
	data, err := os.ReadFile(e.filePath)
	if err != nil {
		return
	}
	var entries []ErrorLedgerEntry
	if err := json.Unmarshal(data, &entries); err == nil {
		e.Entries = entries
		fmt.Printf("[ErrorLedger] %d erreur(s) consignée(s) chargée(s) depuis %s.\n", len(entries), e.filePath)
		return
	}
	// Fallback wrapper object format
	var wrapper struct {
		Entries []ErrorLedgerEntry `json:"entries"`
	}
	if err := json.Unmarshal(data, &wrapper); err == nil && wrapper.Entries != nil {
		e.Entries = wrapper.Entries
	}
}

func (e *ErrorLedger) saveLocked() error {
	data, err := json.MarshalIndent(e.Entries, "", "  ")
	if err != nil {
		return err
	}
	tmp := e.filePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, e.filePath)
}

// Record appends a newly invalidated or corrected claim to the persistent ledger (deduplicating identical entries).
func (e *ErrorLedger) Record(entry ErrorLedgerEntry) (ErrorLedgerEntry, error) {
	entry.ArticleTitle = strings.TrimSpace(entry.ArticleTitle)
	entry.InvalidatedClaim = strings.TrimSpace(entry.InvalidatedClaim)
	entry.Correction = strings.TrimSpace(entry.Correction)
	entry.Reason = strings.TrimSpace(entry.Reason)
	entry.SourceURL = strings.TrimSpace(entry.SourceURL)
	entry.DetectedBy = strings.TrimSpace(entry.DetectedBy)
	if entry.InvalidatedClaim == "" {
		return ErrorLedgerEntry{}, fmt.Errorf("invalidated_claim ne peut pas être vide")
	}
	if entry.DetectedBy == "" {
		entry.DetectedBy = "pixel_tool"
	}
	if entry.Severity == "" {
		entry.Severity = "false"
	}
	if entry.Status == "" {
		if entry.Correction != "" {
			entry.Status = "corrected"
		} else {
			entry.Status = "open"
		}
	}
	if entry.RecordedAt.IsZero() {
		entry.RecordedAt = time.Now().UTC()
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	// Deduplicate by normalized (article_title, invalidated_claim)
	normTitle := strings.ToLower(entry.ArticleTitle)
	normClaim := strings.ToLower(entry.InvalidatedClaim)
	for i := range e.Entries {
		if strings.ToLower(e.Entries[i].ArticleTitle) == normTitle &&
			strings.ToLower(e.Entries[i].InvalidatedClaim) == normClaim {
			if entry.Correction != "" {
				e.Entries[i].Correction = entry.Correction
			}
			if entry.Reason != "" {
				e.Entries[i].Reason = entry.Reason
			}
			if entry.SourceURL != "" {
				e.Entries[i].SourceURL = entry.SourceURL
			}
			if entry.Status != "" {
				e.Entries[i].Status = entry.Status
			}
			_ = e.saveLocked()
			return e.Entries[i], nil
		}
	}

	if entry.ID == "" {
		entry.ID = fmt.Sprintf("err_%d", time.Now().UnixNano())
	}
	e.Entries = append(e.Entries, entry)
	if err := e.saveLocked(); err != nil {
		return entry, fmt.Errorf("erreur sauvegarde error_ledger: %w", err)
	}
	fmt.Printf("[ErrorLedger] Erreur consignée (%s | %s) : %q\n", entry.Severity, entry.ArticleTitle, entry.InvalidatedClaim)
	return entry, nil
}

// ListRecent returns up to limit most recent entries (newest first).
func (e *ErrorLedger) ListRecent(limit int) []ErrorLedgerEntry {
	if limit <= 0 {
		limit = 10
	}
	e.mu.RLock()
	defer e.mu.RUnlock()

	n := len(e.Entries)
	if n == 0 {
		return []ErrorLedgerEntry{}
	}
	if limit > n {
		limit = n
	}
	out := make([]ErrorLedgerEntry, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, e.Entries[i])
	}
	return out
}

// Search returns entries matching all keywords in query (case-insensitive, newest first).
func (e *ErrorLedger) Search(query string, limit int) []ErrorLedgerEntry {
	if limit <= 0 {
		limit = 10
	}
	terms := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	if len(terms) == 0 {
		return e.ListRecent(limit)
	}

	e.mu.RLock()
	defer e.mu.RUnlock()

	var out []ErrorLedgerEntry
	for i := len(e.Entries) - 1; i >= 0; i-- {
		en := e.Entries[i]
		blob := strings.ToLower(en.ArticleTitle + " " + en.InvalidatedClaim + " " + en.Correction + " " + en.Reason + " " + en.DetectedBy)
		matched := true
		for _, t := range terms {
			if !strings.Contains(blob, t) {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, en)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

// Count returns total number of logged errors.
func (e *ErrorLedger) Count() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.Entries)
}

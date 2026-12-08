package memory

import (
	"path/filepath"
	"testing"
)

func TestErrorLedgerPersistenceDedupAndSearch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "error_ledger.json")
	el := NewErrorLedger(path)

	e1, err := el.Record(ErrorLedgerEntry{
		ArticleTitle:     "Les iPSC en 2026",
		InvalidatedClaim: "Les iPSC humaines ont été découvertes en 2014 par Yamanaka et Thomson ensemble.",
		Correction:       "Découvertes indépendamment en 2007 (Takahashi/Yamanaka dans Cell ; Yu/Thomson dans Science).",
		Reason:           "Chimère bibliographique + date erronée",
		SourceURL:        "https://doi.org/10.1016/j.cell.2007.11.019",
		DetectedBy:       "FactCheckerAgent",
		Severity:         "false",
	})
	if err != nil {
		t.Fatalf("Record failed: %v", err)
	}
	if e1.ID == "" || e1.Status != "corrected" {
		t.Fatalf("unexpected entry: %+v", e1)
	}

	// Duplicate should update in-place, not create a second entry
	_, err = el.Record(ErrorLedgerEntry{
		ArticleTitle:     "Les iPSC en 2026",
		InvalidatedClaim: "Les iPSC humaines ont été découvertes en 2014 par Yamanaka et Thomson ensemble.",
		Correction:       "Découvertes indépendamment en 2007.",
		DetectedBy:       "BibliographicAuditor",
	})
	if err != nil {
		t.Fatalf("dedup Record failed: %v", err)
	}
	if el.Count() != 1 {
		t.Fatalf("expected 1 entry after dedup, got %d", el.Count())
	}

	// Reload from disk
	el2 := NewErrorLedger(path)
	if el2.Count() != 1 {
		t.Fatalf("expected 1 entry after reload, got %d", el2.Count())
	}
	found := el2.Search("Yamanaka 2007", 5)
	if len(found) != 1 || found[0].ArticleTitle != "Les iPSC en 2026" {
		t.Fatalf("unexpected search result: %+v", found)
	}
}

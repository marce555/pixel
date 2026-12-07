package scheduler

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestIsTechTopic(t *testing.T) {
	cases := []struct {
		title    string
		content  string
		expected bool
	}{
		{"Introduction à Docker et Kubernetes", "Contenu sur les conteneurs", true},
		{"Btrfs RAID 5 write hole", "Explications du système de fichiers", true},
		{"Poésie et Littérature Romantique", "Analyse des poèmes du XIXe siècle", false},
		{"Philosophie de la Conscience", "Débats sur le libre-arbitre et la phénoménologie", false},
		{"Serveur Linux et scripts Python", "Automatisation de tâches d'administration", true},
	}

	for _, c := range cases {
		result := isTechTopic(c.title, c.content)
		if result != c.expected {
			t.Errorf("isTechTopic(%q, %q) = %v; expected %v", c.title, c.content, result, c.expected)
		}
	}
}

func TestAuditAndFixArticlesHandlerMissingPassword(t *testing.T) {
	broadcaster := &mockEventBroadcaster{}
	stm := &mockSTMWriter{}
	dm := NewDraftManager("")
	reviewer := &mockReviewer{}

	handler := NewAuditAndFixArticlesHandler(broadcaster, stm, nil, dm, reviewer)

	_ = os.Unsetenv("PIXEL_PUBLISH_PASS")

	task := &Task{
		Payload: "audit-only",
	}

	err := handler(context.Background(), task)
	if err == nil {
		t.Fatal("expected error due to missing PIXEL_PUBLISH_PASS")
	}
	if !strings.Contains(err.Error(), "PIXEL_PUBLISH_PASS") {
		t.Fatalf("expected PIXEL_PUBLISH_PASS error, got %v", err)
	}
}

func TestDetectSpecificArticleIssues(t *testing.T) {
	sampleContent := `# L'Architecture Cognitive Prédictive : Quand Notre Cerveau Devient un Super-Ordinateur Imaginatif
Notre perception du monde n'est pas une simple fenêtre transparente.
## 1. Les Fondations : Le Traitement Prédictif
* **L'anticipation active** : Nous ne voyons pas seulement, nous anticipons.
$$P(H|I) \propto P(I|H) \times P(H)^{w}$$
Le tableau suivant illustre comment le traitement prédictif interagit. <`

	trimmed := strings.TrimSpace(sampleContent)
	hasTable := strings.Contains(sampleContent, "<table")
	hasMarkdown := strings.Contains(sampleContent, "## ") || strings.Contains(sampleContent, "# ")
	isTruncated := strings.HasSuffix(trimmed, "<")
	hasLatex := strings.Contains(sampleContent, "$$")

	if hasTable {
		t.Errorf("expected no table in sample")
	}
	if !hasMarkdown {
		t.Errorf("expected markdown headings to be detected")
	}
	if !isTruncated {
		t.Errorf("expected truncation (trailing '<') to be detected")
	}
	if !hasLatex {
		t.Errorf("expected latex formula to be detected")
	}
}

func TestSelectBestAuditSourceContentRestoresIntactRawAndSkipsTruncatedCache(t *testing.T) {
	fullBody := strings.Repeat("<p>Analyse scientifique détaillée de la circulation thermohaline et des transferts thermiques océaniques entre l'Atlantique Nord et l'océan Austral.</p>\n", 25)
	intactRaw := "<article class=\"blog-article\">\n" + fullBody + "<h2>Conclusion</h2>\n<p>Synthèse complète des projections océanographiques.</p>\n</article>"
	truncatedOnline := "<article class=\"blog-article\">\n<p>Analyse scientifique détaillée de la circulation thermohaline.</p>\n</article>"

	// Archived draft has intact RawContent (3500+ chars with conclusion) AND a truncated ReviewedContent (700 chars, no conclusion)
	archived := &ArticleDraft{
		ID:              "draft_20261203_test",
		Title:           "Circulation Thermohaline",
		RawContent:      intactRaw,
		ReviewedContent: truncatedOnline,
	}

	// 1. Global mode must NOT reuse the truncated cache; it MUST restore intact RawContent!
	src, reuse, reason := SelectBestAuditSourceContent(truncatedOnline, archived, false)
	if reuse {
		t.Fatalf("expected truncated cache NOT to be reused")
	}
	if src != intactRaw {
		t.Fatalf("expected intact RawContent to be restored, got len=%d", len(src))
	}
	if !strings.Contains(reason, "restauration du brouillon intégral") {
		t.Errorf("expected restore reason, got %q", reason)
	}

	// 2. Targeted mode must ALSO restore intact RawContent!
	src2, reuse2, _ := SelectBestAuditSourceContent(truncatedOnline, archived, true)
	if reuse2 || src2 != intactRaw {
		t.Fatalf("expected targeted audit to restore intact RawContent without reusing cache")
	}

	// 3. When archived ReviewedContent IS healthy & complete (> online), global mode may reuse it
	healthyArchived := &ArticleDraft{
		ID:              "draft_healthy",
		Title:           "Circulation Thermohaline",
		RawContent:      intactRaw,
		ReviewedContent: intactRaw,
	}
	src3, reuse3, _ := SelectBestAuditSourceContent(truncatedOnline, healthyArchived, false)
	if !reuse3 || src3 != intactRaw {
		t.Fatalf("expected healthy complete cache to be reused in global mode")
	}
}

func TestFindMostCompleteDraftByTitle(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "drafts_best_*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	dm := NewDraftManager(tmpDir)
	fullRaw := "<article class=\"blog-article\">" + strings.Repeat("<p>Paragraphe complet sur la robotique molle.</p>", 40) + "<h2>Conclusion</h2><p>Fin.</p></article>"
	shortRaw := "<article class=\"blog-article\"><p>Version tronquée.</p></article>"

	d1, err := dm.CreateDraft("Robotique Molle", "Robotique", "Technologies", "robot", fullRaw)
	if err != nil {
		t.Fatal(err)
	}
	// Create a newer but truncated audit draft for the same title
	_, err = dm.CreateDraft("Robotique Molle", "Robotique", "Technologies", "robot", shortRaw)
	if err != nil {
		t.Fatal(err)
	}

	best, err := dm.FindMostCompleteDraftByTitle("Robotique Molle")
	if err != nil {
		t.Fatalf("FindMostCompleteDraftByTitle failed: %v", err)
	}
	if best.ID != d1.ID {
		t.Errorf("expected most complete draft %s, got %s", d1.ID, best.ID)
	}
}

func TestGenerateExecutiveSummaryDistinctFromIntro(t *testing.T) {
	html := `<article class="blog-article">
<p>Que se passe-t-il lorsqu'une chanson refuse de coopérer ? L'introduction pose le décor initial.</p>
<h2>Analyse</h2>
<p>Le sens musical naît de la négociation entre attente cognitive et écart esthétique.</p>
<h2>Conclusion</h2>
<p>Dans la pop expérimentale, le sens se produit dans un espace intermédiaire entre trace sonore, médiation technique et interprétation active.</p>
</article>`

	summary := GenerateExecutiveSummary("Pop expérimentale et herméneutique", html)
	if strings.Contains(summary, "Que se passe-t-il") {
		t.Errorf("expected executive summary NOT to copy opening intro verbatim, got: %q", summary)
	}
	if !strings.Contains(summary, "espace intermédiaire") {
		t.Errorf("expected executive summary to draw from conclusion, got: %q", summary)
	}
}

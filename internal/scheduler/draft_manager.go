package scheduler

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type DraftStatus string

const (
	DraftStatusDraft      DraftStatus = "draft"
	DraftStatusInReview   DraftStatus = "in_review"
	DraftStatusValidated  DraftStatus = "validated"
	DraftStatusPublishing DraftStatus = "publishing"
	DraftStatusPublished  DraftStatus = "published"
	DraftStatusFailed     DraftStatus = "failed"

	// Statuts du cycle de vérification factuelle indépendant
	DraftStatusFactChecking      DraftStatus = "fact_checking"
	DraftStatusFactChecked       DraftStatus = "fact_checked"
	DraftStatusRejectedFactCheck DraftStatus = "rejected_factcheck"
)

// Verdicts possibles pour une affirmation vérifiée.
const (
	ClaimConfirmed    = "confirmé"
	ClaimImprecise    = "imprécis"
	ClaimUnverifiable = "non vérifiable"
	ClaimFalse        = "faux"
)

// Verdicts globaux du vérificateur factuel.
const (
	FactCheckValidated = "VALIDÉ"
	FactCheckCorrected = "CORRIGÉ"
	FactCheckRejected  = "REJETÉ"
	FactCheckSkipped   = "NON EFFECTUÉ"
)

// ClaimVerdict is the fact-checker's verdict on a single verifiable claim of an article.
type ClaimVerdict struct {
	Claim       string `json:"claim"`
	Excerpt     string `json:"excerpt,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Verdict     string `json:"verdict"`
	Evidence    string `json:"evidence,omitempty"`
	SourceURL   string `json:"source_url,omitempty"`
	Correction  string `json:"correction,omitempty"`
	Applied     bool   `json:"applied"`
	IsReference bool   `json:"is_reference,omitempty"`
}

// FactCheckReport summarizes the independent fact-checking cycle on an article.
type FactCheckReport struct {
	Verdict        string         `json:"verdict"`
	Model          string         `json:"model"`
	Claims         []ClaimVerdict `json:"claims"`
	Confirmed      int            `json:"confirmed"`
	Imprecise      int            `json:"imprecise"`
	Unverifiable   int            `json:"unverifiable"`
	False          int            `json:"false"`
	Corrections    int            `json:"corrections"`
	RemovedRefs    int            `json:"removed_refs"`
	SourcesVisited []string       `json:"sources_visited,omitempty"`
	Summary        string         `json:"summary,omitempty"`
	Warnings       []string       `json:"warnings,omitempty"`
	CheckedAt      time.Time      `json:"checked_at"`
}

// WasAdjusted reports whether the fact-checker had to modify Pixel's statements.
func (r *FactCheckReport) WasAdjusted() bool {
	return r != nil && (r.Corrections > 0 || r.RemovedRefs > 0)
}

// ArticleDraft represents an article stored in the persistent temporary cache.
type ArticleDraft struct {
	ID                 string                    `json:"id"`
	Title              string                    `json:"title"`
	Topic              string                    `json:"topic"`
	Category           string                    `json:"category"`
	Keywords           string                    `json:"keywords"`
	RawContent         string                    `json:"raw_content"`
	ReviewedContent    string                    `json:"reviewed_content,omitempty"`
	ReviewNotes        string                    `json:"review_notes,omitempty"`
	FactCheckedContent string                    `json:"fact_checked_content,omitempty"`
	FactCheck          *FactCheckReport          `json:"fact_check,omitempty"`
	BiblioAudit        *BibliographicAuditReport `json:"biblio_audit,omitempty"`
	Status             DraftStatus               `json:"status"`
	ErrorLog           string                    `json:"error_log,omitempty"`
	RetryCount         int                       `json:"retry_count"`
	CreatedAt          time.Time                 `json:"created_at"`
	UpdatedAt          time.Time                 `json:"updated_at"`
	PublishedAt        *time.Time                `json:"published_at,omitempty"`
}

// GetEffectiveContent returns the fact-checked content if available, then the reviewed content, or the raw content otherwise.
func (d *ArticleDraft) GetEffectiveContent() string {
	if strings.TrimSpace(d.FactCheckedContent) != "" {
		return d.FactCheckedContent
	}
	if strings.TrimSpace(d.ReviewedContent) != "" {
		return d.ReviewedContent
	}
	return d.RawContent
}

// DraftManager manages persistent temporary files for article drafts.
type DraftManager struct {
	dir string
	mu  sync.RWMutex
}

// NewDraftManager initializes a DraftManager with a designated directory (default: "drafts").
func NewDraftManager(dir string) *DraftManager {
	if dir == "" {
		dir = "drafts"
	}
	_ = os.MkdirAll(dir, 0755)
	return &DraftManager{
		dir: dir,
	}
}

// GetDirectory returns the storage directory path.
func (m *DraftManager) GetDirectory() string {
	return m.dir
}

// CleanExtractedField removes markdown delimiters (e.g. ---, ***), quotes and newlines from titles and keywords.
func CleanExtractedField(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, "-\r\n*# \t")
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "\"`'«»")
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.Join(strings.Fields(s), " ")
}

// CreateDraft initializes a new ArticleDraft, persists it to disk, and returns it.
func (m *DraftManager) CreateDraft(title, topic, category, keywords, rawContent string) (*ArticleDraft, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	cleanID := fmt.Sprintf("draft_%s_%s", now.Format("20060102_150405"), uuid.New().String()[:8])

	if category == "" {
		category = "Technologies"
	}

	title = CleanExtractedField(title)
	keywords = CleanExtractedField(keywords)

	draft := &ArticleDraft{
		ID:         cleanID,
		Title:      title,
		Topic:      topic,
		Category:   category,
		Keywords:   keywords,
		RawContent: rawContent,
		Status:     DraftStatusDraft,
		RetryCount: 0,
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	if err := m.saveToFile(draft); err != nil {
		return nil, fmt.Errorf("failed to save new draft to file: %w", err)
	}

	return draft, nil
}

// SaveDraft saves or updates an existing draft to disk.
func (m *DraftManager) SaveDraft(draft *ArticleDraft) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	draft.UpdatedAt = time.Now()
	return m.saveToFile(draft)
}

func (m *DraftManager) saveToFile(draft *ArticleDraft) error {
	if err := os.MkdirAll(m.dir, 0755); err != nil {
		return err
	}

	filePath := filepath.Join(m.dir, fmt.Sprintf("%s.json", draft.ID))
	data, err := json.MarshalIndent(draft, "", "  ")
	if err != nil {
		return err
	}

	// Write atomically via temporary file
	tmpPath := filePath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmpPath, filePath)
}

// GetDraft retrieves a draft by its unique ID.
func (m *DraftManager) GetDraft(id string) (*ArticleDraft, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	cleanID := strings.TrimSuffix(id, ".json")
	filePath := filepath.Join(m.dir, fmt.Sprintf("%s.json", cleanID))
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("draft '%s' not found: %w", id, err)
	}

	var draft ArticleDraft
	if err := json.Unmarshal(data, &draft); err != nil {
		return nil, fmt.Errorf("corrupted draft '%s': %w", id, err)
	}

	draft.Title = CleanExtractedField(draft.Title)
	draft.Keywords = CleanExtractedField(draft.Keywords)

	return &draft, nil
}

// ListDrafts returns all drafts optionally filtered by status, sorted by CreatedAt descending.
func (m *DraftManager) ListDrafts(statuses ...DraftStatus) ([]*ArticleDraft, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	filterMap := make(map[DraftStatus]bool)
	for _, s := range statuses {
		filterMap[s] = true
	}

	entries, err := os.ReadDir(m.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []*ArticleDraft{}, nil
		}
		return nil, err
	}

	var drafts []*ArticleDraft
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}

		filePath := filepath.Join(m.dir, entry.Name())
		data, err := os.ReadFile(filePath)
		if err != nil {
			continue
		}

		var d ArticleDraft
		if err := json.Unmarshal(data, &d); err != nil {
			continue
		}

		if len(filterMap) > 0 && !filterMap[d.Status] {
			continue
		}

		drafts = append(drafts, &d)
	}

	sort.Slice(drafts, func(i, j int) bool {
		return drafts[i].CreatedAt.After(drafts[j].CreatedAt)
	})

	return drafts, nil
}

// UpdateDraftStatus updates the lifecycle status and error log of a draft.
func (m *DraftManager) UpdateDraftStatus(id string, status DraftStatus, errorLog string) error {
	draft, err := m.GetDraft(id)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	draft.Status = status
	if errorLog != "" {
		draft.ErrorLog = errorLog
	}
	if status == DraftStatusPublished {
		now := time.Now()
		draft.PublishedAt = &now
	}
	draft.UpdatedAt = time.Now()

	return m.saveToFile(draft)
}

// UpdateReviewedContent updates the proofread content, review notes and sets status to validated.
func (m *DraftManager) UpdateReviewedContent(id string, reviewedTitle, reviewedKeywords, reviewedContent, reviewNotes string) error {
	draft, err := m.GetDraft(id)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if reviewedTitle != "" {
		draft.Title = CleanExtractedField(reviewedTitle)
	}
	if reviewedKeywords != "" {
		draft.Keywords = CleanExtractedField(reviewedKeywords)
	}
	if reviewedContent != "" {
		draft.ReviewedContent = reviewedContent
	}
	draft.ReviewNotes = reviewNotes
	// Un nouveau contenu relu invalide toute vérification factuelle antérieure
	draft.FactCheckedContent = ""
	draft.FactCheck = nil
	draft.Status = DraftStatusValidated
	draft.UpdatedAt = time.Now()

	return m.saveToFile(draft)
}

// UpdateFactCheck stores the independent fact-checker report and the corrected content.
// Status is set to fact_checked, or rejected_factcheck when the verdict is REJETÉ.
func (m *DraftManager) UpdateFactCheck(id string, report *FactCheckReport, correctedContent string) error {
	draft, err := m.GetDraft(id)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	draft.FactCheck = report
	if strings.TrimSpace(correctedContent) != "" {
		draft.FactCheckedContent = correctedContent
	}
	if report != nil && report.Verdict == FactCheckRejected {
		draft.Status = DraftStatusRejectedFactCheck
		draft.ErrorLog = "Rejeté par le vérificateur factuel : " + report.Summary
	} else {
		draft.Status = DraftStatusFactChecked
	}
	draft.UpdatedAt = time.Now()

	return m.saveToFile(draft)
}

// UpdateBiblioAudit saves the bibliographic audit report and updated content to the draft.
func (m *DraftManager) UpdateBiblioAudit(id string, report *BibliographicAuditReport, updatedContent string) error {
	draft, err := m.GetDraft(id)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	draft.BiblioAudit = report
	if strings.TrimSpace(updatedContent) != "" {
		draft.FactCheckedContent = updatedContent
	}
	draft.UpdatedAt = time.Now()

	return m.saveToFile(draft)
}

// IncrementRetryCount increments the retry counter for a draft upon retry.
func (m *DraftManager) IncrementRetryCount(id string) error {
	draft, err := m.GetDraft(id)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	draft.RetryCount++
	draft.UpdatedAt = time.Now()

	return m.saveToFile(draft)
}

// DeleteDraft removes a draft from disk.
func (m *DraftManager) DeleteDraft(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	cleanID := strings.TrimSuffix(id, ".json")
	filePath := filepath.Join(m.dir, fmt.Sprintf("%s.json", cleanID))
	return os.Remove(filePath)
}

// FindLatestDraftByTitle searches for the latest draft matching the specified title.
func (m *DraftManager) FindLatestDraftByTitle(title string) (*ArticleDraft, error) {
	drafts, err := m.ListDrafts()
	if err != nil {
		return nil, err
	}
	cleanTarget := strings.ToLower(strings.TrimSpace(title))
	for _, d := range drafts {
		dTitle := strings.ToLower(strings.TrimSpace(d.Title))
		if dTitle == cleanTarget || strings.Contains(dTitle, cleanTarget) || strings.Contains(cleanTarget, dTitle) {
			return d, nil
		}
	}
	return nil, fmt.Errorf("no draft found matching title %q", title)
}

// FindMostCompleteDraftByTitle searches all drafts matching the given title and returns
// the one with the richest, non-truncated RawContent (preferring drafts with a conclusion).
// This prevents a prior truncated audit draft from hiding an earlier intact RawContent.
func (m *DraftManager) FindMostCompleteDraftByTitle(title string) (*ArticleDraft, error) {
	drafts, err := m.ListDrafts()
	if err != nil {
		return nil, err
	}
	cleanTarget := strings.ToLower(strings.TrimSpace(title))
	if cleanTarget == "" {
		return nil, fmt.Errorf("empty title")
	}

	var best *ArticleDraft
	bestScore := -1
	for _, d := range drafts {
		dTitle := strings.ToLower(strings.TrimSpace(d.Title))
		if dTitle == "" {
			continue
		}
		if dTitle != cleanTarget && !strings.Contains(dTitle, cleanTarget) && !strings.Contains(cleanTarget, dTitle) {
			continue
		}
		rawLen := len(StripHTML(d.RawContent))
		score := rawLen
		if HasConclusionSection(d.RawContent) {
			score += 5000
		}
		if IsArticleHTMLTruncated(d.RawContent) {
			score -= 3000
		}
		if best == nil || score > bestScore {
			best = d
			bestScore = score
		}
	}
	if best == nil {
		return nil, fmt.Errorf("no draft found matching title %q", title)
	}
	return best, nil
}

// HasPublishedArticleOnDate checks if any draft was successfully published on the given date (format "YYYY-MM-DD").
func (m *DraftManager) HasPublishedArticleOnDate(dateStr string) bool {
	drafts, err := m.ListDrafts(DraftStatusPublished)
	if err != nil {
		return false
	}
	for _, d := range drafts {
		if d.CreatedAt.Format("2006-01-02") == dateStr || d.UpdatedAt.Format("2006-01-02") == dateStr {
			return true
		}
	}
	return false
}


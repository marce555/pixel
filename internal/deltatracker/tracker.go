package deltatracker

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// EndpointStatus strictly separates transport/endpoint health from result counts
// so a network timeout is never mistaken for "0 new papers".
type EndpointStatus string

const (
	StatusOK      EndpointStatus = "ok"
	StatusTimeout EndpointStatus = "timeout"
	StatusEmpty   EndpointStatus = "empty"
	StatusError   EndpointStatus = "error"
)

// ArxivEntry captures deterministic, hash-verified metadata for a single arXiv preprint.
type ArxivEntry struct {
	ArxivID         string   `json:"arxiv_id"`
	Title           string   `json:"title"`
	Authors         []string `json:"authors"`
	Published       string   `json:"published"`
	Updated         string   `json:"updated"`
	PrimaryCategory string   `json:"primary_category"`
	AbstractSHA256  string   `json:"abstract_sha256"`
}

// Snapshot is the persisted point-in-time record for a tracked query.
type Snapshot struct {
	QueryID           string         `json:"query_id"`
	Source            string         `json:"source"`
	QueryString       string         `json:"query_string"`
	ExecutedAt        string         `json:"executed_at"`
	EndpointStatus    EndpointStatus `json:"endpoint_status"`
	ErrorDetail       string         `json:"error_detail,omitempty"`
	RawResponseSHA256 string         `json:"raw_response_sha256"`
	ResultsCount      int            `json:"results_count"`
	Entries           []ArxivEntry   `json:"entries"`
	DeltaBaseline     bool           `json:"delta_baseline"`
}

// ModifiedEntry records an entry whose ID already existed in the previous snapshot
// but whose updated date, title, or abstract_sha256 changed.
type ModifiedEntry struct {
	ArxivID         string     `json:"arxiv_id"`
	PreviousUpdated string     `json:"previous_updated"`
	CurrentUpdated  string     `json:"current_updated"`
	ChangedFields   []string   `json:"changed_fields"`
	Entry           ArxivEntry `json:"entry"`
}

// DeltaReport is the deterministic diff produced by ComputeDelta(prev, curr).
type DeltaReport struct {
	Comparable        bool            `json:"comparable"`
	IsBaseline        bool            `json:"is_baseline"`
	Unchanged         bool            `json:"unchanged"`
	EndpointStatus    EndpointStatus  `json:"endpoint_status"`
	ErrorDetail       string          `json:"error_detail,omitempty"`
	PreviousQueryID   string          `json:"previous_query_id,omitempty"`
	PreviousAt        string          `json:"previous_executed_at,omitempty"`
	CurrentQueryID    string          `json:"current_query_id"`
	CurrentAt         string          `json:"current_executed_at"`
	Source            string          `json:"source"`
	QueryString       string          `json:"query_string"`
	TotalCurrent      int             `json:"total_current"`
	Added             []ArxivEntry    `json:"added"`
	Modified          []ModifiedEntry `json:"modified"`
	RemovedIDs        []string        `json:"removed_ids,omitempty"`
	Summary           string          `json:"summary"`
}

// Tracker manages persistent snapshots and deterministic deltas for external primary endpoints.
type Tracker struct {
	mu           sync.Mutex
	storageDir   string
	arxivBaseURL string
	httpClient   *http.Client
	nowFunc      func() time.Time
}

// NewTracker creates a Tracker storing JSON snapshots in storageDir (defaults to "delta_snapshots").
func NewTracker(storageDir string) *Tracker {
	if strings.TrimSpace(storageDir) == "" {
		storageDir = "delta_snapshots"
	}
	_ = os.MkdirAll(storageDir, 0755)
	return &Tracker{
		storageDir:   storageDir,
		arxivBaseURL: "https://export.arxiv.org/api/query",
		httpClient:   &http.Client{Timeout: 12 * time.Second},
		nowFunc:      func() time.Time { return time.Now().UTC() },
	}
}

// SetArxivBaseURL overrides the arXiv API endpoint (useful for unit tests or mirrors).
func (t *Tracker) SetArxivBaseURL(baseURL string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if strings.TrimSpace(baseURL) != "" {
		t.arxivBaseURL = strings.TrimSpace(baseURL)
	}
}

// SetHTTPClient overrides the HTTP client (useful for tests).
func (t *Tracker) SetHTTPClient(c *http.Client) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if c != nil {
		t.httpClient = c
	}
}

// SetNowFunc overrides the clock (useful for deterministic unit tests).
func (t *Tracker) SetNowFunc(fn func() time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if fn != nil {
		t.nowFunc = fn
	}
}

func sha1Hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// BuildQueryID generates "arxiv_<sha1(query+date)>" as specified.
func BuildQueryID(source, queryString string, ts time.Time) string {
	src := strings.ToLower(strings.TrimSpace(source))
	if src == "" {
		src = "arxiv"
	}
	normQuery := strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(queryString)), " "))
	datePart := ts.UTC().Format("2006-01-02")
	return fmt.Sprintf("%s_%s", src, sha1Hex(normQuery+datePart))
}

func seriesKey(source, queryString string) string {
	src := strings.ToLower(strings.TrimSpace(source))
	if src == "" {
		src = "arxiv"
	}
	normQuery := strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(queryString)), " "))
	return fmt.Sprintf("%s_%s", src, sha1Hex(src+"|"+normQuery)[:16])
}

// ---------- arXiv Atom XML parsing ----------

type atomFeed struct {
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	ID              string         `xml:"id"`
	Title           string         `xml:"title"`
	Summary         string         `xml:"summary"`
	Published       string         `xml:"published"`
	Updated         string         `xml:"updated"`
	Authors         []atomAuthor   `xml:"author"`
	PrimaryCategory atomCategory   `xml:"primary_category"`
	Categories      []atomCategory `xml:"category"`
}

type atomAuthor struct {
	Name string `xml:"name"`
}

type atomCategory struct {
	Term string `xml:"term,attr"`
}

func normalizeWhitespace(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func extractArxivID(rawID string) string {
	s := strings.TrimSpace(rawID)
	if idx := strings.LastIndex(s, "/abs/"); idx != -1 {
		s = s[idx+len("/abs/"):]
	} else if idx := strings.LastIndex(s, "/"); idx != -1 {
		s = s[idx+1:]
	}
	return strings.TrimSpace(s)
}

func truncateDateYYYYMMDD(rfc string) string {
	s := strings.TrimSpace(rfc)
	if len(s) >= 10 {
		return s[:10]
	}
	return s
}

func parseArxivAtom(raw []byte) ([]ArxivEntry, error) {
	var feed atomFeed
	if err := xml.Unmarshal(raw, &feed); err != nil {
		return nil, err
	}
	entries := make([]ArxivEntry, 0, len(feed.Entries))
	for _, e := range feed.Entries {
		id := extractArxivID(e.ID)
		title := normalizeWhitespace(e.Title)
		if id == "" || title == "" {
			continue
		}
		authors := make([]string, 0, len(e.Authors))
		for _, a := range e.Authors {
			if n := normalizeWhitespace(a.Name); n != "" {
				authors = append(authors, n)
			}
		}
		cat := strings.TrimSpace(e.PrimaryCategory.Term)
		if cat == "" && len(e.Categories) > 0 {
			cat = strings.TrimSpace(e.Categories[0].Term)
		}
		absClean := normalizeWhitespace(e.Summary)
		entries = append(entries, ArxivEntry{
			ArxivID:         id,
			Title:           title,
			Authors:         authors,
			Published:       truncateDateYYYYMMDD(e.Published),
			Updated:         truncateDateYYYYMMDD(e.Updated),
			PrimaryCategory: cat,
			AbstractSHA256:  sha256Hex([]byte(absClean)),
		})
	}
	return entries, nil
}

func formatArxivQuery(rawQuery string) string {
	q := strings.TrimSpace(rawQuery)
	if q == "" {
		return "cat:cs.AI OR cat:cs.LG"
	}
	// If the caller already passed explicit arXiv field syntax (cat:, ti:, au:, all:), keep verbatim.
	lower := strings.ToLower(q)
	if strings.Contains(lower, "cat:") || strings.Contains(lower, "all:") || strings.Contains(lower, "ti:") || strings.Contains(lower, "au:") {
		return q
	}
	words := strings.Fields(q)
	if len(words) > 6 {
		words = words[:6]
	}
	parts := make([]string, 0, len(words))
	for _, w := range words {
		clean := strings.Trim(w, `"'.,;:!?()`)
		if clean != "" {
			parts = append(parts, "all:"+clean)
		}
	}
	if len(parts) == 0 {
		return "all:" + q
	}
	return strings.Join(parts, " AND ")
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "timeout") || strings.Contains(low, "deadline exceeded")
}

// FetchArxivSnapshot queries arXiv, computes deterministic hashes, and classifies endpoint health.
func (t *Tracker) FetchArxivSnapshot(ctx context.Context, queryString string, maxResults int) Snapshot {
	t.mu.Lock()
	baseURL := t.arxivBaseURL
	client := t.httpClient
	now := t.nowFunc()
	t.mu.Unlock()

	if maxResults <= 0 || maxResults > 50 {
		maxResults = 15
	}

	snap := Snapshot{
		QueryID:        BuildQueryID("arxiv", queryString, now),
		Source:         "arxiv",
		QueryString:    strings.TrimSpace(queryString),
		ExecutedAt:     now.UTC().Format(time.RFC3339),
		EndpointStatus: StatusError,
		ResultsCount:   0,
		Entries:        []ArxivEntry{},
	}

	params := url.Values{}
	params.Set("search_query", formatArxivQuery(queryString))
	params.Set("start", "0")
	params.Set("max_results", fmt.Sprintf("%d", maxResults))
	params.Set("sortBy", "submittedDate")
	params.Set("sortOrder", "descending")

	reqURL := baseURL + "?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		snap.EndpointStatus = StatusError
		snap.ErrorDetail = fmt.Sprintf("requête invalide: %v", err)
		return snap
	}
	req.Header.Set("User-Agent", "PixelDeltaTracker/1.0 (https://appliyou.fr; mailto:pixel@appliyou.fr)")

	resp, err := client.Do(req)
	if err != nil {
		if isTimeoutError(err) {
			snap.EndpointStatus = StatusTimeout
		} else {
			snap.EndpointStatus = StatusError
		}
		snap.ErrorDetail = err.Error()
		fmt.Printf("[DeltaTracker] Échec endpoint arXiv (%s) pour %q : %v\n", snap.EndpointStatus, queryString, err)
		return snap
	}
	defer resp.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if readErr != nil {
		if isTimeoutError(readErr) {
			snap.EndpointStatus = StatusTimeout
		} else {
			snap.EndpointStatus = StatusError
		}
		snap.ErrorDetail = fmt.Sprintf("erreur lecture réponse: %v", readErr)
		return snap
	}

	snap.RawResponseSHA256 = sha256Hex(raw)

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusGatewayTimeout {
			snap.EndpointStatus = StatusTimeout
		} else {
			snap.EndpointStatus = StatusError
		}
		snap.ErrorDetail = fmt.Sprintf("HTTP %d", resp.StatusCode)
		fmt.Printf("[DeltaTracker] Statut HTTP anormal arXiv (%d) pour %q\n", resp.StatusCode, queryString)
		return snap
	}

	entries, parseErr := parseArxivAtom(raw)
	if parseErr != nil {
		snap.EndpointStatus = StatusError
		snap.ErrorDetail = fmt.Sprintf("parsing Atom XML: %v", parseErr)
		return snap
	}

	snap.Entries = entries
	snap.ResultsCount = len(entries)
	if len(entries) == 0 {
		snap.EndpointStatus = StatusEmpty
	} else {
		snap.EndpointStatus = StatusOK
	}
	return snap
}

// ComputeDelta compares curr against prev using raw_response_sha256 and entry IDs/hashes.
// Endpoint failures (timeout/error) are NEVER conflated with 0 new results.
func ComputeDelta(prev *Snapshot, curr *Snapshot) DeltaReport {
	if curr == nil {
		return DeltaReport{
			Comparable:     false,
			EndpointStatus: StatusError,
			ErrorDetail:    "instantané courant nul",
			Summary:        "Erreur interne : instantané courant absent.",
		}
	}

	report := DeltaReport{
		EndpointStatus: curr.EndpointStatus,
		ErrorDetail:    curr.ErrorDetail,
		CurrentQueryID: curr.QueryID,
		CurrentAt:      curr.ExecutedAt,
		Source:         curr.Source,
		QueryString:    curr.QueryString,
		TotalCurrent:   curr.ResultsCount,
		Added:          []ArxivEntry{},
		Modified:       []ModifiedEntry{},
	}

	if curr.EndpointStatus != StatusOK && curr.EndpointStatus != StatusEmpty {
		report.Comparable = false
		if prev != nil {
			report.PreviousQueryID = prev.QueryID
			report.PreviousAt = prev.ExecutedAt
		}
		report.Summary = fmt.Sprintf(
			"Endpoint %s indisponible (endpoint_status=%q, détail=%q) : delta non calculable (ne PAS confondre avec une absence de nouveauté).",
			curr.Source, curr.EndpointStatus, curr.ErrorDetail,
		)
		return report
	}

	report.Comparable = true
	if prev == nil {
		report.IsBaseline = true
		report.Added = append(report.Added, curr.Entries...)
		report.Summary = fmt.Sprintf(
			"Baseline initialisée pour %q (%s) : %d entrée(s) enregistrée(s) (endpoint_status=%s).",
			curr.QueryString, curr.Source, curr.ResultsCount, curr.EndpointStatus,
		)
		return report
	}

	report.PreviousQueryID = prev.QueryID
	report.PreviousAt = prev.ExecutedAt

	// Fast-path: identical raw payload SHA-256 guarantees zero delta.
	if prev.RawResponseSHA256 != "" && prev.RawResponseSHA256 == curr.RawResponseSHA256 {
		report.Unchanged = true
		report.Summary = fmt.Sprintf(
			"Aucun delta pour %q depuis %s (raw_response_sha256 identique, %d entrées, endpoint_status=%s).",
			curr.QueryString, prev.ExecutedAt, curr.ResultsCount, curr.EndpointStatus,
		)
		return report
	}

	prevByID := make(map[string]ArxivEntry, len(prev.Entries))
	for _, e := range prev.Entries {
		prevByID[e.ArxivID] = e
	}
	currIDs := make(map[string]bool, len(curr.Entries))

	for _, e := range curr.Entries {
		currIDs[e.ArxivID] = true
		old, exists := prevByID[e.ArxivID]
		if !exists {
			report.Added = append(report.Added, e)
			continue
		}
		var changed []string
		if old.Updated != e.Updated {
			changed = append(changed, "updated")
		}
		if old.AbstractSHA256 != e.AbstractSHA256 {
			changed = append(changed, "abstract_sha256")
		}
		if old.Title != e.Title {
			changed = append(changed, "title")
		}
		if len(changed) > 0 {
			report.Modified = append(report.Modified, ModifiedEntry{
				ArxivID:         e.ArxivID,
				PreviousUpdated: old.Updated,
				CurrentUpdated:  e.Updated,
				ChangedFields:   changed,
				Entry:           e,
			})
		}
	}

	for _, old := range prev.Entries {
		if !currIDs[old.ArxivID] {
			report.RemovedIDs = append(report.RemovedIDs, old.ArxivID)
		}
	}
	sort.Strings(report.RemovedIDs)

	if len(report.Added) == 0 && len(report.Modified) == 0 {
		report.Unchanged = true
		report.Summary = fmt.Sprintf(
			"Aucune nouvelle entrée ni modification pour %q depuis %s (%d entrées actives, endpoint_status=%s).",
			curr.QueryString, prev.ExecutedAt, curr.ResultsCount, curr.EndpointStatus,
		)
	} else {
		report.Summary = fmt.Sprintf(
			"Delta détecté pour %q depuis %s : +%d ajout(s), ~%d modification(s) (sur %d entrées, endpoint_status=%s).",
			curr.QueryString, prev.ExecutedAt, len(report.Added), len(report.Modified), curr.ResultsCount, curr.EndpointStatus,
		)
	}

	return report
}

// ---------- Persistence ----------

func (t *Tracker) latestBaselinePath(source, queryString string) string {
	return filepath.Join(t.storageDir, "latest_"+seriesKey(source, queryString)+".json")
}

func (t *Tracker) historySnapshotPath(snap Snapshot) string {
	tsSafe := strings.NewReplacer(":", "-", "T", "_", "Z", "").Replace(snap.ExecutedAt)
	return filepath.Join(t.storageDir, fmt.Sprintf("snap_%s_%s.json", snap.QueryID, tsSafe))
}

// LoadLatestBaseline loads the last valid (ok/empty) snapshot for (source, queryString), if any.
func (t *Tracker) LoadLatestBaseline(source, queryString string) (*Snapshot, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.loadLatestBaselineLocked(source, queryString)
}

func (t *Tracker) loadLatestBaselineLocked(source, queryString string) (*Snapshot, error) {
	p := t.latestBaselinePath(source, queryString)
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// FetchAndComputeDelta runs an arXiv query, persists the snapshot, compares against the previous
// valid baseline, and updates the latest baseline ONLY when endpoint_status is ok or empty.
func (t *Tracker) FetchAndComputeDelta(ctx context.Context, source, queryString string, maxResults int) (Snapshot, DeltaReport, error) {
	if source == "" {
		source = "arxiv"
	}
	if !strings.EqualFold(source, "arxiv") {
		return Snapshot{}, DeltaReport{}, fmt.Errorf("source %q non encore supportée par delta_tracker (supportée : arxiv)", source)
	}

	curr := t.FetchArxivSnapshot(ctx, queryString, maxResults)

	t.mu.Lock()
	defer t.mu.Unlock()

	prev, err := t.loadLatestBaselineLocked(source, queryString)
	if err != nil {
		fmt.Printf("[DeltaTracker] Avertissement lecture baseline précédente : %v\n", err)
	}

	if prev == nil && (curr.EndpointStatus == StatusOK || curr.EndpointStatus == StatusEmpty) {
		curr.DeltaBaseline = true
	}

	report := ComputeDelta(prev, &curr)

	// Always save history snapshot (including timeouts/errors for observability)
	_ = os.MkdirAll(t.storageDir, 0755)
	if err := writeJSONAtomic(t.historySnapshotPath(curr), curr); err != nil {
		fmt.Printf("[DeltaTracker] Erreur sauvegarde historique snapshot : %v\n", err)
	}

	// Update latest valid baseline ONLY on healthy endpoint responses (never overwrite valid state with a timeout!)
	if curr.EndpointStatus == StatusOK || curr.EndpointStatus == StatusEmpty {
		if err := writeJSONAtomic(t.latestBaselinePath(source, queryString), curr); err != nil {
			return curr, report, fmt.Errorf("erreur sauvegarde baseline: %w", err)
		}
	}

	fmt.Printf("[DeltaTracker] %s\n", report.Summary)
	return curr, report, nil
}

// ListTrackedBaselines returns all currently persisted valid baselines.
func (t *Tracker) ListTrackedBaselines() ([]Snapshot, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	entries, err := os.ReadDir(t.storageDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Snapshot
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "latest_") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(t.storageDir, e.Name()))
		if err != nil {
			continue
		}
		var snap Snapshot
		if json.Unmarshal(data, &snap) == nil {
			out = append(out, snap)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ExecutedAt > out[j].ExecutedAt
	})
	return out, nil
}

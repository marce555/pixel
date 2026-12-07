package djstudio

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// YTSearchResult describes a single YouTube result returned by yt-dlp.
type YTSearchResult struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Channel     string `json:"channel"`
	Duration    int    `json:"duration"`
	DurationStr string `json:"duration_str"`
	URL         string `json:"url"`
	Thumbnail   string `json:"thumbnail"`
}

// YTBlockStatus mirrors status.json produced by dj_yt_search.py in theme_block mode.
type YTBlockStatus struct {
	Running      bool             `json:"running"`
	Finished     bool             `json:"finished"`
	Stopped      bool             `json:"stopped"`
	Theme        string           `json:"theme"`
	Folder       string           `json:"folder"`
	DestDir      string           `json:"dest_dir"`
	Format       string           `json:"format"`
	TargetBPM    float64          `json:"target_bpm"`
	AnchorBPM    float64          `json:"anchor_bpm"`
	Tolerance    float64          `json:"tolerance"`
	Total        int              `json:"total"`
	Done         int              `json:"done"`
	SkippedBPM   int              `json:"skipped_bpm"`
	Failed       int              `json:"failed"`
	CurrentTitle string           `json:"current_title"`
	Tracks       []map[string]any `json:"tracks"`
	Message      string           `json:"message"`
	UpdatedAt    float64          `json:"updated_at"`
}

var reNonSlug = regexp.MustCompile(`[^a-zA-Z0-9]+`)

func sanitizeBlockSlug(text string) string {
	s := strings.Trim(reNonSlug.ReplaceAllString(strings.TrimSpace(text), "-"), "-")
	if s == "" {
		s = "Mix"
	}
	if len(s) > 42 {
		s = strings.TrimRight(s[:42], "-")
	}
	return s
}

func (h *Handler) getYTBlockBaseDir() string {
	if h.ytBlockBaseDir != "" {
		return h.ytBlockBaseDir
	}
	return "/tmp/pixel_dj_yt_block"
}

func (h *Handler) getYTScriptAndPython() (string, string) {
	pyBin := filepath.Join("skills", "openaudio_dj_mix", "venv", "bin", "python")
	if _, err := os.Stat(pyBin); err != nil {
		pyBin = "python3"
	}
	script := h.ytScriptPath
	if script == "" {
		script = filepath.Join("skills", "openaudio_dj_mix", "dj_yt_search.py")
	}
	return pyBin, script
}

func (h *Handler) readYTBlockStatusLocked() YTBlockStatus {
	stPath := filepath.Join(h.getYTBlockBaseDir(), "status.json")
	var st YTBlockStatus
	if b, err := os.ReadFile(stPath); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	if !h.ytBlockRunning {
		st.Running = false
	}
	return st
}

func parseLastJSONObject(raw []byte) []byte {
	s := strings.TrimSpace(string(raw))
	if idx := strings.LastIndex(s, "\n{"); idx >= 0 {
		return []byte(s[idx+1:])
	}
	if idx := strings.Index(s, "{"); idx >= 0 {
		return []byte(s[idx:])
	}
	return []byte(s)
}

func (h *Handler) handleYTSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Requête de recherche manquante"})
		return
	}
	limit := 10
	if lRaw := strings.TrimSpace(r.URL.Query().Get("limit")); lRaw != "" {
		if parsed, err := strconv.Atoi(lRaw); err == nil && parsed >= 1 && parsed <= 20 {
			limit = parsed
		}
	}

	pyBin, script := h.getYTScriptAndPython()
	payload, _ := json.Marshal(map[string]any{
		"query": q,
		"limit": limit,
	})
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, pyBin, script, "search", string(payload))
	out, err := cmd.CombinedOutput()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": fmt.Sprintf("Erreur recherche yt-dlp : %v (%s)", err, strings.TrimSpace(string(out))),
		})
		return
	}

	var resp map[string]any
	if err := json.Unmarshal(parseLastJSONObject(out), &resp); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Réponse recherche yt-dlp invalide"})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleYTDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		URL    string `json:"url"`
		Query  string `json:"query"`
		Title  string `json:"title"`
		Format string `json:"format"` // "flac" or "mp3_320"
		Folder string `json:"folder"`
		JobID  string `json:"job_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}
	target := strings.TrimSpace(req.URL)
	if target == "" {
		target = strings.TrimSpace(req.Query)
	}
	if target == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "URL ou titre manquant"})
		return
	}

	destDir := filepath.Join(h.lib.musicDir, "YT-Downloads")
	if folder := strings.TrimSpace(req.Folder); folder != "" && folder != "__all__" {
		if resolved, _, err := h.lib.ResolveMusicFolder(folder); err == nil && resolved != "" {
			destDir = resolved
		}
	}
	if err := os.MkdirAll(destDir, 0755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Impossible de créer le dossier destination"})
		return
	}

	fmtNorm := strings.ToLower(strings.TrimSpace(req.Format))
	if fmtNorm != "flac" {
		fmtNorm = "mp3_320"
	}

	progressFile := ""
	if jobSlug := sanitizeBlockSlug(req.JobID); strings.TrimSpace(req.JobID) != "" && jobSlug != "" {
		progDir := "/tmp/pixel_dj_yt_dl"
		_ = os.MkdirAll(progDir, 0755)
		progressFile = filepath.Join(progDir, jobSlug+".json")
		_ = writeJSONAtomicFile(progressFile, map[string]any{
			"stage":   "init",
			"pct":     5,
			"message": "Préparation du téléchargement yt-dlp...",
			"title":   strings.TrimSpace(req.Title),
			"format":  fmtNorm,
			"done":    false,
		})
	}

	pyBin, script := h.getYTScriptAndPython()
	payload, _ := json.Marshal(map[string]any{
		"url":           target,
		"title":         strings.TrimSpace(req.Title),
		"format":        fmtNorm,
		"dest_dir":      destDir,
		"progress_file": progressFile,
	})
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, pyBin, script, "download", string(payload))
	cmd.Env = append(os.Environ(), "OMP_NUM_THREADS=1", "OPENBLAS_NUM_THREADS=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		var errObj map[string]any
		if json.Unmarshal(parseLastJSONObject(out), &errObj) == nil {
			if msg, ok := errObj["error"].(string); ok && msg != "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
				return
			}
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": fmt.Sprintf("Téléchargement yt-dlp échoué : %v (%s)", err, strings.TrimSpace(string(out))),
		})
		return
	}

	var resp map[string]any
	if err := json.Unmarshal(parseLastJSONObject(out), &resp); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Réponse téléchargement invalide"})
		return
	}
	if st, _ := resp["status"].(string); st != "ok" {
		writeJSON(w, http.StatusBadRequest, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleYTDownloadStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	rawID := strings.TrimSpace(r.URL.Query().Get("job_id"))
	if rawID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "job_id manquant"})
		return
	}
	jobSlug := sanitizeBlockSlug(rawID)
	progPath := filepath.Join("/tmp/pixel_dj_yt_dl", jobSlug+".json")
	b, err := os.ReadFile(progPath)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"stage": "init", "pct": 5, "message": "Démarrage...", "done": false})
		return
	}
	var st map[string]any
	if json.Unmarshal(b, &st) != nil {
		writeJSON(w, http.StatusOK, map[string]any{"stage": "download", "pct": 25, "message": "Téléchargement en cours...", "done": false})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handleYTBlockStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		Theme     string  `json:"theme"`
		TargetBPM float64 `json:"target_bpm"`
		Tolerance float64 `json:"tolerance"`
		Count     int     `json:"count"`
		Format    string  `json:"format"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}
	theme := strings.TrimSpace(req.Theme)
	if theme == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Indiquez un thème musical (ex: Italo Disco 80s)"})
		return
	}
	count := req.Count
	if count <= 0 {
		count = 10
	}
	if count > 25 {
		count = 25
	}
	tol := req.Tolerance
	if tol <= 0 {
		tol = 4.5
	}
	fmtNorm := strings.ToLower(strings.TrimSpace(req.Format))
	if fmtNorm != "flac" {
		fmtNorm = "mp3_320"
	}

	h.ytBlockMu.Lock()
	if h.ytBlockRunning {
		st := h.readYTBlockStatusLocked()
		// Self-heal stale ytBlockRunning flag if status.json already reports finished or process is gone
		procDead := h.ytBlockCmd == nil || h.ytBlockCmd.Process == nil || syscall.Kill(h.ytBlockCmd.Process.Pid, 0) != nil
		if procDead || (st.Finished && !st.Running) {
			h.ytBlockRunning = false
			h.ytBlockCmd = nil
			h.ytBlockCancel = nil
		} else {
			h.ytBlockMu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":  "Une génération de bloc thématique est déjà en cours",
				"status": st,
			})
			return
		}
	}

	slug := sanitizeBlockSlug(theme)
	folderName := "YT-Bloc-" + slug
	if req.TargetBPM > 0 {
		folderName = fmt.Sprintf("YT-Bloc-%s-%dBPM", slug, int(roundFloat(req.TargetBPM)))
	}
	destDir := filepath.Join(h.lib.musicDir, folderName)
	if err := os.MkdirAll(destDir, 0755); err != nil {
		h.ytBlockMu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Impossible de créer le dossier du bloc"})
		return
	}

	baseDir := h.getYTBlockBaseDir()
	_ = os.MkdirAll(baseDir, 0755)
	stopFile := filepath.Join(baseDir, "stop.txt")
	statusFile := filepath.Join(baseDir, "status.json")
	_ = os.Remove(stopFile)

	initStatus := YTBlockStatus{
		Running:   true,
		Finished:  false,
		Theme:     theme,
		Folder:    folderName,
		DestDir:   destDir,
		Format:    fmtNorm,
		TargetBPM: req.TargetBPM,
		AnchorBPM: req.TargetBPM,
		Tolerance: tol,
		Total:     count,
		Done:      0,
		Message:   fmt.Sprintf("Recherche yt-dlp pour le bloc « %s » (%d titres, %s)...", theme, count, strings.ToUpper(fmtNorm)),
	}
	_ = writeJSONAtomicFile(statusFile, initStatus)

	pyBin, script := h.getYTScriptAndPython()
	payload, _ := json.Marshal(map[string]any{
		"theme":       theme,
		"target_bpm":  req.TargetBPM,
		"tolerance":   tol,
		"count":       count,
		"format":      fmtNorm,
		"dest_dir":    destDir,
		"status_file": statusFile,
		"stop_file":   stopFile,
	})
	blockCtx, blockCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(blockCtx, pyBin, script, "theme_block", string(payload))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "OMP_NUM_THREADS=1", "OPENBLAS_NUM_THREADS=1")
	if err := cmd.Start(); err != nil {
		blockCancel()
		initStatus.Running = false
		initStatus.Finished = true
		initStatus.Message = err.Error()
		_ = writeJSONAtomicFile(statusFile, initStatus)
		h.ytBlockMu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Impossible de démarrer le worker bloc: " + err.Error()})
		return
	}

	h.ytBlockRunning = true
	h.ytBlockCmd = cmd
	h.ytBlockCancel = blockCancel
	h.ytBlockMu.Unlock()

	go func() {
		_ = cmd.Wait()
		blockCancel()
		h.ytBlockMu.Lock()
		if h.ytBlockCmd == cmd {
			h.ytBlockRunning = false
			h.ytBlockCmd = nil
			h.ytBlockCancel = nil
		}
		h.ytBlockMu.Unlock()
	}()

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "started",
		"job":    initStatus,
	})
}

func (h *Handler) handleYTBlockStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	h.ytBlockMu.Lock()
	st := h.readYTBlockStatusLocked()
	h.ytBlockMu.Unlock()
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handleYTBlockStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	baseDir := h.getYTBlockBaseDir()
	_ = os.MkdirAll(baseDir, 0755)
	_ = os.WriteFile(filepath.Join(baseDir, "stop.txt"), []byte("stop"), 0644)

	h.ytBlockMu.Lock()
	cmd := h.ytBlockCmd
	cancel := h.ytBlockCancel
	h.ytBlockRunning = false
	h.ytBlockCmd = nil
	h.ytBlockCancel = nil
	st := h.readYTBlockStatusLocked()
	st.Running = false
	st.Finished = true
	if st.Message == "" || !strings.Contains(strings.ToLower(st.Message), "interrompu") {
		st.Message = fmt.Sprintf("Bloc interrompu (%d/%d titres prêts).", st.Done, st.Total)
	}
	_ = writeJSONAtomicFile(filepath.Join(baseDir, "status.json"), st)
	h.ytBlockMu.Unlock()

	if cmd != nil && cmd.Process != nil {
		pid := cmd.Process.Pid
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		go func(p int, c context.CancelFunc) {
			time.Sleep(1200 * time.Millisecond)
			_ = syscall.Kill(-p, syscall.SIGKILL)
			if c != nil {
				c()
			}
		}(pid, cancel)
	} else if cancel != nil {
		cancel()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "stopped",
		"job":    st,
	})
}

func roundFloat(v float64) float64 {
	if v >= 0 {
		return float64(int(v + 0.5))
	}
	return float64(int(v - 0.5))
}

// handleYTPreview streams YouTube audio directly via yt-dlp stdout so any search track
// (including underground remixes or individual YouTube results lacking a Deezer/iTunes preview)
// can be pre-listened reliably without googlevideo 403 header issues.
func (h *Handler) handleYTPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	target := strings.TrimSpace(r.URL.Query().Get("url"))
	if target == "" {
		target = strings.TrimSpace(r.URL.Query().Get("q"))
	}
	if target == "" {
		http.Error(w, "Paramètre url ou q manquant", http.StatusBadRequest)
		return
	}

	arg := target
	if !strings.HasPrefix(arg, "http://") && !strings.HasPrefix(arg, "https://") {
		arg = "ytsearch1:" + arg
	}
	args := []string{
		"-4",
		"--no-playlist",
		"--no-warnings",
		"--quiet",
		"-f", "bestaudio[ext=webm]/bestaudio[ext=m4a]/bestaudio",
		"-o", "-",
		arg,
	}
	if _, err := exec.LookPath("node"); err == nil {
		args = append([]string{"--js-runtimes", "node"}, args...)
	}

	cmd := exec.CommandContext(r.Context(), "yt-dlp", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, "Erreur pipe preview", http.StatusInternalServerError)
		return
	}
	if err := cmd.Start(); err != nil {
		http.Error(w, "Impossible de lancer yt-dlp preview", http.StatusBadGateway)
		return
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	// Peek initial bytes to detect exact container Content-Type before writing headers
	headerBuf := make([]byte, 4096)
	n, readErr := io.ReadAtLeast(stdout, headerBuf, 16)
	if n == 0 && readErr != nil {
		http.Error(w, "Flux audio preview indisponible", http.StatusBadGateway)
		return
	}
	contentType := "audio/webm"
	if n >= 8 && string(headerBuf[4:8]) == "ftyp" {
		contentType = "audio/mp4"
	} else if n >= 4 && headerBuf[0] == 0x1A && headerBuf[1] == 0x45 && headerBuf[2] == 0xDF && headerBuf[3] == 0xA3 {
		contentType = "audio/webm"
	} else if n >= 3 && (string(headerBuf[:3]) == "ID3" || (headerBuf[0] == 0xFF && (headerBuf[1]&0xE0) == 0xE0)) {
		contentType = "audio/mpeg"
	} else if n >= 4 && string(headerBuf[:4]) == "OggS" {
		contentType = "audio/ogg"
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(headerBuf[:n])
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	_, _ = io.Copy(w, stdout)
}

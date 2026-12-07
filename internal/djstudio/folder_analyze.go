package djstudio

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// FolderAnalyzeStatus mirrors status.json produced by analyze_folder_worker.py.
type FolderAnalyzeStatus struct {
	Running      bool    `json:"running"`
	Finished     bool    `json:"finished"`
	Folder       string  `json:"folder"`
	Force        bool    `json:"force"`
	Total        int     `json:"total"`
	Done         int     `json:"done"`
	Analyzed     int     `json:"analyzed"`
	Skipped      int     `json:"skipped"`
	Errors       int     `json:"errors"`
	CurrentTitle string  `json:"current_title"`
	Message      string  `json:"message"`
	UpdatedAt    float64 `json:"updated_at"`
}

func (l *Library) ResolveMusicFolder(folder string) (string, string, error) {
	cleanMusic, err := filepath.EvalSymlinks(l.musicDir)
	if err != nil {
		cleanMusic = filepath.Clean(l.musicDir)
	}
	ff := strings.TrimSpace(folder)
	if ff == "" || ff == "__all__" {
		return cleanMusic, "Tous les dossiers", nil
	}
	if filepath.IsAbs(ff) {
		candReal, errE := filepath.EvalSymlinks(ff)
		if errE != nil {
			candReal = filepath.Clean(ff)
		}
		if !l.isAllowedBrowseDir(candReal) {
			return "", "", fmt.Errorf("accès refusé hors répertoire autorisé")
		}
		st, errS := os.Stat(candReal)
		if errS != nil || !st.IsDir() {
			return "", "", fmt.Errorf("répertoire invalide")
		}
		return candReal, filepath.Base(candReal), nil
	}
	cand := filepath.Clean(filepath.Join(cleanMusic, ff))
	candReal, err := filepath.EvalSymlinks(cand)
	if err != nil {
		return "", "", fmt.Errorf("répertoire introuvable")
	}
	rel, err := filepath.Rel(cleanMusic, candReal)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("accès refusé hors du répertoire musique")
	}
	st, err := os.Stat(candReal)
	if err != nil || !st.IsDir() {
		return "", "", fmt.Errorf("répertoire invalide")
	}
	return candReal, ff, nil
}

func (h *Handler) getAnalyzeBaseDir() string {
	if h.analyzeBaseDir != "" {
		return h.analyzeBaseDir
	}
	return "/tmp/pixel_dj_folder_analyze"
}

func (h *Handler) readAnalyzeStatusLocked() FolderAnalyzeStatus {
	stPath := filepath.Join(h.getAnalyzeBaseDir(), "status.json")
	var st FolderAnalyzeStatus
	if b, err := os.ReadFile(stPath); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	if !h.analyzeRunning {
		st.Running = false
	}
	return st
}

func (h *Handler) handleAnalyzeFolderStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		Folder string `json:"folder"`
		Force  bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}

	targetDir, label, err := h.lib.ResolveMusicFolder(req.Folder)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	h.analyzeMu.Lock()
	if h.analyzeRunning {
		st := h.readAnalyzeStatusLocked()
		h.analyzeMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":  "Une analyse de dossier est déjà en cours",
			"status": st,
		})
		return
	}

	baseDir := h.getAnalyzeBaseDir()
	_ = os.MkdirAll(baseDir, 0755)
	stopFile := filepath.Join(baseDir, "stop.txt")
	statusFile := filepath.Join(baseDir, "status.json")
	_ = os.Remove(stopFile)

	initStatus := FolderAnalyzeStatus{
		Running:      true,
		Finished:     false,
		Folder:       label,
		Force:        req.Force,
		CurrentTitle: "",
		Message:      "Démarrage de l'analyse en arrière-plan...",
	}
	_ = writeJSONAtomicFile(statusFile, initStatus)

	pyBin := filepath.Join("skills", "openaudio_dj_mix", "venv", "bin", "python")
	if _, statErr := os.Stat(pyBin); statErr != nil {
		pyBin = "python3"
	}
	workerScript := filepath.Join("skills", "openaudio_dj_mix", "analyze_folder_worker.py")
	forceFlag := "0"
	if req.Force {
		forceFlag = "1"
	}

	cmd := exec.CommandContext(context.Background(), pyBin, workerScript, targetDir, forceFlag, statusFile, stopFile, label)
	cmd.Env = append(os.Environ(),
		"OMP_NUM_THREADS=1",
		"OPENBLAS_NUM_THREADS=1",
		"MKL_NUM_THREADS=1",
		"NUMEXPR_NUM_THREADS=1",
		"NUMBA_NUM_THREADS=1",
	)
	if err := cmd.Start(); err != nil {
		initStatus.Running = false
		initStatus.Finished = true
		initStatus.Message = err.Error()
		_ = writeJSONAtomicFile(statusFile, initStatus)
		h.analyzeMu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Impossible de lancer le worker d'analyse: " + err.Error()})
		return
	}
	h.analyzeRunning = true
	h.analyzeMu.Unlock()

	go func() {
		_ = cmd.Wait()
		h.analyzeMu.Lock()
		h.analyzeRunning = false
		h.analyzeMu.Unlock()
	}()

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "started",
		"job":    initStatus,
	})
}

func (h *Handler) handleAnalyzeFolderStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	h.analyzeMu.Lock()
	st := h.readAnalyzeStatusLocked()
	h.analyzeMu.Unlock()
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handleAnalyzeFolderStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	baseDir := h.getAnalyzeBaseDir()
	_ = os.MkdirAll(baseDir, 0755)
	_ = os.WriteFile(filepath.Join(baseDir, "stop.txt"), []byte("stop"), 0644)
	writeJSON(w, http.StatusOK, map[string]string{"status": "stopping"})
}

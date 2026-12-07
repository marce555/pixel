package djstudio

import (
	"context"
	"encoding/json"
	"fmt"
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

var reValidSessionID = regexp.MustCompile(`^[a-f0-9]{6,32}$`)

// AutoSessionStartRequest configures an OpenAudio-powered Auto-DJ studio session.
type AutoSessionStartRequest struct {
	Folder         string   `json:"folder"`
	StartTrack     string   `json:"start_track"`
	StartMixInSec  *float64 `json:"start_mix_in_sec,omitempty"`
	TransitionType string   `json:"transition_type"`
	Effect         string   `json:"effect"`
	Concierto      bool     `json:"concierto"`
	ShortMix       bool     `json:"short_mix"`
	HandoffTrack   string   `json:"handoff_track"`
	HandoffSec     float64  `json:"handoff_sec"`
	HandoffRate    float64  `json:"handoff_rate"`
}

// AutoChunkMeta mirrors part_XXX.meta.json written by openaudio_dj_mix.
type AutoChunkMeta struct {
	Index            int     `json:"index"`
	Title            string  `json:"title"`
	Artist           string  `json:"artist"`
	Path             string  `json:"path"`
	BPM              float64 `json:"bpm"`
	Camelot          string  `json:"camelot"`
	Key              string  `json:"key"`
	Duration         float64 `json:"duration"`
	ChunkDurationSec float64 `json:"chunk_duration_sec"`
	MixCutSec        float64 `json:"mix_cut_sec,omitempty"`
	TransitionSec    float64 `json:"transition_sec"`
	TransitionNote   string  `json:"transition_note"`
	Pace             string  `json:"pace"`
	ShortMix         bool    `json:"short_mix,omitempty"`
	Forced           bool    `json:"forced,omitempty"`
	IntroTrim        float64 `json:"intro_trim"`
	ChunkIntroSec    float64 `json:"chunk_intro_sec,omitempty"`
	StartTrimSec     float64 `json:"start_trim_sec,omitempty"`
	OutroStart       float64 `json:"outro_start"`
	HandoffSec       float64 `json:"handoff_sec,omitempty"`
	HandoffRate      float64 `json:"handoff_rate,omitempty"`
	DJRationale      string  `json:"dj_rationale,omitempty"`
	DirectorSource   string  `json:"director_source,omitempty"`
}

// AutoQueueSnapshot mirrors queue.json written atomically by openaudio_dj_mix.
type AutoQueueSnapshot struct {
	RenderedMaxIdx int             `json:"rendered_max_idx"`
	Discoteque     bool            `json:"discoteque"`
	ShortMix       bool            `json:"short_mix"`
	Tracks         []AutoChunkMeta `json:"tracks"`
}

func readAutoQueueSnapshot(sessionDir string) AutoQueueSnapshot {
	var snap AutoQueueSnapshot
	if qb, err := os.ReadFile(filepath.Join(sessionDir, "queue.json")); err == nil {
		_ = json.Unmarshal(qb, &snap)
	}
	if db, err := os.ReadFile(filepath.Join(sessionDir, "discoteque.txt")); err == nil {
		snap.Discoteque = strings.TrimSpace(string(db)) == "1"
	}
	if sb, err := os.ReadFile(filepath.Join(sessionDir, "short_mix.txt")); err == nil {
		snap.ShortMix = strings.TrimSpace(string(sb)) == "1"
	}
	return snap
}

func writeJSONAtomicFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (h *Handler) stopActiveAutoSessionLocked() {
	if h.activeAutoDir != "" {
		_ = os.WriteFile(filepath.Join(h.activeAutoDir, "stop.txt"), []byte("stop"), 0644)
		h.activeAutoDir = ""
	}
}

func (h *Handler) handleAutoSessionStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req AutoSessionStartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}

	folder := strings.TrimSpace(req.Folder)
	if folder == "__all__" {
		folder = ""
	}
	transType := strings.TrimSpace(req.TransitionType)
	if transType == "" {
		transType = "auto"
	}
	eff := strings.TrimSpace(req.Effect)
	if eff == "" {
		eff = "auto"
	}
	query := "lance un mix"
	if req.Concierto {
		query = "lance Concierto Discoteque"
	}
	if folder != "" {
		query += " avec " + folder
	}

	handoffRate := req.HandoffRate
	if handoffRate <= 0 {
		handoffRate = 1.0
	}
	payload := map[string]any{
		"json":            true,
		"studio":          true,
		"folder":          folder,
		"start_track":     strings.TrimSpace(req.StartTrack),
		"transition_type": transType,
		"effect":          eff,
		"short_mix":       req.ShortMix,
		"handoff_track":   strings.TrimSpace(req.HandoffTrack),
		"handoff_sec":     req.HandoffSec,
		"handoff_rate":    handoffRate,
		"director_url":    loopDirectorURLFromRequest(r),
		"query":           query,
	}
	if req.StartMixInSec != nil && *req.StartMixInSec >= 0 {
		payload["start_mix_in_sec"] = *req.StartMixInSec
	}
	payloadBytes, _ := json.Marshal(payload)

	pyBin := filepath.Join("skills", "openaudio_dj_mix", "venv", "bin", "python")
	if _, err := os.Stat(pyBin); err != nil {
		pyBin = "python3"
	}
	runScript := filepath.Join("skills", "openaudio_dj_mix", "run.py")

	cmdCtx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, pyBin, runScript, string(payloadBytes))
	out, err := cmd.CombinedOutput()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": fmt.Sprintf("Échec démarrage Auto-DJ Pixel: %v (%s)", err, strings.TrimSpace(string(out))),
		})
		return
	}

	raw := strings.TrimSpace(string(out))
	if idx := strings.Index(raw, "{"); idx > 0 {
		raw = raw[idx:]
	}
	var res struct {
		Status      string  `json:"status"`
		Error       string  `json:"error"`
		Mode        string  `json:"mode"`
		Continuous  bool    `json:"continuous"`
		FolderLabel string  `json:"folder_label"`
		SessionID   string  `json:"session_id"`
		SessionDir  string  `json:"session_dir"`
		AnchorBPM   float64 `json:"anchor_bpm"`
		TrackCount  int     `json:"track_count"`
		Tracks      []any   `json:"tracks"`
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil || res.Status != "ok" || res.SessionID == "" {
		msg := res.Error
		if msg == "" {
			msg = "Réponse invalide d'OpenAudio Auto-DJ"
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": msg})
		return
	}

	h.autoMu.Lock()
	h.stopActiveAutoSessionLocked()
	h.activeAutoDir = res.SessionDir
	h.autoMu.Unlock()

	var part0Meta AutoChunkMeta
	if mBytes, errM := os.ReadFile(filepath.Join(res.SessionDir, "part_000.meta.json")); errM == nil {
		_ = json.Unmarshal(mBytes, &part0Meta)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":       "ok",
		"session_id":   res.SessionID,
		"mode":         res.Mode,
		"continuous":   res.Continuous,
		"folder_label": res.FolderLabel,
		"anchor_bpm":   res.AnchorBPM,
		"track_count":  res.TrackCount,
		"tracks":       res.Tracks,
		"queue":        readAutoQueueSnapshot(res.SessionDir),
		"part0_url":    fmt.Sprintf("/api/dj/auto_session/audio?session=%s&idx=0", res.SessionID),
		"part0_meta":   part0Meta,
	})
}

func (h *Handler) resolveAutoSessionDir(sessionID string) (string, error) {
	sid := strings.TrimSpace(sessionID)
	if !reValidSessionID.MatchString(sid) {
		return "", fmt.Errorf("session invalide")
	}
	base := h.autoBaseDir
	if base == "" {
		base = "/tmp/pixel_openaudio_mix"
	}
	sessionDir := filepath.Join(base, sid)
	if st, err := os.Stat(sessionDir); err != nil || !st.IsDir() {
		return "", fmt.Errorf("session introuvable")
	}
	return sessionDir, nil
}

func (h *Handler) handleAutoSessionChunk(w http.ResponseWriter, r *http.Request) {
	sessionDir, err := h.resolveAutoSessionDir(r.URL.Query().Get("session"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	idx, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("idx")))
	if err != nil || idx < 0 || idx > 999 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "idx invalide"})
		return
	}

	for _, ext := range []string{"flac", "mp3", "wav"} {
		chunkPath := filepath.Join(sessionDir, fmt.Sprintf("part_%03d.%s", idx, ext))
		if _, errR := os.Stat(chunkPath + ".ready"); errR == nil {
			if _, errF := os.Stat(chunkPath); errF == nil {
				var meta AutoChunkMeta
				metaPath := filepath.Join(sessionDir, fmt.Sprintf("part_%03d.meta.json", idx))
				if mb, errM := os.ReadFile(metaPath); errM == nil {
					_ = json.Unmarshal(mb, &meta)
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"ready":     true,
					"idx":       idx,
					"audio_url": fmt.Sprintf("/api/dj/auto_session/audio?session=%s&idx=%d", filepath.Base(sessionDir), idx),
					"meta":      meta,
					"queue":     readAutoQueueSnapshot(sessionDir),
				})
				return
			}
		}
	}

	_, errDone := os.Stat(filepath.Join(sessionDir, "done.txt"))
	if errDone != nil && idx >= 1 {
		h.ensureWorkerAlive(sessionDir, idx)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ready": false,
		"idx":   idx,
		"done":  errDone == nil,
		"queue": readAutoQueueSnapshot(sessionDir),
	})
}

func (h *Handler) ensureWorkerAlive(sessionDir string, wantedIdx int) {
	if _, err := os.Stat(filepath.Join(sessionDir, "stop.txt")); err == nil {
		return
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "plan.json")); err != nil {
		return
	}
	prevTail := filepath.Join(sessionDir, fmt.Sprintf("tail_%03d.npy", wantedIdx-1))
	if _, err := os.Stat(prevTail); err != nil {
		return
	}

	h.autoMu.Lock()
	defer h.autoMu.Unlock()

	pidPath := filepath.Join(sessionDir, "worker.pid")
	if pb, err := os.ReadFile(pidPath); err == nil {
		if pid, errP := strconv.Atoi(strings.TrimSpace(string(pb))); errP == nil && pid > 1 {
			if syscall.Kill(pid, 0) == nil {
				return
			}
		}
	} else if stLog, eL := os.Stat(filepath.Join(sessionDir, "worker.log")); eL == nil && time.Since(stLog.ModTime()) < 15*time.Second {
		return
	}
	// Debounce respawn using lock file mtime (5s) so concurrent polls don't double-spawn
	lockPath := filepath.Join(sessionDir, "worker_respawn.lock")
	if st, err := os.Stat(lockPath); err == nil && time.Since(st.ModTime()) < 5*time.Second {
		return
	}
	_ = os.WriteFile(lockPath, []byte(time.Now().Format(time.RFC3339)), 0644)

	pyBin := filepath.Join("skills", "openaudio_dj_mix", "venv", "bin", "python")
	if _, err := os.Stat(pyBin); err != nil {
		pyBin = "python3"
	}
	workerScript := filepath.Join("skills", "openaudio_dj_mix", "openaudio_mix_worker.py")
	logFile, errLog := os.OpenFile(filepath.Join(sessionDir, "worker.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	cmd := exec.Command(pyBin, workerScript, sessionDir, "--live-stream", "--resume")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if errLog == nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if err := cmd.Start(); err == nil && cmd.Process != nil {
		_ = os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)), 0644)
		go func() {
			_ = cmd.Wait()
			if errLog == nil {
				_ = logFile.Close()
			}
		}()
	} else if errLog == nil {
		_ = logFile.Close()
	}
}

func (h *Handler) handleAutoSessionAudio(w http.ResponseWriter, r *http.Request) {
	sessionDir, err := h.resolveAutoSessionDir(r.URL.Query().Get("session"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	idx, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("idx")))
	if err != nil || idx < 0 || idx > 999 {
		http.Error(w, "idx invalide", http.StatusBadRequest)
		return
	}

	for _, ext := range []string{"flac", "mp3", "wav"} {
		chunkPath := filepath.Join(sessionDir, fmt.Sprintf("part_%03d.%s", idx, ext))
		if _, errR := os.Stat(chunkPath + ".ready"); errR == nil {
			if _, errF := os.Stat(chunkPath); errF == nil {
				// Initialize consumed_pos.txt on chunk 0 without jumping ahead during preload
				posFile := filepath.Join(sessionDir, "consumed_pos.txt")
				if _, errP := os.Stat(posFile); errP != nil || idx == 0 {
					_ = os.WriteFile(posFile, []byte(strconv.Itoa(idx)), 0644)
				}
				http.ServeFile(w, r, chunkPath)
				return
			}
		}
	}
	http.Error(w, "Segment introuvable", http.StatusNotFound)
}

func (h *Handler) handleAutoSessionState(w http.ResponseWriter, r *http.Request) {
	sessionDir, err := h.resolveAutoSessionDir(r.URL.Query().Get("session"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	if rawPos := strings.TrimSpace(r.URL.Query().Get("pos")); rawPos != "" {
		if pos, errP := strconv.Atoi(rawPos); errP == nil && pos >= 0 && pos <= 999 {
			_ = os.WriteFile(filepath.Join(sessionDir, "consumed_pos.txt"), []byte(strconv.Itoa(pos)), 0644)
		}
	}
	_, errDone := os.Stat(filepath.Join(sessionDir, "done.txt"))
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"done":   errDone == nil,
		"queue":  readAutoQueueSnapshot(sessionDir),
	})
}

func (h *Handler) handleAutoSessionMode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		SessionID    string `json:"session_id"`
		Concierto    *bool  `json:"concierto"`
		ShortMix     *bool  `json:"short_mix"`
		TargetIdx    int    `json:"target_idx"`
		RerenderNext bool   `json:"rerender_next"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}
	sessionDir, err := h.resolveAutoSessionDir(body.SessionID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	if body.Concierto != nil {
		val := "0"
		if *body.Concierto {
			val = "1"
		}
		_ = os.WriteFile(filepath.Join(sessionDir, "discoteque.txt"), []byte(val), 0644)
	}
	rerenderedFrom := 0
	if body.ShortMix != nil {
		sval := "0"
		if *body.ShortMix {
			sval = "1"
		}
		_ = os.WriteFile(filepath.Join(sessionDir, "short_mix.txt"), []byte(sval), 0644)
		if body.RerenderNext && body.TargetIdx >= 1 {
			_ = writeJSONAtomicFile(filepath.Join(sessionDir, "mode_rerender.json"), map[string]any{
				"target_idx": body.TargetIdx,
				"short_mix":  *body.ShortMix,
			})
			h.ensureWorkerAlive(sessionDir, body.TargetIdx)
			rerenderedFrom = body.TargetIdx
		}
	}
	snap := readAutoQueueSnapshot(sessionDir)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "ok",
		"discoteque":      snap.Discoteque,
		"short_mix":       snap.ShortMix,
		"rerendered_from": rerenderedFrom,
		"queue":           snap,
	})
}

func (h *Handler) handleAutoSessionQueue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		SessionID      string   `json:"session_id"`
		CurrentIdx     int      `json:"current_idx"`
		TrackPath      string   `json:"track_path"`
		TransitionType string   `json:"transition_type"`
		Concierto      *bool    `json:"concierto"`
		ShortMix       *bool    `json:"short_mix"`
		MixInSec       *float64 `json:"mix_in_sec"`
		MixOutSec      *float64 `json:"mix_out_sec"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}
	sessionDir, err := h.resolveAutoSessionDir(body.SessionID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	validPath, err := h.lib.ValidateMusicPath(body.TrackPath)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if body.Concierto != nil {
		val := "0"
		if *body.Concierto {
			val = "1"
		}
		_ = os.WriteFile(filepath.Join(sessionDir, "discoteque.txt"), []byte(val), 0644)
	}
	if body.ShortMix != nil {
		sval := "0"
		if *body.ShortMix {
			sval = "1"
		}
		_ = os.WriteFile(filepath.Join(sessionDir, "short_mix.txt"), []byte(sval), 0644)
	}

	reqID := fmt.Sprintf("ov_%d", time.Now().UnixNano())
	targetIdx := body.CurrentIdx + 1
	if targetIdx < 1 {
		targetIdx = 1
	}
	payload := map[string]any{
		"req_id":          reqID,
		"target_idx":      targetIdx,
		"track_path":      validPath,
		"transition_type": strings.TrimSpace(body.TransitionType),
	}
	if body.Concierto != nil {
		payload["concierto"] = *body.Concierto
	}
	if body.ShortMix != nil {
		payload["short_mix"] = *body.ShortMix
	}
	if body.MixInSec != nil && *body.MixInSec >= 0 {
		payload["mix_in_sec"] = *body.MixInSec
	}
	if body.MixOutSec != nil && *body.MixOutSec > 0 {
		payload["mix_out_sec"] = *body.MixOutSec
	}
	if err := writeJSONAtomicFile(filepath.Join(sessionDir, "override_next.json"), payload); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	donePath := filepath.Join(sessionDir, "override_done.json")
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if db, errD := os.ReadFile(donePath); errD == nil {
			var ack struct {
				ReqID  string `json:"req_id"`
				Status string `json:"status"`
			}
			if json.Unmarshal(db, &ack) == nil && ack.ReqID == reqID {
				break
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"target_idx": targetIdx,
		"queue":      readAutoQueueSnapshot(sessionDir),
	})
}

func (h *Handler) handleAutoSessionFolder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		SessionID      string `json:"session_id"`
		Folder         string `json:"folder"`
		CurrentIdx     int    `json:"current_idx"`
		TransitionType string `json:"transition_type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}
	sessionDir, err := h.resolveAutoSessionDir(body.SessionID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	folder := strings.TrimSpace(body.Folder)
	if folder == "__all__" {
		folder = ""
	}
	targetIdx := body.CurrentIdx + 1
	if targetIdx < 1 {
		targetIdx = 1
	}
	reqID := fmt.Sprintf("fs_%d", time.Now().UnixNano())
	payload := map[string]any{
		"req_id":          reqID,
		"target_idx":      targetIdx,
		"folder":          folder,
		"transition_type": strings.TrimSpace(body.TransitionType),
	}
	if err := writeJSONAtomicFile(filepath.Join(sessionDir, "folder_switch.json"), payload); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	donePath := filepath.Join(sessionDir, "folder_switch_done.json")
	var ack struct {
		ReqID       string `json:"req_id"`
		Status      string `json:"status"`
		FolderLabel string `json:"folder_label"`
		Error       string `json:"error"`
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if db, errD := os.ReadFile(donePath); errD == nil {
			if json.Unmarshal(db, &ack) == nil && ack.ReqID == reqID {
				break
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
	if ack.ReqID == reqID && ack.Status == "error" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": ack.Error})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":       "ok",
		"target_idx":   targetIdx,
		"folder_label": ack.FolderLabel,
		"queue":        readAutoQueueSnapshot(sessionDir),
	})
}

func (h *Handler) handleAutoSessionMixNow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		SessionID      string  `json:"session_id"`
		CurrentIdx     int     `json:"current_idx"`
		CutSec         float64 `json:"cut_sec"`
		BaseElapsed    float64 `json:"base_elapsed"`
		ChunkDuration  float64 `json:"chunk_duration"`
		TrackPath      string  `json:"track_path"`
		TransitionType string  `json:"transition_type"`
		Concierto      *bool    `json:"concierto"`
		ShortMix       *bool    `json:"short_mix"`
		PinCut         bool     `json:"pin_cut"`
		MixInSec       *float64 `json:"mix_in_sec,omitempty"`
		MixOutSec      *float64 `json:"mix_out_sec,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}
	sessionDir, err := h.resolveAutoSessionDir(body.SessionID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	validPath := ""
	if strings.TrimSpace(body.TrackPath) != "" {
		validPath, err = h.lib.ValidateMusicPath(body.TrackPath)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	if body.Concierto != nil {
		val := "0"
		if *body.Concierto {
			val = "1"
		}
		_ = os.WriteFile(filepath.Join(sessionDir, "discoteque.txt"), []byte(val), 0644)
	}
	if body.ShortMix != nil {
		sval := "0"
		if *body.ShortMix {
			sval = "1"
		}
		_ = os.WriteFile(filepath.Join(sessionDir, "short_mix.txt"), []byte(sval), 0644)
	}

	reqID := fmt.Sprintf("mn_%d", time.Now().UnixNano())
	payload := map[string]any{
		"req_id":          reqID,
		"from_idx":        body.CurrentIdx,
		"cut_sec":         body.CutSec,
		"base_elapsed":    body.BaseElapsed,
		"chunk_duration":  body.ChunkDuration,
		"go_recv_unix":    float64(time.Now().UnixNano()) / 1e9,
		"track_path":      validPath,
		"transition_type": strings.TrimSpace(body.TransitionType),
		"pin_cut":         body.PinCut,
	}
	if body.Concierto != nil {
		payload["concierto"] = *body.Concierto
	}
	if body.ShortMix != nil {
		payload["short_mix"] = *body.ShortMix
	}
	if body.MixInSec != nil && *body.MixInSec >= 0 {
		payload["mix_in_sec"] = *body.MixInSec
	}
	if body.MixOutSec != nil && *body.MixOutSec > 0 {
		payload["mix_out_sec"] = *body.MixOutSec
	}
	if err := writeJSONAtomicFile(filepath.Join(sessionDir, "mix_now.json"), payload); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	h.ensureWorkerAlive(sessionDir, body.CurrentIdx+1)

	donePath := filepath.Join(sessionDir, "mix_now_done.json")
	deadline := time.Now().Add(60 * time.Second)
	var ack struct {
		ReqID   string  `json:"req_id"`
		NextIdx int     `json:"next_idx"`
		CutSec  float64 `json:"cut_sec"`
		Status  string  `json:"status"`
		Error   string  `json:"error"`
	}
	matched := false
	for time.Now().Before(deadline) {
		if db, errD := os.ReadFile(donePath); errD == nil {
			if json.Unmarshal(db, &ack) == nil && ack.ReqID == reqID {
				matched = true
				break
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
	}
	if !matched {
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "Délai dépassé pour le mix immédiat OpenAudio"})
		return
	}
	if ack.Status != "ok" {
		msg := ack.Error
		if msg == "" {
			msg = "Impossible de mixer immédiatement ce segment"
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}

	var nextMeta AutoChunkMeta
	metaPath := filepath.Join(sessionDir, fmt.Sprintf("part_%03d.meta.json", ack.NextIdx))
	if mb, errM := os.ReadFile(metaPath); errM == nil {
		_ = json.Unmarshal(mb, &nextMeta)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "ok",
		"next_idx":  ack.NextIdx,
		"cut_sec":   ack.CutSec,
		"audio_url": fmt.Sprintf("/api/dj/auto_session/audio?session=%s&idx=%d", filepath.Base(sessionDir), ack.NextIdx),
		"meta":      nextMeta,
		"queue":     readAutoQueueSnapshot(sessionDir),
	})
}

func (h *Handler) handleAutoSessionStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		SessionID string `json:"session_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	h.autoMu.Lock()
	h.stopActiveAutoSessionLocked()
	h.autoMu.Unlock()

	if strings.TrimSpace(body.SessionID) != "" {
		if dir, err := h.resolveAutoSessionDir(body.SessionID); err == nil {
			_ = os.WriteFile(filepath.Join(dir, "stop.txt"), []byte("stop"), 0644)
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "stopped"})
}

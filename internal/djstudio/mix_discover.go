package djstudio

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (h *Handler) getDiscoverScriptAndPython() (string, string) {
	pyBin := filepath.Join("skills", "openaudio_dj_mix", "venv", "bin", "python")
	if _, err := os.Stat(pyBin); err != nil {
		pyBin = "python3"
	}
	script := h.discoverScriptPath
	if script == "" {
		script = filepath.Join("skills", "dj_mix_scraper", "run.py")
	}
	return pyBin, script
}

// handleMixDiscoverSearch scrapes specialized DJ & mixing websites (MixesDB, 1001Tracklists,
// RemixRotation Beatport/Traxsource, Deezer DJ Playlists, Official Dance Charts, SongBPM)
// for a thematic keyword, scores genuine Hits and BPM/Camelot compatibility, and returns
// a curated list ready for Hi-Fi yt-dlp download.
func (h *Handler) handleMixDiscoverSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var (
		theme     string
		targetBPM float64
		tolerance float64 = 5.0
		camelot   string
		strictBPM bool
		limit     int = 25
	)

	if r.Method == http.MethodPost {
		var body struct {
			Theme     string  `json:"theme"`
			Query     string  `json:"query"`
			TargetBPM float64 `json:"target_bpm"`
			BPM       float64 `json:"bpm"`
			Tolerance float64 `json:"tolerance"`
			Camelot   string  `json:"camelot"`
			StrictBPM bool    `json:"strict_bpm"`
			Limit     int     `json:"limit"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
			return
		}
		theme = strings.TrimSpace(body.Theme)
		if theme == "" {
			theme = strings.TrimSpace(body.Query)
		}
		targetBPM = body.TargetBPM
		if targetBPM <= 0 {
			targetBPM = body.BPM
		}
		if body.Tolerance > 0 {
			tolerance = body.Tolerance
		}
		camelot = strings.TrimSpace(body.Camelot)
		strictBPM = body.StrictBPM
		if body.Limit > 0 {
			limit = body.Limit
		}
	} else {
		q := r.URL.Query()
		theme = strings.TrimSpace(q.Get("theme"))
		if theme == "" {
			theme = strings.TrimSpace(q.Get("q"))
		}
		if raw := strings.TrimSpace(q.Get("bpm")); raw != "" {
			if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 60 && v <= 200 {
				targetBPM = v
			}
		}
		if raw := strings.TrimSpace(q.Get("tol")); raw != "" {
			if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 1 && v <= 15 {
				tolerance = v
			}
		}
		camelot = strings.TrimSpace(q.Get("camelot"))
		rawStrict := strings.ToLower(strings.TrimSpace(q.Get("strict")))
		strictBPM = rawStrict == "1" || rawStrict == "true" || rawStrict == "yes"
		if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
			if v, err := strconv.Atoi(raw); err == nil && v >= 5 && v <= 50 {
				limit = v
			}
		}
	}

	if theme == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Mot-clé thématique manquant (ex: Italo Disco 80s, French Touch, Afro House)"})
		return
	}
	if limit < 5 {
		limit = 5
	}
	if limit > 50 {
		limit = 50
	}

	pyBin, script := h.getDiscoverScriptAndPython()
	payload, _ := json.Marshal(map[string]any{
		"theme":      theme,
		"target_bpm": targetBPM,
		"tolerance":  tolerance,
		"camelot":    camelot,
		"strict_bpm": strictBPM,
		"limit":      limit,
		"enrich_bpm": true,
	})

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, pyBin, script, "discover", string(payload))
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
			"error": fmt.Sprintf("Erreur scraping thématique DJ : %v (%s)", err, strings.TrimSpace(string(out))),
		})
		return
	}

	var resp map[string]any
	if err := json.Unmarshal(parseLastJSONObject(out), &resp); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Réponse du scraper DJ invalide"})
		return
	}
	if st, _ := resp["status"].(string); st != "ok" {
		writeJSON(w, http.StatusBadRequest, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

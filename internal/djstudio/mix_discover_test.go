package djstudio

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestHandleMixDiscoverSearch(t *testing.T) {
	tmpDir := t.TempDir()
	fakeScript := filepath.Join(tmpDir, "fake_discover.py")
	scriptBody := `#!/usr/bin/env python3
import json, sys
cfg = json.loads(sys.argv[2])
print(json.dumps({
    "status": "ok",
    "theme": cfg.get("theme"),
    "target_bpm": cfg.get("target_bpm", 0),
    "reference_bpm": cfg.get("target_bpm") or 122.0,
    "compatible_count": 2,
    "sources_active": ["MixesDB", "Deezer DJ Playlists", "SongBPM"],
    "elapsed_sec": 0.42,
    "tracks": [
        {
            "artist": "Ryan Paris",
            "title": "Dolce Vita (Extended Mix)",
            "display_title": "Ryan Paris - Dolce Vita (Extended Mix)",
            "yt_query": "Ryan Paris - Dolce Vita (Extended Mix)",
            "bpm": 121.0,
            "camelot": "3B",
            "hit_score": 92,
            "bpm_compat": "exact",
            "sources": ["MixesDB", "Deezer DJ Playlists"]
        }
    ]
}))
`
	if err := os.WriteFile(fakeScript, []byte(scriptBody), 0755); err != nil {
		t.Fatalf("write fake script: %v", err)
	}

	h := NewHandler(tmpDir, tmpDir, filepath.Join(tmpDir, "yt.json"), "")
	h.discoverScriptPath = fakeScript

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// 1. Missing theme -> 400
	reqBad := httptest.NewRequest(http.MethodGet, "/api/dj/discover/search", nil)
	recBad := httptest.NewRecorder()
	mux.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing theme, got %d", recBad.Code)
	}

	// 2. Valid thematic search -> 200 with structured hits
	reqOK := httptest.NewRequest(http.MethodGet, "/api/dj/discover/search?theme=Italo+Disco+80s&bpm=120&tol=4.5&camelot=3B&limit=15", nil)
	recOK := httptest.NewRecorder()
	mux.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", recOK.Code, recOK.Body.String())
	}

	var resp struct {
		Status        string   `json:"status"`
		Theme         string   `json:"theme"`
		TargetBPM     float64  `json:"target_bpm"`
		SourcesActive []string `json:"sources_active"`
		Tracks        []struct {
			DisplayTitle string  `json:"display_title"`
			BPM          float64 `json:"bpm"`
			Camelot      string  `json:"camelot"`
		} `json:"tracks"`
	}
	if err := json.Unmarshal(recOK.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Status != "ok" || resp.Theme != "Italo Disco 80s" || resp.TargetBPM != 120 {
		t.Fatalf("unexpected metadata: %+v", resp)
	}
	if len(resp.Tracks) != 1 || resp.Tracks[0].BPM != 121.0 || resp.Tracks[0].Camelot != "3B" {
		t.Fatalf("unexpected tracks: %+v", resp.Tracks)
	}
}

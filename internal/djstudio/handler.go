package djstudio

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/marce555/pixel/internal/resourceagent"
)

// Handler provides all HTTP endpoints for the Pixel DJ Studio web/desktop UI.
type Handler struct {
	lib            *Library
	recorder       *RecorderStore
	youtube        *YouTubeClient
	artwork        string
	stateMu        sync.Mutex
	oauthState     string
	onLaunchAuto   func(query string) (string, error)
	autoMu         sync.Mutex
	activeAutoDir  string
	autoBaseDir    string
	analyzeMu      sync.Mutex
	analyzeRunning bool
	analyzeBaseDir string
	ytBlockMu      sync.Mutex
	ytBlockRunning bool
	ytBlockCmd     *exec.Cmd
	ytBlockCancel  context.CancelFunc
	ytBlockBaseDir     string
	ytScriptPath       string
	discoverScriptPath string
	flx4Mu             sync.Mutex
	flx4WriteMu     sync.Mutex
	flx4Writer      io.Writer
	flx4Cancel      func()
	directorAdvisor DirectorDecisionFunc
}

// NewHandler creates a ready-to-mount djstudio Handler.
func NewHandler(musicDir, recordingsDir, youtubeConfigPath, artworkPath string) *Handler {
	return &Handler{
		lib:      NewLibrary(musicDir),
		recorder: NewRecorderStore(recordingsDir),
		youtube:  NewYouTubeClient(youtubeConfigPath),
		artwork:  artworkPath,
	}
}

// SetAutoMixLauncher registers an optional callback to launch headless Pixel/OpenAudio continuous Auto-DJ.
func (h *Handler) SetAutoMixLauncher(fn func(query string) (string, error)) {
	h.onLaunchAuto = fn
}

// RegisterRoutes attaches all DJ Studio routes onto mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/dj", h.handleDJPage)
	mux.HandleFunc("/api/dj/studio/heartbeat", h.handleDJStudioHeartbeat)
	mux.HandleFunc("/api/dj/folders", h.handleFolders)
	mux.HandleFunc("/api/dj/browse", h.handleBrowse)
	mux.HandleFunc("/api/dj/sources", h.handleSources)
	mux.HandleFunc("/api/dj/library", h.handleLibrary)
	mux.HandleFunc("/api/dj/stream", h.handleStream)
	mux.HandleFunc("/api/dj/waveform", h.handleWaveform)
	mux.HandleFunc("/api/dj/analyze", h.handleAnalyze)
	mux.HandleFunc("/api/dj/cue", h.handleCueUpdate)
	mux.HandleFunc("/api/dj/analyze_folder", h.handleAnalyzeFolderStart)
	mux.HandleFunc("/api/dj/analyze_folder/status", h.handleAnalyzeFolderStatus)
	mux.HandleFunc("/api/dj/analyze_folder/stop", h.handleAnalyzeFolderStop)
	mux.HandleFunc("/api/dj/yt/search", h.handleYTSearch)
	mux.HandleFunc("/api/dj/yt/preview", h.handleYTPreview)
	mux.HandleFunc("/api/dj/yt/download", h.handleYTDownload)
	mux.HandleFunc("/api/dj/yt/download/status", h.handleYTDownloadStatus)
	mux.HandleFunc("/api/dj/discover/search", h.handleMixDiscoverSearch)
	mux.HandleFunc("/api/dj/yt/block/start", h.handleYTBlockStart)
	mux.HandleFunc("/api/dj/yt/block/status", h.handleYTBlockStatus)
	mux.HandleFunc("/api/dj/yt/block/stop", h.handleYTBlockStop)
	mux.HandleFunc("/api/dj/hid/status", h.handleHIDStatus)
	mux.HandleFunc("/api/dj/hid/events", h.handleHIDEvents)
	mux.HandleFunc("/api/dj/hid/leds", h.handleHIDLEDs)
	mux.HandleFunc("/api/dj/midi/flx4/status", h.handleFLX4Status)
	mux.HandleFunc("/api/dj/midi/flx4/events", h.handleFLX4Events)
	mux.HandleFunc("/api/dj/midi/flx4/send", h.handleFLX4Send)
	mux.HandleFunc("/api/dj/audio/routing", h.handleAudioRouting)
	mux.HandleFunc("/api/dj/auto_headless", h.handleAutoHeadless)
	mux.HandleFunc("/api/dj/auto_session/start", h.handleAutoSessionStart)
	mux.HandleFunc("/api/dj/auto_session/chunk", h.handleAutoSessionChunk)
	mux.HandleFunc("/api/dj/auto_session/audio", h.handleAutoSessionAudio)
	mux.HandleFunc("/api/dj/auto_session/state", h.handleAutoSessionState)
	mux.HandleFunc("/api/dj/auto_session/queue", h.handleAutoSessionQueue)
	mux.HandleFunc("/api/dj/auto_session/folder", h.handleAutoSessionFolder)
	mux.HandleFunc("/api/dj/auto_session/mix_now", h.handleAutoSessionMixNow)
	mux.HandleFunc("/api/dj/auto_session/mode", h.handleAutoSessionMode)
	mux.HandleFunc("/api/dj/auto_session/stop", h.handleAutoSessionStop)
	mux.HandleFunc("/api/dj/director/decide", h.handleDirectorDecide)
	mux.HandleFunc("/api/dj/director/telemetry", h.handleDirectorTelemetry)
	mux.HandleFunc("/api/dj/director/command", h.handleDirectorCommand)
	mux.HandleFunc("/api/dj/recordings", h.handleRecordings)
	mux.HandleFunc("/api/dj/recordings/save", h.handleSaveRecording)
	mux.HandleFunc("/api/dj/recordings/audio", h.handleRecordingAudio)
	mux.HandleFunc("/api/dj/youtube/status", h.handleYouTubeStatus)
	mux.HandleFunc("/api/dj/youtube/config", h.handleYouTubeConfig)
	mux.HandleFunc("/api/dj/youtube/auth", h.handleYouTubeAuth)
	mux.HandleFunc("/api/dj/youtube/oauth_callback", h.handleYouTubeCallback)
	mux.HandleFunc("/api/dj/youtube/publish", h.handleYouTubePublish)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (h *Handler) handleDJPage(w http.ResponseWriter, r *http.Request) {
	resourceagent.SetDJStudioActive(true, resourceagent.DefaultDJStudioLease)
	w.Header().Set("Cache-Control", "no-store, must-revalidate")
	http.ServeFile(w, r, filepath.Join("web", "dj.html"))
}

func (h *Handler) handleDJStudioHeartbeat(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, resourceagent.GetDJStudioStatus())
	case http.MethodPost:
		active := true
		var body struct {
			Active *bool `json:"active"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Active != nil {
				active = *body.Active
			}
		}
		resourceagent.SetDJStudioActive(active, resourceagent.DefaultDJStudioLease)
		writeJSON(w, http.StatusOK, resourceagent.GetDJStudioStatus())
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (h *Handler) handleFolders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	folders, err := h.lib.ListFolders()
	if err != nil && !os.IsNotExist(err) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"folders": folders,
		"sources": h.lib.ListSources(),
	})
}

func (h *Handler) handleBrowse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	res, err := h.lib.BrowseDir(r.URL.Query().Get("dir"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleSources(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var body struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
			return
		}
		added, err := h.lib.AddCustomSource(body.Path)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "ok",
			"path":    added,
			"sources": h.lib.ListSources(),
		})
	case http.MethodDelete:
		var body struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
			return
		}
		h.lib.RemoveCustomSource(body.Path)
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "ok",
			"sources": h.lib.ListSources(),
		})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (h *Handler) handleLibrary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	folder := r.URL.Query().Get("folder")
	query := r.URL.Query().Get("q")
	tracks, err := h.lib.ListTracks(folder, query)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tracks": tracks, "count": len(tracks)})
}

func (h *Handler) handleStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rawPath := r.URL.Query().Get("path")
	validPath, err := h.lib.ValidateMusicPath(rawPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	http.ServeFile(w, r, validPath)
}

func (h *Handler) handleWaveform(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	rawPath := r.URL.Query().Get("path")
	buckets, _ := strconv.Atoi(r.URL.Query().Get("buckets"))
	wf, err := h.lib.GetWaveform(r.Context(), rawPath, buckets)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, wf)
}

func (h *Handler) handleAnalyze(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}
	item, err := h.lib.AnalyzeTrack(r.Context(), body.Path)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "track": item})
}

func (h *Handler) handleCueUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		Path       string   `json:"path"`
		IntroTrim  *float64 `json:"intro_trim"`
		OutroStart *float64 `json:"outro_start"`
		ShortMix   bool     `json:"short_mix"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}
	item, err := h.lib.UpdateTrackCue(body.Path, body.IntroTrim, body.OutroStart, body.ShortMix)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "track": item})
}

func (h *Handler) handleAutoHeadless(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if h.onLaunchAuto == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "lanceur Auto-DJ non configuré"})
		return
	}
	var body struct {
		Query string `json:"query"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if strings.TrimSpace(body.Query) == "" {
		body.Query = "lance un mix"
	}
	msg, err := h.onLaunchAuto(body.Query)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "message": msg})
}

func (h *Handler) handleRecordings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	list, err := h.recorder.List()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recordings": list})
}

func (h *Handler) handleSaveRecording(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if err := r.ParseMultipartForm(256 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "formulaire multipart invalide: " + err.Error()})
		return
	}
	file, header, err := r.FormFile("audio")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "champ audio manquant"})
		return
	}
	defer file.Close()

	rawBytes, err := io.ReadAll(io.LimitReader(file, 512<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	title := r.FormValue("title")
	durSec, _ := strconv.ParseFloat(r.FormValue("duration_sec"), 64)
	var tracklist []TracklistEntry
	if tl := strings.TrimSpace(r.FormValue("tracklist")); tl != "" {
		_ = json.Unmarshal([]byte(tl), &tracklist)
	}
	inExt := filepath.Ext(header.Filename)
	meta, err := h.recorder.SaveRecordedAudio(r.Context(), rawBytes, inExt, title, durSec, tracklist)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "recording": meta})
}

func (h *Handler) handleRecordingAudio(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	meta, err := h.recorder.Get(id)
	if err != nil {
		http.Error(w, "Enregistrement introuvable", http.StatusNotFound)
		return
	}
	if _, err := os.Stat(meta.AudioPath); err != nil {
		http.Error(w, "Fichier audio absent", http.StatusNotFound)
		return
	}
	http.ServeFile(w, r, meta.AudioPath)
}

func (h *Handler) handleYouTubeStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.youtube.Status())
}

func (h *Handler) handleYouTubeConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}
	if err := h.youtube.SaveClientCredentials(body.ClientID, body.ClientSecret); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "youtube": h.youtube.Status()})
}

func (h *Handler) redirectURIForRequest(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if strings.TrimSpace(host) == "" {
		host = "127.0.0.1:8080"
	}
	return fmt.Sprintf("%s://%s/api/dj/youtube/oauth_callback", scheme, host)
}

func (h *Handler) handleYouTubeAuth(w http.ResponseWriter, r *http.Request) {
	buf := make([]byte, 12)
	_, _ = rand.Read(buf)
	state := hex.EncodeToString(buf)

	h.stateMu.Lock()
	h.oauthState = state
	h.stateMu.Unlock()

	authURL, err := h.youtube.BuildAuthURL(h.redirectURIForRequest(r), state)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"auth_url": authURL})
}

func (h *Handler) handleYouTubeCallback(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	h.stateMu.Lock()
	expected := h.oauthState
	h.stateMu.Unlock()
	if code == "" || (expected != "" && state != expected) {
		http.Error(w, "Autorisation YouTube refusée ou state invalide", http.StatusBadRequest)
		return
	}
	if err := h.youtube.ExchangeAuthCode(r.Context(), code, h.redirectURIForRequest(r)); err != nil {
		http.Error(w, "Erreur OAuth2 YouTube : "+err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(`<!DOCTYPE html><html><body style="background:#0b0f19;color:#f3f4f6;font-family:sans-serif;text-align:center;padding:48px;">
<h2>Chaîne YouTube connectée à Pixel DJ Studio !</h2>
<p>Tu peux fermer cet onglet et cliquer sur « Publier sur YouTube ».</p>
<script>setTimeout(()=>window.close(), 1500);</script>
</body></html>`))
}

func (h *Handler) handleYouTubePublish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		RecordingID string   `json:"recording_id"`
		Title       string   `json:"title"`
		Description string   `json:"description"`
		Privacy     string   `json:"privacy"`
		Tags        []string `json:"tags"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}

	meta, err := h.recorder.Get(strings.TrimSpace(body.RecordingID))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Enregistrement introuvable"})
		return
	}
	pubTitle := strings.TrimSpace(body.Title)
	if pubTitle == "" {
		pubTitle = meta.Title
	}
	fullDesc := FormatYouTubeDescription(meta, body.Description)

	videoPath := meta.VideoPath
	if videoPath == "" {
		videoPath, err = h.recorder.RenderYouTubeVideo(r.Context(), meta, h.artwork)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		meta.VideoPath = videoPath
		_ = h.recorder.SaveMeta(meta)
	} else if _, statErr := os.Stat(videoPath); statErr != nil {
		videoPath, err = h.recorder.RenderYouTubeVideo(r.Context(), meta, h.artwork)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		meta.VideoPath = videoPath
		_ = h.recorder.SaveMeta(meta)
	}

	vidID, vidURL, err := h.youtube.PublishVideo(r.Context(), videoPath, pubTitle, fullDesc, body.Privacy, body.Tags)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	meta.YouTubeID = vidID
	meta.YouTubeURL = vidURL
	_ = h.recorder.SaveMeta(meta)

	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"youtube_id":  vidID,
		"youtube_url": vidURL,
		"recording":   meta,
	})
}

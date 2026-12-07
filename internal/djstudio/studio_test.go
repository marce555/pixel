package djstudio

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLibraryListingSecurityAndCacheMerge(t *testing.T) {
	tmp := t.TempDir()
	musicDir := filepath.Join(tmp, "Musique")
	sub := filepath.Join(musicDir, "discoteque-80s")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	trackPath := filepath.Join(sub, "Madonna - Into the Groove (12'' Version).mp3")
	if err := os.WriteFile(trackPath, []byte("ID3mockdata"), 0644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(tmp, "secret.mp3")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0644); err != nil {
		t.Fatal(err)
	}

	cacheFile := filepath.Join(tmp, "analysis_cache.json")
	cachePayload := map[string]cachedTrackMeta{
		trackPath: {
			Path:       trackPath,
			Title:      "Into the Groove (12'' Version)",
			Artist:     "Madonna",
			Duration:   516.12,
			BPM:        117.14,
			Camelot:    "5B",
			KeyName:    "Eb",
			IntroTrim:  15.3,
			OutroStart: 441.2,
			HPSSDone:   true,
		},
	}
	rawCache, _ := json.Marshal(cachePayload)
	_ = os.WriteFile(cacheFile, rawCache, 0644)

	lib := &Library{
		musicDir:      musicDir,
		cacheFile:     cacheFile,
		waveformCache: make(map[string]WaveformData),
	}

	folders, err := lib.ListFolders()
	if err != nil {
		t.Fatalf("ListFolders error: %v", err)
	}
	if len(folders) != 1 || folders[0] != "discoteque-80s" {
		t.Fatalf("unexpected folders: %v", folders)
	}

	tracks, err := lib.ListTracks("discoteque-80s", "madonna")
	if err != nil {
		t.Fatalf("ListTracks error: %v", err)
	}
	if len(tracks) != 1 {
		t.Fatalf("expected 1 track, got %d", len(tracks))
	}
	if tracks[0].BPM != 117.14 || tracks[0].Camelot != "5B" || tracks[0].OutroStart != 441.2 || !tracks[0].Analyzed {
		t.Fatalf("unexpected merged track metadata: %+v", tracks[0])
	}

	// Path traversal / outside-music-dir must be rejected
	if _, err := lib.ValidateMusicPath(outsideFile); err == nil {
		t.Fatalf("expected ValidateMusicPath to reject outside file")
	}
	if _, err := lib.ValidateMusicPath(filepath.Join(musicDir, "..", "secret.mp3")); err == nil {
		t.Fatalf("expected ValidateMusicPath to reject traversal path")
	}
	valid, err := lib.ValidateMusicPath(trackPath)
	if err != nil || valid == "" {
		t.Fatalf("expected valid track path to succeed, got %v", err)
	}
}

func TestWaveformAndRecordingSaveWithFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	tmp := t.TempDir()
	musicDir := filepath.Join(tmp, "Musique")
	sub := filepath.Join(musicDir, "Hits")
	_ = os.MkdirAll(sub, 0755)
	wavPath := filepath.Join(sub, "Synth - Beat Test.wav")

	// Generate 2s test WAV via ffmpeg
	cmd := exec.Command("ffmpeg", "-y", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=2", wavPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate wav failed: %v %s", err, string(out))
	}

	recDir := filepath.Join(tmp, "Mixes")
	h := NewHandler(musicDir, recDir, filepath.Join(tmp, "yt.json"), "")
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// 1. Waveform endpoint
	reqWF := httptest.NewRequest(http.MethodGet, "/api/dj/waveform?path="+url.QueryEscape(wavPath)+"&buckets=120", nil)
	recWF := httptest.NewRecorder()
	mux.ServeHTTP(recWF, reqWF)
	if recWF.Code != http.StatusOK {
		t.Fatalf("waveform status=%d body=%s", recWF.Code, recWF.Body.String())
	}
	var wf WaveformData
	if err := json.Unmarshal(recWF.Body.Bytes(), &wf); err != nil {
		t.Fatalf("unmarshal waveform failed: %v", err)
	}
	if len(wf.Peaks) != 120 || wf.Duration < 1.5 {
		t.Fatalf("unexpected waveform: len=%d dur=%.2f", len(wf.Peaks), wf.Duration)
	}

	// 2. Save recording endpoint (uploads WAV -> converts to FLAC + metadata)
	rawWav, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("audio", "live.wav")
	_, _ = fw.Write(rawWav)
	_ = mw.WriteField("title", "80s Live Mix Test")
	_ = mw.WriteField("duration_sec", "124.5")
	_ = mw.WriteField("tracklist", `[{"offset_sec":0,"artist":"Madonna","title":"Into the Groove"},{"offset_sec":65,"artist":"Billy Ocean","title":"Get Outta My Dreams"}]`)
	_ = mw.Close()

	reqSave := httptest.NewRequest(http.MethodPost, "/api/dj/recordings/save", &body)
	reqSave.Header.Set("Content-Type", mw.FormDataContentType())
	recSave := httptest.NewRecorder()
	mux.ServeHTTP(recSave, reqSave)
	if recSave.Code != http.StatusOK {
		t.Fatalf("save recording failed: status=%d body=%s", recSave.Code, recSave.Body.String())
	}
	var saveResp struct {
		Status    string        `json:"status"`
		Recording RecordingMeta `json:"recording"`
	}
	if err := json.Unmarshal(recSave.Body.Bytes(), &saveResp); err != nil {
		t.Fatal(err)
	}
	if saveResp.Recording.ID == "" || !strings.HasSuffix(saveResp.Recording.AudioPath, ".flac") {
		t.Fatalf("unexpected saved recording: %+v", saveResp.Recording)
	}
	if _, err := os.Stat(saveResp.Recording.AudioPath); err != nil {
		t.Fatalf("expected FLAC file on disk: %v", err)
	}

	desc := FormatYouTubeDescription(saveResp.Recording, "Session test")
	if !strings.Contains(desc, "00:00 Madonna - Into the Groove") || !strings.Contains(desc, "01:05 Billy Ocean - Get Outta My Dreams") {
		t.Fatalf("unexpected chapter description:\n%s", desc)
	}
}

func TestYouTubeOAuthAndResumableUploadMock(t *testing.T) {
	tmp := t.TempDir()
	vidPath := filepath.Join(tmp, "mix.mp4")
	_ = os.WriteFile(vidPath, []byte("FAKE_MP4_PAYLOAD_DATA"), 0644)

	var srvURL string
	mockYT := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok_abc","refresh_token":"ref_xyz","expires_in":3600}`))
		case r.URL.Path == "/upload" && r.Method == http.MethodPost:
			if r.Header.Get("Authorization") != "Bearer tok_abc" {
				http.Error(w, "missing bearer", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Location", srvURL+"/session_put")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/session_put" && r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			if string(b) != "FAKE_MP4_PAYLOAD_DATA" {
				http.Error(w, "bad upload bytes", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"yt_vid_999"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockYT.Close()
	srvURL = mockYT.URL

	yt := NewYouTubeClient(filepath.Join(tmp, "youtube_oauth.json"))
	yt.tokenEndpoint = srvURL + "/token"
	yt.uploadEndpoint = srvURL + "/upload"

	if err := yt.SaveClientCredentials("cid-123", "csec-456"); err != nil {
		t.Fatal(err)
	}
	authURL, err := yt.BuildAuthURL("http://127.0.0.1:8080/api/dj/youtube/oauth_callback", "st1")
	if err != nil || !strings.Contains(authURL, "cid-123") || !strings.Contains(authURL, "youtube.upload") {
		t.Fatalf("unexpected auth URL: %s err=%v", authURL, err)
	}
	if err := yt.ExchangeAuthCode(context.Background(), "code_123", "http://127.0.0.1:8080/api/dj/youtube/oauth_callback"); err != nil {
		t.Fatalf("ExchangeAuthCode failed: %v", err)
	}
	if st := yt.Status(); st["connected"] != true {
		t.Fatalf("expected connected=true, got %+v", st)
	}

	vidID, vidURL, err := yt.PublishVideo(context.Background(), vidPath, "80s Mix", "Desc", "unlisted", nil)
	if err != nil {
		t.Fatalf("PublishVideo failed: %v", err)
	}
	if vidID != "yt_vid_999" || vidURL != "https://www.youtube.com/watch?v=yt_vid_999" {
		t.Fatalf("unexpected video result: %s %s", vidID, vidURL)
	}
}

func TestAutoSessionChunkAudioAndStop(t *testing.T) {
	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "auto_base")
	sid := "abcdef12"
	sdir := filepath.Join(baseDir, sid)
	if err := os.MkdirAll(sdir, 0755); err != nil {
		t.Fatal(err)
	}

	chunkPayload := []byte("FAKE_FLAC_CHUNK_DATA")
	chunkPath := filepath.Join(sdir, "part_000.flac")
	if err := os.WriteFile(chunkPath, chunkPayload, 0644); err != nil {
		t.Fatal(err)
	}
	metaJSON := `{"index":0,"title":"Blue Monday","artist":"New Order","bpm":130.5,"camelot":"8A","chunk_duration_sec":42.5,"transition_sec":10.0,"transition_note":"stem_echo_out","pace":"direct"}`
	if err := os.WriteFile(filepath.Join(sdir, "part_000.meta.json"), []byte(metaJSON), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(chunkPath+".ready", []byte("ok"), 0644); err != nil {
		t.Fatal(err)
	}

	h := NewHandler(filepath.Join(tmp, "Musique"), filepath.Join(tmp, "Mixes"), filepath.Join(tmp, "yt.json"), "")
	h.autoBaseDir = baseDir
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// 1. Invalid session ID -> 404 JSON
	reqInv := httptest.NewRequest(http.MethodGet, "/api/dj/auto_session/chunk?session=invalid!&idx=0", nil)
	recInv := httptest.NewRecorder()
	mux.ServeHTTP(recInv, reqInv)
	if recInv.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for invalid session, got %d body=%s", recInv.Code, recInv.Body.String())
	}

	// 2. Ready chunk poll returns metadata and audio URL
	reqChunk := httptest.NewRequest(http.MethodGet, "/api/dj/auto_session/chunk?session="+sid+"&idx=0", nil)
	recChunk := httptest.NewRecorder()
	mux.ServeHTTP(recChunk, reqChunk)
	if recChunk.Code != http.StatusOK {
		t.Fatalf("expected 200 for ready chunk, got %d body=%s", recChunk.Code, recChunk.Body.String())
	}
	var chunkResp struct {
		Ready    bool          `json:"ready"`
		Idx      int           `json:"idx"`
		AudioURL string        `json:"audio_url"`
		Meta     AutoChunkMeta `json:"meta"`
	}
	if err := json.Unmarshal(recChunk.Body.Bytes(), &chunkResp); err != nil {
		t.Fatal(err)
	}
	if !chunkResp.Ready || chunkResp.Meta.Title != "Blue Monday" || chunkResp.Meta.TransitionNote != "stem_echo_out" {
		t.Fatalf("unexpected chunk response: %+v", chunkResp)
	}

	// 3. Unready future chunk returns ready=false, done=false
	reqWait := httptest.NewRequest(http.MethodGet, "/api/dj/auto_session/chunk?session="+sid+"&idx=1", nil)
	recWait := httptest.NewRecorder()
	mux.ServeHTTP(recWait, reqWait)
	if recWait.Code != http.StatusOK || !strings.Contains(recWait.Body.String(), `"ready":false`) {
		t.Fatalf("unexpected wait response: code=%d body=%s", recWait.Code, recWait.Body.String())
	}

	// 4. Audio fetch serves payload and initializes consumed_pos.txt
	reqAudio := httptest.NewRequest(http.MethodGet, chunkResp.AudioURL, nil)
	recAudio := httptest.NewRecorder()
	mux.ServeHTTP(recAudio, reqAudio)
	if recAudio.Code != http.StatusOK || recAudio.Body.String() != string(chunkPayload) {
		t.Fatalf("unexpected audio response: code=%d body=%q", recAudio.Code, recAudio.Body.String())
	}
	posBytes, err := os.ReadFile(filepath.Join(sdir, "consumed_pos.txt"))
	if err != nil || strings.TrimSpace(string(posBytes)) != "0" {
		t.Fatalf("expected consumed_pos.txt=0, got %q err=%v", string(posBytes), err)
	}

	// 4b. Mode toggle writes discoteque.txt & state updates consumed_pos.txt + returns queue
	_ = os.WriteFile(filepath.Join(sdir, "queue.json"), []byte(`{"rendered_max_idx":0,"discoteque":false,"tracks":[{"index":1,"title":"Blue Monday","artist":"New Order"}]}`), 0644)
	reqMode := httptest.NewRequest(http.MethodPost, "/api/dj/auto_session/mode", strings.NewReader(`{"session_id":"`+sid+`","concierto":true}`))
	reqMode.Header.Set("Content-Type", "application/json")
	recMode := httptest.NewRecorder()
	mux.ServeHTTP(recMode, reqMode)
	if recMode.Code != http.StatusOK || !strings.Contains(recMode.Body.String(), `"discoteque":true`) {
		t.Fatalf("mode toggle failed: code=%d body=%s", recMode.Code, recMode.Body.String())
	}
	reqState := httptest.NewRequest(http.MethodGet, "/api/dj/auto_session/state?session="+sid+"&pos=1", nil)
	recState := httptest.NewRecorder()
	mux.ServeHTTP(recState, reqState)
	if recState.Code != http.StatusOK || !strings.Contains(recState.Body.String(), "Blue Monday") {
		t.Fatalf("state failed: code=%d body=%s", recState.Code, recState.Body.String())
	}
	posBytes2, _ := os.ReadFile(filepath.Join(sdir, "consumed_pos.txt"))
	if strings.TrimSpace(string(posBytes2)) != "1" {
		t.Fatalf("expected consumed_pos.txt=1, got %q", string(posBytes2))
	}

	// 5. Stop writes stop.txt
	reqStop := httptest.NewRequest(http.MethodPost, "/api/dj/auto_session/stop", strings.NewReader(`{"session_id":"`+sid+`"}`))
	reqStop.Header.Set("Content-Type", "application/json")
	recStop := httptest.NewRecorder()
	mux.ServeHTTP(recStop, reqStop)
	if recStop.Code != http.StatusOK {
		t.Fatalf("stop failed: code=%d body=%s", recStop.Code, recStop.Body.String())
	}
	if _, err := os.Stat(filepath.Join(sdir, "stop.txt")); err != nil {
		t.Fatalf("expected stop.txt to be created: %v", err)
	}
}

func TestFolderAnalyzeEndpointsAndTraversal(t *testing.T) {
	tmp := t.TempDir()
	musicDir := filepath.Join(tmp, "Musique")
	hitsDir := filepath.Join(musicDir, "Hits80")
	_ = os.MkdirAll(hitsDir, 0755)

	h := NewHandler(musicDir, filepath.Join(tmp, "Mixes"), filepath.Join(tmp, "yt.json"), "")
	h.analyzeBaseDir = filepath.Join(tmp, "analyze_state")
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// 1. Traversal rejected
	reqBad := httptest.NewRequest(http.MethodPost, "/api/dj/analyze_folder", strings.NewReader(`{"folder":"../../etc","force":false}`))
	reqBad.Header.Set("Content-Type", "application/json")
	recBad := httptest.NewRecorder()
	mux.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on folder traversal, got %d body=%s", recBad.Code, recBad.Body.String())
	}

	// 2. Valid folder resolution
	resolved, label, err := h.lib.ResolveMusicFolder("Hits80")
	if err != nil || label != "Hits80" || !strings.HasSuffix(resolved, "Hits80") {
		t.Fatalf("expected resolved Hits80 folder, got resolved=%q label=%q err=%v", resolved, label, err)
	}

	// 3. Status returns running=false cleanly when idle
	reqSt := httptest.NewRequest(http.MethodGet, "/api/dj/analyze_folder/status", nil)
	recSt := httptest.NewRecorder()
	mux.ServeHTTP(recSt, reqSt)
	if recSt.Code != http.StatusOK || !strings.Contains(recSt.Body.String(), `"running":false`) {
		t.Fatalf("expected idle status, got code=%d body=%s", recSt.Code, recSt.Body.String())
	}

	// 4. Stop writes stop.txt gracefully
	reqStop := httptest.NewRequest(http.MethodPost, "/api/dj/analyze_folder/stop", nil)
	recStop := httptest.NewRecorder()
	mux.ServeHTTP(recStop, reqStop)
	if recStop.Code != http.StatusOK {
		t.Fatalf("stop failed: code=%d body=%s", recStop.Code, recStop.Body.String())
	}
	if _, err := os.Stat(filepath.Join(h.analyzeBaseDir, "stop.txt")); err != nil {
		t.Fatalf("expected analyze stop.txt to be created: %v", err)
	}
}

func TestHerculesMK2HIDDetectionAndStatus(t *testing.T) {
	if !IsHerculesMK2Uevent("HID_ID=0003:000006F8:0000B100\nHID_NAME=Hercules DJ Console Mk2") {
		t.Fatalf("expected IsHerculesMK2Uevent to match 06F8:B100")
	}
	if IsHerculesMK2Uevent("HID_ID=0003:0000046D:0000C52B\nHID_NAME=Logitech Receiver") {
		t.Fatalf("did not expect non-Hercules receiver to match")
	}

	tmp := t.TempDir()
	sysDir := filepath.Join(tmp, "sys")
	devDir := filepath.Join(tmp, "dev")
	_ = os.MkdirAll(filepath.Join(sysDir, "hidraw2", "device"), 0755)
	_ = os.MkdirAll(devDir, 0755)
	_ = os.WriteFile(filepath.Join(sysDir, "hidraw2", "device", "uevent"), []byte("HID_ID=0003:000006F8:0000B100\n"), 0644)
	_ = os.WriteFile(filepath.Join(devDir, "hidraw2"), []byte{}, 0644)

	dev, found := findHerculesMK2InSysfs(sysDir, devDir)
	if !found || dev != filepath.Join(devDir, "hidraw2") {
		t.Fatalf("expected hidraw2 to match, got found=%v dev=%q", found, dev)
	}

	h := NewHandler(filepath.Join(tmp, "Musique"), filepath.Join(tmp, "Mixes"), filepath.Join(tmp, "yt.json"), "")
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	req := httptest.NewRequest(http.MethodGet, "/api/dj/hid/status", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"0x06f8"`) {
		t.Fatalf("unexpected hid status response: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAutoSessionModeShortMixToggleAndRerender(t *testing.T) {
	tmp := t.TempDir()
	sid := "abcdef123456"
	sessDir := filepath.Join(tmp, "auto", sid)
	if err := os.MkdirAll(sessDir, 0755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(sessDir, "stop.txt"), []byte("stop"), 0644)

	h := NewHandler(filepath.Join(tmp, "Musique"), filepath.Join(tmp, "Mixes"), filepath.Join(tmp, "yt.json"), "")
	h.autoBaseDir = filepath.Join(tmp, "auto")
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	body := strings.NewReader(`{"session_id":"` + sid + `","short_mix":true,"target_idx":2,"rerender_next":true}`)
	req := httptest.NewRequest(http.MethodPost, "/api/dj/auto_session/mode", body)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		Status         string            `json:"status"`
		ShortMix       bool              `json:"short_mix"`
		RerenderedFrom int               `json:"rerendered_from"`
		Queue          AutoQueueSnapshot `json:"queue"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if !resp.ShortMix || !resp.Queue.ShortMix || resp.RerenderedFrom != 2 {
		t.Fatalf("unexpected short_mix mode response: %+v", resp)
	}
	rawFlag, err := os.ReadFile(filepath.Join(sessDir, "short_mix.txt"))
	if err != nil || strings.TrimSpace(string(rawFlag)) != "1" {
		t.Fatalf("expected short_mix.txt='1', got %q (err=%v)", string(rawFlag), err)
	}
	if _, err := os.Stat(filepath.Join(sessDir, "mode_rerender.json")); err != nil {
		t.Fatalf("expected mode_rerender.json to be created: %v", err)
	}
}

func TestHandleCueUpdatePreservesCacheAndSavesShortOrNormalOutro(t *testing.T) {
	tmp := t.TempDir()
	musicDir := filepath.Join(tmp, "Musique")
	_ = os.MkdirAll(musicDir, 0755)
	trackPath := filepath.Join(musicDir, "Artist - Song.mp3")
	_ = os.WriteFile(trackPath, []byte("fake mp3 bytes"), 0644)

	h := NewHandler(musicDir, filepath.Join(tmp, "Mixes"), filepath.Join(tmp, "yt.json"), "")
	cacheFile := filepath.Join(tmp, "analysis_cache.json")
	h.lib.cacheFile = cacheFile

	initialCache := map[string]any{
		trackPath: map[string]any{
			"path":        trackPath,
			"bpm":         124.5,
			"camelot":     "8A",
			"outro_start": 185.0,
		},
	}
	bInit, _ := json.Marshal(initialCache)
	_ = os.WriteFile(cacheFile, bInit, 0644)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// 1. Short-mix yellow bar drag saves short_outro_start while keeping outro_start & BPM intact
	bodyShort := strings.NewReader(`{"path":"` + trackPath + `","outro_start":68.5,"short_mix":true}`)
	req := httptest.NewRequest(http.MethodPost, "/api/dj/cue", bodyShort)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", rec.Code, rec.Body.String())
	}

	rawBytes, err := os.ReadFile(cacheFile)
	if err != nil {
		t.Fatal(err)
	}
	var updated map[string]map[string]any
	if err := json.Unmarshal(rawBytes, &updated); err != nil {
		t.Fatal(err)
	}
	entry := updated[trackPath]
	if entry["bpm"] != 124.5 || entry["camelot"] != "8A" || entry["outro_start"] != 185.0 || entry["short_outro_start"] != 68.5 {
		t.Fatalf("unexpected updated cache entry: %+v", entry)
	}

	// 2. Normal yellow bar drag updates outro_start directly
	bodyNorm := strings.NewReader(`{"path":"` + trackPath + `","outro_start":172.25,"short_mix":false}`)
	req2 := httptest.NewRequest(http.MethodPost, "/api/dj/cue", bodyNorm)
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d (%s)", rec2.Code, rec2.Body.String())
	}
	rawBytes2, _ := os.ReadFile(cacheFile)
	_ = json.Unmarshal(rawBytes2, &updated)
	if updated[trackPath]["outro_start"] != 172.25 {
		t.Fatalf("expected outro_start=172.25, got %+v", updated[trackPath])
	}
	if updated[trackPath]["user_cue_out"] != true {
		t.Fatalf("expected user_cue_out=true after outro_start save, got %+v", updated[trackPath])
	}

	// 3. Green bar (intro_trim) drag sets user_cue_in=true and ListTracks exposes UserCueIn
	bodyIn := strings.NewReader(`{"path":"` + trackPath + `","intro_trim":28.75}`)
	req3 := httptest.NewRequest(http.MethodPost, "/api/dj/cue", bodyIn)
	rec3 := httptest.NewRecorder()
	mux.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on intro_trim update, got %d (%s)", rec3.Code, rec3.Body.String())
	}
	rawBytes3, _ := os.ReadFile(cacheFile)
	_ = json.Unmarshal(rawBytes3, &updated)
	if updated[trackPath]["intro_trim"] != 28.75 || updated[trackPath]["user_cue_in"] != true {
		t.Fatalf("expected intro_trim=28.75 and user_cue_in=true, got %+v", updated[trackPath])
	}
	tracks, err := h.lib.ListTracks("", "")
	if err != nil || len(tracks) != 1 {
		t.Fatalf("expected 1 track from ListTracks, got %d err=%v", len(tracks), err)
	}
	if !tracks[0].UserCueIn || !tracks[0].UserCueOut || tracks[0].IntroTrim != 28.75 {
		t.Fatalf("expected ListTracks UserCueIn/UserCueOut/IntroTrim=28.75, got %+v", tracks[0])
	}
}

func TestYTStudioSearchDownloadAndThemeBlockRoutes(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	tmp := t.TempDir()
	musicDir := filepath.Join(tmp, "Musique")
	_ = os.MkdirAll(musicDir, 0755)
	stubScript := filepath.Join(tmp, "stub_yt.py")
	stubCode := `import json, os, sys
mode = sys.argv[1]
cfg = json.loads(sys.argv[2])
if mode == "search":
    print(json.dumps({"status": "ok", "query": cfg["query"], "results": [{"id": "vid1", "title": "Chic - Good Times", "channel": "Nile", "duration": 360, "duration_str": "6:00", "url": "https://www.youtube.com/watch?v=vid1", "thumbnail": ""}]}))
elif mode == "download":
    fmt = "flac" if cfg.get("format") == "flac" else "mp3"
    os.makedirs(cfg["dest_dir"], exist_ok=True)
    p = os.path.join(cfg["dest_dir"], "Chic_Good_Times." + fmt)
    with open(p, "wb") as f:
        f.write(b"DATA" * 64)
    print(json.dumps({"status": "ok", "track": {"path": p, "title": "Chic - Good Times", "artist": "Chic", "folder": os.path.basename(cfg["dest_dir"]), "bpm": 112.0, "camelot": "11A", "duration": 360.0, "intro_trim": 1.0, "outro_start": 330.0, "analyzed": True, "format": fmt}}))
elif mode == "theme_block":
    st = {"running": False, "finished": True, "theme": cfg["theme"], "folder": os.path.basename(cfg["dest_dir"]), "dest_dir": cfg["dest_dir"], "format": cfg["format"], "anchor_bpm": 122.0, "total": cfg["count"], "done": cfg["count"], "skipped_bpm": 0, "tracks": [{"title": "Track 1", "bpm": 122.0, "camelot": "8A"}], "message": "Bloc prêt"}
    with open(cfg["status_file"], "w", encoding="utf-8") as f:
        json.dump(st, f)
    print(json.dumps({"status": "ok", "block": st}))
`
	if err := os.WriteFile(stubScript, []byte(stubCode), 0644); err != nil {
		t.Fatal(err)
	}

	h := NewHandler(musicDir, filepath.Join(tmp, "Mixes"), filepath.Join(tmp, "yt.json"), "")
	h.ytScriptPath = stubScript
	h.ytBlockBaseDir = filepath.Join(tmp, "block_state")
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// 1. Search route
	recS := httptest.NewRecorder()
	mux.ServeHTTP(recS, httptest.NewRequest(http.MethodGet, "/api/dj/yt/search?q=Chic+Good+Times", nil))
	if recS.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", recS.Code, recS.Body.String())
	}
	var sResp struct {
		Status  string           `json:"status"`
		Results []YTSearchResult `json:"results"`
	}
	_ = json.Unmarshal(recS.Body.Bytes(), &sResp)
	if sResp.Status != "ok" || len(sResp.Results) != 1 || sResp.Results[0].ID != "vid1" {
		t.Fatalf("unexpected search payload: %+v", sResp)
	}

	// 2. Download FLAC route
	dlBody := strings.NewReader(`{"url":"https://www.youtube.com/watch?v=vid1","title":"Chic - Good Times","format":"flac"}`)
	recD := httptest.NewRecorder()
	mux.ServeHTTP(recD, httptest.NewRequest(http.MethodPost, "/api/dj/yt/download", dlBody))
	if recD.Code != http.StatusOK {
		t.Fatalf("download status=%d body=%s", recD.Code, recD.Body.String())
	}
	var dResp struct {
		Status string         `json:"status"`
		Track  map[string]any `json:"track"`
	}
	_ = json.Unmarshal(recD.Body.Bytes(), &dResp)
	if dResp.Status != "ok" || dResp.Track["format"] != "flac" || dResp.Track["folder"] != "YT-Downloads" {
		t.Fatalf("unexpected download payload: %+v", dResp)
	}

	// 3. Theme block start + status + stop routes
	blkBody := strings.NewReader(`{"theme":"Italo Disco 80s","target_bpm":122,"count":10,"format":"mp3_320"}`)
	recB := httptest.NewRecorder()
	mux.ServeHTTP(recB, httptest.NewRequest(http.MethodPost, "/api/dj/yt/block/start", blkBody))
	if recB.Code != http.StatusOK {
		t.Fatalf("block start status=%d body=%s", recB.Code, recB.Body.String())
	}

	var st YTBlockStatus
	for i := 0; i < 30; i++ {
		recSt := httptest.NewRecorder()
		mux.ServeHTTP(recSt, httptest.NewRequest(http.MethodGet, "/api/dj/yt/block/status", nil))
		_ = json.Unmarshal(recSt.Body.Bytes(), &st)
		if st.Finished {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !st.Finished || st.Done != 10 || st.AnchorBPM != 122.0 {
		t.Fatalf("unexpected block final status: %+v", st)
	}

	recStop := httptest.NewRecorder()
	mux.ServeHTTP(recStop, httptest.NewRequest(http.MethodPost, "/api/dj/yt/block/stop", nil))
	if recStop.Code != http.StatusOK {
		t.Fatalf("block stop status=%d", recStop.Code)
	}
}

func TestPioneerFLX4SysfsParserAndRoutes(t *testing.T) {
	tmp := t.TempDir()
	sysSound := filepath.Join(tmp, "sys_sound")
	devSnd := filepath.Join(tmp, "dev_snd")
	_ = os.MkdirAll(devSnd, 0755)

	// Non-matching card0
	card0 := filepath.Join(sysSound, "card0", "device")
	_ = os.MkdirAll(card0, 0755)
	_ = os.WriteFile(filepath.Join(sysSound, "card0", "id"), []byte("NVidia\n"), 0644)
	_ = os.WriteFile(filepath.Join(card0, "uevent"), []byte("DRIVER=snd_hda_intel\n"), 0644)

	// Matching card3 (AlphaTheta Pioneer DDJ-FLX4 2b73:0045)
	card3 := filepath.Join(sysSound, "card3")
	_ = os.MkdirAll(filepath.Join(card3, "device"), 0755)
	_ = os.MkdirAll(filepath.Join(card3, "midiC3D0"), 0755)
	_ = os.WriteFile(filepath.Join(card3, "id"), []byte("DDJFLX4\n"), 0644)
	_ = os.WriteFile(filepath.Join(card3, "device", "uevent"), []byte("PRODUCT=2b73/45/106\nMODALIAS=usb:v2B73p0045d0106\n"), 0644)
	fakeMidiNode := filepath.Join(devSnd, "midiC3D0")
	_ = os.WriteFile(fakeMidiNode, []byte{}, 0644)

	gotPath, found := findPioneerFLX4InSysfs(sysSound, devSnd)
	if !found || gotPath != fakeMidiNode {
		t.Fatalf("expected FLX4 rawmidi path %s, got found=%v path=%q", fakeMidiNode, found, gotPath)
	}

	// Test MIDIStreamParser with Running Status (14-bit MSB+LSB), interleaved Real-Time 0xF8, and split SysEx
	var parser MIDIStreamParser
	m1 := parser.Feed([]byte{0xB0, 0x00, 0x40, 0xF8, 0x20, 0x15, 0xF0, 0x00, 0x40})
	if len(m1) != 3 {
		t.Fatalf("expected 3 messages from first chunk, got %d: %v", len(m1), m1)
	}
	if m1[0][0] != 0xB0 || m1[0][1] != 0x00 || m1[0][2] != 0x40 {
		t.Fatalf("unexpected MSB message: %v", m1[0])
	}
	if m1[1][0] != 0xF8 {
		t.Fatalf("expected interleaved clock 0xF8, got %v", m1[1])
	}
	if m1[2][0] != 0xB0 || m1[2][1] != 0x20 || m1[2][2] != 0x15 {
		t.Fatalf("expected running-status LSB message [0xB0 0x20 0x15], got %v", m1[2])
	}

	m2 := parser.Feed([]byte{0x05, 0xF7, 0x90, 0x0B, 0x7F})
	if len(m2) != 2 {
		t.Fatalf("expected SysEx + NoteOn (2 messages), got %d: %v", len(m2), m2)
	}
	if m2[0][0] != 0xF0 || m2[0][len(m2[0])-1] != 0xF7 {
		t.Fatalf("unexpected SysEx message: %v", m2[0])
	}
	if m2[1][0] != 0x90 || m2[1][1] != 0x0B || m2[1][2] != 0x7F {
		t.Fatalf("unexpected NoteOn message: %v", m2[1])
	}

	// Verify /api/dj/midi/flx4/status route
	h := NewHandler(filepath.Join(tmp, "Musique"), filepath.Join(tmp, "Rec"), filepath.Join(tmp, "yt.json"), "")
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dj/midi/flx4/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status endpoint returned %d: %s", rec.Code, rec.Body.String())
	}
	var stPayload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &stPayload); err != nil {
		t.Fatalf("invalid status JSON: %v", err)
	}
	if stPayload["model"] != "Pioneer DDJ-FLX4" || stPayload["supported"] != true {
		t.Fatalf("unexpected FLX4 status payload: %+v", stPayload)
	}

	// Verify /api/dj/audio/routing GET & POST routes + server-side persistence
	t.Setenv("PIXEL_DJ_AUDIO_CONFIG_PATH", filepath.Join(tmp, "dj_audio_routing.json"))
	recAudioGet := httptest.NewRecorder()
	mux.ServeHTTP(recAudioGet, httptest.NewRequest(http.MethodGet, "/api/dj/audio/routing", nil))
	if recAudioGet.Code != http.StatusOK {
		t.Fatalf("audio routing GET returned %d: %s", recAudioGet.Code, recAudioGet.Body.String())
	}
	var audioSnap map[string]any
	if err := json.Unmarshal(recAudioGet.Body.Bytes(), &audioSnap); err != nil {
		t.Fatalf("invalid audio routing JSON: %v", err)
	}
	if audioSnap["status"] != "ok" {
		t.Fatalf("unexpected audio routing snapshot: %+v", audioSnap)
	}

	saveBody := strings.NewReader(`{"master":"flx4_ch12","master_label":"DDJ-FLX4 1-2","cue":"flx4_ch34","cue_label":"DDJ-FLX4 3-4","cue_vol":0.9,"cue_mix":0.25,"save":true,"used_set_sink_id":true}`)
	recAudioPost := httptest.NewRecorder()
	mux.ServeHTTP(recAudioPost, httptest.NewRequest(http.MethodPost, "/api/dj/audio/routing", saveBody))
	if recAudioPost.Code != http.StatusOK {
		t.Fatalf("audio routing POST returned %d: %s", recAudioPost.Code, recAudioPost.Body.String())
	}
	recAudioGet2 := httptest.NewRecorder()
	mux.ServeHTTP(recAudioGet2, httptest.NewRequest(http.MethodGet, "/api/dj/audio/routing", nil))
	var audioSnap2 map[string]any
	if err := json.Unmarshal(recAudioGet2.Body.Bytes(), &audioSnap2); err != nil {
		t.Fatalf("invalid audio routing JSON after save: %v", err)
	}
	if audioSnap2["saved_master"] != "flx4_ch12" || audioSnap2["saved_cue"] != "flx4_ch34" || audioSnap2["saved_configured"] != true {
		t.Fatalf("expected persisted audio routing config, got: %+v", audioSnap2)
	}
}


func TestPixelDJDirectorBridgeAndTelemetry(t *testing.T) {
	tmp := t.TempDir()
	musicDir := filepath.Join(tmp, "Musique")
	discoDir := filepath.Join(musicDir, "Discoteque-80s")
	if err := os.MkdirAll(discoDir, 0755); err != nil {
		t.Fatal(err)
	}
	imposedFile := filepath.Join(discoDir, "Ryan Paris - Dolce Vita.mp3")
	if err := os.WriteFile(imposedFile, []byte("FAKE_MP3"), 0644); err != nil {
		t.Fatal(err)
	}

	autoBase := filepath.Join(tmp, "auto_sessions")
	sessID := "a1b2c3d4e5f6"
	sessDir := filepath.Join(autoBase, sessID)
	if err := os.MkdirAll(sessDir, 0755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(sessDir, "plan.json"), []byte(`{"session_id":"a1b2c3d4e5f6","anchor_bpm":122.0}`), 0644)
	_ = os.WriteFile(filepath.Join(sessDir, "consumed_pos.txt"), []byte("0"), 0644)
	_ = os.WriteFile(filepath.Join(sessDir, "queue.json"), []byte(`{"rendered_max_idx":1,"discoteque":false,"short_mix":false,"tracks":[{"index":1,"title":"Self Control","artist":"Laura Branigan","bpm":122.0,"camelot":"8A"}]}`), 0644)

	h := NewHandler(musicDir, filepath.Join(tmp, "Mixes"), filepath.Join(tmp, "yt.json"), "")
	h.autoBaseDir = autoBase

	// 1. Musicological Expert Critic: vocal anti-clash selects stem_echo_out automatically
	decVocal := EvaluateHeuristicDirector(DirectorDecideRequest{
		Stage:           "transition",
		SessionID:       sessID,
		TransitionIndex: 1,
		AnchorBPM:       122.0,
		CurrentBPM:      122.0,
		CurrTrack:       DirectorTrackSummary{Artist: "Laura Branigan", Title: "Self Control", BPM: 122.0, Camelot: "8A", Energy: 0.72},
		NextTrack:       &DirectorTrackSummary{Artist: "Gazebo", Title: "I Like Chopin", BPM: 121.0, Camelot: "8B", Energy: 0.68},
		Telemetry: &DirectorTransitionTelemetry{
			OutTailSec:           16.0,
			TempoRatio:           1.008,
			RhythmicOK:           true,
			OutRhythmRunwaySec:   15.0,
			OutCleanRunwaySec:    4.0,
			InRhythmRunwaySec:    16.0,
			InCleanRunwaySec:     14.0,
			SharedCleanRunwaySec: 4.0,
			StemEchoOK:           true,
			OutVocalRatio:        0.46,
			KickLock:             0.88,
			VocalClash:           0.34,
			CamelotScore:         22,
			HeuristicMode:        "drop_in",
		},
	})
	if decVocal.TransitionType != "stem_echo_out" || decVocal.Effect != "echo_out" {
		t.Fatalf("expected stem_echo_out + echo_out on active outgoing vocals, got %+v", decVocal)
	}

	// 2. Track pick avoids repeating artist and rewards energy boost + mood hint
	decPick := EvaluateHeuristicDirector(DirectorDecideRequest{
		Stage:     "pick_track",
		CurrTrack: DirectorTrackSummary{Artist: "Modern Talking", Title: "Cheri Cheri Lady", BPM: 120.0, Camelot: "8A", Energy: 0.65},
		Directive: DirectorDirective{EnergyDirection: "up", MoodHint: "italo"},
		Candidates: []DirectorTrackSummary{
			{Path: "/m/mt2.mp3", Artist: "Modern Talking", Title: "Brother Louie", Folder: "Pop", BPM: 120.0, Camelot: "8A", CamelotScore: 30, Energy: 0.68, OpenAudioScore: 85.0},
			{Path: "/m/italo.mp3", Artist: "Ken Laszlo", Title: "Tonight Italo Mix", Folder: "Italo-80s", BPM: 121.0, Camelot: "9A", CamelotScore: 24, Energy: 0.82, OpenAudioScore: 80.0},
		},
	})
	if decPick.ChosenTrackPath != "/m/italo.mp3" || decPick.ChosenIndex != 1 {
		t.Fatalf("expected Ken Laszlo Italo track to win human DJ selection, got %+v", decPick)
	}

	// 3. SanitizeDirectorDecision blocks unsafe creative_layer when BPM gap is too wide
	wideReq := DirectorDecideRequest{
		Stage: "transition",
		Telemetry: &DirectorTransitionTelemetry{
			OutTailSec:          18.0,
			TooWideForBeatmatch: true,
			RhythmicOK:          true,
		},
	}
	baseWide := EvaluateHeuristicDirector(wideReq)
	sanitized := SanitizeDirectorDecision(wideReq, DirectorDecision{
		Source:         "pixel_llm",
		TransitionType: "creative_layer",
		Effect:         "jet_flanger",
		DJRationale:    "Test LLM",
	}, baseWide)
	if sanitized.TransitionType == "creative_layer" {
		t.Fatalf("expected SanitizeDirectorDecision to reject creative_layer on wide BPM mismatch, got %+v", sanitized)
	}

	// 4. HTTP bridge endpoints (/decide with LLM advisor, /command, /telemetry)
	h.SetDirectorAdvisor(func(_ context.Context, req DirectorDecideRequest, base DirectorDecision) (DirectorDecision, error) {
		out := base
		out.Source = "pixel_llm"
		out.TransitionType = "creative_layer"
		out.Effect = "filter_sweep"
		out.Pace = "long"
		out.TargetSyncSec = 16.0
		out.DJRationale = "Superposition harmonique 8A→8A pilotée par Pixel LLM"
		return out, nil
	})

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	decidePayload := `{
		"stage":"transition",
		"session_id":"a1b2c3d4e5f6",
		"transition_index":1,
		"anchor_bpm":122.0,
		"current_bpm":122.0,
		"curr_track":{"title":"Self Control","artist":"Laura Branigan","bpm":122.0,"camelot":"8A","energy":0.7},
		"next_track":{"title":"Tarzan Boy","artist":"Baltimora","bpm":122.0,"camelot":"8A","energy":0.78},
		"telemetry":{"out_tail_sec":20.0,"rhythmic_ok":true,"shared_clean_runway_sec":19.0,"vocal_clash":0.10,"kick_lock":0.91,"camelot_score":30}
	}`
	recDec := httptest.NewRecorder()
	mux.ServeHTTP(recDec, httptest.NewRequest(http.MethodPost, "/api/dj/director/decide", strings.NewReader(decidePayload)))
	if recDec.Code != http.StatusOK {
		t.Fatalf("decide returned %d: %s", recDec.Code, recDec.Body.String())
	}
	var gotDec DirectorDecision
	if err := json.Unmarshal(recDec.Body.Bytes(), &gotDec); err != nil {
		t.Fatal(err)
	}
	if gotDec.Source != "pixel_llm" || gotDec.TransitionType != "creative_layer" || !strings.Contains(gotDec.DJRationale, "Pixel LLM") {
		t.Fatalf("unexpected /decide response: %+v", gotDec)
	}

	// /api/dj/director/command imposes track & updates energy_direction
	cmdPayload := `{"energy_direction":"up","impose_track":"Dolce Vita"}`
	recCmd := httptest.NewRecorder()
	mux.ServeHTTP(recCmd, httptest.NewRequest(http.MethodPost, "/api/dj/director/command", strings.NewReader(cmdPayload)))
	if recCmd.Code != http.StatusOK {
		t.Fatalf("command returned %d: %s", recCmd.Code, recCmd.Body.String())
	}
	if _, err := os.Stat(filepath.Join(sessDir, "override_next.json")); err != nil {
		t.Fatalf("expected override_next.json to be written by director command: %v", err)
	}

	// /api/dj/director/telemetry returns live session telemetry & directive
	recTel := httptest.NewRecorder()
	mux.ServeHTTP(recTel, httptest.NewRequest(http.MethodGet, "/api/dj/director/telemetry", nil))
	if recTel.Code != http.StatusOK {
		t.Fatalf("telemetry returned %d: %s", recTel.Code, recTel.Body.String())
	}
	var telSnap map[string]any
	_ = json.Unmarshal(recTel.Body.Bytes(), &telSnap)
	if telSnap["active"] != true || telSnap["session_id"] != sessID {
		t.Fatalf("unexpected telemetry snapshot: %+v", telSnap)
	}
}

func TestPixelDirectorPerfectLockExtendsDualMix(t *testing.T) {
	// 1. Perfect beatmatch lock (cv=0.02, kick=0.68, clash=0.04, 28s clean runway, Camelot 25) -> extended 22-34s dual-mix ride
	perfReq := DirectorDecideRequest{
		Stage:      "transition",
		CurrentBPM: 122.0,
		LastMode:   "drop_in",
		Telemetry: &DirectorTransitionTelemetry{
			OutTailSec:           30.0,
			TempoRatio:           1.01,
			RhythmicOK:           true,
			PerfectLock:          true,
			OutRhythmRunwaySec:   28.0,
			OutCleanRunwaySec:    28.0,
			InRhythmRunwaySec:    28.0,
			InCleanRunwaySec:     28.0,
			SharedCleanRunwaySec: 28.0,
			OutBeatCV:            0.018,
			InBeatCV:             0.022,
			KickLock:             0.68,
			VocalClash:           0.04,
			CamelotScore:         25,
		},
	}
	decPerf := EvaluateHeuristicDirector(perfReq)
	if decPerf.TransitionType != "creative_layer" || decPerf.Pace != "long" || decPerf.TargetSyncSec < 22.0 {
		t.Fatalf("expected extended creative_layer >=22s on perfect lock, got %+v", decPerf)
	}

	// Same perfect lock right after creative_layer -> extended full-mix plateau crossfade (>=20s)
	perfReq.LastMode = "creative_layer"
	decXF := EvaluateHeuristicDirector(perfReq)
	if decXF.TransitionType != "crossfade" || decXF.Pace != "long" || decXF.TargetSyncSec < 20.0 {
		t.Fatalf("expected extended full-mix crossfade >=20s on perfect lock, got %+v", decXF)
	}

	// 2. Imperfect beatmatch (cv=0.08, kick=0.20) -> strictly refuses extended dual mix & clamps LLM override <= 8s
	impReq := perfReq
	impTel := *perfReq.Telemetry
	impTel.PerfectLock = false
	impTel.OutBeatCV = 0.082
	impTel.KickLock = 0.20
	impReq.Telemetry = &impTel
	impReq.LastMode = "drop_in"

	baseImp := EvaluateHeuristicDirector(impReq)
	if baseImp.TransitionType == "creative_layer" {
		t.Fatalf("expected imperfect lock to reject creative_layer, got %+v", baseImp)
	}
	san := SanitizeDirectorDecision(impReq, DirectorDecision{
		Source:         "pixel_llm",
		TransitionType: "crossfade",
		Pace:           "long",
		TargetSyncSec:  28.0,
	}, baseImp)
	if san.TargetSyncSec > 8.0 {
		t.Fatalf("expected SanitizeDirectorDecision to clamp TargetSyncSec <= 8.0s when cv>0.065, got %.2f", san.TargetSyncSec)
	}
}

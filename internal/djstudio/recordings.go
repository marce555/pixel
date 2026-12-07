package djstudio

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var reSafeRecordingID = regexp.MustCompile(`^[a-zA-Z0-9_-]{3,80}$`)

// TracklistEntry records when a track entered the recorded live DJ mix.
type TracklistEntry struct {
	OffsetSec float64 `json:"offset_sec"`
	Title     string  `json:"title"`
	Artist    string  `json:"artist"`
	BPM       float64 `json:"bpm,omitempty"`
	Camelot   string  `json:"camelot,omitempty"`
}

// RecordingMeta describes a saved DJ mix recording and optional YouTube publication info.
type RecordingMeta struct {
	ID           string           `json:"id"`
	Title        string           `json:"title"`
	CreatedAt    string           `json:"created_at"`
	DurationSec  float64          `json:"duration_sec"`
	AudioFile    string           `json:"audio_file"`
	AudioPath    string           `json:"audio_path"`
	VideoPath    string           `json:"video_path,omitempty"`
	Tracklist    []TracklistEntry `json:"tracklist"`
	YouTubeID    string           `json:"youtube_id,omitempty"`
	YouTubeURL   string           `json:"youtube_url,omitempty"`
}

// RecorderStore manages recorded DJ mixes inside ~/Musique/Pixel-DJ-Mixes.
type RecorderStore struct {
	dir string
}

// NewRecorderStore creates a RecorderStore rooted at dir (defaults to ~/Musique/Pixel-DJ-Mixes).
func NewRecorderStore(dir string) *RecorderStore {
	if strings.TrimSpace(dir) == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, "Musique", "Pixel-DJ-Mixes")
	}
	_ = os.MkdirAll(dir, 0755)
	return &RecorderStore{dir: filepath.Clean(dir)}
}

// Dir returns the storage directory path.
func (r *RecorderStore) Dir() string {
	return r.dir
}

func sanitizeMixTitle(title string) string {
	t := strings.TrimSpace(title)
	if t == "" {
		return "Pixel DJ Live Mix " + time.Now().Format("2006-01-02 15:04")
	}
	return t
}

func makeRecordingID(title string) string {
	ts := time.Now().Format("20060102_150405")
	slug := strings.ToLower(strings.TrimSpace(title))
	var b strings.Builder
	for _, ch := range slug {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			b.WriteRune(ch)
		} else if ch == ' ' || ch == '-' || ch == '_' {
			b.WriteByte('_')
		}
		if b.Len() >= 28 {
			break
		}
	}
	s := strings.Trim(b.String(), "_")
	if s == "" {
		s = "mix"
	}
	return "dj_" + ts + "_" + s
}

// SaveRecordedAudio converts uploaded raw browser audio (.webm/.ogg/.wav) via ffmpeg
// into lossless FLAC and stores companion JSON metadata with tracklist timestamps.
func (r *RecorderStore) SaveRecordedAudio(
	ctx context.Context,
	rawAudio []byte,
	inputExt string,
	title string,
	durationSec float64,
	tracklist []TracklistEntry,
) (RecordingMeta, error) {
	if len(rawAudio) < 64 {
		return RecordingMeta{}, fmt.Errorf("enregistrement audio vide ou trop court")
	}
	_ = os.MkdirAll(r.dir, 0755)

	cleanTitle := sanitizeMixTitle(title)
	recID := makeRecordingID(cleanTitle)

	ext := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(inputExt), "."))
	if ext == "" {
		ext = "webm"
	}
	tmpRaw := filepath.Join(os.TempDir(), recID+"_raw."+ext)
	if err := os.WriteFile(tmpRaw, rawAudio, 0644); err != nil {
		return RecordingMeta{}, err
	}
	defer os.Remove(tmpRaw)

	flacName := recID + ".flac"
	flacPath := filepath.Join(r.dir, flacName)

	cmdCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(
		cmdCtx,
		"ffmpeg", "-y", "-v", "error", "-i", tmpRaw,
		"-ar", "44100", "-ac", "2", "-c:a", "flac", flacPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return RecordingMeta{}, fmt.Errorf("conversion FLAC échouée: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	meta := RecordingMeta{
		ID:          recID,
		Title:       cleanTitle,
		CreatedAt:   time.Now().Format(time.RFC3339),
		DurationSec: durationSec,
		AudioFile:   flacName,
		AudioPath:   flacPath,
		Tracklist:   tracklist,
	}
	if err := r.SaveMeta(meta); err != nil {
		return RecordingMeta{}, err
	}
	return meta, nil
}

// SaveMeta persists a RecordingMeta JSON file safely.
func (r *RecorderStore) SaveMeta(meta RecordingMeta) error {
	if !reSafeRecordingID.MatchString(meta.ID) {
		return fmt.Errorf("identifiant d'enregistrement invalide")
	}
	_ = os.MkdirAll(r.dir, 0755)
	metaPath := filepath.Join(r.dir, meta.ID+".json")
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(metaPath, data, 0644)
}

// Get returns metadata for recording id.
func (r *RecorderStore) Get(id string) (RecordingMeta, error) {
	if !reSafeRecordingID.MatchString(id) {
		return RecordingMeta{}, fmt.Errorf("identifiant invalide")
	}
	data, err := os.ReadFile(filepath.Join(r.dir, id+".json"))
	if err != nil {
		return RecordingMeta{}, err
	}
	var meta RecordingMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return RecordingMeta{}, err
	}
	return meta, nil
}

// List returns saved recordings sorted newest first.
func (r *RecorderStore) List() ([]RecordingMeta, error) {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []RecordingMeta{}, nil
		}
		return nil, err
	}
	out := make([]RecordingMeta, 0)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(r.dir, e.Name()))
		if err != nil {
			continue
		}
		var meta RecordingMeta
		if json.Unmarshal(data, &meta) == nil && meta.ID != "" {
			out = append(out, meta)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out, nil
}

// FormatYouTubeDescription builds a YouTube-ready description with clickable chapter timestamps.
func FormatYouTubeDescription(meta RecordingMeta, customDesc string) string {
	var b strings.Builder
	if strings.TrimSpace(customDesc) != "" {
		b.WriteString(strings.TrimSpace(customDesc))
		b.WriteString("\n\n")
	} else {
		b.WriteString("Mix DJ enregistré en direct avec Pixel DJ Studio (OpenAudio Engine).\n\n")
	}
	if len(meta.Tracklist) > 0 {
		b.WriteString("Tracklist / Chapitres :\n")
		for i, tr := range meta.Tracklist {
			sec := int(tr.OffsetSec)
			if sec < 0 {
				sec = 0
			}
			// YouTube requires first chapter at 00:00
			if i == 0 {
				sec = 0
			}
			h := sec / 3600
			m := (sec % 3600) / 60
			s := sec % 60
			stamp := fmt.Sprintf("%02d:%02d", m, s)
			if h > 0 {
				stamp = fmt.Sprintf("%d:%02d:%02d", h, m, s)
			}
			label := strings.TrimSpace(tr.Title)
			if strings.TrimSpace(tr.Artist) != "" {
				label = strings.TrimSpace(tr.Artist) + " - " + label
			}
			b.WriteString(fmt.Sprintf("%s %s\n", stamp, label))
		}
	}
	return strings.TrimSpace(b.String())
}

// RenderYouTubeVideo renders a 1280x720 HD MP4 video (reactive waveform + optional cover artwork)
// ready for direct YouTube upload.
func (r *RecorderStore) RenderYouTubeVideo(ctx context.Context, meta RecordingMeta, artworkPath string) (string, error) {
	if meta.AudioPath == "" {
		return "", fmt.Errorf("fichier audio introuvable")
	}
	videoPath := filepath.Join(r.dir, meta.ID+".mp4")

	cmdCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()

	var args []string
	if strings.TrimSpace(artworkPath) != "" {
		if _, err := os.Stat(artworkPath); err == nil {
			filter := "[1:v]scale=1280:720:force_original_aspect_ratio=decrease,pad=1280:720:(ow-iw)/2:(oh-ih)/2:color=#0b0f19[bg];" +
				"[0:a]showwaves=s=1280x180:mode=cline:rate=25:colors=#22d3ee|#a855f7[waves];" +
				"[bg][waves]overlay=0:H-200:format=auto,format=yuv420p[v]"
			args = []string{
				"-y", "-v", "error",
				"-i", meta.AudioPath,
				"-loop", "1", "-i", artworkPath,
				"-filter_complex", filter,
				"-map", "[v]", "-map", "0:a",
				"-c:v", "libx264", "-preset", "veryfast", "-tune", "stillimage", "-pix_fmt", "yuv420p",
				"-c:a", "aac", "-b:a", "256k", "-shortest", videoPath,
			}
		}
	}
	if len(args) == 0 {
		filter := "color=c=#0b0f19:s=1280x720:r=25[bg];" +
			"[0:a]showwaves=s=1280x260:mode=cline:rate=25:colors=#22d3ee|#a855f7[waves];" +
			"[bg][waves]overlay=0:(H-h)/2:format=auto,format=yuv420p[v]"
		args = []string{
			"-y", "-v", "error",
			"-i", meta.AudioPath,
			"-filter_complex", filter,
			"-map", "[v]", "-map", "0:a",
			"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
			"-c:a", "aac", "-b:a", "256k", "-shortest", videoPath,
		}
	}

	cmd := exec.CommandContext(cmdCtx, "ffmpeg", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("rendu vidéo MP4 échoué: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return videoPath, nil
}

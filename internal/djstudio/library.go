package djstudio

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TrackItem represents one local audio track with DJ metadata from OpenAudio cache.
type TrackItem struct {
	Path       string  `json:"path"`
	RelPath    string  `json:"rel_path"`
	Folder     string  `json:"folder"`
	Title      string  `json:"title"`
	Artist     string  `json:"artist"`
	Duration   float64 `json:"duration"`
	BPM        float64 `json:"bpm"`
	Camelot    string  `json:"camelot"`
	KeyName    string  `json:"key"`
	Energy     float64 `json:"energy"`
	RMSDB      float64 `json:"rms_db"`
	IntroTrim  float64 `json:"intro_trim"`
	OutroStart float64 `json:"outro_start"`
	UserCueIn  bool    `json:"user_cue_in,omitempty"`
	UserCueOut bool    `json:"user_cue_out,omitempty"`
	Analyzed   bool    `json:"analyzed"`
}

// WaveformData holds normalized peak amplitude buckets in [0..1] for canvas rendering.
type WaveformData struct {
	Path     string    `json:"path"`
	Duration float64   `json:"duration"`
	Peaks    []float32 `json:"peaks"`
}

var audioExts = map[string]bool{
	".mp3": true, ".m4a": true, ".wav": true, ".flac": true,
	".ogg": true, ".opus": true, ".aac": true, ".wma": true,
	".alac": true, ".aiff": true, ".mka": true,
}

var excludedFolders = map[string]bool{
	"annonces-radio-concierto": true,
	"marcas":                   true,
	"mixxx":                    true,
	"pixel":                    true,
	"pixel-dj-mixes":           true,
	"karakoe":                  true,
}

// Library manages local music discovery and cached DJ metadata.
type Library struct {
	musicDir      string
	cacheFile     string
	sourcesFile   string
	sourcesMu     sync.RWMutex
	customSources []string
	cacheMu       sync.Mutex
	waveformMu    sync.RWMutex
	waveformCache map[string]WaveformData
}

// LibrarySource represents a selectable root or subfolder (local, USB mount, or user custom directory).
type LibrarySource struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Path  string `json:"path"`
	Kind  string `json:"kind"` // "music", "usb", "custom"
}

// BrowseEntry represents one subdirectory inside the folder browser.
type BrowseEntry struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	HasAudio   bool   `json:"has_audio,omitempty"`
	AudioCount int    `json:"audio_count,omitempty"`
}

// BrowseResult is returned by /api/dj/browse.
type BrowseResult struct {
	Current    string          `json:"current"`
	Parent     string          `json:"parent"`
	AudioCount int             `json:"audio_count"`
	Dirs       []BrowseEntry   `json:"dirs"`
	Shortcuts  []LibrarySource `json:"shortcuts"`
}

// NewLibrary creates a Library rooted at musicDir (defaults to ~/Musique).
func NewLibrary(musicDir string) *Library {
	home, _ := os.UserHomeDir()
	if strings.TrimSpace(musicDir) == "" {
		musicDir = filepath.Join(home, "Musique")
	}
	cacheDir := filepath.Join(home, ".cache", "pixel_openaudio_dj")
	lib := &Library{
		musicDir:      filepath.Clean(musicDir),
		cacheFile:     filepath.Join(cacheDir, "analysis_cache.json"),
		sourcesFile:   filepath.Join(cacheDir, "custom_sources.json"),
		waveformCache: make(map[string]WaveformData),
	}
	lib.loadCustomSources()
	return lib
}

func isSubPath(root, target string) bool {
	rClean, errR := filepath.EvalSymlinks(root)
	if errR != nil {
		rClean = filepath.Clean(root)
	}
	tClean, errT := filepath.EvalSymlinks(target)
	if errT != nil {
		tClean = filepath.Clean(target)
	}
	rel, err := filepath.Rel(rClean, tClean)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (l *Library) removableRoots() []string {
	var roots []string
	home, _ := os.UserHomeDir()
	user := filepath.Base(home)
	candidates := []string{"/media", "/mnt"}
	if user != "" && user != "." && user != "/" {
		candidates = append([]string{filepath.Join("/run/media", user), filepath.Join("/media", user)}, candidates...)
	} else {
		candidates = append([]string{"/run/media"}, candidates...)
	}
	seen := make(map[string]bool)
	for _, base := range candidates {
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			full := filepath.Clean(filepath.Join(base, e.Name()))
			if !seen[full] {
				seen[full] = true
				roots = append(roots, full)
			}
		}
	}
	return roots
}

func (l *Library) isAllowedBrowseDir(dirPath string) bool {
	home, _ := os.UserHomeDir()
	if isSubPath(l.musicDir, dirPath) {
		return true
	}
	if home != "" && isSubPath(home, dirPath) {
		return true
	}
	for _, prefix := range []string{"/run/media", "/media", "/mnt"} {
		if isSubPath(prefix, dirPath) {
			return true
		}
	}
	return false
}

func (l *Library) loadCustomSources() {
	b, err := os.ReadFile(l.sourcesFile)
	if err != nil {
		return
	}
	var list []string
	if json.Unmarshal(b, &list) != nil {
		return
	}
	l.sourcesMu.Lock()
	defer l.sourcesMu.Unlock()
	l.customSources = nil
	for _, p := range list {
		c := filepath.Clean(strings.TrimSpace(p))
		if c != "" {
			if st, errS := os.Stat(c); errS == nil && st.IsDir() && l.isAllowedBrowseDir(c) {
				l.customSources = append(l.customSources, c)
			}
		}
	}
}

func (l *Library) saveCustomSourcesLocked() {
	_ = os.MkdirAll(filepath.Dir(l.sourcesFile), 0755)
	b, _ := json.MarshalIndent(l.customSources, "", "  ")
	_ = os.WriteFile(l.sourcesFile, b, 0644)
}

// AddCustomSource validates and persists an external directory to browse in DJ Studio.
func (l *Library) AddCustomSource(rawDir string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(rawDir))
	if cleaned == "" || cleaned == "." {
		return "", fmt.Errorf("chemin manquant")
	}
	if strings.HasPrefix(cleaned, "~/") {
		if home, _ := os.UserHomeDir(); home != "" {
			cleaned = filepath.Join(home, cleaned[2:])
		}
	}
	realDir, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		realDir = cleaned
	}
	st, err := os.Stat(realDir)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("répertoire introuvable : %s", cleaned)
	}
	if !l.isAllowedBrowseDir(realDir) {
		return "", fmt.Errorf("accès refusé hors accueil/USB")
	}
	l.sourcesMu.Lock()
	defer l.sourcesMu.Unlock()
	for _, cur := range l.customSources {
		if cur == realDir {
			return realDir, nil
		}
	}
	l.customSources = append(l.customSources, realDir)
	l.saveCustomSourcesLocked()
	return realDir, nil
}

// RemoveCustomSource removes a previously added custom directory.
func (l *Library) RemoveCustomSource(rawDir string) {
	cleaned := filepath.Clean(strings.TrimSpace(rawDir))
	l.sourcesMu.Lock()
	defer l.sourcesMu.Unlock()
	filtered := l.customSources[:0]
	for _, p := range l.customSources {
		if p != cleaned {
			filtered = append(filtered, p)
		}
	}
	l.customSources = filtered
	l.saveCustomSourcesLocked()
}

// ListSources returns USB mounts, saved custom folders, and ~/Musique subfolders.
func (l *Library) ListSources() []LibrarySource {
	var out []LibrarySource
	seen := make(map[string]bool)

	for _, usb := range l.removableRoots() {
		name := filepath.Base(usb)
		out = append(out, LibrarySource{
			Label: "🔌 USB : " + name,
			Value: usb,
			Path:  usb,
			Kind:  "usb",
		})
		seen[usb] = true
		if entries, err := os.ReadDir(usb); err == nil {
			for _, e := range entries {
				if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || strings.EqualFold(e.Name(), "System Volume Information") {
					continue
				}
				sub := filepath.Join(usb, e.Name())
				if !seen[sub] {
					seen[sub] = true
					out = append(out, LibrarySource{
						Label: "  ↳ USB/" + name + "/" + e.Name(),
						Value: sub,
						Path:  sub,
						Kind:  "usb",
					})
				}
			}
		}
	}

	l.sourcesMu.RLock()
	customCopy := append([]string(nil), l.customSources...)
	l.sourcesMu.RUnlock()
	for _, cs := range customCopy {
		if seen[cs] {
			continue
		}
		if st, err := os.Stat(cs); err == nil && st.IsDir() {
			seen[cs] = true
			out = append(out, LibrarySource{
				Label: "📂 " + filepath.Base(cs) + " (" + cs + ")",
				Value: cs,
				Path:  cs,
				Kind:  "custom",
			})
		}
	}

	if folders, err := l.ListFolders(); err == nil {
		for _, f := range folders {
			out = append(out, LibrarySource{
				Label: "📁 " + f,
				Value: f,
				Path:  filepath.Join(l.musicDir, f),
				Kind:  "music",
			})
		}
	}
	return out
}

// BrowseDir inspects a directory inside Home, ~/Musique, or USB/removable mounts.
func (l *Library) BrowseDir(rawDir string) (BrowseResult, error) {
	home, _ := os.UserHomeDir()
	target := strings.TrimSpace(rawDir)
	if target == "" {
		usbs := l.removableRoots()
		if len(usbs) > 0 {
			target = filepath.Dir(usbs[0])
		} else if home != "" {
			target = home
		} else {
			target = l.musicDir
		}
	} else if target == "~" || strings.HasPrefix(target, "~/") {
		if home != "" {
			if target == "~" {
				target = home
			} else {
				target = filepath.Join(home, target[2:])
			}
		}
	}
	target = filepath.Clean(target)
	if !l.isAllowedBrowseDir(target) {
		return BrowseResult{}, fmt.Errorf("navigation limitée à votre dossier personnel et aux supports USB (/run/media, /media, /mnt)")
	}
	st, err := os.Stat(target)
	if err != nil || !st.IsDir() {
		return BrowseResult{}, fmt.Errorf("répertoire introuvable : %s", target)
	}

	entries, err := os.ReadDir(target)
	if err != nil {
		return BrowseResult{}, err
	}
	var dirs []BrowseEntry
	audioHere := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if e.IsDir() {
			if strings.EqualFold(e.Name(), "System Volume Information") || strings.EqualFold(e.Name(), "$RECYCLE.BIN") {
				continue
			}
			full := filepath.Join(target, e.Name())
			subAudio := 0
			if subEnts, errSub := os.ReadDir(full); errSub == nil {
				for _, se := range subEnts {
					if !se.IsDir() && audioExts[strings.ToLower(filepath.Ext(se.Name()))] {
						subAudio++
					}
				}
			}
			dirs = append(dirs, BrowseEntry{
				Name:       e.Name(),
				Path:       full,
				HasAudio:   subAudio > 0,
				AudioCount: subAudio,
			})
		} else if audioExts[strings.ToLower(filepath.Ext(e.Name()))] {
			audioHere++
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		return strings.ToLower(dirs[i].Name) < strings.ToLower(dirs[j].Name)
	})

	parent := filepath.Dir(target)
	if parent == target || !l.isAllowedBrowseDir(parent) {
		parent = ""
	}

	var shortcuts []LibrarySource
	for _, usb := range l.removableRoots() {
		shortcuts = append(shortcuts, LibrarySource{
			Label: "🔌 " + filepath.Base(usb),
			Value: usb,
			Path:  usb,
			Kind:  "usb",
		})
	}
	if _, errM := os.Stat(l.musicDir); errM == nil {
		shortcuts = append(shortcuts, LibrarySource{Label: "🎵 ~/Musique", Value: l.musicDir, Path: l.musicDir, Kind: "music"})
	}
	if home != "" {
		shortcuts = append(shortcuts, LibrarySource{Label: "🏠 Accueil (~)", Value: home, Path: home, Kind: "local"})
	}
	for _, rootCand := range []string{"/run/media", "/media", "/mnt"} {
		if stR, errR := os.Stat(rootCand); errR == nil && stR.IsDir() {
			shortcuts = append(shortcuts, LibrarySource{Label: "💾 " + rootCand, Value: rootCand, Path: rootCand, Kind: "usb"})
		}
	}

	return BrowseResult{
		Current:    target,
		Parent:     parent,
		AudioCount: audioHere,
		Dirs:       dirs,
		Shortcuts:  shortcuts,
	}, nil
}

// MusicDir returns the canonical root music directory.
func (l *Library) MusicDir() string {
	return l.musicDir
}

// ValidateMusicPath resolves and validates that path is an existing audio file inside MusicDir, USB mounts, or custom sources.
func (l *Library) ValidateMusicPath(rawPath string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(rawPath))
	if cleaned == "" || cleaned == "." {
		return "", fmt.Errorf("chemin audio manquant")
	}
	targetReal, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", fmt.Errorf("fichier audio introuvable")
	}
	allowed := isSubPath(l.musicDir, targetReal)
	if !allowed {
		for _, prefix := range []string{"/run/media", "/media", "/mnt"} {
			if isSubPath(prefix, targetReal) {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		l.sourcesMu.RLock()
		for _, cs := range l.customSources {
			if isSubPath(cs, targetReal) {
				allowed = true
				break
			}
		}
		l.sourcesMu.RUnlock()
	}
	if !allowed {
		return "", fmt.Errorf("accès refusé hors du répertoire musique")
	}
	info, err := os.Stat(targetReal)
	if err != nil || info.IsDir() {
		return "", fmt.Errorf("fichier audio invalide")
	}
	if !audioExts[strings.ToLower(filepath.Ext(targetReal))] {
		return "", fmt.Errorf("format audio non supporté")
	}
	return targetReal, nil
}

type cachedTrackMeta struct {
	Path       string  `json:"path"`
	Title      string  `json:"title"`
	Artist     string  `json:"artist"`
	Duration   float64 `json:"duration"`
	BPM        float64 `json:"bpm"`
	Camelot    string  `json:"camelot"`
	KeyName    string  `json:"key_name"`
	Energy     float64 `json:"energy"`
	RMSDB      float64 `json:"rms_db"`
	IntroTrim  float64 `json:"intro_trim"`
	OutroStart float64 `json:"outro_start"`
	UserCueIn  bool    `json:"user_cue_in"`
	UserCueOut bool    `json:"user_cue_out"`
	HPSSDone   bool    `json:"hpss_done"`
}

func (l *Library) loadGlobalCache() map[string]cachedTrackMeta {
	out := make(map[string]cachedTrackMeta)
	data, err := os.ReadFile(l.cacheFile)
	if err != nil {
		return out
	}
	_ = json.Unmarshal(data, &out)
	return out
}

func parseFilenameTitleArtist(path string) (artist, title string) {
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	// Strip optional leading year like "1984 - "
	if len(stem) >= 7 && stem[4] == ' ' && stem[5] == '-' && stem[6] == ' ' {
		if _, err := strconv.Atoi(stem[:4]); err == nil {
			stem = strings.TrimSpace(stem[7:])
		}
	}
	if parts := strings.SplitN(stem, " - ", 2); len(parts) == 2 {
		return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	}
	return "", strings.TrimSpace(stem)
}

// ListFolders returns top-level musical folders inside MusicDir.
func (l *Library) ListFolders() ([]string, error) {
	entries, err := os.ReadDir(l.musicDir)
	if err != nil {
		return nil, err
	}
	folders := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if excludedFolders[strings.ToLower(e.Name())] {
			continue
		}
		folders = append(folders, e.Name())
	}
	sort.Slice(folders, func(i, j int) bool {
		return strings.ToLower(folders[i]) < strings.ToLower(folders[j])
	})
	return folders, nil
}

// ListTracks scans MusicDir (or an external USB / allowed custom folder) and merges OpenAudio metadata.
func (l *Library) ListTracks(folderFilter, searchQuery string) ([]TrackItem, error) {
	cache := l.loadGlobalCache()
	scanRoot := l.musicDir
	externalRoot := false
	ff := strings.TrimSpace(folderFilter)
	if ff != "" && ff != "__all__" {
		if filepath.IsAbs(ff) {
			cleanAbs := filepath.Clean(ff)
			if l.isAllowedBrowseDir(cleanAbs) {
				if st, errStat := os.Stat(cleanAbs); errStat == nil && st.IsDir() {
					scanRoot = cleanAbs
					externalRoot = !isSubPath(l.musicDir, cleanAbs)
				}
			}
		} else {
			cand := filepath.Clean(filepath.Join(l.musicDir, ff))
			if isSubPath(l.musicDir, cand) {
				if st, errStat := os.Stat(cand); errStat == nil && st.IsDir() {
					scanRoot = cand
				}
			}
		}
	}

	q := strings.ToLower(strings.TrimSpace(searchQuery))
	items := make([]TrackItem, 0, 128)
	relBase := l.musicDir
	if externalRoot {
		relBase = scanRoot
	}

	_ = filepath.WalkDir(scanRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			nameLow := strings.ToLower(d.Name())
			if strings.HasPrefix(d.Name(), ".") || strings.EqualFold(d.Name(), "System Volume Information") || strings.EqualFold(d.Name(), "$RECYCLE.BIN") || (!externalRoot && excludedFolders[nameLow]) || strings.Contains(nameLow, "cuñas y frases radiales") {
				if p != scanRoot {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !audioExts[strings.ToLower(filepath.Ext(p))] {
			return nil
		}
		rel, _ := filepath.Rel(relBase, p)
		folderName := ""
		if externalRoot {
			if idx := strings.IndexRune(rel, filepath.Separator); idx > 0 {
				folderName = filepath.Base(scanRoot) + "/" + rel[:idx]
			} else {
				folderName = filepath.Base(scanRoot)
			}
		} else if idx := strings.IndexRune(rel, filepath.Separator); idx > 0 {
			folderName = rel[:idx]
		} else if ff != "" && ff != "__all__" {
			folderName = ff
		}
		artist, title := parseFilenameTitleArtist(p)
		item := TrackItem{
			Path:    p,
			RelPath: rel,
			Folder:  folderName,
			Artist:  artist,
			Title:   title,
		}
		if meta, ok := cache[p]; ok {
			if strings.TrimSpace(meta.Title) != "" {
				item.Title = meta.Title
			}
			if strings.TrimSpace(meta.Artist) != "" {
				item.Artist = meta.Artist
			}
			item.Duration = meta.Duration
			item.BPM = meta.BPM
			item.Camelot = meta.Camelot
			item.KeyName = meta.KeyName
			item.Energy = meta.Energy
			item.RMSDB = meta.RMSDB
			item.IntroTrim = meta.IntroTrim
			item.OutroStart = meta.OutroStart
			item.UserCueIn = meta.UserCueIn
			item.UserCueOut = meta.UserCueOut
			item.Analyzed = meta.BPM > 0
		}
		if q != "" {
			hay := strings.ToLower(item.Title + " " + item.Artist + " " + item.Folder + " " + item.Camelot)
			if !strings.Contains(hay, q) {
				return nil
			}
		}
		items = append(items, item)
		return nil
	})

	sort.Slice(items, func(i, j int) bool {
		if items[i].Folder != items[j].Folder {
			return strings.ToLower(items[i].Folder) < strings.ToLower(items[j].Folder)
		}
		return strings.ToLower(items[i].Title) < strings.ToLower(items[j].Title)
	})
	return items, nil
}

// GetWaveform computes (and caches in memory) compact peak buckets using ffmpeg.
func (l *Library) GetWaveform(ctx context.Context, path string, targetBuckets int) (WaveformData, error) {
	validPath, err := l.ValidateMusicPath(path)
	if err != nil {
		return WaveformData{}, err
	}
	if targetBuckets <= 64 {
		targetBuckets = 720
	}
	if targetBuckets > 4096 {
		targetBuckets = 4096
	}

	keyBytes := sha1.Sum([]byte(fmt.Sprintf("%s|%d", validPath, targetBuckets)))
	cacheKey := hex.EncodeToString(keyBytes[:])

	l.waveformMu.RLock()
	if wf, ok := l.waveformCache[cacheKey]; ok {
		l.waveformMu.RUnlock()
		return wf, nil
	}
	l.waveformMu.RUnlock()

	const sampleRate = 400
	cmdCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(
		cmdCtx,
		"ffmpeg", "-v", "error", "-i", validPath,
		"-f", "f32le", "-ar", strconv.Itoa(sampleRate), "-ac", "1", "pipe:1",
	)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return WaveformData{}, fmt.Errorf("extraction forme d'onde impossible: %w", err)
	}

	raw := stdout.Bytes()
	nSamples := len(raw) / 4
	if nSamples == 0 {
		return WaveformData{}, fmt.Errorf("fichier audio vide")
	}

	samples := make([]float32, nSamples)
	for i := 0; i < nSamples; i++ {
		bits := binary.LittleEndian.Uint32(raw[i*4 : (i+1)*4])
		v := math.Abs(float64(math.Float32frombits(bits)))
		if v > 1.0 {
			v = 1.0
		}
		samples[i] = float32(v)
	}

	peaks := make([]float32, targetBuckets)
	for b := 0; b < targetBuckets; b++ {
		s0 := (b * nSamples) / targetBuckets
		s1 := ((b + 1) * nSamples) / targetBuckets
		if s1 <= s0 {
			s1 = s0 + 1
		}
		if s1 > nSamples {
			s1 = nSamples
		}
		var maxP float32
		for i := s0; i < s1; i++ {
			if samples[i] > maxP {
				maxP = samples[i]
			}
		}
		peaks[b] = float32(math.Round(float64(maxP)*1000.0) / 1000.0)
	}

	wf := WaveformData{
		Path:     validPath,
		Duration: math.Round((float64(nSamples)/float64(sampleRate))*100.0) / 100.0,
		Peaks:    peaks,
	}

	l.waveformMu.Lock()
	l.waveformCache[cacheKey] = wf
	l.waveformMu.Unlock()
	return wf, nil
}

// AnalyzeTrack invokes openaudio_engine.py to compute/refresh HPSS mix windows, BPM, and Camelot key.
func (l *Library) AnalyzeTrack(ctx context.Context, path string) (TrackItem, error) {
	validPath, err := l.ValidateMusicPath(path)
	if err != nil {
		return TrackItem{}, err
	}

	pyBin := filepath.Join("skills", "openaudio_dj_mix", "venv", "bin", "python")
	if _, statErr := os.Stat(pyBin); statErr != nil {
		pyBin = "python3"
	}

	pyScript := `
import json, sys, os
sys.path.insert(0, os.path.join(os.getcwd(), "skills", "openaudio_dj_mix"))
import openaudio_engine as eng
path = sys.argv[1]
cache = eng.load_analysis_cache()
mixxx = eng.load_mixxx_index()
tr = eng.analyze_track_openaudio(path, mixxx, cache)
if not tr:
    raise RuntimeError("analyse échouée")
tr = eng.ensure_track_mix_windows(tr)
print(json.dumps({
    "path": tr.path,
    "title": tr.title,
    "artist": tr.artist,
    "duration": tr.duration,
    "bpm": tr.bpm,
    "camelot": tr.camelot,
    "key": tr.key_name,
    "energy": tr.energy,
    "rms_db": tr.rms_db,
    "intro_trim": tr.intro_trim,
    "outro_start": tr.outro_start,
    "analyzed": True,
}, ensure_ascii=False))
`
	cmdCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, pyBin, "-c", pyScript, validPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return TrackItem{}, fmt.Errorf("analyse OpenAudio échouée: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	rawOut := strings.TrimSpace(string(out))
	if idx := strings.LastIndex(rawOut, "{"); idx >= 0 {
		rawOut = rawOut[idx:]
	}
	var item TrackItem
	if err := json.Unmarshal([]byte(rawOut), &item); err != nil {
		return TrackItem{}, fmt.Errorf("réponse analyse invalide: %w", err)
	}
	rel, errRel := filepath.Rel(l.musicDir, validPath)
	if errRel != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		item.RelPath = filepath.Base(validPath)
		item.Folder = filepath.Base(filepath.Dir(validPath))
	} else {
		item.RelPath = rel
		if idx := strings.IndexRune(rel, filepath.Separator); idx > 0 {
			item.Folder = rel[:idx]
		}
	}
	return item, nil
}

// UpdateTrackCue persists user-adjusted Mix-In / Mix-Out cue positions into Pixel's OpenAudio cache.
func (l *Library) UpdateTrackCue(path string, introTrim *float64, outroStart *float64, shortMix bool) (TrackItem, error) {
	validPath, err := l.ValidateMusicPath(path)
	if err != nil {
		return TrackItem{}, err
	}
	info, err := os.Stat(validPath)
	if err != nil {
		return TrackItem{}, err
	}

	l.cacheMu.Lock()
	defer l.cacheMu.Unlock()

	rawCache := make(map[string]map[string]any)
	if data, rErr := os.ReadFile(l.cacheFile); rErr == nil {
		_ = json.Unmarshal(data, &rawCache)
	}
	entry := rawCache[validPath]
	if entry == nil {
		artist, title := parseFilenameTitleArtist(validPath)
		entry = map[string]any{
			"path":   validPath,
			"artist": artist,
			"title":  title,
			"mtime":  float64(info.ModTime().UnixNano()) / 1e9,
			"size":   info.Size(),
		}
	}
	if introTrim != nil && *introTrim >= 0 {
		v := math.Round(*introTrim*1000) / 1000
		entry["intro_trim"] = v
		entry["user_cue_in"] = true
		entry["hpss_done"] = true
		if hv, ok := entry["hpss_ver"].(float64); !ok || hv < 10 {
			entry["hpss_ver"] = 10
		}
	}
	if outroStart != nil && *outroStart > 0 {
		v := math.Round(*outroStart*1000) / 1000
		if shortMix {
			entry["short_outro_start"] = v
			if _, ok := entry["outro_start"]; !ok {
				entry["outro_start"] = v
			}
		} else {
			entry["outro_start"] = v
		}
		entry["user_cue_out"] = true
		entry["hpss_done"] = true
		if hv, ok := entry["hpss_ver"].(float64); !ok || hv < 10 {
			entry["hpss_ver"] = 10
		}
	}
	rawCache[validPath] = entry

	if err := os.MkdirAll(filepath.Dir(l.cacheFile), 0755); err == nil {
		if encoded, mErr := json.MarshalIndent(rawCache, "", "  "); mErr == nil {
			_ = os.WriteFile(l.cacheFile+".tmp", encoded, 0644)
			_ = os.Rename(l.cacheFile+".tmp", l.cacheFile)
		}
	}

	item := TrackItem{Path: validPath, Analyzed: true}
	if v, ok := entry["title"].(string); ok {
		item.Title = v
	}
	if v, ok := entry["artist"].(string); ok {
		item.Artist = v
	}
	if v, ok := entry["duration"].(float64); ok {
		item.Duration = v
	}
	if v, ok := entry["bpm"].(float64); ok {
		item.BPM = v
	}
	if v, ok := entry["camelot"].(string); ok {
		item.Camelot = v
	}
	if v, ok := entry["key_name"].(string); ok {
		item.KeyName = v
	}
	if v, ok := entry["intro_trim"].(float64); ok {
		item.IntroTrim = v
	}
	if v, ok := entry["outro_start"].(float64); ok {
		item.OutroStart = v
	}
	if shortMix {
		if v, ok := entry["short_outro_start"].(float64); ok && v > 0 {
			item.OutroStart = v
		}
	}
	return item, nil
}

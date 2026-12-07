package djstudio

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	flx4RemapMasterSink = "pixel_flx4_master_1_2"
	flx4RemapCueSink    = "pixel_flx4_cue_3_4"
	mk2RemapMasterSink  = "pixel_mk2_master_1_2"
	mk2RemapCueSink     = "pixel_mk2_cue_3_4"
)

var audioRoutingConfigMu sync.Mutex

// SavedAudioRoutingConfig persists the DJ Studio sound card routing on disk across browsers/profiles/restarts.
type SavedAudioRoutingConfig struct {
	Master      string  `json:"master"`
	MasterLabel string  `json:"master_label,omitempty"`
	Cue         string  `json:"cue"`
	CueLabel    string  `json:"cue_label,omitempty"`
	CueVol      float64 `json:"cue_vol"`
	CueMix      float64 `json:"cue_mix"`
	Configured  bool    `json:"configured"`
	UpdatedAt   string  `json:"updated_at,omitempty"`
}

func audioRoutingConfigPath() string {
	if custom := strings.TrimSpace(os.Getenv("PIXEL_DJ_AUDIO_CONFIG_PATH")); custom != "" {
		return custom
	}
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		return filepath.Join(cfgDir, "pixel", "dj_audio_routing.json")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "pixel", "dj_audio_routing.json")
	}
	return "dj_audio_routing.json"
}

func defaultSavedAudioRoutingConfig() SavedAudioRoutingConfig {
	return SavedAudioRoutingConfig{
		Master:     "__default__",
		Cue:        "",
		CueVol:     0.85,
		CueMix:     0.0,
		Configured: false,
	}
}

func loadSavedAudioRoutingConfig() SavedAudioRoutingConfig {
	audioRoutingConfigMu.Lock()
	defer audioRoutingConfigMu.Unlock()

	cfg := defaultSavedAudioRoutingConfig()
	raw, err := os.ReadFile(audioRoutingConfigPath())
	if err != nil {
		return cfg
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return defaultSavedAudioRoutingConfig()
	}
	if cfg.CueVol <= 0 || cfg.CueVol > 1.5 {
		cfg.CueVol = 0.85
	}
	if cfg.CueMix < 0 || cfg.CueMix > 1.0 {
		cfg.CueMix = 0.0
	}
	if cfg.Master == "" {
		cfg.Master = "__default__"
	}
	return cfg
}

func saveAudioRoutingConfig(cfg SavedAudioRoutingConfig) error {
	audioRoutingConfigMu.Lock()
	defer audioRoutingConfigMu.Unlock()

	if cfg.CueVol <= 0 || cfg.CueVol > 1.5 {
		cfg.CueVol = 0.85
	}
	if cfg.CueMix < 0 || cfg.CueMix > 1.0 {
		cfg.CueMix = 0.0
	}
	if cfg.Master == "" {
		cfg.Master = "__default__"
	}
	cfg.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	path := audioRoutingConfigPath()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type pactlSinkInfo struct {
	Index               int    `json:"index"`
	Name                string `json:"name"`
	Description         string `json:"description"`
	ChannelMap          string `json:"channel_map"`
	SampleSpecification string `json:"sample_specification"`
}

type pactlCardInfo struct {
	Index         int                    `json:"index"`
	Name          string                 `json:"name"`
	ActiveProfile string                 `json:"active_profile"`
	Profiles      map[string]interface{} `json:"profiles"`
}

type pactlSinkInputInfo struct {
	Index      int               `json:"index"`
	Sink       int               `json:"sink"`
	ChannelMap string            `json:"channel_map"`
	Properties map[string]string `json:"properties"`
}

// AudioOutputOption describes a selectable Master or Headphone output target in Pixel DJ Studio.
type AudioOutputOption struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Kind     string `json:"kind"` // "flx4_ch12", "flx4_ch34", "sink"
	SinkName string `json:"sink_name"`
	Channels int    `json:"channels"`
}

func runPactlJSON(args ...string) ([]byte, error) {
	if _, err := exec.LookPath("pactl"); err != nil {
		return nil, err
	}
	fullArgs := append([]string{"-f", "json"}, args...)
	cmd := exec.Command("pactl", fullArgs...)
	return cmd.Output()
}

func listPactlSinks() ([]pactlSinkInfo, error) {
	out, err := runPactlJSON("list", "sinks")
	if err != nil {
		return nil, err
	}
	var sinks []pactlSinkInfo
	if err := json.Unmarshal(out, &sinks); err != nil {
		return nil, err
	}
	return sinks, nil
}

func listPactlCards() ([]pactlCardInfo, error) {
	out, err := runPactlJSON("list", "cards")
	if err != nil {
		return nil, err
	}
	var cards []pactlCardInfo
	if err := json.Unmarshal(out, &cards); err != nil {
		return nil, err
	}
	return cards, nil
}

func listPactlSinkInputs() ([]pactlSinkInputInfo, error) {
	out, err := runPactlJSON("list", "sink-inputs")
	if err != nil {
		return nil, err
	}
	var inputs []pactlSinkInputInfo
	if err := json.Unmarshal(out, &inputs); err != nil {
		return nil, err
	}
	return inputs, nil
}

func getPactlDefaultSink() string {
	if _, err := exec.LookPath("pactl"); err != nil {
		return ""
	}
	out, err := exec.Command("pactl", "get-default-sink").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func isFLX4HardwareSink(s pactlSinkInfo) bool {
	if s.Name == flx4RemapMasterSink || s.Name == flx4RemapCueSink {
		return false
	}
	up := strings.ToUpper(s.Name + " " + s.Description)
	return strings.Contains(up, "DDJ-FLX4") || strings.Contains(up, "DDJFLX4")
}

func isMK2HardwareSink(s pactlSinkInfo) bool {
	if s.Name == mk2RemapMasterSink || s.Name == mk2RemapCueSink {
		return false
	}
	up := strings.ToUpper(s.Name + " " + s.Description)
	return strings.Contains(up, "INPULSE_200_MK2") || strings.Contains(up, "INPULSE 200 MK2") ||
		(strings.Contains(up, "GUILLEMOT") && strings.Contains(up, "INPULSE"))
}

func ensureQuadControllerVirtualSinks(
	cardMatch func(name string) bool,
	sinkMatch func(s pactlSinkInfo) bool,
	masterRemapSink, cueRemapSink string,
	masterDesc, cueDesc string,
) (hwSinkName string, found bool) {
	cards, err := listPactlCards()
	if err != nil {
		return "", false
	}

	for _, c := range cards {
		if !cardMatch(c.Name) {
			continue
		}
		found = true
		if !strings.Contains(c.ActiveProfile, "surround-40") {
			targetProfile := ""
			for _, candidate := range []string{
				"output:analog-surround-40+input:analog-stereo",
				"output:analog-surround-40",
			} {
				if _, ok := c.Profiles[candidate]; ok {
					targetProfile = candidate
					break
				}
			}
			if targetProfile != "" {
				_ = exec.Command("pactl", "set-card-profile", c.Name, targetProfile).Run()
				time.Sleep(80 * time.Millisecond)
			}
		}
		break
	}
	if !found {
		return "", false
	}

	sinks, err := listPactlSinks()
	if err != nil {
		return "", true
	}

	hasMasterRemap := false
	hasCueRemap := false
	for _, s := range sinks {
		if sinkMatch(s) && hwSinkName == "" {
			hwSinkName = s.Name
		}
		if s.Name == masterRemapSink {
			hasMasterRemap = true
		}
		if s.Name == cueRemapSink {
			hasCueRemap = true
		}
	}
	if hwSinkName == "" {
		return "", true
	}

	// Ensure 0 dB (100%) unity volume and unmute on the 4-channel hardware sink
	_ = exec.Command("pactl", "set-sink-mute", hwSinkName, "0").Run()
	_ = exec.Command("pactl", "set-sink-volume", hwSinkName, "100%").Run()

	if !hasMasterRemap {
		_ = exec.Command(
			"pactl", "load-module", "module-remap-sink",
			"sink_name="+masterRemapSink,
			"master="+hwSinkName,
			"channels=2",
			"master_channel_map=front-left,front-right",
			"channel_map=front-left,front-right",
			"remix=no",
			"sink_properties=device.description="+masterDesc,
		).Run()
	}
	if !hasCueRemap {
		_ = exec.Command(
			"pactl", "load-module", "module-remap-sink",
			"sink_name="+cueRemapSink,
			"master="+hwSinkName,
			"channels=2",
			"master_channel_map=rear-left,rear-right",
			"channel_map=front-left,front-right",
			"remix=no",
			"sink_properties=device.description="+cueDesc,
		).Run()
	}

	_ = exec.Command("pactl", "set-sink-mute", masterRemapSink, "0").Run()
	_ = exec.Command("pactl", "set-sink-volume", masterRemapSink, "100%").Run()
	_ = exec.Command("pactl", "set-sink-mute", cueRemapSink, "0").Run()
	_ = exec.Command("pactl", "set-sink-volume", cueRemapSink, "100%").Run()

	return hwSinkName, true
}

// ensureFLX4QuadAndVirtualSinks makes sure the DDJ-FLX4 card is in 4.0 Surround mode at 100% volume
// and creates idempotent stereo remap sinks for Channels 1-2 (Master) and Channels 3-4 (Headphones).
func ensureFLX4QuadAndVirtualSinks() (hwSinkName string, flx4Found bool) {
	return ensureQuadControllerVirtualSinks(
		func(name string) bool {
			up := strings.ToUpper(name)
			return strings.Contains(up, "DDJ-FLX4") || strings.Contains(up, "DDJFLX4")
		},
		isFLX4HardwareSink,
		flx4RemapMasterSink,
		flx4RemapCueSink,
		"DDJ-FLX4_Master_Canaux_1-2",
		"DDJ-FLX4_Ecouteurs_Canaux_3-4",
	)
}

// ensureMK2QuadAndVirtualSinks makes sure the Hercules DJControl Inpulse 200 Mk2 is in 4.0 Surround mode
// and creates idempotent stereo remap sinks for Channels 1-2 (Master) and Channels 3-4 (Headphones).
func ensureMK2QuadAndVirtualSinks() (hwSinkName string, mk2Found bool) {
	return ensureQuadControllerVirtualSinks(
		func(name string) bool {
			up := strings.ToUpper(name)
			return strings.Contains(up, "INPULSE_200_MK2") || (strings.Contains(up, "GUILLEMOT") && strings.Contains(up, "INPULSE"))
		},
		isMK2HardwareSink,
		mk2RemapMasterSink,
		mk2RemapCueSink,
		"Inpulse200Mk2_Master_Canaux_1-2",
		"Inpulse200Mk2_Ecouteurs_Canaux_3-4",
	)
}

func isBrowserAudioClient(props map[string]string) bool {
	if props == nil {
		return false
	}
	blob := strings.ToLower(props["application.name"] + " " + props["application.process.binary"] + " " + props["node.name"])
	for _, kw := range []string{"chromium", "chrome", "brave", "firefox", "webkit", "pixelmixgui"} {
		if strings.Contains(blob, kw) {
			return true
		}
	}
	return false
}

func moveBrowserStreams(masterSink, cueSink string, quadMode bool, hwQuadSink string) {
	inputs, err := listPactlSinkInputs()
	if err != nil || len(inputs) == 0 {
		return
	}

	var browserInputs []pactlSinkInputInfo
	for _, in := range inputs {
		if isBrowserAudioClient(in.Properties) {
			browserInputs = append(browserInputs, in)
		}
	}
	if len(browserInputs) == 0 {
		return
	}
	sort.Slice(browserInputs, func(i, j int) bool {
		return browserInputs[i].Index < browserInputs[j].Index
	})

	if quadMode && hwQuadSink != "" {
		// Move any 4-channel browser stream onto the raw 4.0 controller sink
		movedQuad := false
		for _, bi := range browserInputs {
			if strings.Count(bi.ChannelMap, ",")+1 >= 4 {
				_ = exec.Command("pactl", "move-sink-input", strconv.Itoa(bi.Index), hwQuadSink).Run()
				movedQuad = true
			}
		}
		if movedQuad {
			return
		}
	}

	// 2-channel stream routing: earliest stream = AudioContext Master, subsequent stream(s) = cueAudioEl Headphones
	if masterSink != "" {
		_ = exec.Command("pactl", "move-sink-input", strconv.Itoa(browserInputs[0].Index), masterSink).Run()
	}
	if cueSink != "" && len(browserInputs) >= 2 {
		for _, bi := range browserInputs[1:] {
			_ = exec.Command("pactl", "move-sink-input", strconv.Itoa(bi.Index), cueSink).Run()
		}
	}
}

func sinkExists(sinks []pactlSinkInfo, name string) bool {
	if name == "" {
		return false
	}
	for _, s := range sinks {
		if s.Name == name {
			return true
		}
	}
	return false
}

func buildAudioRoutingSnapshot() map[string]any {
	hwSink, flx4Found := ensureFLX4QuadAndVirtualSinks()
	mk2Sink, mk2Found := ensureMK2QuadAndVirtualSinks()
	sinks, _ := listPactlSinks()
	defSink := getPactlDefaultSink()
	savedCfg := loadSavedAudioRoutingConfig()

	var masterOpts []AudioOutputOption
	var cueOpts []AudioOutputOption

	if flx4Found && hwSink != "" {
		masterOpts = append(masterOpts, AudioOutputOption{
			ID:       "flx4_ch12",
			Label:    "🎛 DDJ-FLX4 — Canaux 1 & 2 (Master RCA)",
			Kind:     "flx4_ch12",
			SinkName: flx4RemapMasterSink,
			Channels: 2,
		})
		cueOpts = append(cueOpts, AudioOutputOption{
			ID:       "flx4_ch34",
			Label:    "🎧 DDJ-FLX4 — Canaux 3 & 4 (Sortie Écouteurs)",
			Kind:     "flx4_ch34",
			SinkName: flx4RemapCueSink,
			Channels: 2,
		})
	}

	if mk2Found && mk2Sink != "" {
		masterOpts = append(masterOpts, AudioOutputOption{
			ID:       "mk2_ch12",
			Label:    "🎛 Inpulse 200 Mk2 — Canaux 1 & 2 (Master)",
			Kind:     "mk2_ch12",
			SinkName: mk2RemapMasterSink,
			Channels: 2,
		})
		cueOpts = append(cueOpts, AudioOutputOption{
			ID:       "mk2_ch34",
			Label:    "🎧 Inpulse 200 Mk2 — Canaux 3 & 4 (Écouteurs)",
			Kind:     "mk2_ch34",
			SinkName: mk2RemapCueSink,
			Channels: 2,
		})
	}

	for _, s := range sinks {
		if s.Name == flx4RemapMasterSink || s.Name == flx4RemapCueSink || isFLX4HardwareSink(s) ||
			s.Name == mk2RemapMasterSink || s.Name == mk2RemapCueSink || isMK2HardwareSink(s) {
			continue
		}
		desc := strings.TrimSpace(s.Description)
		if desc == "" {
			desc = s.Name
		}
		masterOpts = append(masterOpts, AudioOutputOption{
			ID:       s.Name,
			Label:    fmt.Sprintf("🔊 %s", desc),
			Kind:     "sink",
			SinkName: s.Name,
			Channels: 2,
		})
		cueOpts = append(cueOpts, AudioOutputOption{
			ID:       s.Name,
			Label:    fmt.Sprintf("🎧 %s", desc),
			Kind:     "sink",
			SinkName: s.Name,
			Channels: 2,
		})
	}

	return map[string]any{
		"status":                "ok",
		"flx4_found":            flx4Found,
		"flx4_quad_sink":        hwSink,
		"flx4_master_sink_name": flx4RemapMasterSink,
		"flx4_cue_sink_name":    flx4RemapCueSink,
		"mk2_found":             mk2Found,
		"mk2_quad_sink":         mk2Sink,
		"mk2_master_sink_name":  mk2RemapMasterSink,
		"mk2_cue_sink_name":     mk2RemapCueSink,
		"default_sink":          defSink,
		"master_options":        masterOpts,
		"cue_options":           cueOpts,
		"saved_config":          savedCfg,
		"saved_master":          savedCfg.Master,
		"saved_cue":             savedCfg.Cue,
		"saved_configured":      savedCfg.Configured,
		"saved_cue_vol":         savedCfg.CueVol,
		"saved_cue_mix":         savedCfg.CueMix,
	}
}

func (h *Handler) handleAudioRouting(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, buildAudioRoutingSnapshot())
		return

	case http.MethodPost:
		var body struct {
			Master        string   `json:"master"`
			MasterLabel   string   `json:"master_label"`
			Cue           string   `json:"cue"`
			CueLabel      string   `json:"cue_label"`
			CueVol        *float64 `json:"cue_vol"`
			CueMix        *float64 `json:"cue_mix"`
			UsedSetSinkID bool     `json:"used_set_sink_id"`
			Save          bool     `json:"save"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
			return
		}

		_, flx4Found := ensureFLX4QuadAndVirtualSinks()
		_, mk2Found := ensureMK2QuadAndVirtualSinks()
		sinks, _ := listPactlSinks()

		masterChoice := strings.TrimSpace(body.Master)
		if masterChoice == "" {
			masterChoice = "__default__"
		}
		cueChoice := strings.TrimSpace(body.Cue)

		if body.Save {
			cur := loadSavedAudioRoutingConfig()
			cur.Master = masterChoice
			if strings.TrimSpace(body.MasterLabel) != "" {
				cur.MasterLabel = strings.TrimSpace(body.MasterLabel)
			}
			cur.Cue = cueChoice
			if strings.TrimSpace(body.CueLabel) != "" {
				cur.CueLabel = strings.TrimSpace(body.CueLabel)
			}
			if body.CueVol != nil {
				cur.CueVol = *body.CueVol
			}
			if body.CueMix != nil {
				cur.CueMix = *body.CueMix
			}
			cur.Configured = true
			_ = saveAudioRoutingConfig(cur)
		}

		resolvedMasterSink := masterChoice
		if masterChoice == "flx4_ch12" {
			resolvedMasterSink = flx4RemapMasterSink
		} else if masterChoice == "mk2_ch12" {
			resolvedMasterSink = mk2RemapMasterSink
		}

		resolvedCueSink := ""
		if cueChoice == "flx4_ch34" {
			resolvedCueSink = flx4RemapCueSink
		} else if cueChoice == "mk2_ch34" {
			resolvedCueSink = mk2RemapCueSink
		} else if cueChoice != "" && cueChoice != "__split__" && cueChoice != "__none__" {
			resolvedCueSink = cueChoice
		}

		effectiveFallback := false
		masterTargetAvailable := resolvedMasterSink == "__default__" || sinkExists(sinks, resolvedMasterSink)
		cueTargetAvailable := resolvedCueSink == "" || sinkExists(sinks, resolvedCueSink)

		if _, err := exec.LookPath("pactl"); err == nil {
			if resolvedMasterSink != "" && resolvedMasterSink != "__default__" && masterTargetAvailable {
				_ = exec.Command("pactl", "set-default-sink", resolvedMasterSink).Run()
			} else if resolvedMasterSink != "" && resolvedMasterSink != "__default__" && !masterTargetAvailable {
				effectiveFallback = true
			}
			if !body.UsedSetSinkID {
				moveTargetMaster := ""
				if resolvedMasterSink != "" && resolvedMasterSink != "__default__" && masterTargetAvailable {
					moveTargetMaster = resolvedMasterSink
				}
				moveTargetCue := ""
				if resolvedCueSink != "" && cueTargetAvailable {
					moveTargetCue = resolvedCueSink
				}
				if moveTargetMaster != "" || moveTargetCue != "" {
					moveBrowserStreams(moveTargetMaster, moveTargetCue, false, "")
				}
			}
		}

		snap := buildAudioRoutingSnapshot()
		snap["applied_master"] = masterChoice
		snap["applied_cue"] = cueChoice
		snap["flx4_ready"] = flx4Found
		snap["mk2_ready"] = mk2Found
		snap["master_available"] = masterTargetAvailable
		snap["cue_available"] = cueTargetAvailable
		snap["effective_fallback"] = effectiveFallback
		writeJSON(w, http.StatusOK, snap)
		return

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

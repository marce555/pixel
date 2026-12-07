package djstudio

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DirectorTrackSummary describes a track candidate or active track with OpenAudio MIR features.
type DirectorTrackSummary struct {
	Index           int     `json:"index,omitempty"`
	Path            string  `json:"path"`
	Title           string  `json:"title"`
	Artist          string  `json:"artist"`
	Folder          string  `json:"folder,omitempty"`
	BPM             float64 `json:"bpm"`
	StretchRatio    float64 `json:"stretch_ratio,omitempty"`
	Camelot         string  `json:"camelot"`
	Key             string  `json:"key,omitempty"`
	CamelotScore    int     `json:"camelot_score,omitempty"`
	Energy          float64 `json:"energy"`
	RMSdB           float64 `json:"rms_db,omitempty"`
	Duration        float64 `json:"duration"`
	IntroTrim       float64 `json:"intro_trim"`
	OutroStart      float64 `json:"outro_start"`
	ShortOutroStart float64 `json:"short_outro_start,omitempty"`
	OpenAudioScore  float64 `json:"openaudio_score,omitempty"`
	Forced          bool    `json:"forced,omitempty"`
}

// DirectorTransitionTelemetry contains spectral, rhythmic, and vocal measurements computed by OpenAudio
// on the exact outgoing tail and incoming intro segments before rendering a transition.
type DirectorTransitionTelemetry struct {
	OutTailSec           float64 `json:"out_tail_sec"`
	TempoRatio           float64 `json:"tempo_ratio"`
	TooWideForBeatmatch  bool    `json:"too_wide_for_beatmatch"`
	RhythmicOK           bool    `json:"rhythmic_ok"`
	RhythmicReason       string  `json:"rhythmic_reason"`
	PerfectLock          bool    `json:"perfect_lock"`
	OutRhythmRunwaySec   float64 `json:"out_rhythm_runway_sec"`
	OutCleanRunwaySec    float64 `json:"out_clean_runway_sec"`
	InRhythmRunwaySec    float64 `json:"in_rhythm_runway_sec"`
	InCleanRunwaySec     float64 `json:"in_clean_runway_sec"`
	SharedCleanRunwaySec float64 `json:"shared_clean_runway_sec"`
	StemEchoOK           bool    `json:"stem_echo_ok"`
	OutVocalRatio        float64 `json:"out_vocal_ratio"`
	IntroLoopOK          bool    `json:"intro_loop_ok"`
	OutBeatCV            float64 `json:"out_beat_cv"`
	InBeatCV             float64 `json:"in_beat_cv"`
	KickLock             float64 `json:"kick_lock"`
	VocalClash           float64 `json:"vocal_clash"`
	CuePairScore         float64 `json:"cue_pair_score"`
	CamelotScore         int     `json:"camelot_score"`
	EnergyDelta          float64 `json:"energy_delta"`
	HeuristicMode        string  `json:"heuristic_mode"`
	HeuristicReason      string  `json:"heuristic_reason"`
	HeuristicPace        string  `json:"heuristic_pace"`
	HeuristicSyncSec     float64 `json:"heuristic_sync_sec"`
	HeuristicHoldSec     float64 `json:"heuristic_hold_sec"`
	HeuristicEffect      string  `json:"heuristic_effect"`
}

// DirectorDirective represents live artistic instructions sent by Pixel (or the user) to steer OpenAudio.
type DirectorDirective struct {
	EnergyDirection     string `json:"energy_direction,omitempty"`     // "auto", "up", "peak", "chill"
	PreferredTransition string `json:"preferred_transition,omitempty"` // "auto", "drop_in", "crossfade", "stem_echo_out", "loop_tease", "creative_layer", "echo_drop_in", "vinyl_brake"
	PreferredEffect     string `json:"preferred_effect,omitempty"`     // "auto", "jet_flanger", "echo_out", "filter_sweep", "vinyl_brake", "none"
	PreferredPace       string `json:"preferred_pace,omitempty"`       // "auto", "short", "medium", "long"
	MoodHint            string `json:"mood_hint,omitempty"`            // e.g. "italo disco énergique", "instrumental", "années 80"
	OneShot             bool   `json:"one_shot,omitempty"`
	UpdatedAt           string `json:"updated_at,omitempty"`
}

// DirectorDecideRequest is sent by openaudio_mix_worker.py before selecting a track or rendering a transition.
type DirectorDecideRequest struct {
	Stage           string                       `json:"stage"` // "pick_track" or "transition"
	SessionID       string                       `json:"session_id"`
	TransitionIndex int                          `json:"transition_index"`
	AnchorBPM       float64                      `json:"anchor_bpm"`
	CurrentBPM      float64                      `json:"current_bpm"`
	ShortMix        bool                         `json:"short_mix"`
	Concierto       bool                         `json:"concierto"`
	StudioMode      bool                         `json:"studio_mode"`
	LastMode        string                       `json:"last_mode"`
	CurrTrack       DirectorTrackSummary         `json:"curr_track"`
	NextTrack       *DirectorTrackSummary        `json:"next_track,omitempty"`
	Candidates      []DirectorTrackSummary       `json:"candidates,omitempty"`
	RecentTracks    []DirectorTrackSummary       `json:"recent_tracks,omitempty"`
	Telemetry       *DirectorTransitionTelemetry `json:"telemetry,omitempty"`
	Directive       DirectorDirective            `json:"directive"`
}

// DirectorDecision is Pixel's artistic DJ decision returned to openaudio_mix_worker.py.
type DirectorDecision struct {
	Source               string  `json:"source"` // "pixel_llm" or "pixel_expert"
	ChosenTrackPath      string  `json:"chosen_track_path,omitempty"`
	ChosenIndex          int     `json:"chosen_index,omitempty"`
	TransitionType       string  `json:"transition_type,omitempty"`
	Effect               string  `json:"effect,omitempty"`
	Pace                 string  `json:"pace,omitempty"`
	TargetSyncSec        float64 `json:"target_sync_sec,omitempty"`
	InBarOffset          int     `json:"in_bar_offset,omitempty"`
	AllowJingle          *bool   `json:"allow_jingle,omitempty"`
	AllowMidtrackFlanger *bool   `json:"allow_midtrack_flanger,omitempty"`
	DJRationale          string  `json:"dj_rationale"`
}

// DirectorDecisionFunc allows Pixel's fast LLM co-processor to refine or author DJ decisions
// on top of the musicological expert baseline.
type DirectorDecisionFunc func(ctx context.Context, req DirectorDecideRequest, baseline DirectorDecision) (DirectorDecision, error)

// DirectorCommandRequest steers an active OpenAudio DJ session in real time.
type DirectorCommandRequest struct {
	SessionID           string   `json:"session_id,omitempty"`
	EnergyDirection     *string  `json:"energy_direction,omitempty"`
	PreferredTransition *string  `json:"preferred_transition,omitempty"`
	PreferredEffect     *string  `json:"preferred_effect,omitempty"`
	PreferredPace       *string  `json:"preferred_pace,omitempty"`
	MoodHint            *string  `json:"mood_hint,omitempty"`
	OneShot             *bool    `json:"one_shot,omitempty"`
	ShortMix            *bool    `json:"short_mix,omitempty"`
	Concierto           *bool    `json:"concierto,omitempty"`
	ImposeTrack         string   `json:"impose_track,omitempty"`
	MixInSec            *float64 `json:"mix_in_sec,omitempty"`
	MixOutSec           *float64 `json:"mix_out_sec,omitempty"`
	RerenderNext        bool     `json:"rerender_next,omitempty"`
}

// SetDirectorAdvisor attaches Pixel's LLM decision advisor to the DJ Studio handler.
func (h *Handler) SetDirectorAdvisor(fn DirectorDecisionFunc) {
	h.directorAdvisor = fn
}

var allowedDirectorTransitions = map[string]bool{
	"drop_in":        true,
	"crossfade":      true,
	"stem_echo_out":  true,
	"loop_tease":     true,
	"creative_layer": true,
	"echo_drop_in":   true,
	"vinyl_brake":    true,
}

var allowedDirectorEffects = map[string]bool{
	"none":         true,
	"jet_flanger":  true,
	"echo_out":     true,
	"filter_sweep": true,
	"vinyl_brake":  true,
}

var allowedDirectorPaces = map[string]bool{
	"short":  true,
	"quick":  true,
	"medium": true,
	"long":   true,
}

func parseCamelotCode(code string) (int, byte, bool) {
	s := strings.ToUpper(strings.TrimSpace(code))
	if len(s) < 2 || len(s) > 3 {
		return 0, 0, false
	}
	letter := s[len(s)-1]
	if letter != 'A' && letter != 'B' {
		return 0, 0, false
	}
	num, err := strconv.Atoi(s[:len(s)-1])
	if err != nil || num < 1 || num > 12 {
		return 0, 0, false
	}
	return num, letter, true
}

// camelotEnergyBoost reports whether moving from camA -> camB creates a classic DJ harmonic lift
// (+1 fifth, +2 whole-tone energy boost, or minor->major A->B lift).
func camelotEnergyBoost(camA, camB string) bool {
	nA, lA, okA := parseCamelotCode(camA)
	nB, lB, okB := parseCamelotCode(camB)
	if !okA || !okB {
		return false
	}
	step := (nB - nA + 12) % 12
	if lA == lB && (step == 1 || step == 2) {
		return true
	}
	if nA == nB && lA == 'A' && lB == 'B' {
		return true
	}
	return false
}

func normalizeSimpleTokens(s string) []string {
	low := strings.ToLower(strings.TrimSpace(s))
	replacer := strings.NewReplacer(
		"é", "e", "è", "e", "ê", "e", "ë", "e",
		"à", "a", "â", "a", "î", "i", "ï", "i",
		"ô", "o", "ù", "u", "û", "u", "ç", "c",
		"-", " ", "_", " ", "(", " ", ")", " ", "[", " ", "]", " ", ".", " ", ",", " ", "'", " ",
	)
	low = replacer.Replace(low)
	var out []string
	for _, w := range strings.Fields(low) {
		if len(w) >= 3 && w != "mix" && w != "remix" && w != "extended" && w != "version" && w != "the" && w != "and" {
			out = append(out, w)
		}
	}
	return out
}

// EvaluateHeuristicDirector acts as a deterministic Musicological DJ Expert Critic (<1ms).
// It reads OpenAudio's acoustic/spectral telemetry, harmonic progression, vocal clash risk,
// set history, and user directives to produce human-grade track & transition choices.
func EvaluateHeuristicDirector(req DirectorDecideRequest) DirectorDecision {
	dir := normalizeDirectorDirective(req.Directive)
	switch strings.ToLower(strings.TrimSpace(req.Stage)) {
	case "pick_track":
		return evaluateTrackPickHeuristic(req, dir)
	default:
		return evaluateTransitionHeuristic(req, dir)
	}
}

func normalizeDirectorDirective(d DirectorDirective) DirectorDirective {
	d.EnergyDirection = strings.ToLower(strings.TrimSpace(d.EnergyDirection))
	switch d.EnergyDirection {
	case "up", "peak", "chill":
	default:
		d.EnergyDirection = "auto"
	}
	d.PreferredTransition = strings.ToLower(strings.TrimSpace(d.PreferredTransition))
	if !allowedDirectorTransitions[d.PreferredTransition] {
		d.PreferredTransition = "auto"
	}
	d.PreferredEffect = strings.ToLower(strings.TrimSpace(d.PreferredEffect))
	if !allowedDirectorEffects[d.PreferredEffect] {
		d.PreferredEffect = "auto"
	}
	d.PreferredPace = strings.ToLower(strings.TrimSpace(d.PreferredPace))
	if !allowedDirectorPaces[d.PreferredPace] {
		d.PreferredPace = "auto"
	}
	d.MoodHint = strings.TrimSpace(d.MoodHint)
	return d
}

func evaluateTrackPickHeuristic(req DirectorDecideRequest, dir DirectorDirective) DirectorDecision {
	if len(req.Candidates) == 0 {
		return DirectorDecision{
			Source:      "pixel_expert",
			DJRationale: "Aucun candidat alternatif à arbitrer.",
		}
	}

	recentArtists := make(map[string]int)
	recentTitleWords := make(map[string]bool)
	var recentEnergies []float64
	for idx, rt := range req.RecentTracks {
		if a := strings.ToLower(strings.TrimSpace(rt.Artist)); a != "" {
			recentArtists[a] = idx + 1
		}
		for _, tok := range normalizeSimpleTokens(rt.Title) {
			recentTitleWords[tok] = true
		}
		if rt.Energy > 0 {
			recentEnergies = append(recentEnergies, rt.Energy)
		}
	}
	if a := strings.ToLower(strings.TrimSpace(req.CurrTrack.Artist)); a != "" {
		recentArtists[a] = len(req.RecentTracks) + 2
	}
	for _, tok := range normalizeSimpleTokens(req.CurrTrack.Title) {
		recentTitleWords[tok] = true
	}

	moodTokens := normalizeSimpleTokens(dir.MoodHint)
	currEnergy := req.CurrTrack.Energy
	if currEnergy <= 0 {
		currEnergy = 0.6
	}

	// Natural human DJ wave when in "auto": if the last 2+ tracks were intense (>0.78),
	// allow a tasteful groove breather (0.58-0.72); otherwise build gently (+0.05).
	wantBreather := false
	if dir.EnergyDirection == "auto" && len(recentEnergies) >= 2 {
		n := len(recentEnergies)
		if recentEnergies[n-1] >= 0.78 && recentEnergies[n-2] >= 0.78 && currEnergy >= 0.78 {
			wantBreather = true
		}
	}

	bestIdx := 0
	bestScore := -1e9
	bestNote := ""

	for i, cand := range req.Candidates {
		score := cand.OpenAudioScore
		var reasons []string

		// 1. Artist & title variety
		cArtist := strings.ToLower(strings.TrimSpace(cand.Artist))
		if cArtist != "" {
			if strings.EqualFold(cArtist, req.CurrTrack.Artist) {
				score -= 32.0
			} else if pos, seen := recentArtists[cArtist]; seen {
				score -= float64(14 + pos*2)
			}
		}
		sharedWords := 0
		for _, tok := range normalizeSimpleTokens(cand.Title) {
			if recentTitleWords[tok] {
				sharedWords++
			}
		}
		if sharedWords >= 2 {
			score -= 24.0
		}

		// 2. Harmonic musicality
		if cand.CamelotScore >= 24 {
			score += 8.0
			reasons = append(reasons, fmt.Sprintf("harmonie %s→%s", req.CurrTrack.Camelot, cand.Camelot))
		} else if cand.CamelotScore >= 12 {
			score += 3.0
		}

		// 3. Energy arc & DJ direction
		eDelta := cand.Energy - currEnergy
		switch dir.EnergyDirection {
		case "up":
			score += eDelta * 34.0
			if camelotEnergyBoost(req.CurrTrack.Camelot, cand.Camelot) {
				score += 12.0
				reasons = append(reasons, "boost harmonique")
			}
			if eDelta > 0.04 {
				reasons = append(reasons, fmt.Sprintf("montée d'énergie +%d%%", int(math.Round(eDelta*100))))
			}
		case "peak":
			score += (cand.Energy - 0.65) * 38.0
			if cand.Energy >= 0.72 {
				reasons = append(reasons, "peak-time")
			}
		case "chill":
			score -= eDelta * 32.0
			if cand.Energy <= currEnergy+0.02 {
				reasons = append(reasons, "groove posé")
			}
		default:
			if wantBreather {
				dist := math.Abs(cand.Energy - 0.64)
				score += (0.25 - dist) * 26.0
				if cand.Energy < currEnergy-0.05 {
					reasons = append(reasons, "respiration groove")
				}
			} else {
				// Gentle progressive lift (+3% to +10% energy)
				targetE := math.Min(0.88, currEnergy+0.06)
				score += (0.25 - math.Abs(cand.Energy-targetE)) * 24.0
				if camelotEnergyBoost(req.CurrTrack.Camelot, cand.Camelot) {
					score += 6.0
				}
			}
		}

		// 4. Mood / era / genre hint matching
		if len(moodTokens) > 0 {
			haystack := strings.ToLower(cand.Artist + " " + cand.Title + " " + cand.Folder)
			matched := 0
			for _, mt := range moodTokens {
				if strings.Contains(haystack, mt) {
					matched++
				}
			}
			if matched > 0 {
				score += float64(matched) * 35.0
				reasons = append(reasons, fmt.Sprintf("thème '%s'", dir.MoodHint))
			}
		}

		// 5. Clean intro bonus for tighter beatmatching
		if cand.IntroTrim >= 4.0 && cand.IntroTrim <= 40.0 {
			score += 3.5
		}

		if score > bestScore {
			bestScore = score
			bestIdx = i
			if len(reasons) > 0 {
				bestNote = strings.Join(reasons, ", ")
			} else {
				bestNote = fmt.Sprintf("compatibilité %.1f BPM · %s", cand.BPM, cand.Camelot)
			}
		}
	}

	chosen := req.Candidates[bestIdx]
	label := chosen.Title
	if chosen.Artist != "" {
		label = chosen.Artist + " - " + chosen.Title
	}
	return DirectorDecision{
		Source:          "pixel_expert",
		ChosenTrackPath: chosen.Path,
		ChosenIndex:     bestIdx,
		DJRationale:     fmt.Sprintf("Sélection Pixel : %s (%s)", label, bestNote),
	}
}

func isPerfectBeatmatchLock(t *DirectorTransitionTelemetry) bool {
	if t == nil || !t.RhythmicOK || t.TooWideForBeatmatch {
		return false
	}
	maxCV := math.Max(t.OutBeatCV, t.InBeatCV)
	if maxCV > 0.045 {
		return false
	}
	if t.KickLock < 0.38 || t.VocalClash > 0.16 {
		return false
	}
	if t.SharedCleanRunwaySec < 16.0 || t.OutTailSec < 18.0 {
		return false
	}
	if t.TempoRatio > 0 && math.Abs(t.TempoRatio-1.0) > 0.050 {
		return false
	}
	if t.CamelotScore > 0 && t.CamelotScore < 12 {
		return false
	}
	return true
}

func evaluateTransitionHeuristic(req DirectorDecideRequest, dir DirectorDirective) DirectorDecision {
	t := req.Telemetry
	if t == nil {
		return DirectorDecision{
			Source:         "pixel_expert",
			TransitionType: "crossfade",
			Effect:         "filter_sweep",
			Pace:           "medium",
			DJRationale:    "Transition Pixel fluide par défaut.",
		}
	}

	mode := t.HeuristicMode
	if mode == "" {
		mode = "drop_in"
	}
	eff := t.HeuristicEffect
	if eff == "" {
		eff = "none"
	}
	pace := t.HeuristicPace
	if pace == "" {
		pace = "medium"
	}
	syncSec := t.HeuristicSyncSec
	if syncSec <= 0 {
		syncSec = 10.0
	}
	var rationaleParts []string

	currCam := req.CurrTrack.Camelot
	nextCam := ""
	if req.NextTrack != nil {
		nextCam = req.NextTrack.Camelot
	}
	if currCam != "" && nextCam != "" {
		rationaleParts = append(rationaleParts, fmt.Sprintf("%s→%s", currCam, nextCam))
	}

	// 1. Handle wide BPM mismatch safely first (never force clashing beatgrids)
	if t.TooWideForBeatmatch {
		if req.StudioMode || req.Concierto || dir.PreferredTransition == "vinyl_brake" {
			mode = "drop_in"
			eff = "vinyl_brake"
			pace = "short"
			syncSec = math.Min(syncSec, 6.0)
			rationaleParts = append(rationaleParts, "écart BPM large → frein vinyle franc (Vinyl Brake)")
		} else {
			mode = "echo_drop_in"
			eff = "echo_out"
			pace = "short"
			rationaleParts = append(rationaleParts, "écart BPM large → Echo Drop-In au temps fort")
		}
	} else {
		// 2. Apply explicit user/Pixel live transition directive if acoustically viable
		explicitApplied := false
		if dir.PreferredTransition != "auto" {
			switch dir.PreferredTransition {
			case "vinyl_brake":
				mode = "drop_in"
				eff = "vinyl_brake"
				explicitApplied = true
				rationaleParts = append(rationaleParts, "commande DJ Vinyl Brake")
			case "stem_echo_out":
				if t.RhythmicOK && t.OutTailSec >= 8.0 {
					mode = "stem_echo_out"
					eff = "echo_out"
					explicitApplied = true
					rationaleParts = append(rationaleParts, "commande DJ Stem Echo vocal")
				}
			case "creative_layer":
				if t.RhythmicOK && t.OutTailSec >= 12.0 && t.VocalClash <= 0.42 {
					mode = "creative_layer"
					explicitApplied = true
					rationaleParts = append(rationaleParts, "commande DJ superposition harmonique")
				}
			case "loop_tease":
				if t.RhythmicOK && t.OutTailSec >= 9.0 {
					mode = "loop_tease"
					explicitApplied = true
					rationaleParts = append(rationaleParts, "commande DJ Loop Tease")
				}
			case "echo_drop_in", "crossfade", "drop_in":
				mode = dir.PreferredTransition
				explicitApplied = true
				rationaleParts = append(rationaleParts, fmt.Sprintf("commande DJ %s", mode))
			}
		}

		// 3. Human Pro DJ acoustic choreography when in automatic mode
		if !explicitApplied {
			perfectLock := isPerfectBeatmatchLock(t)
			maxCV := math.Max(t.OutBeatCV, t.InBeatCV)
			switch {
			case !t.RhythmicOK:
				if t.OutTailSec >= 4.5 && strings.HasPrefix(t.RhythmicReason, "out_") {
					mode = "echo_drop_in"
					eff = "echo_out"
					pace = "short"
					rationaleParts = append(rationaleParts, "sortie peu percussive → Echo Drop-In propre")
				} else {
					mode = "crossfade"
					eff = "filter_sweep"
					rationaleParts = append(rationaleParts, "fondu filtré progressif")
				}

			case t.StemEchoOK && (t.OutVocalRatio >= 0.44 || t.VocalClash >= 0.30) && req.LastMode != "stem_echo_out":
				mode = "stem_echo_out"
				eff = "echo_out"
				pace = "medium"
				rationaleParts = append(rationaleParts, fmt.Sprintf("voix active en sortie (%.0f%%) → Stem Echo Out anti-clash", t.OutVocalRatio*100))

			case !req.ShortMix && perfectLock && dir.EnergyDirection != "peak" && req.LastMode != "creative_layer" && (t.CamelotScore >= 18 || t.SharedCleanRunwaySec >= 22.0):
				mode = "creative_layer"
				eff = "none"
				pace = "long"
				syncSec = math.Min(34.0, math.Max(22.0, t.SharedCleanRunwaySec*0.92))
				rationaleParts = append(rationaleParts, fmt.Sprintf("calage parfait (cv=%.2f, kick=%.0f%%) → 2 pistes pleinement mixées %.0fs", maxCV, t.KickLock*100, syncSec))

			case !req.ShortMix && dir.EnergyDirection != "peak" && t.SharedCleanRunwaySec >= 17.5 && t.CamelotScore >= 22 && t.VocalClash <= 0.22 && maxCV <= 0.060 && req.LastMode != "creative_layer":
				mode = "creative_layer"
				eff = "filter_sweep"
				pace = "long"
				syncSec = math.Min(22.0, math.Max(15.0, t.SharedCleanRunwaySec*0.85))
				rationaleParts = append(rationaleParts, fmt.Sprintf("tunnel instrumental %.0fs + clé compatible → superposition", t.SharedCleanRunwaySec))

			case t.IntroLoopOK && t.OutRhythmRunwaySec >= 11.5 && (dir.EnergyDirection == "up" || dir.EnergyDirection == "peak" || t.EnergyDelta >= 0.07) && req.LastMode != "loop_tease":
				mode = "loop_tease"
				eff = "filter_sweep"
				pace = "medium"
				rationaleParts = append(rationaleParts, "intro percussive franche → Loop Tease avant le drop")

			case t.OutRhythmRunwaySec >= 11.5 && t.OutCleanRunwaySec >= 11.0 && t.InCleanRunwaySec >= 10.0 && t.CamelotScore >= 12 && t.VocalClash <= 0.20 && (perfectLock || dir.EnergyDirection == "chill" || req.LastMode == "drop_in" || req.LastMode == "creative_layer"):
				mode = "crossfade"
				if eff == "none" && !perfectLock {
					eff = "filter_sweep"
				}
				if !req.ShortMix && perfectLock {
					pace = "long"
					syncSec = math.Min(28.0, math.Max(18.0, t.SharedCleanRunwaySec*0.86))
					rationaleParts = append(rationaleParts, fmt.Sprintf("calage parfait (cv=%.2f, kick=%.0f%%) → bass-swap prolongé %.0fs à 2 pistes", maxCV, t.KickLock*100, syncSec))
				} else {
					if !req.ShortMix && t.SharedCleanRunwaySec >= 15.0 && maxCV <= 0.065 {
						pace = "long"
						syncSec = math.Min(16.5, math.Max(12.0, syncSec))
					}
					rationaleParts = append(rationaleParts, fmt.Sprintf("bass-swap 230 Hz sans voix (kick %.0f%%)", t.KickLock*100))
				}

			default:
				mode = "drop_in"
				if !req.ShortMix && perfectLock && dir.EnergyDirection != "peak" {
					pace = "long"
					syncSec = math.Min(24.0, math.Max(16.0, t.SharedCleanRunwaySec*0.80))
					if eff == "vinyl_brake" && dir.PreferredEffect != "vinyl_brake" {
						eff = "none"
					}
					rationaleParts = append(rationaleParts, fmt.Sprintf("calage parfait (cv=%.2f, kick=%.0f%%) → Drop-In long %.0fs à 2 pistes", maxCV, t.KickLock*100, syncSec))
				} else if dir.EnergyDirection == "peak" || dir.EnergyDirection == "up" || t.EnergyDelta >= 0.08 {
					eff = "jet_flanger"
					if req.ShortMix {
						pace = "short"
					}
					rationaleParts = append(rationaleParts, fmt.Sprintf("Drop-In beat-locké dynamique (kick %.0f%%)", t.KickLock*100))
				} else {
					if eff == "vinyl_brake" && dir.PreferredEffect != "vinyl_brake" {
						eff = "filter_sweep"
					}
					rationaleParts = append(rationaleParts, fmt.Sprintf("Drop-In calé à la mesure (kick %.0f%%)", t.KickLock*100))
				}
			}
		}
	}

	// Explicit effect & pace overrides
	if dir.PreferredEffect != "auto" && !t.TooWideForBeatmatch {
		eff = dir.PreferredEffect
	}
	if dir.PreferredPace != "auto" && !t.TooWideForBeatmatch {
		pace = dir.PreferredPace
		switch pace {
		case "short":
			syncSec = math.Min(syncSec, 6.5)
		case "medium":
			syncSec = math.Max(8.0, math.Min(syncSec, 12.0))
		case "long":
			if t.OutTailSec >= 15.0 {
				syncSec = math.Max(13.5, math.Min(t.OutTailSec-1.0, 19.0))
			}
		}
	}

	// Protect early vocals on Track B from radio jingles or mid-track flangers
	allowJingle := true
	if t.InCleanRunwaySec > 0 && t.InCleanRunwaySec < 5.5 {
		allowJingle = false
	}
	allowFlanger := dir.EnergyDirection != "chill"

	return DirectorDecision{
		Source:               "pixel_expert",
		TransitionType:       mode,
		Effect:               eff,
		Pace:                 pace,
		TargetSyncSec:        math.Round(syncSec*100) / 100,
		InBarOffset:          0,
		AllowJingle:          &allowJingle,
		AllowMidtrackFlanger: &allowFlanger,
		DJRationale:          "Pixel DJ : " + strings.Join(rationaleParts, " · "),
	}
}

// SanitizeDirectorDecision validates an LLM-proposed decision against OpenAudio's physical
// and rhythmic constraints so no hallucinated path or unsafe beatgrid overlap can ever occur.
func SanitizeDirectorDecision(req DirectorDecideRequest, dec DirectorDecision, baseline DirectorDecision) DirectorDecision {
	out := baseline
	if strings.TrimSpace(dec.Source) != "" {
		out.Source = dec.Source
	}

	if strings.EqualFold(req.Stage, "pick_track") {
		wantPath := strings.TrimSpace(dec.ChosenTrackPath)
		if wantPath != "" {
			for i, c := range req.Candidates {
				if c.Path == wantPath || filepath.Base(c.Path) == filepath.Base(wantPath) {
					out.ChosenTrackPath = c.Path
					out.ChosenIndex = i
					break
				}
			}
		} else if dec.ChosenIndex >= 0 && dec.ChosenIndex < len(req.Candidates) {
			out.ChosenTrackPath = req.Candidates[dec.ChosenIndex].Path
			out.ChosenIndex = dec.ChosenIndex
		}
		if r := strings.TrimSpace(dec.DJRationale); r != "" {
			out.DJRationale = truncateRunes(r, 180)
		}
		return out
	}

	t := req.Telemetry
	reqMode := strings.ToLower(strings.TrimSpace(dec.TransitionType))
	if reqMode == "vinyl_brake" {
		reqMode = "drop_in"
		dec.Effect = "vinyl_brake"
	}
	if allowedDirectorTransitions[reqMode] {
		if t != nil && t.TooWideForBeatmatch {
			// Only echo_drop_in or vinyl_brake drop_in are safe when BPM gap exceeds stretch range
			if reqMode == "echo_drop_in" || (reqMode == "drop_in" && strings.EqualFold(dec.Effect, "vinyl_brake")) {
				out.TransitionType = reqMode
			}
		} else if t != nil && !t.RhythmicOK {
			if reqMode == "echo_drop_in" || reqMode == "crossfade" {
				out.TransitionType = reqMode
			}
		} else if t != nil {
			switch reqMode {
			case "creative_layer":
				if t.OutTailSec >= 12.0 && t.VocalClash <= 0.40 {
					out.TransitionType = reqMode
				}
			case "loop_tease":
				if t.OutTailSec >= 9.0 && (t.IntroLoopOK || t.OutRhythmRunwaySec >= 10.0) {
					out.TransitionType = reqMode
				}
			case "stem_echo_out":
				if t.OutTailSec >= 8.0 {
					out.TransitionType = reqMode
				}
			default:
				out.TransitionType = reqMode
			}
		} else {
			out.TransitionType = reqMode
		}
	}

	reqEff := strings.ToLower(strings.TrimSpace(dec.Effect))
	if allowedDirectorEffects[reqEff] {
		if t == nil || !t.TooWideForBeatmatch || reqEff == "vinyl_brake" || reqEff == "echo_out" {
			out.Effect = reqEff
		}
	}

	reqPace := strings.ToLower(strings.TrimSpace(dec.Pace))
	if allowedDirectorPaces[reqPace] {
		out.Pace = reqPace
	}

	if dec.TargetSyncSec >= 4.0 {
		maxSync := 20.0
		if isPerfectBeatmatchLock(t) && !req.ShortMix {
			maxSync = 34.0
		} else if t != nil && math.Max(t.OutBeatCV, t.InBeatCV) > 0.065 {
			maxSync = 8.0
		}
		if t != nil && t.OutTailSec > 5.0 {
			maxSync = math.Min(maxSync, math.Max(4.5, t.OutTailSec-0.8))
		}
		out.TargetSyncSec = math.Round(math.Min(maxSync, dec.TargetSyncSec)*100) / 100
	}

	if dec.InBarOffset >= -2 && dec.InBarOffset <= 2 {
		out.InBarOffset = dec.InBarOffset
	}
	if dec.AllowJingle != nil {
		out.AllowJingle = dec.AllowJingle
	}
	if dec.AllowMidtrackFlanger != nil {
		out.AllowMidtrackFlanger = dec.AllowMidtrackFlanger
	}
	if r := strings.TrimSpace(dec.DJRationale); r != "" {
		out.DJRationale = truncateRunes(r, 180)
	}
	return out
}

func truncateRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(r[:maxRunes-1])) + "…"
}

// DiscoverActiveOpenAudioSessionDir locates the active OpenAudio session directory, checking
// DJ Studio's activeAutoDir first, then scanning /tmp/pixel_openaudio_mix for the newest live session.
func (h *Handler) DiscoverActiveOpenAudioSessionDir(sessionID string) (string, error) {
	if strings.TrimSpace(sessionID) != "" {
		return h.resolveAutoSessionDir(sessionID)
	}
	h.autoMu.Lock()
	activeDir := h.activeAutoDir
	h.autoMu.Unlock()
	if activeDir != "" {
		if _, err := os.Stat(filepath.Join(activeDir, "plan.json")); err == nil {
			if _, errStop := os.Stat(filepath.Join(activeDir, "stop.txt")); errStop != nil {
				return activeDir, nil
			}
		}
	}

	base := h.autoBaseDir
	if base == "" {
		base = "/tmp/pixel_openaudio_mix"
	}
	return FindLatestLiveOpenAudioSession(base)
}

// FindLatestLiveOpenAudioSession finds the most recently active OpenAudio session directory under baseDir.
func FindLatestLiveOpenAudioSession(baseDir string) (string, error) {
	if strings.TrimSpace(baseDir) == "" {
		baseDir = "/tmp/pixel_openaudio_mix"
	}
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return "", fmt.Errorf("aucune session OpenAudio active")
	}
	type sessCand struct {
		dir   string
		mtime time.Time
		alive bool
	}
	var cands []sessCand
	for _, e := range entries {
		if !e.IsDir() || !reValidSessionID.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(baseDir, e.Name())
		stPlan, errP := os.Stat(filepath.Join(dir, "plan.json"))
		if errP != nil {
			continue
		}
		if _, errStop := os.Stat(filepath.Join(dir, "stop.txt")); errStop == nil {
			continue
		}
		_, errDone := os.Stat(filepath.Join(dir, "done.txt"))
		mtime := stPlan.ModTime()
		if stQ, errQ := os.Stat(filepath.Join(dir, "queue.json")); errQ == nil && stQ.ModTime().After(mtime) {
			mtime = stQ.ModTime()
		}
		cands = append(cands, sessCand{
			dir:   dir,
			mtime: mtime,
			alive: errDone != nil,
		})
	}
	if len(cands) == 0 {
		return "", fmt.Errorf("aucune session OpenAudio active")
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].alive != cands[j].alive {
			return cands[i].alive
		}
		return cands[i].mtime.After(cands[j].mtime)
	})
	return cands[0].dir, nil
}

func readDirectorDirectiveFile(sessionDir string) DirectorDirective {
	var d DirectorDirective
	if b, err := os.ReadFile(filepath.Join(sessionDir, "director_directive.json")); err == nil {
		_ = json.Unmarshal(b, &d)
	}
	return normalizeDirectorDirective(d)
}

func (h *Handler) handleDirectorDecide(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req DirectorDecideRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}

	var sessionDir string
	if strings.TrimSpace(req.SessionID) != "" {
		if d, err := h.resolveAutoSessionDir(req.SessionID); err == nil {
			sessionDir = d
			// Merge persisted session directive if worker sent empty defaults
			diskDir := readDirectorDirectiveFile(sessionDir)
			if req.Directive.EnergyDirection == "" || req.Directive.EnergyDirection == "auto" {
				req.Directive.EnergyDirection = diskDir.EnergyDirection
			}
			if req.Directive.PreferredTransition == "" || req.Directive.PreferredTransition == "auto" {
				req.Directive.PreferredTransition = diskDir.PreferredTransition
			}
			if req.Directive.PreferredEffect == "" || req.Directive.PreferredEffect == "auto" {
				req.Directive.PreferredEffect = diskDir.PreferredEffect
			}
			if req.Directive.PreferredPace == "" || req.Directive.PreferredPace == "auto" {
				req.Directive.PreferredPace = diskDir.PreferredPace
			}
			if req.Directive.MoodHint == "" {
				req.Directive.MoodHint = diskDir.MoodHint
			}
			req.Directive.OneShot = req.Directive.OneShot || diskDir.OneShot
		}
	}

	baseline := EvaluateHeuristicDirector(req)
	decision := baseline

	if h.directorAdvisor != nil {
		advCtx, cancel := context.WithTimeout(r.Context(), 6500*time.Millisecond)
		llmDec, err := h.directorAdvisor(advCtx, req, baseline)
		cancel()
		if err == nil {
			if llmDec.Source == "" {
				llmDec.Source = "pixel_llm"
			}
			decision = SanitizeDirectorDecision(req, llmDec, baseline)
		}
	}

	if sessionDir != "" {
		if req.Directive.OneShot && strings.EqualFold(req.Stage, "transition") {
			cleared := readDirectorDirectiveFile(sessionDir)
			cleared.PreferredTransition = "auto"
			cleared.PreferredEffect = "auto"
			cleared.PreferredPace = "auto"
			cleared.OneShot = false
			cleared.UpdatedAt = time.Now().Format(time.RFC3339)
			_ = writeJSONAtomicFile(filepath.Join(sessionDir, "director_directive.json"), cleared)
		}
		record := map[string]any{
			"updated_at":       time.Now().Format(time.RFC3339),
			"stage":            req.Stage,
			"transition_index": req.TransitionIndex,
			"current_bpm":      req.CurrentBPM,
			"curr_track":       req.CurrTrack,
			"next_track":       req.NextTrack,
			"telemetry":        req.Telemetry,
			"directive":        req.Directive,
			"decision":         decision,
		}
		_ = writeJSONAtomicFile(filepath.Join(sessionDir, "director_telemetry.json"), record)
	}

	writeJSON(w, http.StatusOK, decision)
}

func (h *Handler) handleDirectorTelemetry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	sessionDir, err := h.DiscoverActiveOpenAudioSessionDir(r.URL.Query().Get("session"))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"active": false,
			"error":  err.Error(),
		})
		return
	}

	curPos := 0
	if cb, errC := os.ReadFile(filepath.Join(sessionDir, "consumed_pos.txt")); errC == nil {
		if p, errP := strconv.Atoi(strings.TrimSpace(string(cb))); errP == nil && p >= 0 {
			curPos = p
		}
	}

	var latestTelemetry map[string]any
	if tb, errT := os.ReadFile(filepath.Join(sessionDir, "director_telemetry.json")); errT == nil {
		_ = json.Unmarshal(tb, &latestTelemetry)
	}

	var curMeta AutoChunkMeta
	if mb, errM := os.ReadFile(filepath.Join(sessionDir, fmt.Sprintf("part_%03d.meta.json", curPos))); errM == nil {
		_ = json.Unmarshal(mb, &curMeta)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"active":       true,
		"session_id":   filepath.Base(sessionDir),
		"current_pos":  curPos,
		"current_meta": curMeta,
		"directive":    readDirectorDirectiveFile(sessionDir),
		"queue":        readAutoQueueSnapshot(sessionDir),
		"telemetry":    latestTelemetry,
	})
}

func (h *Handler) handleDirectorCommand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var cmd DirectorCommandRequest
	if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON invalide"})
		return
	}
	sessionDir, err := h.DiscoverActiveOpenAudioSessionDir(cmd.SessionID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}

	curPos := 0
	if cb, errC := os.ReadFile(filepath.Join(sessionDir, "consumed_pos.txt")); errC == nil {
		if p, errP := strconv.Atoi(strings.TrimSpace(string(cb))); errP == nil && p >= 0 {
			curPos = p
		}
	}

	dir := readDirectorDirectiveFile(sessionDir)
	if cmd.EnergyDirection != nil {
		dir.EnergyDirection = *cmd.EnergyDirection
	}
	if cmd.PreferredTransition != nil {
		dir.PreferredTransition = *cmd.PreferredTransition
	}
	if cmd.PreferredEffect != nil {
		dir.PreferredEffect = *cmd.PreferredEffect
	}
	if cmd.PreferredPace != nil {
		dir.PreferredPace = *cmd.PreferredPace
	}
	if cmd.MoodHint != nil {
		dir.MoodHint = *cmd.MoodHint
	}
	if cmd.OneShot != nil {
		dir.OneShot = *cmd.OneShot
	}
	dir = normalizeDirectorDirective(dir)
	dir.UpdatedAt = time.Now().Format(time.RFC3339)
	_ = writeJSONAtomicFile(filepath.Join(sessionDir, "director_directive.json"), dir)

	if cmd.Concierto != nil {
		v := "0"
		if *cmd.Concierto {
			v = "1"
		}
		_ = os.WriteFile(filepath.Join(sessionDir, "discoteque.txt"), []byte(v), 0644)
	}
	if cmd.ShortMix != nil {
		v := "0"
		if *cmd.ShortMix {
			v = "1"
		}
		_ = os.WriteFile(filepath.Join(sessionDir, "short_mix.txt"), []byte(v), 0644)
	}

	targetIdx := curPos + 1
	var imposedTrack string
	if strings.TrimSpace(cmd.ImposeTrack) != "" {
		resolvedPath, errMatch := h.resolveTrackQueryForDirector(cmd.ImposeTrack)
		if errMatch != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": errMatch.Error()})
			return
		}
		imposedTrack = resolvedPath
		ovPayload := map[string]any{
			"req_id":          fmt.Sprintf("dir_ov_%d", time.Now().UnixNano()),
			"target_idx":      targetIdx,
			"track_path":      resolvedPath,
			"transition_type": dir.PreferredTransition,
		}
		if cmd.MixInSec != nil && *cmd.MixInSec >= 0 {
			ovPayload["mix_in_sec"] = *cmd.MixInSec
		}
		if cmd.MixOutSec != nil && *cmd.MixOutSec > 0 {
			ovPayload["mix_out_sec"] = *cmd.MixOutSec
		}
		_ = writeJSONAtomicFile(filepath.Join(sessionDir, "override_next.json"), ovPayload)
		h.ensureWorkerAlive(sessionDir, targetIdx)
	} else if cmd.RerenderNext || cmd.ShortMix != nil || cmd.PreferredTransition != nil || cmd.PreferredEffect != nil || cmd.EnergyDirection != nil || cmd.MoodHint != nil {
		mrPayload := map[string]any{
			"target_idx": targetIdx,
		}
		if cmd.ShortMix != nil {
			mrPayload["short_mix"] = *cmd.ShortMix
		}
		_ = writeJSONAtomicFile(filepath.Join(sessionDir, "mode_rerender.json"), mrPayload)
		h.ensureWorkerAlive(sessionDir, targetIdx)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"session_id":    filepath.Base(sessionDir),
		"current_pos":   curPos,
		"target_idx":    targetIdx,
		"imposed_track": imposedTrack,
		"directive":     dir,
		"queue":         readAutoQueueSnapshot(sessionDir),
	})
}

func (h *Handler) resolveTrackQueryForDirector(query string) (string, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return "", fmt.Errorf("piste vide")
	}
	if valid, err := h.lib.ValidateMusicPath(q); err == nil {
		return valid, nil
	}
	tracks, err := h.lib.ListTracks("", "")
	if err != nil || len(tracks) == 0 {
		return "", fmt.Errorf("impossible de parcourir la bibliothèque musicale")
	}
	qLow := strings.ToLower(q)
	qTokens := normalizeSimpleTokens(q)
	bestPath := ""
	bestScore := 0
	for _, tr := range tracks {
		hay := strings.ToLower(tr.Artist + " " + tr.Title + " " + filepath.Base(tr.Path))
		score := 0
		if strings.Contains(hay, qLow) {
			score += 100
		}
		for _, tok := range qTokens {
			if strings.Contains(hay, tok) {
				score += 25
			}
		}
		if score > bestScore {
			bestScore = score
			bestPath = tr.Path
		}
	}
	if bestScore < 25 || bestPath == "" {
		return "", fmt.Errorf("titre '%s' introuvable dans la bibliothèque", q)
	}
	return bestPath, nil
}

func loopDirectorURLFromRequest(r *http.Request) string {
	if r == nil || r.Host == "" {
		return "http://127.0.0.1:8080/api/dj/director/decide"
	}
	port := "8080"
	if idx := strings.LastIndex(r.Host, ":"); idx >= 0 && idx+1 < len(r.Host) {
		port = r.Host[idx+1:]
	}
	return fmt.Sprintf("http://127.0.0.1:%s/api/dj/director/decide", port)
}

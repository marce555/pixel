package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/marce555/pixel/internal/djstudio"
	"github.com/marce555/pixel/internal/llm"
)

// DecideOpenAudioTransition uses Pixel's fast LLM co-processor to act as an artistic human DJ
// analyzing OpenAudio's spectral/musical telemetry. Any LLM response is subsequently validated
// and clamped by djstudio.SanitizeDirectorDecision so acoustic safety is 100% preserved.
func (a *SuperiorAgent) DecideOpenAudioTransition(
	ctx context.Context,
	req djstudio.DirectorDecideRequest,
	baseline djstudio.DirectorDecision,
) (djstudio.DirectorDecision, error) {
	if a == nil {
		return baseline, fmt.Errorf("superior agent nil")
	}
	provider := a.getFastProvider()
	if provider == nil {
		return baseline, fmt.Errorf("fast llm provider unavailable")
	}

	sysPrompt := "Tu es Pixel DJ, un DJ résident humain expert en harmonie Camelot, gestion d'énergie et mixage club/radio. " +
		"Tu pilotes le moteur DSP OpenAudio (qui gère déjà le calage sample-accurate à 44.1 kHz). " +
		"Réponds UNIQUEMENT par un objet JSON valide sur une seule ligne, sans balises Markdown ni texte autour."

	var userPrompt string
	maxTok := 180

	if strings.EqualFold(req.Stage, "pick_track") {
		if len(req.Candidates) == 0 {
			return baseline, nil
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "Piste actuelle: %s - %s (%.1f BPM, Camelot %s, énergie %.2f).\n",
			req.CurrTrack.Artist, req.CurrTrack.Title, req.CurrTrack.BPM, req.CurrTrack.Camelot, req.CurrTrack.Energy)
		if len(req.RecentTracks) > 0 {
			var rec []string
			for _, rt := range req.RecentTracks {
				if rt.Artist != "" || rt.Title != "" {
					rec = append(rec, fmt.Sprintf("%s - %s (%s, E=%.2f)", rt.Artist, rt.Title, rt.Camelot, rt.Energy))
				}
			}
			if len(rec) > 0 {
				fmt.Fprintf(&sb, "Historique récent: %s.\n", strings.Join(rec, " | "))
			}
		}
		fmt.Fprintf(&sb, "Directive DJ: energy_direction=%s, mood_hint=%q, short_mix=%v, concierto=%v.\n",
			req.Directive.EnergyDirection, req.Directive.MoodHint, req.ShortMix, req.Concierto)
		sb.WriteString("Candidats pré-filtrés par OpenAudio:\n")
		for i, c := range req.Candidates {
			fmt.Fprintf(&sb, "[%d] %s - %s | dossier=%s | %.1f BPM | Camelot %s (harm=%d) | énergie=%.2f | intro=%.1fs | score=%.1f\n",
				i, c.Artist, c.Title, c.Folder, c.BPM, c.Camelot, c.CamelotScore, c.Energy, c.IntroTrim, c.OpenAudioScore)
		}
		fmt.Fprintf(&sb, "Suggestion experte par défaut: index=%d (%s).\n", baseline.ChosenIndex, baseline.DJRationale)
		sb.WriteString(`Choisis le meilleur candidat humain (évite répétition d'artiste, respecte l'arc d'énergie et l'harmonie). JSON attendu: {"chosen_index": 0, "dj_rationale": "Explication DJ concise en français (max 140 car.)"}`)
		userPrompt = sb.String()
		maxTok = 150
	} else {
		t := req.Telemetry
		if t == nil {
			return baseline, nil
		}
		nextTitle := ""
		nextArtist := ""
		nextBPM := req.CurrentBPM
		nextCam := ""
		if req.NextTrack != nil {
			nextTitle = req.NextTrack.Title
			nextArtist = req.NextTrack.Artist
			nextBPM = req.NextTrack.BPM
			nextCam = req.NextTrack.Camelot
		}
		userPrompt = fmt.Sprintf(
			"Transition #%d: [%s - %s (%.1f BPM, %s, E=%.2f)] -> [%s - %s (%.1f BPM, %s)].\n"+
				"Télémétrie spectrale OpenAudio: out_tail=%.1fs, rhythmic_ok=%v (%s), too_wide_bpm=%v, perfect_lock=%v (cv=%.3f), "+
				"out_vocal_ratio=%.2f, stem_echo_ok=%v, shared_clean_runway=%.1fs, intro_loop_ok=%v, "+
				"kick_lock=%.2f, vocal_clash=%.2f, camelot_score=%d, energy_delta=%+.2f, last_mode=%s.\n"+
				"Règle d'or DJ: SI ET SEULEMENT SI perfect_lock=true (et short_mix=false), prolonge le mix à 2 pistes pleines (20-34s en creative_layer/crossfade/drop_in) pour laisser savourer les deux grooves ensemble ; sinon reste court/précis (<=12s).\n"+
				"Directive DJ: energy=%s, pref_transition=%s, pref_effect=%s, pref_pace=%s, short_mix=%v.\n"+
				"Recommandation de base: transition_type=%s, effect=%s, pace=%s, target_sync_sec=%.1f.\n"+
				"Modes autorisés: drop_in, crossfade, stem_echo_out, loop_tease, creative_layer, echo_drop_in, vinyl_brake.\n"+
				"Effets autorisés: none, jet_flanger, echo_out, filter_sweep, vinyl_brake. Pace: short, medium, long.\n"+
				`JSON attendu: {"transition_type":"%s","effect":"%s","pace":"%s","target_sync_sec":%.1f,"in_bar_offset":0,"allow_jingle":%v,"dj_rationale":"Note DJ concise en français"}`,
			req.TransitionIndex,
			req.CurrTrack.Artist, req.CurrTrack.Title, req.CurrentBPM, req.CurrTrack.Camelot, req.CurrTrack.Energy,
			nextArtist, nextTitle, nextBPM, nextCam,
			t.OutTailSec, t.RhythmicOK, t.RhythmicReason, t.TooWideForBeatmatch, t.PerfectLock, math.Max(t.OutBeatCV, t.InBeatCV),
			t.OutVocalRatio, t.StemEchoOK, t.SharedCleanRunwaySec, t.IntroLoopOK,
			t.KickLock, t.VocalClash, t.CamelotScore, t.EnergyDelta, req.LastMode,
			req.Directive.EnergyDirection, req.Directive.PreferredTransition, req.Directive.PreferredEffect, req.Directive.PreferredPace, req.ShortMix,
			baseline.TransitionType, baseline.Effect, baseline.Pace, baseline.TargetSyncSec,
			baseline.TransitionType, baseline.Effect, baseline.Pace, baseline.TargetSyncSec,
			baseline.AllowJingle == nil || *baseline.AllowJingle,
		)
	}

	raw, err := llm.GenerateWithTokens(llm.WithProfile(ctx, llm.ProfileRealtime), provider, []llm.Message{
		{Role: llm.RoleSystem, Content: sysPrompt},
		{Role: llm.RoleUser, Content: userPrompt},
	}, maxTok)
	if err != nil {
		return baseline, err
	}

	cleaned := extractFirstJSONObject(raw)
	if cleaned == "" {
		return baseline, fmt.Errorf("réponse LLM DJ sans JSON valide")
	}

	var parsed struct {
		ChosenIndex          *int     `json:"chosen_index"`
		ChosenTrackPath      string   `json:"chosen_track_path"`
		TransitionType       string   `json:"transition_type"`
		Effect               string   `json:"effect"`
		Pace                 string   `json:"pace"`
		TargetSyncSec        float64  `json:"target_sync_sec"`
		InBarOffset          int      `json:"in_bar_offset"`
		AllowJingle          *bool    `json:"allow_jingle"`
		AllowMidtrackFlanger *bool    `json:"allow_midtrack_flanger"`
		DJRationale          string   `json:"dj_rationale"`
	}
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		return baseline, err
	}

	dec := baseline
	dec.Source = "pixel_llm"
	if parsed.ChosenTrackPath != "" {
		dec.ChosenTrackPath = parsed.ChosenTrackPath
	}
	if parsed.ChosenIndex != nil && *parsed.ChosenIndex >= 0 && *parsed.ChosenIndex < len(req.Candidates) {
		dec.ChosenIndex = *parsed.ChosenIndex
		dec.ChosenTrackPath = req.Candidates[*parsed.ChosenIndex].Path
	}
	if parsed.TransitionType != "" {
		dec.TransitionType = parsed.TransitionType
	}
	if parsed.Effect != "" {
		dec.Effect = parsed.Effect
	}
	if parsed.Pace != "" {
		dec.Pace = parsed.Pace
	}
	if parsed.TargetSyncSec > 0 {
		dec.TargetSyncSec = parsed.TargetSyncSec
	}
	dec.InBarOffset = parsed.InBarOffset
	if parsed.AllowJingle != nil {
		dec.AllowJingle = parsed.AllowJingle
	}
	if parsed.AllowMidtrackFlanger != nil {
		dec.AllowMidtrackFlanger = parsed.AllowMidtrackFlanger
	}
	if strings.TrimSpace(parsed.DJRationale) != "" {
		dec.DJRationale = strings.TrimSpace(parsed.DJRationale)
	}
	return dec, nil
}

var reThinkBlockStrip = regexp.MustCompile(`(?is)<think>.*?</think>`)

func extractFirstJSONObject(raw string) string {
	s := reThinkBlockStrip.ReplaceAllString(raw, "")
	s = strings.TrimSpace(s)
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return ""
	}
	return s[start : end+1]
}

var reImposeTrackInMix = regexp.MustCompile(`(?i)\b(?:programme|mets?|passe|enchaine(?:\s+le\s+mix)?\s+avec|impose)\s+(.+?)\s+(?:ensuite\s+dans\s+le\s+mix|en\s+prochaine\s+(?:piste|chanson)(?:\s+du\s+mix)?|dans\s+le\s+mix\s+ensuite)\b`)
var reImposeTrackPrefix = regexp.MustCompile(`(?i)\b(?:enchaine\s+le\s+mix\s+avec|prochaine\s+(?:piste|chanson)\s+du\s+mix\s*:?)\s+(.+)$`)

// detectOpenAudioPilotIntent recognizes live DJ questions & steering commands targeting an
// already-running OpenAudio mix session (status/telemetry inspection, energy direction,
// transition/effect choreography, short_mix/concierto toggles, or imposing the next track).
func detectOpenAudioPilotIntent(input string) bool {
	return detectOpenAudioPilotIntentWithBase(input, "")
}

func detectOpenAudioPilotIntentWithBase(input string, baseDir string) bool {
	clean := normalizeFrench(input)
	if clean == "" {
		return false
	}
	// Never intercept fresh mix launch requests or basic play/pause/stop media controls
	if detectOpenAudioMixIntent(input) {
		return false
	}
	if _, isCtrl := detectMediaControlIntent(input); isCtrl {
		return false
	}

	if _, err := djstudio.FindLatestLiveOpenAudioSession(baseDir); err != nil {
		return false
	}

	// 1. Live telemetry / queue / transition inspection questions
	statusPhrases := []string{
		"quel mix prepares tu", "quel mix tu prepares", "quelle transition prepares tu",
		"analyse le mix", "etat du mix", "statut du mix", "telemetrie du mix",
		"prochaine piste du mix", "prochaine chanson du mix", "que prepares tu dans le mix",
		"comment tu mixes", "explique ta transition", "file d attente du mix",
	}
	for _, p := range statusPhrases {
		if strings.Contains(clean, p) {
			return true
		}
	}

	// 2. Impose next track in active mix
	if reImposeTrackInMix.MatchString(clean) || reImposeTrackPrefix.MatchString(clean) {
		return true
	}

	// 3. Explicit steering of transition, FX, energy, or mix mode
	mentionsMixOrTrans := strings.Contains(clean, "mix") || strings.Contains(clean, "transition") || strings.Contains(clean, "prochaine piste")
	if !mentionsMixOrTrans {
		return false
	}

	steerKeywords := []string{
		"monte l energie", "plus d energie", "plus pechu", "peak time",
		"baisse l energie", "calme le mix", "plus calme", "ambiance chill", "plus doux",
		"stem echo", "echo vocal", "echo sur la voix", "loop tease", "creative layer",
		"superpose", "vinyl brake", "frein vinyle", "flanger", "jet flanger",
		"filter sweep", "filtre", "crossfade", "drop in", "echo drop",
		"mix court", "mixes courts", "mix normal", "mix long", "mode concierto",
	}
	for _, kw := range steerKeywords {
		if strings.Contains(clean, kw) {
			return true
		}
	}
	return false
}

// handleOpenAudioPilotDirect executes a live DJ inspection or steering command on the active OpenAudio session.
func (a *SuperiorAgent) handleOpenAudioPilotDirect(ctx context.Context, input string) string {
	return a.handleOpenAudioPilotWithBase(ctx, input, "", "")
}

func (a *SuperiorAgent) handleOpenAudioPilotWithBase(_ context.Context, input string, baseDir string, musicDir string) string {
	sessionDir, err := djstudio.FindLatestLiveOpenAudioSession(baseDir)
	if err != nil {
		return "Aucune session OpenAudio DJ active en ce moment."
	}

	clean := normalizeFrench(input)
	rawTrim := strings.TrimSpace(input)

	curPos := 0
	if cb, errC := os.ReadFile(filepath.Join(sessionDir, "consumed_pos.txt")); errC == nil {
		if p, errP := strconv.Atoi(strings.TrimSpace(string(cb))); errP == nil && p >= 0 {
			curPos = p
		}
	}

	var queueSnap djstudio.AutoQueueSnapshot
	if qb, errQ := os.ReadFile(filepath.Join(sessionDir, "queue.json")); errQ == nil {
		_ = json.Unmarshal(qb, &queueSnap)
	}

	var directive djstudio.DirectorDirective
	if db, errD := os.ReadFile(filepath.Join(sessionDir, "director_directive.json")); errD == nil {
		_ = json.Unmarshal(db, &directive)
	}

	// Check if user wants to impose a specific next track
	var imposeHint string
	if m := reImposeTrackInMix.FindStringSubmatch(rawTrim); len(m) >= 2 {
		imposeHint = strings.TrimSpace(m[1])
	} else if m := reImposeTrackPrefix.FindStringSubmatch(rawTrim); len(m) >= 2 {
		imposeHint = strings.TrimSpace(m[1])
	}
	if imposeHint != "" {
		lib := djstudio.NewLibrary(musicDir)
		tracks, errScan := lib.ListTracks("", "")
		if errScan != nil || len(tracks) == 0 {
			return "Impossible de parcourir la bibliothèque musicale pour imposer ce titre."
		}
		qLow := strings.ToLower(imposeHint)
		qWords := strings.Fields(normalizeFrench(imposeHint))
		bestScore := 0
		var bestTrack djstudio.TrackItem
		for _, tr := range tracks {
			hay := normalizeFrench(tr.Artist + " " + tr.Title + " " + filepath.Base(tr.Path))
			score := 0
			if strings.Contains(hay, normalizeFrench(qLow)) {
				score += 100
			}
			for _, w := range qWords {
				if len(w) >= 3 && strings.Contains(hay, w) {
					score += 25
				}
			}
			if score > bestScore {
				bestScore = score
				bestTrack = tr
			}
		}
		if bestScore < 25 || bestTrack.Path == "" {
			return fmt.Sprintf("Je n'ai pas trouvé « %s » dans ta bibliothèque musicale.", imposeHint)
		}
		targetIdx := curPos + 1
		transMode := DetectOpenAudioTransitionMode(input)
		ov := map[string]any{
			"req_id":          fmt.Sprintf("px_ov_%d", time.Now().UnixNano()),
			"target_idx":      targetIdx,
			"track_path":      bestTrack.Path,
			"transition_type": transMode,
		}
		_ = writeDirectorJSONAtomic(filepath.Join(sessionDir, "override_next.json"), ov)
		label := bestTrack.Title
		if bestTrack.Artist != "" {
			label = bestTrack.Artist + " - " + bestTrack.Title
		}
		return fmt.Sprintf("🎧 C'est calé ! J'impose **%s** en piste #%d dans le mix OpenAudio en cours (transition : `%s`).", label, targetIdx+1, transMode)
	}

	// Check steering mutations
	mutated := false
	var appliedNotes []string
	isOneShot := strings.Contains(clean, "prochaine") || strings.Contains(clean, "suivante")

	switch {
	case strings.Contains(clean, "peak time"):
		directive.EnergyDirection = "peak"
		mutated = true
		appliedNotes = append(appliedNotes, "énergie **Peak-Time**")
	case strings.Contains(clean, "monte l energie") || strings.Contains(clean, "plus d energie") || strings.Contains(clean, "plus pechu"):
		directive.EnergyDirection = "up"
		mutated = true
		appliedNotes = append(appliedNotes, "montée progressive d'**énergie**")
	case strings.Contains(clean, "baisse l energie") || strings.Contains(clean, "calme le mix") || strings.Contains(clean, "plus calme") || strings.Contains(clean, "ambiance chill") || strings.Contains(clean, "plus doux"):
		directive.EnergyDirection = "chill"
		mutated = true
		appliedNotes = append(appliedNotes, "direction **Chill / Groove posé**")
	}

	if strings.Contains(clean, "vinyl brake") || strings.Contains(clean, "frein vinyle") {
		directive.PreferredTransition = "vinyl_brake"
		directive.PreferredEffect = "vinyl_brake"
		directive.OneShot = isOneShot
		mutated = true
		appliedNotes = append(appliedNotes, "transition **Vinyl Brake**")
	} else if mode := DetectOpenAudioTransitionMode(input); mode != "auto" {
		directive.PreferredTransition = mode
		directive.OneShot = isOneShot
		mutated = true
		appliedNotes = append(appliedNotes, fmt.Sprintf("transition **`%s`**", mode))
	}

	switch {
	case strings.Contains(clean, "flanger") || strings.Contains(clean, "jet flanger"):
		directive.PreferredEffect = "jet_flanger"
		directive.OneShot = isOneShot
		mutated = true
		appliedNotes = append(appliedNotes, "effet **Jet Flanger**")
	case strings.Contains(clean, "filter sweep") || strings.Contains(clean, "filtre"):
		directive.PreferredEffect = "filter_sweep"
		directive.OneShot = isOneShot
		mutated = true
		appliedNotes = append(appliedNotes, "effet **Filter Sweep**")
	}

	var shortMixToggle *bool
	if strings.Contains(clean, "desactive le mix court") || strings.Contains(clean, "mix normal") {
		v := false
		shortMixToggle = &v
		_ = os.WriteFile(filepath.Join(sessionDir, "short_mix.txt"), []byte("0"), 0644)
		mutated = true
		appliedNotes = append(appliedNotes, "**Mix complet** (fin de morceau)")
	} else if strings.Contains(clean, "mix court") || strings.Contains(clean, "mixes courts") {
		v := true
		shortMixToggle = &v
		_ = os.WriteFile(filepath.Join(sessionDir, "short_mix.txt"), []byte("1"), 0644)
		mutated = true
		appliedNotes = append(appliedNotes, "**Mix court** (après 1er refrain)")
	}

	if strings.Contains(clean, "mode concierto") {
		_ = os.WriteFile(filepath.Join(sessionDir, "discoteque.txt"), []byte("1"), 0644)
		mutated = true
		appliedNotes = append(appliedNotes, "habillage **Concierto Discoteque**")
	}

	if mutated {
		directive.UpdatedAt = time.Now().Format(time.RFC3339)
		_ = writeDirectorJSONAtomic(filepath.Join(sessionDir, "director_directive.json"), directive)
		mr := map[string]any{"target_idx": curPos + 1}
		if shortMixToggle != nil {
			mr["short_mix"] = *shortMixToggle
		}
		_ = writeDirectorJSONAtomic(filepath.Join(sessionDir, "mode_rerender.json"), mr)
		scope := "pour la suite du set"
		if directive.OneShot {
			scope = "sur la prochaine transition"
		}
		return fmt.Sprintf("🎛️ Pilotage Pixel DJ appliqué %s : %s. Je recalcule le prochain enchaînement OpenAudio en arrière-plan.", scope, strings.Join(appliedNotes, ", "))
	}

	// Status & Telemetry inspection report
	var curTrack, nextTrack *djstudio.AutoChunkMeta
	if curPos >= 0 && curPos < len(queueSnap.Tracks) {
		t := queueSnap.Tracks[curPos]
		curTrack = &t
	}
	if curPos+1 < len(queueSnap.Tracks) {
		t := queueSnap.Tracks[curPos+1]
		nextTrack = &t
	}

	var telDoc struct {
		CurrentBPM float64                              `json:"current_bpm"`
		Telemetry  *djstudio.DirectorTransitionTelemetry `json:"telemetry"`
		Decision   *djstudio.DirectorDecision           `json:"decision"`
	}
	if tb, errT := os.ReadFile(filepath.Join(sessionDir, "director_telemetry.json")); errT == nil {
		_ = json.Unmarshal(tb, &telDoc)
	}

	var sb strings.Builder
	sb.WriteString("🎧 **Télémétrie Pixel DJ ↔ OpenAudio en direct**\n")
	if curTrack != nil {
		fmt.Fprintf(&sb, "- **En lecture (#%d)** : %s — *%s* (`%.1f BPM` · `%s`)\n",
			curPos+1, nonEmptyOr(curTrack.Artist, "Artiste"), curTrack.Title, curTrack.BPM, nonEmptyOr(curTrack.Camelot, "?"))
	}
	if nextTrack != nil {
		note := nextTrack.TransitionNote
		if note == "" {
			note = "en préparation"
		}
		fmt.Fprintf(&sb, "- **Suivante (#%d)** : %s — *%s* (`%.1f BPM` · `%s` · transition `%s`)\n",
			curPos+2, nonEmptyOr(nextTrack.Artist, "Artiste"), nextTrack.Title, nextTrack.BPM, nonEmptyOr(nextTrack.Camelot, "?"), note)
		if nextTrack.DJRationale != "" {
			fmt.Fprintf(&sb, "- **Décision Pixel DJ** : %s\n", nextTrack.DJRationale)
		}
	}
	if telDoc.Decision != nil && (nextTrack == nil || nextTrack.DJRationale == "") && telDoc.Decision.DJRationale != "" {
		fmt.Fprintf(&sb, "- **Dernier arbitrage Pixel DJ** (`%s`) : %s\n", telDoc.Decision.Source, telDoc.Decision.DJRationale)
	}
	if telDoc.Telemetry != nil {
		t := telDoc.Telemetry
		fmt.Fprintf(&sb, "- **Analyse spectrale OpenAudio** : verrouillage kick `%.0f%%` · risque clash vocal `%.0f%%` · voix sortie `%.0f%%` · tunnel instrumental `%.1fs`\n",
			t.KickLock*100, t.VocalClash*100, t.OutVocalRatio*100, t.SharedCleanRunwaySec)
	}
	energyDir := directive.EnergyDirection
	if energyDir == "" {
		energyDir = "auto"
	}
	fmt.Fprintf(&sb, "- **Cap artistique actif** : énergie=`%s`, mix_court=`%v`, discoteque=`%v`",
		energyDir, queueSnap.ShortMix, queueSnap.Discoteque)
	return sb.String()
}

func nonEmptyOr(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func writeDirectorJSONAtomic(path string, v any) error {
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

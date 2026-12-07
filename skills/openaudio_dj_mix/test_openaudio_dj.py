#!/usr/bin/env python3
# -*- coding: utf-8 -*-

import os
import sys
import tempfile
import unittest

import numpy as np
import soundfile as sf

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from openaudio_engine import (
    CONCIERTO_DISCOTEQUE_FOLDERS,
    SUPPORTED_TRANSITION_MODES,
    TARGET_SR,
    BackgroundPreListener,
    StemSeparationLookahead,
    TrackInfo,
    _render_stem_echo_ffmpeg,
    apply_echo_out,
    apply_filter_sweep,
    apply_jet_flanger,
    apply_midtrack_jet_flourish,
    apply_vinyl_brake,
    assess_adaptive_transition_pace,
    camelot_distance,
    choose_dynamic_effect,
    choose_transition_mode,
    collect_concierto_discoteque_files,
    collect_concierto_singels,
    compute_stretch_ratio,
    estimate_out_tail_bpm,
    extract_local_beat_samples,
    extract_requested_folder_and_start_track,
    extract_requested_folder_query,
    extract_requested_track_count,
    find_best_echo_cue_in_tail,
    find_best_jingle_spot_in_body,
    find_concierto_apertura_path,
    find_leading_silence_sample,
    find_matching_track_file,
    find_mix_windows_from_pcm,
    find_short_mix_out_from_pcm,
    is_concierto_discoteque_query,
    is_short_mix_query,
    load_folder_analysis_cache,
    measure_integrated_lufs,
    normalize_audio_lufs,
    overlay_jingle_with_ducking,
    pick_next_continuous_track,
    prelisten_cue_pair_from_arrays,
    refine_cue_pair_on_tail,
    render_beatlocked_crossfade,
    render_creative_superposition_transition,
    render_drop_in_transition,
    render_echo_drop_it_transition,
    render_loop_tease_transition,
    render_pro_dj_transition,
    render_transition_with_effect,
    render_vinyl_brake_echo_transition,
    resolve_concierto_discoteque_folders,
    save_folder_analysis_cache,
    select_pro_dj_set,
    transition_compatibility,
    trim_jingle_silence,
)
import run as dj_run


class TestOpenAudioDJEngine(unittest.TestCase):
    def test_extract_requested_folder_query(self):
        self.assertEqual(extract_requested_folder_query("lance un mix avec discoteque-80s"), "discoteque-80s")
        self.assertEqual(extract_requested_folder_query("Lance-moi un mix avec Hits-Remix sur mon pc"), "Hits-Remix")
        self.assertEqual(extract_requested_folder_query("lance un mix avec 125 BPM best 80's"), "125 BPM best 80's")
        self.assertEqual(extract_requested_folder_query("lance un mix"), "")
        self.assertEqual(extract_requested_folder_query("fais-moi un mix dj"), "")
        self.assertEqual(extract_requested_folder_query("lance un mix openaudio"), "")

    def test_camelot_and_transition_scoring(self):
        self.assertEqual(camelot_distance("8A", "8A"), 30)
        self.assertEqual(camelot_distance("8A", "9A"), 25)
        self.assertEqual(camelot_distance("8A", "8B"), 22)

        curr = TrackInfo("a.mp3", "A", "Art", 200.0, 124.0, "8A", "Am", 0.7, -14.0, 0.0, 180.0, 1.0, 1000)
        good = TrackInfo("b.mp3", "B", "Art", 200.0, 125.0, "9A", "Em", 0.72, -14.0, 0.0, 180.0, 1.0, 1000)
        bad = TrackInfo("c.mp3", "C", "Art", 200.0, 92.0, "2B", "F#", 0.3, -18.0, 0.0, 180.0, 1.0, 1000)

        sc_good, ratio_good = transition_compatibility(curr, good, 124.0)
        sc_bad, _ = transition_compatibility(curr, bad, 124.0)
        self.assertGreater(sc_good, sc_bad)
        self.assertAlmostEqual(ratio_good, 124.0 / 125.0, places=4)

    def test_render_pro_dj_transition_no_clipping(self):
        t = np.linspace(0, 6.0, TARGET_SR * 6, endpoint=False, dtype=np.float32)
        sine1 = np.stack([np.sin(2 * np.pi * 110 * t), np.sin(2 * np.pi * 110 * t)], axis=1) * 0.75
        sine2 = np.stack([np.sin(2 * np.pi * 220 * t), np.sin(2 * np.pi * 220 * t)], axis=1) * 0.75

        blended = render_pro_dj_transition(sine1, sine2, TARGET_SR * 4)
        self.assertEqual(blended.shape, (TARGET_SR * 4, 2))
        self.assertLessEqual(float(np.max(np.abs(blended))), 0.96)

    def test_find_mix_windows_from_pcm_prefers_drum_break(self):
        sr = 11025
        dur = 90.0
        n = int(sr * dur)
        t = np.linspace(0, dur, n, endpoint=False, dtype=np.float32)
        y = np.zeros(n, dtype=np.float32)

        # 0..10s: soft ambient pad (no drums)
        y[: sr * 10] = 0.08 * np.sin(2 * np.pi * 440.0 * t[: sr * 10])

        # 10..90s: steady 120 BPM drum pulse (kick transient every 0.5s)
        rng = np.random.default_rng(42)
        for beat_t in np.arange(10.0, 89.5, 0.5):
            idx = int(beat_t * sr)
            k_len = min(int(0.10 * sr), n - idx)
            kt = np.linspace(0, 0.10, k_len, endpoint=False, dtype=np.float32)
            kick = 0.85 * np.sin(2 * np.pi * (120.0 * np.exp(-kt * 18.0)) * kt) * np.exp(-kt * 25.0)
            y[idx : idx + k_len] += kick
        # Subtle hi-hat noise ticks on off-beats from 10s..90s
        for hat_t in np.arange(10.25, 89.5, 0.5):
            idx = int(hat_t * sr)
            h_len = min(int(0.03 * sr), n - idx)
            y[idx : idx + h_len] += 0.18 * rng.standard_normal(h_len).astype(np.float32) * np.exp(-np.linspace(0, 1, h_len) * 8.0)

        # 10..42s and 62..88s: strong vocal harmonics in 600-1800 Hz; 42..62s is pure drum break!
        vocal = (
            0.45 * np.sin(2 * np.pi * 680.0 * t)
            + 0.35 * np.sin(2 * np.pi * 1360.0 * t)
        ).astype(np.float32)
        y[sr * 10 : sr * 42] += vocal[sr * 10 : sr * 42]
        y[sr * 62 : sr * 88] += vocal[sr * 62 : sr * 88]

        mix_in, mix_out = find_mix_windows_from_pcm(y, sr, 120.0, fallback_in=0.0, fallback_out=74.0)
        self.assertGreaterEqual(mix_in, 8.0)
        self.assertGreaterEqual(mix_out, 38.0)
        self.assertLessEqual(mix_out, 60.0)

    def _make_beat_track(self, dur_sec: float, bpm: float, phase_offset_sec: float) -> np.ndarray:
        n = int(dur_sec * TARGET_SR)
        t = np.linspace(0, dur_sec, n, endpoint=False, dtype=np.float32)
        mono = 0.10 * np.sin(2 * np.pi * 330.0 * t)
        beat_sec = 60.0 / bpm
        b = phase_offset_sec
        while b < dur_sec - 0.15:
            idx = int(b * TARGET_SR)
            k_len = min(int(0.09 * TARGET_SR), n - idx)
            kt = np.linspace(0, 0.09, k_len, endpoint=False, dtype=np.float32)
            kick = 0.70 * np.sin(2 * np.pi * (110.0 * np.exp(-kt * 16.0)) * kt) * np.exp(-kt * 22.0)
            mono[idx : idx + k_len] += kick
            b += beat_sec
        return np.stack([mono, mono], axis=1).astype(np.float32)

    def test_render_drop_in_transition_holds_5s_and_ramps_volumes(self):
        # Outgoing tail (13s @ 125 BPM with 3kHz probe tone), incoming track (18s @ 123 BPM with 4.5kHz probe tone)
        out_tail = self._make_beat_track(13.0, 125.0, 0.25)
        t_out = np.linspace(0, 13.0, len(out_tail), endpoint=False, dtype=np.float32)[:, None]
        out_tail += 0.10 * np.sin(2 * np.pi * 3000.0 * t_out)

        audio_in = self._make_beat_track(18.0, 123.0, 0.09)
        t_in = np.linspace(0, 18.0, len(audio_in), endpoint=False, dtype=np.float32)[:, None]
        audio_in += 0.10 * np.sin(2 * np.pi * 4500.0 * t_in)

        in_start = int(1.0 * TARGET_SR)
        out_beats = extract_local_beat_samples(out_tail, 125.0)
        b0 = int(out_beats[0]) if len(out_beats) > 0 else 0

        trans, resume_sample = render_drop_in_transition(
            out_tail,
            audio_in,
            in_start_sample=in_start,
            anchor_bpm=125.0,
            min_sync_sec=5.0,
        )

        # At 125 BPM (beat=0.48s), sync picks 20 beats (~9.6s): >= 5.0s hold + gradual fadeout
        self.assertGreaterEqual(len(trans), int(8.2 * TARGET_SR))
        self.assertGreaterEqual(resume_sample - in_start, int(8.2 * TARGET_SR))
        self.assertLess(resume_sample, len(audio_in))
        self.assertLessEqual(float(np.max(np.abs(trans))), 0.96)

        def band_rms(seg: np.ndarray, center_hz: float) -> float:
            mono = np.mean(seg, axis=1)
            fft_mag = np.abs(np.fft.rfft(mono)) / max(1, len(mono))
            freqs = np.fft.rfftfreq(len(mono), d=1.0 / TARGET_SR)
            mask = (freqs >= center_hz - 100.0) & (freqs <= center_hz + 100.0)
            return float(np.sqrt(np.sum(fft_mag[mask] ** 2)))

        # Track 1 holds 100% during first 5.0s after Beat 0, then fades gradually to silence
        e_out_1 = band_rms(trans[b0 + int(0.4 * TARGET_SR) : b0 + int(2.0 * TARGET_SR)], 3000.0)
        e_out_2 = band_rms(trans[b0 + int(3.0 * TARGET_SR) : b0 + int(4.6 * TARGET_SR)], 3000.0)
        e_out_fade = band_rms(trans[b0 + int(6.8 * TARGET_SR) : b0 + int(7.8 * TARGET_SR)], 3000.0)
        e_out_end = band_rms(trans[-int(0.2 * TARGET_SR) :], 3000.0)
        self.assertAlmostEqual(e_out_1, e_out_2, delta=e_out_1 * 0.12)
        self.assertGreater(e_out_2, e_out_fade * 1.3)
        self.assertGreater(e_out_fade, e_out_end * 4.0)

        # Track 2 starts near ~80% volume at Drop-In entry and rises smoothly to ~100%
        e_in_start = band_rms(trans[b0 + int(0.05 * TARGET_SR) : b0 + int(0.65 * TARGET_SR)], 4500.0)
        e_in_end = band_rms(trans[-int(0.70 * TARGET_SR) : -int(0.10 * TARGET_SR)], 4500.0)
        ratio_in = e_in_start / max(e_in_end, 1e-6)
        self.assertGreaterEqual(ratio_in, 0.72)
        self.assertLessEqual(ratio_in, 0.88)

        # Beatlocked crossfade >= 9.5s (~10-11.5s) with zero clipping
        xf_trans, xf_res = render_beatlocked_crossfade(out_tail, audio_in, in_start, anchor_bpm=125.0)
        self.assertGreaterEqual(len(xf_trans), int(9.5 * TARGET_SR))
        self.assertGreaterEqual(xf_res - in_start, int(9.5 * TARGET_SR))
        self.assertLessEqual(float(np.max(np.abs(xf_trans))), 0.96)

    def test_choose_transition_mode_alternates_and_fallbacks(self):
        out_tail = self._make_beat_track(10.0, 125.0, 0.25)
        audio_in = self._make_beat_track(14.0, 125.0, 0.15)
        in_start = int(1.0 * TARGET_SR)

        m1, _, _, _ = choose_transition_mode(out_tail, audio_in, in_start, 125.0, transition_index=1, last_mode=None)
        m2, r2, _, _ = choose_transition_mode(out_tail, audio_in, in_start, 125.0, transition_index=2, last_mode=m1)
        m3, _, _, _ = choose_transition_mode(out_tail, audio_in, in_start, 125.0, transition_index=3, last_mode=m2)
        self.assertEqual(m1, "drop_in")
        self.assertEqual(m2, "crossfade")
        self.assertEqual(r2, "dynamic_alternation")
        self.assertEqual(m3, "drop_in")

        # Non-rhythmic ambient incoming pad -> forced crossfade ("pas assez de temps rythme")
        t_amb = np.linspace(0, 14.0, int(14.0 * TARGET_SR), endpoint=False, dtype=np.float32)
        pad = 0.20 * np.sin(2 * np.pi * 440.0 * t_amb)
        ambient_in = np.stack([pad, pad], axis=1).astype(np.float32)
        m_amb, r_amb, _, _ = choose_transition_mode(
            out_tail, ambient_in, in_start, 125.0, transition_index=3, last_mode="crossfade"
        )
        self.assertEqual(m_amb, "crossfade")
        self.assertIn(r_amb, {"insufficient_beats", "weak_rhythm_pulse", "unstable_beatgrid"})

        # Short tail -> forced crossfade
        m_short, r_short, _, _ = choose_transition_mode(
            out_tail[: int(3.0 * TARGET_SR)], audio_in, in_start, 125.0, transition_index=1, last_mode="crossfade"
        )
        self.assertEqual(m_short, "crossfade")
        self.assertEqual(r_short, "short_tail_or_head")

    def test_normalize_audio_lufs_balances_quiet_and_loud_tracks(self):
        base = self._make_beat_track(12.0, 122.0, 0.1)
        # Quiet track (~14 dB quieter) with an initial quiet 3s intro + kicks
        quiet = base * 0.22
        quiet[: TARGET_SR * 3] *= 0.25
        # Loud compressed track (~8 dB louder)
        loud = np.tanh(base * 2.2) * 0.85

        lufs_q_before = measure_integrated_lufs(quiet)
        lufs_l_before = measure_integrated_lufs(loud)
        self.assertGreater(lufs_l_before - lufs_q_before, 10.0)

        norm_q = normalize_audio_lufs(quiet, target_lufs=-14.0)
        norm_l = normalize_audio_lufs(loud, target_lufs=-14.0)

        lufs_q_after = measure_integrated_lufs(norm_q)
        lufs_l_after = measure_integrated_lufs(norm_l)
        self.assertAlmostEqual(lufs_q_after, -14.0, delta=0.4)
        self.assertAlmostEqual(lufs_l_after, -14.0, delta=0.4)
        self.assertLessEqual(float(np.max(np.abs(norm_q))), 0.95)
        self.assertLessEqual(float(np.max(np.abs(norm_l))), 0.95)

    def test_concierto_discoteque_parsing_ducking_and_singels(self):
        import tempfile

        self.assertTrue(is_concierto_discoteque_query("lance Concierto Discoteque Hits-Remix"))
        self.assertTrue(is_concierto_discoteque_query("Lance concierto discotheque avec discoteque-80s"))
        self.assertFalse(is_concierto_discoteque_query("lance un mix avec discoteque-80s"))

        self.assertEqual(extract_requested_folder_query("lance Concierto Discoteque Hits-Remix"), "Hits-Remix")
        self.assertEqual(extract_requested_folder_query("lance Concierto Discoteque avec discoteque-80s sur mon pc"), "discoteque-80s")
        self.assertEqual(extract_requested_folder_query("lance Concierto Discoteque"), "")

        # Verify overlay_jingle_with_ducking: music stays at 100% under 100% jingle, and stays 100% after
        dur_m = 12.0
        t_m = np.linspace(0, dur_m, int(dur_m * TARGET_SR), endpoint=False, dtype=np.float32)
        m_sig = 0.25 * np.sin(2 * np.pi * 1000.0 * t_m)
        music = np.stack([m_sig, m_sig], axis=1).astype(np.float32)

        dur_j = 3.0
        t_j = np.linspace(0, dur_j, int(dur_j * TARGET_SR), endpoint=False, dtype=np.float32)
        j_sig = 0.25 * np.sin(2 * np.pi * 3500.0 * t_j)
        jingle = np.stack([j_sig, j_sig], axis=1).astype(np.float32)

        mixed = overlay_jingle_with_ducking(
            music,
            jingle,
            start_sample=int(5.0 * TARGET_SR),
            music_duck_gain=1.00,
            jingle_gain=1.00,
        )
        self.assertLessEqual(float(np.max(np.abs(mixed))), 0.95)

        def tone_mag(seg: np.ndarray, hz: float) -> float:
            mono = np.mean(seg, axis=1)
            fft_mag = np.abs(np.fft.rfft(mono)) / max(1, len(mono))
            freqs = np.fft.rfftfreq(len(mono), d=1.0 / TARGET_SR)
            mask = (freqs >= hz - 50.0) & (freqs <= hz + 50.0)
            return float(np.sqrt(np.sum(fft_mag[mask] ** 2)))

        m_pre = tone_mag(mixed[int(1.0 * TARGET_SR) : int(4.0 * TARGET_SR)], 1000.0)
        m_duck = tone_mag(mixed[int(5.6 * TARGET_SR) : int(7.4 * TARGET_SR)], 1000.0)
        m_post = tone_mag(mixed[int(8.6 * TARGET_SR) : int(11.0 * TARGET_SR)], 1000.0)
        j_mid = tone_mag(mixed[int(5.6 * TARGET_SR) : int(7.4 * TARGET_SR)], 3500.0)
        self.assertAlmostEqual(m_duck / m_pre, 1.00, delta=0.03)
        self.assertAlmostEqual(m_post / m_pre, 1.00, delta=0.03)
        self.assertAlmostEqual(j_mid / m_pre, 1.00, delta=0.03)

    def test_start_track_parsing_and_matching(self):
        f1, t1 = extract_requested_folder_and_start_track("lance Concierto Discoteque Hits-Remix en commençant par Celebration")
        self.assertEqual((f1, t1), ("Hits-Remix", "Celebration"))

        f2, t2 = extract_requested_folder_and_start_track(
            "lance Concierto Discoteque avec discoteque-80s et commence par You Should Be Dancing sur mon pc"
        )
        self.assertEqual((f2, t2), ("discoteque-80s", "You Should Be Dancing"))

        f3, t3 = extract_requested_folder_and_start_track("lance un mix avec 125 BPM best 80's en démarrant avec Don't Go")
        self.assertEqual((f3, t3), ("125 BPM best 80's", "Don't Go"))

        f4, t4 = extract_requested_folder_and_start_track("lance Concierto Discoteque Hits-Remix premier titre Stayin Alive")
        self.assertEqual((f4, t4), ("Hits-Remix", "Stayin Alive"))

        f5, t5 = extract_requested_folder_and_start_track(
            "lance Concierto Discoteque Hits-Remix en commençant Pet Shop Boys - Heart (1987 Dance Mix).mp3"
        )
        self.assertEqual((f5, t5), ("Hits-Remix", "Pet Shop Boys - Heart (1987 Dance Mix).mp3"))

        files = [
            "/tmp/music/Bee Gees - You Should Be Dancing.mp3",
            "/tmp/music/Kool & The Gang - Celebration.mp3",
            "/tmp/music/Yazoo - Don't Go.mp3",
            "/tmp/music/Pet Shop Boys - Heart (Dim Zach remix)  2020.mp3",
            "/tmp/music/Pet Shop Boys - Heart (1987 Dance Mix).mp3",
        ]
        self.assertEqual(find_matching_track_file(files, "Celebration"), files[1])
        self.assertEqual(find_matching_track_file(files, "you should be dancing"), files[0])
        self.assertEqual(find_matching_track_file(files, "dont go"), files[2])
        self.assertEqual(
            find_matching_track_file(files, "Pet Shop Boys - Heart (1987 Dance Mix).mp3"),
            files[4],
        )
        self.assertIsNone(find_matching_track_file(files, "NonExistentSong123"))

        # Verify Track 0 starts cleanly from the beginning (only leading dead silence trimmed)
        immediate = np.full((TARGET_SR * 4, 2), 0.15, dtype=np.float32)
        self.assertEqual(find_leading_silence_sample(immediate), 0)
        with_silence = np.vstack([
            np.zeros((int(1.5 * TARGET_SR), 2), dtype=np.float32),
            immediate,
        ])
        lead_idx = find_leading_silence_sample(with_silence)
        self.assertGreaterEqual(lead_idx, int(1.40 * TARGET_SR))
        self.assertLessEqual(lead_idx, int(1.51 * TARGET_SR))

        # Verify apertura & singels lookup (singels/ prioritized, fallback to non-Apertura Marcas files)
        with tempfile.TemporaryDirectory() as tmp:
            ap = os.path.join(tmp, "Apertura-Concierto-Discotheque.mp3")
            s1 = os.path.join(tmp, "MARCA 34.mp3")
            sub = os.path.join(tmp, "singels")
            os.makedirs(sub, exist_ok=True)
            open(ap, "wb").close()
            open(s1, "wb").close()
            self.assertEqual(find_concierto_apertura_path(tmp), ap)
            self.assertEqual(collect_concierto_singels(sub, tmp), [s1])
            s2 = os.path.join(sub, "S1.mp3")
            open(s2, "wb").close()
            self.assertEqual(collect_concierto_singels(sub, tmp), [s2])

    def test_dsp_effects_jingle_placement_folder_cache_and_cli(self):
        seg = self._make_beat_track(6.0, 120.0, 0.1)

        # 1. Jet Flanger preserves length, modifies timbre, <= 0.95 ceiling
        jf = apply_jet_flanger(seg, bpm=120.0, feedback=0.65, wet=0.62)
        self.assertEqual(jf.shape, seg.shape)
        self.assertGreater(float(np.mean(np.abs(jf - seg))), 0.01)
        self.assertLessEqual(float(np.max(np.abs(jf))), 0.95)

        # 2. Echo Out: 120 BPM eighth-note delay = 250ms, rings into tail_pad
        eo, delay_ms = apply_echo_out(seg, bpm=120.0, tail_pad_samples=TARGET_SR * 2, beats_window=3.0, subdiv=0.5)
        self.assertAlmostEqual(delay_ms, 250.0, places=2)
        self.assertEqual(len(eo), len(seg) + TARGET_SR * 2)
        self.assertGreater(float(np.max(np.abs(eo[len(seg) : len(seg) + TARGET_SR]))), 0.01)
        self.assertLessEqual(float(np.max(np.abs(eo))), 0.95)

        # 3. Filter Sweep progressive HPF reduces low frequency energy towards end vs start
        fs = apply_filter_sweep(seg, direction="highpass", start_hz=70.0, end_hz=2200.0)
        self.assertEqual(fs.shape, seg.shape)
        self.assertLessEqual(float(np.max(np.abs(fs))), 0.95)

        # 4. Vinyl Brake preserves shape & tapers cleanly to near 0 at end
        vb = apply_vinyl_brake(seg, brake_sec=0.65)
        self.assertEqual(vb.shape, seg.shape)
        self.assertLess(float(np.max(np.abs(vb[-200:]))), 0.05)

        # 5. Transition dispatcher with explicit effects
        out_tail = self._make_beat_track(13.0, 125.0, 0.2)
        audio_in = self._make_beat_track(18.0, 125.0, 0.1)
        for mode, eff in (("drop_in", "jet_flanger"), ("crossfade", "echo_out"), ("drop_in", "vinyl_brake"), ("crossfade", "filter_sweep")):
            tr_audio, res, note = render_transition_with_effect(
                out_tail, audio_in, TARGET_SR, anchor_bpm=125.0, transition_mode=mode, effect=eff, min_drop_in_sec=5.0
            )
            self.assertGreater(len(tr_audio), TARGET_SR * 6)
            self.assertGreater(res, TARGET_SR * 6)
            self.assertLessEqual(float(np.max(np.abs(tr_audio))), 0.96)
            self.assertIn(eff, note)
            if eff == "vinyl_brake":
                self.assertIn("echo(", note)
        self.assertIn(choose_dynamic_effect("drop_in", 1), ("jet_flanger", "filter_sweep", "vinyl_brake"))

        # Verify vinyl_brake + echo stops Track 1 dry beats cleanly and lets Track 2 continue steadily
        vb_trans, _, _ = render_transition_with_effect(
            out_tail, audio_in, TARGET_SR, anchor_bpm=125.0, transition_mode="drop_in", effect="vinyl_brake"
        )
        post_brake = vb_trans[int(2.2 * TARGET_SR) :]
        vb_beats = extract_local_beat_samples(post_brake, 125.0, allow_extrapolate=False)
        self.assertGreaterEqual(len(vb_beats), 8)
        vb_ibi_ms = (np.diff(vb_beats) / float(TARGET_SR)) * 1000.0
        self.assertLess(float(np.max(np.abs(vb_ibi_ms - 480.0))), 16.0)

        # 6. Jingle placement avoids vocal-heavy window [4..8s] in favor of instrumental [9..14s]
        body = self._make_beat_track(22.0, 120.0, 0.0)
        t_b = np.linspace(0, 22.0, len(body), endpoint=False, dtype=np.float32)[:, None]
        voc = 0.25 * np.sin(2 * np.pi * 1200.0 * t_b)
        body[int(3.5 * TARGET_SR) : int(8.5 * TARGET_SR)] += voc[int(3.5 * TARGET_SR) : int(8.5 * TARGET_SR)]
        spot = find_best_jingle_spot_in_body(body, jingle_len=int(4.0 * TARGET_SR), min_offset_sec=4.0)
        self.assertGreaterEqual(spot, int(8.0 * TARGET_SR))

        # 7. Per-directory JSON cache + CLI/JSON parser
        with tempfile.TemporaryDirectory() as fdir:
            save_folder_analysis_cache(fdir, {os.path.join(fdir, "a.mp3"): {"bpm": 124.0, "camelot": "8A", "intro_trim": 4.0, "outro_start": 160.0}})
            loaded = load_folder_analysis_cache(fdir)
            self.assertIn(os.path.join(fdir, "a.mp3"), loaded)
            self.assertEqual(loaded[os.path.join(fdir, "a.mp3")]["mix_in_sec"], 4.0)

        cfg = dj_run._parse_cli_tokens([
            '{"folder":"Hits-Remix","transition_type":"drop_in","effect":"echo_out","mix_in_sec":5.0,"mix_out_sec":140.0}'
        ])
        self.assertEqual(cfg["transition_type"], "drop_in")
        self.assertEqual(cfg["effect"], "echo_out")
        self.assertEqual(cfg["mix_in_sec"], 5.0)
        self.assertEqual(cfg["mix_out_sec"], 140.0)

    def test_adaptive_transition_pace_long_80s_vs_quick(self):
        # Case 1: Long steady 80s 122 BPM pure rhythm on both tracks (22s out, 28s in) -> 'long' >= 12s
        long_out = self._make_beat_track(22.0, 122.0, 0.2)
        long_in = self._make_beat_track(28.0, 122.0, 0.1)
        pace_l, target_l, hold_l, _ = assess_adaptive_transition_pace(
            long_out, long_in, in_start_sample=TARGET_SR, anchor_bpm=122.0, tempo_ratio=1.0
        )
        self.assertEqual(pace_l, "long")
        self.assertGreaterEqual(target_l, 12.0)
        self.assertGreaterEqual(hold_l, 6.0)

        xf_long, _, _ = render_transition_with_effect(
            long_out, long_in, TARGET_SR, anchor_bpm=122.0,
            transition_mode="crossfade", effect="none", min_drop_in_sec=hold_l, target_sync_sec=target_l
        )
        self.assertGreaterEqual(len(xf_long), int(12.0 * TARGET_SR))

        # Case 1b: Extended 28s rhythm + crisp 1.4kHz clap/hi-hat transients (not vocals!) -> >= 16s dual ride
        rng_p = np.random.default_rng(7)
        clap_out = self._make_beat_track(28.0, 122.0, 0.2)
        clap_in = self._make_beat_track(30.0, 122.0, 0.1)
        for ht in np.arange(0.25, 27.5, 0.5):
            hi = int(ht * TARGET_SR)
            hl = min(int(0.035 * TARGET_SR), len(clap_out) - hi)
            if hl > 10:
                burst = (0.35 * rng_p.standard_normal(hl).astype(np.float32)) * np.exp(-np.linspace(0, 1, hl, dtype=np.float32) * 10.0)
                clap_out[hi : hi + hl] += np.stack([burst, burst], axis=1)
                clap_in[hi : hi + hl] += np.stack([burst, burst], axis=1)
        pace_ext, target_ext, hold_ext, _ = assess_adaptive_transition_pace(
            clap_out, clap_in, in_start_sample=TARGET_SR, anchor_bpm=122.0, tempo_ratio=1.0
        )
        self.assertEqual(pace_ext, "long")
        self.assertGreaterEqual(target_ext, 16.0)
        self.assertGreaterEqual(hold_ext, 7.5)

        # Case 2: Early vocals arriving at +3.5s on incoming track -> 'quick' <= 6.2s
        short_vocal_in = self._make_beat_track(18.0, 122.0, 0.1)
        t_v = np.linspace(0, 18.0, len(short_vocal_in), endpoint=False, dtype=np.float32)[:, None]
        lead_voc = 0.45 * np.sin(2 * np.pi * 1100.0 * t_v) + 0.30 * np.sin(2 * np.pi * 1950.0 * t_v)
        short_vocal_in[int(4.5 * TARGET_SR) :] += lead_voc[int(4.5 * TARGET_SR) :]
        pace_q, target_q, hold_q, _ = assess_adaptive_transition_pace(
            long_out, short_vocal_in, in_start_sample=TARGET_SR, anchor_bpm=122.0, tempo_ratio=1.0
        )
        self.assertEqual(pace_q, "quick")
        self.assertLessEqual(target_q, 6.2)
        self.assertLessEqual(hold_q, 3.0)

        di_quick, _, _ = render_transition_with_effect(
            long_out, short_vocal_in, TARGET_SR, anchor_bpm=122.0,
            transition_mode="drop_in", effect="none", min_drop_in_sec=hold_q, target_sync_sec=target_q
        )
        self.assertLessEqual(len(di_quick), int(7.5 * TARGET_SR))

    def test_jingle_silence_trim_and_late_vocal_free_mixout(self):
        # 1. Jingle with 3.0s audio + 3.0s trailing silence -> trims to ~3.06s & music restores before trailing silence
        t_j = np.linspace(0, 3.0, 3 * TARGET_SR, endpoint=False, dtype=np.float32)
        active_j = 0.25 * np.sin(2 * np.pi * 3500.0 * t_j)
        active_stereo = np.stack([active_j, active_j], axis=1).astype(np.float32)
        padded_jingle = np.vstack([
            np.zeros((int(0.4 * TARGET_SR), 2), dtype=np.float32),
            active_stereo,
            np.zeros((int(3.0 * TARGET_SR), 2), dtype=np.float32),
        ])
        trimmed = trim_jingle_silence(padded_jingle)
        self.assertLess(len(trimmed), int(3.3 * TARGET_SR))
        self.assertGreater(len(trimmed), int(2.8 * TARGET_SR))

        t_m = np.linspace(0, 12.0, 12 * TARGET_SR, endpoint=False, dtype=np.float32)
        m_sig = 0.25 * np.sin(2 * np.pi * 1000.0 * t_m)
        music = np.stack([m_sig, m_sig], axis=1).astype(np.float32)
        mixed = overlay_jingle_with_ducking(music, padded_jingle, start_sample=4 * TARGET_SR, music_duck_gain=0.55)
        # During the formerly-silent 7.5s..9.5s region, music is ALREADY back at 100%
        rms_pre = float(np.sqrt(np.mean(mixed[1 * TARGET_SR : 3 * TARGET_SR] ** 2)))
        rms_after = float(np.sqrt(np.mean(mixed[int(7.6 * TARGET_SR) : int(9.5 * TARGET_SR)] ** 2)))
        self.assertAlmostEqual(rms_after / rms_pre, 1.00, delta=0.03)

        # 2. 280s track with vocals up to 240s and vocal-free rhythmic outro 240..280s -> waits past 235s!
        sr = 11025
        dur = 280.0
        n = int(sr * dur)
        t = np.linspace(0, dur, n, endpoint=False, dtype=np.float32)
        y = np.zeros(n, dtype=np.float32)
        for beat_t in np.arange(0.0, dur - 0.2, 0.5):
            idx = int(beat_t * sr)
            k_len = min(int(0.09 * sr), n - idx)
            kt = np.linspace(0, 0.09, k_len, endpoint=False, dtype=np.float32)
            y[idx : idx + k_len] += 0.80 * np.sin(2 * np.pi * (115.0 * np.exp(-kt * 18.0)) * kt) * np.exp(-kt * 24.0)
        voc = (0.45 * np.sin(2 * np.pi * 750.0 * t) + 0.35 * np.sin(2 * np.pi * 1500.0 * t)).astype(np.float32)
        y[: int(242.0 * sr)] += voc[: int(242.0 * sr)]

        _, mix_out = find_mix_windows_from_pcm(y, sr, 120.0, fallback_in=0.0, fallback_out=255.0)
        self.assertGreaterEqual(mix_out, 236.0)

        # 3. 360s extended track with a clean break at 115s must NOT chop the song in half: stays in final outro (>= 220s)
        dur3 = 360.0
        n3 = int(sr * dur3)
        t3 = np.linspace(0, dur3, n3, endpoint=False, dtype=np.float32)
        y3 = np.zeros(n3, dtype=np.float32)
        for beat_t in np.arange(0.0, dur3 - 0.2, 0.5):
            idx = int(beat_t * sr)
            k_len = min(int(0.09 * sr), n3 - idx)
            kt = np.linspace(0, 0.09, k_len, endpoint=False, dtype=np.float32)
            y3[idx : idx + k_len] += 0.80 * np.sin(2 * np.pi * (115.0 * np.exp(-kt * 18.0)) * kt) * np.exp(-kt * 24.0)
        voc3 = (0.45 * np.sin(2 * np.pi * 750.0 * t3) + 0.35 * np.sin(2 * np.pi * 1500.0 * t3)).astype(np.float32)
        # Put vocals across 20..110s, clean break 110..145s, chorus vocals 145..300s, clean outro 300..360s
        y3[int(20 * sr) : int(110 * sr)] += voc3[int(20 * sr) : int(110 * sr)]
        y3[int(145 * sr) : int(300 * sr)] += voc3[int(145 * sr) : int(300 * sr)]
        _, mix_out3 = find_mix_windows_from_pcm(y3, sr, 120.0, fallback_in=0.0, fallback_out=340.0)
        self.assertGreaterEqual(mix_out3, 230.0)

    def test_low_percussion_track1_triggers_echo_drop_it(self):
        # Track 1 outro: 10s smooth melodic ballad pad with clear vocal/synth swell crest near 4.0s (no kick percussion)
        dur_out = 10.0
        n_out = int(dur_out * TARGET_SR)
        t_out = np.linspace(0.0, dur_out, n_out, endpoint=False, dtype=np.float32)
        env = (0.14 + 0.34 * np.exp(-0.5 * ((t_out - 4.0) / 0.45) ** 2)).astype(np.float32)
        env[int(4.4 * TARGET_SR) :] *= 0.45
        sig = env * (0.7 * np.sin(2 * np.pi * 440.0 * t_out) + 0.3 * np.sin(2 * np.pi * 660.0 * t_out))
        beatless_out_tail = np.stack([sig, sig], axis=1).astype(np.float32)

        rhythmic_in = self._make_beat_track(18.0, 122.0, 0.20)
        in_start = int(1.0 * TARGET_SR)

        mode, reason, _, in_beats = choose_transition_mode(
            beatless_out_tail, rhythmic_in, in_start, 122.0, transition_index=1, last_mode="crossfade"
        )
        self.assertEqual(mode, "echo_drop_in")
        self.assertEqual(reason, "out_low_percussion_echo_drop_it")

        cue = find_best_echo_cue_in_tail(beatless_out_tail)
        self.assertGreaterEqual(cue, int(3.2 * TARGET_SR))
        self.assertLessEqual(cue, int(5.0 * TARGET_SR))

        trans, resume, note = render_echo_drop_it_transition(
            beatless_out_tail, rhythmic_in, in_start, anchor_bpm=122.0, precomputed_in_beats=in_beats
        )
        self.assertIn("echo_drop_in+echo_out", note)
        self.assertGreater(len(trans), int(5.5 * TARGET_SR))
        self.assertLessEqual(float(np.max(np.abs(trans))), 0.96)
        self.assertGreater(resume, in_start + int(2.0 * TARGET_SR))

    def test_clean_fulltrack_bpm_limit_and_echo_drop_it_on_wide_gap(self):
        # Safe +/-8% pitch limit so tracks adapt comfortably without strain or wobbles
        self.assertAlmostEqual(compute_stretch_ratio(106.0, 120.0), 1.08, delta=1e-4)
        self.assertAlmostEqual(compute_stretch_ratio(128.0, 112.0), 0.92, delta=1e-4)

        def make_kick_track(dur_s: float, bpm: float, offset_s: float, tone_hz: float) -> np.ndarray:
            n = int(dur_s * TARGET_SR)
            t = np.linspace(0.0, dur_s, n, endpoint=False, dtype=np.float32)
            y = 0.08 * np.sin(2 * np.pi * tone_hz * t)
            step_s = 60.0 / bpm
            k_len = int(0.08 * TARGET_SR)
            kt = np.linspace(0.0, 0.08, k_len, endpoint=False, dtype=np.float32)
            kick = 0.78 * np.sin(2 * np.pi * (120.0 * np.exp(-kt * 20.0)) * kt) * np.exp(-kt * 24.0)
            b_t = offset_s
            while b_t + 0.08 < dur_s:
                idx = int(round(b_t * TARGET_SR))
                y[idx : idx + k_len] += kick
                b_t += step_s
            return np.stack([y, y], axis=1).astype(np.float32)

        out_tail = make_kick_track(14.0, 120.0, 0.21, 900.0)
        # 1) Too wide local BPM difference (120 vs 112 BPM -> ~7% local > 4%): triggers echo_drop_in instead of forcing
        wide_in = make_kick_track(22.0, 112.0, 1.37, 2400.0)
        est_bpm = estimate_out_tail_bpm(out_tail, fallback_bpm=124.0)
        self.assertAlmostEqual(est_bpm, 120.0, delta=0.8)

        mode_wide, reason_wide, _, _ = choose_transition_mode(
            out_tail, wide_in, int(1.0 * TARGET_SR), 120.0, transition_index=1, last_mode="crossfade", tempo_ratio=1.0
        )
        self.assertEqual(mode_wide, "echo_drop_in")
        self.assertEqual(reason_wide, "wide_bpm_echo_drop_it")

        # 2) Full-track BPM-matched incoming (120 BPM with arbitrary intro offset): clean rock-steady crossfade
        matched_in = make_kick_track(22.0, 120.0, 1.37, 2400.0)
        mode_ok, _, out_beats, in_beats = choose_transition_mode(
            out_tail, matched_in, int(1.0 * TARGET_SR), 120.0, transition_index=1, last_mode="drop_in", tempo_ratio=1.04
        )
        self.assertEqual(mode_ok, "crossfade")

        xf_trans, _ = render_beatlocked_crossfade(
            out_tail, matched_in, int(1.0 * TARGET_SR), anchor_bpm=120.0,
            precomputed_out_beats=out_beats, precomputed_in_beats=in_beats, target_sync_sec=10.0,
        )
        mid_beats = extract_local_beat_samples(xf_trans[int(1.0 * TARGET_SR) : int(9.0 * TARGET_SR)], 120.0, allow_extrapolate=False)
        self.assertGreaterEqual(len(mid_beats), 12)
        ibi_ms = (np.diff(mid_beats) / float(TARGET_SR)) * 1000.0
        self.assertLess(float(np.max(np.abs(ibi_ms - 500.0))), 16.0)

    def test_continuous_mix_track_count_parsing_and_next_picker(self):
        # 1. Explicit track counts vs default continuous mode (None), never misreading '125 BPM' or '80s'
        self.assertIsNone(extract_requested_track_count("lance Concierto Discoteque 125 BPM best 80's"))
        self.assertIsNone(extract_requested_track_count("lance un mix avec discoteque-80s"))
        self.assertEqual(extract_requested_track_count("lance un mix avec 5 titres de discoteque-80s"), 5)
        self.assertEqual(extract_requested_track_count("lance Concierto Discoteque 12 morceaux REMIX-80 en commençant par Celebration"), 12)
        self.assertEqual(extract_requested_track_count("fais un mix de 7 pistes"), 7)

        self.assertEqual(extract_requested_folder_and_start_track("lance Concierto Discoteque 125 BPM best 80's"), ("125 BPM best 80's", ""))
        self.assertEqual(extract_requested_folder_and_start_track("lance un mix avec 5 titres de discoteque-80s"), ("discoteque-80s", ""))
        self.assertEqual(
            extract_requested_folder_and_start_track("lance Concierto Discoteque 12 morceaux REMIX-80 en commençant par Celebration"),
            ("REMIX-80", "Celebration"),
        )
        self.assertEqual(extract_requested_folder_and_start_track("fais un mix de 7 pistes"), ("", ""))

        # 2. pick_next_continuous_track selects unplayed compatible tracks without immediate repeats
        with tempfile.TemporaryDirectory() as td:
            paths = []
            folder_cache = {}
            for i in range(4):
                p = os.path.join(td, f"track_{i}.wav")
                # >100KB dummy wav on disk + fresh folder cache metadata so analysis is instant
                sig = np.zeros((30000, 2), dtype=np.float32)
                sf.write(p, sig, TARGET_SR)
                st = os.stat(p)
                paths.append(p)
                folder_cache[p] = {
                    "path": p,
                    "title": f"Track {i}",
                    "artist": f"Artist {i}",
                    "duration": 220.0,
                    "bpm": 120.0 + i * 0.5,
                    "camelot": "8A",
                    "key_name": "Am",
                    "energy": 0.65,
                    "rms_db": -14.0,
                    "intro_trim": 4.0,
                    "outro_start": 195.0,
                    "vocal_ratio": 0.25,
                    "mtime": float(st.st_mtime),
                    "size": int(st.st_size),
                    "hpss_done": True,
                    "hpss_ver": 6,
                }
            save_folder_analysis_cache(td, folder_cache)

            curr = {
                "path": paths[0],
                "title": "Track 0",
                "artist": "Artist 0",
                "duration": 220.0,
                "bpm": 120.0,
                "camelot": "8A",
                "key": "Am",
                "energy": 0.65,
                "rms_db": -14.0,
                "intro_trim": 4.0,
                "outro_start": 195.0,
            }
            nxt = pick_next_continuous_track(curr, td, played_paths=[paths[0], paths[1], paths[2]], anchor_bpm=120.0)
            self.assertIsNotNone(nxt)
            self.assertEqual(nxt["path"], paths[3])

            # When all tracks have been played, still rotates to a track other than the immediate previous one
            nxt_cycle = pick_next_continuous_track(nxt, td, played_paths=paths, anchor_bpm=120.0)
            self.assertIsNotNone(nxt_cycle)
            self.assertNotEqual(nxt_cycle["path"], paths[3])

    def test_creative_dj_variants_vinyl_echo3s_loop70_layer_and_midtrack_jet(self):
        def tone_mag(seg: np.ndarray, hz: float) -> float:
            mono = np.mean(seg, axis=1)
            fft_mag = np.abs(np.fft.rfft(mono)) / max(1, len(mono))
            freqs = np.fft.rfftfreq(len(mono), d=1.0 / TARGET_SR)
            mask = (freqs >= hz - 120.0) & (freqs <= hz + 120.0)
            return float(np.sqrt(np.sum(fft_mag[mask] ** 2)))

        # 1. Pronounced 80s Vinyl-Brake echo chamber (>= 3.0s audible echo tail)
        vb_out = self._make_beat_track(10.0, 125.0, 0.2)
        silent_in = np.zeros((10 * TARGET_SR, 2), dtype=np.float32)
        vb_echo_only, _, vb_note = render_vinyl_brake_echo_transition(
            vb_out, silent_in, in_start_sample=TARGET_SR, anchor_bpm=125.0
        )
        self.assertIn("vinyl_brake+echo(", vb_note)
        cue_s = float(vb_note.split("@")[1].rstrip("s"))
        cue_samp = int(round(cue_s * TARGET_SR))
        # Echo chamber energy clearly audible 2.6s..3.3s after stop!
        late_echo_rms = float(np.sqrt(np.mean(vb_echo_only[cue_samp + int(2.6 * TARGET_SR) : cue_samp + int(3.3 * TARGET_SR)] ** 2)))
        self.assertGreater(late_echo_rms, 0.015)

        # 2. Synchronized >=10s background percussion loop at 70%, dropped on mix + smooth Track 1 crossfade exit
        loop_out = self._make_beat_track(18.0, 122.0, 0.15)
        t_out_lt = np.linspace(0, 18.0, len(loop_out), endpoint=False, dtype=np.float32)[:, None]
        loop_out += 0.14 * np.sin(2 * np.pi * 3100.0 * t_out_lt)
        loop_in = self._make_beat_track(22.0, 125.0, 0.08)
        t_in = np.linspace(0, 22.0, len(loop_in), endpoint=False, dtype=np.float32)[:, None]
        loop_in += 0.14 * np.sin(2 * np.pi * 4200.0 * t_in)
        full_in_marker = tone_mag(loop_in[2 * TARGET_SR : 5 * TARGET_SR], 4200.0)
        full_out_marker = tone_mag(loop_out[2 * TARGET_SR : 5 * TARGET_SR], 3100.0)

        l_trans, l_resume, l_note = render_loop_tease_transition(
            loop_out, loop_in, in_start_sample=TARGET_SR, anchor_bpm=122.0, loop_min_sec=10.5, loop_gain=0.70
        )
        self.assertIn("loop_tease(", l_note)
        self.assertIn("@70%)", l_note)
        self.assertGreater(len(l_trans), int(15.5 * TARGET_SR))
        self.assertLessEqual(float(np.max(np.abs(l_trans))), 0.96)
        self.assertGreater(l_resume, TARGET_SR * 4)

        # Background loop holds ~70% over >=10s then opens to ~100% on the post-loop drop,
        # while Track 1 smoothly fades out over 2.5-4.0s AFTER the 10s tease (no abrupt cut!)
        bg_marker = tone_mag(l_trans[int(3.0 * TARGET_SR) : int(8.5 * TARGET_SR)], 4200.0)
        drop_marker = tone_mag(l_trans[-int(3.5 * TARGET_SR) : -int(0.5 * TARGET_SR)], 4200.0)
        self.assertAlmostEqual(bg_marker / full_in_marker, 0.70, delta=0.14)
        self.assertAlmostEqual(drop_marker / full_in_marker, 1.00, delta=0.10)
        post_drop_early_out = tone_mag(l_trans[-int(4.9 * TARGET_SR) : -int(3.5 * TARGET_SR)], 3100.0)
        post_drop_late_out = tone_mag(l_trans[-int(1.2 * TARGET_SR) : -int(0.2 * TARGET_SR)], 3100.0)
        self.assertGreater(post_drop_early_out / full_out_marker, 0.35)
        self.assertLess(post_drop_late_out / full_out_marker, 0.12)

        # Perfect beat sync across the 10s tease (122 BPM -> ~491.8ms IBI, zero drift)
        sync_beats = extract_local_beat_samples(l_trans[int(1.0 * TARGET_SR) : int(10.5 * TARGET_SR)], 122.0, allow_extrapolate=False)
        self.assertGreaterEqual(len(sync_beats), 15)
        ibi_ms = (np.diff(sync_beats) / float(TARGET_SR)) * 1000.0
        self.assertLess(float(np.max(np.abs(ibi_ms - 491.8))), 18.0)

        # 3. Long vocal-free double-track creative superposition (>= 18s layered groove)
        lay_out = self._make_beat_track(24.0, 124.0, 0.2)
        t_lo = np.linspace(0, 24.0, len(lay_out), endpoint=False, dtype=np.float32)[:, None]
        lay_out += 0.12 * np.sin(2 * np.pi * 3000.0 * t_lo)
        lay_in = self._make_beat_track(28.0, 122.0, 0.1)
        t_li = np.linspace(0, 28.0, len(lay_in), endpoint=False, dtype=np.float32)[:, None]
        lay_in += 0.12 * np.sin(2 * np.pi * 4500.0 * t_li)

        m_layer, r_layer, ob_l, ib_l = choose_transition_mode(
            lay_out, lay_in, TARGET_SR, anchor_bpm=124.0, transition_index=4, last_mode="drop_in"
        )
        self.assertEqual(m_layer, "creative_layer")
        self.assertIn("long_vocal_free_layer", r_layer)

        c_trans, c_resume, c_note = render_transition_with_effect(
            lay_out, lay_in, TARGET_SR, anchor_bpm=124.0, transition_mode="creative_layer",
            effect="none", precomputed_out_beats=ob_l, precomputed_in_beats=ib_l, target_sync_sec=22.0
        )
        self.assertIn("creative_layer(", c_note)
        self.assertGreaterEqual(len(c_trans), int(18.0 * TARGET_SR))
        self.assertLessEqual(float(np.max(np.abs(c_trans))), 0.96)
        mid_seg = c_trans[len(c_trans) // 3 : (2 * len(c_trans)) // 3]
        self.assertGreater(tone_mag(mid_seg, 3000.0), 0.02)
        self.assertGreater(tone_mag(mid_seg, 4500.0), 0.02)
        self.assertGreater(c_resume, TARGET_SR * 15)

        # 4. Standalone random Jet Flanger flourish mid-track avoids vocal zone & leaves edges untouched
        body = self._make_beat_track(55.0, 124.0, 0.1)
        tb = np.linspace(0, 55.0, len(body), endpoint=False, dtype=np.float32)[:, None]
        voc = 0.28 * np.sin(2 * np.pi * 1100.0 * tb)
        body[int(15.0 * TARGET_SR) : int(28.0 * TARGET_SR)] += voc[int(15.0 * TARGET_SR) : int(28.0 * TARGET_SR)]

        flanged_body, jet_at = apply_midtrack_jet_flourish(body, bpm=124.0, sweep_sec=4.8)
        self.assertIsNotNone(jet_at)
        self.assertGreaterEqual(jet_at, 27.0)
        self.assertEqual(flanged_body.shape, body.shape)
        self.assertLessEqual(float(np.max(np.abs(flanged_body))), 0.95)
        self.assertEqual(float(np.max(np.abs(flanged_body[: int(14.0 * TARGET_SR)] - body[: int(14.0 * TARGET_SR)]))), 0.0)
        j_s = int(jet_at * TARGET_SR)
        self.assertGreater(float(np.mean(np.abs(flanged_body[j_s : j_s + int(4.8 * TARGET_SR)] - body[j_s : j_s + int(4.8 * TARGET_SR)]))), 0.008)

    def test_stem_echo_out_transition_and_lookahead_fallback(self):
        from unittest import mock
        from run import _parse_cli_tokens

        self.assertIn("stem_echo_out", SUPPORTED_TRANSITION_MODES)

        # Verify CLI / JSON / French natural-query parsing for stem_echo_out
        self.assertEqual(_parse_cli_tokens(["--transition-type", "stem_echo_out", "lance un mix"])["transition_type"], "stem_echo_out")
        self.assertEqual(_parse_cli_tokens(['{"transition_type":"stem_echo_out","folder":"Hits"}'])["transition_type"], "stem_echo_out")
        self.assertEqual(_parse_cli_tokens(["lance un mix Hits-Remix en stem_echo_out"])["transition_type"], "stem_echo_out")
        self.assertEqual(_parse_cli_tokens(["lance un mix avec echo vocal"])["transition_type"], "stem_echo_out")

        def tone_mag(seg: np.ndarray, freq_hz: float) -> float:
            if len(seg) < 1024:
                return 0.0
            mono = 0.5 * (seg[:, 0] + seg[:, 1]) if seg.ndim == 2 else seg
            t_local = np.arange(len(mono), dtype=np.float32) / float(TARGET_SR)
            corr = np.abs(np.mean(mono * np.exp(-1j * 2 * np.pi * freq_hz * t_local)))
            return float(corr)

        # 1. Native FFmpeg vocal echo chamber: 320-3200 Hz bandpass + BPM quarter-note (120 BPM => 500ms) + 4s tail
        t_pre = np.linspace(0, 6.0, int(6.0 * TARGET_SR), endpoint=False, dtype=np.float32)[:, None]
        vox_clip = 0.40 * np.sin(2 * np.pi * 1100.0 * t_pre)  # centered voice inside 320-3200 Hz
        sub_clip = 0.35 * np.sin(2 * np.pi * 90.0 * t_pre)     # bass well below 320 Hz
        hi_clip = 0.25 * np.sin(2 * np.pi * 5200.0 * t_pre)    # highs above 3200 Hz
        src_clip = np.hstack([vox_clip + sub_clip + hi_clip, vox_clip + sub_clip + hi_clip]).astype(np.float32)

        echo_tail, delay_ms, backend_tag = _render_stem_echo_ffmpeg(src_clip, bpm=120.0, echo_decay_sec=4.0, sr=TARGET_SR)
        self.assertEqual(backend_tag, "ffmpeg_native")
        self.assertAlmostEqual(delay_ms, 500.0, delta=1.0)
        self.assertEqual(len(echo_tail), int(4.0 * TARGET_SR))
        # Bandpass check: 1100 Hz vocal echoes clearly while 90 Hz bass and 5200 Hz highs are strongly attenuated
        v_echo_mag = tone_mag(echo_tail[: int(1.5 * TARGET_SR)], 1100.0)
        self.assertGreater(v_echo_mag, 0.03)
        self.assertLess(tone_mag(echo_tail[: int(1.5 * TARGET_SR)], 90.0), v_echo_mag * 0.2)
        self.assertLess(tone_mag(echo_tail[: int(1.5 * TARGET_SR)], 5200.0), v_echo_mag * 0.2)
        # Progressive decay over the 4s tail (early RMS > late RMS -> near zero at end)
        early_rms = float(np.sqrt(np.mean(echo_tail[: TARGET_SR] ** 2)))
        late_rms = float(np.sqrt(np.mean(echo_tail[int(3.2 * TARGET_SR) :] ** 2)))
        self.assertGreater(early_rms, late_rms * 2.5)
        self.assertLess(float(np.max(np.abs(echo_tail[-int(0.05 * TARGET_SR) :]))), 0.015)

        # 2. Full stem_echo_out transition assembly: Track A sung tail + instrumental -> T=0 cut + 1.5-2s inst fade + 100% Track B Drop-in + 4s echo overlay
        bpm = 124.0
        out_tail = self._make_beat_track(14.0, bpm, 0.0)
        t_out = np.linspace(0, 14.0, len(out_tail), endpoint=False, dtype=np.float32)[:, None]
        out_tail += 0.34 * np.sin(2 * np.pi * 1150.0 * t_out)  # strong center vocal 1150 Hz
        # Unique stereo synth tone (only in Track A instrumental, above 3200 Hz so isolated from vocal echo)
        out_tail[:, 0] += 0.18 * np.sin(2 * np.pi * 4600.0 * t_out[:, 0])
        out_tail[:, 1] -= 0.18 * np.sin(2 * np.pi * 4600.0 * t_out[:, 0])

        audio_in = self._make_beat_track(22.0, bpm, 0.0)
        t_in = np.linspace(0, 22.0, len(audio_in), endpoint=False, dtype=np.float32)[:, None]
        audio_in += 0.22 * np.sin(2 * np.pi * 3000.0 * t_in)  # Track B signature frequency

        trans, resume, note = render_transition_with_effect(
            out_tail, audio_in, TARGET_SR, anchor_bpm=bpm, transition_mode="stem_echo_out", effect="auto"
        )
        self.assertIn("stem_echo_out(", note)
        self.assertLessEqual(float(np.max(np.abs(trans))), 0.96)
        self.assertGreater(resume, TARGET_SR * 4)

        # Last 4s of trans contain T=0..+4.0s post-mix (Track B @ 100% + vocal echo + 1.5-2.0s fading instrumental A)
        post_4s = trans[-int(4.0 * TARGET_SR) :]
        # Track B enters immediately at 100% right after the 12ms attack
        self.assertGreater(tone_mag(post_4s[: TARGET_SR], 3000.0), 0.07)
        self.assertGreater(tone_mag(post_4s[int(2.0 * TARGET_SR) :], 3000.0), 0.07)
        # Track A's 4600 Hz stereo instrumental fades out within <=2.0s and is dead during [2.5s..4.0s]
        a_inst_early = float(np.abs(np.mean((post_4s[: TARGET_SR, 0] - post_4s[: TARGET_SR, 1]) * np.exp(-1j * 2 * np.pi * 4600.0 * np.arange(TARGET_SR) / float(TARGET_SR)))))
        a_inst_late = float(np.abs(np.mean((post_4s[int(2.5 * TARGET_SR) :, 0] - post_4s[int(2.5 * TARGET_SR) :, 1]) * np.exp(-1j * 2 * np.pi * 4600.0 * np.arange(int(1.5 * TARGET_SR)) / float(TARGET_SR)))))
        self.assertGreater(a_inst_early, 0.02)
        self.assertLess(a_inst_late, 0.005)

        # 3. Auto-selection picks stem_echo_out on sung Track A outro -> rhythmic Track B intro
        m_auto, m_reason, _, _ = choose_transition_mode(
            out_tail, audio_in, TARGET_SR, anchor_bpm=bpm, transition_index=4, last_mode="drop_in"
        )
        self.assertEqual(m_auto, "stem_echo_out")
        self.assertIn("sung_out_to_rhythmic_intro", m_reason)

        # 4. Async Lookahead Stem Separation uses mocked demucs/umx cleanly when installed and falls back cleanly when absent
        with mock.patch("openaudio_engine.detect_stem_separator_backend", return_value="demucs"), \
             mock.patch("openaudio_engine.separate_stems_with_cli", return_value=(out_tail.copy(), out_tail.copy())) as m_sep:
            look = StemSeparationLookahead()
            self.assertEqual(look.backend, "demucs")
            self.assertTrue(look.schedule_tail_separation("tail_001", out_tail, lookahead_sec=15.0))
            stems = look.collect_stems("tail_001", timeout_sec=2.0)
            look.shutdown()
            self.assertIsNotNone(stems)
            m_sep.assert_called_once()
            _, _, ai_note = render_transition_with_effect(
                out_tail, audio_in, TARGET_SR, anchor_bpm=bpm, transition_mode="stem_echo_out", stem_pair=stems
            )
            self.assertIn("ai+ffmpeg_native", ai_note)

    def test_background_prelisten_and_long_version_sweetspot(self):
        from unittest import mock

        # 1. Extended 7-min (420s) remix: vocals end at 270s, strong DJ outro groove at 272..325s,
        # sparse dying percussion 330..420s -> must lock onto the 268..315s sweet spot (not 355..400s!)
        sr_l = 11025
        dur_l = 420.0
        n_l = int(sr_l * dur_l)
        t_l = np.linspace(0, dur_l, n_l, endpoint=False, dtype=np.float32)
        y_l = np.zeros(n_l, dtype=np.float32)
        for beat_t in np.arange(0.0, dur_l - 0.2, 0.5):
            idx = int(beat_t * sr_l)
            k_len = min(int(0.09 * sr_l), n_l - idx)
            kt = np.linspace(0, 0.09, k_len, endpoint=False, dtype=np.float32)
            # Strong kick up to 325s, dying sparse percussion after 330s
            amp = 0.85 if beat_t <= 325.0 else 0.16
            y_l[idx : idx + k_len] += amp * np.sin(2 * np.pi * (115.0 * np.exp(-kt * 18.0)) * kt) * np.exp(-kt * 24.0)
        voc_l = (0.45 * np.sin(2 * np.pi * 780.0 * t_l) + 0.35 * np.sin(2 * np.pi * 1560.0 * t_l)).astype(np.float32)
        y_l[: int(270.0 * sr_l)] += voc_l[: int(270.0 * sr_l)]

        _, long_out = find_mix_windows_from_pcm(y_l, sr_l, 120.0, fallback_in=0.0, fallback_out=380.0)
        self.assertGreaterEqual(long_out, 262.0)
        self.assertLessEqual(long_out, 320.0)

        # 2. Pre-listening finds phase-locked sweet spot instead of stale late cue & quiet intro trap
        bpm = 120.0
        audio_a = self._make_beat_track(95.0, bpm, 0.0)
        t_a = np.linspace(0, 95.0, len(audio_a), endpoint=False, dtype=np.float32)[:, None]
        # Vocals up to 52s; prime vocal-free groove at 53..74s; dying quiet breakdown at 75..95s
        audio_a[: int(52.0 * TARGET_SR)] += 0.36 * np.sin(2 * np.pi * 1100.0 * t_a[: int(52.0 * TARGET_SR)])
        audio_a[int(75.0 * TARGET_SR) :] *= 0.20

        audio_b = self._make_beat_track(50.0, bpm, 0.0)
        # Quiet atmospheric opening 0..8s on Track B before crisp drums kick in at 8.0s
        audio_b[: int(8.0 * TARGET_SR)] *= 0.12

        # Intentionally pass a late stale out_sec (76.0s -> dying section) and raw 0.5s intro (quiet trap)
        res = prelisten_cue_pair_from_arrays(
            audio_a,
            approx_out_sec=76.0,
            audio_b_intro=audio_b,
            approx_in_sec=0.5,
            bpm=bpm,
            sr=TARGET_SR,
            min_out_sec=20.0,
            max_out_sec=82.0,
        )
        self.assertGreater(res["candidates_tested"], 4)
        self.assertGreater(res["score"], res["baseline_score"])
        self.assertGreaterEqual(res["out_sec"], 50.0)
        self.assertLessEqual(res["out_sec"], 70.0)
        self.assertGreaterEqual(res["in_sec"], 7.5)

        # 3. Fine 44.1 kHz pre-listening pass on out_tail + audio_in avoids vocal start in out_tail[0..4s]
        tail_a = self._make_beat_track(18.0, bpm, 0.0)
        t_ta = np.linspace(0, 18.0, len(tail_a), endpoint=False, dtype=np.float32)[:, None]
        tail_a[: int(4.5 * TARGET_SR)] += 0.42 * np.sin(2 * np.pi * 1150.0 * t_ta[: int(4.5 * TARGET_SR)])
        clean_b = self._make_beat_track(24.0, bpm, 0.0)
        t_cb = np.linspace(0, 24.0, len(clean_b), endpoint=False, dtype=np.float32)[:, None]
        # Vocal in B starts around 2s..8s unless entry moves past 8s
        clean_b[int(2.0 * TARGET_SR) : int(8.0 * TARGET_SR)] += 0.40 * np.sin(2 * np.pi * 1150.0 * t_cb[int(2.0 * TARGET_SR) : int(8.0 * TARGET_SR)])
        shift_s, ref_in, ref_info = refine_cue_pair_on_tail(tail_a, clean_b, int(1.0 * TARGET_SR), anchor_bpm=bpm)
        self.assertGreater(ref_info["candidates_tested"], 2)
        self.assertTrue(shift_s > 0 or ref_in > int(6.5 * TARGET_SR))

        # 4. Track with TWO clean outro mix windows: primary Window #1 (270..315s) and backup Window #2 (430..465s)
        # separated by a vocal reprise (315..430s) -> must lock onto Window #1, NOT skip to Window #2!
        dur4 = 480.0
        n4 = int(sr_l * dur4)
        t4 = np.linspace(0, dur4, n4, endpoint=False, dtype=np.float32)
        y4 = np.zeros(n4, dtype=np.float32)
        for beat_t in np.arange(0.0, dur4 - 0.2, 0.5):
            idx = int(beat_t * sr_l)
            k_len = min(int(0.09 * sr_l), n4 - idx)
            kt = np.linspace(0, 0.09, k_len, endpoint=False, dtype=np.float32)
            y4[idx : idx + k_len] += 0.80 * np.sin(2 * np.pi * (115.0 * np.exp(-kt * 18.0)) * kt) * np.exp(-kt * 24.0)
        voc4 = (0.45 * np.sin(2 * np.pi * 750.0 * t4) + 0.35 * np.sin(2 * np.pi * 1500.0 * t4)).astype(np.float32)
        y4[: int(270 * sr_l)] += voc4[: int(270 * sr_l)]
        y4[int(315 * sr_l) : int(430 * sr_l)] += voc4[int(315 * sr_l) : int(430 * sr_l)]
        _, mix_out4 = find_mix_windows_from_pcm(y4, sr_l, 120.0, fallback_in=0.0, fallback_out=450.0)
        self.assertGreaterEqual(mix_out4, 265.0)
        self.assertLessEqual(mix_out4, 315.0)

        # 5. Async BackgroundPreListener preloads Track B intro in background cleanly
        fake_intro = self._make_beat_track(12.0, bpm, 0.0)[::2]
        with mock.patch("openaudio_engine.decode_pcm_segment", return_value=fake_intro) as m_dec:
            pre = BackgroundPreListener()
            self.assertTrue(pre.schedule_intro_preload("/tmp/mock_next.mp3", duration_sec=64.0))
            got = pre.get_preloaded_intro("/tmp/mock_next.mp3", timeout_sec=2.0)
            pre.shutdown()
            self.assertIsNotNone(got)
            self.assertEqual(len(got), len(fake_intro))
            m_dec.assert_called_once()

    def test_short_mix_first_chorus_cut_and_dynamic_pace(self):
        # 1. Track structure: Intro (0..10s) -> Verse 1 (10..42s) -> Chorus 1 (42..64s)
        # -> Post-chorus Break (64..78s) -> Verse 2 (78..112s) -> Chorus 2 (112..140s) -> Outro (165..210s)
        sr_l = 11025
        dur = 210.0
        n = int(sr_l * dur)
        t = np.linspace(0, dur, n, endpoint=False, dtype=np.float32)
        y = np.zeros(n, dtype=np.float32)
        for beat_t in np.arange(0.0, dur - 0.2, 0.5):
            idx = int(beat_t * sr_l)
            k_len = min(int(0.09 * sr_l), n - idx)
            kt = np.linspace(0, 0.09, k_len, endpoint=False, dtype=np.float32)
            # Boost percussive drive in choruses + post-chorus break & outro
            k_amp = 0.85 if (42.0 <= beat_t <= 78.0 or 112.0 <= beat_t <= 140.0 or beat_t >= 165.0) else 0.45
            y[idx : idx + k_len] += k_amp * np.sin(2 * np.pi * (115.0 * np.exp(-kt * 18.0)) * kt) * np.exp(-kt * 24.0)

        voc_base = (0.35 * np.sin(2 * np.pi * 780.0 * t) + 0.25 * np.sin(2 * np.pi * 1560.0 * t)).astype(np.float32)
        # Verse 1 (quiet-mid vocals 10..42s), Chorus 1 (strong full hook 42..64s), clean break 64..78s!
        y[int(10 * sr_l) : int(42 * sr_l)] += voc_base[int(10 * sr_l) : int(42 * sr_l)] * 0.45
        y[int(42 * sr_l) : int(64 * sr_l)] += (
            voc_base[int(42 * sr_l) : int(64 * sr_l)] * 1.45
            + 0.28 * np.sin(2 * np.pi * 330.0 * t[int(42 * sr_l) : int(64 * sr_l)])
        )
        y[int(78 * sr_l) : int(112 * sr_l)] += voc_base[int(78 * sr_l) : int(112 * sr_l)] * 0.50
        y[int(112 * sr_l) : int(142 * sr_l)] += voc_base[int(112 * sr_l) : int(142 * sr_l)] * 1.50

        mix_in, normal_out = find_mix_windows_from_pcm(y, sr_l, 120.0, fallback_in=0.0, fallback_out=175.0)
        short_out = find_short_mix_out_from_pcm(y, sr_l, 120.0, mix_in_sec=mix_in, normal_out_sec=normal_out)
        # Short mix must leave >= 3s after Chorus 1 ends (64s -> >= 66.5s) and exit before Verse 2 / Chorus 2 (< 82s)
        self.assertGreaterEqual(short_out, 66.5)
        self.assertLessEqual(short_out, 82.0)
        self.assertLess(short_out, normal_out - 40.0)

        # 2. Query parsing for short-mix voice/CLI phrases
        self.assertTrue(is_short_mix_query("lance un mix court avec Hits-Remix"))
        self.assertTrue(is_short_mix_query("lance des mix courts"))
        self.assertTrue(is_short_mix_query("mix dynamique 1er refrain"))
        self.assertFalse(is_short_mix_query("lance Concierto Discoteque Hits-Remix"))
        self.assertEqual(extract_requested_folder_and_start_track("lance un mix court avec Hits-Remix"), ("Hits-Remix", ""))
        self.assertEqual(extract_requested_folder_and_start_track("lance des mix courts"), ("", ""))

        # 3. Transition pace switches from 'long' -> 'short' dynamically when short_mix=True
        a_long = self._make_beat_track(26.0, 120.0, 0.0)
        b_long = self._make_beat_track(28.0, 120.0, 0.0)
        pace_norm, _, _, _ = assess_adaptive_transition_pace(a_long, b_long, 0, anchor_bpm=120.0, tempo_ratio=1.0, short_mix=False)
        pace_short, sync_short, hold_short, _ = assess_adaptive_transition_pace(a_long, b_long, 0, anchor_bpm=120.0, tempo_ratio=1.0, short_mix=True)
        self.assertEqual(pace_norm, "long")
        self.assertEqual(pace_short, "short")
        self.assertLessEqual(sync_short, 8.6)
        self.assertLessEqual(hold_short, 4.4)

    def test_pinned_green_bar_mix_in_respected(self):
        from unittest import mock
        import run as mix_run
        import openaudio_mix_worker as mix_worker
        from openaudio_engine import prelisten_cue_pair_from_arrays, TrackInfo

        # 1. prelisten_cue_pair_from_arrays with pin_in=True synchronizes rhythm around pinned intro ([-2.0s, +2.5s])
        bpm = 120.0
        a = self._make_beat_track(60.0, bpm, 0.0)
        b = self._make_beat_track(60.0, bpm, 0.0)
        res_pinned = prelisten_cue_pair_from_arrays(
            a, approx_out_sec=40.0, audio_b_intro=b, approx_in_sec=24.0, bpm=bpm, pin_in=True
        )
        self.assertGreaterEqual(res_pinned["in_sec"], 21.8)
        self.assertLessEqual(res_pinned["in_sec"], 26.7)

        # 2. _resolve_in_sample snaps onto nearby downbeat (within 1.8s) and avoids wild jumps (>1.8s) when pinned
        sr = 44100
        delayed = np.zeros((sr * 40, 2), dtype=np.float32)
        delayed[sr * 12 :] = self._make_beat_track(28.0, bpm, 0.0)
        pinned_sample = mix_worker._resolve_in_sample(delayed, intro_sec=6.0, playing_bpm=bpm, pinned=True)
        self.assertAlmostEqual(pinned_sample / float(sr), 6.0, delta=0.05)
        near_beat = mix_worker._resolve_in_sample(b, intro_sec=24.18, playing_bpm=bpm, pinned=True)
        self.assertAlmostEqual(near_beat / float(sr), 24.0, delta=0.1)

        # 3. JSON payload start_mix_in_sec trims part_000 cleanly to the green bar
        cfg = mix_run._parse_cli_tokens(['{"json":true,"studio":true,"start_mix_in_sec":18.5}'])
        self.assertEqual(cfg["start_mix_in_sec"], 18.5)

        fake_audio = self._make_beat_track(70.0, bpm, 0.0)
        t0 = TrackInfo(
            path="/tmp/fake_track_0.mp3",
            title="Fake T0",
            artist="Tester",
            duration=70.0,
            bpm=bpm,
            camelot="8A",
            key_name="Am",
            energy=0.7,
            rms_db=-14.0,
            intro_trim=18.5,
            outro_start=58.0,
            mtime=1.0,
            size=1024,
            hpss_done=True,
            hpss_ver=9,
        )
        with (
            tempfile.TemporaryDirectory() as tmpdir,
            mock.patch.object(mix_run, "MIX_BASE_TMP", tmpdir),
            mock.patch.object(mix_run, "cleanup_old_sessions"),
            mock.patch.object(mix_run, "select_pro_dj_set", return_value=("folder", "Test", [t0], bpm)),
            mock.patch.object(mix_run, "ensure_track_mix_windows", return_value=t0),
            mock.patch.object(mix_run, "load_analysis_cache", return_value={}),
            mock.patch.object(mix_run, "decode_full_track_stretched", return_value=fake_audio),
            mock.patch.object(mix_run, "write_audio_chunk"),
        ):
            out = mix_run.build_and_start_mix(
                "lance un mix",
                json_mode=True,
                studio_mode=True,
                max_tracks=1,
                start_mix_in_sec=18.5,
            )
            import json as _json
            with open(os.path.join(out["session_dir"], "part_000.meta.json"), "r", encoding="utf-8") as mf1:
                p0_trim = _json.load(mf1)
            self.assertAlmostEqual(p0_trim["start_trim_sec"], 18.5, delta=0.1)
            self.assertEqual(p0_trim["intro_trim"], 0.0)
            self.assertAlmostEqual(p0_trim["chunk_duration_sec"], 51.5, delta=0.2)

            # 4. Without explicit start_mix_in_sec, Track 0 ALWAYS starts from its true beginning (0s, skipping only dead silence)
            # even when HPSS intro_trim or cached user_cue_in exists — and Concierto Apertura sits in 10..15s
            out2 = mix_run.build_and_start_mix(
                "lance un mix",
                json_mode=True,
                studio_mode=True,
                max_tracks=1,
                start_mix_in_sec=None,
            )
            with open(os.path.join(out2["session_dir"], "part_000.meta.json"), "r", encoding="utf-8") as mf2:
                p0_auto = _json.load(mf2)
            self.assertAlmostEqual(p0_auto["start_trim_sec"], 0.0, delta=0.1)
            self.assertEqual(p0_auto["intro_trim"], 0.0)
            self.assertAlmostEqual(p0_auto["chunk_duration_sec"], 70.0, delta=0.2)

            with (
                mock.patch.object(mix_run, "find_concierto_apertura_path", return_value="/tmp/fake_ap.mp3"),
                mock.patch.object(mix_run, "decode_audio_clip_normalized", return_value=self._make_beat_track(3.0, bpm, 0.0)),
            ):
                out_cd = mix_run.build_and_start_mix(
                    "Concierto Discoteque",
                    json_mode=True,
                    android_mode=True,
                    max_tracks=1,
                    start_mix_in_sec=None,
                )
                with open(os.path.join(out_cd["session_dir"], "part_000.meta.json"), "r", encoding="utf-8") as mf_cd:
                    p0_cd = _json.load(mf_cd)
                self.assertAlmostEqual(p0_cd["start_trim_sec"], 0.0, delta=0.1)
                self.assertIsNotNone(p0_cd.get("apertura_sec"))
                self.assertGreaterEqual(float(p0_cd["apertura_sec"]), 10.0)
                self.assertLessEqual(float(p0_cd["apertura_sec"]), 15.0)

        # 5. Negative phase lag in _refine_kick_phase_offset uses true continuation (no flat DC click/hold)
        from openaudio_engine import _refine_kick_phase_offset
        sr_k = 44100
        out_k = self._make_beat_track(6.0, 120.0, 0.0)
        in_full = self._make_beat_track(7.0, 120.0, 0.015)
        n_sync = len(out_k)
        aligned_k, lag_k = _refine_kick_phase_offset(
            out_k, in_full[:n_sync], sr=sr_k, max_shift_ms=28.0, in_continuation=in_full[n_sync : n_sync + int(0.040 * sr_k)]
        )
        if lag_k < 0:
            shift_k = -lag_k
            # Tail must not freeze at a constant value across [-shift_k:]
            self.assertGreater(float(np.std(aligned_k[-shift_k:])), 1e-4)
            step_at_resume = float(np.max(np.abs(in_full[n_sync + shift_k] - aligned_k[-1])))
            self.assertLess(step_at_resume, 0.08)

        # 6. Phase lock fixes 50ms beat offset and extrapolates tempo when in_beats is shorter than sync_beats
        from openaudio_engine import _stretch_sync_by_beats, _compute_sync_source_len, render_beatlocked_crossfade
        out_sync_50 = self._make_beat_track(14.0, 120.0, 0.0)
        in_off_50 = self._make_beat_track(18.0, 120.0, 0.050)
        al_50, lag_50 = _refine_kick_phase_offset(
            out_sync_50, in_off_50[: len(out_sync_50)], sr=sr_k, max_shift_ms=75.0,
            in_continuation=in_off_50[len(out_sync_50) : len(out_sync_50) + int(0.095 * sr_k)]
        )
        self.assertGreaterEqual(abs(lag_50), int(0.035 * sr_k))
        ob_120 = np.arange(0, int(10 * 0.5 * sr_k), int(0.5 * sr_k), dtype=np.int64)
        ib_116 = np.arange(0, int(10 * (60.0 / 116.0) * sr_k), int((60.0 / 116.0) * sr_k), dtype=np.int64)
        ext_len = _compute_sync_source_len(ob_120, ib_116, 0, sync_beats=24, sync_samples=int(12.0 * sr_k), audio_in_len=int(30 * sr_k))
        self.assertGreater(ext_len, int(12.3 * sr_k))

    def test_concierto_curated_multifolder_120_125_and_best_mix(self):
        from unittest import mock
        import openaudio_engine as eng

        # 1. Keyword queries without explicit folder trigger concierto + empty folder hint (including smartphone hints)
        for q in (
            "concierto discoteque",
            "Concierto Discothèque",
            "lance concierto discoteque sur mon smartphone",
            "concierto discotek",
        ):
            self.assertTrue(is_concierto_discoteque_query(q), q)
            self.assertEqual(extract_requested_folder_query(q), "", q)

        # Explicit folder override still respected
        self.assertEqual(extract_requested_folder_query("lance Concierto Discoteque Hits-Remix"), "Hits-Remix")

        # 2. Curated folder resolver selects ONLY the 12 dedicated folders
        expected_12 = {
            "Remix01", "Club_danse_party", "Hits-Remix", "Remix-80",
            "MIX-EXTENDED", "SOS-BAND", "KC", "Soul-80",
            "125-BPM-80", "Remix", "hits-discoteque", "Eart-Wind-And-Fire",
        }
        self.assertEqual(set(CONCIERTO_DISCOTEQUE_FOLDERS), expected_12)

        with tempfile.TemporaryDirectory() as tmp:
            for d in list(CONCIERTO_DISCOTEQUE_FOLDERS) + ["Unrelated-Jazz", "Marcas"]:
                os.makedirs(os.path.join(tmp, d), exist_ok=True)
            resolved = resolve_concierto_discoteque_folders(tmp)
            self.assertEqual({os.path.basename(p) for p in resolved}, expected_12)

            # Populate compatible 120-125 BPM tracks vs non-matching tracks (88, 144, 62 BPM)
            f_122 = os.path.join(tmp, "Remix01", "Song A.flac")
            f_124 = os.path.join(tmp, "Hits-Remix", "Song B.flac")
            f_121 = os.path.join(tmp, "125-BPM-80", "Song C.flac")
            f_88 = os.path.join(tmp, "Soul-80", "Ballad Slow.flac")
            f_62 = os.path.join(tmp, "Eart-Wind-And-Fire", "Slow Halftime.flac")
            f_144 = os.path.join(tmp, "Club_danse_party", "Too Fast.flac")
            f_jazz = os.path.join(tmp, "Unrelated-Jazz", "Other Jazz.flac")

            for p in (f_122, f_124, f_121, f_88, f_62, f_144, f_jazz):
                open(p, "wb").close()

            fake_meta = {
                f_122: TrackInfo(f_122, "Song A", "Artist1", 240.0, 122.0, "8A", "Am", 0.72, -14.0, 2.0, 200.0, 1.0, 100),
                f_124: TrackInfo(f_124, "Song B", "Artist2", 240.0, 124.0, "9A", "Em", 0.76, -14.0, 2.0, 200.0, 1.0, 100),
                f_121: TrackInfo(f_121, "Song C", "Artist3", 240.0, 121.0, "8B", "C", 0.70, -14.0, 2.0, 200.0, 1.0, 100),
                f_88: TrackInfo(f_88, "Ballad Slow", "Artist4", 240.0, 88.0, "8A", "Am", 0.45, -14.0, 2.0, 200.0, 1.0, 100),
                f_62: TrackInfo(f_62, "Slow Halftime", "Artist5", 240.0, 62.0, "8A", "Am", 0.40, -14.0, 2.0, 200.0, 1.0, 100),
                f_144: TrackInfo(f_144, "Too Fast", "Artist6", 240.0, 144.0, "8A", "Am", 0.85, -14.0, 2.0, 200.0, 1.0, 100),
            }

            with mock.patch("openaudio_engine.load_mixxx_index", return_value={}), \
                 mock.patch("openaudio_engine.load_analysis_cache", return_value={}), \
                 mock.patch("openaudio_engine.load_folder_analysis_cache", return_value={}), \
                 mock.patch("openaudio_engine.save_analysis_cache"), \
                 mock.patch("openaudio_engine.save_folder_analysis_cache"), \
                 mock.patch("openaudio_engine.analyze_track_openaudio", side_effect=lambda p, *a, **kw: fake_meta.get(p)):
                cur_folders = resolve_concierto_discoteque_folders(tmp)
                mode, label, ordered, anchor = select_pro_dj_set(
                    None,
                    max_tracks=6,
                    curated_folders=cur_folders,
                    prefer_bpm_range=(120.0, 125.0),
                    strict_bpm_match=True,
                )
                self.assertEqual(mode, "concierto_curated")
                self.assertIn("120-125 BPM", label)
                self.assertGreaterEqual(anchor, 120.0)
                self.assertLessEqual(anchor, 125.0)
                picked_paths = {t.path for t in ordered}
                self.assertEqual(picked_paths, {f_122, f_124, f_121})
                for bad_p in (f_88, f_62, f_144, f_jazz):
                    self.assertNotIn(bad_p, picked_paths)

                # Continuous picker in curated mode also skips off-tempo & unrelated tracks
                nxt = pick_next_continuous_track(
                    {"path": f_122, "title": "Song A", "artist": "Artist1", "bpm": 122.0, "camelot": "8A", "energy": 0.72},
                    folder_path="",
                    played_paths=[f_122, f_124],
                    anchor_bpm=122.0,
                    curated_folders=cur_folders,
                    prefer_bpm_range=(120.0, 125.0),
                    strict_bpm_match=True,
                )
                self.assertIsNotNone(nxt)
                self.assertEqual(nxt["path"], f_121)

        # 3. Compatible transitions prioritize best smooth/creative transitions & avoid gratuitous vinyl_brake
        for k in range(1, 7):
            eff = choose_dynamic_effect("drop_in", k, energy_jump=0.30, allow_auto_vinyl_brake=False)
            self.assertNotEqual(eff, "vinyl_brake")
            self.assertIn(eff, ("jet_flanger", "filter_sweep", "echo_out"))

        # prefer_best_mix picks creative_layer even when transition_index is not % 4 == 0
        lay_out = self._make_beat_track(22.0, 122.0, 0.2)
        lay_in = self._make_beat_track(24.0, 122.0, 0.1)
        best_mode, _, _, _ = choose_transition_mode(
            lay_out, lay_in, TARGET_SR, anchor_bpm=122.0, transition_index=1, last_mode=None, prefer_best_mix=True
        )
        self.assertEqual(best_mode, "creative_layer")

    def test_realtime_bar_by_bar_pitch_riding_tracks_drifting_track(self):
        from openaudio_engine import _compute_kick_envelope, _estimate_kick_corr_lag, _stretch_sync_by_beats

        sr = TARGET_SR
        # Build a 22s Track 1 whose live drummer speeds up continuously from 120 BPM -> 124 BPM (~+3.3%)
        dur_out = 22.0
        n_out = int(dur_out * sr)
        out_sig = np.zeros((n_out, 2), dtype=np.float32)
        beat_times = []
        t_cur = 0.05
        while t_cur < dur_out - 0.15:
            beat_times.append(t_cur)
            local_bpm = 120.0 + 4.0 * min(1.0, t_cur / 18.0)
            t_cur += 60.0 / local_bpm
        pulse_n = int(0.055 * sr)
        tt = np.arange(pulse_n, dtype=np.float32) / float(sr)
        kick_shape = (np.sin(2 * np.pi * 65.0 * tt) * np.exp(-tt / 0.014) * 0.65).astype(np.float32)
        for bt in beat_times:
            pos = int(round(bt * sr))
            end = min(n_out, pos + pulse_n)
            if end > pos:
                out_sig[pos:end, 0] += kick_shape[: end - pos]
                out_sig[pos:end, 1] += kick_shape[: end - pos]

        # Build a steady 28s Track 2 at 120.0 BPM shifted +0.045s from beat 0
        audio_in = self._make_beat_track(28.0, 120.0, 0.045)
        out_beats = np.array([int(round(bt * sr)) for bt in beat_times], dtype=np.int64)
        out_beat_0 = int(out_beats[0])
        sync_samples = n_out - out_beat_0 - int(1.0 * sr)

        aligned_in, resume = _stretch_sync_by_beats(
            out_sig[out_beat_0 : out_beat_0 + sync_samples],
            audio_in,
            in_beat_0=0,
            out_beat_0=out_beat_0,
            out_beats=out_beats,
            in_beats=np.arange(0, int(26.0 * sr), int(0.5 * sr), dtype=np.int64),
            sync_beats=len(out_beats) - 2,
            sync_samples=sync_samples,
            src_sync_len=sync_samples,
            sr=sr,
        )
        self.assertEqual(len(aligned_in), sync_samples)
        self.assertGreater(resume, sync_samples // 2)

        # Verify late-transition kicks (12s..19s) stay locked within < 20ms despite Track 1 drifting +4 BPM
        late_lo = int(12.0 * sr)
        late_hi = min(sync_samples, int(19.0 * sr))
        _, ko_late = _compute_kick_envelope(out_sig[out_beat_0 + late_lo : out_beat_0 + late_hi], sr=sr)
        _, ki_late = _compute_kick_envelope(aligned_in[late_lo:late_hi], sr=sr)
        late_lag, _ = _estimate_kick_corr_lag(ko_late, ki_late, sr=sr, max_shift_ms=90.0)
        self.assertLessEqual(abs(late_lag) / float(sr) * 1000.0, 20.0)

        # Studio DJ mode (even on a custom single folder) enables prefer_best_mix + strict_bpm_match
        from unittest import mock
        import json as _json
        with tempfile.TemporaryDirectory() as tmp_sd:
            sd_folder = os.path.join(tmp_sd, "Hits-Test")
            os.makedirs(sd_folder, exist_ok=True)
            t1 = os.path.join(sd_folder, "A_118.flac")
            t2 = os.path.join(sd_folder, "B_120.flac")
            t3 = os.path.join(sd_folder, "C_88.flac")
            open(t1, "wb").close()
            open(t2, "wb").close()
            open(t3, "wb").close()
            fake_beat = self._make_beat_track(22.0, 118.0, 0.0)
            fake_infos = {
                t1: TrackInfo(t1, "A_118", "Art1", 22.0, 118.0, "8A", "Am", 0.65, -14.0, 0.5, 16.0, 1.0, 100, hpss_done=True, hpss_ver=9),
                t2: TrackInfo(t2, "B_120", "Art2", 22.0, 120.0, "9A", "Em", 0.70, -14.0, 0.5, 16.0, 1.0, 100, hpss_done=True, hpss_ver=9),
                t3: TrackInfo(t3, "C_88", "Art3", 22.0, 88.0, "8A", "Am", 0.45, -14.0, 0.5, 16.0, 1.0, 100, hpss_done=True, hpss_ver=9),
            }
            with mock.patch("openaudio_engine.load_mixxx_index", return_value={}), \
                 mock.patch("openaudio_engine.load_analysis_cache", return_value={}), \
                 mock.patch("openaudio_engine.load_folder_analysis_cache", return_value={}), \
                 mock.patch("openaudio_engine.save_analysis_cache"), \
                 mock.patch("openaudio_engine.save_folder_analysis_cache"), \
                 mock.patch("openaudio_engine.analyze_track_openaudio", side_effect=lambda p, *a, **kw: fake_infos.get(p)), \
                 mock.patch.object(dj_run, "MIX_BASE_TMP", tmp_sd), \
                 mock.patch.object(dj_run, "cleanup_old_sessions"), \
                 mock.patch.object(dj_run, "load_analysis_cache", return_value={}), \
                 mock.patch.object(dj_run, "ensure_track_mix_windows", side_effect=lambda tr, **kw: tr), \
                 mock.patch.object(dj_run, "decode_full_track_stretched", return_value=fake_beat), \
                 mock.patch.object(dj_run, "prelisten_track_pair_background", return_value={"candidates_tested": 0}), \
                 mock.patch.object(dj_run, "write_audio_chunk"), \
                 mock.patch.object(dj_run.subprocess, "Popen"):
                res_sd = dj_run.build_and_start_mix(
                    "lance un mix",
                    json_mode=True,
                    studio_mode=True,
                    explicit_folder=sd_folder,
                    max_tracks=3,
                )
                with open(os.path.join(res_sd["session_dir"], "plan.json"), "r", encoding="utf-8") as pf:
                    plan_sd = _json.load(pf)
                self.assertTrue(plan_sd["prefer_best_mix"])
                self.assertTrue(plan_sd["strict_bpm_match"])
                sd_paths = {t["path"] for t in plan_sd["tracks"]}
                self.assertNotIn(t3, sd_paths)
                self.assertEqual(sd_paths, {t1, t2})

    def test_dj_yt_search_flac_mp3_320_and_same_bpm_theme_block(self):
        import json as _json
        from unittest import mock
        import dj_yt_search as yts

        # 1. yt-dlp search filters out karaoke/1h/short videos and keeps valid DJ tracks
        fake_yt_dump = _json.dumps({
            "entries": [
                {"id": "aaa111", "title": "Bananarama - Venus (Extended)", "duration": 440, "uploader": "Channel1"},
                {"id": "bbb222", "title": "Venus Karaoke Version", "duration": 220, "uploader": "Karaoke"},
                {"id": "ccc333", "title": "Short Jingle", "duration": 30, "uploader": "Ads"},
                {"id": "ddd444", "title": "Best 80s Megamix 1 Hour", "duration": 3600, "uploader": "Mix"},
            ]
        })
        with mock.patch.object(yts.subprocess, "run", return_value=mock.Mock(returncode=0, stdout=fake_yt_dump, stderr="")):
            res = yts.search_ytdlp("Bananarama Venus", limit=10)
            self.assertEqual(len(res), 1)
            self.assertEqual(res[0]["id"], "aaa111")
            self.assertEqual(res[0]["duration_str"], "7:20")

        # 2. Verify FLAC vs MP3 320 kbps yt-dlp flags & OpenAudio metadata analysis
        recorded_cmds = []

        def fake_dl_run(cmd, *a, **kw):
            recorded_cmds.append(list(cmd))
            if "yt-dlp" in cmd[0]:
                out_idx = cmd.index("-o") + 1
                tpl = cmd[out_idx]
                ext = "flac" if "--audio-format" in cmd and cmd[cmd.index("--audio-format") + 1] == "flac" else "mp3"
                out_file = tpl.replace("%(ext)s", ext)
                os.makedirs(os.path.dirname(out_file), exist_ok=True)
                with open(out_file, "wb") as f:
                    f.write(b"AUDIO_DATA" * 8000)
                return mock.Mock(returncode=0, stdout="", stderr="")
            return mock.Mock(returncode=0, stdout='{"format":{"bit_rate":"320000"},"streams":[{"codec_type":"audio","codec_name":"mp3","sample_rate":"44100","bit_rate":"320000"}]}', stderr="")

        with tempfile.TemporaryDirectory() as tmp_dl:
            with mock.patch.object(yts.subprocess, "run", side_effect=fake_dl_run), \
                 mock.patch("openaudio_engine.load_mixxx_index", return_value={}), \
                 mock.patch("openaudio_engine.load_analysis_cache", return_value={}), \
                 mock.patch("openaudio_engine.save_analysis_cache"), \
                 mock.patch(
                     "openaudio_engine.analyze_track_openaudio",
                     side_effect=lambda p, *a, **kw: TrackInfo(p, os.path.basename(p), "DJ", 240.0, 122.0, "8A", "Am", 0.7, -14.0, 2.0, 220.0, 1.0, 80000, hpss_done=True, hpss_ver=9),
                 ), \
                 mock.patch("openaudio_engine.ensure_track_mix_windows", side_effect=lambda tr, **kw: tr):
                tr_flac = yts.download_hq_audio("https://www.youtube.com/watch?v=aaa111", tmp_dl, audio_format="flac", title_hint="Test Track Flac")
                tr_mp3 = yts.download_hq_audio("https://www.youtube.com/watch?v=bbb111", tmp_dl, audio_format="mp3_320", title_hint="Test Track Mp3")

            self.assertEqual(tr_flac["format"], "flac")
            self.assertTrue(tr_flac["path"].endswith(".flac"))
            self.assertEqual(tr_mp3["format"], "mp3")
            self.assertTrue(tr_mp3["path"].endswith(".mp3"))
            self.assertEqual(tr_mp3["bitrate_kbps"], 320)
            yt_cmds = [c for c in recorded_cmds if "yt-dlp" in c[0]]
            self.assertIn("flac", yt_cmds[0])
            self.assertIn("0", yt_cmds[0])
            self.assertIn("mp3", yt_cmds[1])
            self.assertIn("320K", yt_cmds[1])

        # 3. Same-BPM 10-track theme block keeps compatible tracks and deletes BPM mismatches immediately
        with tempfile.TemporaryDirectory() as tmp_blk:
            dest_blk = os.path.join(tmp_blk, "YT-Bloc-Italo-122BPM")
            status_f = os.path.join(tmp_blk, "status.json")
            bpms = [122.0, 101.0, 123.5, 120.0]
            created_paths = []

            def fake_dl_block(cand, dest_dir, audio_format="mp3_320", title_hint=""):
                idx = len(created_paths)
                os.makedirs(dest_dir, exist_ok=True)
                p = os.path.join(dest_dir, f"song_{idx}.flac")
                with open(p, "wb") as f:
                    f.write(b"FLAC" * 4096)
                created_paths.append(p)
                return {
                    "path": p,
                    "title": title_hint or f"Song {idx}",
                    "artist": "Italo Artist",
                    "folder": os.path.basename(dest_dir),
                    "bpm": bpms[idx],
                    "camelot": "8A",
                    "duration": 310.0,
                    "format": "flac",
                    "youtube_url": f"https://yt/{idx}",
                }

            with mock.patch.object(
                yts,
                "_discover_theme_candidates",
                return_value=[("https://yt/0", "T0"), ("https://yt/1", "T1_BadBPM"), ("https://yt/2", "T2"), ("https://yt/3", "T3")],
            ), mock.patch.object(yts, "download_hq_audio", side_effect=fake_dl_block):
                res_blk = yts.build_theme_block(
                    theme="Italo Disco 80s",
                    dest_dir=dest_blk,
                    target_bpm=0.0,
                    tolerance=4.0,
                    count=3,
                    audio_format="flac",
                    status_file=status_f,
                )

            self.assertEqual(res_blk["done"], 3)
            self.assertEqual(res_blk["skipped_bpm"], 1)
            self.assertAlmostEqual(res_blk["anchor_bpm"], 122.0, places=1)
            self.assertFalse(os.path.exists(created_paths[1]))
            for keep_i in (0, 2, 3):
                self.assertTrue(os.path.exists(created_paths[keep_i]))

        # 4. Auto-DJ launched as soon as the 1st track of a YT-Bloc folder exists stays continuous & spawns worker
        with tempfile.TemporaryDirectory() as tmp_b:
            blk_dir = os.path.join(tmp_b, "YT-Bloc-Italo-122BPM")
            os.makedirs(blk_dir, exist_ok=True)
            t1 = os.path.join(blk_dir, "Track1.mp3")
            open(t1, "wb").close()
            fake_tr = TrackInfo(t1, "Track1", "Artist1", 24.0, 122.0, "8A", "Am", 0.7, -14.0, 0.5, 18.0, 1.0, 100, hpss_done=True, hpss_ver=9)
            fake_pcm = self._make_beat_track(24.0, 122.0, 0.0)
            popen_calls = []
            with mock.patch("openaudio_engine.load_mixxx_index", return_value={}), \
                 mock.patch("openaudio_engine.load_analysis_cache", return_value={}), \
                 mock.patch("openaudio_engine.load_folder_analysis_cache", return_value={}), \
                 mock.patch("openaudio_engine.save_analysis_cache"), \
                 mock.patch("openaudio_engine.save_folder_analysis_cache"), \
                 mock.patch("openaudio_engine.analyze_track_openaudio", return_value=fake_tr), \
                 mock.patch.object(dj_run, "MIX_BASE_TMP", tmp_b), \
                 mock.patch.object(dj_run, "cleanup_old_sessions"), \
                 mock.patch.object(dj_run, "load_analysis_cache", return_value={}), \
                 mock.patch.object(dj_run, "ensure_track_mix_windows", side_effect=lambda tr, **kw: tr), \
                 mock.patch.object(dj_run, "decode_full_track_stretched", return_value=fake_pcm), \
                 mock.patch.object(dj_run, "write_audio_chunk"), \
                 mock.patch.object(dj_run.subprocess, "Popen", side_effect=lambda *a, **kw: popen_calls.append(a[0])):
                res_first = dj_run.build_and_start_mix(
                    "lance un mix",
                    json_mode=True,
                    studio_mode=True,
                    explicit_folder=blk_dir,
                )
                self.assertTrue(res_first["continuous"])
                self.assertEqual(len(popen_calls), 1)
                self.assertTrue(os.path.exists(os.path.join(res_first["session_dir"], "tail_000.npy")))

    def test_pixel_director_bridge_and_telemetry(self):
        import http.server
        import json
        import threading
        from unittest import mock
        from openaudio_engine import consult_pixel_director, extract_transition_telemetry
        import openaudio_mix_worker as mix_worker

        tail = self._make_beat_track(18.0, 122.0, 0.0)
        incoming = self._make_beat_track(36.0, 122.0, 0.0)
        telemetry, out_beats, in_beats = extract_transition_telemetry(
            tail,
            incoming,
            in_start_sample=int(2.0 * TARGET_SR),
            anchor_bpm=122.0,
            transition_index=1,
            curr_camelot="8A",
            next_camelot="8B",
            curr_energy=0.68,
            next_energy=0.76,
        )
        self.assertIn("kick_lock", telemetry)
        self.assertIn("shared_clean_runway_sec", telemetry)
        self.assertEqual(telemetry["camelot_score"], 22)
        self.assertGreater(len(out_beats), 4)
        self.assertGreater(len(in_beats), 4)

        # Offline fallback returns None cleanly without raising
        self.assertIsNone(consult_pixel_director("http://127.0.0.1:19/api/dj/director/decide", {"stage": "transition"}, timeout_sec=0.2))

        received_stages = []

        class MockPixelDirectorHandler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                n = int(self.headers.get("Content-Length", "0"))
                payload = json.loads(self.rfile.read(n).decode("utf-8"))
                received_stages.append(payload.get("stage"))
                resp = {
                    "source": "pixel_llm",
                    "transition_type": "crossfade",
                    "effect": "filter_sweep",
                    "pace": "medium",
                    "target_sync_sec": 10.0,
                    "in_bar_offset": 0,
                    "allow_jingle": True,
                    "dj_rationale": "Pont 8A→8B piloté par Pixel LLM sur tunnel percussif",
                }
                raw = json.dumps(resp).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def log_message(self, format, *args):
                pass

        srv = http.server.HTTPServer(("127.0.0.1", 0), MockPixelDirectorHandler)
        port = srv.server_address[1]
        th = threading.Thread(target=srv.serve_forever, daemon=True)
        th.start()
        try:
            url = f"http://127.0.0.1:{port}/api/dj/director/decide"
            dec = consult_pixel_director(url, {"stage": "transition", "telemetry": telemetry}, timeout_sec=2.0)
            self.assertIsNotNone(dec)
            self.assertEqual(dec["source"], "pixel_llm")
            self.assertEqual(dec["transition_type"], "crossfade")

            # Verify openaudio_mix_worker.py end-to-end consults Pixel Director and writes dj_rationale into part_001.meta.json
            with tempfile.TemporaryDirectory() as sess_dir:
                tr0_p = os.path.join(sess_dir, "t0.flac")
                tr1_p = os.path.join(sess_dir, "t1.flac")
                open(tr0_p, "wb").close()
                open(tr1_p, "wb").close()
                np.save(os.path.join(sess_dir, "tail_000.npy"), tail)
                plan = {
                    "session_id": "deadbeef1234",
                    "anchor_bpm": 122.0,
                    "audio_format": "flac",
                    "studio_mode": True,
                    "continuous": False,
                    "director_url": url,
                    "tracks": [
                        {"index": 1, "path": tr0_p, "title": "Track A", "artist": "Artist A", "duration": 40.0, "bpm": 122.0, "camelot": "8A", "energy": 0.70, "intro_trim": 1.0, "outro_start": 25.0},
                        {"index": 2, "path": tr1_p, "title": "Track B", "artist": "Artist B", "duration": 40.0, "bpm": 122.0, "camelot": "8B", "energy": 0.76, "intro_trim": 2.0, "outro_start": 26.0},
                    ],
                }
                with open(os.path.join(sess_dir, "plan.json"), "w", encoding="utf-8") as pf:
                    json.dump(plan, pf)

                with mock.patch.object(mix_worker, "decode_full_track_stretched", return_value=incoming), \
                     mock.patch.object(mix_worker, "ensure_track_mix_windows", side_effect=lambda tr, **kw: tr), \
                     mock.patch.object(mix_worker, "write_audio_chunk"), \
                     mock.patch.object(sys, "argv", ["openaudio_mix_worker.py", sess_dir, "--batch"]):
                    mix_worker.main()

                meta1_path = os.path.join(sess_dir, "part_001.meta.json")
                self.assertTrue(os.path.exists(meta1_path))
                with open(meta1_path, "r", encoding="utf-8") as mf:
                    meta1 = json.load(mf)
                self.assertEqual(meta1["director_source"], "pixel_llm")
                self.assertIn("Pixel LLM", meta1["dj_rationale"])
                self.assertIn("crossfade", meta1["transition_note"])
                self.assertIn("transition", received_stages)
        finally:
            srv.shutdown()
            srv.server_close()

    def test_surgical_rhythm_precision_bpm_downbeat_and_elastic_warp(self):
        from openaudio_engine import (
            _compute_kick_envelope,
            _stretch_sync_by_beats,
            align_downbeat_pair,
            detect_downbeat_phase_4_4,
            estimate_precise_bpm_from_pcm,
            extract_local_beat_samples,
        )

        # 1. Continuous sub-millisecond BPM: 122.37 BPM must NOT quantize to librosa's 123.05 BPM!
        true_bpm = 122.37
        sr_an = 22050
        dur_s = 38.0
        y_12237 = np.zeros(int(dur_s * sr_an), dtype=np.float32)
        t_k = np.arange(int(0.055 * sr_an), dtype=np.float32) / sr_an
        kick_22k = (np.sin(2.0 * np.pi * 68.0 * t_k) * np.exp(-t_k * 42.0)).astype(np.float32)
        beat_iv = 60.0 / true_bpm
        pos_s = 0.25
        while pos_s + 0.08 < dur_s:
            idx_k = int(round(pos_s * sr_an))
            y_12237[idx_k : idx_k + len(kick_22k)] += kick_22k
            pos_s += beat_iv
        est_bpm = estimate_precise_bpm_from_pcm(y_12237, sr=sr_an)
        self.assertAlmostEqual(est_bpm, true_bpm, delta=0.05)

        # 2. Zero-phase kick detector + 4/4 Downbeat ('Temps 1') phase identification
        sr = TARGET_SR
        beat_n = int(round((60.0 / 122.0) * sr))
        n_beats = 24
        seg = np.zeros((n_beats * beat_n + sr, 2), dtype=np.float32)
        t44 = np.arange(int(0.06 * sr), dtype=np.float32) / sr
        kick_w = (0.85 * np.sin(2.0 * np.pi * 62.0 * t44) * np.exp(-t44 * 38.0)).astype(np.float32)
        rng = np.random.default_rng(7)
        snare_w = (0.55 * rng.standard_normal(len(t44)).astype(np.float32) * np.exp(-t44 * 28.0)).astype(np.float32)
        crash_w = (0.30 * np.sin(2.0 * np.pi * 7500.0 * t44) * np.exp(-t44 * 20.0)).astype(np.float32)

        # Shift bar start so beat index 2 (mod 4) is true musical Beat 1!
        true_phase = 2
        beats_gt = []
        for i in range(n_beats):
            b_pos = int(0.2 * sr) + i * beat_n
            beats_gt.append(b_pos)
            bar_pos = (i - true_phase) % 4
            seg[b_pos : b_pos + len(kick_w), :] += kick_w[:, None]
            if bar_pos in (1, 3):  # Snare/Clap on Beats 2 & 4
                seg[b_pos : b_pos + len(snare_w), :] += snare_w[:, None]
            if bar_pos == 0:  # Crash + bass root note change on Beat 1
                seg[b_pos : b_pos + len(crash_w), :] += crash_w[:, None]
                b_note = (0.35 * np.sin(2.0 * np.pi * 110.0 * np.arange(int(0.22 * sr)) / sr)).astype(np.float32)
                seg[b_pos : b_pos + len(b_note), :] += b_note[:, None]

        beats_arr = np.array(beats_gt, dtype=np.int64)
        det_phase, conf = detect_downbeat_phase_4_4(seg, beats_arr, sr=sr)
        self.assertEqual(det_phase, true_phase)
        self.assertGreater(conf, 0.15)

        # Track B starts on Beat 1 (phase 0), Track A has Beat 1 at index 2 -> align_downbeat_pair advances Track A to index 2!
        seg_b = np.zeros_like(seg)
        beats_b = []
        for i in range(n_beats):
            b_pos = int(0.2 * sr) + i * beat_n
            beats_b.append(b_pos)
            seg_b[b_pos : b_pos + len(kick_w), :] += kick_w[:, None]
            if i % 4 in (1, 3):
                seg_b[b_pos : b_pos + len(snare_w), :] += snare_w[:, None]
            if i % 4 == 0:
                seg_b[b_pos : b_pos + len(crash_w), :] += crash_w[:, None]
        db_out_i, db_in_i, locked = align_downbeat_pair(
            seg, beats_arr, seg_b, np.array(beats_b, dtype=np.int64), 0, min_remaining_out_samples=4 * sr, sr=sr, pinned_in=True
        )
        self.assertTrue(locked)
        self.assertEqual(db_out_i, 2)
        self.assertEqual(db_in_i, 0)

        # 3. Elastic beat-by-beat warping locks a jittery 70s/80s live drummer tightly onto Track A
        out_beats_steady = np.array([k * beat_n for k in range(20)], dtype=np.int64)
        n_sync = int(out_beats_steady[16])
        out_sync = np.zeros((n_sync, 2), dtype=np.float32)
        for b in out_beats_steady[:16]:
            out_sync[b : b + len(kick_w), :] += kick_w[:, None]

        in_beat_nom = int(round((60.0 / 120.6) * sr))
        jitter_samp = [0] + [int(rng.integers(-950, 950)) for _ in range(23)]  # +-21.5ms live drummer swing/jitter
        in_beats_jitter = np.array([int(0.5 * sr) + k * in_beat_nom + jitter_samp[k] for k in range(24)], dtype=np.int64)
        audio_in_live = np.zeros((int(in_beats_jitter[-1]) + 3 * sr, 2), dtype=np.float32)
        for b in in_beats_jitter:
            audio_in_live[b : b + len(kick_w), :] += kick_w[:, None]

        in_b0 = int(in_beats_jitter[0])
        src_len = int(in_beats_jitter[16]) - in_b0
        warped_in, _ = _stretch_sync_by_beats(
            out_sync,
            audio_in_live,
            in_beat_0=in_b0,
            out_beat_0=0,
            out_beats=out_beats_steady,
            in_beats=in_beats_jitter,
            sync_beats=16,
            sync_samples=n_sync,
            src_sync_len=src_len,
            sr=sr,
        )
        self.assertEqual(len(warped_in), n_sync)
        _, ko_ref = _compute_kick_envelope(out_sync, sr=sr)
        _, ki_aligned = _compute_kick_envelope(warped_in, sr=sr)
        kick_errs_ms = []
        for b in out_beats_steady[1:15]:
            lo = max(0, int(b) - int(0.035 * sr))
            hi = min(n_sync, int(b) + int(0.035 * sr))
            pk_o = lo + int(np.argmax(ko_ref[lo:hi]))
            pk_i = lo + int(np.argmax(ki_aligned[lo:hi]))
            kick_errs_ms.append(abs(pk_i - pk_o) * 1000.0 / sr)
        self.assertLess(float(np.median(kick_errs_ms)), 6.0)

    def test_android_concierto_discoteque_shares_all_studio_precision_and_director(self):
        import json as _json
        from unittest import mock

        with tempfile.TemporaryDirectory() as tmp_and:
            folder_and = os.path.join(tmp_and, "Hits-Smartphone")
            os.makedirs(folder_and, exist_ok=True)
            t1 = os.path.join(folder_and, "A_122.flac")
            t2 = os.path.join(folder_and, "B_123.flac")
            t3_bad = os.path.join(folder_and, "C_90.flac")
            for p in (t1, t2, t3_bad):
                open(p, "wb").close()

            fake_pcm = self._make_beat_track(28.0, 122.0, 0.0)
            fake_infos = {
                t1: TrackInfo(t1, "A_122", "Art1", 28.0, 122.0, "8A", "Am", 0.72, -14.0, 0.5, 20.0, 1.0, 100, hpss_done=True, hpss_ver=9, bpm_ver=2),
                t2: TrackInfo(t2, "B_123", "Art2", 28.0, 123.0, "8B", "C", 0.76, -14.0, 0.5, 20.0, 1.0, 100, hpss_done=True, hpss_ver=9, bpm_ver=2),
                t3_bad: TrackInfo(t3_bad, "C_90", "Art3", 28.0, 90.0, "2B", "F#", 0.45, -14.0, 0.5, 20.0, 1.0, 100, hpss_done=True, hpss_ver=9, bpm_ver=2),
            }
            spawned = []
            with mock.patch("openaudio_engine.load_mixxx_index", return_value={}), \
                 mock.patch("openaudio_engine.load_analysis_cache", return_value={}), \
                 mock.patch("openaudio_engine.load_folder_analysis_cache", return_value={}), \
                 mock.patch("openaudio_engine.save_analysis_cache"), \
                 mock.patch("openaudio_engine.save_folder_analysis_cache"), \
                 mock.patch("openaudio_engine.analyze_track_openaudio", side_effect=lambda p, *a, **kw: fake_infos[p]), \
                 mock.patch.object(dj_run, "MIX_BASE_TMP", tmp_and), \
                 mock.patch.object(dj_run, "cleanup_old_sessions"), \
                 mock.patch.object(dj_run, "load_analysis_cache", return_value={}), \
                 mock.patch.object(dj_run, "ensure_track_mix_windows", side_effect=lambda tr, **kw: tr), \
                 mock.patch.object(dj_run, "decode_full_track_stretched", return_value=fake_pcm), \
                 mock.patch.object(dj_run, "prelisten_track_pair_background", return_value={"candidates_tested": 0}), \
                 mock.patch.object(dj_run, "write_audio_chunk"), \
                 mock.patch.object(dj_run.subprocess, "Popen", side_effect=lambda *a, **kw: spawned.append(a[0])):
                res_and = dj_run.build_and_start_mix(
                    "lance Concierto Discoteque sur mon smartphone",
                    json_mode=True,
                    android_mode=True,
                    studio_mode=False,
                    explicit_folder=folder_and,
                    director_url="http://127.0.0.1:8080/api/dj/director/decide",
                )
                with open(os.path.join(res_and["session_dir"], "plan.json"), "r", encoding="utf-8") as pf:
                    plan_and = _json.load(pf)
                self.assertTrue(plan_and["concierto_discoteque"])
                self.assertTrue(plan_and["prefer_best_mix"])
                self.assertTrue(plan_and["strict_bpm_match"])
                self.assertEqual(plan_and["director_url"], "http://127.0.0.1:8080/api/dj/director/decide")
                kept_paths = {t["path"] for t in plan_and["tracks"]}
                self.assertEqual(kept_paths, {t1, t2})
                self.assertNotIn(t3_bad, kept_paths)
                worker_spawns = [c for c in spawned if any("openaudio_mix_worker.py" in str(arg) for arg in c)]
                self.assertEqual(len(worker_spawns), 1)
                self.assertIn("--live-stream", worker_spawns[0])

    def test_multiwindow_unbiased_bpm_and_prelisten_before_director_swap(self):
        import http.server
        import json as _json
        import threading
        from unittest import mock

        import openaudio_mix_worker as mix_worker
        from openaudio_engine import BPM_PRECISION_VER, analyze_track_openaudio, estimate_track_bpm_multiwindow

        self.assertGreaterEqual(BPM_PRECISION_VER, 3)

        # 1. Drumless intro + true 120.50 BPM groove in body: multi-window ignores intro & poisoned 123.05 cache
        sr_m = 22050
        t_amb = np.linspace(0.0, 36.0, sr_m * 36, endpoint=False, dtype=np.float32)
        ambient_intro = 0.08 * np.sin(2.0 * np.pi * 440.0 * t_amb)
        body_1205 = np.mean(self._make_beat_track(38.0, 120.50, 0.0), axis=1)[::2]

        def fake_decode_seg(path, start_sec=0.0, duration_sec=None, sr=22050, channels=1):
            if start_sec < 35.0:
                return ambient_intro
            return body_1205

        with tempfile.TemporaryDirectory() as tmp_mw:
            fake_song = os.path.join(tmp_mw, "ReEdit_120_5.mp3")
            with open(fake_song, "wb") as bf:
                bf.write(b"\x00" * 150_000)
            st = os.stat(fake_song)
            poisoned_cache = {
                fake_song: {
                    "path": fake_song,
                    "title": "Change of Heart (Re-Edit)",
                    "artist": "Cyndi Lauper",
                    "duration": 240.0,
                    "bpm": 123.05,
                    "camelot": "8A",
                    "key_name": "Am",
                    "energy": 0.72,
                    "rms_db": -14.0,
                    "intro_trim": 8.0,
                    "outro_start": 210.0,
                    "mtime": float(st.st_mtime),
                    "size": int(st.st_size),
                    "hpss_done": True,
                    "hpss_ver": 9,
                    "bpm_ver": 2,
                }
            }
            with mock.patch("openaudio_engine.decode_pcm_segment", side_effect=fake_decode_seg):
                est_mw = estimate_track_bpm_multiwindow(fake_song, 240.0, sr=22050)
                self.assertAlmostEqual(est_mw, 120.50, delta=0.08)
                healed = analyze_track_openaudio(fake_song, {}, poisoned_cache)
                self.assertIsNotNone(healed)
                self.assertAlmostEqual(healed.bpm, 120.50, delta=0.08)
                self.assertEqual(poisoned_cache[fake_song]["bpm_ver"], BPM_PRECISION_VER)

        # 2. 209s high-vocal remix (Giant-style) reaches clean instrumental outro (186..209s) instead of stopping at 153s
        sr_g = 11025
        dur_g = 209.0
        n_g = int(sr_g * dur_g)
        t_g = np.linspace(0.0, dur_g, n_g, endpoint=False, dtype=np.float32)
        y_g = np.zeros(n_g, dtype=np.float32)
        for beat_t in np.arange(8.0, dur_g - 0.3, 0.49):
            idx_b = int(beat_t * sr_g)
            k_len = min(int(0.09 * sr_g), n_g - idx_b)
            kt = np.linspace(0.0, 0.09, k_len, endpoint=False, dtype=np.float32)
            amp = 0.90 if beat_t >= 184.0 else 0.72
            y_g[idx_b : idx_b + k_len] += amp * np.sin(2.0 * np.pi * (115.0 * np.exp(-kt * 18.0)) * kt) * np.exp(-kt * 24.0)
        voc_g = (0.50 * np.sin(2.0 * np.pi * 760.0 * t_g) + 0.38 * np.sin(2.0 * np.pi * 1520.0 * t_g)).astype(np.float32)
        y_g[int(16.0 * sr_g) : int(185.0 * sr_g)] += voc_g[int(16.0 * sr_g) : int(185.0 * sr_g)]
        _, giant_out = find_mix_windows_from_pcm(y_g, sr_g, 122.0, fallback_in=0.0, fallback_out=185.0)
        self.assertGreaterEqual(giant_out, 183.0)

        # 3. Worker runs pick_track BEFORE prelisten_track_pair_background so pre-listened track is never swapped out afterwards
        prelistened_targets = []
        rendered_titles = []

        class SwapDirectorHandler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                n = int(self.headers.get("Content-Length", "0"))
                payload = _json.loads(self.rfile.read(n).decode("utf-8"))
                if payload.get("stage") == "pick_track":
                    # Swap candidates[1] (Track D) ahead of candidates[0] (Track C)
                    resp = {"source": "pixel_expert", "chosen_index": 1, "dj_rationale": "Swap before prelisten"}
                else:
                    resp = {
                        "source": "pixel_expert",
                        "transition_type": "drop_in",
                        "effect": "none",
                        "pace": "short",
                        "target_sync_sec": 6.0,
                        "dj_rationale": "Locked drop",
                    }
                raw = _json.dumps(resp).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def log_message(self, format, *args):
                pass

        srv = http.server.HTTPServer(("127.0.0.1", 0), SwapDirectorHandler)
        th = threading.Thread(target=srv.serve_forever, daemon=True)
        th.start()
        try:
            url = f"http://127.0.0.1:{srv.server_address[1]}/api/dj/director/decide"
            with tempfile.TemporaryDirectory() as sess_dir:
                paths = []
                for k in range(4):
                    p = os.path.join(sess_dir, f"t{k}.flac")
                    open(p, "wb").close()
                    paths.append(p)
                beat_65 = self._make_beat_track(65.0, 122.0, 0.0)
                np.save(os.path.join(sess_dir, "tail_000.npy"), beat_65[: TARGET_SR * 14])
                plan = {
                    "session_id": "swapcheck01",
                    "anchor_bpm": 122.0,
                    "audio_format": "flac",
                    "studio_mode": True,
                    "continuous": False,
                    "director_url": url,
                    "tracks": [
                        {"index": 1, "path": paths[0], "title": "Track A", "artist": "Art", "duration": 65.0, "bpm": 122.0, "camelot": "8A", "energy": 0.7, "intro_trim": 1.0, "outro_start": 42.0},
                        {"index": 2, "path": paths[1], "title": "Track B", "artist": "Art", "duration": 65.0, "bpm": 122.0, "camelot": "8A", "energy": 0.7, "intro_trim": 1.5, "outro_start": 42.0, "prelistened_in_sec": 3.5},
                        {"index": 3, "path": paths[2], "title": "Track C", "artist": "Art", "duration": 65.0, "bpm": 122.0, "camelot": "8A", "energy": 0.7, "intro_trim": 2.0, "outro_start": 42.0},
                        {"index": 4, "path": paths[3], "title": "Track D", "artist": "Art", "duration": 65.0, "bpm": 122.0, "camelot": "8A", "energy": 0.8, "intro_trim": 2.5, "outro_start": 42.0},
                    ],
                }
                with open(os.path.join(sess_dir, "plan.json"), "w", encoding="utf-8") as pf:
                    _json.dump(plan, pf)

                def fake_prelisten(audio_a, approx_out_sec, track_b_path, **kw):
                    prelistened_targets.append(track_b_path)
                    return {
                        "candidates_tested": 6,
                        "out_sample": int(40.0 * TARGET_SR),
                        "in_sec_raw": 4.25,
                        "score": 8.5,
                        "baseline_score": 6.0,
                        "kick_lock": 0.92,
                        "vocal_clash": 0.02,
                    }

                with mock.patch.object(mix_worker, "decode_full_track_stretched", return_value=beat_65), \
                     mock.patch.object(mix_worker, "ensure_track_mix_windows", side_effect=lambda tr, **kw: tr), \
                     mock.patch.object(mix_worker, "prelisten_track_pair_background", side_effect=fake_prelisten), \
                     mock.patch.object(mix_worker, "write_audio_chunk"), \
                     mock.patch.object(sys, "argv", ["openaudio_mix_worker.py", sess_dir, "--batch"]):
                    mix_worker.main()

                for m_idx in (1, 2, 3):
                    with open(os.path.join(sess_dir, f"part_{m_idx:03d}.meta.json"), "r", encoding="utf-8") as mf:
                        rendered_titles.append(_json.load(mf)["title"])

                # Track B (idx=1, pre-listened for tail_000 in run.py) MUST NOT be swapped out;
                # Track D (chosen by pick_track at end of idx=1) MUST be pre-listened FIRST and then played at idx=2!
                self.assertEqual(rendered_titles[0], "Track B")
                self.assertEqual(rendered_titles[1], "Track D")
                self.assertGreaterEqual(len(prelistened_targets), 1)
                self.assertEqual(prelistened_targets[0], paths[3])  # Track D pre-listened for tail_001!
        finally:
            srv.shutdown()
            srv.server_close()

    def test_option_a_neural_beat_percussive_kick_and_antidesync_guard(self):
        import http.server
        import json as _json
        import threading
        from unittest import mock

        import openaudio_engine as eng
        import openaudio_mix_worker as mix_worker

        # 1. Percussive kick detector resists loud offbeat 95Hz synth-bass + bright 2.5kHz treble claps
        sr = TARGET_SR
        dur = 10.0
        n = int(sr * dur)
        t = np.linspace(0.0, dur, n, endpoint=False, dtype=np.float32)
        sig = np.zeros(n, dtype=np.float32)
        # True 120 BPM kicks on 0.5, 1.0, 1.5, ...
        for bt in np.arange(0.5, dur - 0.3, 0.5):
            i = int(bt * sr)
            kl = min(int(0.07 * sr), n - i)
            kt = np.linspace(0.0, 0.07, kl, endpoint=False, dtype=np.float32)
            sig[i : i + kl] += 0.85 * np.sin(2.0 * np.pi * (105.0 * np.exp(-kt * 20.0)) * kt) * np.exp(-kt * 28.0)
        # Loud sustained 95 Hz bassline + bright 2.5 kHz offbeat treble on 0.25, 0.75, 1.25, ...
        sig += 0.42 * np.sin(2.0 * np.pi * 95.0 * t)
        for ot in np.arange(0.25, dur - 0.3, 0.5):
            i = int(ot * sr)
            hl = min(int(0.04 * sr), n - i)
            ht = np.linspace(0.0, 0.04, hl, endpoint=False, dtype=np.float32)
            sig[i : i + hl] += 0.55 * np.sin(2.0 * np.pi * 2500.0 * ht) * np.exp(-ht * 45.0)

        _, score_env = eng._compute_kick_envelope(sig, sr=sr)
        w = int(0.018 * sr)
        on_peaks = [float(np.max(score_env[int(bt * sr) - w : int(bt * sr) + w])) for bt in np.arange(1.0, 9.0, 0.5)]
        off_peaks = [float(np.max(score_env[int(ot * sr) - w : int(ot * sr) + w])) for ot in np.arange(1.25, 9.0, 0.5)]
        self.assertGreater(float(np.median(on_peaks)), float(np.median(off_peaks)) * 2.2)

        # 2. _prune_neural_beats strips sporadic half-beat double triggers
        raw_with_doubles = []
        for k in range(20):
            raw_with_doubles.append(int((0.5 + k * 0.5) * sr))
            if k in (3, 7, 11):
                raw_with_doubles.append(int((0.5 + k * 0.5 + 0.24) * sr))
        pruned = eng._prune_neural_beats(np.array(raw_with_doubles, dtype=np.int64), bpm_hint=120.0, sr=sr)
        self.assertEqual(len(pruned), 20)
        ibis = np.diff(pruned).astype(np.float64) / float(sr)
        self.assertLess(float(np.std(ibis) / np.mean(ibis)), 0.03)

        # 3. Anti-desync guard downgrades risky 22s creative_layer when kick_lock is weak / cv is high
        class RiskyDirectorHandler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                n_len = int(self.headers.get("Content-Length", "0"))
                _ = self.rfile.read(n_len)
                resp = {
                    "source": "pixel_expert",
                    "transition_type": "creative_layer",
                    "effect": "none",
                    "pace": "long",
                    "target_sync_sec": 22.0,
                    "dj_rationale": "Long overlay attempt",
                }
                raw = _json.dumps(resp).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def log_message(self, format, *args):
                pass

        srv = http.server.HTTPServer(("127.0.0.1", 0), RiskyDirectorHandler)
        th = threading.Thread(target=srv.serve_forever, daemon=True)
        th.start()
        try:
            url = f"http://127.0.0.1:{srv.server_address[1]}/api/dj/director/decide"
            with tempfile.TemporaryDirectory() as sess_dir:
                p0 = os.path.join(sess_dir, "a.flac")
                p1 = os.path.join(sess_dir, "b.flac")
                open(p0, "wb").close()
                open(p1, "wb").close()
                beat_seg = self._make_beat_track(45.0, 122.0, 0.0)
                np.save(os.path.join(sess_dir, "tail_000.npy"), beat_seg[: sr * 24])
                plan = {
                    "session_id": "antidesync01",
                    "anchor_bpm": 122.0,
                    "audio_format": "flac",
                    "studio_mode": True,
                    "continuous": False,
                    "director_url": url,
                    "tracks": [
                        {"index": 1, "path": p0, "title": "Track A", "artist": "Art", "duration": 45.0, "bpm": 122.0, "camelot": "8A", "energy": 0.7, "intro_trim": 1.0, "outro_start": 20.0},
                        {"index": 2, "path": p1, "title": "Track B", "artist": "Art", "duration": 45.0, "bpm": 122.0, "camelot": "8A", "energy": 0.7, "intro_trim": 2.0, "outro_start": 30.0},
                    ],
                }
                with open(os.path.join(sess_dir, "plan.json"), "w", encoding="utf-8") as pf:
                    _json.dump(plan, pf)

                weak_telem = {
                    "rhythmic_ok": True,
                    "rhythmic_reason": "steady_rhythm",
                    "out_beat_cv": 0.11,
                    "in_beat_cv": 0.09,
                    "kick_lock": 0.08,
                    "stem_echo_ok": False,
                    "heuristic_mode": "drop_in",
                    "heuristic_reason": "beatlocked_drop_in",
                }
                fake_beats = np.arange(sr // 2, sr * 22, int(0.4918 * sr), dtype=np.int64)
                with mock.patch.object(mix_worker, "decode_full_track_stretched", return_value=beat_seg), \
                     mock.patch.object(mix_worker, "ensure_track_mix_windows", side_effect=lambda tr, **kw: tr), \
                     mock.patch.object(mix_worker, "refine_cue_pair_on_tail", return_value=(0, int(2.0 * sr), {"candidates_tested": 4, "kick_lock": 0.08, "score": 3.0, "baseline_score": 3.0})), \
                     mock.patch.object(mix_worker, "extract_transition_telemetry", return_value=(weak_telem, fake_beats, fake_beats + int(2.0 * sr))), \
                     mock.patch.object(mix_worker, "write_audio_chunk"), \
                     mock.patch.object(sys, "argv", ["openaudio_mix_worker.py", sess_dir, "--batch"]):
                    mix_worker.main()

                with open(os.path.join(sess_dir, "part_001.meta.json"), "r", encoding="utf-8") as mf:
                    meta1 = _json.load(mf)
                self.assertNotIn("creative_layer", meta1["transition_note"])
                self.assertIn("drop_in", meta1["transition_note"])
        finally:
            srv.shutdown()
            srv.server_close()

        # 4. Club full-mix plateau on >=14s crossfade keeps BOTH tracks at full presence across middle (30..65%)
        dur_p = 18.0
        n_p = int(sr * dur_p)
        t_p = np.linspace(0.0, dur_p, n_p, endpoint=False, dtype=np.float32)
        s_out = np.stack([0.45 * np.sin(2.0 * np.pi * 1200.0 * t_p)] * 2, axis=1).astype(np.float32)
        s_in = np.stack([0.45 * np.sin(2.0 * np.pi * 2900.0 * t_p)] * 2, axis=1).astype(np.float32)
        xf_long = render_pro_dj_transition(s_out, s_in, n_p)
        mid_seg = xf_long[int(0.30 * n_p) : int(0.65 * n_p), 0]
        freqs_p = np.fft.rfftfreq(len(mid_seg), d=1.0 / sr)
        spec_p = np.abs(np.fft.rfft(mid_seg))
        mag_out_mid = float(np.max(spec_p[(freqs_p >= 1150) & (freqs_p <= 1250)]))
        mag_in_mid = float(np.max(spec_p[(freqs_p >= 2850) & (freqs_p <= 2950)]))
        ref_spec = np.abs(np.fft.rfft(s_out[int(0.30 * n_p) : int(0.65 * n_p), 0]))
        ref_mag = float(np.max(ref_spec[(freqs_p >= 1150) & (freqs_p <= 1250)]))
        # Both tracks must remain >= 80% full presence across the dual-mix plateau (not faded down to 50% early!)
        self.assertGreater(mag_out_mid / ref_mag, 0.80)
        self.assertGreater(mag_in_mid / ref_mag, 0.80)

    def test_percussion_rich_mix_in_and_elastic_timemap_antidrift(self):
        import openaudio_engine as eng

        # 1. Percussion-rich opening drop (16..32s heavy kick + 32..62s steady verse) MUST beat
        #    a weaker mid-verse vocal pause (40..46s) followed by a beatless breakdown (62..76s).
        sr_m = 11025
        dur_m = 244.0
        n_m = int(sr_m * dur_m)
        t_m = np.linspace(0.0, dur_m, n_m, endpoint=False, dtype=np.float32)
        y_m = np.zeros(n_m, dtype=np.float32)

        # 0..16s: beatless synth intro
        y_m[: int(16.0 * sr_m)] += 0.14 * np.sin(2.0 * np.pi * 440.0 * t_m[: int(16.0 * sr_m)])

        # 16..32s: MASSIVE four-on-the-floor kick + synth lead (S&M-like intro drop)
        # 32..62s: lighter verse kick + singing (with a brief vocal pause at 40..46s)
        # 62..76s: beatless pre-chorus breakdown!
        # 76..240s: full chorus/body kicks
        beat_iv = 60.0 / 128.0
        bt = 16.0
        while bt < dur_m - 2.0:
            if 62.0 <= bt < 76.0:
                bt += beat_iv
                continue
            amp = 0.95 if (bt < 32.0 or bt >= 76.0) else 0.45
            idx = int(bt * sr_m)
            kl = min(int(0.085 * sr_m), n_m - idx)
            kt = np.linspace(0.0, 0.085, kl, endpoint=False, dtype=np.float32)
            y_m[idx : idx + kl] += amp * np.sin(2.0 * np.pi * (112.0 * np.exp(-kt * 18.0)) * kt) * np.exp(-kt * 24.0)
            bt += beat_iv

        # Sustained synth harmonics in 16..32s, vocals in verse/choruses (brief pause at 40..46s, clean outro 205..244s)
        harm = (0.28 * np.sin(2.0 * np.pi * 660.0 * t_m) + 0.22 * np.sin(2.0 * np.pi * 1320.0 * t_m)).astype(np.float32)
        y_m[int(16.0 * sr_m) : int(32.0 * sr_m)] += 0.65 * harm[int(16.0 * sr_m) : int(32.0 * sr_m)]
        y_m[int(32.0 * sr_m) : int(40.0 * sr_m)] += 0.85 * harm[int(32.0 * sr_m) : int(40.0 * sr_m)]
        y_m[int(46.0 * sr_m) : int(205.0 * sr_m)] += 1.00 * harm[int(46.0 * sr_m) : int(205.0 * sr_m)]

        mix_in, _ = find_mix_windows_from_pcm(y_m, sr_m, 128.0, fallback_in=0.0, fallback_out=205.0)
        self.assertGreaterEqual(mix_in, 14.0)
        self.assertLessEqual(mix_in, 26.0)

        # 2. _build_elastic_beat_timemap MUST NOT suffer runaway phase slip when beat 12 has a +32ms outlier
        #    and kick envelopes contain secondary +65ms sub-bass rebound peaks!
        sr = TARGET_SR
        beat_n = int(round((60.0 / 126.32) * sr))
        n_beats = 40
        out_beats = np.array([k * beat_n for k in range(n_beats)], dtype=np.int64)
        in_beats = np.array([k * beat_n for k in range(n_beats)], dtype=np.int64)
        in_beats[12] += int(0.032 * sr)  # Single +32ms outlier beat (what previously triggered +70ms runaway!)

        n_sync = int(out_beats[36])
        ki_full = np.zeros(n_sync + sr, dtype=np.float32)
        for k in range(n_beats):
            b = k * beat_n
            if b + int(0.08 * sr) < len(ki_full):
                ki_full[b : b + 60] = 1.0
                # Decoy +65ms rebound transient (what previously trapped open-loop fallback!)
                ki_full[b + int(0.065 * sr) : b + int(0.065 * sr) + 60] = 0.85

        pairs, _ = eng._build_elastic_beat_timemap(
            n_sync=n_sync,
            eff_in_start=0,
            audio_in_len=len(ki_full),
            out_beat_0=0,
            out_beats=out_beats,
            ki_full=ki_full,
            env_lo=0,
            nom_ratio=1.0,
            sr=sr,
            in_beats=in_beats,
        )
        late_drifts_ms = [abs(si - so) * 1000.0 / sr for si, so in pairs[14:35]]
        self.assertLess(max(late_drifts_ms), 15.0)
        self.assertLess(float(np.median(late_drifts_ms)), 4.0)


if __name__ == "__main__":
    unittest.main()

#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
OpenAudio Pro DJ Mix Skill
--------------------------
Usage:
  python3 run.py "lance un mix avec discoteque-80s"
  python3 run.py "lance un mix"
  python3 run.py "--json lance un mix avec Hits-Remix"
  python3 run.py "--json --android lance un mix"
"""

import json
import os
import secrets
import shutil
import subprocess
import sys
import time
import uuid
import warnings

warnings.filterwarnings("ignore")

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
VENV_PYTHON = os.path.join(SCRIPT_DIR, "venv", "bin", "python")

# Transparently re-exec inside the skill's dedicated OpenAudio venv if needed
if os.path.exists(VENV_PYTHON) and os.path.abspath(sys.executable) != os.path.abspath(VENV_PYTHON):
    try:
        import librosa  # noqa: F401
    except ImportError:
        os.execv(VENV_PYTHON, [VENV_PYTHON] + sys.argv)

sys.path.insert(0, SCRIPT_DIR)

import numpy as np  # noqa: E402

from openaudio_engine import (  # noqa: E402
    CONCIERTO_TARGET_BPM_MAX,
    CONCIERTO_TARGET_BPM_MIN,
    SUPPORTED_TRANSITION_MODES,
    TARGET_SR,
    decode_audio_clip_normalized,
    decode_full_track_stretched,
    ensure_track_mix_windows,
    extract_requested_folder_and_start_track,
    extract_requested_track_count,
    find_best_jingle_spot_in_body,
    find_concierto_apertura_path,
    find_leading_silence_sample,
    find_short_mix_out_from_pcm,
    is_concierto_discoteque_query,
    is_short_mix_query,
    list_available_music_folders,
    load_analysis_cache,
    overlay_jingle_with_ducking,
    prelisten_track_pair_background,
    render_transition_between_files,
    resolve_concierto_discoteque_folders,
    resolve_music_folder,
    select_pro_dj_set,
    snap_beat_sample,
    write_audio_chunk,
)

MIX_BASE_TMP = "/tmp/pixel_openaudio_mix"
DIRECT_IPC_SOCKET = "/tmp/mpvsocket_openaudio_mix"


def cleanup_old_sessions(max_age_sec: float = 3600.0 * 4) -> None:
    if not os.path.isdir(MIX_BASE_TMP):
        return
    now = time.time()
    for entry in os.listdir(MIX_BASE_TMP):
        full = os.path.join(MIX_BASE_TMP, entry)
        try:
            if os.path.isdir(full) and (now - os.path.getmtime(full)) > max_age_sec:
                shutil.rmtree(full, ignore_errors=True)
        except Exception:
            pass


def format_announcement(mode: str, folder_label: str, anchor_bpm: float, tracks: list, continuous: bool = False, short_mix: bool = False) -> str:
    if not tracks:
        return "Mix OpenAudio prêt !"
    t1 = tracks[0]
    title1 = t1.title or os.path.basename(t1.path)
    artist1 = f" de {t1.artist}" if t1.artist else ""
    bpm_int = int(round(anchor_bpm))
    short_tag = " courts (1er refrain)" if short_mix else ""
    if mode == "folder":
        if continuous:
            return (
                f"Mix OpenAudio{short_tag} continu activé sur {folder_label}, calé autour de {bpm_int} BPM. "
                f"On démarre avec {title1}{artist1} !"
            )
        return (
            f"Mix OpenAudio{short_tag} activé sur {folder_label}, calé autour de {bpm_int} BPM ({len(tracks)} titres). "
            f"On démarre avec {title1}{artist1} !"
        )
    if continuous:
        return (
            f"Mix OpenAudio{short_tag} continu aléatoire lancé au rythme de {bpm_int} BPM ! "
            f"On démarre en commençant par {title1}{artist1}."
        )
    return (
        f"Mix OpenAudio{short_tag} aléatoire lancé au rythme de {bpm_int} BPM ! "
        f"J'enchaîne {len(tracks)} pistes harmoniques en commençant par {title1}{artist1}."
    )


def build_and_start_mix(
    raw_query: str,
    json_mode: bool = False,
    android_mode: bool = False,
    studio_mode: bool = False,
    transition_type: str = "auto",
    effect: str = "auto",
    mix_in_sec: float = None,
    mix_out_sec: float = None,
    explicit_folder: str = "",
    explicit_start_track: str = "",
    max_tracks: int = None,
    handoff_track: str = "",
    handoff_sec: float = 0.0,
    handoff_rate: float = 1.0,
    short_mix: bool = False,
    start_mix_in_sec: float = None,
    director_url: str = "",
) -> dict:
    cleanup_old_sessions()

    concierto_mode = is_concierto_discoteque_query(raw_query)
    short_mix_mode = bool(short_mix) or is_short_mix_query(raw_query)
    requested_count = max_tracks if (max_tracks is not None and max_tracks >= 1) else extract_requested_track_count(raw_query)
    folder_hint, start_track_hint = extract_requested_folder_and_start_track(raw_query)
    if explicit_folder:
        folder_hint = explicit_folder
    if explicit_start_track:
        start_track_hint = explicit_start_track
    folder_path = None
    curated_folders = []
    curated_concierto = False
    if folder_hint:
        folder_path = resolve_music_folder(folder_hint)
        if not folder_path:
            available = list_available_music_folders()
            preview = ", ".join(available[:15])
            raise RuntimeError(
                f"Répertoire '{folder_hint}' introuvable dans ~/Musique. "
                f"Dossiers disponibles : {preview}"
            )
    elif concierto_mode:
        curated_folders = resolve_concierto_discoteque_folders()
        if curated_folders:
            curated_concierto = True

    use_best_mix = True
    use_strict_compat = True
    initial_count = requested_count if requested_count is not None else 10
    mode, folder_label, ordered_tracks, anchor_bpm = select_pro_dj_set(
        folder_path,
        max_tracks=initial_count,
        start_track_hint=start_track_hint,
        curated_folders=curated_folders if curated_concierto else None,
        prefer_bpm_range=(CONCIERTO_TARGET_BPM_MIN, CONCIERTO_TARGET_BPM_MAX) if curated_concierto else None,
        strict_bpm_match=use_strict_compat,
    )

    handoff_active = False
    handoff_rate_clamped = max(0.80, min(1.20, float(handoff_rate or 1.0)))
    handoff_pos_sec = max(0.0, float(handoff_sec or 0.0))
    if handoff_track and os.path.isfile(handoff_track):
        try:
            ht = None
            ht_abs = os.path.abspath(handoff_track)
            for cand in ordered_tracks:
                if os.path.abspath(cand.path) == ht_abs:
                    ht = cand
                    break
            if ht is None:
                from openaudio_engine import analyze_track_openaudio, load_mixxx_index

                ht = analyze_track_openaudio(handoff_track, load_mixxx_index(), load_analysis_cache())
            if ht is not None:
                ht = ensure_track_mix_windows(ht)
                rem_wall_sec = (float(ht.duration) - handoff_pos_sec) / max(0.5, handoff_rate_clamped)
                if rem_wall_sec >= 18.0:
                    handoff_active = True
                    remaining_tracks = [tr for tr in ordered_tracks if os.path.abspath(tr.path) != ht_abs]
                    ordered_tracks = [ht] + remaining_tracks
                    anchor_bpm = round(float(ht.bpm) * handoff_rate_clamped, 2) if ht.bpm > 0 else anchor_bpm
                else:
                    # Less than 18s left on manual track: let Auto-DJ start cleanly on a different track for JS crossfade
                    alt_tracks = [tr for tr in ordered_tracks if os.path.abspath(tr.path) != ht_abs]
                    if alt_tracks:
                        ordered_tracks = alt_tracks
        except Exception:
            handoff_active = False

    is_yt_block = bool(folder_path and os.path.basename(os.path.normpath(folder_path)).startswith("YT-Bloc-"))
    continuous = (requested_count is None) and (len(ordered_tracks) > 1 or is_yt_block)

    apertura_audio = None
    if concierto_mode:
        apertura_path = find_concierto_apertura_path()
        if apertura_path:
            try:
                apertura_audio = decode_audio_clip_normalized(apertura_path, target_lufs=-13.0)
            except Exception:
                apertura_audio = None

    session_id = uuid.uuid4().hex[:12]
    session_dir = os.path.join(MIX_BASE_TMP, session_id)
    os.makedirs(session_dir, exist_ok=True)

    # Lossless FLAC chunks eliminate per-part MP3 encoder padding & double-transcoding;
    # Android streams via /api/media/live_radio (single unbroken MP3 stream on Go side).
    audio_format = "flac"
    ext = "flac"

    # Generate an unguessable per-session token if Android streams via /api/media/mix
    mix_token = secrets.token_urlsafe(24)
    with open(os.path.join(session_dir, "mix_token.txt"), "w", encoding="utf-8") as f:
        f.write(mix_token)

    # Render Track 0 solo body immediately (~0.5s) after refining drum/no-vocal mix points
    analysis_cache = load_analysis_cache()
    t0 = ensure_track_mix_windows(ordered_tracks[0], want_short=short_mix_mode)
    t0_cached = analysis_cache.get(t0.path) or analysis_cache.get(os.path.abspath(t0.path), {})
    t0_user_cue_in = bool(t0_cached.get("user_cue_in", False))
    t0_user_cue_out = bool(t0_cached.get("user_cue_out", False))
    t0_pin_out = (mix_out_sec is not None) or t0_user_cue_out
    t0_rate = handoff_rate_clamped if handoff_active else 1.0
    audio0 = decode_full_track_stretched(
        t0.path,
        tempo_ratio=t0_rate,
        target_rms_db=-14.0,
        current_rms_db=t0.rms_db,
    )
    # Track 0 must always start from its true beginning (skipping only dead leading silence)
    # unless explicitly pinned from DJ Studio via start_mix_in_sec or mid-track live handoff.
    t0_start_in_sec = None
    if (not handoff_active) and (start_mix_in_sec is not None):
        try:
            t0_start_in_sec = max(0.0, float(start_mix_in_sec))
        except Exception:
            t0_start_in_sec = None

    if handoff_active:
        in_sample = max(0, min(len(audio0) - TARGET_SR * 10, int(round((handoff_pos_sec / t0_rate) * TARGET_SR))))
    elif t0_start_in_sec is not None:
        raw_start_samp = int(round((t0_start_in_sec / t0_rate) * TARGET_SR))
        if t0_start_in_sec > 0.5:
            snapped0 = snap_beat_sample(audio0, t0_start_in_sec / t0_rate, bpm_hint=float(t0.bpm or anchor_bpm) * t0_rate)
            if abs(snapped0 - raw_start_samp) <= int(0.45 * TARGET_SR):
                raw_start_samp = snapped0
        in_sample = max(0, min(max(0, len(audio0) - TARGET_SR * 10), raw_start_samp))
        fade_in_n = min(int(0.02 * TARGET_SR), len(audio0) - in_sample)
        if fade_in_n > 0:
            audio0[in_sample : in_sample + fade_in_n] *= np.linspace(0.0, 1.0, fade_in_n, dtype=np.float32)[:, None]
    else:
        in_sample = find_leading_silence_sample(audio0)
        # 20ms smooth fade-in at entry (skipped on live mid-track handoff so WebAudio crossfades flatly)
        fade_in_n = min(int(0.02 * TARGET_SR), len(audio0) - in_sample)
        if fade_in_n > 0:
            audio0[in_sample : in_sample + fade_in_n] *= np.linspace(0.0, 1.0, fade_in_n, dtype=np.float32)[:, None]

    if short_mix_mode and float(getattr(t0, "short_outro_start", 0.0) or 0.0) <= 0.0:
        try:
            short_st = find_short_mix_out_from_pcm(
                audio0,
                TARGET_SR,
                float(t0.bpm or anchor_bpm) * t0_rate,
                mix_in_sec=(in_sample / float(TARGET_SR)),
                normal_out_sec=float(t0.outro_start) / t0_rate,
            )
            t0.short_outro_start = round(float(short_st) * t0_rate, 3)
        except Exception:
            pass

    if len(ordered_tracks) > 1 or continuous:
        if mix_out_sec is not None:
            approx_out0_raw = float(mix_out_sec)
        elif short_mix_mode and float(getattr(t0, "short_outro_start", 0.0) or 0.0) > 0.0 and not t0_user_cue_out:
            approx_out0_raw = float(t0.short_outro_start)
            if handoff_active and handoff_pos_sec >= approx_out0_raw - 14.0:
                approx_out0_raw = min(float(t0.outro_start), max(approx_out0_raw, handoff_pos_sec + 18.0))
        elif t0_user_cue_out:
            out_key = "short_outro_start" if (short_mix_mode and t0_cached.get("short_outro_start")) else "outro_start"
            approx_out0_raw = float(t0_cached.get(out_key, t0.outro_start) or t0.outro_start)
        else:
            approx_out0_raw = float(t0.outro_start)
        approx_out0 = approx_out0_raw / t0_rate
        out_sample = snap_beat_sample(audio0, approx_out0)
        if t0_pin_out and abs(out_sample - int(round(approx_out0 * TARGET_SR))) > int(1.8 * TARGET_SR):
            out_sample = max(0, min(len(audio0) - 1, int(round(approx_out0 * TARGET_SR))))
        min_end = in_sample + TARGET_SR * (14 if handoff_active else 18)
        if (not handoff_active) and apertura_audio is not None:
            min_end = max(min_end, in_sample + int(15.5 * TARGET_SR) + len(apertura_audio))
        if t0_pin_out:
            tail_floor = 5.0 / t0_rate
            max_end = max(min_end, len(audio0) - int(round(TARGET_SR * tail_floor)))
            pre_min_end = min_end
        elif short_mix_mode and mix_out_sec is None:
            short_tail_floor = (14 if len(audio0) >= TARGET_SR * 160 else 11) / t0_rate
            max_end = max(min_end, len(audio0) - int(round(TARGET_SR * short_tail_floor)))
            max_end = min(max_end, int(round((approx_out0 + 14.0) * TARGET_SR)))
            pre_min_end = max(min_end, int(round((approx_out0 - 0.5) * TARGET_SR)))
        else:
            tail_floor = (20 if len(audio0) >= TARGET_SR * 180 else 13) / t0_rate
            max_end = max(in_sample + TARGET_SR * (14 if handoff_active else 18), len(audio0) - int(round(TARGET_SR * tail_floor)))
            pre_min_end = min_end
        min_end = min(min_end, max_end)
        pre_min_end = min(pre_min_end, max_end)
        out_sample = max(pre_min_end if (short_mix_mode and not t0_pin_out) else min_end, min(max_end, out_sample))

        prelistened_t1_in = None
        # During live Manual -> Auto handoff, skip synchronous pre-listening of Track 0->1 so part_000
        # returns in <2s inside the seamless handoff window; openaudio_mix_worker refines tail_000 in background.
        if (not handoff_active) and len(ordered_tracks) > 1 and (max_end - pre_min_end) >= TARGET_SR * 8:
            try:
                t1 = ensure_track_mix_windows(ordered_tracks[1], want_short=short_mix_mode)
                t1_cached = analysis_cache.get(t1.path) or analysis_cache.get(os.path.abspath(t1.path), {})
                t1_pin_in = (mix_in_sec is not None) or bool(t1_cached.get("user_cue_in", False))
                t1_approx_in = (
                    float(mix_in_sec)
                    if mix_in_sec is not None
                    else float(t1_cached.get("intro_trim", t1.intro_trim) if t1_cached.get("user_cue_in") else t1.intro_trim)
                )
                pre0 = prelisten_track_pair_background(
                    audio0,
                    approx_out_sec=approx_out0,
                    track_b_path=t1.path,
                    track_b_bpm=t1.bpm,
                    approx_in_sec=t1_approx_in,
                    playing_bpm=t0.bpm * t0_rate,
                    sr=TARGET_SR,
                    min_out_sec=pre_min_end / float(TARGET_SR),
                    max_out_sec=max_end / float(TARGET_SR),
                    short_mix=short_mix_mode,
                    pin_in=t1_pin_in,
                )
                if pre0.get("candidates_tested", 0) > 0:
                    if not t0_pin_out:
                        out_sample = max(pre_min_end, min(max_end, int(pre0["out_sample"])))
                    cand_t1 = float(pre0.get("in_sec_raw", t1_approx_in))
                    if t1_pin_in:
                        cand_t1 = max(max(0.0, t1_approx_in - 2.0), min(t1_approx_in + 2.5, cand_t1))
                    prelistened_t1_in = cand_t1
            except Exception:
                prelistened_t1_in = None

        tail0 = audio0[out_sample:]
        mix_cut_sec0 = 0.0
        if len(tail0) > TARGET_SR * 4:
            np.save(os.path.join(session_dir, "tail_000.npy"), tail0)
            mix_cut_sec0 = round(max(0, out_sample - in_sample) / float(TARGET_SR), 4)
            part0_audio = audio0[in_sample:] if studio_mode else audio0[in_sample:out_sample]
        else:
            part0_audio = audio0[in_sample:]
    else:
        prelistened_t1_in = None
        mix_cut_sec0 = 0.0
        part0_audio = audio0[in_sample:]

    # In Concierto Discoteque mode: after 10-15s of track 0, mix Apertura at 100% over 100% music bed (no ducking)
    apertura_offset_sec = None
    if (not handoff_active) and concierto_mode and apertura_audio is not None and len(part0_audio) > int(12.0 * TARGET_SR):
        if len(part0_audio) > len(apertura_audio) + int(12.5 * TARGET_SR):
            ap_start = find_best_jingle_spot_in_body(
                part0_audio,
                len(apertura_audio),
                min_offset_sec=10.5,
                sr=TARGET_SR,
                max_offset_sec=14.5,
            )
        else:
            ap_start = max(
                int(5.0 * TARGET_SR),
                min(int(12.0 * TARGET_SR), max(0, len(part0_audio) - len(apertura_audio) - TARGET_SR)),
            )
        apertura_offset_sec = round(ap_start / float(TARGET_SR), 2)
        part0_audio = overlay_jingle_with_ducking(
            part0_audio,
            apertura_audio,
            start_sample=ap_start,
            music_duck_gain=1.00,
            jingle_gain=1.00,
        )

    eff_t0_bpm = round(float(t0.bpm) * t0_rate, 2) if t0.bpm > 0 else 0.0
    eff_t0_out = (
        round((out_sample / float(TARGET_SR)) * t0_rate, 2)
        if (short_mix_mode and len(ordered_tracks) > 1)
        else round(float(t0.outro_start), 2)
    )
    first_chunk_path = os.path.join(session_dir, f"part_000.{ext}")
    write_audio_chunk(part0_audio, first_chunk_path, audio_format=audio_format)
    part0_meta = {
        "index": 0,
        "title": t0.title,
        "artist": t0.artist,
        "path": t0.path,
        "bpm": eff_t0_bpm,
        "camelot": t0.camelot,
        "key": t0.key_name,
        "duration": round(float(t0.duration), 2),
        "chunk_duration_sec": round(len(part0_audio) / float(TARGET_SR), 4),
        "mix_cut_sec": mix_cut_sec0,
        "transition_sec": 0.0,
        "transition_note": "handoff" if handoff_active else "solo",
        "pace": "handoff" if handoff_active else ("short" if short_mix_mode else "solo"),
        "short_mix": bool(short_mix_mode),
        "intro_trim": 0.0,
        "chunk_intro_sec": 0.0,
        "start_trim_sec": round((in_sample / float(TARGET_SR)) * t0_rate, 4) if (not handoff_active) else 0.0,
        "apertura_sec": apertura_offset_sec,
        "outro_start": eff_t0_out,
        "handoff_sec": round((in_sample / float(TARGET_SR)) * t0_rate, 4) if handoff_active else 0.0,
        "handoff_rate": round(float(t0_rate), 4) if handoff_active else 1.0,
    }
    with open(os.path.join(session_dir, "part_000.meta.json"), "w", encoding="utf-8") as mf:
        json.dump(part0_meta, mf, ensure_ascii=False)
    with open(first_chunk_path + ".ready", "w", encoding="utf-8") as rf:
        rf.write("ok")

    tracks_meta = []
    for i, tr in enumerate(ordered_tracks):
        tr_c = analysis_cache.get(tr.path) or analysis_cache.get(os.path.abspath(tr.path), {})
        pin_in = bool(tr_c.get("user_cue_in", False))
        pin_out = bool(tr_c.get("user_cue_out", False))
        intro_v = float(tr_c.get("intro_trim", tr.intro_trim)) if (pin_in and tr_c.get("intro_trim") is not None) else tr.intro_trim
        tm = {
            "index": i + 1,
            "path": tr.path,
            "title": tr.title,
            "artist": tr.artist,
            "duration": tr.duration,
            "bpm": eff_t0_bpm if (i == 0 and handoff_active and eff_t0_bpm > 0) else tr.bpm,
            "camelot": tr.camelot,
            "key": tr.key_name,
            "energy": tr.energy,
            "rms_db": tr.rms_db,
            "intro_trim": intro_v,
            "outro_start": tr.outro_start,
            "short_outro_start": float(getattr(tr, "short_outro_start", 0.0) or 0.0),
            "pin_mix_in": pin_in,
            "pin_mix_out": pin_out,
        }
        if i == 1 and prelistened_t1_in is not None and not pin_in:
            tm["prelistened_in_sec"] = prelistened_t1_in
        tracks_meta.append(tm)

    out_mode = "concierto_discoteque" if concierto_mode else ("short_mix" if short_mix_mode else mode)
    plan = {
        "session_id": session_id,
        "session_dir": session_dir,
        "mode": out_mode,
        "concierto_discoteque": concierto_mode,
        "curated_concierto": bool(curated_concierto),
        "prefer_bpm_min": CONCIERTO_TARGET_BPM_MIN if curated_concierto else 0.0,
        "prefer_bpm_max": CONCIERTO_TARGET_BPM_MAX if curated_concierto else 0.0,
        "prefer_best_mix": bool(use_best_mix),
        "strict_bpm_match": bool(use_strict_compat),
        "short_mix": short_mix_mode,
        "studio_mode": bool(studio_mode),
        "continuous": continuous,
        "requested_track_count": requested_count,
        "folder_path": folder_path or "",
        "folder_paths": curated_folders if curated_concierto else [],
        "folder_label": folder_label,
        "anchor_bpm": anchor_bpm,
        "audio_format": audio_format,
        "transition_type": transition_type or "auto",
        "effect": effect or "auto",
        "mix_in_sec": mix_in_sec,
        "mix_out_sec": mix_out_sec,
        "director_url": str(director_url or os.environ.get("PIXEL_DIRECTOR_URL", "") or ""),
        "tracks": tracks_meta,
    }
    with open(os.path.join(session_dir, "plan.json"), "w", encoding="utf-8") as f:
        json.dump(plan, f, ensure_ascii=False, indent=2)

    queue_snapshot = {
        "rendered_max_idx": 0,
        "discoteque": bool(concierto_mode),
        "short_mix": bool(short_mix_mode),
        "tracks": [
            {
                **tm,
                "forced": False,
                "transition_note": "solo" if i == 0 else "",
            }
            for i, tm in enumerate(tracks_meta)
        ],
    }
    with open(os.path.join(session_dir, "queue.json"), "w", encoding="utf-8") as qf:
        json.dump(queue_snapshot, qf, ensure_ascii=False, indent=2)
    with open(os.path.join(session_dir, "discoteque.txt"), "w", encoding="utf-8") as df:
        df.write("1" if concierto_mode else "0")
    with open(os.path.join(session_dir, "short_mix.txt"), "w", encoding="utf-8") as sf:
        sf.write("1" if short_mix_mode else "0")
    with open(os.path.join(session_dir, "consumed_pos.txt"), "w", encoding="utf-8") as cf:
        cf.write("0")

    # Log Track 0 start point into session worker.log for full observability
    worker_log_path = os.path.join(session_dir, "worker.log")
    try:
        with open(worker_log_path, "a", encoding="utf-8") as wlog_init:
            wlog_init.write(
                f"[openaudio-run] track 0 ({(t0.title or '')[:28]}) mix_in={in_sample/TARGET_SR:.2f}s (start_arg={start_mix_in_sec}, cached_intro={t0.intro_trim:.2f}s, user_cue_in={t0_user_cue_in}, handoff={handoff_active})\n"
            )
    except Exception:
        pass

    # Launch detached background worker to render beatmatched transitions ahead of playback
    worker_script = os.path.join(SCRIPT_DIR, "openaudio_mix_worker.py")
    if len(ordered_tracks) > 1 or continuous:
        worker_args = [VENV_PYTHON if os.path.exists(VENV_PYTHON) else sys.executable, worker_script, session_dir]
        if android_mode or studio_mode:
            worker_args.append("--live-stream")
        wlog = open(worker_log_path, "a", encoding="utf-8")
        subprocess.Popen(
            worker_args,
            cwd=SCRIPT_DIR,
            stdin=subprocess.DEVNULL,
            stdout=wlog,
            stderr=wlog,
            close_fds=True,
            start_new_session=True,
        )
        wlog.close()

    announcement = "" if concierto_mode else format_announcement(
        mode, folder_label, anchor_bpm, ordered_tracks, continuous=continuous, short_mix=short_mix_mode
    )

    return {
        "status": "ok",
        "mode": out_mode,
        "continuous": continuous,
        "folder_label": folder_label,
        "session_id": session_id,
        "session_dir": session_dir,
        "mix_token": mix_token,
        "first_chunk": first_chunk_path,
        "anchor_bpm": anchor_bpm,
        "track_count": len(ordered_tracks),
        "tracks": tracks_meta,
        "announcement": announcement,
    }


def launch_direct_mpv(result: dict) -> None:
    """Starts mpv directly in standalone CLI mode and links ipc_socket.txt to the worker."""
    try:
        subprocess.run(["pkill", "-f", f"input-ipc-server={DIRECT_IPC_SOCKET}"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    except Exception:
        pass
    if os.path.exists(DIRECT_IPC_SOCKET):
        try:
            os.remove(DIRECT_IPC_SOCKET)
        except OSError:
            pass

    cmd = [
        "mpv",
        "--no-video",
        "--no-terminal",
        "--ao=pipewire",
        "--gapless-audio=yes",
        f"--input-ipc-server={DIRECT_IPC_SOCKET}",
        result["first_chunk"],
    ]
    subprocess.Popen(
        cmd,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        close_fds=True,
        start_new_session=True,
    )

    # Wait briefly for mpv socket creation, then notify worker
    for _ in range(30):
        if os.path.exists(DIRECT_IPC_SOCKET):
            break
        time.sleep(0.1)
    with open(os.path.join(result["session_dir"], "ipc_socket.txt"), "w", encoding="utf-8") as f:
        f.write(DIRECT_IPC_SOCKET)


def _parse_cli_tokens(args: list) -> dict:
    """Parses Go's flat CLI arg string, structured flags, or JSON payload."""
    # Go's ExecuteSkill passes a single string; split safely if flags/JSON are present
    tokens = []
    if len(args) == 1 and args[0].lstrip().startswith("{"):
        tokens = [args[0].strip()]
    elif len(args) == 1 and "--" in args[0]:
        import shlex

        try:
            tokens = shlex.split(args[0])
        except ValueError:
            tokens = args[0].split()
    else:
        tokens = list(args)

    cfg = {
        "json_mode": False,
        "android_mode": False,
        "studio_mode": False,
        "transition_type": "auto",
        "effect": "auto",
        "mix_in_sec": None,
        "mix_out_sec": None,
        "explicit_folder": "",
        "explicit_start_track": "",
        "max_tracks": None,
        "handoff_track": "",
        "handoff_sec": 0.0,
        "handoff_rate": 1.0,
        "short_mix": False,
        "start_mix_in_sec": None,
        "director_url": "",
        "render_test": None,
        "out_path": "/tmp/openaudio_transition_test.flac",
        "query": "",
    }

    if len(tokens) == 1 and tokens[0].startswith("{"):
        try:
            data = json.loads(tokens[0])
            if isinstance(data, dict):
                cfg["json_mode"] = bool(data.get("json", True))
                cfg["android_mode"] = bool(data.get("android", False))
                cfg["studio_mode"] = bool(data.get("studio", False))
                cfg["transition_type"] = str(data.get("transition_type", "auto"))
                cfg["effect"] = str(data.get("effect", "auto"))
                cfg["mix_in_sec"] = data.get("mix_in_sec")
                cfg["mix_out_sec"] = data.get("mix_out_sec")
                cfg["explicit_folder"] = str(data.get("folder", "") or "")
                cfg["explicit_start_track"] = str(data.get("start_track", "") or "")
                mt = data.get("max_tracks", data.get("tracks"))
                if mt is not None:
                    cfg["max_tracks"] = int(mt)
                cfg["handoff_track"] = str(data.get("handoff_track", "") or "")
                cfg["handoff_sec"] = float(data.get("handoff_sec") or 0.0)
                cfg["handoff_rate"] = float(data.get("handoff_rate") or 1.0)
                cfg["short_mix"] = bool(data.get("short_mix", False))
                cfg["start_mix_in_sec"] = data.get("start_mix_in_sec")
                cfg["director_url"] = str(data.get("director_url", "") or "")
                cfg["query"] = str(data.get("query", "") or "")
                return cfg
        except Exception:
            pass

    rest = []
    i = 0
    while i < len(tokens):
        tok = tokens[i]
        if tok == "--json":
            cfg["json_mode"] = True
        elif tok == "--android":
            cfg["android_mode"] = True
        elif tok == "--studio":
            cfg["studio_mode"] = True
        elif tok == "--short-mix":
            cfg["short_mix"] = True
        elif tok in ("--max-tracks", "--tracks") and i + 1 < len(tokens):
            cfg["max_tracks"] = int(tokens[i + 1])
            i += 1
        elif tok == "--transition-type" and i + 1 < len(tokens):
            cfg["transition_type"] = tokens[i + 1]
            i += 1
        elif tok == "--effect" and i + 1 < len(tokens):
            cfg["effect"] = tokens[i + 1]
            i += 1
        elif tok == "--mix-in-sec" and i + 1 < len(tokens):
            cfg["mix_in_sec"] = float(tokens[i + 1])
            i += 1
        elif tok == "--mix-out-sec" and i + 1 < len(tokens):
            cfg["mix_out_sec"] = float(tokens[i + 1])
            i += 1
        elif tok == "--director-url" and i + 1 < len(tokens):
            cfg["director_url"] = tokens[i + 1]
            i += 1
        elif tok == "--out" and i + 1 < len(tokens):
            cfg["out_path"] = tokens[i + 1]
            i += 1
        elif tok == "--render-transition-test" and i + 2 < len(tokens):
            cfg["render_test"] = (tokens[i + 1], tokens[i + 2])
            i += 2
        else:
            rest.append(tok)
        i += 1

    cfg["query"] = " ".join(rest).strip()
    if cfg["transition_type"] == "auto" and cfg["query"]:
        q_low = cfg["query"].lower()
        if "stem_echo_out" in q_low or "stem echo out" in q_low or "echo vocal" in q_low or "écho vocal" in q_low:
            cfg["transition_type"] = "stem_echo_out"
        elif "loop_tease" in q_low or "loop tease" in q_low:
            cfg["transition_type"] = "loop_tease"
        elif "creative_layer" in q_low or "creative layer" in q_low:
            cfg["transition_type"] = "creative_layer"
    if cfg["transition_type"] not in SUPPORTED_TRANSITION_MODES:
        cfg["transition_type"] = "auto"
    return cfg


def main():
    cfg = _parse_cli_tokens(sys.argv[1:])
    json_mode = cfg["json_mode"]

    try:
        if cfg["render_test"] is not None:
            tr_a, tr_b = cfg["render_test"]
            res = render_transition_between_files(
                tr_a,
                tr_b,
                out_path=cfg["out_path"],
                transition_type=cfg["transition_type"] if cfg["transition_type"] != "auto" else "drop_in",
                effect=cfg["effect"] if cfg["effect"] != "auto" else "jet_flanger",
                mix_out_sec=cfg["mix_out_sec"],
                mix_in_sec=cfg["mix_in_sec"],
            )
            print(json.dumps(res, ensure_ascii=False, indent=2))
            return

        result = build_and_start_mix(
            cfg["query"],
            json_mode=json_mode,
            android_mode=cfg["android_mode"],
            studio_mode=cfg["studio_mode"],
            transition_type=cfg["transition_type"],
            effect=cfg["effect"],
            mix_in_sec=cfg["mix_in_sec"],
            mix_out_sec=cfg["mix_out_sec"],
            explicit_folder=cfg["explicit_folder"],
            explicit_start_track=cfg["explicit_start_track"],
            max_tracks=cfg["max_tracks"],
            handoff_track=cfg["handoff_track"],
            handoff_sec=cfg["handoff_sec"],
            handoff_rate=cfg["handoff_rate"],
            short_mix=cfg["short_mix"],
            start_mix_in_sec=cfg["start_mix_in_sec"],
            director_url=cfg["director_url"],
        )
        if json_mode:
            print(json.dumps(result, ensure_ascii=False))
            return

        launch_direct_mpv(result)
        lines = [
            f"🎧 **Mix OpenAudio Pro DJ lancé** ({result['folder_label']} — ~{int(round(result['anchor_bpm']))} BPM)",
            "",
        ]
        for tr in result["tracks"]:
            artist_part = f"{tr['artist']} - " if tr["artist"] else ""
            lines.append(f"  {tr['index']}. {artist_part}{tr['title']}  *({tr['bpm']:.1f} BPM • {tr['camelot']})*")
        lines.append("")
        lines.append("✨ Enchaînements beatmatchés avec **Rubberband Master Tempo** et **Bass-Swap EQ** en cours via `mpv` (gapless).")
        print("\n".join(lines))
    except Exception as e:
        if json_mode:
            print(json.dumps({"status": "error", "error": str(e)}, ensure_ascii=False))
        else:
            print(f"❌ Erreur Mix OpenAudio : {e}")
        sys.exit(1)


if __name__ == "__main__":
    main()

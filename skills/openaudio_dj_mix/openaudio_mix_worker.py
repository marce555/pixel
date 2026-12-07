#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Background progressive mixer worker for OpenAudio Pro DJ Mix.
Renders beatmatched, Rubberband time-stretched, Bass-Swap EQ transitions
and appends each seamless FLAC chunk to the live mpv IPC socket.
"""

import json
import os
import random
import shutil
import socket
import subprocess
import sys
import time
import traceback

import numpy as np

from openaudio_engine import (
    BPM_PRECISION_VER,
    CONCIERTO_TARGET_BPM_MAX,
    CONCIERTO_TARGET_BPM_MIN,
    SUPPORTED_TRANSITION_MODES,
    TARGET_SR,
    BackgroundPreListener,
    StemSeparationLookahead,
    TrackInfo,
    analyze_track_openaudio,
    apply_midtrack_jet_flourish,
    assess_adaptive_transition_pace,
    assess_rhythmic_mix_suitability,
    camelot_distance,
    choose_dynamic_effect,
    choose_transition_mode,
    collect_concierto_singels,
    compute_stretch_ratio,
    consult_pixel_director,
    decode_audio_clip_normalized,
    decode_full_track_stretched,
    decode_pcm_segment,
    ensure_track_mix_windows,
    estimate_out_tail_bpm,
    estimate_precise_bpm_from_pcm,
    estimate_track_bpm_multiwindow,
    extract_transition_telemetry,
    find_best_jingle_spot_in_body,
    find_short_mix_out_from_pcm,
    load_analysis_cache,
    load_mixxx_index,
    overlay_jingle_with_ducking,
    pick_next_continuous_track,
    prelisten_track_pair_background,
    rank_candidates_for_director,
    refine_cue_pair_on_tail,
    render_echo_drop_it_transition,
    render_transition_with_effect,
    resolve_concierto_discoteque_folders,
    resolve_music_folder,
    save_analysis_cache,
    select_pro_dj_set,
    snap_beat_sample,
    unclamped_bpm_ratio,
    write_audio_chunk,
)


_IPC_REQ_ID = 0


def mpv_ipc_call(sock_path: str, cmd_obj: dict, timeout_sec: float = 2.5):
    global _IPC_REQ_ID
    _IPC_REQ_ID += 1
    req_id = _IPC_REQ_ID
    payload = dict(cmd_obj)
    payload["request_id"] = req_id

    client = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    client.settimeout(timeout_sec)
    try:
        client.connect(sock_path)
        client.sendall((json.dumps(payload) + "\n").encode("utf-8"))
        buf = ""
        deadline = time.time() + timeout_sec
        while time.time() < deadline:
            chunk = client.recv(4096).decode("utf-8", errors="ignore")
            if not chunk:
                break
            buf += chunk
            while "\n" in buf:
                line, buf = buf.split("\n", 1)
                line = line.strip()
                if not line:
                    continue
                try:
                    msg = json.loads(line)
                except ValueError:
                    continue
                if isinstance(msg, dict) and msg.get("request_id") == req_id:
                    return msg
                # Ignore unsolicited async mpv events ({"event": ...})
        return {"error": "no_response"}
    finally:
        try:
            client.close()
        except Exception:
            pass


def is_mpv_ipc_alive(sock_path: str) -> bool:
    if not sock_path or not os.path.exists(sock_path):
        return False
    try:
        res = mpv_ipc_call(sock_path, {"command": ["get_property", "pid"]})
        return res.get("error") == "success" and isinstance(res.get("data"), int)
    except (FileNotFoundError, ConnectionRefusedError, OSError):
        return False


def wait_for_ipc_socket(session_dir: str, timeout_sec: float = 45.0) -> str:
    ipc_file = os.path.join(session_dir, "ipc_socket.txt")
    deadline = time.time() + timeout_sec
    while time.time() < deadline:
        if os.path.exists(ipc_file):
            with open(ipc_file, "r", encoding="utf-8") as f:
                sock_path = f.read().strip()
            if sock_path and os.path.exists(sock_path):
                return sock_path
        time.sleep(0.25)
    return ""


def atomic_write_json(path: str, data: dict) -> None:
    tmp = path + ".tmp"
    try:
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(data, f, ensure_ascii=False, indent=2)
        os.replace(tmp, path)
    except Exception:
        pass


def write_queue_snapshot(
    session_dir: str,
    tracks: list,
    rendered_max_idx: int,
    discoteque: bool,
    short_mix: bool = False,
) -> None:
    items = []
    for i, t in enumerate(tracks):
        items.append({
            "index": i + 1,
            "path": t.get("path", ""),
            "title": t.get("title", ""),
            "artist": t.get("artist", ""),
            "bpm": round(float(t.get("bpm", 0.0)), 2),
            "camelot": t.get("camelot", ""),
            "key": t.get("key", ""),
            "duration": round(float(t.get("duration", 0.0)), 2),
            "intro_trim": round(float(t.get("intro_trim", 0.0)), 2),
            "outro_start": round(float(t.get("short_outro_start", 0.0) or t.get("outro_start", 0.0)) if short_mix else float(t.get("outro_start", 0.0)), 2),
            "short_outro_start": round(float(t.get("short_outro_start", 0.0) or 0.0), 2),
            "forced": bool(t.get("forced", False)),
            "transition_note": t.get("transition_note", "solo" if i == 0 else ""),
            "dj_rationale": str(t.get("dj_rationale", "") or ""),
            "director_source": str(t.get("director_source", "") or ""),
        })
    atomic_write_json(
        os.path.join(session_dir, "queue.json"),
        {
            "rendered_max_idx": int(rendered_max_idx),
            "discoteque": bool(discoteque),
            "short_mix": bool(short_mix),
            "tracks": items,
        },
    )


def load_override_track_dict(track_path: str, index_num: int, fallback_bpm: float = 120.0, want_short: bool = False) -> dict | None:
    if not track_path or not os.path.exists(track_path):
        return None
    try:
        mixxx_idx = load_mixxx_index()
        cache = load_analysis_cache()
        info = analyze_track_openaudio(track_path, mixxx_idx, cache)
        if not info:
            return None
        info = ensure_track_mix_windows(info, want_short=want_short)
        cached = cache.get(info.path) or cache.get(track_path) or cache.get(os.path.abspath(track_path), {})
        pin_in = bool(cached.get("user_cue_in", False))
        pin_out = bool(cached.get("user_cue_out", False))
        intro_v = float(cached["intro_trim"]) if (pin_in and cached.get("intro_trim") is not None) else float(info.intro_trim)
        return {
            "index": index_num,
            "path": info.path,
            "title": info.title,
            "artist": info.artist,
            "duration": float(info.duration),
            "bpm": float(info.bpm or fallback_bpm),
            "camelot": info.camelot,
            "key": info.key_name,
            "energy": float(info.energy),
            "rms_db": float(info.rms_db),
            "intro_trim": intro_v,
            "outro_start": float(info.outro_start),
            "short_outro_start": float(getattr(info, "short_outro_start", 0.0) or 0.0),
            "pin_mix_in": pin_in,
            "pin_mix_out": pin_out,
            "forced": True,
        }
    except Exception:
        return None


def _resolve_in_sample(audio_i: np.ndarray, intro_sec: float, playing_bpm: float, pinned: bool) -> int:
    exact = max(0, min(max(0, len(audio_i) - 1), int(round(max(0.0, intro_sec) * TARGET_SR))))
    snapped = snap_beat_sample(audio_i, max(0.0, intro_sec), bpm_hint=playing_bpm)
    if pinned and abs(snapped - exact) > int(1.80 * TARGET_SR):
        return exact
    return snapped


def decode_pcm_slice(chunk_path: str, start_sec: float, max_dur_sec: float = 24.0) -> np.ndarray:
    try:
        import soundfile as sf

        with sf.SoundFile(chunk_path, "r") as f:
            if int(f.samplerate) == TARGET_SR:
                start_samp = max(0, min(len(f), int(round(max(0.0, float(start_sec)) * TARGET_SR))))
                need_samp = max(1, int(round(max(4.0, float(max_dur_sec)) * TARGET_SR)))
                f.seek(start_samp)
                arr = f.read(need_samp, dtype="float32", always_2d=True)
                if arr.shape[1] == 1:
                    arr = np.repeat(arr, 2, axis=1)
                elif arr.shape[1] > 2:
                    arr = arr[:, :2]
                return arr.copy()
    except Exception:
        pass
    cmd = [
        "ffmpeg", "-y", "-v", "error",
        "-ss", f"{max(0.0, float(start_sec)):.4f}",
        "-t", f"{max(4.0, float(max_dur_sec)):.4f}",
        "-i", chunk_path,
        "-f", "f32le", "-acodec", "pcm_f32le", "-ac", "2", "-ar", str(TARGET_SR),
        "pipe:1",
    ]
    res = subprocess.run(cmd, capture_output=True, check=False)
    if res.returncode != 0 or not res.stdout:
        return np.zeros((0, 2), dtype=np.float32)
    arr = np.frombuffer(res.stdout, dtype=np.float32)
    usable = (len(arr) // 2) * 2
    return arr[:usable].reshape(-1, 2).copy()


def remove_future_rendered_from(session_dir: str, start_idx: int, ext: str, max_idx: int = 500) -> None:
    for k in range(start_idx, max_idx):
        removed = False
        for p in (
            os.path.join(session_dir, f"part_{k:03d}.{ext}"),
            os.path.join(session_dir, f"part_{k:03d}.{ext}.ready"),
            os.path.join(session_dir, f"part_{k:03d}.meta.json"),
            os.path.join(session_dir, f"tail_{k:03d}.npy"),
        ):
            if os.path.exists(p):
                try:
                    os.remove(p)
                    removed = True
                except OSError:
                    pass
        if not removed and k > start_idx + 4:
            break


def trim_mpv_playlist_from(sock_path: str, start_idx: int) -> None:
    if not sock_path or not os.path.exists(sock_path):
        return
    try:
        res = mpv_ipc_call(sock_path, {"command": ["get_property", "playlist-count"]}, timeout_sec=1.5)
        if res.get("error") == "success" and isinstance(res.get("data"), int):
            count = int(res["data"])
            for k in range(count - 1, max(0, start_idx) - 1, -1):
                mpv_ipc_call(sock_path, {"command": ["playlist-remove", k]}, timeout_sec=1.5)
    except Exception:
        pass


def _track_dict_to_director_summary(t: dict, curr_camelot: str = "", index_override: int = 0) -> dict:
    p = str(t.get("path", "") or "")
    cam = str(t.get("camelot", "") or "")
    return {
        "index": int(index_override or t.get("index", 0) or 0),
        "path": p,
        "title": str(t.get("title", "") or ""),
        "artist": str(t.get("artist", "") or ""),
        "folder": os.path.basename(os.path.dirname(p)) if p else "",
        "bpm": round(float(t.get("bpm", 0.0) or 0.0), 2),
        "camelot": cam,
        "key": str(t.get("key", "") or ""),
        "camelot_score": int(camelot_distance(curr_camelot, cam)) if (curr_camelot and cam) else 0,
        "energy": round(float(t.get("energy", 0.5) or 0.5), 3),
        "rms_db": round(float(t.get("rms_db", -14.0) or -14.0), 2),
        "duration": round(float(t.get("duration", 0.0) or 0.0), 2),
        "intro_trim": round(float(t.get("intro_trim", 0.0) or 0.0), 2),
        "outro_start": round(float(t.get("outro_start", 0.0) or 0.0), 2),
        "short_outro_start": round(float(t.get("short_outro_start", 0.0) or 0.0), 2),
        "openaudio_score": round(float(t.get("openaudio_score", 60.0) or 60.0), 2),
        "forced": bool(t.get("forced", False)),
    }


def main():
    if len(sys.argv) < 2:
        return
    session_dir = sys.argv[1]
    batch_mode = "--batch" in sys.argv[2:]
    live_stream = "--live-stream" in sys.argv[2:]
    resume_mode = "--resume" in sys.argv[2:]
    plan_path = os.path.join(session_dir, "plan.json")
    if not os.path.exists(plan_path):
        return

    pid_file = os.path.join(session_dir, "worker.pid")
    try:
        with open(pid_file, "w", encoding="utf-8") as pf:
            pf.write(str(os.getpid()))
    except Exception:
        pass

    with open(plan_path, "r", encoding="utf-8") as f:
        plan = json.load(f)

    session_id = str(plan.get("session_id", "") or os.path.basename(os.path.normpath(session_dir)))
    explicit_director_url = str(plan.get("director_url", "") or os.environ.get("PIXEL_DIRECTOR_URL", "") or "").strip()
    director_url = explicit_director_url
    if (not director_url) and (not batch_mode):
        director_url = "http://127.0.0.1:8080/api/dj/director/decide"
    director_backoff_until = 0.0
    tracks = plan.get("tracks", [])
    anchor_bpm = float(plan.get("anchor_bpm", 120.0))
    audio_format = plan.get("audio_format", "flac")
    ext = "mp3" if audio_format == "mp3" else "flac"
    concierto_mode = bool(plan.get("concierto_discoteque", False))
    curated_concierto = bool(plan.get("curated_concierto", False))
    prefer_best_mix = bool(plan.get("prefer_best_mix", True)) or curated_concierto
    strict_bpm_match = bool(plan.get("strict_bpm_match", True)) or curated_concierto
    p_bpm_min = float(plan.get("prefer_bpm_min", 120.0 if curated_concierto else 0.0) or 0.0)
    p_bpm_max = float(plan.get("prefer_bpm_max", 125.0 if curated_concierto else 0.0) or 0.0)
    prefer_bpm_range = (p_bpm_min, p_bpm_max) if (p_bpm_min > 0.0 and p_bpm_max >= p_bpm_min) else None
    short_mix_mode = bool(plan.get("short_mix", False))
    studio_mode = bool(plan.get("studio_mode", False))
    continuous = bool(plan.get("continuous", False)) and (not batch_mode)
    folder_path = str(plan.get("folder_path", "") or "")
    folder_paths = [str(p) for p in (plan.get("folder_paths") or []) if p]
    transition_pref = str(plan.get("transition_type", "auto") or "auto").lower()
    effect_pref = str(plan.get("effect", "auto") or "auto").lower()
    mix_in_override = plan.get("mix_in_sec")
    mix_out_override = plan.get("mix_out_sec")
    singels = collect_concierto_singels() if concierto_mode else []
    last_singel = None
    prev_energy = float(tracks[0].get("energy", 0.5)) if tracks else 0.5

    stop_file = os.path.join(session_dir, "stop.txt")
    consumed_file = os.path.join(session_dir, "consumed_pos.txt")
    done_file = os.path.join(session_dir, "done.txt")

    if len(tracks) <= 1 and not continuous:
        if live_stream:
            try:
                with open(done_file, "w", encoding="utf-8") as df:
                    df.write("done")
            except Exception:
                pass
        return

    sock_path = ""
    if (not batch_mode) and (not live_stream):
        sock_path = wait_for_ipc_socket(session_dir, timeout_sec=60.0)
        if not sock_path:
            return
        # Give mpv 0.4s to finish opening part_000
        time.sleep(0.4)

    last_mode = None
    last_decoded_cache = {"key": None, "audio": None}
    current_bpm = float(tracks[0].get("bpm", anchor_bpm))
    current_anchor = current_bpm
    played_paths = [str(tracks[0].get("path", ""))] if tracks and tracks[0].get("path") else []
    cleanup_idx = 0
    idx = 1
    rendered_max_idx = 0
    if resume_mode:
        q_path = os.path.join(session_dir, "queue.json")
        if os.path.exists(q_path):
            try:
                with open(q_path, "r", encoding="utf-8") as qf:
                    q_snap = json.load(qf)
                if isinstance(q_snap, dict) and isinstance(q_snap.get("tracks"), list) and len(q_snap["tracks"]) >= len(tracks):
                    tracks = q_snap["tracks"]
            except Exception:
                pass
        max_ready = 0
        for k in range(0, 1000):
            rdy = os.path.join(session_dir, f"part_{k:03d}.{ext}.ready")
            tail_p = os.path.join(session_dir, f"tail_{k:03d}.npy")
            if os.path.exists(rdy) and os.path.exists(tail_p):
                max_ready = k
            elif k > max_ready + 3:
                break
        if os.path.exists(os.path.join(session_dir, f"tail_{max_ready:03d}.npy")):
            rendered_max_idx = max_ready
            idx = max_ready + 1
            m_last = os.path.join(session_dir, f"part_{max_ready:03d}.meta.json")
            if os.path.exists(m_last):
                try:
                    with open(m_last, "r", encoding="utf-8") as mf:
                        md = json.load(mf)
                    if md.get("bpm"):
                        current_bpm = float(md["bpm"])
                except Exception:
                    pass
            played_paths = [str(t.get("path", "")) for t in tracks[:idx] if t.get("path")]
            print(f"[openaudio-worker] Resumed cleanly at idx={idx} (bpm={current_bpm:.1f}, tail_{max_ready:03d}.npy)", flush=True)
    one_shot_transition_pref = None
    pending_mix_now_ack = None
    mpv_alive = True
    live_start_ts = time.time()
    stem_lookahead = StemSeparationLookahead()
    pre_listener = BackgroundPreListener()
    if stem_lookahead.backend:
        print(f"[openaudio-worker] Lookahead stem separator ready: {stem_lookahead.backend}", flush=True)

    override_file = os.path.join(session_dir, "override_next.json")
    mix_now_file = os.path.join(session_dir, "mix_now.json")
    folder_switch_file = os.path.join(session_dir, "folder_switch.json")
    mode_rerender_file = os.path.join(session_dir, "mode_rerender.json")
    disc_file = os.path.join(session_dir, "discoteque.txt")
    short_mix_file = os.path.join(session_dir, "short_mix.txt")
    directive_file = os.path.join(session_dir, "director_directive.json")
    telemetry_file = os.path.join(session_dir, "director_telemetry.json")

    def read_director_directive() -> dict:
        if os.path.exists(directive_file):
            try:
                with open(directive_file, "r", encoding="utf-8") as dfp:
                    d = json.load(dfp)
                if isinstance(d, dict):
                    return d
            except Exception:
                pass
        return {}

    def call_pixel_director(payload: dict) -> dict | None:
        nonlocal director_backoff_until
        if not director_url:
            return None
        now_t = time.time()
        if now_t < director_backoff_until:
            return None
        t_out = 7.5 if explicit_director_url else 3.5
        dec = consult_pixel_director(director_url, payload, timeout_sec=t_out)
        if dec is None:
            director_backoff_until = now_t + (4.0 if explicit_director_url else 15.0)
        else:
            director_backoff_until = 0.0
        return dec

    def select_next_track_with_director(curr_meta: dict, step_idx: int) -> dict | None:
        cands = rank_candidates_for_director(
            curr_meta=curr_meta,
            folder_path=folder_path,
            played_paths=played_paths,
            anchor_bpm=current_anchor,
            max_candidates=14,
            top_k=6,
            curated_folders=folder_paths or None,
            prefer_bpm_range=prefer_bpm_range,
            strict_bpm_match=strict_bpm_match,
        )
        if not cands:
            return pick_next_continuous_track(
                curr_meta=curr_meta,
                folder_path=folder_path,
                played_paths=played_paths,
                anchor_bpm=current_anchor,
                max_candidates=12,
                curated_folders=folder_paths or None,
                prefer_bpm_range=prefer_bpm_range,
                strict_bpm_match=strict_bpm_match,
            )

        curr_cam = str(curr_meta.get("camelot", "") or "")
        recent_summaries = [
            _track_dict_to_director_summary(rt, curr_camelot=curr_cam)
            for rt in tracks[max(0, step_idx - 5) : max(0, step_idx - 1)]
        ]
        dec = call_pixel_director({
            "stage": "pick_track",
            "session_id": session_id,
            "transition_index": step_idx,
            "anchor_bpm": round(float(current_anchor), 2),
            "current_bpm": round(float(current_bpm), 2),
            "short_mix": bool(short_mix_mode),
            "concierto": bool(concierto_mode),
            "studio_mode": bool(studio_mode),
            "last_mode": str(last_mode or ""),
            "curr_track": _track_dict_to_director_summary(curr_meta),
            "candidates": cands,
            "recent_tracks": recent_summaries,
            "directive": read_director_directive(),
        })
        chosen = None
        if dec:
            want_p = str(dec.get("chosen_track_path", "") or "").strip()
            for c in cands:
                if want_p and (c["path"] == want_p or os.path.basename(c["path"]) == os.path.basename(want_p)):
                    chosen = dict(c)
                    break
            if chosen is None:
                ci = dec.get("chosen_index")
                if isinstance(ci, int) and 0 <= ci < len(cands):
                    chosen = dict(cands[ci])
            if chosen is not None:
                chosen["dj_rationale"] = str(dec.get("dj_rationale", "") or "")
                chosen["director_source"] = str(dec.get("source", "pixel_expert") or "pixel_expert")
        if chosen is None:
            top_limit = 4 if prefer_bpm_range is not None else 3
            top_margin = 12.0 if prefer_bpm_range is not None else 10.0
            top_pool = [c for c in cands[:top_limit] if c.get("openaudio_score", 0.0) >= cands[0].get("openaudio_score", 0.0) - top_margin]
            chosen = dict(random.choice(top_pool) if top_pool else cands[0])
        return chosen

    def read_pos_and_disc():
        nonlocal concierto_mode, short_mix_mode, singels, prefer_best_mix
        p = 0
        if os.path.exists(consumed_file):
            try:
                with open(consumed_file, "r", encoding="utf-8") as cf:
                    p = int(cf.read().strip() or "0")
            except Exception:
                p = 0
        mode_changed = False
        if os.path.exists(disc_file):
            try:
                with open(disc_file, "r", encoding="utf-8") as df:
                    want_d = df.read().strip() in ("1", "true", "yes")
                if want_d != concierto_mode:
                    concierto_mode = want_d
                    if concierto_mode and not singels:
                        singels = collect_concierto_singels()
                    prefer_best_mix = bool(curated_concierto or studio_mode or concierto_mode)
                    mode_changed = True
            except Exception:
                pass
        if os.path.exists(short_mix_file):
            try:
                with open(short_mix_file, "r", encoding="utf-8") as sf:
                    want_s = sf.read().strip() in ("1", "true", "yes")
                if want_s != short_mix_mode:
                    short_mix_mode = want_s
                    mode_changed = True
            except Exception:
                pass
        if mode_changed:
            write_queue_snapshot(session_dir, tracks, rendered_max_idx, concierto_mode, short_mix=short_mix_mode)
        return p

    def process_live_commands(cur_pos: int) -> bool:
        nonlocal tracks, idx, rendered_max_idx, played_paths, transition_pref, concierto_mode, curated_concierto, prefer_best_mix, strict_bpm_match, prefer_bpm_range, folder_paths, short_mix_mode, singels, one_shot_transition_pref, pending_mix_now_ack, folder_path, continuous
        woke_urgent = False
        if os.path.exists(mode_rerender_file):
            try:
                with open(mode_rerender_file, "r", encoding="utf-8") as mrf:
                    mr = json.load(mrf)
                os.remove(mode_rerender_file)
                if mr.get("short_mix") is not None:
                    short_mix_mode = bool(mr.get("short_mix"))
                t_idx = max(cur_pos + 1, int(mr.get("target_idx", cur_pos + 1)))
                if t_idx <= rendered_max_idx:
                    remove_future_rendered_from(session_dir, t_idx, ext)
                    trim_mpv_playlist_from(sock_path, t_idx)
                    idx = min(idx, t_idx)
                    rendered_max_idx = min(rendered_max_idx, t_idx - 1)
                    played_paths = [str(t.get("path", "")) for t in tracks[:idx] if t.get("path")]
                    write_queue_snapshot(session_dir, tracks, rendered_max_idx, concierto_mode, short_mix=short_mix_mode)
                    print(f"[openaudio-worker] Dynamic short_mix={short_mix_mode} -> rerender from idx={t_idx}", flush=True)
                    woke_urgent = True
            except Exception as e:
                print(f"[openaudio-worker] mode_rerender error: {e}", flush=True)
        if os.path.exists(folder_switch_file):
            try:
                with open(folder_switch_file, "r", encoding="utf-8") as ff:
                    fs = json.load(ff)
                os.remove(folder_switch_file)
                req_id = fs.get("req_id", "")
                t_idx = max(cur_pos + 1, int(fs.get("target_idx", cur_pos + 1)))
                new_hint = str(fs.get("folder", "") or "").strip()
                fs_trans = str(fs.get("transition_type", "") or "").strip().lower()
                if fs_trans:
                    transition_pref = fs_trans

                if new_hint:
                    resolved = resolve_music_folder(new_hint)
                    if not resolved:
                        atomic_write_json(
                            os.path.join(session_dir, "folder_switch_done.json"),
                            {"req_id": req_id, "status": "error", "error": f"Dossier '{new_hint}' introuvable"},
                        )
                        return woke_urgent
                else:
                    resolved = None

                next_cur_folders = []
                next_curated = False
                if (not resolved) and concierto_mode:
                    next_cur_folders = resolve_concierto_discoteque_folders()
                    next_curated = bool(next_cur_folders)
                next_bpm_range = (CONCIERTO_TARGET_BPM_MIN, CONCIERTO_TARGET_BPM_MAX) if next_curated else None
                next_strict = True

                _, new_label, picked, _ = select_pro_dj_set(
                    resolved,
                    max_tracks=8,
                    curated_folders=next_cur_folders if next_curated else None,
                    prefer_bpm_range=next_bpm_range,
                    strict_bpm_match=next_strict,
                )
                played_set = set(played_paths)
                filtered = [tr_item for tr_item in picked if tr_item.path not in played_set]
                if not filtered:
                    filtered = list(picked)

                new_dicts = []
                for k_off, tr_item in enumerate(filtered):
                    tr_d = {
                        "index": t_idx + k_off + 1,
                        "path": tr_item.path,
                        "title": tr_item.title,
                        "artist": tr_item.artist,
                        "duration": float(tr_item.duration),
                        "bpm": float(tr_item.bpm or current_bpm),
                        "camelot": tr_item.camelot,
                        "key": tr_item.key_name,
                        "energy": float(tr_item.energy),
                        "rms_db": float(tr_item.rms_db),
                        "intro_trim": float(tr_item.intro_trim),
                        "outro_start": float(tr_item.outro_start),
                        "short_outro_start": float(getattr(tr_item, "short_outro_start", 0.0) or 0.0),
                        "forced": False,
                    }
                    new_dicts.append(tr_d)

                if new_dicts:
                    folder_path = resolved or ""
                    folder_paths = next_cur_folders if next_curated else []
                    curated_concierto = next_curated
                    strict_bpm_match = next_strict
                    prefer_best_mix = bool(next_curated or studio_mode or concierto_mode)
                    prefer_bpm_range = next_bpm_range
                    continuous = True
                    if os.path.exists(done_file):
                        try:
                            os.remove(done_file)
                        except OSError:
                            pass
                    tracks = tracks[:t_idx] + new_dicts
                    remove_future_rendered_from(session_dir, t_idx, ext)
                    trim_mpv_playlist_from(sock_path, t_idx)
                    idx = min(idx, t_idx)
                    rendered_max_idx = min(rendered_max_idx, t_idx - 1)
                    played_paths = [str(t.get("path", "")) for t in tracks[:idx] if t.get("path")]
                    write_queue_snapshot(session_dir, tracks, rendered_max_idx, concierto_mode, short_mix=short_mix_mode)
                    atomic_write_json(
                        os.path.join(session_dir, "folder_switch_done.json"),
                        {"req_id": req_id, "status": "ok", "folder_label": new_label},
                    )
                    print(f"[openaudio-worker] Dynamic folder switch -> '{new_label}' starting at track idx={t_idx}", flush=True)
                    woke_urgent = True
                else:
                    atomic_write_json(
                        os.path.join(session_dir, "folder_switch_done.json"),
                        {"req_id": req_id, "status": "error", "error": "Aucune piste disponible dans ce dossier"},
                    )
            except Exception as e:
                print(f"[openaudio-worker] folder_switch error: {e}", flush=True)

        if os.path.exists(override_file):
            try:
                with open(override_file, "r", encoding="utf-8") as of:
                    ov = json.load(of)
                os.remove(override_file)
                t_idx = int(ov.get("target_idx", cur_pos + 1))
                t_path = str(ov.get("track_path", "") or "")
                ov_trans = str(ov.get("transition_type", "") or "").strip().lower()
                if ov_trans:
                    transition_pref = ov_trans
                if ov.get("concierto") is not None:
                    concierto_mode = bool(ov.get("concierto"))
                    if concierto_mode and not singels:
                        singels = collect_concierto_singels()
                if ov.get("short_mix") is not None:
                    short_mix_mode = bool(ov.get("short_mix"))
                forced_tr = load_override_track_dict(t_path, t_idx + 1, fallback_bpm=current_bpm, want_short=short_mix_mode)
                if forced_tr and t_idx > cur_pos:
                    if ov.get("mix_in_sec") is not None:
                        mi_ov = max(0.0, float(ov.get("mix_in_sec") or 0.0))
                        forced_tr["intro_trim"] = mi_ov
                        forced_tr["prelistened_in_sec"] = mi_ov
                        forced_tr["pin_mix_in"] = True
                    if ov.get("mix_out_sec") is not None:
                        mo_ov = max(15.0, float(ov.get("mix_out_sec") or 0.0))
                        if short_mix_mode:
                            forced_tr["short_outro_start"] = mo_ov
                        else:
                            forced_tr["outro_start"] = mo_ov
                        forced_tr["pin_mix_out"] = True
                    same_path = (
                        t_idx < len(tracks)
                        and tracks[t_idx].get("path")
                        and os.path.abspath(str(tracks[t_idx]["path"])) == os.path.abspath(str(forced_tr["path"]))
                    )
                    if same_path:
                        tracks = tracks[:t_idx] + [forced_tr] + tracks[t_idx + 1 :]
                    elif t_idx < len(tracks):
                        tracks = tracks[:t_idx] + [forced_tr]
                    else:
                        tracks.append(forced_tr)
                        t_idx = len(tracks) - 1
                    remove_future_rendered_from(session_dir, t_idx, ext)
                    trim_mpv_playlist_from(sock_path, t_idx)
                    idx = min(idx, t_idx)
                    rendered_max_idx = min(rendered_max_idx, t_idx - 1)
                    played_paths = [str(t.get("path", "")) for t in tracks[:idx] if t.get("path")]
                    write_queue_snapshot(session_dir, tracks, rendered_max_idx, concierto_mode, short_mix=short_mix_mode)
                    woke_urgent = True
                atomic_write_json(
                    os.path.join(session_dir, "override_done.json"),
                    {"req_id": ov.get("req_id", ""), "target_idx": t_idx, "status": "ok" if forced_tr else "error"},
                )
            except Exception as e:
                print(f"[openaudio-worker] override_next error: {e}", flush=True)

        if os.path.exists(mix_now_file):
            try:
                with open(mix_now_file, "r", encoding="utf-8") as mf:
                    mn = json.load(mf)
                os.remove(mix_now_file)
                from_idx = int(mn.get("from_idx", cur_pos))
                cut_sec = float(mn.get("cut_sec", 0.0))
                t_path = str(mn.get("track_path", "") or "")
                mn_trans = str(mn.get("transition_type", "") or "").strip().lower()
                if mn.get("concierto") is not None:
                    concierto_mode = bool(mn.get("concierto"))
                    if concierto_mode and not singels:
                        singels = collect_concierto_singels()
                if mn.get("short_mix") is not None:
                    short_mix_mode = bool(mn.get("short_mix"))
                src_chunk = os.path.join(session_dir, f"part_{from_idx:03d}.{ext}")
                next_tr = None
                mn_tail = decode_pcm_slice(src_chunk, cut_sec, max_dur_sec=22.0) if os.path.exists(src_chunk) else np.zeros((0, 2), dtype=np.float32)
                orig_tail_path = os.path.join(session_dir, f"tail_{from_idx:03d}.npy")
                if len(mn_tail) < TARGET_SR * 18 and os.path.exists(orig_tail_path):
                    try:
                        extra_tail = np.load(orig_tail_path)
                        if len(extra_tail) > 0:
                            need = TARGET_SR * 22 - len(mn_tail)
                            if need > 0:
                                mn_tail = np.vstack([mn_tail, extra_tail[:need]]) if len(mn_tail) > 0 else extra_tail[:TARGET_SR * 22]
                    except Exception:
                        pass
                if len(mn_tail) >= TARGET_SR * 4:
                    next_i = from_idx + 1
                    prev_tr = dict(tracks[next_i]) if next_i < len(tracks) else None
                    if t_path:
                        next_tr = load_override_track_dict(t_path, next_i + 1, fallback_bpm=current_bpm, want_short=short_mix_mode)
                        if next_tr and prev_tr and prev_tr.get("path") and os.path.abspath(str(prev_tr["path"])) == os.path.abspath(str(next_tr["path"])):
                            if prev_tr.get("pin_mix_in") and not next_tr.get("pin_mix_in"):
                                next_tr["pin_mix_in"] = True
                                next_tr["intro_trim"] = float(prev_tr.get("intro_trim", next_tr.get("intro_trim", 0.0)))
                                next_tr.pop("prelistened_in_sec", None)
                            if prev_tr.get("pin_mix_out") and not next_tr.get("pin_mix_out"):
                                next_tr["pin_mix_out"] = True
                                next_tr["outro_start"] = float(prev_tr.get("outro_start", next_tr.get("outro_start", 180.0)))
                                if float(prev_tr.get("short_outro_start", 0.0) or 0.0) > 0.0:
                                    next_tr["short_outro_start"] = float(prev_tr["short_outro_start"])
                    elif prev_tr is not None:
                        next_tr = prev_tr
                    else:
                        next_tr = pick_next_continuous_track(
                            curr_meta=tracks[from_idx] if from_idx < len(tracks) else {},
                            folder_path=folder_path,
                            played_paths=played_paths,
                            anchor_bpm=current_anchor,
                            max_candidates=12,
                        )
                    if next_tr:
                        if mn.get("mix_in_sec") is not None:
                            mi_mn = max(0.0, float(mn.get("mix_in_sec") or 0.0))
                            next_tr["intro_trim"] = mi_mn
                            next_tr["pin_mix_in"] = True
                            next_tr.pop("prelistened_in_sec", None)
                        if mn.get("mix_out_sec") is not None:
                            mo_mn = max(15.0, float(mn.get("mix_out_sec") or 0.0))
                            if short_mix_mode:
                                next_tr["short_outro_start"] = mo_mn
                            else:
                                next_tr["outro_start"] = mo_mn
                            next_tr["pin_mix_out"] = True
                        next_tr["index"] = next_i + 1
                        # Back up original tail_XXX.npy so Phase 2 can re-slice exact actual_cut_sec after Track B decodes
                        mn_orig_backup = os.path.join(session_dir, "mix_now_orig_tail.npy")
                        if os.path.exists(orig_tail_path):
                            try:
                                shutil.copyfile(orig_tail_path, mn_orig_backup)
                            except Exception:
                                pass
                        remove_future_rendered_from(session_dir, next_i, ext)
                        np.save(os.path.join(session_dir, f"tail_{from_idx:03d}.npy"), mn_tail)
                        tracks = tracks[:next_i] + [next_tr]
                        idx = next_i
                        rendered_max_idx = min(rendered_max_idx, from_idx)
                        played_paths = [str(t.get("path", "")) for t in tracks[:idx] if t.get("path")]
                        if mn_trans:
                            one_shot_transition_pref = mn_trans
                        pending_mix_now_ack = {
                            "req_id": mn.get("req_id", ""),
                            "next_idx": next_i,
                            "cut_sec": cut_sec,
                            "src_chunk": src_chunk,
                            "orig_tail_backup": mn_orig_backup if os.path.exists(mn_orig_backup) else "",
                            "base_elapsed": mn.get("base_elapsed"),
                            "chunk_duration": mn.get("chunk_duration"),
                            "go_recv_unix": mn.get("go_recv_unix"),
                            "pin_cut": bool(mn.get("pin_cut", False)),
                            "status": "ok",
                        }
                        write_queue_snapshot(session_dir, tracks, rendered_max_idx, concierto_mode, short_mix=short_mix_mode)
                        woke_urgent = True
                if not woke_urgent:
                    atomic_write_json(
                        os.path.join(session_dir, "mix_now_done.json"),
                        {"req_id": mn.get("req_id", ""), "status": "error", "error": "Segment source trop court pour mix immédiat"},
                    )
            except Exception as e:
                print(f"[openaudio-worker] mix_now error: {e}", flush=True)
        return woke_urgent

    while True:
        if not batch_mode:
            cur_p = read_pos_and_disc()
            process_live_commands(cur_p)

        if batch_mode and idx >= min(len(tracks), 6):
            break
        if not continuous and idx >= len(tracks):
            break

        if live_stream:
            # Keep 1 chunk rendered ahead of current playback so queue overrides stay responsive
            while True:
                if os.path.exists(stop_file) or not os.path.isdir(session_dir):
                    print(f"[openaudio-worker] Stop signal detected (stop_file={os.path.exists(stop_file)}, dir={os.path.isdir(session_dir)}) at idx={idx}", flush=True)
                    mpv_alive = False
                    break
                pos = read_pos_and_disc()
                if process_live_commands(pos):
                    if (idx - pos) <= 1 or pending_mix_now_ack is not None:
                        break
                if (not os.path.exists(consumed_file)) and (idx - 0) > 2 and (time.time() - live_start_ts) > 180.0:
                    # Client never connected within 3 minutes
                    print("[openaudio-worker] Client never consumed chunks within 180s; exiting.", flush=True)
                    mpv_alive = False
                    break
                while cleanup_idx <= pos - 2:
                    old_chunk = os.path.join(session_dir, f"part_{cleanup_idx:03d}.{ext}")
                    old_meta = os.path.join(session_dir, f"part_{cleanup_idx:03d}.meta.json")
                    old_tail = os.path.join(session_dir, f"tail_{cleanup_idx:03d}.npy")
                    for p_rm in (old_chunk, old_chunk + ".ready", old_meta, old_tail):
                        if os.path.exists(p_rm):
                            try:
                                os.remove(p_rm)
                            except OSError:
                                pass
                    cleanup_idx += 1
                if (idx - pos) <= 1 or pending_mix_now_ack is not None:
                    break
                time.sleep(0.35)
            if not mpv_alive:
                break
        elif not batch_mode:
            if not os.path.exists(sock_path):
                mpv_alive = False
                break

            # Backpressure: stay at most 1-2 tracks ahead of playback, poll live Pixel DJ commands, and clean up old played chunks
            consec_ipc_err = 0
            while os.path.exists(sock_path):
                if os.path.exists(stop_file) or not os.path.isdir(session_dir):
                    mpv_alive = False
                    break
                try:
                    res = mpv_ipc_call(sock_path, {"command": ["get_property", "playlist-pos"]})
                    if res.get("error") == "success" and isinstance(res.get("data"), int):
                        consec_ipc_err = 0
                        pos = res["data"]
                        try:
                            with open(consumed_file, "w", encoding="utf-8") as cf:
                                cf.write(str(pos))
                        except Exception:
                            pass
                        read_pos_and_disc()
                        if process_live_commands(pos):
                            if (idx - pos) <= 1:
                                break
                        while cleanup_idx <= pos - 2:
                            old_chunk = os.path.join(session_dir, f"part_{cleanup_idx:03d}.{ext}")
                            old_tail = os.path.join(session_dir, f"tail_{cleanup_idx:03d}.npy")
                            for p_rm in (old_chunk, old_chunk + ".ready", old_tail):
                                if os.path.exists(p_rm):
                                    try:
                                        os.remove(p_rm)
                                    except OSError:
                                        pass
                            cleanup_idx += 1
                        if (idx - pos) <= 1:
                            break
                    elif not is_mpv_ipc_alive(sock_path):
                        mpv_alive = False
                        break
                except (FileNotFoundError, ConnectionRefusedError):
                    mpv_alive = False
                    break
                except Exception as e:
                    consec_ipc_err += 1
                    if consec_ipc_err >= 5 and not is_mpv_ipc_alive(sock_path):
                        print(f"[openaudio-worker] mpv IPC gone during wait: {e}", flush=True)
                        mpv_alive = False
                        break
                time.sleep(0.8)
            if not mpv_alive:
                break

        if idx >= len(tracks):
            if not continuous:
                break
            prev_meta = tracks[-1] if tracks else {}
            is_yt_block = bool(folder_path and os.path.basename(os.path.normpath(folder_path)).startswith("YT-Bloc-"))
            next_tr = select_next_track_with_director(prev_meta, idx)
            if not next_tr and is_yt_block:
                for _ in range(12):
                    if os.path.exists(stop_file) or not os.path.isdir(session_dir):
                        break
                    time.sleep(2.5)
                    next_tr = select_next_track_with_director(prev_meta, idx)
                    if next_tr:
                        break
            if not next_tr:
                print("[openaudio-worker] No further eligible track found; ending continuous mix.", flush=True)
                break
            next_tr["index"] = len(tracks) + 1
            tracks.append(next_tr)
            print(
                f"[openaudio-worker] Continuous queue +{next_tr['index']}: {next_tr.get('artist','')} - {next_tr.get('title','')} ({next_tr.get('bpm',0):.1f} BPM, {next_tr.get('camelot','')})",
                flush=True,
            )

        tail_path = os.path.join(session_dir, f"tail_{idx - 1:03d}.npy")
        if not os.path.exists(tail_path):
            print(f"[openaudio-worker] Missing tail file {os.path.basename(tail_path)} at idx={idx}; stopping.", flush=True)
            break

        try:
            out_tail = np.load(tail_path)
            if batch_mode:
                os.remove(tail_path)
        except Exception:
            break

        tr = tracks[idx]
        if tr.get("path"):
            played_paths.append(str(tr["path"]))
        if idx + 1 < len(tracks) and tracks[idx + 1].get("path"):
            pre_listener.schedule_intro_preload(str(tracks[idx + 1]["path"]), duration_sec=64.0)
        try:
            st = os.stat(tr["path"])
            full_cache = load_analysis_cache()
            hpss_cached = full_cache.get(tr["path"], {})
            # Upgrade legacy quantized / single-window BPMs (bpm_ver < 3) via unbiased multi-window scan
            if st.st_size >= 100_000 and int(hpss_cached.get("bpm_ver", 0) or 0) < BPM_PRECISION_VER:
                try:
                    dur_est = float(tr.get("duration", 180.0) or 180.0)
                    prec_bpm = estimate_track_bpm_multiwindow(tr["path"], dur_est, sr=22050)
                    if prec_bpm > 0:
                        tr["bpm"] = prec_bpm
                        if tr["path"] in full_cache:
                            full_cache[tr["path"]]["bpm"] = prec_bpm
                            full_cache[tr["path"]]["bpm_ver"] = BPM_PRECISION_VER
                            save_analysis_cache(full_cache)
                            hpss_cached = full_cache[tr["path"]]
                except Exception:
                    pass
            cached_hpss_ok = (
                bool(hpss_cached.get("hpss_done", False))
                and int(hpss_cached.get("hpss_ver", 0)) >= 10
                and float(hpss_cached.get("mtime", 0.0)) == float(st.st_mtime)
                and int(hpss_cached.get("size", 0)) == int(st.st_size)
            )
            cached_short_ok = cached_hpss_ok and int(hpss_cached.get("hpss_ver", 0)) >= 10
            refined = ensure_track_mix_windows(TrackInfo(
                path=tr["path"],
                title=tr.get("title", ""),
                artist=tr.get("artist", ""),
                duration=float(tr.get("duration", 0.0)),
                bpm=float(tr.get("bpm", anchor_bpm)),
                camelot=tr.get("camelot", ""),
                key_name=tr.get("key", ""),
                energy=float(tr.get("energy", 0.5)),
                rms_db=float(tr.get("rms_db", -14.0)),
                intro_trim=float(hpss_cached.get("intro_trim", tr.get("intro_trim", 0.0)) if cached_hpss_ok else tr.get("intro_trim", 0.0)),
                outro_start=float(hpss_cached.get("outro_start", tr.get("outro_start", 180.0)) if cached_hpss_ok else tr.get("outro_start", 180.0)),
                mtime=float(st.st_mtime),
                size=int(st.st_size),
                hpss_done=cached_hpss_ok,
                hpss_ver=int(hpss_cached.get("hpss_ver", 0)) if cached_hpss_ok else 0,
                short_outro_start=float(hpss_cached.get("short_outro_start", 0.0)) if cached_short_ok else 0.0,
            ))
            if hpss_cached.get("user_cue_in") and hpss_cached.get("intro_trim") is not None:
                cached_in_val = float(hpss_cached["intro_trim"])
                if not tr.get("pin_mix_in") or abs(cached_in_val - float(tr.get("intro_trim", 0.0))) > 0.05:
                    tr.pop("prelistened_in_sec", None)
                tr["pin_mix_in"] = True
                tr["intro_trim"] = cached_in_val
            elif not tr.get("pin_mix_in"):
                tr["intro_trim"] = refined.intro_trim
            if hpss_cached.get("user_cue_out"):
                tr["pin_mix_out"] = True
                if hpss_cached.get("outro_start"):
                    tr["outro_start"] = float(hpss_cached["outro_start"])
                if hpss_cached.get("short_outro_start"):
                    tr["short_outro_start"] = float(hpss_cached["short_outro_start"])
            elif not tr.get("pin_mix_out"):
                tr["outro_start"] = refined.outro_start
                if float(getattr(refined, "short_outro_start", 0.0) or 0.0) > 0.0:
                    tr["short_outro_start"] = float(refined.short_outro_start)
        except Exception:
            pass
        is_pinned_in = (mix_in_override is not None) or bool(tr.get("pin_mix_in"))
        raw_intro = (
            float(mix_in_override)
            if mix_in_override is not None
            else float(tr.get("prelistened_in_sec", tr.get("intro_trim", 0.0)))
        )
        tr_bpm = float(tr.get("bpm", current_bpm))
        est_out = estimate_out_tail_bpm(out_tail, current_bpm)
        # Match the actual physical tempo of out_tail (already frozen PCM on disk);
        # estimate_out_tail_bpm only deviates from current_bpm when >=10 steady kicks (cv<=0.055) are verified.
        target_bpm = round(max(current_anchor * 0.945, min(current_anchor * 1.055, est_out)), 2)

        # Probe Track B's actual Mix-In window before stretching so variable-tempo analog Re-Edits
        # (e.g. intro at 122.48 BPM vs body at 120.49 BPM) lock at 0.00 BPM error on the first pass.
        effective_in_bpm = tr_bpm
        try:
            if tr.get("path") and os.path.exists(tr["path"]) and os.path.getsize(tr["path"]) >= 100_000:
                y_in_probe = decode_pcm_segment(
                    tr["path"],
                    start_sec=max(0.0, raw_intro),
                    duration_sec=28.0,
                    sr=22050,
                    channels=1,
                )
                if len(y_in_probe) >= 22050 * 8:
                    local_in_bpm = estimate_out_tail_bpm(y_in_probe, tr_bpm, sr=22050)
                    if 0.0025 <= abs(local_in_bpm - tr_bpm) / max(tr_bpm, 1.0) <= 0.050:
                        effective_in_bpm = local_in_bpm
        except Exception:
            pass

        raw_ratio = unclamped_bpm_ratio(effective_in_bpm, target_bpm)
        max_beatmatch_diff = 0.065 if strict_bpm_match else 0.08
        direct_diff = abs((target_bpm / effective_in_bpm) - 1.0) if effective_in_bpm > 0 else 1.0
        too_wide_for_beatmatch = (
            (direct_diff > max_beatmatch_diff)
            if (strict_bpm_match and effective_in_bpm > 0)
            else (abs(raw_ratio - 1.0) > max_beatmatch_diff)
        )
        if too_wide_for_beatmatch:
            # Avoid forcing extreme stretching: keep Track 2 at natural tempo and hand off via vinyl_brake / Echo Drop-It
            ratio = 1.0
            playing_bpm = effective_in_bpm
        else:
            ratio = compute_stretch_ratio(effective_in_bpm, target_bpm)
            playing_bpm = target_bpm
        try:
            cache_k = (tr["path"], round(float(ratio), 4))
            if last_decoded_cache.get("key") == cache_k and last_decoded_cache.get("audio") is not None:
                audio_i = last_decoded_cache["audio"].copy()
            else:
                audio_i = decode_full_track_stretched(
                    tr["path"],
                    tempo_ratio=ratio,
                    target_rms_db=-14.0,
                    current_rms_db=float(tr.get("rms_db", -14.0)),
                )
                last_decoded_cache = {"key": cache_k, "audio": audio_i}
        except Exception:
            if pending_mix_now_ack and pending_mix_now_ack.get("next_idx") == idx:
                pending_mix_now_ack["next_idx"] = idx + 1
            np.save(os.path.join(session_dir, f"tail_{idx:03d}.npy"), out_tail)
            idx += 1
            continue

        if len(audio_i) < TARGET_SR * 20:
            if pending_mix_now_ack and pending_mix_now_ack.get("next_idx") == idx:
                pending_mix_now_ack["next_idx"] = idx + 1
            np.save(os.path.join(session_dir, f"tail_{idx:03d}.npy"), out_tail)
            idx += 1
            continue

        intro_sec = raw_intro / max(ratio, 0.5)
        in_sample = _resolve_in_sample(audio_i, intro_sec, playing_bpm, pinned=is_pinned_in)

        # Verify actual decoded intro BPM against target_bpm (>0.32% / ~0.38 BPM) when steady kick pulses are verified
        if not too_wide_for_beatmatch and len(audio_i) - in_sample >= TARGET_SR * 16:
            actual_in_bpm = estimate_out_tail_bpm(
                audio_i[in_sample : min(len(audio_i), in_sample + TARGET_SR * 32)],
                playing_bpm,
            )
            if abs(actual_in_bpm - playing_bpm) / max(playing_bpm, 1.0) > 0.0032:
                corrected_ratio = ratio * (playing_bpm / max(actual_in_bpm, 60.0))
                try:
                    if abs(corrected_ratio - 1.0) <= 0.08:
                        ratio = corrected_ratio
                        audio_i = decode_full_track_stretched(
                            tr["path"],
                            tempo_ratio=ratio,
                            target_rms_db=-14.0,
                            current_rms_db=float(tr.get("rms_db", -14.0)),
                        )
                        intro_sec = raw_intro / max(ratio, 0.5)
                        in_sample = _resolve_in_sample(audio_i, intro_sec, playing_bpm, pinned=is_pinned_in)
                    else:
                        too_wide_for_beatmatch = True
                        prev_ratio = ratio
                        ratio = 1.0
                        playing_bpm = round(actual_in_bpm / max(prev_ratio, 0.5), 2)
                        audio_i = decode_full_track_stretched(
                            tr["path"],
                            tempo_ratio=1.0,
                            target_rms_db=-14.0,
                            current_rms_db=float(tr.get("rms_db", -14.0)),
                        )
                        in_sample = _resolve_in_sample(audio_i, raw_intro, playing_bpm, pinned=is_pinned_in)
                except Exception:
                    pass

        # Choose transition type ('drop_in', 'crossfade', 'stem_echo_out', 'loop_tease', 'creative_layer', 'echo_drop_in') & DSP effect
        if pending_mix_now_ack and pending_mix_now_ack.get("next_idx") == idx:
            # Re-anchor cut_sec AFTER Track B decoding/stretching so handoff arrives in the future with 0 overshoot!
            base_el = pending_mix_now_ack.get("base_elapsed")
            go_recv = pending_mix_now_ack.get("go_recv_unix")
            chunk_dur = float(pending_mix_now_ack.get("chunk_duration") or 0.0)
            src_ch = str(pending_mix_now_ack.get("src_chunk") or "")
            if base_el is not None and go_recv is not None and src_ch and os.path.exists(src_ch):
                min_live_cut = float(base_el) + max(0.0, time.time() - float(go_recv)) + 5.2
                if pending_mix_now_ack.get("pin_cut"):
                    actual_cut = max(float(pending_mix_now_ack.get("cut_sec") or 0.0), min_live_cut)
                else:
                    actual_cut = min_live_cut
                if chunk_dur > 4.0:
                    actual_cut = min(chunk_dur - 1.2, actual_cut)
                actual_cut = max(0.8, actual_cut)
                fresh_tail = decode_pcm_slice(src_ch, actual_cut, max_dur_sec=22.0)
                bk_tail = str(pending_mix_now_ack.get("orig_tail_backup") or "")
                if len(fresh_tail) < TARGET_SR * 18 and bk_tail and os.path.exists(bk_tail):
                    try:
                        ex = np.load(bk_tail)
                        if len(ex) > 0:
                            need = TARGET_SR * 22 - len(fresh_tail)
                            if need > 0:
                                fresh_tail = np.vstack([fresh_tail, ex[:need]]) if len(fresh_tail) > 0 else ex[:TARGET_SR * 22]
                    except Exception:
                        pass
                if bk_tail and os.path.exists(bk_tail):
                    try:
                        os.remove(bk_tail)
                    except OSError:
                        pass
                if len(fresh_tail) >= TARGET_SR * 4:
                    out_tail = fresh_tail
                    pending_mix_now_ack["cut_sec"] = round(actual_cut, 4)

        out_preroll = np.zeros((0, 2), dtype=np.float32)
        dj_rationale = str(tr.get("dj_rationale", "") or "")
        director_source = str(tr.get("director_source", "") or "")
        allow_jingle_flag = True
        allow_midtrack_flanger_flag = True
        if len(out_tail) >= TARGET_SR * 2 and (len(audio_i) - in_sample) > TARGET_SR * 15:
            work_tail = out_tail
            refine_info = {}
            prev_pinned_out = (idx > 0 and idx - 1 < len(tracks) and bool(tracks[idx - 1].get("pin_mix_out")))
            if (not too_wide_for_beatmatch) and len(out_tail) >= TARGET_SR * 14:
                try:
                    shift_cap = 1.6 if (pending_mix_now_ack is not None or prev_pinned_out) else (4.0 if is_pinned_in else 8.0)
                    in_back = 2.0 if is_pinned_in else 3.0
                    in_fwd = 2.5 if is_pinned_in else 6.0
                    out_shift, refined_in, refine_info = refine_cue_pair_on_tail(
                        out_tail,
                        audio_i,
                        in_sample,
                        anchor_bpm=target_bpm,
                        max_out_shift_sec=shift_cap,
                        max_in_back_sec=in_back,
                        max_in_fwd_sec=in_fwd,
                    )
                    if out_shift > 0 and (len(out_tail) - out_shift) >= TARGET_SR * 10:
                        out_preroll = out_tail[:out_shift]
                        work_tail = out_tail[out_shift:]
                    if refined_in != in_sample and 0 <= refined_in < len(audio_i) - TARGET_SR * 15:
                        in_sample = refined_in
                    if refine_info.get("candidates_tested", 0) > 0 and refine_info.get("score", 0.0) > refine_info.get("baseline_score", 0.0) + 0.12:
                        print(
                            f"[openaudio-worker] Pré-écoute fine lock: +out={len(out_preroll)/TARGET_SR:.2f}s in={in_sample/TARGET_SR:.2f}s (score={refine_info['score']:.2f} > {refine_info['baseline_score']:.2f})",
                            flush=True,
                        )
                except Exception:
                    work_tail = out_tail

            stem_pair = stem_lookahead.collect_stems(f"tail_{idx - 1:03d}")
            if len(out_preroll) > 0 and stem_pair is not None and len(stem_pair[0]) > len(out_preroll):
                stem_pair = (stem_pair[0][len(out_preroll):], stem_pair[1][len(out_preroll):])

            prev_tr_meta = tracks[idx - 1] if (idx > 0 and idx - 1 < len(tracks)) else {}
            cur_energy = float(tr.get("energy", 0.5))
            telemetry, out_beats, in_beats = extract_transition_telemetry(
                work_tail,
                audio_i,
                in_sample,
                anchor_bpm=target_bpm,
                transition_index=idx,
                last_mode=last_mode,
                tempo_ratio=ratio,
                too_wide_for_beatmatch=too_wide_for_beatmatch,
                short_mix=short_mix_mode,
                prefer_best_mix=prefer_best_mix,
                curr_camelot=str(prev_tr_meta.get("camelot", "") or ""),
                next_camelot=str(tr.get("camelot", "") or ""),
                curr_energy=prev_energy,
                next_energy=cur_energy,
                refine_info=refine_info,
                sr=TARGET_SR,
            )

            director_dec = None
            if director_url:
                director_dec = call_pixel_director({
                    "stage": "transition",
                    "session_id": session_id,
                    "transition_index": idx,
                    "anchor_bpm": round(float(current_anchor), 2),
                    "current_bpm": round(float(target_bpm), 2),
                    "short_mix": bool(short_mix_mode),
                    "concierto": bool(concierto_mode),
                    "studio_mode": bool(studio_mode),
                    "last_mode": str(last_mode or ""),
                    "curr_track": _track_dict_to_director_summary(prev_tr_meta),
                    "next_track": _track_dict_to_director_summary(tr, curr_camelot=str(prev_tr_meta.get("camelot", "") or "")),
                    "telemetry": telemetry,
                    "directive": read_director_directive(),
                })

            if director_dec and (not is_pinned_in):
                bar_off = int(director_dec.get("in_bar_offset", 0) or 0)
                if bar_off in (-2, -1, 1, 2) and playing_bpm > 0:
                    shifted_sec = (in_sample / float(TARGET_SR)) + bar_off * 4.0 * (60.0 / float(playing_bpm))
                    if 0.0 <= shifted_sec <= (len(audio_i) / float(TARGET_SR)) - 16.0:
                        cand_in = _resolve_in_sample(audio_i, shifted_sec, playing_bpm, pinned=False)
                        if 0 <= cand_in < len(audio_i) - TARGET_SR * 15:
                            in_sample = cand_in

            user_forced_mode = (one_shot_transition_pref is not None) or (transition_pref != "auto")
            active_trans_pref = one_shot_transition_pref or transition_pref
            one_shot_transition_pref = None
            director_eff_override = None
            director_pace_override = None
            director_sync_override = None
            if director_dec:
                dj_rationale = str(director_dec.get("dj_rationale", "") or dj_rationale)
                director_source = str(director_dec.get("source", "pixel_expert") or "pixel_expert")
                if director_dec.get("allow_jingle") is not None:
                    allow_jingle_flag = bool(director_dec.get("allow_jingle"))
                if director_dec.get("allow_midtrack_flanger") is not None:
                    allow_midtrack_flanger_flag = bool(director_dec.get("allow_midtrack_flanger"))
                if active_trans_pref == "auto":
                    d_mode = str(director_dec.get("transition_type", "") or "").strip().lower()
                    if d_mode:
                        active_trans_pref = d_mode
                if effect_pref == "auto":
                    d_eff = str(director_dec.get("effect", "") or "").strip().lower()
                    if d_eff in ("none", "jet_flanger", "echo_out", "filter_sweep", "vinyl_brake"):
                        director_eff_override = d_eff
                d_pace = str(director_dec.get("pace", "") or "").strip().lower()
                if d_pace in ("short", "quick", "medium", "long"):
                    director_pace_override = "quick" if d_pace == "short" else d_pace
                d_sync = float(director_dec.get("target_sync_sec", 0.0) or 0.0)
                if d_sync >= 4.0:
                    director_sync_override = d_sync
            else:
                atomic_write_json(
                    telemetry_file,
                    {
                        "updated_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                        "stage": "transition",
                        "transition_index": idx,
                        "current_bpm": round(float(target_bpm), 2),
                        "curr_track": _track_dict_to_director_summary(prev_tr_meta),
                        "next_track": _track_dict_to_director_summary(tr),
                        "telemetry": telemetry,
                    },
                )

            vinyl_forced = (active_trans_pref == "vinyl_brake")
            force_vinyl_brake_fallback = False
            if vinyl_forced:
                active_trans_pref = "drop_in"

            if active_trans_pref in ("stem_echo_out", "echo_drop_in", "loop_tease", "creative_layer"):
                mode = active_trans_pref
                mode_reason = f"pixel_{active_trans_pref}" if director_dec else f"explicit_{active_trans_pref}"
            elif too_wide_for_beatmatch:
                if prefer_best_mix and len(work_tail) >= int(3.0 * TARGET_SR):
                    mode = "drop_in"
                    mode_reason = "mismatch_vinyl_brake"
                    force_vinyl_brake_fallback = True
                else:
                    mode = "echo_drop_in"
                    mode_reason = "wide_bpm_echo_drop_it"
                    out_beats = np.array([], dtype=np.int64)
                    in_beats = np.array([], dtype=np.int64)
            elif active_trans_pref in ("drop_in", "crossfade"):
                rhythmic_ok = bool(telemetry.get("rhythmic_ok", True))
                r_reason = str(telemetry.get("rhythmic_reason", "steady_rhythm"))
                if not rhythmic_ok and r_reason.startswith("out_") and active_trans_pref != "crossfade" and len(work_tail) >= int(4.5 * TARGET_SR):
                    mode = "echo_drop_in"
                    mode_reason = "out_low_percussion_echo_drop_it"
                else:
                    mode = active_trans_pref if (rhythmic_ok or active_trans_pref == "crossfade") else "crossfade"
                    mode_reason = r_reason if not rhythmic_ok else (f"pixel_{active_trans_pref}" if director_dec else f"explicit_{active_trans_pref}")
            else:
                mode = str(telemetry.get("heuristic_mode", "drop_in"))
                mode_reason = str(telemetry.get("heuristic_reason", "beatlocked_drop_in"))
                if prefer_best_mix and mode == "echo_drop_in" and len(work_tail) >= int(3.0 * TARGET_SR):
                    mode = "drop_in"
                    mode_reason = f"fallback_vinyl_brake({mode_reason})"
                    force_vinyl_brake_fallback = True

            pace, target_sync_sec, hold_sec, pace_reason = assess_adaptive_transition_pace(
                work_tail,
                audio_i,
                in_sample,
                anchor_bpm=target_bpm,
                tempo_ratio=ratio,
                out_beats=out_beats,
                in_beats=in_beats,
                short_mix=short_mix_mode,
            )
            if director_pace_override:
                pace = director_pace_override
            if director_sync_override is not None:
                max_avail_sync = max(4.5, (len(work_tail) / float(TARGET_SR)) - 0.6)
                target_sync_sec = min(max_avail_sync, director_sync_override)
                if bool(telemetry.get("perfect_lock")):
                    hold_sec = max(hold_sec, min(22.0, target_sync_sec * 0.66))
                    hold_sec = min(hold_sec, max(2.0, target_sync_sec * 0.72))
                else:
                    hold_sec = min(hold_sec, max(2.0, target_sync_sec * 0.55))

            # Anti-desync quality gate: forbid long beat-overlaid transitions when beatgrid jitter is high
            # or percussive kick correlation is weak (prevents audible trainwrecks on busy bass/treble tracks).
            if (not user_forced_mode) and (not too_wide_for_beatmatch) and mode not in ("echo_drop_in", "stem_echo_out"):
                t_max_cv = max(
                    float(telemetry.get("out_beat_cv", 0.0) or 0.0),
                    float(telemetry.get("in_beat_cv", 0.0) or 0.0),
                )
                t_kick_lock = float(telemetry.get("kick_lock", 0.72) or 0.0)
                if mode == "creative_layer" and (t_max_cv > 0.065 or t_kick_lock < 0.22):
                    old_m = mode
                    mode = "stem_echo_out" if bool(telemetry.get("stem_echo_ok")) else "drop_in"
                    pace = "quick"
                    target_sync_sec = min(float(target_sync_sec or 8.0), 7.5)
                    hold_sec = min(float(hold_sec or 4.0), 4.0)
                    mode_reason = f"anti_desync_guard({old_m}->cv={t_max_cv:.2f},kick={t_kick_lock:.2f})"
                    print(f"[openaudio-worker] Anti-desync guard: {old_m} -> {mode} (cv={t_max_cv:.2f}, kick={t_kick_lock:.2f})", flush=True)
                elif mode in ("crossfade", "drop_in", "loop_tease") and (t_max_cv > 0.085 or t_kick_lock < 0.15):
                    old_m = mode
                    if mode == "loop_tease":
                        mode = "drop_in"
                    pace = "quick"
                    target_sync_sec = min(float(target_sync_sec or 6.5), 6.5)
                    hold_sec = min(float(hold_sec or 3.5), 3.5)
                    if director_eff_override in (None, "none"):
                        director_eff_override = "filter_sweep" if mode == "crossfade" else "echo_out"
                    mode_reason = f"anti_desync_guard({old_m}_short,cv={t_max_cv:.2f},kick={t_kick_lock:.2f})"
                    print(f"[openaudio-worker] Anti-desync guard: {old_m} capped to {target_sync_sec:.1f}s (cv={t_max_cv:.2f}, kick={t_kick_lock:.2f})", flush=True)

            if mode == "echo_drop_in":
                trans_seg, body_start, eff_note = render_echo_drop_it_transition(
                    work_tail,
                    audio_i,
                    in_sample,
                    anchor_bpm=target_bpm,
                    precomputed_in_beats=in_beats,
                )
            else:
                if vinyl_forced or force_vinyl_brake_fallback:
                    eff = "vinyl_brake"
                elif director_eff_override is not None:
                    eff = director_eff_override
                elif effect_pref == "auto":
                    eff = choose_dynamic_effect(
                        mode,
                        idx,
                        energy_jump=(cur_energy - prev_energy),
                        allow_auto_vinyl_brake=(not prefer_best_mix),
                    )
                    if pending_mix_now_ack is not None and eff == "none":
                        eff = "jet_flanger" if mode == "drop_in" else "filter_sweep"
                else:
                    eff = effect_pref
                prev_energy = cur_energy

                trans_seg, body_start, eff_note = render_transition_with_effect(
                    work_tail,
                    audio_i,
                    in_sample,
                    anchor_bpm=target_bpm,
                    transition_mode=mode,
                    effect=eff,
                    precomputed_out_beats=out_beats,
                    precomputed_in_beats=in_beats,
                    min_drop_in_sec=hold_sec,
                    target_sync_sec=target_sync_sec,
                    stem_pair=stem_pair,
                )
            if len(out_preroll) > 0:
                trans_seg = np.vstack([out_preroll, trans_seg]).astype(np.float32)
            last_mode = "drop_in" if mode in ("drop_in", "echo_drop_in") else mode
            current_bpm = round(playing_bpm, 2)
            if too_wide_for_beatmatch:
                current_anchor = current_bpm
            print(
                f"[openaudio-worker] track {idx} ({tr.get('title','')[:28]}) bpm={tr_bpm:.1f}->target={target_bpm:.1f} ratio={ratio:.4f} mix_in={in_sample/TARGET_SR:.1f}s mix_out={tr.get('outro_start',0):.1f}s transition={eff_note} pace={pace} ({pace_reason}, {mode_reason}) director={director_source or 'local'}",
                flush=True,
            )
            body_start = min(body_start, max(in_sample, len(audio_i) - TARGET_SR * 15))
        else:
            trans_seg = out_tail
            body_start = in_sample
            current_bpm = round(playing_bpm, 2)
            eff_note = "direct"
            pace = "direct"

        max_idx = min(len(tracks), 6) if batch_mode else len(tracks)
        if continuous and (idx + 1 >= len(tracks)):
            pre_next = select_next_track_with_director(tr, idx + 1)
            if pre_next:
                pre_next["index"] = len(tracks) + 1
                tracks.append(pre_next)
                if not batch_mode:
                    write_queue_snapshot(session_dir, tracks, rendered_max_idx, concierto_mode, short_mix=short_mix_mode)
                print(
                    f"[openaudio-worker] Pre-selected +{pre_next['index']}: {pre_next.get('artist','')} - {pre_next.get('title','')} ({pre_next.get('bpm',0):.1f} BPM, {pre_next.get('camelot','')})",
                    flush=True,
                )
                max_idx = len(tracks)
        elif (
            director_url
            and pending_mix_now_ack is None
            and (idx + 1 < len(tracks))
            and not tracks[idx + 1].get("forced")
            and (len(tracks) - (idx + 1) >= 2)
        ):
            # Re-order remaining planned tracks BEFORE prelisten_track_pair_background & tail_{idx:03d}.npy
            # so out_sample and prelistened_in_sec are always computed for the exact next track that will play!
            curr_cam_p = str(tr.get("camelot", "") or "")
            rem_slice = tracks[idx + 1 : min(len(tracks), idx + 7)]
            rem_cands = [_track_dict_to_director_summary(c, curr_camelot=curr_cam_p) for c in rem_slice]
            rec_slice = [_track_dict_to_director_summary(rt, curr_camelot=curr_cam_p) for rt in tracks[max(0, idx - 4) : idx]]
            dec_plan = call_pixel_director({
                "stage": "pick_track",
                "session_id": session_id,
                "transition_index": idx + 1,
                "anchor_bpm": round(float(current_anchor), 2),
                "current_bpm": round(float(current_bpm), 2),
                "short_mix": bool(short_mix_mode),
                "concierto": bool(concierto_mode),
                "studio_mode": bool(studio_mode),
                "last_mode": str(last_mode or ""),
                "curr_track": _track_dict_to_director_summary(tr),
                "candidates": rem_cands,
                "recent_tracks": rec_slice,
                "directive": read_director_directive(),
            })
            if dec_plan:
                pick_i = dec_plan.get("chosen_index")
                if isinstance(pick_i, int) and 0 < pick_i < len(rem_slice):
                    chosen_item = tracks.pop(idx + 1 + pick_i)
                    chosen_item.pop("prelistened_in_sec", None)
                    chosen_item["dj_rationale"] = str(dec_plan.get("dj_rationale", "") or "")
                    chosen_item["director_source"] = str(dec_plan.get("source", "pixel_expert") or "pixel_expert")
                    tracks.insert(idx + 1, chosen_item)
                    for r_k, item_k in enumerate(tracks):
                        item_k["index"] = r_k + 1
                    if chosen_item.get("path"):
                        pre_listener.schedule_intro_preload(str(chosen_item["path"]), duration_sec=64.0)
                    if not batch_mode:
                        write_queue_snapshot(session_dir, tracks, rendered_max_idx, concierto_mode, short_mix=short_mix_mode)
                elif isinstance(pick_i, int) and pick_i == 0:
                    tracks[idx + 1]["dj_rationale"] = str(dec_plan.get("dj_rationale", "") or "")
                    tracks[idx + 1]["director_source"] = str(dec_plan.get("source", "pixel_expert") or "pixel_expert")

        if live_stream:
            read_pos_and_disc()
        has_more = (idx < max_idx - 1) if (not continuous) else (idx + 1 < len(tracks))
        next_tail = np.zeros((0, 2), dtype=np.float32)
        if has_more:
            is_pinned_out = (mix_out_override is not None) or bool(tr.get("pin_mix_out"))
            normal_out_raw = float(tr.get("outro_start", len(audio_i) / TARGET_SR - 16.0))
            if mix_out_override is not None:
                approx_out_sec = float(mix_out_override) / max(ratio, 0.5)
            elif short_mix_mode:
                short_raw = float(tr.get("short_outro_start", 0.0) or 0.0)
                if short_raw <= 0.0 and not tr.get("pin_mix_out"):
                    try:
                        short_stretched = find_short_mix_out_from_pcm(
                            audio_i,
                            TARGET_SR,
                            playing_bpm,
                            mix_in_sec=(in_sample / float(TARGET_SR)),
                            normal_out_sec=normal_out_raw / max(ratio, 0.5),
                        )
                        short_raw = round(float(short_stretched) * max(ratio, 0.5), 3)
                        tr["short_outro_start"] = short_raw
                    except Exception:
                        short_raw = normal_out_raw
                approx_out_sec = float(short_raw if short_raw > 0.0 else normal_out_raw) / max(ratio, 0.5)
            else:
                approx_out_sec = normal_out_raw / max(ratio, 0.5)
            min_body_end = body_start + TARGET_SR * 15
            if is_pinned_out:
                max_body_end = max(min_body_end, len(audio_i) - TARGET_SR * 5)
                pre_min_body_end = min(min_body_end, max_body_end)
            elif short_mix_mode and mix_out_override is None:
                short_tail_floor = 13 if len(audio_i) >= TARGET_SR * 150 else 10
                max_body_end = max(min_body_end, len(audio_i) - TARGET_SR * short_tail_floor)
                max_body_end = min(max_body_end, max(min_body_end, int(round((approx_out_sec + 12.0) * TARGET_SR))))
                pre_min_body_end = min(max_body_end, max(min_body_end, int(round((approx_out_sec - 0.5) * TARGET_SR))))
            else:
                tail_floor = 24 if len(audio_i) >= TARGET_SR * 180 else 15
                max_body_end = max(min_body_end, len(audio_i) - TARGET_SR * tail_floor)
                pre_min_body_end = min(min_body_end, max_body_end)
            out_sample = snap_beat_sample(audio_i, approx_out_sec, bpm_hint=playing_bpm)
            if is_pinned_out and abs(out_sample - int(round(approx_out_sec * TARGET_SR))) > int(1.8 * TARGET_SR):
                out_sample = int(round(approx_out_sec * TARGET_SR))
            out_sample = max(pre_min_body_end, min(max_body_end, out_sample))

            next_tr = tracks[idx + 1] if (idx + 1 < len(tracks)) else None
            if next_tr and next_tr.get("path") and pending_mix_now_ack is None and (max_body_end - pre_min_body_end) >= TARGET_SR * 8:
                try:
                    next_cached = load_analysis_cache().get(str(next_tr["path"]), {})
                    if next_cached.get("user_cue_in") and next_cached.get("intro_trim") is not None:
                        next_c_in = float(next_cached["intro_trim"])
                        if not next_tr.get("pin_mix_in") or abs(next_c_in - float(next_tr.get("intro_trim", 0.0))) > 0.05:
                            next_tr.pop("prelistened_in_sec", None)
                        next_tr["pin_mix_in"] = True
                        next_tr["intro_trim"] = next_c_in
                    next_pin_in = (mix_in_override is not None) or bool(next_tr.get("pin_mix_in"))
                    approx_next_in = float(mix_in_override) if mix_in_override is not None else float(next_tr.get("intro_trim", 0.0))
                    preloaded_intro = pre_listener.get_preloaded_intro(str(next_tr["path"]), timeout_sec=1.5)
                    pre_res = prelisten_track_pair_background(
                        audio_i,
                        approx_out_sec=approx_out_sec,
                        track_b_path=str(next_tr["path"]),
                        track_b_bpm=float(next_tr.get("bpm", playing_bpm)),
                        approx_in_sec=approx_next_in,
                        playing_bpm=playing_bpm,
                        sr=TARGET_SR,
                        min_out_sec=pre_min_body_end / float(TARGET_SR),
                        max_out_sec=max_body_end / float(TARGET_SR),
                        preloaded_b_intro=preloaded_intro,
                        short_mix=short_mix_mode,
                        pin_in=next_pin_in,
                    )
                    if pre_res.get("candidates_tested", 0) > 0:
                        if not is_pinned_out:
                            out_sample = max(pre_min_body_end, min(max_body_end, int(pre_res["out_sample"])))
                        sync_in = float(pre_res.get("in_sec_raw", approx_next_in))
                        if next_pin_in:
                            sync_in = max(max(0.0, approx_next_in - 2.0), min(approx_next_in + 2.5, sync_in))
                        next_tr["prelistened_in_sec"] = sync_in
                        print(
                            f"[openaudio-worker] Pré-écoute DJ: {tr.get('title','')[:22]} -> {next_tr.get('title','')[:22]} | out={out_sample/TARGET_SR:.1f}s in={next_tr.get('prelistened_in_sec', next_tr.get('intro_trim', 0.0)):.1f}s (score={pre_res['score']:.2f}, base={pre_res['baseline_score']:.2f}, kick={pre_res['kick_lock']:.2f}, clash={pre_res['vocal_clash']:.2f}, n={pre_res['candidates_tested']})",
                            flush=True,
                        )
                except Exception:
                    pass

            next_tail = audio_i[out_sample:]
            extra_post_cut = None
            if len(next_tail) > TARGET_SR * 4:
                np.save(os.path.join(session_dir, f"tail_{idx:03d}.npy"), next_tail)
                if stem_lookahead.backend:
                    stem_lookahead.schedule_tail_separation(
                        f"tail_{idx:03d}", next_tail, sr=TARGET_SR, lookahead_sec=15.0
                    )
                body_seg = audio_i[body_start:out_sample]
                if studio_mode:
                    extra_post_cut = next_tail
            else:
                body_seg = audio_i[body_start:]
        else:
            extra_post_cut = None
            body_seg = audio_i[body_start:]
            # Smooth 2s fade out on the final track of the set
            fade_n = min(len(body_seg), TARGET_SR * 2)
            if fade_n > 0:
                fade = np.linspace(1.0, 0.0, fade_n, dtype=np.float32)[:, None]
                body_seg[-fade_n:] = body_seg[-fade_n:] * fade

        # Concierto Discoteque radio show: place random brand singel on vocal-free intro window after 4s
        if not batch_mode:
            read_pos_and_disc()
        if concierto_mode and allow_jingle_flag and singels and len(body_seg) > TARGET_SR * 7:
            cands = [s for s in singels if s != last_singel] or singels
            random.shuffle(cands)
            chosen_singel = cands[0]
            try:
                singel_audio = decode_audio_clip_normalized(chosen_singel, target_lufs=-13.0)
                if len(singel_audio) > len(body_seg) - TARGET_SR * 4 and len(cands) > 1:
                    for alt in cands[1:]:
                        alt_audio = decode_audio_clip_normalized(alt, target_lufs=-13.0)
                        if len(alt_audio) <= len(body_seg) - TARGET_SR * 4:
                            chosen_singel, singel_audio = alt, alt_audio
                            break
                if len(body_seg) > len(singel_audio) + TARGET_SR * 2:
                    last_singel = chosen_singel
                    j_start = find_best_jingle_spot_in_body(body_seg, len(singel_audio), min_offset_sec=4.0)
                    body_seg = overlay_jingle_with_ducking(
                        body_seg,
                        singel_audio,
                        start_sample=j_start,
                        music_duck_gain=1.00,
                        jingle_gain=1.00,
                    )
                    print(f"[openaudio-worker] Concierto brand singel injected: {os.path.basename(chosen_singel)}", flush=True)
            except Exception:
                pass

        # Random standalone 80s Jet Flanger flourish mid-track on vocal-free break (outside mixes)
        if pending_mix_now_ack is None and allow_midtrack_flanger_flag and effect_pref in ("auto", "jet_flanger") and len(body_seg) >= TARGET_SR * 42 and random.random() < 0.38:
            try:
                body_seg, jet_at = apply_midtrack_jet_flourish(body_seg, bpm=current_bpm)
                if jet_at is not None:
                    print(f"[openaudio-worker] Mid-track jet flanger flourish at {jet_at:.1f}s", flush=True)
            except Exception:
                pass

        seam_n = int(0.016 * TARGET_SR)
        if len(trans_seg) >= seam_n and body_start >= seam_n and len(body_seg) > seam_n:
            pre_body = audio_i[body_start - seam_n : body_start].astype(np.float32)
            if pre_body.ndim == 2 and trans_seg.ndim == 2 and pre_body.shape[1] == trans_seg.shape[1]:
                w = (0.5 * (1.0 - np.cos(np.linspace(0.0, np.pi, seam_n, dtype=np.float32))))[:, None]
                trans_seg = trans_seg.astype(np.float32).copy()
                trans_seg[-seam_n:] = (1.0 - w) * trans_seg[-seam_n:] + w * pre_body

        mix_cut_sec = round((len(trans_seg) + len(body_seg)) / float(TARGET_SR), 4) if extra_post_cut is not None else 0.0
        chunk_parts = [p for p in (trans_seg, body_seg, extra_post_cut) if p is not None and len(p) > 0]
        chunk_audio = np.vstack(chunk_parts) if chunk_parts else body_seg
        chunk_path = os.path.join(session_dir, f"part_{idx:03d}.{ext}")
        chunk_meta_path = os.path.join(session_dir, f"part_{idx:03d}.meta.json")
        try:
            write_audio_chunk(chunk_audio, chunk_path, audio_format=audio_format)
            chunk_meta = {
                "index": idx,
                "title": tr.get("title", ""),
                "artist": tr.get("artist", ""),
                "path": tr.get("path", ""),
                "bpm": round(float(current_bpm), 2),
                "camelot": tr.get("camelot", ""),
                "key": tr.get("key", ""),
                "duration": round(float(tr.get("duration", 0.0)), 2),
                "chunk_duration_sec": round(len(chunk_audio) / float(TARGET_SR), 4),
                "mix_cut_sec": mix_cut_sec,
                "transition_sec": round(len(trans_seg) / float(TARGET_SR), 3),
                "transition_note": eff_note if len(trans_seg) > 0 else "direct",
                "pace": pace if len(trans_seg) > 0 else "direct",
                "short_mix": bool(short_mix_mode),
                "forced": bool(tr.get("forced", False)),
                "intro_trim": round(float(tr.get("intro_trim", 0.0)), 2),
                "chunk_intro_sec": round(len(out_preroll) / float(TARGET_SR), 2),
                "start_trim_sec": round((in_sample / float(TARGET_SR)) * ratio, 4),
                "outro_start": round((out_sample / float(TARGET_SR)) * ratio, 2) if (short_mix_mode and has_more) else round(float(tr.get("outro_start", 0.0)), 2),
                "dj_rationale": dj_rationale,
                "director_source": director_source,
            }
            tr["transition_note"] = chunk_meta["transition_note"]
            tr["dj_rationale"] = dj_rationale
            tr["director_source"] = director_source
            with open(chunk_meta_path, "w", encoding="utf-8") as mf:
                json.dump(chunk_meta, mf, ensure_ascii=False)
            with open(chunk_path + ".ready", "w", encoding="utf-8") as rf:
                rf.write("ok")
            rendered_max_idx = max(rendered_max_idx, idx)
            if not batch_mode:
                write_queue_snapshot(session_dir, tracks, rendered_max_idx, concierto_mode, short_mix=short_mix_mode)
            if live_stream:
                if pending_mix_now_ack and pending_mix_now_ack.get("next_idx") == idx:
                    atomic_write_json(os.path.join(session_dir, "mix_now_done.json"), pending_mix_now_ack)
                    pending_mix_now_ack = None
        except Exception:
            if pending_mix_now_ack and pending_mix_now_ack.get("next_idx") == idx:
                atomic_write_json(
                    os.path.join(session_dir, "mix_now_done.json"),
                    {"req_id": pending_mix_now_ack.get("req_id", ""), "status": "error", "error": "Échec encodage segment"},
                )
                pending_mix_now_ack = None
            if has_more and not os.path.exists(os.path.join(session_dir, f"tail_{idx:03d}.npy")):
                np.save(os.path.join(session_dir, f"tail_{idx:03d}.npy"), out_tail)
            idx += 1
            continue

        if not batch_mode and not live_stream:
            if not os.path.exists(sock_path):
                mpv_alive = False
                break
            appended = False
            last_err = None
            for attempt in range(3):
                try:
                    resp = mpv_ipc_call(sock_path, {"command": ["loadfile", chunk_path, "append"]})
                    if resp.get("error") == "success":
                        appended = True
                        break
                    last_err = resp
                except (FileNotFoundError, ConnectionRefusedError) as e:
                    last_err = e
                    break
                except Exception as e:
                    last_err = e
                time.sleep(0.3)
            if not appended:
                print(f"[openaudio-worker] loadfile append failed for {os.path.basename(chunk_path)}: {last_err}", flush=True)
                mpv_alive = is_mpv_ipc_alive(sock_path)
                break

        idx += 1

    stem_lookahead.shutdown()
    pre_listener.shutdown()

    if batch_mode:
        return

    if live_stream:
        try:
            with open(done_file, "w", encoding="utf-8") as df:
                df.write("done")
        except Exception:
            pass
        # Wait while Go live_radio finishes streaming remaining buffered chunks or task stops
        deadline = time.time() + 1800.0
        while mpv_alive and os.path.isdir(session_dir) and not os.path.exists(stop_file) and time.time() < deadline:
            time.sleep(2.0)
    else:
        # Wait while mpv is still active, then preserve worker.log and clean up temporary mix files
        missed = 0
        while mpv_alive and os.path.exists(sock_path):
            if is_mpv_ipc_alive(sock_path):
                missed = 0
            else:
                missed += 1
                if missed >= 2:
                    break
            time.sleep(5.0)

    try:
        wlog_path = os.path.join(session_dir, "worker.log")
        if os.path.exists(wlog_path):
            shutil.copy2(wlog_path, "/tmp/pixel_openaudio_last_worker.log")
    except Exception:
        pass

    try:
        shutil.rmtree(session_dir, ignore_errors=True)
    except Exception:
        pass


if __name__ == "__main__":
    main()

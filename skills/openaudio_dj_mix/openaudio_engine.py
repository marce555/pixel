#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
OpenAudio Pro DJ Engine
-----------------------
Open-source audio analysis & beatmatched DJ mixing engine combining:
- librosa (beat tracking, onset/phrase detection, CQT chroma harmonic key)
- Mixxx SQLite database (~/.mixxx/mixxxdb.sqlite) fast lookup + persistent JSON cache
- FFmpeg + Rubberband (Master Tempo time-stretching without pitch shift)
- SciPy + NumPy (sample-accurate beat-aligned Bass-Swap EQ & equal-power crossfades)
"""

from __future__ import annotations

import concurrent.futures
import importlib.util
import json
import math
import os
import random
import re
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import threading
import unicodedata
from dataclasses import asdict, dataclass
from pathlib import Path
from typing import Dict, List, Optional, Tuple

import numpy as np
import soundfile as sf
from scipy.signal import butter, sosfilt, sosfiltfilt
from scipy.stats import theilslopes

AUDIO_EXTENSIONS = {
    ".mp3", ".m4a", ".wav", ".flac", ".ogg", ".opus", ".aac", ".wma", ".alac", ".aiff", ".mka"
}
BASE_MUSIC_DIR = os.path.expanduser("~/Musique")
MIXXX_DB_PATH = os.path.expanduser("~/.mixxx/mixxxdb.sqlite")
CACHE_DIR = os.path.expanduser("~/.cache/pixel_openaudio_dj")
ANALYSIS_CACHE_FILE = os.path.join(CACHE_DIR, "analysis_cache.json")

# Folders in ~/Musique that contain spoken jingles / non-musical announcements rather than songs
EXCLUDED_RANDOM_FOLDERS = {
    "annonces-radio-concierto",
    "cuñas y frases radiales pack concierto discotheque (g.s)  por dj kapo",
    "cunas y frases radiales pack concierto discotheque (g.s)  por dj kapo",
    "karakoe",
    "marcas",
    "mixxx",
    "pixel",
}

MARCAS_DIR = os.path.join(BASE_MUSIC_DIR, "Marcas")
MARCAS_SINGELS_DIR = os.path.join(MARCAS_DIR, "singels")
APERTURA_FILENAMES = (
    "Apertura-Concierto-Discoteque.mp3",
    "Apertura-Concierto-Discotheque.mp3",
)

CONCIERTO_DISCOTEQUE_FOLDERS: Tuple[str, ...] = (
    "Remix01",
    "Club_danse_party",
    "Hits-Remix",
    "Remix-80",
    "MIX-EXTENDED",
    "SOS-BAND",
    "KC",
    "Soul-80",
    "125-BPM-80",
    "Remix",
    "hits-discoteque",
    "Eart-Wind-And-Fire",
)
CONCIERTO_TARGET_BPM_MIN = 120.0
CONCIERTO_TARGET_BPM_MAX = 125.0

TARGET_SR = 44100
MIN_TRACK_DURATION_SEC = 55.0
MAX_TRACK_DURATION_SEC = 900.0  # Exclude 40-70min pre-mixed megamixes from single-track DJ mixing

# Standard musical key -> Camelot wheel notation
KEY_TO_CAMELOT: Dict[str, str] = {
    "Abm": "1A", "G#m": "1A", "B": "1B",
    "Ebm": "2A", "D#m": "2A", "F#": "2B", "Gb": "2B",
    "Bbm": "3A", "A#m": "3A", "Db": "3B", "C#": "3B",
    "Fm": "4A", "Ab": "4B", "G#": "4B",
    "Cm": "5A", "Eb": "5B", "D#": "5B",
    "Gm": "6A", "Bb": "6B", "A#": "6B",
    "Dm": "7A", "F": "7B",
    "Am": "8A", "C": "8B",
    "Em": "9A", "G": "9B",
    "Bm": "10A", "D": "10B",
    "F#m": "11A", "Gbm": "11A", "A": "11B",
    "C#m": "12A", "Dbm": "12A", "E": "12B",
}

PITCH_CLASS_NAMES = ["C", "C#", "D", "Eb", "E", "F", "F#", "G", "Ab", "A", "Bb", "B"]

# Krumhansl-Schmuckler tonal profiles
MAJOR_PROFILE = np.array([6.35, 2.23, 3.48, 2.33, 4.38, 4.09, 2.52, 5.19, 2.39, 3.66, 2.29, 2.88], dtype=np.float64)
MINOR_PROFILE = np.array([6.33, 2.68, 3.52, 5.38, 2.60, 3.53, 2.54, 4.75, 3.98, 2.69, 3.34, 3.17], dtype=np.float64)


def strip_accents(text: str) -> str:
    nfkd = unicodedata.normalize("NFKD", text)
    return "".join(c for c in nfkd if not unicodedata.combining(c))


def normalize_token(text: str) -> str:
    clean = strip_accents(text.lower()).strip()
    clean = re.sub(r"[^a-z0-9]+", " ", clean)
    return re.sub(r"\s+", " ", clean).strip()


def normalize_bpm(bpm: float) -> float:
    """Normalizes half-time/double-time BPM estimates into a club/dance-friendly 82-164 BPM range."""
    if bpm <= 0:
        return 120.0
    while bpm < 82.0:
        bpm *= 2.0
    while bpm > 164.0:
        bpm /= 2.0
    return round(float(bpm), 2)


def camelot_distance(cam_a: str, cam_b: str) -> int:
    """Returns harmonic compatibility bonus (higher = smoother mix)."""
    if not cam_a or not cam_b:
        return 6
    m_a = re.match(r"^(\d{1,2})([AB])$", cam_a.upper())
    m_b = re.match(r"^(\d{1,2})([AB])$", cam_b.upper())
    if not m_a or not m_b:
        return 6
    num_a, mode_a = int(m_a.group(1)), m_a.group(2)
    num_b, mode_b = int(m_b.group(1)), m_b.group(2)

    diff = min((num_a - num_b) % 12, (num_b - num_a) % 12)
    if num_a == num_b and mode_a == mode_b:
        return 30  # Perfect match
    if diff == 1 and mode_a == mode_b:
        return 25  # Adjacent fifth/fourth on Camelot wheel
    if num_a == num_b and mode_a != mode_b:
        return 22  # Relative major/minor
    if diff == 2 and mode_a == mode_b:
        return 14  # Energy boost (+2)
    if diff == 1 and mode_a != mode_b:
        return 10
    return 0


def parse_track_title_artist(path: str) -> Tuple[str, str]:
    stem = Path(path).stem
    # Strip leading year prefix like "1981 - "
    cleaned = re.sub(r"^\d{4}\s*[-_]\s*", "", stem).strip()
    if " - " in cleaned:
        parts = cleaned.split(" - ", 1)
        return parts[0].strip(), parts[1].strip()
    return "", cleaned


@dataclass
class TrackInfo:
    path: str
    title: str
    artist: str
    duration: float
    bpm: float
    camelot: str
    key_name: str
    energy: float
    rms_db: float
    intro_trim: float
    outro_start: float
    mtime: float
    size: int
    hpss_done: bool = False
    hpss_ver: int = 0
    vocal_ratio: float = 0.5
    short_outro_start: float = 0.0
    bpm_ver: int = 0


BPM_PRECISION_VER = 3


FOLDER_CACHE_DIR = os.path.join(CACHE_DIR, "folders")


def _folder_cache_path(folder_path: str) -> str:
    norm = re.sub(r"[^a-zA-Z0-9_-]+", "_", os.path.basename(os.path.normpath(folder_path))).strip("_") or "root"
    import hashlib

    digest = hashlib.md5(os.path.realpath(folder_path).encode("utf-8")).hexdigest()[:8]
    return os.path.join(FOLDER_CACHE_DIR, f"{norm}_{digest}.json")


def load_folder_analysis_cache(folder_path: str) -> Dict[str, dict]:
    """Loads per-directory cached DJ metadata (BPM, Camelot, mix_in, mix_out, energy, vocal_ratio)."""
    if not folder_path:
        return {}
    cpath = _folder_cache_path(folder_path)
    if not os.path.exists(cpath):
        return {}
    try:
        with open(cpath, "r", encoding="utf-8") as f:
            data = json.load(f)
        if isinstance(data, dict) and isinstance(data.get("tracks"), dict):
            return data["tracks"]
        return data if isinstance(data, dict) else {}
    except Exception:
        return {}


def save_folder_analysis_cache(folder_path: str, folder_tracks: Dict[str, dict]) -> None:
    """Persists per-directory JSON metadata cache so subsequent DJ launches skip redundant analysis."""
    if not folder_path:
        return
    try:
        os.makedirs(FOLDER_CACHE_DIR, exist_ok=True)
        cpath = _folder_cache_path(folder_path)
        payload = {
            "folder": os.path.realpath(folder_path),
            "version": 3,
            "tracks": {
                p: {
                    "title": m.get("title", ""),
                    "artist": m.get("artist", ""),
                    "duration": m.get("duration", 0.0),
                    "bpm": m.get("bpm", 0.0),
                    "camelot": m.get("camelot", ""),
                    "key_name": m.get("key_name", ""),
                    "energy": m.get("energy", 0.5),
                    "rms_db": m.get("rms_db", -14.0),
                    "mix_in_sec": m.get("intro_trim", 0.0),
                    "mix_out_sec": m.get("outro_start", 0.0),
                    "intro_trim": m.get("intro_trim", 0.0),
                    "outro_start": m.get("outro_start", 0.0),
                    "short_outro_start": m.get("short_outro_start", 0.0),
                    "vocal_ratio": m.get("vocal_ratio", 0.5),
                    "mtime": m.get("mtime", 0.0),
                    "size": m.get("size", 0),
                    "hpss_done": m.get("hpss_done", False),
                    "hpss_ver": m.get("hpss_ver", 0),
                    "bpm_ver": m.get("bpm_ver", 0),
                }
                for p, m in folder_tracks.items()
            },
        }
        tmp = cpath + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(payload, f, ensure_ascii=False, indent=2)
        os.replace(tmp, cpath)
    except Exception:
        pass


def load_mixxx_index() -> Dict[str, dict]:
    """Reads pre-analyzed BPM, key, duration, and replaygain from Mixxx's SQLite DB if available."""
    index: Dict[str, dict] = {}
    if not os.path.exists(MIXXX_DB_PATH):
        return index
    try:
        conn = sqlite3.connect(f"file:{MIXXX_DB_PATH}?mode=ro", uri=True, timeout=2.0)
        cur = conn.cursor()
        rows = cur.execute(
            """
            SELECT tl.location, l.artist, l.title, l.bpm, l.key, l.duration, l.replaygain
            FROM library l
            JOIN track_locations tl ON l.location = tl.id
            WHERE COALESCE(l.mixxx_deleted, 0) = 0
            """
        ).fetchall()
        conn.close()
        for loc, artist, title, bpm, key, duration, replaygain in rows:
            if not loc:
                continue
            real_loc = os.path.realpath(loc)
            key_str = (key or "").strip()
            camelot = KEY_TO_CAMELOT.get(key_str, "")
            if not camelot and re.match(r"^\d{1,2}[AB]$", key_str.upper()):
                camelot = key_str.upper()
            entry = {
                "artist": (artist or "").strip(),
                "title": (title or "").strip(),
                "bpm": normalize_bpm(float(bpm)) if bpm and float(bpm) > 0 else 0.0,
                "key_name": key_str,
                "camelot": camelot,
                "duration": float(duration or 0.0),
                "replaygain": float(replaygain or 1.0),
            }
            index[loc] = entry
            index[real_loc] = entry
    except Exception:
        pass
    return index


def load_analysis_cache() -> Dict[str, dict]:
    if not os.path.exists(ANALYSIS_CACHE_FILE):
        return {}
    try:
        with open(ANALYSIS_CACHE_FILE, "r", encoding="utf-8") as f:
            data = json.load(f)
            return data if isinstance(data, dict) else {}
    except Exception:
        return {}


def save_analysis_cache(cache: Dict[str, dict]) -> None:
    try:
        os.makedirs(CACHE_DIR, exist_ok=True)
        tmp = ANALYSIS_CACHE_FILE + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(cache, f, ensure_ascii=False)
        os.replace(tmp, ANALYSIS_CACHE_FILE)
    except Exception:
        pass


def ffprobe_duration(path: str) -> float:
    try:
        out = subprocess.check_output(
            [
                "ffprobe", "-v", "error", "-show_entries", "format=duration",
                "-of", "default=noprint_wrappers=1:nokey=1", path
            ],
            stderr=subprocess.DEVNULL,
            timeout=8,
        ).decode("utf-8", errors="ignore").strip()
        val = float(out)
        return val if math.isfinite(val) and val > 0 else 0.0
    except Exception:
        return 0.0


def detect_camelot_from_chroma(chroma: np.ndarray) -> Tuple[str, str]:
    mean_chroma = np.mean(chroma, axis=1)
    norm = np.linalg.norm(mean_chroma)
    if norm <= 1e-9:
        return "8A", "Am"
    mean_chroma = mean_chroma / norm

    best_score = -1e9
    best_name = "Am"
    for shift in range(12):
        maj_rot = np.roll(MAJOR_PROFILE, shift)
        maj_rot = maj_rot / np.linalg.norm(maj_rot)
        score_maj = float(np.dot(mean_chroma, maj_rot))
        if score_maj > best_score:
            best_score = score_maj
            best_name = PITCH_CLASS_NAMES[shift]

        min_rot = np.roll(MINOR_PROFILE, shift)
        min_rot = min_rot / np.linalg.norm(min_rot)
        score_min = float(np.dot(mean_chroma, min_rot))
        if score_min > best_score:
            best_score = score_min
            best_name = PITCH_CLASS_NAMES[shift] + "m"

    return KEY_TO_CAMELOT.get(best_name, "8A"), best_name


def decode_pcm_segment(path: str, start_sec: float = 0.0, duration_sec: Optional[float] = None, sr: int = 22050, channels: int = 1) -> np.ndarray:
    cmd = ["ffmpeg", "-v", "error"]
    if start_sec > 0:
        cmd += ["-ss", f"{start_sec:.3f}"]
    cmd += ["-i", path]
    if duration_sec is not None and duration_sec > 0:
        cmd += ["-t", f"{duration_sec:.3f}"]
    cmd += ["-f", "f32le", "-ar", str(sr), "-ac", str(channels), "pipe:1"]
    raw = subprocess.check_output(cmd, stderr=subprocess.DEVNULL, timeout=30)
    arr = np.frombuffer(raw, dtype=np.float32)
    if channels > 1:
        usable = (len(arr) // channels) * channels
        return arr[:usable].reshape(-1, channels)
    return arr


def _parabolic_peak_offset(arr: np.ndarray, idx: int) -> float:
    """Computes sub-sample quadratic vertex offset in [-0.5, +0.5] around peak idx."""
    if idx <= 0 or idx >= len(arr) - 1:
        return 0.0
    y0 = float(arr[idx - 1])
    y1 = float(arr[idx])
    y2 = float(arr[idx + 1])
    denom = y0 - 2.0 * y1 + y2
    if abs(denom) < 1e-12:
        return 0.0
    off = 0.5 * (y0 - y2) / denom
    return max(-0.5, min(0.5, off))


def estimate_precise_bpm_from_pcm(
    audio_seg: np.ndarray,
    sr: int = 22050,
    coarse_bpm_hint: float = 0.0,
) -> float:
    """
    Computes true continuous BPM (+-0.01 BPM precision, eliminating librosa's ~0.8 BPM
    hop-quantization steps like 123.05 BPM) via zero-phase kick transient snapping,
    sub-sample parabolic peak interpolation, and Theil-Sen robust linear regression
    across cumulative beat timestamps.
    """
    mono = np.mean(audio_seg, axis=1).astype(np.float32) if audio_seg.ndim > 1 else np.asarray(audio_seg, dtype=np.float32)
    n = len(mono)
    if n < sr * 6:
        return round(normalize_bpm(coarse_bpm_hint), 2) if coarse_bpm_hint > 0 else 120.0

    coarse = normalize_bpm(coarse_bpm_hint) if coarse_bpm_hint > 0 else 0.0
    raw_beats = np.array([], dtype=np.int64)
    neural_used = False
    neural_b, _ = _try_neural_beat_this(mono, sr)
    if neural_b is not None and len(neural_b) >= 10:
        pruned_nb = _prune_neural_beats(neural_b, bpm_hint=coarse, sr=sr)
        if len(pruned_nb) >= 10:
            raw_beats = pruned_nb
            neural_used = True
            if coarse <= 0:
                ibis_n = np.diff(pruned_nb).astype(np.float64) / float(sr)
                valid_n = ibis_n[(ibis_n >= 0.30) & (ibis_n <= 0.95)]
                if len(valid_n) >= 6:
                    coarse = normalize_bpm(60.0 / float(np.median(valid_n)))
    if not neural_used:
        try:
            import librosa

            hop = 256 if sr <= 24000 else 512
            hint = float(coarse) if 65.0 <= coarse <= 190.0 else None
            tempo_est, beat_frames = librosa.beat.beat_track(y=mono, sr=sr, hop_length=hop, bpm=hint)
            if coarse <= 0:
                coarse = normalize_bpm(float(np.atleast_1d(tempo_est)[0]))
            if len(beat_frames) > 0:
                raw_beats = librosa.frames_to_samples(beat_frames, hop_length=hop).astype(np.int64)
        except Exception:
            if coarse <= 0:
                coarse = 120.0

    if coarse <= 0:
        coarse = 120.0

    _, score_env = _compute_kick_envelope(mono, sr=sr)
    grid = raw_beats if neural_used else _regularize_kick_beatgrid(score_env, raw_beats, coarse, sr, n)
    if len(grid) < 8:
        return round(coarse, 2)

    # Refine each grid beat onto exact sub-sample percussive kick attack peak.
    if neural_used:
        aligned_grid = _align_neural_beats_to_percussive_kicks(grid, score_env, sr=sr)
        exact_times = []
        for b in aligned_grid:
            b_i = max(1, min(n - 2, int(b)))
            sub_pk = float(b_i) + _parabolic_peak_offset(score_env, b_i)
            exact_times.append(sub_pk / float(sr))
    else:
        tol = max(2, int(0.028 * sr))
        exact_times = []
        for b in grid:
            b_i = int(b)
            lo = max(1, b_i - tol)
            hi = min(n - 1, b_i + tol + 1)
            if hi <= lo:
                continue
            pk = lo + int(np.argmax(score_env[lo:hi]))
            sub_pk = float(pk) + _parabolic_peak_offset(score_env, pk)
            exact_times.append(sub_pk / float(sr))

    if len(exact_times) < 8:
        return round(coarse, 2)

    times_arr = np.array(exact_times, dtype=np.float64)
    dt = np.diff(times_arr)
    nom_t = 60.0 / max(65.0, min(190.0, coarse))
    valid_dt = dt[(dt >= 0.82 * nom_t) & (dt <= 1.18 * nom_t)]
    if len(valid_dt) < 6:
        return round(coarse, 2)

    med_t = float(np.median(valid_dt))
    # Accumulate continuous integer beat indices across clean 1x / 2x intervals
    cum_k = [0.0]
    cum_t = [times_arr[0]]
    cur_k = 0.0
    for i in range(1, len(times_arr)):
        step_t = times_arr[i] - times_arr[i - 1]
        mult = round(step_t / max(med_t, 1e-6))
        if 1 <= mult <= 4 and abs(step_t - mult * med_t) <= 0.14 * med_t:
            cur_k += float(mult)
            cum_k.append(cur_k)
            cum_t.append(times_arr[i])
        else:
            # Break / tempo discontinuity: only keep the longest continuous rhythmic run
            if len(cum_k) >= 24:
                break
            cum_k = [0.0]
            cum_t = [times_arr[i]]
            cur_k = 0.0

    if len(cum_k) >= 10 and (cum_k[-1] - cum_k[0]) >= 8.0:
        slope, _, _, _ = theilslopes(np.array(cum_t, dtype=np.float64), np.array(cum_k, dtype=np.float64))
        if slope > 0.20:
            precise_bpm = normalize_bpm(60.0 / float(slope))
            if abs(precise_bpm - coarse) <= 4.5:
                return round(precise_bpm, 2)

    precise_fallback = normalize_bpm(60.0 / med_t)
    return round(precise_fallback if abs(precise_fallback - coarse) <= 4.5 else coarse, 2)


def estimate_track_bpm_multiwindow(
    path: str,
    duration: float,
    sr: int = 22050,
    predecoded_first: Optional[np.ndarray] = None,
) -> float:
    """
    Unbiased multi-window continuous BPM estimator (+-0.01 BPM, BPM_PRECISION_VER=3).
    Samples up to 3 sections across the track body (~22%, ~48%, ~72%) ALWAYS with
    coarse_bpm_hint=0.0 so legacy hop-quantized hints (e.g. 123.05 BPM) or drumless
    extended intros never poison the beatgrid, weighting windows by kick pulse contrast
    and inter-beat stability.
    """
    dur = max(0.0, float(duration or 0.0))
    if dur < 16.0:
        if predecoded_first is not None and len(predecoded_first) >= sr * 6:
            return estimate_precise_bpm_from_pcm(predecoded_first, sr=sr, coarse_bpm_hint=0.0)
        return 0.0

    win_sec = min(36.0, max(12.0, dur * 0.45))
    if dur < 75.0:
        offsets = [max(0.0, min(dur * 0.20, dur - win_sec - 1.0))]
    elif dur < 150.0:
        offsets = [
            max(12.0, min(dur * 0.22, dur - win_sec - 2.0)),
            max(22.0, min(dur * 0.54, dur - win_sec - 2.0)),
        ]
    else:
        offsets = [
            max(18.0, min(dur * 0.22, dur - win_sec - 4.0)),
            max(28.0, min(dur * 0.48, dur - win_sec - 4.0)),
            max(40.0, min(dur * 0.72, dur - win_sec - 4.0)),
        ]

    dedup_offsets: List[float] = []
    for off in offsets:
        if not dedup_offsets or abs(off - dedup_offsets[-1]) >= 14.0:
            dedup_offsets.append(off)

    measurements: List[Tuple[float, float, float]] = []  # (bpm, pulse, cv)
    for w_idx, off in enumerate(dedup_offsets):
        seg: Optional[np.ndarray] = None
        if w_idx == 0 and predecoded_first is not None and len(predecoded_first) >= sr * 8:
            seg = predecoded_first[: int(win_sec * sr)]
        else:
            try:
                seg = decode_pcm_segment(path, start_sec=off, duration_sec=win_sec, sr=sr, channels=1)
            except Exception:
                seg = None
        if seg is None or len(seg) < sr * 8:
            continue
        pulse = _segment_pulse_contrast(seg, sr=sr)
        est = estimate_precise_bpm_from_pcm(seg, sr=sr, coarse_bpm_hint=0.0)
        if est <= 0:
            continue
        cv, _ = _measure_segment_beat_stability(seg, est, sr=sr)
        measurements.append((float(est), float(pulse), float(cv)))

    if not measurements:
        return 0.0
    if len(measurements) == 1:
        return round(measurements[0][0], 2)

    solid = [m for m in measurements if m[1] >= 1.38 and m[2] <= 0.095]
    pool = solid if solid else measurements

    # Check if 2+ windows form a tight rhythmic consensus (within +-0.45 BPM)
    best_cluster: List[Tuple[float, float, float]] = []
    for base_bpm, _, _ in pool:
        cluster = [m for m in pool if abs(m[0] - base_bpm) <= 0.45]
        if len(cluster) > len(best_cluster):
            best_cluster = cluster
        elif len(cluster) == len(best_cluster) and len(cluster) >= 2:
            cur_w = sum(max(0.5, x[1]) / max(0.015, x[2]) for x in cluster)
            prev_w = sum(max(0.5, x[1]) / max(0.015, x[2]) for x in best_cluster)
            if cur_w > prev_w:
                best_cluster = cluster

    if len(best_cluster) >= 2:
        weights = [max(0.5, x[1]) / max(0.015, x[2]) for x in best_cluster]
        w_sum = sum(weights)
        if w_sum > 0:
            return round(sum(m[0] * w for m, w in zip(best_cluster, weights)) / w_sum, 2)

    # Variable-tempo analog Re-Edit or intro break: select the window with strongest steady kick lock
    best_win = max(pool, key=lambda m: min(4.5, m[1]) - m[2] * 18.0)
    return round(best_win[0], 2)


def analyze_track_openaudio(
    path: str,
    mixxx_index: Dict[str, dict],
    cache: Dict[str, dict],
) -> Optional[TrackInfo]:
    """Analyzes BPM (+-0.01 BPM continuous precision), key, loudness, and intro/outro cue points."""
    try:
        st = os.stat(path)
    except OSError:
        return None

    mtime = float(st.st_mtime)
    size = int(st.st_size)
    if size < 100_000:
        return None

    mixxx_entry = mixxx_index.get(path) or mixxx_index.get(os.path.realpath(path))
    cached = cache.get(path)
    _required_cache_fields = (
        "title",
        "artist",
        "duration",
        "bpm",
        "camelot",
        "key_name",
        "energy",
        "rms_db",
        "intro_trim",
        "outro_start",
        "mtime",
        "size",
    )
    if cached and abs(cached.get("mtime", 0.0) - mtime) < 1e-3 and cached.get("size") == size:
        # Normalize common legacy/folder-cache field aliases before validating completeness
        normalized_cached = dict(cached)
        if "key_name" not in normalized_cached and "key" in normalized_cached:
            normalized_cached["key_name"] = normalized_cached["key"]
        if "intro_trim" not in normalized_cached and "mix_in_sec" in normalized_cached:
            normalized_cached["intro_trim"] = normalized_cached["mix_in_sec"]
        if "outro_start" not in normalized_cached and "mix_out_sec" in normalized_cached:
            normalized_cached["outro_start"] = normalized_cached["mix_out_sec"]
        normalized_cached.setdefault("path", path)

        has_all_required = all(
            k in normalized_cached and normalized_cached[k] is not None
            for k in _required_cache_fields
        ) and float(normalized_cached.get("duration", 0.0) or 0.0) > 0.0

        if has_all_required:
            # Self-heal legacy hop-quantized / single-window BPMs (bpm_ver < 3) via unbiased multi-window scan
            if int(normalized_cached.get("bpm_ver", 0) or 0) < BPM_PRECISION_VER:
                try:
                    dur_c = float(normalized_cached.get("duration", 180.0) or 180.0)
                    refined_bpm = estimate_track_bpm_multiwindow(path, dur_c, sr=22050)
                    if refined_bpm > 0:
                        mx_bpm = normalize_bpm(float((mixxx_entry or {}).get("bpm", 0.0) or 0.0)) if mixxx_entry else 0.0
                        if mx_bpm > 0 and abs(refined_bpm - mx_bpm) <= 0.45:
                            normalized_cached["bpm"] = round(refined_bpm, 2)
                        else:
                            normalized_cached["bpm"] = round(refined_bpm, 2)
                        normalized_cached["bpm_ver"] = BPM_PRECISION_VER
                        cached["bpm"] = normalized_cached["bpm"]
                        cached["bpm_ver"] = BPM_PRECISION_VER
                except Exception:
                    pass
            valid_fields = TrackInfo.__dataclass_fields__
            kwargs = {k: v for k, v in normalized_cached.items() if k in valid_fields}
            kwargs.setdefault("path", path)
            return TrackInfo(**kwargs)

    duration = (mixxx_entry or {}).get("duration", 0.0)
    if duration <= 0:
        duration = ffprobe_duration(path)
    if duration < MIN_TRACK_DURATION_SEC or duration > MAX_TRACK_DURATION_SEC:
        return None

    parsed_artist, parsed_title = parse_track_title_artist(path)
    artist = (mixxx_entry or {}).get("artist") or parsed_artist
    title = (mixxx_entry or {}).get("title") or parsed_title

    bpm = (mixxx_entry or {}).get("bpm", 0.0)
    camelot = (mixxx_entry or {}).get("camelot", "")
    key_name = (mixxx_entry or {}).get("key_name", "")

    import librosa  # Loaded inside venv

    # Analyze core body (offset ~28s, up to 56s window) for +-0.01 BPM tempo, key, and RMS energy
    sample_offset = min(28.0, max(0.0, duration * 0.22))
    sample_dur = min(56.0, max(12.0, duration - sample_offset - 5.0))
    try:
        y = decode_pcm_segment(path, start_sec=sample_offset, duration_sec=sample_dur, sr=22050, channels=1)
    except Exception:
        return None

    if len(y) < 22050 * 6:
        return None

    rms_val = float(np.sqrt(np.mean(np.square(y)) + 1e-12))
    rms_db = float(20.0 * math.log10(max(rms_val, 1e-6)))
    energy = float(max(0.05, min(1.0, (rms_val - 0.03) / 0.22)))

    multi_bpm = estimate_track_bpm_multiwindow(path, duration, sr=22050, predecoded_first=y)
    if multi_bpm > 0:
        bpm = multi_bpm
    elif bpm <= 0:
        tempo, _ = librosa.beat.beat_track(y=y, sr=22050, hop_length=256)
        raw_bpm = normalize_bpm(float(np.atleast_1d(tempo)[0]))
        bpm = estimate_precise_bpm_from_pcm(y, sr=22050, coarse_bpm_hint=raw_bpm)
    else:
        bpm = round(normalize_bpm(float(bpm)), 2)

    if not camelot:
        chroma = librosa.feature.chroma_cqt(y=y, sr=22050)
        camelot, key_name = detect_camelot_from_chroma(chroma)

    # Fast intro silence / dead-air trim check (first 14 seconds)
    intro_trim = 0.0
    try:
        y_in = decode_pcm_segment(path, start_sec=0.0, duration_sec=min(14.0, duration * 0.2), sr=22050, channels=1)
        if len(y_in) > 2048:
            hop = 512
            frame_rms = librosa.feature.rms(y=y_in, frame_length=2048, hop_length=hop)[0]
            peak = float(np.max(frame_rms))
            thresh = max(peak * 0.08, 0.008)
            active = np.where(frame_rms >= thresh)[0]
            if len(active) > 0:
                intro_trim = max(0.0, float(active[0] * hop / 22050.0) - 0.08)
    except Exception:
        intro_trim = 0.0

    # Fast outro energy tail detection (last 32 seconds) so transitions happen BEFORE dead fade-out
    outro_win = min(32.0, duration * 0.3)
    outro_base = max(intro_trim + 25.0, duration - outro_win)
    outro_start = max(intro_trim + 25.0, duration - 16.0)
    try:
        y_out = decode_pcm_segment(path, start_sec=outro_base, duration_sec=outro_win, sr=22050, channels=1)
        if len(y_out) > 4096:
            hop = 512
            frame_rms = librosa.feature.rms(y=y_out, frame_length=2048, hop_length=hop)[0]
            # Find last point where track still carries >= 25% of its body energy
            energy_thresh = max(rms_val * 0.28, 0.015)
            active_out = np.where(frame_rms >= energy_thresh)[0]
            if len(active_out) > 0:
                last_active_sec = outro_base + float(active_out[-1] * hop / 22050.0)
                # Start mixing out before active energy ends (~10-14s window for 5s Drop-In / Crossfade)
                mix_len = max(10.0, min(14.0, 20.0 * 60.0 / max(bpm, 80.0)))
                outro_start = max(intro_trim + 25.0, min(duration - 13.0, last_active_sec - mix_len))
    except Exception:
        pass

    if cached and cached.get("user_cue_in") and cached.get("intro_trim") is not None:
        intro_trim = float(cached["intro_trim"])

    info = TrackInfo(
        path=path,
        title=title,
        artist=artist,
        duration=round(duration, 2),
        bpm=round(bpm, 2),
        camelot=camelot,
        key_name=key_name,
        energy=round(energy, 3),
        rms_db=round(rms_db, 2),
        intro_trim=round(intro_trim, 3),
        outro_start=round(outro_start, 3),
        mtime=mtime,
        size=size,
        bpm_ver=BPM_PRECISION_VER,
    )
    entry_dict = asdict(info)
    if cached and cached.get("user_cue_in"):
        entry_dict["user_cue_in"] = True
    cache[path] = entry_dict
    return info


def find_mix_windows_from_pcm(
    y: np.ndarray,
    sr: int,
    bpm: float,
    fallback_in: float = 0.0,
    fallback_out: Optional[float] = None,
) -> Tuple[float, float]:
    """
    Uses Harmonic-Percussive Source Separation (HPSS) to detect the cleanest DJ Mix-In
    and Mix-Out windows anywhere in the track where drums/percussion are strong and
    vocal harmonic energy (300-3200 Hz) is minimal.
    """
    import librosa

    dur = len(y) / float(sr)
    if fallback_out is None:
        fallback_out = max(fallback_in + 20.0, dur - 16.0)
    if dur < 30.0:
        return fallback_in, fallback_out

    n_fft = 1024
    hop = 512
    S = np.abs(librosa.stft(y, n_fft=n_fft, hop_length=hop))
    if S.shape[1] < 20:
        return fallback_in, fallback_out

    H, P = librosa.decompose.hpss(S, margin=(1.0, 2.0))
    freqs = librosa.fft_frequencies(sr=sr, n_fft=n_fft)
    vocal_mask = (freqs >= 300.0) & (freqs <= 3200.0)
    drum_mask = (freqs >= 40.0) & (freqs <= 200.0)

    vocal_harm = np.sqrt(np.mean(H[vocal_mask, :] ** 2, axis=0))
    perc_energy = np.sqrt(np.mean(P ** 2, axis=0))
    kick_energy = np.sqrt(np.mean(P[drum_mask, :] ** 2, axis=0))
    total_rms = np.sqrt(np.mean(S ** 2, axis=0)) + 1e-8

    onset_env = librosa.onset.onset_strength(
        S=librosa.amplitude_to_db(P, ref=np.max), sr=sr, hop_length=hop
    )
    fps = float(sr) / hop
    # Time-domain zero-phase percussive kick attack energy (immune to HPSS misclassifying
    # heavy sidechained sub-kicks as harmonic, while rejecting sustained melodic basslines).
    _, kick_atk_samples = _compute_kick_envelope(y, sr=sr)
    n_stft = S.shape[1]
    kick_punch_f = np.zeros(n_stft, dtype=np.float64)
    if len(kick_atk_samples) >= hop:
        n_fit = min(n_stft, len(kick_atk_samples) // hop)
        if n_fit > 0:
            kick_punch_f[:n_fit] = np.mean(
                kick_atk_samples[: n_fit * hop].reshape(n_fit, hop), axis=1
            )
            if n_fit < n_stft:
                kick_punch_f[n_fit:] = kick_punch_f[n_fit - 1]

    med_total = float(np.median(total_rms))
    med_vocal = float(np.median(vocal_harm)) + 1e-8
    med_perc = float(np.median(perc_energy)) + 1e-8
    med_kick = float(np.median(kick_energy)) + 1e-8
    # Use 2-second block median (not frame median!) for impulsive kick attacks so inter-beat gaps
    # never collapse the reference scale on clean/sparse drum mixes.
    blk2_f = max(1, int(2.0 * fps))
    n_blk2 = n_stft // blk2_f
    if n_blk2 >= 4:
        blk2_kp = np.mean(kick_punch_f[: n_blk2 * blk2_f].reshape(n_blk2, blk2_f), axis=1)
        pos_bkp = blk2_kp[blk2_kp > 1e-6]
        med_kpunch = float(np.median(pos_bkp)) + 1e-8 if len(pos_bkp) > 0 else (float(np.mean(kick_punch_f)) + 1e-8)
    else:
        med_kpunch = float(np.mean(kick_punch_f)) + 1e-8

    # 1. Detect Mix-In window strictly in the opening intro (60s only for genuine >=5min extended maxis)
    in_max_sec = 60.0 if dur >= 300.0 else 38.0
    in_end = min(int(in_max_sec * fps), int(0.25 * S.shape[1]))
    in_win = max(int(8.0 * fps), 1)
    head_win = max(int(2.0 * fps), 1)
    runway_win = max(int(18.0 * fps), in_win)
    blk3_f = max(1, int(3.0 * fps))
    best_in_t = fallback_in
    best_in_score = -1e9
    in_candidates: List[Tuple[float, float, bool]] = []
    for start in range(0, max(1, in_end - in_win), max(1, int(0.5 * fps))):
        sl = slice(start, start + in_win)
        sl_head = slice(start, min(start + head_win, start + in_win))
        r = float(np.mean(total_rms[sl]))
        if r < med_total * 0.40:
            continue
        # Ensure drums & kick rhythm are solidly present right at entry (avoid quiet/beatless dips)
        perc_head_r = float(np.mean(perc_energy[sl_head])) / med_perc
        kick_head_r = float(np.mean(kick_energy[sl_head])) / med_kick
        kp_head_r = float(np.mean(kick_punch_f[sl_head])) / med_kpunch
        if perc_head_r < 0.50:
            continue
        if kp_head_r < 0.35:
            continue
        if kick_head_r < 0.45 and kp_head_r < 0.55:
            continue
        drum_ratio = min(
            4.5,
            float(np.mean(perc_energy[sl]) + np.mean(kick_energy[sl]))
            / max(float(np.mean(vocal_harm[sl])), med_vocal * 0.25, 1e-6),
        )
        voc_pen = float(np.mean(vocal_harm[sl])) / med_vocal
        # Smooth vocal hinge (avoids discontinuous step spikes on brief mid-verse vocal pauses)
        voc_extra = max(0.0, (voc_pen - 0.72) * 3.0)
        kp_norm = min(2.4, float(np.mean(kick_punch_f[sl])) / med_kpunch)
        kp_head_norm = min(2.4, kp_head_r)
        perc_norm = min(2.0, float(np.mean(perc_energy[sl])) / med_perc)

        # Verify 18s percussion runway continuity so Mix-In does not walk straight into a beatless breakdown
        breakdown_pen = 0.0
        rw_end = min(S.shape[1], start + runway_win)
        if rw_end - start >= blk3_f * 3:
            min_blk_kp = 1e9
            min_blk_perc = 1e9
            for b0 in range(start, rw_end - blk3_f + 1, blk3_f):
                min_blk_kp = min(min_blk_kp, float(np.mean(kick_punch_f[b0 : b0 + blk3_f])) / med_kpunch)
                min_blk_perc = min(min_blk_perc, float(np.mean(perc_energy[b0 : b0 + blk3_f])) / med_perc)
            if min_blk_kp < 0.42 and min_blk_perc < 0.65:
                breakdown_pen = 2.0
            elif min_blk_kp < 0.55:
                breakdown_pen = 0.8

        t_sec = start / fps
        sc = (
            kp_norm * 1.95
            + kp_head_norm * 0.75
            + perc_norm * 0.65
            + drum_ratio * 1.45
            - voc_pen * 1.90
            - voc_extra
            - breakdown_pen
            - t_sec * 0.035
        )
        is_strong_clean = (
            kp_norm >= 0.85
            and kp_head_norm >= 0.80
            and voc_pen <= 0.90
            and breakdown_pen <= 0.0
        )
        in_candidates.append((t_sec, sc, is_strong_clean))
        if sc > best_in_score:
            best_in_score = sc
            best_in_t = t_sec

    if in_candidates:
        # Prefer the peak inside the FIRST strong-percussion clean intro cluster (Window #1)
        # so we enter on the opening drum/kick drop rather than skipping deep into Verse 1.
        qual_in_thresh = best_in_score - 1.15
        strong_cands = [c for c in in_candidates if c[2] and c[1] >= qual_in_thresh]
        if strong_cands:
            first_in_t = strong_cands[0][0]
            in_cluster = [c for c in strong_cands if c[0] <= first_in_t + 8.0]
            best_in_t = max(in_cluster, key=lambda x: x[1])[0]

    # 2. Detect Mix-Out window in the genuine outro zone, extended for long/maxi versions
    # so the PRIMARY post-chorus DJ mix window is captured instead of drifting to a backup coda.
    if dur >= 240.0:
        mix_len_sec = max(14.0, min(20.0, 32.0 * 60.0 / max(bpm, 80.0)))
        end_margin_sec = 20.0
        out_start_sec = max(180.0, dur * 0.56)
    elif dur >= 180.0:
        mix_len_sec = max(14.0, min(18.0, 32.0 * 60.0 / max(bpm, 80.0)))
        end_margin_sec = 4.0
        out_start_sec = max(dur * 0.65, dur - 95.0)
    else:
        mix_len_sec = max(10.0, min(14.0, 20.0 * 60.0 / max(bpm, 80.0)))
        end_margin_sec = 3.0
        out_start_sec = max(dur * 0.62, dur - 55.0)
    out_win = max(int(mix_len_sec * fps), 1)
    min_play_sec = best_in_t + (80.0 if dur >= 160.0 else max(25.0, dur * 0.45))
    out_start_f = max(int(min_play_sec * fps), int(out_start_sec * fps))
    out_end_f = max(out_start_f + 1, S.shape[1] - int(end_margin_sec * fps))

    head_out_win = max(int(4.0 * fps), 1)
    best_out_t = fallback_out
    best_out_score = -1e9
    for strict_rhythm in (True, False):
        if best_out_score > -1e8:
            break
        candidates: List[Tuple[float, float, bool]] = []
        min_rms_ratio = 0.22 if strict_rhythm else 0.10
        for start in range(out_start_f, max(out_start_f + 1, out_end_f - out_win), max(1, int(1.0 * fps))):
            sl = slice(start, start + out_win)
            sl_head = slice(start, min(start + head_out_win, start + out_win))
            r = float(np.mean(total_rms[sl]))
            if r < max(0.012, med_total * min_rms_ratio):
                continue
            perc_mean = float(np.mean(perc_energy[sl]))
            kick_mean = float(np.mean(kick_energy[sl]))
            perc_head = float(np.mean(perc_energy[sl_head]))
            kick_head = float(np.mean(kick_energy[sl_head]))
            if strict_rhythm and (
                perc_mean < med_perc * 0.45
                or kick_mean < med_kick * 0.40
                or perc_head < med_perc * 0.42
                or kick_head < med_kick * 0.36
            ):
                continue
            voc_mean = float(np.mean(vocal_harm[sl]))
            drum_ratio = min(4.5, (perc_mean + 0.8 * kick_mean) / max(voc_mean, med_vocal * 0.28, 1e-4))
            voc_ratio = voc_mean / med_vocal
            pulse = float(np.std(onset_env[sl]))
            voc_penalty = voc_ratio * 3.5 + (3.0 if voc_ratio > 0.80 else 0.0)
            head_groove_bonus = 0.75 * min(1.5, (perc_head / med_perc + kick_head / med_kick) * 0.5)
            energy_drop_pen = 0.9 if float(np.mean(total_rms[sl_head])) < med_total * 0.26 else 0.0
            sc = drum_ratio * 2.5 + min(3.0, pulse * 0.3) + head_groove_bonus - voc_penalty - energy_drop_pen
            is_clean = (
                voc_ratio <= 0.92
                and perc_mean >= med_perc * 0.52
                and kick_mean >= med_kick * 0.45
                and perc_head >= med_perc * 0.48
                and kick_head >= med_kick * 0.42
            )
            candidates.append((start / fps, sc, is_clean))

        if candidates:
            peak_t, peak_sc, _ = max(candidates, key=lambda x: x[1])
            best_out_t = peak_t
            best_out_score = peak_sc
            # Prefer the peak inside the FIRST sustained clean DJ window (Window #1) on extended >=240s mixes;
            # on compact <240s radio/club edits, only prefer an earlier clean window if nearly as clean as peak_sc.
            qual_thresh = peak_sc - (1.8 if dur >= 240.0 else 0.55)
            clean_cands = [c for c in candidates if c[2] and c[1] >= qual_thresh]
            if clean_cands:
                first_t = clean_cands[0][0]
                cluster = [c for c in clean_cands if c[0] <= first_t + 26.0]
                best_cluster_t, best_cluster_sc, _ = max(cluster, key=lambda x: x[1])
                best_out_t = best_cluster_t
                best_out_score = best_cluster_sc

    min_tail_guard = 20.0 if dur >= 240.0 else (16.0 if dur >= 180.0 else 13.0)
    best_out_t = max(best_in_t + 25.0, min(dur - min_tail_guard, best_out_t))
    return round(best_in_t, 3), round(best_out_t, 3)


def find_short_mix_out_from_pcm(
    y: np.ndarray,
    sr: int,
    bpm: float,
    mix_in_sec: float = 0.0,
    normal_out_sec: Optional[float] = None,
) -> float:
    """
    Detects the end of the FIRST chorus (1er refrain) + clean post-chorus rhythmic break
    for dynamic short-mix sets so tracks never linger past their first chorus.
    """
    import librosa

    arr = np.asarray(y, dtype=np.float32)
    if arr.ndim == 2:
        arr = 0.5 * (arr[:, 0] + arr[:, 1])
    dur = len(arr) / float(sr)
    base_in = max(0.0, float(mix_in_sec or 0.0))
    if dur < 48.0:
        return round(max(base_in + 14.0, dur - 10.0), 3)

    step = max(1, int(round(sr / 11025.0))) if sr > 16000 else 1
    sr_eval = sr / float(step)
    scan_limit_sec = min(dur, base_in + 142.0)
    y_eval = arr[: int(round(scan_limit_sec * sr)) : step]
    if len(y_eval) < int(sr_eval * 30.0):
        return round(max(base_in + 20.0, dur - 12.0), 3)

    n_fft = 1024
    hop = 512
    S = np.abs(librosa.stft(y_eval, n_fft=n_fft, hop_length=hop))
    if S.shape[1] < 24:
        return round(max(base_in + 25.0, min(dur - 12.0, base_in + 68.0)), 3)

    H, P = librosa.decompose.hpss(S, margin=(1.0, 2.0))
    freqs = librosa.fft_frequencies(sr=sr_eval, n_fft=n_fft)
    vocal_mask = (freqs >= 300.0) & (freqs <= 3200.0)
    drum_mask = (freqs >= 40.0) & (freqs <= 200.0)

    vocal_harm = np.sqrt(np.mean(H[vocal_mask, :] ** 2, axis=0))
    perc_energy = np.sqrt(np.mean(P ** 2, axis=0))
    kick_energy = np.sqrt(np.mean(P[drum_mask, :] ** 2, axis=0))
    total_rms = np.sqrt(np.mean(S ** 2, axis=0)) + 1e-8

    fps = float(sr_eval) / hop
    bin_frames = max(1, int(round(0.5 * fps)))
    n_bins = max(4, S.shape[1] // bin_frames)
    trim = n_bins * bin_frames

    rms_b = np.mean(total_rms[:trim].reshape(n_bins, bin_frames), axis=1)
    voc_b = np.mean(vocal_harm[:trim].reshape(n_bins, bin_frames), axis=1)
    perc_b = np.mean(perc_energy[:trim].reshape(n_bins, bin_frames), axis=1)
    kick_b = np.mean(kick_energy[:trim].reshape(n_bins, bin_frames), axis=1)
    bin_sec = bin_frames / fps

    def _smooth(x: np.ndarray, k: int = 7) -> np.ndarray:
        if len(x) < k:
            return x.copy()
        pad = k // 2
        xp = np.pad(x, (pad, pad), mode="edge")
        return np.convolve(xp, np.ones(k, dtype=np.float64) / k, mode="valid")[: len(x)]

    rms_s = _smooth(rms_b, 7)
    voc_s = _smooth(voc_b, 7)
    perc_s = _smooth(perc_b, 7)
    kick_s = _smooth(kick_b, 5)

    min_play = 38.0 if dur >= 105.0 else max(26.0, dur * 0.34)
    min_out = base_in + min_play
    tail_guard = 13.0 if dur >= 150.0 else 10.0
    ceiling_play = 113.0 if dur >= 220.0 else 97.0
    max_out = min(dur - tail_guard, base_in + ceiling_play)
    if normal_out_sec is not None and normal_out_sec > 0.0:
        max_out = min(max_out, max(min_out, float(normal_out_sec)))
    if max_out <= min_out + 2.0:
        return round(max(base_in + 20.0, min(dur - 10.0, min_out)), 3)

    z0 = max(0, min(n_bins - 4, int(round((base_in + 10.0) / bin_sec))))
    z1 = max(z0 + 4, min(n_bins, int(round(max_out / bin_sec))))
    base_rms = float(np.median(rms_s[z0:z1])) + 1e-6
    base_voc = float(np.median(voc_s[z0:z1])) + 1e-6
    base_perc = float(np.median(perc_s[z0:z1])) + 1e-6
    base_kick = float(np.median(kick_s[z0:z1])) + 1e-6

    chorus_curve = np.zeros(n_bins, dtype=np.float64)
    for b in range(n_bins):
        prev_lo = max(0, b - int(round(18.0 / bin_sec)))
        prev_hi = max(prev_lo + 1, b - int(round(5.0 / bin_sec)))
        prev_rms = float(np.median(rms_s[prev_lo:prev_hi])) + 1e-6 if b > prev_lo else base_rms
        lift = float(rms_s[b]) / prev_rms
        chorus_curve[b] = (
            0.46 * min(2.2, float(rms_s[b]) / base_rms)
            + 0.32 * min(2.2, float(voc_s[b]) / base_voc)
            + 0.22 * min(2.2, float(perc_s[b]) / base_perc)
            + 0.38 * max(0.0, min(0.85, lift - 1.08))
        )

    c_lo_t = min(max_out - 12.0, base_in + (28.0 if dur >= 110.0 else 18.0))
    c_hi_t = min(max_out - 4.0, base_in + 88.0)
    cb0 = max(0, min(n_bins - 2, int(round(c_lo_t / bin_sec))))
    cb1 = max(cb0 + 2, min(n_bins, int(round(c_hi_t / bin_sec))))

    seg_curve = chorus_curve[cb0:cb1]
    thresh = max(float(np.percentile(seg_curve, 66)), float(np.median(seg_curve)) * 1.06)
    min_cluster_bins = max(8, int(round(6.0 / bin_sec)))  # >= 6s sustained chorus plateau

    clusters: List[Tuple[int, int]] = []
    cur_s: Optional[int] = None
    for b in range(cb0, cb1):
        if chorus_curve[b] >= thresh:
            if cur_s is None:
                cur_s = b
        else:
            if cur_s is not None:
                clusters.append((cur_s, b - 1))
                cur_s = None
    if cur_s is not None:
        clusters.append((cur_s, cb1 - 1))

    # Merge tiny 1-bin dips inside a sustained chorus plateau
    merged: List[Tuple[int, int]] = []
    for cs, ce in clusters:
        if merged and (cs - merged[-1][1]) <= 3:
            merged[-1] = (merged[-1][0], ce)
        else:
            merged.append((cs, ce))

    c1_cluster = next(((cs, ce) for (cs, ce) in merged if (ce - cs + 1) >= min_cluster_bins), None)
    if c1_cluster is not None:
        c1_s, c1_e = c1_cluster
        peak_b = c1_s + int(np.argmax(chorus_curve[c1_s : c1_e + 1]))
        peak_val = float(chorus_curve[peak_b])
        voc_peak = float(np.max(voc_s[c1_s : c1_e + 1]))
        end_limit_b = min(n_bins - 1, int(round(min(max_out, (c1_e + 1) * bin_sec + 10.0) / bin_sec)))
        c1_end_b = c1_e
        # Extend through the natural conclusion of the chorus while plateau & vocal hook stay active
        for b in range(c1_e + 1, end_limit_b + 1):
            if chorus_curve[b] < peak_val * 0.84 and voc_s[b] < voc_peak * 0.78:
                c1_end_b = b
                break
            c1_end_b = b
        c1_end_t = (c1_end_b + 1) * bin_sec
    else:
        # Fallback for flat/instrumental grooves: pick strongest 12s section inside first half & exit after it
        win12 = max(4, int(round(12.0 / bin_sec)))
        best_pos = cb0
        best_mean = -1.0
        for b in range(cb0, max(cb0 + 1, cb1 - win12 + 1)):
            val = float(np.mean(chorus_curve[b : b + win12]))
            if val > best_mean:
                best_mean = val
                best_pos = b
        c1_end_t = min(max_out, (best_pos + win12) * bin_sec + 4.0)

    c1_end_t = max(min_out, min(max_out, c1_end_t))
    # Leave at least 3.0s after the 1st chorus concludes before transitioning out
    target_exit_t = max(min_out, min(max_out, c1_end_t + 3.0))

    # Search cleanly starting >=3s after Chorus 1 end for a percussive, low-vocal exit window
    mix_win_sec = max(6.0, min(9.5, 16.0 * 60.0 / max(bpm, 80.0)))
    win_bins = max(4, int(round(mix_win_sec / bin_sec)))
    exit_lo = min(max_out, target_exit_t)
    exit_hi = min(max_out, target_exit_t + 11.0)
    eb0 = max(0, min(n_bins - 2, int(round(exit_lo / bin_sec))))
    eb1 = max(eb0, min(n_bins - 1, int(round(exit_hi / bin_sec))))

    best_short_t = target_exit_t
    best_short_sc = -1e9
    for b in range(eb0, eb1 + 1):
        sl = slice(b, min(n_bins, b + win_bins))
        p_ratio = float(np.mean(perc_b[sl])) / base_perc
        k_ratio = float(np.mean(kick_b[sl])) / base_kick
        v_ratio = float(np.mean(voc_b[sl])) / base_voc
        t_cand = b * bin_sec
        drift_pen = abs(t_cand - target_exit_t) * 0.085 + (0.045 * max(0.0, t_cand - target_exit_t))
        sc = (p_ratio + 0.8 * k_ratio) * 1.4 - v_ratio * 2.4 - drift_pen
        if sc > best_short_sc:
            best_short_sc = sc
            best_short_t = t_cand

    best_short_t = max(min_out, min(max_out, max(target_exit_t - 0.5, best_short_t)))
    return round(best_short_t, 3)


def ensure_track_mix_windows(track: TrackInfo, want_short: bool = False) -> TrackInfo:
    """Refines a track's intro_trim (mix_in), outro_start (mix_out), and optional short_outro_start using HPSS."""
    need_full = not (track.hpss_done and track.hpss_ver >= 10)
    need_short = want_short and (
        float(getattr(track, "short_outro_start", 0.0) or 0.0) <= 0.0 or int(getattr(track, "hpss_ver", 0) or 0) < 10
    )
    if not need_full and not need_short:
        return track
    try:
        y = decode_pcm_segment(track.path, start_sec=0.0, duration_sec=None, sr=11025, channels=1)
        if len(y) > 11025 * 30:
            real_dur = round(len(y) / 11025.0, 2)
            track.duration = real_dur
            if need_full:
                mix_in, mix_out = find_mix_windows_from_pcm(
                    y, 11025, track.bpm, fallback_in=track.intro_trim, fallback_out=track.outro_start
                )
                track.intro_trim = mix_in
                track.outro_start = mix_out
                track.hpss_done = True
                track.hpss_ver = 10
            if want_short or need_full:
                track.short_outro_start = find_short_mix_out_from_pcm(
                    y,
                    11025,
                    track.bpm,
                    mix_in_sec=track.intro_trim,
                    normal_out_sec=track.outro_start,
                )
                track.hpss_ver = 10
            cache = load_analysis_cache()
            cache[track.path] = asdict(track)
            save_analysis_cache(cache)
    except Exception:
        pass
    return track


# ---------------------------------------------------------------------------
# Background DJ Cue Pre-Listening (Pré-écoute silencieuse en arrière-plan)
# ---------------------------------------------------------------------------

def _audition_vocal_envelope(seg: np.ndarray, sr: int, blk_sec: float = 0.75) -> Tuple[np.ndarray, np.ndarray]:
    """
    Computes harmonic vocal-band (300-3200 Hz) RMS vs total RMS across beat-scale (~0.75s) blocks
    using HPSS so crisp percussion/claps/snares in 500-3000 Hz are not mistaken for singing.
    """
    mono = 0.5 * (seg[:, 0] + seg[:, 1]) if seg.ndim == 2 else np.asarray(seg, dtype=np.float32)
    step_ds = max(1, int(round(sr / 11025.0)))
    m_11k = mono[::step_ds]
    sr_11k = sr / float(step_ds)
    try:
        import librosa

        S = np.abs(librosa.stft(m_11k, n_fft=512, hop_length=256))
        if S.shape[1] >= 8:
            H, _ = librosa.decompose.hpss(S, margin=(1.0, 2.0))
            freqs = librosa.fft_frequencies(sr=sr_11k, n_fft=512)
            vm = (freqs >= 300.0) & (freqs <= 3200.0)
            voc_f = np.sqrt(np.mean(H[vm, :] ** 2, axis=0))
            tot_f = np.sqrt(np.mean(S ** 2, axis=0)) + 1e-6
            fps = sr_11k / 256.0
            blk_f = max(2, int(round(blk_sec * fps)))
            n_blk = max(1, len(tot_f) // blk_f)
            v_b = np.mean(voc_f[: n_blk * blk_f].reshape(n_blk, blk_f), axis=1)
            t_b = np.mean(tot_f[: n_blk * blk_f].reshape(n_blk, blk_f), axis=1) + 1e-6
            return v_b.astype(np.float32), t_b.astype(np.float32)
    except Exception:
        pass

    sos_v = butter(3, [320.0, min(3200.0, sr * 0.45)], btype="bandpass", fs=sr, output="sos")
    voc = sosfilt(sos_v, mono).astype(np.float32)
    blk_n = max(256, int(round(blk_sec * sr)))
    n_blk = max(1, len(mono) // blk_n)
    m_trim = mono[: n_blk * blk_n].reshape(n_blk, blk_n)
    v_trim = voc[: n_blk * blk_n].reshape(n_blk, blk_n)
    tot_rms = np.sqrt(np.mean(m_trim ** 2, axis=1)) + 1e-6
    voc_rms = np.sqrt(np.mean(v_trim ** 2, axis=1))
    return voc_rms, tot_rms


def _measure_segment_beat_stability(seg: np.ndarray, bpm: float, sr: int) -> Tuple[float, float]:
    """Returns (cv, bpm_err_ratio) measuring steady 4/4 kick lock inside a cue candidate window."""
    if len(seg) < sr * 8:
        return 0.15, 0.10
    beats = extract_local_beat_samples(seg[: min(len(seg), int(18.0 * sr))], bpm_hint=bpm, sr=sr, allow_extrapolate=False)
    if len(beats) < 5:
        return 0.15, 0.10
    diffs = np.diff(beats)
    mean_d = float(np.mean(diffs))
    if mean_d <= 1.0:
        return 0.15, 0.10
    cv = float(np.std(diffs) / mean_d)
    nom_period = (60.0 / max(bpm, 70.0)) * sr
    med_d = float(np.median(diffs))
    bpm_err = abs(med_d / max(nom_period, 1.0) - 1.0)
    return cv, bpm_err


def _precompute_audition_features(
    seg: np.ndarray,
    sr: int = TARGET_SR,
    env_slice: Optional[np.ndarray] = None,
    post_env_slice: Optional[np.ndarray] = None,
) -> dict:
    """Precomputes per-candidate kick envelope and HPSS vocal envelope ONCE so O(N*M) pair scoring stays fast."""
    env = env_slice if (env_slice is not None and len(env_slice) == len(seg)) else _compute_kick_envelope(seg, sr=sr)[1]
    voc, tot = _audition_vocal_envelope(seg, sr=sr, blk_sec=0.75)
    min_post_k: Optional[float] = None
    if post_env_slice is not None and len(post_env_slice) >= int(2.5 * sr):
        blk_p = max(1, int(2.5 * sr))
        n_bp = len(post_env_slice) // blk_p
        if n_bp >= 1:
            min_post_k = min(
                float(np.mean(post_env_slice[i * blk_p : (i + 1) * blk_p])) for i in range(n_bp)
            )
    return {"env": env, "voc": voc, "tot": tot, "min_post_k": min_post_k}


def _score_cue_pair_audition(
    seg_a: np.ndarray,
    seg_b: np.ndarray,
    bpm: float,
    sr: int = TARGET_SR,
    in_stability: Optional[Tuple[float, float]] = None,
    in_kick_ref: Optional[float] = None,
    in_post_seg: Optional[np.ndarray] = None,
    pre_a: Optional[dict] = None,
    pre_b: Optional[dict] = None,
) -> dict:
    """
    Silently auditions a candidate (mix_out A, mix_in B) audio pair on an ~8-10s blend window:
    - Kick phase lock (<180 Hz transient envelope zero-lag alignment)
    - HPSS harmonic vocal clash & solo-outro check (ignores percussive claps/snares)
    - Outgoing Track A groove continuity across beat-scale blocks (preserves clean drum breaks)
    - Incoming Track B rhythmic punch & 4/4 beatgrid stability
    """
    n = min(len(seg_a), len(seg_b))
    if n < sr * 3:
        return {"score": -99.0, "kick_lock": 0.0, "vocal_clash": 1.0, "out_vocal": 1.0, "out_groove": 0.0, "in_punch": 0.0}

    sa = seg_a[:n]
    sb = seg_b[:n]

    env_a = pre_a["env"][:n] if (pre_a is not None and len(pre_a["env"]) >= n) else _compute_kick_envelope(sa, sr=sr)[1]
    env_b = pre_b["env"][:n] if (pre_b is not None and len(pre_b["env"]) >= n) else _compute_kick_envelope(sb, sr=sr)[1]
    # Decimate smooth kick envelopes to ~5.5 kHz for fast 2ms-step lag correlation (~4x faster, identical lag curve)
    ds_k = max(1, int(round(sr / 5512.5)))
    ea_ds = env_a[::ds_k]
    eb_ds = env_b[::ds_k]
    sr_k = sr / float(ds_k)
    max_lag_aud = int(round(0.035 * sr_k))
    if len(ea_ds) > 2 * max_lag_aud + 32 and len(eb_ds) > 2 * max_lag_aud + 32:
        ea = ea_ds - np.mean(ea_ds)
        eb = eb_ds - np.mean(eb_ds)
        ea_mid = ea[max_lag_aud : len(ea) - max_lag_aud]
        norm_a = float(np.linalg.norm(ea_mid)) + 1e-8
        step_l = max(1, int(round(0.002 * sr_k)))
        best_kl = -1.0
        for lag in range(-max_lag_aud, max_lag_aud + 1, step_l):
            eb_sl = eb[max_lag_aud - lag : len(ea) - max_lag_aud - lag]
            c = float(np.dot(ea_mid, eb_sl)) / (norm_a * (float(np.linalg.norm(eb_sl)) + 1e-8))
            if c > best_kl:
                best_kl = c
        kick_lock = max(-1.0, min(1.0, best_kl))
    elif len(env_a) > 64 and len(env_b) > 64:
        ea = env_a - np.mean(env_a)
        eb = env_b - np.mean(env_b)
        denom = float(np.linalg.norm(ea) * np.linalg.norm(eb)) + 1e-8
        kick_lock = max(-1.0, min(1.0, float(np.dot(ea, eb) / denom)))
    else:
        kick_lock = 0.0

    head_kick_n = min(n, max(64, int(0.14 * sr)))
    ea_head = float(np.max(env_a[:head_kick_n])) / (float(np.median(env_a)) + 1e-6) if len(env_a) else 0.0
    eb_head = float(np.max(env_b[:head_kick_n])) / (float(np.median(env_b)) + 1e-6) if len(env_b) else 0.0
    downbeat_lock = min(2.0, 0.25 * (min(4.0, ea_head) + min(4.0, eb_head)))

    voc_a, tot_a = (pre_a["voc"], pre_a["tot"]) if pre_a is not None else _audition_vocal_envelope(sa, sr=sr, blk_sec=0.75)
    voc_b, tot_b = (pre_b["voc"], pre_b["tot"]) if pre_b is not None else _audition_vocal_envelope(sb, sr=sr, blk_sec=0.75)
    n_blk = min(len(voc_a), len(voc_b))
    va_r = voc_a[:n_blk] / tot_a[:n_blk]
    vb_r = voc_b[:n_blk] / tot_b[:n_blk]
    # Pure drum breaks show harmonic ratio ~0.18-0.30; sung choruses exceed ~0.42-0.65
    out_vocal = float(np.mean(np.maximum(0.0, va_r - 0.34)))
    early_b = max(1, min(n_blk, int(round(6.0 / 0.75))))
    in_vocal_early = float(np.mean(np.maximum(0.0, vb_r[:early_b] - 0.36)))
    clash_vec = np.maximum(0.0, va_r - 0.32) * np.maximum(0.0, vb_r - 0.32)
    vocal_clash = float(np.mean(clash_vec) * 4.5)

    # Beat-scale (0.75s) groove continuity avoids falsely penalizing clean open drum breaks
    med_tot_a = float(np.median(tot_a[:n_blk])) + 1e-6
    min_a_ratio = float(np.min(tot_a[:early_b])) / med_tot_a
    out_groove = (
        min(1.5, float(np.mean(env_a[: min(len(env_a), int(6.0 * sr))])) / (float(np.median(env_a)) + 1e-6) * 0.45)
        + (0.5 if min_a_ratio >= 0.48 else -1.4)
    )

    punch_b = max(1, min(n_blk, int(round(4.0 / 0.75))))
    med_tot_b = float(np.median(tot_b[:n_blk])) + 1e-6
    min_b_ratio = float(np.min(tot_b[:n_blk])) / med_tot_b
    in_punch = min(1.5, float(np.mean(env_b[: min(len(env_b), int(4.0 * sr))])) / (float(np.median(env_b)) + 1e-6) * 0.55)
    if float(np.mean(tot_b[:punch_b])) < med_tot_b * 0.45 or min_b_ratio < 0.50:
        in_punch -= 1.4

    beat_lock_bonus = 0.0
    if in_stability is not None:
        cv_b, err_b = in_stability
        if cv_b <= 0.085 and err_b <= 0.04:
            beat_lock_bonus = 1.25
        elif err_b > 0.06 or cv_b > 0.105:
            beat_lock_bonus = -0.85

    kick_a_mean = float(np.mean(env_a[: min(len(env_a), int(6.0 * sr))]))
    kick_b_mean = float(np.mean(env_b[: min(len(env_b), int(6.0 * sr))]))
    groove_ratio = min(kick_a_mean, kick_b_mean) / (max(kick_a_mean, kick_b_mean) + 1e-6)

    # Track-relative percussion strength bonus: distinguishes heavy kick drops from light verses
    rel_perc_bonus = 0.0
    if in_kick_ref is not None and in_kick_ref > 1e-6:
        rel_k = kick_b_mean / float(in_kick_ref)
        rel_perc_bonus = min(1.35, max(-0.85, (rel_k - 0.65) * 1.45))

    # Post-window percussion continuity guard: penalize entering right before a beatless breakdown
    post_drop_pen = 0.0
    if kick_b_mean > 1e-6:
        min_post_k: Optional[float] = pre_b.get("min_post_k") if pre_b is not None else None
        if min_post_k is None and in_post_seg is not None and len(in_post_seg) >= int(3.0 * sr):
            _, env_post = _compute_kick_envelope(in_post_seg, sr=sr)
            if len(env_post) >= int(2.5 * sr):
                blk_p = max(1, int(2.5 * sr))
                n_bp = len(env_post) // blk_p
                if n_bp >= 1:
                    min_post_k = min(
                        float(np.mean(env_post[i * blk_p : (i + 1) * blk_p])) for i in range(n_bp)
                    )
        if min_post_k is not None and min_post_k < kick_b_mean * 0.42:
            post_drop_pen = 1.15

    score = (
        kick_lock * 2.2
        + downbeat_lock * 0.85
        + out_groove * 1.15
        + in_punch * 1.15
        + groove_ratio * 0.65
        + beat_lock_bonus
        + rel_perc_bonus
        - post_drop_pen
        - out_vocal * 4.5
        - in_vocal_early * 2.5
        - vocal_clash * 5.0
    )
    return {
        "score": round(float(score), 4),
        "kick_lock": round(float(kick_lock), 4),
        "vocal_clash": round(float(vocal_clash), 4),
        "out_vocal": round(float(out_vocal), 4),
        "out_groove": round(float(out_groove), 4),
        "in_punch": round(float(in_punch), 4),
    }


def _extract_phrase_cue_candidates(
    audio: np.ndarray,
    anchor_sec: float,
    min_sec: float,
    max_sec: float,
    bpm: float,
    sr: int = TARGET_SR,
    max_candidates: int = 8,
) -> List[int]:
    """
    Collects beat-snapped phrase candidate cue samples within [min_sec .. max_sec],
    always including the baseline snapped anchor_sec first.
    """
    n = len(audio)
    lo_s = max(0, min(n - 1, int(round(min_sec * sr))))
    hi_s = max(lo_s + 1, min(n - 1, int(round(max_sec * sr))))
    anchor_clamped = max(min_sec, min(max_sec, anchor_sec))
    base_sample = max(lo_s, min(hi_s, snap_beat_sample(audio, anchor_clamped, sr=sr, bpm_hint=bpm)))

    step_beats = 4
    eff_bpm = max(70.0, min(185.0, float(bpm)))
    phrase_sec = step_beats * (60.0 / eff_bpm)

    win_seg = audio[lo_s:hi_s]
    beats_local = extract_local_beat_samples(win_seg, bpm_hint=eff_bpm, sr=sr, allow_extrapolate=True)
    cands: List[int] = [base_sample]
    if len(beats_local) >= step_beats:
        min_sep = int(round(max(1.2, phrase_sec * 0.72) * sr))
        for b in beats_local[::step_beats]:
            abs_b = lo_s + int(b)
            if lo_s <= abs_b <= hi_s and all(abs(abs_b - c) >= min_sep for c in cands):
                cands.append(abs_b)
                if len(cands) >= max_candidates:
                    break
    else:
        span = max(0.0, (hi_s - lo_s) / float(sr))
        if span >= phrase_sec:
            cur_t = max(min_sec, anchor_clamped - span * 0.65)
            while cur_t <= min(max_sec, hi_s / float(sr)) and len(cands) < max_candidates:
                s = max(lo_s, min(hi_s, snap_beat_sample(audio, cur_t, sr=sr, bpm_hint=bpm)))
                if all(abs(s - c) >= int(phrase_sec * 0.7 * sr) for c in cands):
                    cands.append(s)
                cur_t += phrase_sec
    return cands[:max_candidates]


def prelisten_cue_pair_from_arrays(
    audio_a: np.ndarray,
    approx_out_sec: float,
    audio_b_intro: np.ndarray,
    approx_in_sec: float,
    bpm: float,
    sr: int = TARGET_SR,
    min_out_sec: float = 18.0,
    max_out_sec: Optional[float] = None,
    total_dur_a_sec: Optional[float] = None,
    short_mix: bool = False,
    pin_in: bool = False,
) -> dict:
    """
    Auditions candidate (mix_out A, mix_in B) phrase pairs silently in memory
    (Pré-écoute DJ) to avoid late drift on extended/long versions and lock phase.
    """
    dur_a = len(audio_a) / float(sr)
    dur_b = len(audio_b_intro) / float(sr)
    eval_dur_a = float(total_dur_a_sec) if total_dur_a_sec is not None else dur_a
    is_long = eval_dur_a >= 240.0

    # Downsample fast to <=22050 Hz strictly for millisecond scoring speed
    aud_sr = sr
    a_eval = audio_a
    b_eval = audio_b_intro
    if sr >= 44100:
        a_eval = audio_a[::2]
        b_eval = audio_b_intro[::2]
        aud_sr = sr // 2

    aud_len_sec = min(9.5, max(4.0, min(dur_a * 0.25, dur_b * 0.45)))
    aud_n = int(round(aud_len_sec * aud_sr))
    hi_out_sec = max(min_out_sec + 1.0, (max_out_sec if max_out_sec is not None else dur_a - aud_len_sec - 2.0))
    hi_out_sec = min(hi_out_sec, max(min_out_sec, dur_a - aud_len_sec - 0.5))

    # Check Track A baseline HPSS cue health independently so an early Track B intro dip
    # does not falsely drag Track A backward out of a clean drum outro into a vocal chorus.
    base_oc = max(0, min(max(0, len(a_eval) - aud_n), snap_beat_sample(a_eval, max(min_out_sec, min(hi_out_sec, approx_out_sec)), sr=aud_sr, bpm_hint=bpm)))
    base_ic = max(0, min(max(0, len(b_eval) - aud_n), snap_beat_sample(b_eval, max(0.0, min(max(0.0, dur_b - aud_len_sec - 0.5), approx_in_sec)), sr=aud_sr, bpm_hint=bpm)))
    base_m0 = _score_cue_pair_audition(a_eval[base_oc : base_oc + aud_n], b_eval[base_ic : base_ic + aud_n], bpm=bpm, sr=aud_sr)
    baseline_needs_rescue = (base_m0.get("out_vocal", 0.0) > 0.08) or (base_m0.get("out_groove", 0.0) < 0.25)

    if short_mix:
        back_win = 1.0
        fwd_win = 9.0
    else:
        back_win = (min(56.0, eval_dur_a * 0.16) if is_long else 26.0) if baseline_needs_rescue else (18.0 if is_long else 14.0)
        fwd_win = 22.0 if is_long else 14.0
    lo_out_sec = max(min_out_sec, approx_out_sec - back_win)
    up_out_sec = min(hi_out_sec, approx_out_sec + fwd_win)
    if lo_out_sec >= up_out_sec:
        lo_out_sec = max(min_out_sec, up_out_sec - 6.0)

    hi_in_sec = max(0.0, dur_b - aud_len_sec - 0.5)
    lo_in_sec = max(0.0, min(hi_in_sec, approx_in_sec - (8.0 if pin_in else 28.0)))
    up_in_sec = min(hi_in_sec, max(lo_in_sec + 2.0, approx_in_sec + (38.0 if dur_b >= 42.0 else 22.0)))

    out_cands_aud = _extract_phrase_cue_candidates(
        a_eval, approx_out_sec, lo_out_sec, up_out_sec, bpm=bpm, sr=aud_sr, max_candidates=(9 if is_long else 7)
    )
    if pin_in:
        pin_lo = max(0.0, min(hi_in_sec, approx_in_sec - 2.0))
        pin_up = min(hi_in_sec, max(pin_lo + 1.0, approx_in_sec + 2.5))
        in_cands_aud = _extract_phrase_cue_candidates(
            b_eval, approx_in_sec, pin_lo, pin_up, bpm=bpm, sr=aud_sr, max_candidates=6
        )
    else:
        in_cands_aud = _extract_phrase_cue_candidates(
            b_eval, approx_in_sec, lo_in_sec, up_in_sec, bpm=bpm, sr=aud_sr, max_candidates=12
        )
    # Single beat-tracking pass on b_eval (instead of 12 separate Beat This! forward passes!)
    beats_b_all = extract_local_beat_samples(b_eval, bpm_hint=bpm, sr=aud_sr, allow_extrapolate=False)
    nom_period_b = (60.0 / max(bpm, 70.0)) * aud_sr
    in_stabilities: dict = {}
    for ic in in_cands_aud:
        if len(b_eval) - ic < aud_sr * 8:
            in_stabilities[ic] = (0.15, 0.10)
            continue
        hi_ic = ic + int(18.0 * aud_sr)
        sub_b = beats_b_all[(beats_b_all >= ic) & (beats_b_all <= hi_ic)] if len(beats_b_all) else np.array([], dtype=np.int64)
        if len(sub_b) < 5:
            in_stabilities[ic] = (0.15, 0.10)
            continue
        diffs_b = np.diff(sub_b)
        mean_db = float(np.mean(diffs_b))
        if mean_db <= 1.0:
            in_stabilities[ic] = (0.15, 0.10)
        else:
            cv_b = float(np.std(diffs_b) / mean_db)
            err_b = abs(float(np.median(diffs_b)) / max(nom_period_b, 1.0) - 1.0)
            in_stabilities[ic] = (cv_b, err_b)

    in_kick_ref: Optional[float] = None
    env_b_all: Optional[np.ndarray] = None
    try:
        _, env_b_all = _compute_kick_envelope(b_eval, sr=aud_sr)
        blk_ref = max(1, int(4.0 * aud_sr))
        n_ref = len(env_b_all) // blk_ref
        if n_ref >= 2:
            blk_means = [float(np.mean(env_b_all[i * blk_ref : (i + 1) * blk_ref])) for i in range(n_ref)]
            in_kick_ref = float(np.percentile(blk_means, 85))
    except Exception:
        in_kick_ref = None
        env_b_all = None

    # Precompute per-candidate HPSS + kick features ONCE (O(N+M) instead of O(N*M) — ~13x faster!)
    post_len = int(round(8.0 * aud_sr))
    valid_oc = [oc for oc in out_cands_aud if oc + aud_n <= len(a_eval)]
    valid_ic = [ic for ic in in_cands_aud if ic + aud_n <= len(b_eval)]
    env_a_span: Optional[np.ndarray] = None
    a_span_lo = 0
    if valid_oc:
        a_span_lo = min(valid_oc)
        a_span_hi = max(valid_oc) + aud_n
        try:
            _, env_a_span = _compute_kick_envelope(a_eval[a_span_lo:a_span_hi], sr=aud_sr)
        except Exception:
            env_a_span = None

    pre_a_map = {}
    for oc in valid_oc:
        es_a = env_a_span[oc - a_span_lo : oc - a_span_lo + aud_n] if env_a_span is not None else None
        pre_a_map[oc] = _precompute_audition_features(a_eval[oc : oc + aud_n], sr=aud_sr, env_slice=es_a)

    pre_b_map = {}
    for ic in valid_ic:
        es_b = env_b_all[ic : ic + aud_n] if env_b_all is not None else None
        post_es_b = (
            env_b_all[ic + aud_n : min(len(env_b_all), ic + aud_n + post_len)]
            if (env_b_all is not None and (ic + aud_n + int(3.0 * aud_sr)) <= len(env_b_all))
            else None
        )
        pre_b_map[ic] = _precompute_audition_features(
            b_eval[ic : ic + aud_n], sr=aud_sr, env_slice=es_b, post_env_slice=post_es_b
        )

    scale = sr / float(aud_sr)
    best_out_aud = out_cands_aud[0]
    best_in_aud = in_cands_aud[0]
    base_metrics = None
    best_metrics = None
    tested = 0

    for oc in valid_oc:
        seg_a = a_eval[oc : oc + aud_n]
        oc_sec = oc / float(aud_sr)
        anchor_bias = (0.35 * max(0.0, 1.0 - abs(oc_sec - approx_out_sec) / 20.0)) if not baseline_needs_rescue else 0.0
        pa = pre_a_map[oc]
        for ic in valid_ic:
            seg_b = b_eval[ic : ic + aud_n]
            metrics = _score_cue_pair_audition(
                seg_a,
                seg_b,
                bpm=bpm,
                sr=aud_sr,
                in_stability=in_stabilities.get(ic),
                in_kick_ref=in_kick_ref,
                pre_a=pa,
                pre_b=pre_b_map[ic],
            )
            metrics["score"] = round(float(metrics["score"] + anchor_bias), 4)
            tested += 1
            if base_metrics is None:
                base_metrics = metrics
            if best_metrics is None or metrics["score"] > best_metrics["score"]:
                best_metrics = metrics
                best_out_aud = oc
                best_in_aud = ic

    if best_metrics is None:
        best_metrics = {"score": 0.0, "kick_lock": 0.0, "vocal_clash": 0.0, "out_groove": 0.0, "in_punch": 0.0}
    if base_metrics is None:
        base_metrics = best_metrics

    out_sec_res = max(min_out_sec, min(hi_out_sec, best_out_aud / float(aud_sr)))
    in_sec_res = max(0.0, min(hi_in_sec, best_in_aud / float(aud_sr)))
    # Re-snap cleanly at full requested sample rate
    best_out_sr = max(
        int(round(min_out_sec * sr)),
        min(int(round(hi_out_sec * sr)), snap_beat_sample(audio_a, out_sec_res, sr=sr, bpm_hint=bpm)),
    )
    best_in_sr = max(
        0,
        min(int(round(hi_in_sec * sr)), int(round(best_in_aud * scale))),
    )
    return {
        "out_sample": int(best_out_sr),
        "in_sample": int(best_in_sr),
        "out_sec": round(best_out_sr / float(sr), 3),
        "in_sec": round(best_in_sr / float(sr), 3),
        "score": best_metrics["score"],
        "baseline_score": base_metrics["score"],
        "kick_lock": best_metrics["kick_lock"],
        "vocal_clash": best_metrics["vocal_clash"],
        "candidates_tested": tested,
    }


def _resample_intro_for_audition(audio: np.ndarray, ratio: float) -> np.ndarray:
    if abs(ratio - 1.0) <= 0.004 or len(audio) < 64:
        return audio
    new_n = max(64, int(round(len(audio) / max(0.80, min(1.25, ratio)))))
    x_old = np.linspace(0.0, 1.0, len(audio), dtype=np.float64)
    x_new = np.linspace(0.0, 1.0, new_n, dtype=np.float64)
    if audio.ndim == 1:
        return np.interp(x_new, x_old, audio).astype(np.float32)
    chans = [np.interp(x_new, x_old, audio[:, c]) for c in range(audio.shape[1])]
    return np.stack(chans, axis=1).astype(np.float32)


def prelisten_track_pair_background(
    audio_a: np.ndarray,
    approx_out_sec: float,
    track_b_path: str,
    track_b_bpm: float,
    approx_in_sec: float,
    playing_bpm: float,
    sr: int = TARGET_SR,
    min_out_sec: float = 18.0,
    max_out_sec: Optional[float] = None,
    preloaded_b_intro: Optional[np.ndarray] = None,
    short_mix: bool = False,
    pin_in: bool = False,
) -> dict:
    """
    Runs DJ background pre-listening between full decoded Track A and Track B's
    intro slice (optionally preloaded in background) to pick the best mix cue pair.
    """
    try:
        intro_raw = preloaded_b_intro
        if intro_raw is None or len(intro_raw) < 22050 * 8:
            intro_raw = decode_pcm_segment(track_b_path, start_sec=0.0, duration_sec=64.0, sr=22050, channels=2)
        if intro_raw is None or len(intro_raw) < 22050 * 8:
            fallback_out = snap_beat_sample(audio_a, approx_out_sec, sr=sr, bpm_hint=playing_bpm)
            return {"out_sample": fallback_out, "in_sec": approx_in_sec, "score": 0.0, "baseline_score": 0.0, "candidates_tested": 0}

        ratio = compute_stretch_ratio(track_b_bpm, playing_bpm)
        intro_aud = _resample_intro_for_audition(intro_raw, ratio)
        # Convert audio_a to 22050 Hz quickly if at 44100 Hz so both arrays match sr=22050
        aud_a = audio_a[::2] if sr == 44100 else audio_a
        aud_sr = 22050 if sr == 44100 else sr
        adj_in_sec = float(approx_in_sec) / max(ratio, 0.5)
        res = prelisten_cue_pair_from_arrays(
            aud_a,
            approx_out_sec=approx_out_sec,
            audio_b_intro=intro_aud,
            approx_in_sec=adj_in_sec,
            bpm=playing_bpm,
            sr=aud_sr,
            min_out_sec=min_out_sec,
            max_out_sec=max_out_sec,
            total_dur_a_sec=len(audio_a) / float(sr),
            short_mix=short_mix,
            pin_in=pin_in,
        )
        out_sample_full = snap_beat_sample(audio_a, res["out_sec"], sr=sr, bpm_hint=playing_bpm)
        lo_full = int(round(min_out_sec * sr))
        hi_full = int(round(max_out_sec * sr)) if max_out_sec is not None else (len(audio_a) - sr * 4)
        out_sample_full = max(lo_full, min(max(lo_full, hi_full), out_sample_full))
        res["out_sample"] = int(out_sample_full)
        res["out_sec"] = round(out_sample_full / float(sr), 3)
        # Convert stretched B sec back into raw Track B seconds so worker/ratio logic stays consistent
        res["in_sec_raw"] = round(res["in_sec"] * ratio, 3)
        return res
    except Exception:
        fallback_out = snap_beat_sample(audio_a, approx_out_sec, sr=sr, bpm_hint=playing_bpm)
        return {"out_sample": fallback_out, "in_sec": approx_in_sec, "in_sec_raw": approx_in_sec, "score": 0.0, "baseline_score": 0.0, "candidates_tested": 0}


def refine_cue_pair_on_tail(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    approx_in_sample: int,
    anchor_bpm: float,
    max_out_shift_sec: float = 8.0,
    sr: int = TARGET_SR,
    max_in_back_sec: float = 3.0,
    max_in_fwd_sec: float = 6.0,
) -> Tuple[int, int, dict]:
    """
    Final 44.1 kHz pre-listening pass once both out_tail and stretched audio_in exist in memory:
    auditions short forward shifts in out_tail (returned as seamless solo preroll_samples)
    and beat-locked Track B entries around approx_in_sample.
    """
    dur_tail = len(out_tail) / float(sr)
    if dur_tail < 14.0 or len(audio_in) - approx_in_sample < 12 * sr:
        return 0, approx_in_sample, {"score": 0.0, "baseline_score": 0.0, "candidates_tested": 0}

    max_shift = min(float(max_out_shift_sec), max(0.0, dur_tail - 12.0))
    if max_shift < 1.5:
        return 0, approx_in_sample, {"score": 0.0, "baseline_score": 0.0, "candidates_tested": 0}

    aud_n = int(round(8.0 * (sr // 2 if sr >= 44100 else sr)))
    aud_sr = sr // 2 if sr >= 44100 else sr
    a_ev = out_tail[::2] if sr >= 44100 else out_tail
    b_ev = audio_in[::2] if sr >= 44100 else audio_in

    out_cands = _extract_phrase_cue_candidates(
        a_ev, 0.0, 0.0, max_shift, bpm=anchor_bpm, sr=aud_sr, max_candidates=5
    )
    approx_in_sec = approx_in_sample / float(sr)
    hi_in_sec = max(approx_in_sec, len(audio_in) / float(sr) - 16.0)
    in_cands = _extract_phrase_cue_candidates(
        b_ev,
        approx_in_sec,
        max(0.0, approx_in_sec - float(max_in_back_sec)),
        min(hi_in_sec, approx_in_sec + float(max_in_fwd_sec)),
        bpm=anchor_bpm,
        sr=aud_sr,
        max_candidates=5,
    )
    valid_oc = [oc for oc in out_cands if oc + aud_n <= len(a_ev)]
    valid_ic = [ic for ic in in_cands if ic + aud_n <= len(b_ev)]
    in_stabilities = {}
    if valid_ic:
        b_span_lo = min(valid_ic)
        b_span_hi = min(len(b_ev), max(valid_ic) + int(18.0 * aud_sr))
        beats_b_span = extract_local_beat_samples(b_ev[b_span_lo:b_span_hi], bpm_hint=anchor_bpm, sr=aud_sr, allow_extrapolate=False) + b_span_lo
        nom_p = (60.0 / max(anchor_bpm, 70.0)) * aud_sr
        for ic in valid_ic:
            if len(b_ev) - ic < aud_sr * 8:
                in_stabilities[ic] = (0.15, 0.10)
                continue
            sub_b = beats_b_span[(beats_b_span >= ic) & (beats_b_span <= ic + int(18.0 * aud_sr))] if len(beats_b_span) else np.array([], dtype=np.int64)
            if len(sub_b) < 5:
                in_stabilities[ic] = (0.15, 0.10)
            else:
                diffs_b = np.diff(sub_b)
                mean_db = float(np.mean(diffs_b))
                in_stabilities[ic] = (0.15, 0.10) if mean_db <= 1.0 else (
                    float(np.std(diffs_b) / mean_db),
                    abs(float(np.median(diffs_b)) / max(nom_p, 1.0) - 1.0),
                )

    pre_a_map = {oc: _precompute_audition_features(a_ev[oc : oc + aud_n], sr=aud_sr) for oc in valid_oc}
    pre_b_map = {ic: _precompute_audition_features(b_ev[ic : ic + aud_n], sr=aud_sr) for ic in valid_ic}

    best_o = 0
    best_i = in_cands[0]
    base_m = None
    best_m = None
    tested = 0
    for oc in valid_oc:
        sa = a_ev[oc : oc + aud_n]
        pa = pre_a_map[oc]
        for ic in valid_ic:
            sm = _score_cue_pair_audition(
                sa,
                b_ev[ic : ic + aud_n],
                bpm=anchor_bpm,
                sr=aud_sr,
                in_stability=in_stabilities.get(ic),
                pre_a=pa,
                pre_b=pre_b_map[ic],
            )
            tested += 1
            if base_m is None:
                base_m = sm
            if best_m is None or sm["score"] > best_m["score"]:
                best_m = sm
                best_o = oc
                best_i = ic

    if best_m is None or base_m is None:
        return 0, approx_in_sample, {"score": 0.0, "baseline_score": 0.0, "candidates_tested": 0}

    # Only shift if audition meaningfully improves compatibility over baseline
    if best_m["score"] <= base_m["score"] + 0.12:
        return 0, approx_in_sample, {"score": base_m["score"], "baseline_score": base_m["score"], "candidates_tested": tested}

    scale = sr / float(aud_sr)
    out_shift = 0 if best_o == 0 else max(0, min(len(out_tail) - int(10 * sr), snap_beat_sample(out_tail, best_o / float(aud_sr), sr=sr, bpm_hint=anchor_bpm)))
    snapped_in = snap_beat_sample(audio_in, (best_i * scale) / float(sr), sr=sr, bpm_hint=anchor_bpm)
    in_lo_lim = max(0, approx_in_sample - int(round(float(max_in_back_sec) * sr)))
    in_hi_lim = min(len(audio_in) - sr * 12, approx_in_sample + int(round(float(max_in_fwd_sec) * sr)))
    refined_in = max(in_lo_lim, min(max(in_lo_lim, in_hi_lim), snapped_in))
    return out_shift, refined_in, {"score": best_m["score"], "baseline_score": base_m["score"], "candidates_tested": tested}


class BackgroundPreListener:
    """
    Preloads and prepares upcoming Track B intros asynchronously in a background thread
    while Track A plays, keeping live DJ cue pre-listening virtually zero-wait.
    """

    def __init__(self, max_workers: int = 1):
        self._lock = threading.Lock()
        self._futures: Dict[str, concurrent.futures.Future] = {}
        self._executor = concurrent.futures.ThreadPoolExecutor(max_workers=max_workers)

    def schedule_intro_preload(self, track_path: str, duration_sec: float = 64.0) -> bool:
        if not track_path:
            return False
        with self._lock:
            if track_path in self._futures:
                return True
            fut = self._executor.submit(
                decode_pcm_segment, track_path, 0.0, float(duration_sec), 22050, 2
            )
            self._futures[track_path] = fut
            return True

    def get_preloaded_intro(self, track_path: str, timeout_sec: float = 1.5) -> Optional[np.ndarray]:
        with self._lock:
            fut = self._futures.pop(track_path, None)
        if fut is None:
            return None
        try:
            return fut.result(timeout=max(0.0, float(timeout_sec)))
        except Exception:
            return None

    def shutdown(self) -> None:
        with self._lock:
            for fut in self._futures.values():
                fut.cancel()
            self._futures.clear()
        self._executor.shutdown(wait=False)


_CONCIERTO_QUERY_RE = re.compile(r"\bconcierto\s+dis(?:c|k)oth?(?:[eèé]?que|[eèé]?k|ec)\b")


def is_concierto_discoteque_query(raw_query: str) -> bool:
    """Returns True when the user invokes the 'Concierto Discoteque' radio-show variant."""
    norm = normalize_token(raw_query or "")
    return bool(_CONCIERTO_QUERY_RE.search(norm))


def is_short_mix_query(raw_query: str) -> bool:
    """Returns True when the user requests the dynamic short-mix variant (cuts right after 1st chorus)."""
    norm = normalize_token(raw_query or "")
    return bool(
        re.search(
            r"\b(?:mix(?:es)?\s+(?:courts?|rapides?|dynamiques?)|short\s+mix|format\s+court|1er\s+refrain|premier\s+refrain)\b",
            norm,
        )
    )


def _strip_trailing_device_hints(text: str) -> str:
    cleaned = (text or "").strip().strip("\"'«».,!?")
    cleaned = re.sub(
        r"\b(?:sur\s+(?:mon|le)\s+(?:pc|ordi|t[eé]l(?:[eé]phone)?|mobile|portable|smartphone|android|enceintes?)|s[' ]?il\s+te\s+pla[iî]t|stp)\b.*$",
        "",
        cleaned,
        flags=re.IGNORECASE,
    ).strip().strip("\"'«».,!?")
    return cleaned


_TRACK_COUNT_PATTERN = re.compile(
    r"(?:^|\s)(?:(?:pour|de|d'|avec|sur|limite\s+[àa])\s+)?(\d{1,3})\s+(?:titres?|morceaux?|pistes?|chansons?|sons?|tracks?)\b",
    flags=re.IGNORECASE,
)


def extract_requested_track_count(raw_query: str) -> Optional[int]:
    """
    Extracts an explicit track count if the user specified one (e.g. '5 titres',
    '12 morceaux', '8 tracks'). Returns None when no count is requested, allowing
    the mix to run continuously. Never matches folder numbers like '125 BPM' or '80s'.
    """
    m = _TRACK_COUNT_PATTERN.search(raw_query or "")
    if not m:
        return None
    val = int(m.group(1))
    return val if val >= 1 else None


def _strip_track_count_clause(text: str) -> str:
    cleaned = _TRACK_COUNT_PATTERN.sub(" ", text or "")
    cleaned = re.sub(r"\s{2,}", " ", cleaned).strip()
    return cleaned.strip("\"'«».,!?")


def extract_requested_folder_and_start_track(raw_query: str) -> Tuple[str, str]:
    """
    Extracts (folder_hint, start_track_hint) from natural queries such as:
    - "lance Concierto Discoteque Hits-Remix en commençant par Celebration"
    - "lance un mix avec discoteque-80s et commence par Don't Go"
    - "lance Concierto Discoteque 125 BPM best 80's"
    """
    q = _strip_track_count_clause(_strip_trailing_device_hints(raw_query or ""))
    if not q:
        return "", ""

    start_track = ""
    start_patterns = [
        r"(?:,?\s*(?:et\s+)?)(?:en\s+)?(?:commen[cç]ant|d[eé]marrant|partant|d[eé]butant)\s+(?:(?:par|avec|sur|de)\s+)?(.+)$",
        r"(?:,?\s*(?:et\s+)?)(?:tu\s+)?(?:commences?|d[eé]marres?|d[eé]butes?|pars)\s+(?:(?:par|avec|sur|de)\s+)?(.+)$",
        r"(?:,?\s*)(?:avec\s+)?(?:comme\s+)?(?:premier\s+(?:titre|morceau|son|track)|titre\s+de\s+d[eé]part)\s*[:=]?\s*(.+)$",
    ]
    for pat in start_patterns:
        m_st = re.search(pat, q, flags=re.IGNORECASE)
        if m_st:
            cand_st = _strip_trailing_device_hints(m_st.group(1))
            cand_st = re.sub(
                r"^(?:le\s+(?:titre|morceau|son)|la\s+(?:chanson|piste)|l['’]?\s*(?:audio|ouverture))\s+",
                "",
                cand_st,
                flags=re.IGNORECASE,
            ).strip().strip("\"'«».,!?")
            if cand_st:
                start_track = cand_st
                q = _strip_track_count_clause(_strip_trailing_device_hints(q[: m_st.start()]))
                break

    if not q:
        return "", start_track

    # Variant pattern: "lance Concierto Discoteque [avec/dans/du/de] <folder>"
    m_cd = re.search(
        r"\bconcierto\s+dis(?:c|k)oth?(?:[eèé]?que|[eèé]?k|ec)\b\s*(?:(?:avec|dans|du|de|sur)\s+)?(?:le\s+(?:r[eé]pertoire|dossier)\s+)?(.*)$",
        q,
        flags=re.IGNORECASE,
    )
    if m_cd:
        folder = _strip_trailing_device_hints(m_cd.group(1))
        if normalize_token(folder) in {
            "", "pc", "mon pc", "le pc", "telephone", "mon telephone", "le telephone",
            "mobile", "mon mobile", "smartphone", "mon smartphone", "le smartphone", "android",
        }:
            return "", start_track
        return folder, start_track

    # Explicit pattern: "... mix [court/rapide] avec/dans/du/de <folder>"
    m = re.search(
        r"\bmix(?:es)?(?:\s+(?:courts?|rapides?|dynamiques?|continu|dj|openaudio))*\s+(?:avec|dans|du|de|sur)\s+(?:le\s+(?:r[eé]pertoire|dossier)\s+)?(.+)$",
        q,
        flags=re.IGNORECASE,
    )
    if m:
        cand_folder = _strip_trailing_device_hints(m.group(1))
        if normalize_token(cand_folder) in {"", "pc", "mon pc", "telephone", "mon telephone", "mobile"}:
            return "", start_track
        return cand_folder, start_track

    # Check if user wrote "dans le répertoire X" / "du dossier X"
    m2 = re.search(r"\b(?:dans|du|de)\s+(?:le\s+)?(?:r[eé]pertoire|dossier)\s+(.+)$", q, flags=re.IGNORECASE)
    if m2:
        return _strip_trailing_device_hints(m2.group(1)), start_track

    # If the query isn't a full natural sentence (e.g. direct folder name passed to CLI), check directly
    lower_norm = normalize_token(q)
    generic_triggers = {
        "lance un mix", "lance moi un mix", "mets un mix", "mets moi un mix",
        "fais un mix", "fais moi un mix", "genere un mix", "cree un mix",
        "joue un mix", "mix", "mix dj", "openaudio", "mix openaudio",
        "lance un mix dj", "lance un mix openaudio", "un mix",
        "lance un mix continu", "fais un mix continu", "mix continu",
        "lance un mix court", "lance des mix courts", "fais un mix court", "fais des mix courts",
        "mix court", "mix courts",
    }
    if lower_norm in generic_triggers:
        return "", start_track

    # If query mentions generic mix words without naming a folder
    if re.match(r"^(?:pixel\s+)?(?:lance|lances|mets|met|fais|fai|genere|cree|joue)(?:\s+moi)?\s+(?:un|des)\s+mix(?:es)?(?:\s+(?:dj|openaudio|continu|courts?|rapides?|dynamiques?|aleatoire|au\s+hasard|sur\s+mon\s+pc|sur\s+mon\s+tel.*))*$", lower_norm):
        return "", start_track

    return q, start_track


def extract_requested_folder_query(raw_query: str) -> str:
    """Extracts the folder name after 'lance un mix avec ...' or 'lance Concierto Discoteque ...', or ''."""
    folder, _ = extract_requested_folder_and_start_track(raw_query)
    return folder


def resolve_music_folder(folder_hint: str) -> Optional[str]:
    """Resolves a requested folder path (absolute/USB/home) or name inside ~/Musique (exact, fuzzy, accent-insensitive)."""
    if not folder_hint:
        return None

    expanded = os.path.expanduser(folder_hint)
    if os.path.isdir(expanded):
        return expanded

    if not os.path.isdir(BASE_MUSIC_DIR):
        return None

    direct = os.path.join(BASE_MUSIC_DIR, folder_hint)
    if os.path.isdir(direct):
        return direct

    hint_norm = normalize_token(folder_hint)
    if not hint_norm:
        return None

    candidates: List[Tuple[int, str]] = []
    for entry in os.listdir(BASE_MUSIC_DIR):
        full = os.path.join(BASE_MUSIC_DIR, entry)
        if not os.path.isdir(full):
            continue
        entry_norm = normalize_token(entry)
        if entry_norm == hint_norm:
            return full
        if hint_norm in entry_norm or entry_norm in hint_norm:
            score = 100 - abs(len(entry_norm) - len(hint_norm))
            candidates.append((score, full))
        else:
            # Word overlap score
            hint_words = set(hint_norm.split())
            entry_words = set(entry_norm.split())
            overlap = len(hint_words & entry_words)
            if overlap > 0:
                score = overlap * 30 - len(hint_words ^ entry_words)
                candidates.append((score, full))

    if candidates:
        candidates.sort(key=lambda x: x[0], reverse=True)
        return candidates[0][1]
    return None


def resolve_concierto_discoteque_folders(base_dir: Optional[str] = None) -> List[str]:
    """Resolves existing curated Radio Concierto Discoteque folders inside ~/Musique."""
    root = os.path.expanduser(base_dir or BASE_MUSIC_DIR)
    if not os.path.isdir(root):
        return []

    by_lower: Dict[str, str] = {}
    by_norm: Dict[str, str] = {}
    for entry in sorted(os.listdir(root)):
        full = os.path.join(root, entry)
        if not os.path.isdir(full):
            continue
        by_lower.setdefault(entry.lower(), full)
        by_norm.setdefault(normalize_token(entry), full)

    resolved: List[str] = []
    seen_real: set = set()
    for name in CONCIERTO_DISCOTEQUE_FOLDERS:
        cand = by_lower.get(name.lower()) or by_norm.get(normalize_token(name))
        if not cand and normalize_token(name) == "eart wind and fire":
            cand = by_norm.get("earth wind and fire")
        if cand:
            real = os.path.realpath(cand)
            if real not in seen_real:
                seen_real.add(real)
                resolved.append(cand)
    return resolved


def collect_concierto_discoteque_files(folders: Optional[List[str]] = None) -> Tuple[List[str], List[str]]:
    """Collects non-karaoke audio tracks across the curated Concierto Discoteque folders."""
    resolved = [os.path.expanduser(p) for p in (folders if folders is not None else resolve_concierto_discoteque_folders()) if p and os.path.isdir(os.path.expanduser(p))]
    files: List[str] = []
    seen_real: set = set()
    for folder in resolved:
        for f in collect_audio_files(folder, recursive=True):
            low_name = os.path.basename(f).lower()
            if "karaoke" in low_name or "karaoké" in low_name:
                continue
            real = os.path.realpath(f)
            if real not in seen_real:
                seen_real.add(real)
                files.append(f)
    return resolved, files


def list_available_music_folders() -> List[str]:
    if not os.path.isdir(BASE_MUSIC_DIR):
        return []
    folders = []
    for entry in sorted(os.listdir(BASE_MUSIC_DIR)):
        full = os.path.join(BASE_MUSIC_DIR, entry)
        if os.path.isdir(full) and entry.lower() not in EXCLUDED_RANDOM_FOLDERS:
            folders.append(entry)
    return folders


def collect_audio_files(directory: str, recursive: bool = True) -> List[str]:
    files: List[str] = []
    if recursive:
        for root, _, filenames in os.walk(directory, followlinks=True):
            for fn in filenames:
                if os.path.splitext(fn)[1].lower() in AUDIO_EXTENSIONS:
                    files.append(os.path.join(root, fn))
    else:
        for fn in os.listdir(directory):
            full = os.path.join(directory, fn)
            if os.path.isfile(full) and os.path.splitext(fn)[1].lower() in AUDIO_EXTENSIONS:
                files.append(full)
    return files


def collect_random_library_files() -> List[str]:
    """Collects musical tracks across ~/Musique while skipping announcement/karaoke folders."""
    files: List[str] = []
    if not os.path.isdir(BASE_MUSIC_DIR):
        return files
    for entry in os.listdir(BASE_MUSIC_DIR):
        if entry.lower() in EXCLUDED_RANDOM_FOLDERS:
            continue
        full = os.path.join(BASE_MUSIC_DIR, entry)
        if os.path.isdir(full):
            for f in collect_audio_files(full, recursive=True):
                low_name = os.path.basename(f).lower()
                if "karaoke" in low_name or "karaoké" in low_name:
                    continue
                files.append(f)
    return files


def transition_compatibility(curr: TrackInfo, nxt: TrackInfo, target_bpm: float) -> Tuple[float, float]:
    """
    Computes (score, stretch_ratio_for_next) where higher score = smoother Pro DJ transition.
    Checks natural BPM as well as double/half-time octave equivalence.
    """
    if nxt.bpm <= 0 or curr.bpm <= 0:
        return 0.0, 1.0

    best_ratio = target_bpm / nxt.bpm
    best_diff = abs(best_ratio - 1.0)
    for mult in (0.5, 2.0):
        cand_ratio = target_bpm / (nxt.bpm * mult)
        cand_diff = abs(cand_ratio - 1.0)
        if cand_diff < best_diff:
            best_diff = cand_diff
            best_ratio = cand_ratio

    # Comfortable DJ stretch is within +/- 6%, acceptable up to +/- 8%; beyond 8% penalize strongly
    if best_diff <= 0.06:
        bpm_score = 70.0 - best_diff * 400.0
    elif best_diff <= 0.08:
        bpm_score = 44.0 - (best_diff - 0.06) * 500.0
    else:
        bpm_score = -350.0 - best_diff * 300.0

    harm_score = float(camelot_distance(curr.camelot, nxt.camelot))
    energy_diff = abs(curr.energy - nxt.energy)
    energy_score = 15.0 * (1.0 - min(1.0, energy_diff * 2.0))

    total = bpm_score + harm_score + energy_score
    return total, best_ratio


def find_matching_track_file(
    files: List[str],
    track_hint: str,
    cache: Optional[Dict[str, dict]] = None,
    mixxx_index: Optional[Dict[str, dict]] = None,
) -> Optional[str]:
    """Finds the best-matching track file for a requested starting track title/artist."""
    raw_in = (track_hint or "").strip()
    if not raw_in or not files:
        return None
    if os.path.sep in raw_in or "/" in raw_in:
        hint_real = os.path.realpath(raw_in)
        for f in files:
            if f == raw_in or os.path.realpath(f) == hint_real:
                return f
        raw_in = os.path.basename(raw_in)

    raw_hint = re.sub(r"\.(?:mp3|m4a|wav|flac|ogg|opus|aac|wma|alac|aiff|mka)$", "", raw_in, flags=re.IGNORECASE)
    q = normalize_token(raw_hint)
    if not q:
        return None
    q_tokens = [w for w in q.split() if len(w) >= 2]
    if not q_tokens:
        q_tokens = q.split()

    best_path: Optional[str] = None
    best_score = 0.0

    for f in files:
        stem = Path(f).stem
        parsed_artist, parsed_title = parse_track_title_artist(f)
        meta = (cache or {}).get(f) or (mixxx_index or {}).get(f) or (mixxx_index or {}).get(os.path.realpath(f)) or {}
        meta_title = str(meta.get("title") or "")
        meta_artist = str(meta.get("artist") or "")

        candidates_str = [
            normalize_token(stem),
            normalize_token(parsed_title),
            normalize_token(f"{parsed_artist} {parsed_title}"),
            normalize_token(meta_title),
            normalize_token(f"{meta_artist} {meta_title}"),
        ]

        score = 0.0
        q_compact = q.replace(" ", "")
        for cs in candidates_str:
            if not cs:
                continue
            cs_compact = cs.replace(" ", "")
            if cs == q or (q_compact and cs_compact == q_compact):
                score = max(score, 100.0)
            elif q in cs or (q_compact and len(q_compact) >= 4 and q_compact in cs_compact):
                # Contiguous substring match; favor tight matches over extra remix tags
                score = max(score, 85.0 - min(20.0, abs(len(cs_compact) - len(q_compact)) * 0.25))
            else:
                cs_words = set(cs.split())
                matched = sum(1 for tok in q_tokens if tok in cs_words or any(tok in w for w in cs_words))
                if matched > 0:
                    recall = matched / float(len(q_tokens))
                    if recall >= 0.5:
                        score = max(score, 55.0 * recall)

        if score > best_score:
            best_score = score
            best_path = f

    return best_path if best_score >= 45.0 else None


def _lookup_track_meta(path: str, cache: Dict[str, dict], mixxx_index: Dict[str, dict]) -> Optional[dict]:
    return cache.get(path) or mixxx_index.get(path) or mixxx_index.get(os.path.realpath(path))


def _merge_folder_caches(folders: List[str], cache: Dict[str, dict]) -> None:
    for fp in folders:
        if not fp:
            continue
        folder_cache = load_folder_analysis_cache(fp)
        for p, meta in folder_cache.items():
            if p not in cache:
                cache[p] = meta
            elif int(meta.get("bpm_ver", 0) or 0) > int(cache[p].get("bpm_ver", 0) or 0):
                cache[p] = meta


def _save_folder_caches_for_analyzed(folders: List[str], analyzed: List[TrackInfo]) -> None:
    if not folders or not analyzed:
        return
    folder_real = [(fp, os.path.realpath(fp) + os.sep) for fp in folders if fp]
    grouped: Dict[str, Dict[str, dict]] = {}
    for tr in analyzed:
        tr_real = os.path.realpath(tr.path)
        for fp, prefix in folder_real:
            if tr_real.startswith(prefix):
                grouped.setdefault(fp, {})[tr.path] = asdict(tr)
                break
    for fp, entries in grouped.items():
        merged = load_folder_analysis_cache(fp)
        merged.update(entries)
        save_folder_analysis_cache(fp, merged)


def _sample_bpm_prioritized_candidates(
    avail: List[str],
    cache: Dict[str, dict],
    mixxx_index: Dict[str, dict],
    prefer_bpm_range: Tuple[float, float],
    max_candidates: int,
    anchor_bpm: Optional[float] = None,
) -> List[str]:
    bmin, bmax = prefer_bpm_range
    in_band: List[str] = []
    near_band: List[str] = []
    unknown: List[str] = []

    for p in avail:
        meta = _lookup_track_meta(p, cache, mixxx_index)
        if meta:
            dur = float(meta.get("duration", 0.0) or 0.0)
            if dur > 0.0 and not (MIN_TRACK_DURATION_SEC <= dur <= MAX_TRACK_DURATION_SEC):
                continue
            fbpm = float(meta.get("bpm", 0.0) or 0.0)
            if fbpm <= 0.0:
                unknown.append(p)
            elif (bmin - 0.5) <= fbpm <= (bmax + 0.5):
                in_band.append(p)
            elif (bmin - 5.5) <= fbpm <= (bmax + 4.5):
                if anchor_bpm is None or abs((anchor_bpm / fbpm) - 1.0) <= 0.065:
                    near_band.append(p)
        else:
            unknown.append(p)

    random.shuffle(in_band)
    random.shuffle(near_band)
    random.shuffle(unknown)

    n_unknown_quota = 2 if (len(in_band) + len(near_band) >= max_candidates) else min(6, len(unknown))
    n_known_target = max(1, max_candidates - n_unknown_quota)
    picked = in_band[:n_known_target]
    if len(picked) < n_known_target:
        picked.extend(near_band[: n_known_target - len(picked)])
    picked.extend(unknown[: max(0, max_candidates - len(picked))])
    if len(picked) < max_candidates:
        seen = set(picked)
        for pool in (in_band, near_band, unknown):
            for p in pool:
                if p not in seen:
                    picked.append(p)
                    seen.add(p)
                    if len(picked) >= max_candidates:
                        break
            if len(picked) >= max_candidates:
                break
    return picked


def _score_and_filter_candidates(
    curr: TrackInfo,
    candidates: List[TrackInfo],
    anchor_bpm: float,
    prefer_bpm_range: Optional[Tuple[float, float]] = None,
    strict_bpm_match: bool = False,
    target_step_bpm: Optional[float] = None,
    desired_energy: Optional[float] = None,
) -> Tuple[List[Tuple[float, TrackInfo]], List[Tuple[float, TrackInfo]]]:
    eligible: List[Tuple[float, TrackInfo]] = []
    fallback: List[Tuple[float, TrackInfo]] = []

    for cand in candidates:
        sc, _ = transition_compatibility(curr, cand, anchor_bpm)
        if target_step_bpm is not None:
            sc += max(-10.0, 10.0 - abs(cand.bpm - target_step_bpm) * 0.9)
        if desired_energy is not None:
            sc += max(-8.0, 8.0 - abs(cand.energy - desired_energy) * 18.0)
        if curr.artist and cand.artist and curr.artist.lower() == cand.artist.lower():
            sc -= 12.0

        is_compat = True
        harm = camelot_distance(curr.camelot, cand.camelot)
        if harm >= 12:
            sc += 15.0
        if prefer_bpm_range is not None:
            bmin, bmax = prefer_bpm_range
            direct_diff = abs((anchor_bpm / max(cand.bpm, 1.0)) - 1.0) if cand.bpm > 0 else 1.0
            in_exact_band = bmin <= cand.bpm <= bmax
            in_near_band = (bmin - 3.0) <= cand.bpm <= (bmax + 2.5)
            if in_exact_band:
                sc += 45.0
            elif in_near_band:
                sc += 20.0
            else:
                sc -= 25.0 + abs(cand.bpm - ((bmin + bmax) * 0.5)) * 2.5
            is_compat = cand.bpm > 0 and direct_diff <= 0.065 and (bmin - 7.0) <= cand.bpm <= (bmax + 7.0)
        elif strict_bpm_match:
            cand_ratio = unclamped_bpm_ratio(cand.bpm, anchor_bpm)
            is_compat = cand.bpm > 0 and abs(cand_ratio - 1.0) <= 0.065

        fallback.append((sc, cand))
        if (not strict_bpm_match) or is_compat:
            eligible.append((sc, cand))

    eligible.sort(key=lambda x: x[0], reverse=True)
    fallback.sort(key=lambda x: x[0], reverse=True)
    return eligible, fallback


def select_pro_dj_set(
    folder_path: Optional[str],
    max_tracks: int = 10,
    start_track_hint: str = "",
    curated_folders: Optional[List[str]] = None,
    prefer_bpm_range: Optional[Tuple[float, float]] = None,
    strict_bpm_match: bool = False,
) -> Tuple[str, str, List[TrackInfo], float]:
    """
    Analyzes candidate tracks and sequences a Pro DJ set:
    - If folder_path is provided: analyzes tracks in that folder and chains them by rhythm & Camelot key.
    - If curated_folders is provided: randomly picks tracks across those folders (prioritizing prefer_bpm_range).
    - If neither is provided: randomly picks a rhythmic anchor across ~/Musique and builds a cohesive set
      from the most rhythm-compatible random tracks across the library.
    - If start_track_hint is provided: prioritizes that specific track as Track 0 (anchor).
    Returns: (mode, folder_label, ordered_tracks, anchor_bpm)
    """
    mixxx_index = load_mixxx_index()
    cache = load_analysis_cache()
    active_folders = [os.path.expanduser(p) for p in (curated_folders or []) if p and os.path.isdir(os.path.expanduser(p))]
    if folder_path:
        _merge_folder_caches([folder_path], cache)
    elif active_folders:
        _merge_folder_caches(active_folders, cache)

    matched_start_file: Optional[str] = None

    if folder_path:
        mode = "folder"
        folder_label = os.path.basename(os.path.normpath(folder_path))
        all_files = collect_audio_files(folder_path, recursive=True)
        if not all_files:
            raise RuntimeError(f"Aucune piste audio valide trouvée dans '{folder_path}'.")
        if start_track_hint.strip():
            matched_start_file = find_matching_track_file(all_files, start_track_hint, cache, mixxx_index)
            if not matched_start_file:
                raise RuntimeError(
                    f"Titre '{start_track_hint}' introuvable dans le répertoire '{folder_label}'."
                )
        # Prioritize up to 16 randomized tracks (keeping matched_start_file at candidates[0])
        rest_files = [f for f in all_files if f != matched_start_file]
        random.shuffle(rest_files)
        limit_rest = 15 if matched_start_file else 16
        if prefer_bpm_range is not None:
            picked = _sample_bpm_prioritized_candidates(rest_files, cache, mixxx_index, prefer_bpm_range, limit_rest)
        elif len(rest_files) > limit_rest:
            known = [f for f in rest_files if f in cache or f in mixxx_index]
            unknown = [f for f in rest_files if f not in cache and f not in mixxx_index]
            picked = known[:11] + unknown[: max(4, limit_rest - len(known[:11]))]
        else:
            picked = rest_files
        candidates = ([matched_start_file] + picked) if matched_start_file else picked
    elif active_folders:
        mode = "concierto_curated"
        folder_label = "Concierto Discoteque (120-125 BPM)"
        _, all_files = collect_concierto_discoteque_files(active_folders)
        if not all_files:
            raise RuntimeError("Aucune piste audio valide trouvée dans les dossiers Concierto Discoteque.")
        if start_track_hint.strip():
            matched_start_file = find_matching_track_file(all_files, start_track_hint, cache, mixxx_index)
            if not matched_start_file:
                raise RuntimeError(f"Titre '{start_track_hint}' introuvable dans la sélection Concierto Discoteque.")
        bpm_band = prefer_bpm_range or (CONCIERTO_TARGET_BPM_MIN, CONCIERTO_TARGET_BPM_MAX)
        rest_files = [f for f in all_files if f != matched_start_file]
        limit_rest = max(18, min(28, max_tracks + 12)) - (1 if matched_start_file else 0)
        picked = _sample_bpm_prioritized_candidates(rest_files, cache, mixxx_index, bpm_band, limit_rest)
        if not picked and rest_files:
            random.shuffle(rest_files)
            picked = rest_files[:limit_rest]
        candidates = ([matched_start_file] + picked) if matched_start_file else picked
    else:
        mode = "random_rhythm"
        folder_label = "Sélection Rythme Aléatoire (~/Musique)"
        all_files = collect_random_library_files()
        if not all_files:
            raise RuntimeError("Aucune piste audio trouvée dans ~/Musique.")
        if start_track_hint.strip():
            matched_start_file = find_matching_track_file(all_files, start_track_hint, cache, mixxx_index)
            if not matched_start_file:
                raise RuntimeError(f"Titre '{start_track_hint}' introuvable dans ~/Musique.")

        # Prefer rhythmic tracks with known Mixxx/cached BPM in 98-136 BPM for anchor selection,
        # mixed with fresh random library tracks so the set stays diverse.
        dance_pool = []
        for f in all_files:
            if f == matched_start_file:
                continue
            meta = _lookup_track_meta(f, cache, mixxx_index)
            if meta and 96.0 <= float(meta.get("bpm", 0.0)) <= 138.0:
                dur = float(meta.get("duration", 0.0))
                if dur == 0.0 or (MIN_TRACK_DURATION_SEC <= dur <= MAX_TRACK_DURATION_SEC):
                    dance_pool.append(f)

        random.shuffle(dance_pool)
        random.shuffle(all_files)
        if matched_start_file or dance_pool:
            seed_file = matched_start_file or dance_pool[0]
            seed_meta = _lookup_track_meta(seed_file, cache, mixxx_index)
            seed_bpm = float((seed_meta or {}).get("bpm", 122.0))
            # Pick tracks close to seed_bpm first + a few fresh unknown tracks
            rhythm_matches = []
            for f in dance_pool:
                if f == seed_file:
                    continue
                meta = _lookup_track_meta(f, cache, mixxx_index)
                fbpm = float((meta or {}).get("bpm", 0.0))
                if abs(fbpm - seed_bpm) <= 8.0 or abs(fbpm * 2.0 - seed_bpm) <= 8.0:
                    rhythm_matches.append(f)
                if len(rhythm_matches) >= 13:
                    break
            extra_fresh = [f for f in all_files if f not in rhythm_matches and f != seed_file][:2]
            candidates = [seed_file] + rhythm_matches + extra_fresh
        else:
            candidates = all_files[:16]

    # Analyze candidates concurrently (Librosa Numba warmup on 1st file if needed)
    analyzed: List[TrackInfo] = []
    if candidates:
        first_info = analyze_track_openaudio(candidates[0], mixxx_index, cache)
        if first_info:
            analyzed.append(first_info)
        if len(candidates) > 1:
            with concurrent.futures.ThreadPoolExecutor(max_workers=6) as pool:
                for res in pool.map(lambda p: analyze_track_openaudio(p, mixxx_index, cache), candidates[1:]):
                    if res is not None:
                        analyzed.append(res)

    save_analysis_cache(cache)
    if folder_path:
        _save_folder_caches_for_analyzed([folder_path], analyzed)
    elif active_folders:
        _save_folder_caches_for_analyzed(active_folders, analyzed)

    if not analyzed:
        raise RuntimeError(f"Impossible d'analyser les pistes audio dans '{folder_label}'.")

    # Choose rhythmic anchor track & target set BPM
    if matched_start_file:
        explicit = [t for t in analyzed if t.path == matched_start_file]
        if explicit:
            anchor = explicit[0]
        else:
            raise RuntimeError(
                f"La piste '{start_track_hint}' ne correspond pas aux critères de durée (55s-15min) ou de décodage."
            )
    elif prefer_bpm_range is not None:
        bmin, bmax = prefer_bpm_range
        exact_band = [t for t in analyzed if bmin <= t.bpm <= bmax]
        close_band = [t for t in analyzed if (bmin - 4.0) <= t.bpm <= (bmax + 3.0)]
        opener_pool = exact_band or close_band or analyzed
        if len(opener_pool) > 2:
            ranked_openers = []
            for op in opener_pool:
                partners = sum(
                    1
                    for other in analyzed
                    if other.path != op.path
                    and op.bpm > 0
                    and abs((op.bpm / max(other.bpm, 1.0)) - 1.0) <= 0.055
                    and camelot_distance(op.camelot, other.camelot) >= 14
                )
                ranked_openers.append((partners, op))
            ranked_openers.sort(key=lambda x: x[0], reverse=True)
            top_k = [item[1] for item in ranked_openers[: max(2, len(ranked_openers) // 2)]]
            anchor = random.choice(top_k)
        else:
            anchor = random.choice(opener_pool)
    elif mode == "random_rhythm":
        anchor = analyzed[0]
    else:
        # Storytelling opener: favor a solid mid-tempo track (~108-118 BPM, moderate energy)
        # while staying within reach of the folder median BPM so Rubberband stays natural.
        bpms = sorted(t.bpm for t in analyzed)
        median_bpm = bpms[len(bpms) // 2]
        mid_openers = [
            t for t in analyzed
            if 106.0 <= t.bpm <= min(118.0, median_bpm + 2.0) and abs(t.bpm - median_bpm) <= 8.0
        ]
        if mid_openers:
            anchor = min(mid_openers, key=lambda t: (t.energy, abs(t.bpm - 113.0)))
        else:
            near_median = [t for t in analyzed if abs(t.bpm - median_bpm) <= 7.0]
            anchor = min(near_median if near_median else analyzed, key=lambda t: t.energy)

    anchor_bpm = anchor.bpm
    peak_target_bpm = max(anchor_bpm, min(128.0, max(t.bpm for t in analyzed)))
    if prefer_bpm_range is not None:
        bmin, bmax = prefer_bpm_range
        peak_target_bpm = max(bmin, min(bmax, peak_target_bpm))
    ordered: List[TrackInfo] = [anchor]
    remaining = [t for t in analyzed if t.path != anchor.path]
    sampled_set = set(candidates)

    while len(ordered) < max_tracks:
        if not remaining and strict_bpm_match:
            unpicked = [f for f in all_files if f not in sampled_set]
            if unpicked and prefer_bpm_range is not None:
                extra_paths = _sample_bpm_prioritized_candidates(
                    unpicked, cache, mixxx_index, prefer_bpm_range, 14, anchor_bpm=anchor_bpm
                )
                if extra_paths:
                    sampled_set.update(extra_paths)
                    extra_analyzed: List[TrackInfo] = []
                    with concurrent.futures.ThreadPoolExecutor(max_workers=6) as pool:
                        for res in pool.map(lambda p: analyze_track_openaudio(p, mixxx_index, cache), extra_paths):
                            if res is not None:
                                extra_analyzed.append(res)
                    if extra_analyzed:
                        save_analysis_cache(cache)
                        if active_folders:
                            _save_folder_caches_for_analyzed(active_folders, extra_analyzed)
                        remaining.extend(extra_analyzed)
        if not remaining:
            break

        curr = ordered[-1]
        progress = len(ordered) / float(max(2, min(max_tracks, len(analyzed)) - 1))
        if prefer_bpm_range is not None:
            target_step_bpm = anchor_bpm
            desired_energy = None
        elif progress <= 0.72:
            phase = progress / 0.72
            target_step_bpm = anchor_bpm + (peak_target_bpm - anchor_bpm) * phase
            desired_energy = min(1.0, curr.energy + 0.04)
        else:
            cool_phase = (progress - 0.72) / 0.28
            target_step_bpm = peak_target_bpm - (peak_target_bpm - anchor_bpm) * 0.35 * cool_phase
            desired_energy = max(0.35, curr.energy - 0.08)

        eligible, fallback = _score_and_filter_candidates(
            curr,
            remaining,
            anchor_bpm=anchor_bpm,
            prefer_bpm_range=prefer_bpm_range,
            strict_bpm_match=strict_bpm_match,
            target_step_bpm=target_step_bpm,
            desired_energy=desired_energy,
        )
        scored = eligible if eligible else ([] if strict_bpm_match else fallback)
        if not scored:
            # Skip remaining non-matching tracks in strict mode; try extra batch once if available
            remaining = []
            continue

        # Pick randomly among top compatible tracks for natural DJ spontaneity
        top_limit = 4 if prefer_bpm_range is not None else 3
        top_margin = 12.0 if prefer_bpm_range is not None else 10.0
        top_pool = [item[1] for item in scored[:top_limit] if item[0] >= scored[0][0] - top_margin]
        chosen = random.choice(top_pool) if top_pool else scored[0][1]
        ordered.append(chosen)
        remaining.remove(chosen)

    return mode, folder_label, ordered, anchor_bpm


def pick_next_continuous_track(
    curr_meta: dict,
    folder_path: str,
    played_paths: List[str],
    anchor_bpm: float,
    max_candidates: int = 12,
    curated_folders: Optional[List[str]] = None,
    prefer_bpm_range: Optional[Tuple[float, float]] = None,
    strict_bpm_match: bool = False,
) -> Optional[dict]:
    """
    Dynamically selects, analyzes (using cache when fresh), and scores the next compatible
    track for endless continuous DJ mixing once the initial planned batch runs through.
    Respects an anti-repeat cooldown window so songs don't repeat prematurely.
    """
    active_folders = [os.path.expanduser(p) for p in (curated_folders or []) if p and os.path.isdir(os.path.expanduser(p))]
    if folder_path:
        pool = collect_audio_files(folder_path, recursive=True)
    elif active_folders:
        _, pool = collect_concierto_discoteque_files(active_folders)
    else:
        pool = collect_random_library_files()

    if len(pool) < 2:
        return None

    # Deduplicate preserving order
    unique_pool = list(dict.fromkeys(pool))
    if len(unique_pool) < 2:
        return None

    cooldown = min(len(unique_pool) - 1, max(12, int(len(unique_pool) * 0.75)))
    blocked = set(played_paths[-cooldown:]) if cooldown > 0 else set()
    avail = [p for p in unique_pool if p not in blocked]
    if not avail:
        last_one = played_paths[-1] if played_paths else ""
        avail = [p for p in unique_pool if p != last_one] or unique_pool

    mixxx_index = load_mixxx_index()
    cache = load_analysis_cache()
    if folder_path:
        _merge_folder_caches([folder_path], cache)
    elif active_folders:
        _merge_folder_caches(active_folders, cache)

    random.shuffle(avail)
    if prefer_bpm_range is not None:
        sample_paths = _sample_bpm_prioritized_candidates(
            avail, cache, mixxx_index, prefer_bpm_range, max_candidates, anchor_bpm=anchor_bpm
        )
        if not sample_paths:
            sample_paths = avail[:max_candidates]
    elif not folder_path and not active_folders:
        close_bpm = []
        fresh = []
        for p in avail:
            meta = _lookup_track_meta(p, cache, mixxx_index)
            if meta:
                fbpm = float(meta.get("bpm", 0.0))
                if 96.0 <= fbpm <= 138.0 and (
                    abs(fbpm - anchor_bpm) <= 10.0 or abs(fbpm * 2.0 - anchor_bpm) <= 10.0
                ):
                    close_bpm.append(p)
                    continue
            else:
                fresh.append(p)
        sample_paths = close_bpm[: max(1, max_candidates - 2)] + fresh[:2]
        if len(sample_paths) < max_candidates:
            seen_s = set(sample_paths)
            for p in avail:
                if p not in seen_s:
                    sample_paths.append(p)
                    seen_s.add(p)
                if len(sample_paths) >= max_candidates:
                    break
    else:
        known = [p for p in avail if p in cache or p in mixxx_index]
        unknown = [p for p in avail if p not in cache and p not in mixxx_index]
        n_known = max(0, max_candidates - min(4, len(unknown)))
        sample_paths = known[:n_known] + unknown[: max(0, max_candidates - len(known[:n_known]))]
        if len(sample_paths) < max_candidates:
            rest = [p for p in avail if p not in set(sample_paths)]
            sample_paths.extend(rest[: max_candidates - len(sample_paths)])

    analyzed: List[TrackInfo] = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool_ex:
        for res in pool_ex.map(lambda p: analyze_track_openaudio(p, mixxx_index, cache), sample_paths):
            if res is not None:
                analyzed.append(res)

    if strict_bpm_match and prefer_bpm_range is not None:
        curr_probe = TrackInfo(
            path=str(curr_meta.get("path", "")),
            title=str(curr_meta.get("title", "")),
            artist=str(curr_meta.get("artist", "")),
            duration=float(curr_meta.get("duration", 0.0)),
            bpm=float(curr_meta.get("bpm", anchor_bpm)),
            camelot=str(curr_meta.get("camelot", "8A")),
            key_name=str(curr_meta.get("key", "")),
            energy=float(curr_meta.get("energy", 0.5)),
            rms_db=float(curr_meta.get("rms_db", -14.0)),
            intro_trim=float(curr_meta.get("intro_trim", 0.0)),
            outro_start=float(curr_meta.get("outro_start", 180.0)),
            mtime=0.0,
            size=0,
        )
        first_elig, _ = _score_and_filter_candidates(
            curr_probe, analyzed, anchor_bpm=anchor_bpm, prefer_bpm_range=prefer_bpm_range, strict_bpm_match=True
        )
        if not first_elig:
            more_avail = [p for p in avail if p not in set(sample_paths)][:max_candidates]
            if more_avail:
                with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool_ex:
                    for res in pool_ex.map(lambda p: analyze_track_openaudio(p, mixxx_index, cache), more_avail):
                        if res is not None:
                            analyzed.append(res)

    if not analyzed:
        return None

    save_analysis_cache(cache)
    if folder_path:
        _save_folder_caches_for_analyzed([folder_path], analyzed)
    elif active_folders:
        _save_folder_caches_for_analyzed(active_folders, analyzed)

    curr_track = TrackInfo(
        path=str(curr_meta.get("path", "")),
        title=str(curr_meta.get("title", "")),
        artist=str(curr_meta.get("artist", "")),
        duration=float(curr_meta.get("duration", 0.0)),
        bpm=float(curr_meta.get("bpm", anchor_bpm)),
        camelot=str(curr_meta.get("camelot", "8A")),
        key_name=str(curr_meta.get("key", "")),
        energy=float(curr_meta.get("energy", 0.5)),
        rms_db=float(curr_meta.get("rms_db", -14.0)),
        intro_trim=float(curr_meta.get("intro_trim", 0.0)),
        outro_start=float(curr_meta.get("outro_start", 180.0)),
        mtime=float(curr_meta.get("mtime", 0.0)),
        size=int(curr_meta.get("size", 0)),
    )

    eligible, fallback = _score_and_filter_candidates(
        curr_track,
        analyzed,
        anchor_bpm=anchor_bpm,
        prefer_bpm_range=prefer_bpm_range,
        strict_bpm_match=strict_bpm_match,
    )
    scored = eligible if eligible else fallback
    top_limit = 4 if prefer_bpm_range is not None else 3
    top_margin = 12.0 if prefer_bpm_range is not None else 10.0
    top_pool = [item[1] for item in scored[:top_limit] if item[0] >= scored[0][0] - top_margin]
    chosen = random.choice(top_pool) if top_pool else scored[0][1]
    return {
        "path": chosen.path,
        "title": chosen.title,
        "artist": chosen.artist,
        "duration": chosen.duration,
        "bpm": chosen.bpm,
        "camelot": chosen.camelot,
        "key": chosen.key_name,
        "energy": chosen.energy,
        "rms_db": chosen.rms_db,
        "intro_trim": chosen.intro_trim,
        "outro_start": chosen.outro_start,
        "short_outro_start": float(getattr(chosen, "short_outro_start", 0.0) or 0.0),
    }


def rank_candidates_for_director(
    curr_meta: dict,
    folder_path: str,
    played_paths: List[str],
    anchor_bpm: float,
    max_candidates: int = 14,
    top_k: int = 6,
    curated_folders: Optional[List[str]] = None,
    prefer_bpm_range: Optional[Tuple[float, float]] = None,
    strict_bpm_match: bool = False,
) -> List[dict]:
    """
    Collects, analyzes (cache-accelerated), and ranks top-k harmonically & BPM-compatible
    candidate next tracks with full OpenAudio MIR telemetry so Pixel DJ Director can select
    the best next track like a human DJ.
    """
    active_folders = [os.path.expanduser(p) for p in (curated_folders or []) if p and os.path.isdir(os.path.expanduser(p))]
    if folder_path:
        pool = collect_audio_files(folder_path, recursive=True)
    elif active_folders:
        _, pool = collect_concierto_discoteque_files(active_folders)
    else:
        pool = collect_random_library_files()

    unique_pool = list(dict.fromkeys(pool))
    if len(unique_pool) < 2:
        return []

    cooldown = min(len(unique_pool) - 1, max(12, int(len(unique_pool) * 0.75)))
    blocked = set(played_paths[-cooldown:]) if cooldown > 0 else set()
    avail = [p for p in unique_pool if p not in blocked]
    if not avail:
        last_one = played_paths[-1] if played_paths else ""
        avail = [p for p in unique_pool if p != last_one] or unique_pool

    mixxx_index = load_mixxx_index()
    cache = load_analysis_cache()
    if folder_path:
        _merge_folder_caches([folder_path], cache)
    elif active_folders:
        _merge_folder_caches(active_folders, cache)

    random.shuffle(avail)
    if prefer_bpm_range is not None:
        sample_paths = _sample_bpm_prioritized_candidates(
            avail, cache, mixxx_index, prefer_bpm_range, max_candidates, anchor_bpm=anchor_bpm
        ) or avail[:max_candidates]
    elif not folder_path and not active_folders:
        close_bpm = []
        fresh = []
        for p in avail:
            meta = _lookup_track_meta(p, cache, mixxx_index)
            if meta:
                fbpm = float(meta.get("bpm", 0.0))
                if 96.0 <= fbpm <= 138.0 and (abs(fbpm - anchor_bpm) <= 10.0 or abs(fbpm * 2.0 - anchor_bpm) <= 10.0):
                    close_bpm.append(p)
                    continue
            else:
                fresh.append(p)
        sample_paths = close_bpm[: max(1, max_candidates - 2)] + fresh[:2]
        if len(sample_paths) < max_candidates:
            seen_s = set(sample_paths)
            for p in avail:
                if p not in seen_s:
                    sample_paths.append(p)
                    seen_s.add(p)
                if len(sample_paths) >= max_candidates:
                    break
    else:
        known = [p for p in avail if p in cache or p in mixxx_index]
        unknown = [p for p in avail if p not in cache and p not in mixxx_index]
        n_known = max(0, max_candidates - min(4, len(unknown)))
        sample_paths = known[:n_known] + unknown[: max(0, max_candidates - len(known[:n_known]))]
        if len(sample_paths) < max_candidates:
            rest = [p for p in avail if p not in set(sample_paths)]
            sample_paths.extend(rest[: max_candidates - len(sample_paths)])

    analyzed: List[TrackInfo] = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool_ex:
        for res in pool_ex.map(lambda p: analyze_track_openaudio(p, mixxx_index, cache), sample_paths):
            if res is not None:
                analyzed.append(res)

    if not analyzed:
        return []

    save_analysis_cache(cache)
    if folder_path:
        _save_folder_caches_for_analyzed([folder_path], analyzed)
    elif active_folders:
        _save_folder_caches_for_analyzed(active_folders, analyzed)

    curr_track = TrackInfo(
        path=str(curr_meta.get("path", "")),
        title=str(curr_meta.get("title", "")),
        artist=str(curr_meta.get("artist", "")),
        duration=float(curr_meta.get("duration", 0.0)),
        bpm=float(curr_meta.get("bpm", anchor_bpm)),
        camelot=str(curr_meta.get("camelot", "8A")),
        key_name=str(curr_meta.get("key", "")),
        energy=float(curr_meta.get("energy", 0.5)),
        rms_db=float(curr_meta.get("rms_db", -14.0)),
        intro_trim=float(curr_meta.get("intro_trim", 0.0)),
        outro_start=float(curr_meta.get("outro_start", 180.0)),
        mtime=float(curr_meta.get("mtime", 0.0)),
        size=int(curr_meta.get("size", 0)),
    )

    eligible, fallback = _score_and_filter_candidates(
        curr_track,
        analyzed,
        anchor_bpm=anchor_bpm,
        prefer_bpm_range=prefer_bpm_range,
        strict_bpm_match=strict_bpm_match,
    )
    scored = eligible if eligible else fallback
    results: List[dict] = []
    for sc, cand in scored[: max(1, top_k)]:
        _, stretch_r = transition_compatibility(curr_track, cand, anchor_bpm)
        results.append({
            "path": cand.path,
            "title": cand.title,
            "artist": cand.artist,
            "folder": os.path.basename(os.path.dirname(cand.path)),
            "duration": round(float(cand.duration), 2),
            "bpm": round(float(cand.bpm), 2),
            "stretch_ratio": round(float(stretch_r), 4),
            "camelot": cand.camelot,
            "key": cand.key_name,
            "camelot_score": int(camelot_distance(curr_track.camelot, cand.camelot)),
            "energy": round(float(cand.energy), 3),
            "rms_db": round(float(cand.rms_db), 2),
            "intro_trim": round(float(cand.intro_trim), 2),
            "outro_start": round(float(cand.outro_start), 2),
            "short_outro_start": round(float(getattr(cand, "short_outro_start", 0.0) or 0.0), 2),
            "openaudio_score": round(float(sc), 2),
        })
    return results


def unclamped_bpm_ratio(track_bpm: float, target_bpm: float) -> float:
    """Returns closest-octave BPM multiplier (target / track) without clamping."""
    if track_bpm <= 0 or target_bpm <= 0:
        return 1.0
    best_ratio = target_bpm / track_bpm
    best_diff = abs(best_ratio - 1.0)
    for mult in (0.5, 2.0):
        r = target_bpm / (track_bpm * mult)
        if abs(r - 1.0) < best_diff:
            best_diff = abs(r - 1.0)
            best_ratio = r
    return best_ratio


def compute_stretch_ratio(track_bpm: float, target_bpm: float) -> float:
    best_ratio = unclamped_bpm_ratio(track_bpm, target_bpm)
    # Safe natural DJ pitch/tempo range (+/- 8%) so full tracks adapt cleanly without strain
    return max(0.92, min(1.08, best_ratio))


def _k_weighting_sos(sr: int = TARGET_SR) -> np.ndarray:
    """Builds exact ITU-R BS.1770-4 K-weighting 2-stage SOS filter for sample rate sr."""
    # Stage 1: pre-filter high-shelf (+4 dB)
    f0 = 1681.974450955533
    G = 3.999843853973347
    Q = 0.7071752369554196
    K = math.tan(math.pi * f0 / sr)
    Vh = 10.0 ** (G / 20.0)
    Vb = Vh ** 0.4996667741545416
    a0 = 1.0 + K / Q + K * K
    sos1 = [
        (Vh + Vb * K / Q + K * K) / a0,
        2.0 * (K * K - Vh) / a0,
        (Vh - Vb * K / Q + K * K) / a0,
        1.0,
        2.0 * (K * K - 1.0) / a0,
        (1.0 - K / Q + K * K) / a0,
    ]

    # Stage 2: RLB high-pass (~38 Hz)
    f0_hp = 38.13547087602444
    Q_hp = 0.5003270373238773
    K_hp = math.tan(math.pi * f0_hp / sr)
    a0_hp = 1.0 + K_hp / Q_hp + K_hp * K_hp
    sos2 = [
        1.0 / a0_hp,
        -2.0 / a0_hp,
        1.0 / a0_hp,
        1.0,
        2.0 * (K_hp * K_hp - 1.0) / a0_hp,
        (1.0 - K_hp / Q_hp + K_hp * K_hp) / a0_hp,
    ]
    return np.array([sos1, sos2], dtype=np.float64)


def measure_integrated_lufs(audio: np.ndarray, sr: int = TARGET_SR) -> float:
    """
    Measures perceptual integrated loudness (ITU-R BS.1770-4 / EBU R128 LUFS)
    over a full mono or stereo audio array using K-weighting + dual gating.
    """
    if len(audio) == 0:
        return -70.0
    arr = audio[:, None] if audio.ndim == 1 else audio
    sos = _k_weighting_sos(sr)
    filtered = sosfilt(sos, arr.astype(np.float64), axis=0)

    # 100ms sub-blocks -> 400ms overlapping gated blocks (75% overlap per BS.1770-4)
    step = max(1, int(0.10 * sr))
    n_sub = len(filtered) // step
    if n_sub < 4:
        mean_sq = float(np.sum(np.mean(filtered ** 2, axis=0)))
        return -0.691 + 10.0 * math.log10(max(mean_sq, 1e-12))

    trimmed = filtered[: n_sub * step]
    # Per-100ms mean square summed across stereo channels (L + R weights = 1.0)
    sub_ms = np.sum(np.mean(trimmed.reshape(n_sub, step, arr.shape[1]) ** 2, axis=1), axis=1)
    # 400ms block energy = average of 4 consecutive 100ms sub-blocks
    block_ms = (sub_ms[:-3] + sub_ms[1:-2] + sub_ms[2:-1] + sub_ms[3:]) * 0.25
    block_lufs = -0.691 + 10.0 * np.log10(np.maximum(block_ms, 1e-12))

    # Absolute gate (-70 LUFS)
    abs_mask = block_lufs >= -70.0
    if not np.any(abs_mask):
        return -70.0
    abs_mean_ms = float(np.mean(block_ms[abs_mask]))
    gamma_r = -0.691 + 10.0 * math.log10(max(abs_mean_ms, 1e-12)) - 10.0

    # Relative gate (-10 LU below ungated mean)
    rel_mask = block_lufs >= gamma_r
    if not np.any(rel_mask):
        return -0.691 + 10.0 * math.log10(max(abs_mean_ms, 1e-12))
    gated_mean_ms = float(np.mean(block_ms[rel_mask]))
    return -0.691 + 10.0 * math.log10(max(gated_mean_ms, 1e-12))


def _apply_soft_peak_ceiling(audio: np.ndarray, knee_start: float = 0.74, ceiling: float = 0.94) -> np.ndarray:
    """Smooth soft-knee peak limiter leaving samples <= knee_start completely untouched."""
    mag = np.abs(audio)
    if float(np.max(mag)) <= ceiling:
        return audio
    knee = max(0.05, ceiling - knee_start)
    out = audio.copy()
    over = mag > knee_start
    if np.any(over):
        excess = (mag[over] - knee_start) / knee
        out[over] = np.sign(out[over]) * (knee_start + knee * np.tanh(excess))
    return out


def normalize_audio_lufs(
    audio: np.ndarray,
    target_lufs: float = -14.0,
    max_gain_db: float = 18.0,
    min_gain_db: float = -18.0,
    sr: int = TARGET_SR,
) -> np.ndarray:
    """
    Normalizes an entire decoded track to exact perceptual target_lufs (-14.0 LUFS)
    with a transparent soft-knee peak limiter so quiet and loud tracks sit evenly.
    """
    if len(audio) == 0:
        return audio.astype(np.float32)
    cur_lufs = measure_integrated_lufs(audio, sr=sr)
    if cur_lufs <= -65.0:
        return audio.astype(np.float32)

    gain_db = max(min_gain_db, min(max_gain_db, target_lufs - cur_lufs))
    gain_lin = 10.0 ** (gain_db / 20.0)
    out = _apply_soft_peak_ceiling((audio.astype(np.float32) * np.float32(gain_lin)), knee_start=0.74, ceiling=0.94)

    # One fast refinement pass in case soft peak limiting trimmed dense chorus energy
    post_lufs = measure_integrated_lufs(out, sr=sr)
    delta_db = target_lufs - post_lufs
    if abs(delta_db) > 0.35 and post_lufs > -65.0:
        trim_db = max(-3.5, min(3.5, delta_db))
        trim_lin = 10.0 ** (trim_db / 20.0)
        out = _apply_soft_peak_ceiling((out * np.float32(trim_lin)), knee_start=0.74, ceiling=0.94)

    return out.astype(np.float32)


def decode_full_track_stretched(path: str, tempo_ratio: float, target_rms_db: float = -14.0, current_rms_db: float = -14.0) -> np.ndarray:
    """Decodes an entire track to stereo 44.1kHz float32, time-stretched with crisp phase-locked Rubberband and EBU R128 LUFS normalized."""
    filters = []
    if abs(tempo_ratio - 1.0) > 0.002:
        filters.append(
            f"rubberband=tempo={tempo_ratio:.6f}:pitch=1.0"
            ":transients=crisp:detector=compound:phase=laminar:formant=preserved:pitchq=quality:channels=together"
        )

    cmd = ["ffmpeg", "-v", "error", "-i", path]
    if filters:
        cmd += ["-af", ",".join(filters)]
    cmd += ["-f", "f32le", "-ar", str(TARGET_SR), "-ac", "2", "pipe:1"]

    raw = subprocess.check_output(cmd, stderr=subprocess.DEVNULL, timeout=90)
    arr = np.frombuffer(raw, dtype=np.float32)
    usable = (len(arr) // 2) * 2
    stereo = arr[:usable].reshape(-1, 2).copy()
    return normalize_audio_lufs(stereo, target_lufs=target_rms_db, sr=TARGET_SR)


def find_leading_silence_sample(audio: np.ndarray, sr: int = TARGET_SR) -> int:
    """
    Returns sample index right after pure dead silence at track start (<= 5s),
    keeping the entire musical intro intact so Track 0 plays from the very beginning.
    """
    if len(audio) < sr:
        return 0
    scan_len = min(len(audio), 6 * sr)
    mono = np.mean(audio[:scan_len], axis=1) if audio.ndim > 1 else audio[:scan_len]
    hop = max(1, int(0.010 * sr))
    n_hops = len(mono) // hop
    if n_hops <= 0:
        return 0
    hop_rms = np.sqrt(np.mean(mono[: n_hops * hop].reshape(n_hops, hop) ** 2, axis=1))
    peak = float(np.max(hop_rms))
    thresh = max(0.004, peak * 0.025)
    active = np.where(hop_rms >= thresh)[0]
    if len(active) == 0:
        return 0
    idx = max(0, int(active[0]) * hop - int(0.025 * sr))
    return min(idx, 5 * sr)


_NEURAL_BEAT_TRACKER = False  # Lazy-initialized Beat This! model when installed
_NEURAL_BEAT_DEVICE = "cpu"
_NEURAL_BEAT_LOCK = threading.Lock()
_NEURAL_BEAT_CACHE: Dict[Tuple[int, int, bytes], Tuple[np.ndarray, np.ndarray]] = {}
_NEURAL_BEAT_CACHE_ORDER: List[Tuple[int, int, bytes]] = []


def _neural_audio_cache_key(mono: np.ndarray, sr: int) -> Tuple[int, int, bytes]:
    import hashlib

    n = len(mono)
    step = max(1, n // 256)
    sample_bytes = np.ascontiguousarray(mono[::step], dtype=np.float32).tobytes()
    head_bytes = np.ascontiguousarray(mono[: min(64, n)], dtype=np.float32).tobytes()
    tail_bytes = np.ascontiguousarray(mono[max(0, n - 64) :], dtype=np.float32).tobytes()
    digest = hashlib.blake2b(head_bytes + sample_bytes + tail_bytes, digest_size=12).digest()
    return (n, int(sr), digest)


def _prune_neural_beats(
    beats: np.ndarray,
    bpm_hint: float = 0.0,
    sr: int = TARGET_SR,
    score_env: Optional[np.ndarray] = None,
) -> np.ndarray:
    """
    Removes sporadic offbeat double-triggers emitted by Beat This! (`dbn=False`) on dense
    shakers/hi-hats (e.g. half-beat gaps < 0.68 * T_beat) while keeping true 4/4 beats intact.
    """
    if beats is None or len(beats) < 4:
        return np.asarray(beats if beats is not None else [], dtype=np.int64)
    arr = np.sort(np.asarray(beats, dtype=np.int64))
    ibis = np.diff(arr).astype(np.float64)
    if 65.0 <= float(bpm_hint or 0.0) <= 190.0:
        T_nom = (60.0 / float(bpm_hint)) * sr
    else:
        valid = ibis[(ibis >= 0.30 * sr) & (ibis <= 0.95 * sr)]
        if len(valid) >= 3:
            # Prefer upper half of valid intervals when half-beat double triggers exist
            T_nom = float(np.percentile(valid, 65))
        else:
            T_nom = 0.50 * sr

    min_gap = max(int(0.28 * sr), int(round(0.68 * T_nom)))
    kept: List[int] = [int(arr[0])]
    i = 1
    while i < len(arr):
        cand = int(arr[i])
        gap = cand - kept[-1]
        if gap >= min_gap:
            kept.append(cand)
            i += 1
            continue
        # Two neural beats collided inside one beat span: keep the one closer to the regular grid
        # (or with stronger percussive attack if near the beginning).
        if len(kept) >= 2:
            pred = kept[-2] + int(round(T_nom))
            if abs(cand - pred) < abs(kept[-1] - pred):
                kept[-1] = cand
        elif score_env is not None and 0 <= cand < len(score_env) and 0 <= kept[-1] < len(score_env):
            if float(score_env[cand]) > float(score_env[kept[-1]]) * 1.15:
                kept[-1] = cand
        i += 1
    return np.array(kept, dtype=np.int64)


def _align_neural_beats_to_percussive_kicks(
    pruned_nb: np.ndarray,
    score_env: np.ndarray,
    sr: int = TARGET_SR,
) -> np.ndarray:
    """
    Removes Beat This!'s constant 50-fps frame latency (typically +10..30ms, up to ~85ms on
    sub-only kicks) via ONE global scalar phase shift across all beats simultaneously, followed
    by per-beat percussive micro-snapping (+-20ms) only where genuine kick attacks exist.
    Because the shift is constrained to [-95ms .. +35ms] and evaluated across the full grid,
    offbeat basslines and hi-hats (125-250ms away) can never hijack the phase.
    """
    n = len(score_env)
    if len(pruned_nb) < 4 or n < sr:
        return pruned_nb

    global_p95 = float(np.percentile(score_env, 95))
    if global_p95 <= 1e-6:
        return pruned_nb

    # Smooth score_env slightly (~12ms) so +-10ms 50-fps quantization stacks coherently across beats
    sm_w = max(3, int(0.012 * sr))
    sm_env = np.convolve(score_env, np.ones(sm_w, dtype=np.float32) / sm_w, mode="same")

    step = max(1, int(0.002 * sr))
    lo_d = -int(0.110 * sr)
    hi_d = int(0.035 * sr)
    deltas = np.arange(lo_d, hi_d + 1, step, dtype=np.int64)
    scores = np.zeros(len(deltas), dtype=np.float64)
    for k, d in enumerate(deltas):
        pts = pruned_nb + d
        valid = pts[(pts >= 0) & (pts < n)]
        if len(valid) >= 4:
            scores[k] = float(np.mean(sm_env[valid]))

    med_sc = float(np.median(scores))
    best_k = int(np.argmax(scores))
    best_sc = float(scores[best_k])
    best_d = int(deltas[best_k])

    in_fine_range = (-int(0.045 * sr) <= best_d <= int(0.025 * sr))
    req_mult = 1.55 if in_fine_range else 2.60
    applied_d = best_d if (best_sc >= max(med_sc * req_mult, global_p95 * 0.14)) else 0

    tol_micro = int(0.026 * sr)
    min_sep = int(0.28 * sr)
    aligned: List[int] = []
    for b in pruned_nb:
        b_i = int(b) + applied_d
        if b_i < 0 or b_i >= n:
            continue
        lo = max(0, b_i - tol_micro)
        hi = min(n, b_i + tol_micro + 1)
        snapped = b_i
        if hi > lo:
            win_n = score_env[lo:hi]
            pk_v = float(np.max(win_n))
            med_v = float(np.median(win_n))
            if pk_v >= max(1.60 * med_v, global_p95 * 0.18):
                snapped = lo + int(np.argmax(win_n))
        if not aligned or (snapped - aligned[-1]) >= min_sep:
            aligned.append(snapped)

    # Post-snap 3-point outlier guard: if a single beat jumped >18ms off the smooth midpoint of its
    # kick-aligned neighbors (e.g. snapped onto a +28ms secondary bass/sub-kick transient while
    # k-1 and k+1 stayed on the true kick), re-snap tightly within +-11ms of the midpoint.
    if len(aligned) >= 5:
        out_tol = int(0.018 * sr)
        tight_tol = int(0.011 * sr)
        orig = list(aligned)
        for k in range(1, len(orig) - 1):
            mid = 0.5 * (float(orig[k - 1]) + float(orig[k + 1]))
            if abs(float(orig[k]) - mid) > out_tol:
                mid_i = max(0, min(n - 1, int(round(mid))))
                t_lo = max(0, mid_i - tight_tol)
                t_hi = min(n, mid_i + tight_tol + 1)
                fixed = mid_i
                if t_hi > t_lo:
                    tw = score_env[t_lo:t_hi]
                    if float(np.max(tw)) >= max(1.50 * float(np.median(tw)), global_p95 * 0.15):
                        fixed = t_lo + int(np.argmax(tw))
                aligned[k] = fixed

    return np.array(aligned, dtype=np.int64) if len(aligned) >= 4 else pruned_nb


def _try_neural_beat_this(mono: np.ndarray, sr: int) -> Tuple[Optional[np.ndarray], Optional[np.ndarray]]:
    """
    State-of-the-art neural beat + downbeat tracker ('beat_this' from CP-JKU) running on
    CUDA GPU (RTX 5060) when available with automatic CPU fallback and in-memory caching.
    Returns (beat_samples, downbeat_samples) or (None, None) when unavailable/disabled.
    """
    global _NEURAL_BEAT_TRACKER, _NEURAL_BEAT_DEVICE
    if os.environ.get("PIXEL_DISABLE_NEURAL_BEAT", "").strip().lower() in ("1", "true", "yes"):
        return None, None
    if _NEURAL_BEAT_TRACKER is None or mono is None or len(mono) < int(sr * 2.5):
        return None, None

    cache_k = _neural_audio_cache_key(mono, sr)
    with _NEURAL_BEAT_LOCK:
        hit = _NEURAL_BEAT_CACHE.get(cache_k)
        if hit is not None:
            return hit[0].copy(), hit[1].copy()

    try:
        with _NEURAL_BEAT_LOCK:
            if _NEURAL_BEAT_TRACKER is None:
                return None, None
            if _NEURAL_BEAT_TRACKER is False:
                import torch  # type: ignore
                from beat_this.inference import Audio2Beats  # type: ignore

                want_dev = "cuda" if torch.cuda.is_available() else "cpu"
                try:
                    _NEURAL_BEAT_TRACKER = Audio2Beats(checkpoint_path="final0", device=want_dev, dbn=False)
                    _NEURAL_BEAT_DEVICE = want_dev
                except Exception:
                    if want_dev == "cuda":
                        _NEURAL_BEAT_TRACKER = Audio2Beats(checkpoint_path="final0", device="cpu", dbn=False)
                        _NEURAL_BEAT_DEVICE = "cpu"
                    else:
                        raise
            mono_infer = np.asarray(mono, dtype=np.float32)
            sr_infer = int(sr)
            if sr_infer == 44100:
                # Beat This! runs natively at 22050 Hz; fast anti-aliased decimation avoids slow 44.1k resampling (~10x faster)
                sos_aa = butter(4, 9500.0, btype="lowpass", fs=44100.0, output="sos")
                mono_infer = sosfilt(sos_aa, mono_infer)[::2].astype(np.float32)
                sr_infer = 22050
            try:
                beats_sec, downbeats_sec = _NEURAL_BEAT_TRACKER(mono_infer, sr_infer)
            except RuntimeError as rt_err:
                # Graceful CPU fallback if another GPU process temporarily exhausts VRAM
                if _NEURAL_BEAT_DEVICE == "cuda" and "out of memory" in str(rt_err).lower():
                    import torch  # type: ignore
                    from beat_this.inference import Audio2Beats  # type: ignore

                    torch.cuda.empty_cache()
                    _NEURAL_BEAT_TRACKER = Audio2Beats(checkpoint_path="final0", device="cpu", dbn=False)
                    _NEURAL_BEAT_DEVICE = "cpu"
                    beats_sec, downbeats_sec = _NEURAL_BEAT_TRACKER(mono_infer, sr_infer)
                else:
                    raise

        b_samp = np.round(np.asarray(beats_sec, dtype=np.float64) * sr).astype(np.int64)
        db_samp = np.round(np.asarray(downbeats_sec, dtype=np.float64) * sr).astype(np.int64)
        with _NEURAL_BEAT_LOCK:
            if cache_k not in _NEURAL_BEAT_CACHE:
                _NEURAL_BEAT_CACHE[cache_k] = (b_samp, db_samp)
                _NEURAL_BEAT_CACHE_ORDER.append(cache_k)
                while len(_NEURAL_BEAT_CACHE_ORDER) > 64:
                    old_k = _NEURAL_BEAT_CACHE_ORDER.pop(0)
                    _NEURAL_BEAT_CACHE.pop(old_k, None)
        return b_samp.copy(), db_samp.copy()
    except Exception:
        _NEURAL_BEAT_TRACKER = None
        return None, None


def _compute_kick_envelope(audio_seg: np.ndarray, sr: int = TARGET_SR) -> Tuple[np.ndarray, np.ndarray]:
    """
    Zero-phase percussive kick drum transient detector resistant to funk/synth basslines
    and bright hi-hats/claps/synths:
    - Uses forward-backward zero-phase filtering (`sosfiltfilt`) focused on sub-kick [38..128 Hz].
    - Subtracts a 90ms rolling bass floor so sustained melodic bass notes cancel out while
      punchy 15-35ms kick impacts stay sharp.
    - Gates the high-band beater click [1.6..4.2 kHz] strictly on sharp low-end ATTACK
      (`kick_atk`) rather than sustained bass amplitude, preventing offbeat hi-hat/clap false kicks.
    Returns (kick_env, score_env).
    """
    mono = np.mean(audio_seg, axis=1).astype(np.float32) if audio_seg.ndim > 1 else audio_seg.astype(np.float32)
    n = len(mono)
    if n == 0:
        empty = np.zeros(0, dtype=np.float32)
        return empty, empty

    hi_cut = min(128.0, sr * 0.42)
    if hi_cut > 44.0 and n >= 64:
        sos_low = butter(2, [38.0, hi_cut], btype="bandpass", fs=sr, output="sos")
        low = np.abs(sosfiltfilt(sos_low, mono))
    else:
        sos_lp = butter(2, min(145.0, sr * 0.42), btype="lowpass", fs=sr, output="sos")
        low = np.abs(sosfiltfilt(sos_lp, mono) if n >= 64 else sosfilt(sos_lp, mono))

    win_ms = max(1, int(0.006 * sr))
    kick_env = np.convolve(low, np.ones(win_ms, dtype=np.float32) / win_ms, mode="same").astype(np.float32)

    # Subtract 90ms local bass sustain floor so melodic basslines do not impersonate kicks
    floor_win = max(win_ms * 3, int(0.090 * sr))
    if n > floor_win:
        bass_floor = np.convolve(kick_env, np.ones(floor_win, dtype=np.float32) / floor_win, mode="same").astype(np.float32)
        perc_kick = np.maximum(0.0, kick_env - 0.82 * bass_floor).astype(np.float32)
    else:
        perc_kick = kick_env

    shift = max(1, int(0.012 * sr))
    prev_env = np.empty_like(kick_env)
    prev_env[:shift] = 0.0
    prev_env[shift:] = kick_env[:-shift]
    kick_atk = np.maximum(0.0, kick_env - prev_env).astype(np.float32)

    # Gated beater click transient (1.6 - 4.2 kHz) gated strictly by low-end ATTACK (never sustained bass)
    click_term = np.zeros_like(kick_env)
    if sr >= 12000 and n >= 64:
        sos_clk = butter(2, [1600.0, min(4200.0, sr * 0.44)], btype="bandpass", fs=sr, output="sos")
        clk = np.abs(sosfiltfilt(sos_clk, mono))
        clk_win = max(1, int(0.003 * sr))
        clk_env = np.convolve(clk, np.ones(clk_win, dtype=np.float32) / clk_win, mode="same")
        clk_shift = max(1, int(0.006 * sr))
        clk_prev = np.empty_like(clk_env)
        clk_prev[:clk_shift] = 0.0
        clk_prev[clk_shift:] = clk_env[:-clk_shift]
        clk_atk = np.maximum(0.0, clk_env - clk_prev)
        clk_floor_w = max(clk_win * 4, int(0.045 * sr))
        if n > clk_floor_w:
            clk_floor = np.convolve(clk_atk, np.ones(clk_floor_w, dtype=np.float32) / clk_floor_w, mode="same")
            clk_atk = np.maximum(0.0, clk_atk - 0.85 * clk_floor)
        atk_ref = float(np.percentile(kick_atk, 94)) + 1e-6
        atk_gate = np.clip(kick_atk / atk_ref, 0.0, 1.0)
        click_term = (clk_atk * atk_gate).astype(np.float32)

    score_env = (0.18 * perc_kick + 0.69 * kick_atk + 0.13 * click_term).astype(np.float32)
    return perc_kick, score_env


def detect_downbeat_phase_4_4(
    audio_seg: np.ndarray,
    beats: np.ndarray,
    sr: int = TARGET_SR,
) -> Tuple[int, float]:
    """
    Identifies which beat index modulo 4 (`0, 1, 2, or 3`) corresponds to the musical
    4/4 Bar Downbeat ('Temps 1'):
    1. Uses neural Beat This! downbeats when available with clear phase-margin confidence.
    2. Falls back to Kick (1 & 3, <155 Hz) vs Snare/Clap (2 & 4, 300-3600 Hz) + Bar-1 flux.
    Returns (downbeat_phase_mod_4, confidence).
    """
    if beats is None or len(beats) < 8 or len(audio_seg) < sr * 2:
        return 0, 0.0

    mono = np.mean(audio_seg, axis=1).astype(np.float32) if audio_seg.ndim > 1 else audio_seg.astype(np.float32)
    n = len(mono)

    # Neural downbeat confirmation via Beat This! (requires genuine phase-margin over runner-up)
    _, neural_dbs = _try_neural_beat_this(mono, sr)
    if neural_dbs is not None and len(neural_dbs) >= 2:
        votes = np.zeros(4, dtype=np.float64)
        tol_db = int(0.07 * sr)
        for db in neural_dbs:
            idx_near = int(np.argmin(np.abs(beats - int(db))))
            if abs(int(beats[idx_near]) - int(db)) <= tol_db:
                votes[idx_near % 4] += 1.0
        total_v = float(np.sum(votes))
        sorted_v = np.sort(votes)
        if sorted_v[-1] >= 2.0 and total_v > 0.0:
            margin_conf = float((sorted_v[-1] - sorted_v[-2]) / total_v)
            if margin_conf >= 0.28:
                best_p = int(np.argmax(votes))
                return best_p, round(min(1.0, margin_conf), 3)

    use_filt = sosfiltfilt if n >= 128 else sosfilt
    sos_kick = butter(2, min(155.0, sr * 0.40), btype="lowpass", fs=sr, output="sos")
    sos_snare = butter(2, [300.0, min(3600.0, sr * 0.44)], btype="bandpass", fs=sr, output="sos")
    sos_bass = butter(2, [55.0, min(420.0, sr * 0.42)], btype="bandpass", fs=sr, output="sos")
    kick_sig = np.abs(use_filt(sos_kick, mono))
    snare_sig = np.abs(use_filt(sos_snare, mono))
    bass_sig = use_filt(sos_bass, mono)
    hi_sig = None
    if sr >= 14000:
        sos_hi = butter(2, [5200.0, min(11500.0, sr * 0.46)], btype="bandpass", fs=sr, output="sos")
        hi_sig = np.abs(use_filt(sos_hi, mono))

    pre_w = int(0.010 * sr)
    post_w = int(0.048 * sr)
    bass_w = int(0.18 * sr)
    m = min(len(beats), 48)

    k_e = np.zeros(m, dtype=np.float64)
    s_e = np.zeros(m, dtype=np.float64)
    flux_e = np.zeros(m, dtype=np.float64)
    hi_e = np.zeros(m, dtype=np.float64)
    prev_bass_rms = 0.0

    for i in range(m):
        b = int(beats[i])
        lo = max(0, b - pre_w)
        hi = min(n, b + post_w)
        if hi <= lo:
            continue
        k_e[i] = float(np.sqrt(np.mean(kick_sig[lo:hi] ** 2)))
        s_e[i] = float(np.sqrt(np.mean(snare_sig[lo:hi] ** 2)))
        if hi_sig is not None:
            hi_e[i] = float(np.sqrt(np.mean(hi_sig[lo:hi] ** 2)))
        b_hi = min(n, max(lo + 4, b + bass_w))
        cur_bass_rms = float(np.sqrt(np.mean(bass_sig[lo:b_hi] ** 2)))
        flux_e[i] = abs(cur_bass_rms - prev_bass_rms) if i > 0 else 0.0
        prev_bass_rms = cur_bass_rms

    # Normalize each feature stream so none dominates by raw amplitude
    k_norm = k_e / (float(np.mean(k_e)) + 1e-6)
    s_norm = s_e / (float(np.mean(s_e)) + 1e-6)
    f_norm = flux_e / (float(np.mean(flux_e)) + 1e-6)
    h_norm = hi_e / (float(np.mean(hi_e)) + 1e-6) if hi_sig is not None else np.zeros(m, dtype=np.float64)

    phase_scores = np.zeros(4, dtype=np.float64)
    for p in range(4):
        idx_1 = np.arange(p, m, 4)
        idx_2 = np.arange((p + 1) % 4, m, 4)
        idx_3 = np.arange((p + 2) % 4, m, 4)
        idx_4 = np.arange((p + 3) % 4, m, 4)
        if len(idx_1) == 0 or len(idx_2) == 0:
            continue
        on_beats = np.concatenate([idx_1, idx_3]) if len(idx_3) > 0 else idx_1
        back_beats = np.concatenate([idx_2, idx_4]) if len(idx_4) > 0 else idx_2

        # Backbeat (2 & 4) snare/clap dominance + On-beat (1 & 3) kick dominance
        snare_backbeat = float(np.mean(s_norm[back_beats]) - np.mean(s_norm[on_beats]))
        kick_onbeat = float(np.mean(k_norm[on_beats]) - np.mean(k_norm[back_beats]))
        # Bar-1 accent over Beat-3 (harmonic/bass root change + crash/open-hat accent)
        bar1_lift = 0.0
        if len(idx_3) > 0:
            bar1_lift = float(np.mean(f_norm[idx_1]) - np.mean(f_norm[idx_3])) + 0.5 * float(np.mean(h_norm[idx_1]) - np.mean(h_norm[idx_3]))
        phase_scores[p] = 1.15 * snare_backbeat + 0.75 * kick_onbeat + 0.40 * bar1_lift

    best_p = int(np.argmax(phase_scores))
    sorted_sc = np.sort(phase_scores)
    conf = float(max(0.0, min(1.0, (sorted_sc[-1] - sorted_sc[-2]) / 0.45)))
    return best_p, round(conf, 3)


def align_downbeat_pair(
    out_tail: np.ndarray,
    out_beats: np.ndarray,
    audio_in: np.ndarray,
    in_beats: np.ndarray,
    in_start: int,
    min_remaining_out_samples: int,
    sr: int = TARGET_SR,
    pinned_in: bool = False,
) -> Tuple[int, int, bool]:
    """
    Selects (out_beat_idx, in_beat_idx, downbeat_locked) so Track B's 4/4 Downbeat ('Temps 1')
    locks directly onto Track A's 4/4 Downbeat (preventing snare-on-kick offbeat phase errors).
    Even when pinned_in=True, adjusts out_beat_idx by 0..3 beats (<=1.6s) to match Track B's bar phase!
    """
    if len(out_beats) < 8 or len(in_beats) < 8 or len(out_tail) < int(9.0 * sr):
        return 0, 0, False

    in_scan_end = min(len(audio_in), int(in_beats[min(len(in_beats) - 1, 32)]) + sr)
    in_seg = audio_in[in_start:in_scan_end]
    in_beats_rel = in_beats[: min(len(in_beats), 32)] - in_start

    p_out, conf_out = detect_downbeat_phase_4_4(out_tail, out_beats, sr=sr)
    p_in, conf_in = detect_downbeat_phase_4_4(in_seg, in_beats_rel, sr=sr)

    # Require clear 4/4 backbeat/bar-1 structure on BOTH tracks; if either is a uniform 4-on-the-floor kick intro, all beats are symmetric
    if conf_out < 0.25 or conf_in < 0.25:
        return 0, 0, False

    if pinned_in:
        # Keep in_beat_idx = 0 (honoring user's exact Mix-In), shift out_beat_idx by 0..3 beats so bar phases match!
        want_out_mod = (p_out - p_in) % 4
        if want_out_mod < len(out_beats) and (len(out_tail) - int(out_beats[want_out_mod])) >= min_remaining_out_samples:
            return int(want_out_mod), 0, True
        # At minimum preserve even/odd kick-snare parity (mod 2)
        parity_mod = want_out_mod % 2
        if parity_mod < len(out_beats) and (len(out_tail) - int(out_beats[parity_mod])) >= min_remaining_out_samples:
            return int(parity_mod), 0, True
        return 0, 0, False

    out_idx = p_out if (p_out < len(out_beats) and (len(out_tail) - int(out_beats[p_out])) >= min_remaining_out_samples) else (p_out % 2)
    if out_idx >= len(out_beats) or (len(out_tail) - int(out_beats[out_idx])) < min_remaining_out_samples:
        out_idx = 0

    # Match incoming beat phase relative to chosen out_idx relative to p_out
    rel_phase = (out_idx - p_out) % 4
    in_idx = (p_in + rel_phase) % 4
    if in_idx >= len(in_beats) - 4:
        in_idx = in_idx % 2 if (in_idx % 2) < len(in_beats) - 4 else 0
    return int(out_idx), int(in_idx), True


def snap_beat_sample(
    audio: np.ndarray,
    approx_sec: float,
    sr: int = TARGET_SR,
    bpm_hint: float = 0.0,
) -> int:
    """
    Finds the nearest physical kick downbeat sample around approx_sec,
    using fine hop_length=256 (~11.6ms) beat frames + zero-phase kick transient snapping.
    """
    center = int(approx_sec * sr)
    win_start = max(0, center - 4 * sr)
    win_end = min(len(audio), center + 4 * sr)
    if win_end - win_start < sr * 2:
        return max(0, min(len(audio) - 1, center))

    try:
        import librosa

        seg = audio[win_start:win_end]
        mono = np.mean(seg, axis=1) if seg.ndim > 1 else seg
        mono_ds = mono[::2]
        sr_ds = sr // 2
        hint = float(bpm_hint) if 60.0 <= float(bpm_hint) <= 200.0 else None
        _, beats = librosa.beat.beat_track(y=mono_ds, sr=sr_ds, hop_length=256, bpm=hint)
        if len(beats) > 0:
            beat_samples = win_start + librosa.frames_to_samples(beats, hop_length=256) * 2
            nearest = int(beat_samples[np.argmin(np.abs(beat_samples - center))])
            _, score_env = _compute_kick_envelope(seg, sr=sr)
            tol = int(0.038 * sr)
            rel = nearest - win_start
            lo = max(0, rel - tol)
            hi = min(len(score_env), rel + tol + 1)
            if hi > lo:
                refined = win_start + lo + int(np.argmax(score_env[lo:hi]))
                return max(0, min(len(audio) - 1, refined))
            return max(0, min(len(audio) - 1, nearest))
    except Exception:
        pass
    return max(0, min(len(audio) - 1, center))


def apply_highpass_transition(audio: np.ndarray, cutoff_hz: float = 220.0, sr: int = TARGET_SR) -> np.ndarray:
    sos = butter(2, cutoff_hz, btype="highpass", fs=sr, output="sos")
    return sosfilt(sos, audio, axis=0).astype(np.float32)


def render_pro_dj_transition(
    out_tail: np.ndarray,
    in_head: np.ndarray,
    overlap_samples: int,
) -> np.ndarray:
    """
    Renders a Pro DJ Bass-Swap + Equal-Power Crossfade between out_tail and in_head:
    - First half (0..50%): incoming track enters with 220Hz highpass (no bass clash!)
    - Midpoint downbeat (50%): smooth bass swap — outgoing bass rolls off via HPF while incoming bass drops in
    - Equal-power cos/sin gain curve + soft tanh headroom limiter
    """
    n = min(overlap_samples, len(out_tail), len(in_head))
    if n <= TARGET_SR:
        n = min(len(out_tail), len(in_head))
    if n <= 0:
        return in_head

    out_seg = out_tail[:n].astype(np.float32)
    in_seg = in_head[:n].astype(np.float32)

    out_hp = apply_highpass_transition(out_seg, cutoff_hz=230.0)
    in_hp = apply_highpass_transition(in_seg, cutoff_hz=230.0)

    t = np.linspace(0.0, 1.0, n, dtype=np.float32)[:, None]

    if n >= int(14.0 * TARGET_SR):
        # Club Full-Mix Plateau curve for long perfectly-locked rides (>=14s):
        # Track B enters swiftly (0..16%), BOTH tracks ride fully mixed together across 16%..76%
        # with a clean mid-plateau 230 Hz Bass Swap, and Track A glides out over 76%..100%.
        out_gain = np.where(
            t < 0.16,
            1.0 - 0.04 * (t / 0.16),
            np.where(
                t <= 0.76,
                0.96 - 0.08 * ((t - 0.16) / 0.60),
                0.88 * 0.5 * (1.0 + np.cos(math.pi * (t - 0.76) / 0.24)),
            ),
        )
        in_gain = np.where(
            t < 0.16,
            0.96 * 0.5 * (1.0 - np.cos(math.pi * t / 0.16)),
            np.where(
                t <= 0.76,
                0.96 + 0.04 * ((t - 0.16) / 0.60),
                1.0,
            ),
        )
        swap = np.clip((t - 0.44) / 0.14, 0.0, 1.0)
    else:
        # Equal-power fade curves for quick/medium crossfades (<14s)
        out_gain = np.cos(t * (math.pi * 0.5))
        in_gain = np.sin(t * (math.pi * 0.5))
        # Bass-swap envelope peaking smoothly around midpoint (0.40 .. 0.58)
        swap = np.clip((t - 0.40) / 0.18, 0.0, 1.0)
    # Outgoing transitions from full -> HPF after midpoint; incoming transitions from HPF -> full at midpoint
    out_blended = ((1.0 - swap) * out_seg + swap * out_hp) * out_gain
    in_blended = ((1.0 - swap) * in_hp + swap * in_seg) * in_gain

    mixed = out_blended + in_blended
    # Soft saturation ceiling to guarantee 0 clipping during dense drops
    peak = float(np.max(np.abs(mixed)))
    if peak > 0.95:
        mixed = np.tanh(mixed / 0.95) * 0.95
    return mixed.astype(np.float32)


def _refine_kick_phase_offset(
    out_sync: np.ndarray,
    in_sync: np.ndarray,
    sr: int = TARGET_SR,
    max_shift_ms: float = 28.0,
    in_continuation: Optional[np.ndarray] = None,
) -> Tuple[np.ndarray, int]:
    """
    Fine-tunes kick drum phase alignment between out_sync and in_sync within +-max_shift_ms
    using <180 Hz kick attack cross-correlation so kicks hit at the exact same sample.
    Returns (aligned_in_sync, applied_shift_samples).
    """
    n = min(len(out_sync), len(in_sync))
    if n < sr * 2:
        return in_sync, 0

    scan_n = min(n, int(6.0 * sr))
    _, ko = _compute_kick_envelope(out_sync[:scan_n], sr=sr)
    _, ki = _compute_kick_envelope(in_sync[:scan_n], sr=sr)

    norm_o = float(np.sqrt(np.sum(ko * ko)))
    norm_i = float(np.sqrt(np.sum(ki * ki)))
    if norm_o < 1e-6 or norm_i < 1e-6:
        return in_sync, 0

    max_lag = int(round((max_shift_ms * 0.001) * sr))
    margin = max_lag + 16
    if scan_n <= 2 * margin + sr:
        return in_sync, 0

    ko_mid = ko[margin : scan_n - margin]
    zero_corr = float(np.dot(ko_mid, ki[margin : scan_n - margin]))
    best_lag = 0
    best_corr = zero_corr

    coarse_step = max(1, int(round(0.001 * sr)))
    for lag in range(-max_lag, max_lag + 1, coarse_step):
        c = float(np.dot(ko_mid, ki[margin - lag : scan_n - margin - lag]))
        if c > best_corr:
            best_corr = c
            best_lag = lag

    # Fine 4-sample refinement around coarse best_lag
    f_lo = max(-max_lag, best_lag - coarse_step)
    f_hi = min(max_lag, best_lag + coarse_step)
    for lag in range(f_lo, f_hi + 1, 4):
        c = float(np.dot(ko_mid, ki[margin - lag : scan_n - margin - lag]))
        if c > best_corr:
            best_corr = c
            best_lag = lag

    req_ratio = 1.04 if abs(best_lag) <= int(0.030 * sr) else 1.10
    if best_lag == 0 or best_corr < zero_corr * req_ratio:
        return in_sync, 0

    aligned = np.zeros_like(in_sync, dtype=np.float32)
    if best_lag > 0:
        aligned[best_lag:] = in_sync[: len(in_sync) - best_lag]
    else:
        shift = -best_lag
        aligned[: len(in_sync) - shift] = in_sync[shift:]
        if in_continuation is not None and len(in_continuation) >= shift:
            aligned[len(in_sync) - shift :] = in_continuation[:shift]
        elif len(in_sync) > 0:
            # Smooth linear fade from end sample rather than holding flat DC plateau
            end_val = in_sync[-1:]
            fade_t = np.linspace(1.0, 0.0, shift, dtype=np.float32)[:, None]
            aligned[len(in_sync) - shift :] = end_val * fade_t
    return aligned, best_lag


def _compute_sync_source_len(
    out_beats: np.ndarray,
    in_beats: np.ndarray,
    in_beat_0: int,
    sync_beats: int,
    sync_samples: int,
    audio_in_len: int,
) -> int:
    """Computes exact Track 2 span matching sync_beats of Track 1, extrapolating from beatgrid median when fewer beats are cached."""
    src_sync_len = sync_samples
    if len(out_beats) >= 6 and len(in_beats) >= 6:
        med_out = float(np.median(np.diff(out_beats[: min(len(out_beats), 24)])))
        med_in = float(np.median(np.diff(in_beats[: min(len(in_beats), 24)])))
        if med_out > 0 and med_in > 0:
            med_ratio = med_in / med_out
            if len(in_beats) > sync_beats:
                cand_src = int(in_beats[sync_beats]) - in_beat_0
                local_ratio = cand_src / max(1, sync_samples)
                # Guard against skipped/double-counted beat in a long array: reject cand_src if it diverges >3% from median IBI ratio
                if 0.94 <= local_ratio <= 1.06 and abs(local_ratio - med_ratio) <= 0.03 and (in_beat_0 + cand_src) < (audio_in_len - TARGET_SR * 2):
                    return cand_src
            if 0.94 <= med_ratio <= 1.06 and abs(med_ratio - 1.0) > 0.002:
                cand_extrap = int(round(sync_samples * med_ratio))
                if (in_beat_0 + cand_extrap) < (audio_in_len - TARGET_SR * 2):
                    return cand_extrap
    elif len(in_beats) > sync_beats:
        cand_src = int(in_beats[sync_beats]) - in_beat_0
        local_ratio = cand_src / max(1, sync_samples)
        if 0.94 <= local_ratio <= 1.06 and (in_beat_0 + cand_src) < (audio_in_len - TARGET_SR * 2):
            return cand_src
    return src_sync_len


def _estimate_kick_corr_lag(
    ko_win: np.ndarray,
    ki_win: np.ndarray,
    sr: int,
    max_shift_ms: float = 55.0,
) -> Tuple[int, float]:
    """
    Measures live sample phase lag between Track 1 kick envelope (ko_win) and Track 2 (ki_win).
    Returns (best_lag_samples, confidence_ratio).
    Positive lag => Track 2's kicks arrive earlier than Track 1 (Track 2 is slightly ahead/faster).
    """
    n = min(len(ko_win), len(ki_win))
    if n < sr:
        return 0, 1.0
    max_lag = int(round((max_shift_ms * 0.001) * sr))
    margin = max_lag + 8
    if n <= 2 * margin + int(0.4 * sr):
        return 0, 1.0

    norm_o = float(np.sqrt(np.sum(ko_win * ko_win)))
    norm_i = float(np.sqrt(np.sum(ki_win * ki_win)))
    if norm_o < 1e-6 or norm_i < 1e-6:
        return 0, 1.0

    ko_mid = ko_win[margin : n - margin]
    zero_corr = float(np.dot(ko_mid, ki_win[margin : n - margin]))
    best_lag = 0
    best_corr = zero_corr

    step = max(1, int(round(0.0015 * sr)))
    for lag in range(-max_lag, max_lag + 1, step):
        c = float(np.dot(ko_mid, ki_win[margin - lag : n - margin - lag]))
        if c > best_corr:
            best_corr = c
            best_lag = lag

    f_lo = max(-max_lag, best_lag - step)
    f_hi = min(max_lag, best_lag + step)
    for lag in range(f_lo, f_hi + 1, 6):
        c = float(np.dot(ko_mid, ki_win[margin - lag : n - margin - lag]))
        if c > best_corr:
            best_corr = c
            best_lag = lag

    ratio = best_corr / max(zero_corr, 1e-9)
    return best_lag, ratio


def _build_bar_boundaries(
    out_sync_len: int,
    out_beat_0: int,
    out_beats: np.ndarray,
    sr: int,
) -> List[Tuple[int, int]]:
    """Splits [0 .. out_sync_len) into musical ~4-beat bars for bar-by-bar DJ pitch riding."""
    rel_beats: List[int] = []
    if out_beats is not None and len(out_beats) >= 2:
        for b in out_beats:
            rb = int(b) - int(out_beat_0)
            if 0 <= rb <= out_sync_len:
                rel_beats.append(rb)
    min_bar = int(1.2 * sr)
    max_bar = int(3.0 * sr)
    points = [0]
    if len(rel_beats) >= 5:
        for b in rel_beats[4::4]:
            if b - points[-1] >= min_bar and (out_sync_len - b) >= min_bar:
                points.append(b)
    if len(points) == 1:
        step = int(2.0 * sr)
        pos = step
        while out_sync_len - pos >= min_bar:
            points.append(pos)
            pos += step
    # Ensure no excessively long un-tracked segment > max_bar
    refined_pts = [0]
    for p in points[1:]:
        while p - refined_pts[-1] > max_bar + min_bar:
            refined_pts.append(refined_pts[-1] + int(2.0 * sr))
        refined_pts.append(p)
    while out_sync_len - refined_pts[-1] > max_bar + min_bar:
        refined_pts.append(refined_pts[-1] + int(2.0 * sr))
    refined_pts.append(out_sync_len)
    return [(refined_pts[i], refined_pts[i + 1]) for i in range(len(refined_pts) - 1)]


_RUBBERBAND_CLI_BIN: Optional[str] = shutil.which("rubberband")


def _build_elastic_beat_timemap(
    n_sync: int,
    eff_in_start: int,
    audio_in_len: int,
    out_beat_0: int,
    out_beats: np.ndarray,
    ki_full: np.ndarray,
    env_lo: int,
    nom_ratio: float,
    sr: int,
    in_beats: Optional[np.ndarray] = None,
) -> Tuple[List[Tuple[int, int]], int]:
    """
    Constructs a strictly monotonic, bounded beat-by-beat keyframe map
    [(src_sample_rel, dst_sample_rel), ...] locking every individual incoming beat
    (preferring neural Beat This! beats when aligned, refined by sharp percussive kick peaks)
    onto every outgoing beat of Track 1 without drifting on melodic basslines or treble.
    Returns (timemap_pairs, total_src_samples_consumed).
    """
    ob_rel: List[int] = [0]
    if out_beats is not None and len(out_beats) >= 2:
        for b in out_beats:
            rb = int(b) - int(out_beat_0)
            if int(0.22 * sr) <= rb <= n_sync - int(0.22 * sr):
                if rb - ob_rel[-1] >= int(0.26 * sr):
                    ob_rel.append(rb)

    if len(ob_rel) < 3:
        step = max(int(0.35 * sr), int(round(0.50 * sr)))
        pos = step
        while pos <= n_sync - int(0.25 * sr):
            ob_rel.append(pos)
            pos += step

    max_avail_src = max(16, audio_in_len - eff_in_start - 4)
    ib_rel = np.array([], dtype=np.int64)
    if in_beats is not None and len(in_beats) >= 2:
        # Only trust in_beats if they are actually phase-aligned with eff_in_start (Beat 0);
        # if Step-1 kick-phase lock shifted eff_in_start >22ms away from in_beats, in_beats is stale.
        b0_dist = int(np.min(np.abs(np.asarray(in_beats, dtype=np.int64) - int(eff_in_start))))
        if b0_dist <= int(0.022 * sr):
            rel_list = [int(b) - int(eff_in_start) for b in in_beats if 0 <= (int(b) - int(eff_in_start)) < max_avail_src]
            if rel_list:
                ib_rel = np.sort(np.array(rel_list, dtype=np.int64))

    # Nominal per-beat period of Track 2 (in source samples) so beat k of Track 1 anchors
    # directly to beat k of Track 2 — tracking live Track 1 tempo ramps (+4 BPM) effortlessly
    # while eliminating open-loop runaway phase slip from a single noisy beat!
    # Note: np.diff(in_beats) is phase-invariant, so it gives Track 2's true IBI even if
    # Step-1 kick-phase lock shifted eff_in_start away from in_beats[0].
    ob_ibis = np.diff(np.array(ob_rel, dtype=np.float64)) if len(ob_rel) >= 2 else np.array([], dtype=np.float64)
    med_out_ibi = float(np.median(ob_ibis)) if len(ob_ibis) > 0 else float(0.50 * sr)
    t_in_nom = med_out_ibi * float(nom_ratio)
    if in_beats is not None and len(in_beats) >= 6:
        ib_raw_ibis = np.diff(np.sort(np.asarray(in_beats, dtype=np.float64)))
        valid_ib = ib_raw_ibis[(ib_raw_ibis >= 0.72 * t_in_nom) & (ib_raw_ibis <= 1.32 * t_in_nom)]
        if len(valid_ib) >= 4:
            t_in_nom = float(np.median(valid_ib))

    min_step_r = max(0.91, nom_ratio * 0.948)
    max_step_r = min(1.09, nom_ratio * 1.052)
    min_cur_r = max(0.92, nom_ratio * 0.975)
    max_cur_r = min(1.08, nom_ratio * 1.025)
    cur_r = float(nom_ratio)

    pairs: List[Tuple[int, int]] = [(0, 0)]
    prev_in = 0.0
    prev_out = 0

    for beat_k, s_out in enumerate(ob_rel[1:], start=1):
        dt_out = s_out - prev_out
        if dt_out <= 32:
            continue
        rec_pred = prev_in + float(dt_out) * cur_r
        # Beat-count anchor (beat k of Track 2) stays exact even when Track 1 speeds up/slows down!
        beat_pred = float(beat_k) * t_in_nom
        # Allow genuine gradual Track 2 tempo drift (~3.5%) while preventing sudden +70ms phase slips
        max_beat_band = max(float(0.035 * sr), 0.035 * beat_pred)
        pred_in = rec_pred
        s_in = pred_in

        # 1. Prefer verified/neural in_beat anchored to BOTH beat_pred and rec_pred so a single outlier
        #    on beat k-1 never severs Beat This! lock on beat k..N.
        used_in_beat = False
        if len(ib_rel) > 0:
            idx_b = int(np.argmin(np.abs(ib_rel - int(round(beat_pred)))))
            near_b = int(ib_rel[idx_b])
            idx_r = int(np.argmin(np.abs(ib_rel - int(round(rec_pred)))))
            near_r = int(ib_rel[idx_r])
            cand_ib: Optional[int] = None
            if abs(near_b - beat_pred) <= max_beat_band and abs(near_b - rec_pred) <= int(0.055 * sr):
                cand_ib = near_b
            elif abs(near_r - rec_pred) <= int(0.028 * sr) and abs(near_r - beat_pred) <= max_beat_band:
                cand_ib = near_r
            if cand_ib is not None:
                s_in = float(cand_ib)
                used_in_beat = True
                tol_micro = int(0.010 * sr)
                center_env = (eff_in_start + cand_ib) - env_lo
                lo = max(0, center_env - tol_micro)
                hi = min(len(ki_full), center_env + tol_micro + 1)
                if hi - lo >= 8:
                    win = ki_full[lo:hi]
                    pk_val = float(np.max(win))
                    med_val = float(np.median(win))
                    if med_val > 1e-6 and pk_val >= 1.70 * med_val:
                        pk_env = lo + int(np.argmax(win))
                        micro_cand = float((pk_env + env_lo) - eff_in_start) + _parabolic_peak_offset(ki_full, pk_env)
                        if abs(micro_cand - beat_pred) <= max_beat_band:
                            s_in = micro_cand

        # 2. Fallback: snap to strong percussive kick attack, strictly bounded around beat_pred
        if not used_in_beat:
            if abs(rec_pred - beat_pred) > float(0.018 * sr):
                search_center = 0.60 * beat_pred + 0.40 * rec_pred
            else:
                search_center = rec_pred
            s_in = search_center
            tol_in = min(int(0.022 * sr), max(8, int(round(0.085 * dt_out * cur_r))))
            center_env = (eff_in_start + int(round(search_center))) - env_lo
            lo = max(0, center_env - tol_in)
            hi = min(len(ki_full), center_env + tol_in + 1)
            if hi - lo >= 8:
                win = ki_full[lo:hi]
                pk_val = float(np.max(win))
                med_val = float(np.median(win))
                if med_val > 1e-6 and pk_val >= 1.65 * med_val:
                    pk_env = lo + int(np.argmax(win))
                    cand_in = float((pk_env + env_lo) - eff_in_start) + _parabolic_peak_offset(ki_full, pk_env)
                    fb_band = max(float(0.024 * sr), 0.028 * beat_pred)
                    if abs(cand_in - beat_pred) <= fb_band:
                        s_in = cand_in

        min_step = float(dt_out) * min_step_r
        max_step = float(dt_out) * max_step_r
        s_in = max(prev_in + min_step, min(prev_in + max_step, s_in))
        if int(round(s_in)) >= max_avail_src - int(0.15 * sr):
            break

        step_ratio = (s_in - prev_in) / float(dt_out)
        cur_r = max(min_cur_r, min(max_cur_r, 0.85 * cur_r + 0.15 * step_ratio))
        s_in_int = max(pairs[-1][0] + 16, int(round(s_in)))
        pairs.append((s_in_int, int(s_out)))
        prev_in = float(s_in_int)
        prev_out = int(s_out)

    rem_out = max(0, n_sync - pairs[-1][1])
    total_src = int(round(pairs[-1][0] + rem_out * cur_r))
    total_src = max(pairs[-1][0] + max(1, rem_out // 2), min(max_avail_src, total_src))
    if rem_out > 0:
        pairs.append((total_src, n_sync))
    else:
        pairs[-1] = (total_src, n_sync)
    return pairs, total_src


def _warp_with_rubberband_timemap(
    src_audio: np.ndarray,
    n_sync: int,
    timemap_pairs: List[Tuple[int, int]],
    sr: int = TARGET_SR,
) -> Optional[np.ndarray]:
    """
    Runs native Rubberband (`-2 -c 5 --centre-focus --timemap`) in /dev/shm RAM tmpfs
    for phase-coherent Master-Tempo elastic beat-to-beat warping (<2-4ms kick accuracy).
    """
    if not _RUBBERBAND_CLI_BIN or len(src_audio) < 64 or n_sync < 64 or len(timemap_pairs) < 2:
        return None
    shm_root = "/dev/shm" if os.path.isdir("/dev/shm") and os.access("/dev/shm", os.W_OK) else None
    try:
        with tempfile.TemporaryDirectory(prefix="oa_rb_", dir=shm_root) as tmpd:
            in_wav = os.path.join(tmpd, "in.wav")
            out_wav = os.path.join(tmpd, "out.wav")
            map_txt = os.path.join(tmpd, "timemap.txt")
            sf.write(in_wav, src_audio.astype(np.float32), sr, subtype="FLOAT")
            lines = [f"{max(0, min(len(src_audio), si))} {max(0, min(n_sync, so))}\n" for si, so in timemap_pairs]
            lines[-1] = f"{len(src_audio)} {n_sync}\n"
            with open(map_txt, "w", encoding="ascii") as mf:
                mf.writelines(lines)
            cmd = [
                _RUBBERBAND_CLI_BIN,
                "-2",
                "-c",
                "5",
                "--centre-focus",
                "-q",
                "--timemap",
                map_txt,
                "-D",
                f"{n_sync / float(sr):.6f}",
                in_wav,
                out_wav,
            ]
            res = subprocess.run(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=12)
            if res.returncode != 0 or not os.path.exists(out_wav):
                return None
            warped, _ = sf.read(out_wav, dtype="float32", always_2d=True)
            if len(warped) > n_sync:
                return warped[:n_sync].astype(np.float32)
            if len(warped) < n_sync and len(warped) > 0:
                pad = np.repeat(warped[-1:], n_sync - len(warped), axis=0)
                return np.concatenate([warped, pad], axis=0).astype(np.float32)
            return warped.astype(np.float32)
    except Exception:
        return None


def _measure_sync_kick_lock(
    out_sync: np.ndarray,
    in_sync: np.ndarray,
    sr: int = TARGET_SR,
) -> Tuple[float, float]:
    """
    Evaluates kick-envelope alignment across the ENTIRE transition (up to 4 chunks covering
    0..100%) so mid- or late-transition phase drift can never go undetected.
    Returns (mean_zero_lag_corr, max_abs_lag_ms).
    """
    n = min(len(out_sync), len(in_sync))
    if n < sr * 2:
        return 0.0, 0.0
    _, ko = _compute_kick_envelope(out_sync[:n], sr=sr)
    _, ki = _compute_kick_envelope(in_sync[:n], sr=sr)
    n_chunks = max(1, min(4, int(n // max(1, int(4.5 * sr)))))
    chunk_len = n // n_chunks
    corrs: List[float] = []
    max_lag_ms = 0.0
    for c_idx in range(n_chunks):
        s0 = c_idx * chunk_len
        s1 = n if c_idx == n_chunks - 1 else (s0 + chunk_len)
        a = ko[s0:s1]
        b = ki[s0:s1]
        na = float(np.linalg.norm(a))
        nb = float(np.linalg.norm(b))
        if na < 1e-6 or nb < 1e-6:
            continue
        corrs.append(float(np.dot(a, b)) / (na * nb))
        lag_s, ratio = _estimate_kick_corr_lag(a, b, sr=sr, max_shift_ms=75.0)
        if ratio >= 1.12:
            max_lag_ms = max(max_lag_ms, abs(lag_s) * 1000.0 / float(sr))
    mean_corr = float(np.mean(corrs)) if corrs else 0.0
    return mean_corr, max_lag_ms


def _stretch_sync_by_beats(
    out_sync: np.ndarray,
    audio_in: np.ndarray,
    in_beat_0: int,
    out_beat_0: int,
    out_beats: np.ndarray,
    in_beats: np.ndarray,
    sync_beats: int,
    sync_samples: int,
    src_sync_len: int,
    sr: int = TARGET_SR,
) -> Tuple[np.ndarray, int]:
    """
    Surgical Elastic Beat-by-Beat Time-Warping & Kick-Phase Lock:
    - Locks Beat 0 kick phase by adjusting Track 2's true audio entry cursor (+-80ms).
    - Builds a beat-by-beat keyframe map matching EVERY individual beat of Track 2 onto Track 1
      (eliminating live 70s/80s drummer intra-bar tempo fluctuations!).
    - Warps continuously via Rubberband `--timemap --centre-focus` in /dev/shm (or beat-by-beat
      soxr HQ fallback) + final sub-millisecond kick cross-correlation trim.
    Returns (aligned_in_sync, effective_resume_sample).
    """
    n_sync = len(out_sync)
    if n_sync <= 0:
        return np.zeros((0, 2), dtype=np.float32), in_beat_0

    raw_ratio = src_sync_len / max(1, n_sync)
    nom_ratio = raw_ratio if (0.92 <= raw_ratio <= 1.08) else 1.0
    eff_src_total = int(round(n_sync * nom_ratio))

    # Short clips (<= 2.6s) use a clean single stretch + kick phase trim
    if n_sync <= int(2.6 * sr) or (in_beat_0 + eff_src_total) >= len(audio_in) - int(0.4 * sr):
        avail = max(0, len(audio_in) - in_beat_0)
        take = min(eff_src_total, avail) if eff_src_total > 0 else min(n_sync, avail)
        if abs(take - n_sync) > 4 and 0.92 <= (take / max(1, n_sync)) <= 1.08:
            warped = _stretch_sync_segment(audio_in[in_beat_0 : in_beat_0 + take].astype(np.float32), n_sync)
        else:
            take = min(n_sync, avail)
            warped = audio_in[in_beat_0 : in_beat_0 + take].astype(np.float32)
            if take < n_sync and take > 0:
                warped = np.concatenate([warped, np.repeat(warped[-1:], n_sync - take, axis=0)], axis=0)
        cont_start = in_beat_0 + take
        in_cont = audio_in[cont_start : min(len(audio_in), cont_start + int(0.095 * sr))].astype(np.float32)
        aligned, applied_shift = _refine_kick_phase_offset(
            out_sync, warped, sr=sr, max_shift_ms=75.0, in_continuation=in_cont
        )
        resume = max(in_beat_0 + 1, min(len(audio_in) - 1, in_beat_0 + take - applied_shift))
        return aligned, resume

    # Step 1: Global Beat-0 kick phase lock by adjusting true source start inside audio_in
    probe_n = min(n_sync, int(7.5 * sr))
    probe_src = min(len(audio_in) - in_beat_0, int(round(probe_n * nom_ratio)))
    probe_warped = _stretch_sync_segment(audio_in[in_beat_0 : in_beat_0 + probe_src].astype(np.float32), probe_n)
    _, ko_probe = _compute_kick_envelope(out_sync[:probe_n], sr=sr)
    _, ki_probe = _compute_kick_envelope(probe_warped, sr=sr)
    lag0, corr0 = _estimate_kick_corr_lag(ko_probe, ki_probe, sr=sr, max_shift_ms=80.0)
    req0 = 1.03 if abs(lag0) <= int(0.030 * sr) else 1.08
    if corr0 < req0:
        lag0 = 0
    eff_in_start = max(
        0,
        min(len(audio_in) - eff_src_total - int(0.25 * sr), in_beat_0 - int(round(lag0 * nom_ratio))),
    )

    # Step 2: Build beat-by-beat elastic keyframe map from zero-phase kick envelopes
    in_pad = int(0.25 * sr)
    env_lo = max(0, eff_in_start - in_pad)
    env_hi = min(len(audio_in), eff_in_start + int(round(n_sync * 1.12)) + in_pad)
    _, ki_full = _compute_kick_envelope(audio_in[env_lo:env_hi], sr=sr)

    timemap_pairs, total_src_take = _build_elastic_beat_timemap(
        n_sync=n_sync,
        eff_in_start=eff_in_start,
        audio_in_len=len(audio_in),
        out_beat_0=out_beat_0,
        out_beats=out_beats,
        ki_full=ki_full,
        env_lo=env_lo,
        nom_ratio=nom_ratio,
        sr=sr,
        in_beats=in_beats,
    )

    src_slice = audio_in[eff_in_start : eff_in_start + total_src_take].astype(np.float32)
    rb_warped = _warp_with_rubberband_timemap(src_slice, n_sync, timemap_pairs, sr=sr)
    if rb_warped is not None and len(rb_warped) == n_sync:
        cont_pos = eff_in_start + total_src_take
        in_cont = audio_in[cont_pos : min(len(audio_in), cont_pos + int(0.040 * sr))].astype(np.float32)
        aligned_rb, micro_shift = _refine_kick_phase_offset(
            out_sync, rb_warped, sr=sr, max_shift_ms=16.0, in_continuation=in_cont
        )
        resume_rb = max(eff_in_start + 1, min(len(audio_in) - 1, cont_pos - micro_shift))

        # Full-transition anti-drift verification: if any quarter of the elastic warp drifted >14ms,
        # compare against a clean constant-tempo linear stretch and keep whichever locks tighter!
        el_corr, el_max_lag = _measure_sync_kick_lock(out_sync, aligned_rb, sr=sr)
        if el_max_lag > 14.0 or el_corr < 0.22:
            lin_take = min(len(audio_in) - eff_in_start, max(64, eff_src_total))
            if lin_take >= int(2.0 * sr):
                lin_warped = _stretch_sync_segment(
                    audio_in[eff_in_start : eff_in_start + lin_take].astype(np.float32), n_sync
                )
                lin_cont_pos = eff_in_start + lin_take
                lin_cont = audio_in[lin_cont_pos : min(len(audio_in), lin_cont_pos + int(0.040 * sr))].astype(np.float32)
                aligned_lin, lin_shift = _refine_kick_phase_offset(
                    out_sync, lin_warped, sr=sr, max_shift_ms=22.0, in_continuation=lin_cont
                )
                lin_corr, lin_max_lag = _measure_sync_kick_lock(out_sync, aligned_lin, sr=sr)
                if (lin_max_lag + 4.0 < el_max_lag and lin_corr >= el_corr * 0.92) or (lin_corr > el_corr + 0.08):
                    resume_lin = max(eff_in_start + 1, min(len(audio_in) - 1, lin_cont_pos - lin_shift))
                    return aligned_lin, resume_lin

        return aligned_rb, resume_rb

    # Step 3: Pure-Python beat-by-beat fallback (stretching each individual beat with 8ms seam)
    n_ch = out_sync.shape[1] if out_sync.ndim > 1 else 2
    aligned = np.zeros((n_sync, n_ch), dtype=np.float32)
    seam_n = int(0.008 * sr)
    prev_tail_pad = np.zeros((0, n_ch), dtype=np.float32)

    for p_idx in range(len(timemap_pairs) - 1):
        in_s_rel, b_start = timemap_pairs[p_idx]
        in_e_rel, b_end = timemap_pairs[p_idx + 1]
        l_out = b_end - b_start
        if l_out <= 0:
            continue
        in_s = eff_in_start + in_s_rel
        in_e = min(len(audio_in), eff_in_start + max(in_s_rel + 16, in_e_rel))
        seg_ratio = (in_e - in_s) / float(max(1, l_out))
        is_last = (p_idx == len(timemap_pairs) - 2)
        if not is_last and (in_e + int(round(seam_n * seg_ratio))) < len(audio_in):
            ext_in = min(len(audio_in), in_e + int(round(seam_n * seg_ratio)))
            beat_ext = _stretch_sync_segment(audio_in[in_s:ext_in].astype(np.float32), l_out + seam_n)
            warped_beat = beat_ext[:l_out]
            next_tail_pad = beat_ext[l_out : l_out + seam_n]
        else:
            warped_beat = _stretch_sync_segment(audio_in[in_s:in_e].astype(np.float32), l_out)
            next_tail_pad = np.zeros((0, n_ch), dtype=np.float32)

        if len(prev_tail_pad) > 0:
            cf = min(len(prev_tail_pad), len(warped_beat), seam_n)
            if cf > 4:
                fade = np.linspace(0.0, 1.0, cf, dtype=np.float32)[:, None]
                warped_beat[:cf] = prev_tail_pad[:cf] * (1.0 - fade) + warped_beat[:cf] * fade

        aligned[b_start:b_end] = warped_beat[:l_out]
        prev_tail_pad = next_tail_pad

    resume = max(eff_in_start + 1, min(len(audio_in) - 1, eff_in_start + total_src_take))
    return aligned, resume


def estimate_out_tail_bpm(
    out_tail: np.ndarray,
    fallback_bpm: float,
    sr: int = TARGET_SR,
) -> float:
    """
    Measures true local outro/intro tempo (+-0.01 BPM via Theil-Sen slope over zero-phase
    kick peaks) when steady kick pulses are verified (>=10 beats, cv<=0.055).
    """
    fb = max(65.0, min(190.0, float(fallback_bpm)))
    if len(out_tail) < sr * 6:
        return fb
    scan = out_tail[: min(len(out_tail), 26 * sr)]
    if _segment_pulse_contrast(scan, sr=sr) < 1.40:
        return fb
    beats = extract_local_beat_samples(scan, fb, sr=sr, allow_extrapolate=False)
    if len(beats) < 10:
        return fb
    ibis = np.diff(beats).astype(np.float64) / float(sr)
    cv = float(np.std(ibis) / max(float(np.mean(ibis)), 1e-6))
    if cv > 0.055:
        return fb
    _, score_env = _compute_kick_envelope(scan, sr=sr)
    sub_times = np.array(
        [(float(b) + _parabolic_peak_offset(score_env, int(b))) / float(sr) for b in beats],
        dtype=np.float64,
    )
    k_idx = np.arange(len(sub_times), dtype=np.float64)
    slope, _, _, _ = theilslopes(sub_times, k_idx)
    est = (60.0 / float(slope)) if slope > 0.2 else (60.0 / float(np.median(ibis)))
    if (0.93 * fb) <= est <= (1.07 * fb):
        return round(est, 2)
    return fb


def render_beatlocked_crossfade(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    precomputed_out_beats: Optional[np.ndarray] = None,
    precomputed_in_beats: Optional[np.ndarray] = None,
    target_sync_sec: Optional[float] = None,
) -> Tuple[np.ndarray, int]:
    """
    Adaptive phase-locked Bass-Swap Crossfade (quick ~5s, medium ~10-12s, or long 80s-style 12-20+s)
    using bar-by-bar beatgrid lock + kick phase alignment across the entire crossfade span.
    Returns (transition_audio, resume_sample_in_audio_in).
    """
    in_start = max(0, min(max(0, len(audio_in) - TARGET_SR), int(in_start_sample)))
    bpm = max(float(anchor_bpm), 80.0)
    beat_sec = 60.0 / bpm
    goal_sec = float(target_sync_sec) if target_sync_sec is not None else 10.0
    sync_beats = 64
    for cand_beats in (8, 12, 16, 20, 24, 28, 32, 36, 40, 44, 48, 56, 64):
        if cand_beats * beat_sec >= goal_sec:
            sync_beats = cand_beats
            break
    nominal_sync = min(len(out_tail), int(round(max(goal_sec, sync_beats * beat_sec) * TARGET_SR)))

    scan_limit = max(15, int(math.ceil(goal_sec)) + 4) * TARGET_SR
    out_beats = (
        precomputed_out_beats
        if precomputed_out_beats is not None and len(precomputed_out_beats) >= 2
        else extract_local_beat_samples(out_tail[: min(len(out_tail), scan_limit)], bpm, sr=TARGET_SR)
    )
    if precomputed_in_beats is not None and len(precomputed_in_beats) >= 2:
        in_beats = precomputed_in_beats
    else:
        in_beats = extract_local_beat_samples(
            audio_in[in_start : min(len(audio_in), in_start + scan_limit)], bpm, sr=TARGET_SR
        ) + in_start

    db_out_i, _, _ = align_downbeat_pair(
        out_tail,
        out_beats,
        audio_in,
        in_beats,
        in_start,
        min_remaining_out_samples=max(TARGET_SR * 4, min(nominal_sync, len(out_tail) - int(2.2 * TARGET_SR))),
        sr=TARGET_SR,
        pinned_in=True,
    )
    eff_out_beats = out_beats[db_out_i:] if 0 < db_out_i < len(out_beats) else out_beats

    out_beat_0 = int(eff_out_beats[0]) if len(eff_out_beats) > 0 and int(eff_out_beats[0]) < int(3.5 * TARGET_SR) and (len(out_tail) - int(eff_out_beats[0])) >= TARGET_SR * 4 else 0
    sync_samples = min(nominal_sync, len(out_tail) - out_beat_0)
    if len(eff_out_beats) > sync_beats:
        cand_len = int(eff_out_beats[sync_beats]) - out_beat_0
        if cand_len > TARGET_SR * 3 and (out_beat_0 + cand_len) <= len(out_tail):
            sync_samples = cand_len

    in_beat_0 = int(in_beats[0]) if len(in_beats) > 0 and abs(int(in_beats[0]) - in_start) < int(2.5 * TARGET_SR) else in_start
    if in_beat_0 >= len(audio_in) - max(sync_samples, TARGET_SR * 4):
        in_beat_0 = in_start

    src_sync_len = _compute_sync_source_len(eff_out_beats, in_beats, in_beat_0, sync_beats, sync_samples, len(audio_in))

    max_avail_in = max(1, len(audio_in) - in_beat_0 - TARGET_SR * 2)
    if src_sync_len > max_avail_in:
        src_sync_len = min(sync_samples, len(audio_in) - in_beat_0)
        sync_samples = min(sync_samples, src_sync_len)

    if sync_samples <= TARGET_SR * 2 or src_sync_len <= TARGET_SR * 2:
        return out_tail.astype(np.float32), in_beat_0

    prefix = out_tail[:out_beat_0].astype(np.float32) if out_beat_0 > 0 else np.zeros((0, 2), dtype=np.float32)
    out_sync = out_tail[out_beat_0 : out_beat_0 + sync_samples].astype(np.float32)
    in_sync, resume_sample = _stretch_sync_by_beats(
        out_sync,
        audio_in,
        in_beat_0=in_beat_0,
        out_beat_0=out_beat_0,
        out_beats=eff_out_beats,
        in_beats=in_beats,
        sync_beats=sync_beats,
        sync_samples=sync_samples,
        src_sync_len=src_sync_len,
        sr=TARGET_SR,
    )
    xf = render_pro_dj_transition(out_sync, in_sync, sync_samples)
    trans = np.concatenate([prefix, xf], axis=0) if len(prefix) > 0 else xf
    return trans, resume_sample


def _regularize_kick_beatgrid(
    score_env: np.ndarray,
    raw_beats: np.ndarray,
    bpm_hint: float,
    sr: int,
    n: int,
) -> np.ndarray:
    """
    Regularizes detected beats onto a periodic <180 Hz kick grid (eliminating spurious double
    hits and offbeat snare snaps via folded modulo periodogram + smooth peak tracking).
    """
    eff_bpm = max(65.0, min(190.0, float(bpm_hint))) if bpm_hint > 0 else 120.0
    T_nom = (60.0 / eff_bpm) * sr

    # Filter consecutive raw beats to true beat-scale intervals
    if len(raw_beats) >= 3:
        clean_raw = [int(raw_beats[0])]
        for b in raw_beats[1:]:
            if (int(b) - clean_raw[-1]) >= int(0.72 * T_nom):
                clean_raw.append(int(b))
        ibis = np.diff(np.array(clean_raw, dtype=np.float64))
        valid_ibis = ibis[(ibis >= 0.78 * T_nom) & (ibis <= 1.24 * T_nom)]
        T_beat = float(np.median(valid_ibis)) if len(valid_ibis) >= 2 else T_nom
    else:
        T_beat = T_nom

    period_i = max(int(0.28 * sr), int(round(T_beat)))
    fold_n = min(n, int(10 * T_beat))
    hist = np.zeros(period_i, dtype=np.float64)
    k_folds = fold_n // period_i
    if k_folds >= 2:
        reshaped = score_env[: k_folds * period_i].reshape(k_folds, period_i)
        hist = np.sum(reshaped, axis=0)
        anchor = int(np.argmax(hist))
    elif len(raw_beats) > 0:
        anchor = int(raw_beats[0]) % period_i
    else:
        anchor = int(np.argmax(score_env[: min(n, period_i)]))

    grid: List[int] = []
    cur_period = float(T_beat)
    tol = max(int(0.025 * sr), int(round(0.14 * cur_period)))

    lo0 = max(0, anchor - tol)
    hi0 = min(n, anchor + tol + 1)
    first_b = (lo0 + int(np.argmax(score_env[lo0:hi0]))) if hi0 > lo0 else min(n - 1, anchor)
    grid.append(first_b)

    while True:
        pred = int(round(grid[-1] + cur_period))
        if pred >= n - int(0.04 * sr):
            break
        lo = max(grid[-1] + int(0.68 * T_beat), pred - tol)
        hi = min(n, pred + tol + 1)
        if hi <= lo:
            break
        win = score_env[lo:hi]
        peak_val = float(np.max(win))
        med_val = float(np.median(win))
        snapped = lo + int(np.argmax(win))
        if med_val > 1e-6 and peak_val >= 1.25 * med_val:
            step = float(snapped - grid[-1])
            cur_period = max(0.84 * T_beat, min(1.18 * T_beat, 0.85 * cur_period + 0.15 * step))
            grid.append(snapped)
        else:
            grid.append(pred)

    return np.array(grid, dtype=np.int64)


def extract_local_beat_samples(
    audio_seg: np.ndarray,
    bpm_hint: float,
    sr: int = TARGET_SR,
    allow_extrapolate: bool = True,
) -> np.ndarray:
    """
    Detects local beat timestamps in audio_seg and locks each beat onto
    the exact low-frequency (<180 Hz) kick drum transient energy.
    """
    n = len(audio_seg)
    if n < sr:
        return np.array([], dtype=np.int64)

    _, score_env = _compute_kick_envelope(audio_seg, sr=sr)
    mono = np.mean(audio_seg, axis=1).astype(np.float32) if audio_seg.ndim > 1 else audio_seg.astype(np.float32)

    tol = int(0.038 * sr)
    min_sep = int(0.28 * sr)
    beats_samples: List[int] = []

    neural_beats, _ = _try_neural_beat_this(mono, sr)
    if neural_beats is not None and len(neural_beats) >= 4:
        pruned_nb = _prune_neural_beats(neural_beats, bpm_hint=bpm_hint, sr=sr, score_env=score_env)
        aligned_nb = _align_neural_beats_to_percussive_kicks(pruned_nb, score_env, sr=sr)
        if len(aligned_nb) >= 4:
            # Trust Beat This!'s Transformer beatgrid directly (phase-locked to percussive kicks, never hijacked by basslines)
            return aligned_nb
    else:
        try:
            import librosa

            mono_ds = mono[::2]
            sr_ds = sr // 2
            hint = float(bpm_hint) if 60.0 <= bpm_hint <= 200.0 else None
            _, beat_frames = librosa.beat.beat_track(y=mono_ds, sr=sr_ds, hop_length=256, bpm=hint)
            if len(beat_frames) > 0:
                raw = librosa.frames_to_samples(beat_frames, hop_length=256) * 2
                for b in raw:
                    b_int = int(b)
                    if 0 <= b_int < n:
                        lo = max(0, b_int - tol)
                        hi = min(n, b_int + tol + 1)
                        snapped = (lo + int(np.argmax(score_env[lo:hi]))) if hi > lo else b_int
                        if not beats_samples or (snapped - beats_samples[-1]) >= min_sep:
                            beats_samples.append(snapped)
        except Exception:
            pass

    raw_arr = np.array(beats_samples, dtype=np.int64)
    if len(raw_arr) >= 4:
        ibis = np.diff(raw_arr).astype(np.float64) / float(sr)
        raw_cv = float(np.std(ibis) / max(float(np.mean(ibis)), 1e-6))
        if raw_cv <= 0.22:
            return _regularize_kick_beatgrid(score_env, raw_arr, bpm_hint, sr, n)
        return raw_arr

    if allow_extrapolate and bpm_hint > 0:
        return _regularize_kick_beatgrid(score_env, raw_arr, bpm_hint, sr, n)

    return raw_arr


def _segment_pulse_contrast(audio_seg: np.ndarray, sr: int = TARGET_SR) -> float:
    """Measures percussive/kick pulse contrast (p95 / p50 of smoothed envelope)."""
    if len(audio_seg) < sr:
        return 1.0
    mono = np.mean(audio_seg, axis=1).astype(np.float32) if audio_seg.ndim > 1 else audio_seg.astype(np.float32)
    # Decimate ~10x for fast envelope measurement
    mono_ds = mono[::10]
    sr_ds = max(100, sr // 10)
    sos_lp = butter(2, min(220.0, sr_ds * 0.42), btype="lowpass", fs=sr_ds, output="sos")
    low = np.abs(sosfilt(sos_lp, mono_ds))
    step = max(1, int(0.025 * sr_ds))
    n_hops = len(low) // step
    if n_hops < 8:
        return 1.0
    low_rms = np.sqrt(np.mean(low[: n_hops * step].reshape(n_hops, step) ** 2, axis=1))
    full_rms = np.sqrt(np.mean(mono_ds[: n_hops * step].reshape(n_hops, step) ** 2, axis=1))
    c_low = float(np.percentile(low_rms, 95) / max(float(np.percentile(low_rms, 50)), 1e-6))
    c_full = float(np.percentile(full_rms, 95) / max(float(np.percentile(full_rms, 50)), 1e-6))
    return max(c_low, c_full)


def _assess_segment_percussion(
    seg: np.ndarray,
    bpm: float,
    sr: int = TARGET_SR,
) -> Tuple[bool, str, np.ndarray]:
    """Evaluates whether an audio window contains steady percussion sequences."""
    beats = extract_local_beat_samples(seg, bpm, sr=sr, allow_extrapolate=False)
    if len(beats) < 5:
        return False, "insufficient_beats", beats
    if _segment_pulse_contrast(seg, sr=sr) < 1.35:
        return False, "weak_rhythm_pulse", beats
    ibi = np.diff(beats).astype(np.float64) / float(sr)
    cv = float(np.std(ibi) / max(float(np.mean(ibi)), 1e-6))
    if cv > 0.16:
        return False, "unstable_beatgrid", beats
    return True, "steady_rhythm", beats


def assess_rhythmic_mix_suitability(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    min_drop_in_sec: float = 5.0,
) -> Tuple[bool, str, np.ndarray, np.ndarray]:
    """
    Checks whether both tracks have sufficient duration and steady beat pulses
    for a tight beat-locked Drop-In transition, returning cached local beat grids.
    """
    in_start = max(0, min(max(0, len(audio_in) - TARGET_SR), int(in_start_sample)))
    if len(out_tail) < int((min_drop_in_sec + 2.0) * TARGET_SR) or (len(audio_in) - in_start) < int(10.0 * TARGET_SR):
        return False, "short_tail_or_head", np.array([], dtype=np.int64), np.array([], dtype=np.int64)

    bpm = max(float(anchor_bpm), 80.0)
    out_scan = out_tail[: min(len(out_tail), 34 * TARGET_SR)]
    in_scan = audio_in[in_start : min(len(audio_in), in_start + 34 * TARGET_SR)]

    out_ok, out_reason, out_beats = _assess_segment_percussion(out_scan, bpm, sr=TARGET_SR)
    in_ok, in_reason, in_beats_rel = _assess_segment_percussion(in_scan, bpm, sr=TARGET_SR)
    in_beats = in_beats_rel + in_start

    if not out_ok:
        return False, f"out_{out_reason}", out_beats, in_beats
    if not in_ok:
        return False, in_reason, out_beats, in_beats

    return True, "steady_rhythm", out_beats, in_beats


def choose_transition_mode(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    transition_index: int,
    last_mode: Optional[str] = None,
    tempo_ratio: float = 1.0,
    min_drop_in_sec: float = 5.0,
    short_mix: bool = False,
    prefer_best_mix: bool = False,
) -> Tuple[str, str, np.ndarray, np.ndarray]:
    """
    Dynamically chooses between 'drop_in', 'crossfade', and specialty modes:
    - Selects 'echo_drop_in' when Track 1 lacks sufficient percussion sequences
      to beatmatch smoothly or tempo gap is too wide.
    - When prefer_best_mix=True, evaluates 'creative_layer', 'stem_echo_out', 'loop_tease',
      and long clean 'crossfade' directly on musical merit without artificial modulo locks.
    Returns (mode, reason, out_beats, in_beats).
    """
    rhythmic_ok, reason, out_beats, in_beats = assess_rhythmic_mix_suitability(
        out_tail, audio_in, in_start_sample, anchor_bpm, min_drop_in_sec=min_drop_in_sec
    )
    if not rhythmic_ok:
        in_start = max(0, min(max(0, len(audio_in) - TARGET_SR), int(in_start_sample)))
        has_room_for_echo_drop = (
            len(out_tail) >= int(4.5 * TARGET_SR)
            and (len(audio_in) - in_start) >= int(10.0 * TARGET_SR)
        )
        if reason.startswith("out_") and has_room_for_echo_drop:
            return "echo_drop_in", "out_low_percussion_echo_drop_it", out_beats, in_beats
        if reason == "short_tail_or_head" and has_room_for_echo_drop:
            bpm = max(float(anchor_bpm), 80.0)
            out_ok, _, checked_out_beats = _assess_segment_percussion(out_tail, bpm, sr=TARGET_SR)
            if not out_ok:
                return "echo_drop_in", "out_low_percussion_echo_drop_it", checked_out_beats, in_beats
        return "crossfade", reason, out_beats, in_beats

    if abs(float(tempo_ratio) - 1.0) > 0.085:
        return "echo_drop_in", "wide_bpm_echo_drop_it", out_beats, in_beats

    max_grid_cv = 0.0
    if len(out_beats) >= 4 and len(in_beats) >= 4:
        d_out = np.diff(out_beats)
        d_in = np.diff(in_beats)
        med_out = float(np.median(d_out))
        med_in = float(np.median(d_in))
        cv_out = float(np.std(d_out) / max(float(np.mean(d_out)), 1.0))
        cv_in = float(np.std(d_in) / max(float(np.mean(d_in)), 1.0))
        max_grid_cv = max(cv_out, cv_in)
        max_dev = 0.04 if (cv_out <= 0.085 and cv_in <= 0.085) else 0.085
        if abs((med_in / max(med_out, 1.0)) - 1.0) > max_dev:
            return "echo_drop_in", "wide_bpm_echo_drop_it", out_beats, in_beats

    # Dynamic alternation & creative mix variants when longer instrumental runways are available:
    out_dur_s = len(out_tail) / float(TARGET_SR)
    out_rhy_s, out_clean_s = 0.0, 0.0
    in_rhy_s, in_clean_s = 0.0, 0.0
    can_creative = out_dur_s >= 12.5 and (
        prefer_best_mix or (transition_index >= 2 and last_mode not in ("loop_tease", "creative_layer", "stem_echo_out"))
    )
    if can_creative:
        out_rhy_s, out_clean_s = _measure_rhythm_vocal_runway_sec(out_tail, max_sec=34.0, sr=TARGET_SR)
        in_rhy_s, in_clean_s = _measure_rhythm_vocal_runway_sec(audio_in[in_start_sample:], max_sec=34.0, sr=TARGET_SR)
        shared_clean = min(out_rhy_s, out_clean_s, in_rhy_s, in_clean_s)
        if (not short_mix) and max_grid_cv <= 0.065 and shared_clean >= 18.0 and out_dur_s >= 19.0 and last_mode != "creative_layer" and (prefer_best_mix or transition_index % 4 == 0):
            return "creative_layer", f"long_vocal_free_layer({shared_clean:.1f}s)", out_beats, in_beats
        stem_ok, voc_ratio, _ = _assess_stem_echo_out_suitability(
            out_tail, audio_in, in_start_sample, anchor_bpm=anchor_bpm, precomputed_out_beats=out_beats, sr=TARGET_SR
        )
        if stem_ok and last_mode != "stem_echo_out" and (prefer_best_mix or transition_index % 3 == 1):
            return "stem_echo_out", f"sung_out_to_rhythmic_intro(v={voc_ratio:.2f})", out_beats, in_beats
        intro_loop_ok, _, _, _ = _detect_percussion_intro_bar(
            audio_in, in_start_sample, anchor_bpm=anchor_bpm, precomputed_in_beats=in_beats, sr=TARGET_SR
        )
        if intro_loop_ok and out_rhy_s >= 11.5 and last_mode != "loop_tease" and (prefer_best_mix or transition_index % 3 == 0):
            return "loop_tease", "percussion_intro_loop_tease", out_beats, in_beats

    if prefer_best_mix and out_rhy_s >= 11.0 and out_clean_s >= 11.0 and in_clean_s >= 10.0 and last_mode != "crossfade":
        return "crossfade", "clean_long_bass_swap", out_beats, in_beats

    # Dynamic alternation across the evening: drop_in -> crossfade -> drop_in -> ...
    if last_mode in ("drop_in", "loop_tease", "stem_echo_out"):
        return "crossfade", "dynamic_alternation", out_beats, in_beats
    if last_mode is None and transition_index > 1 and (transition_index % 2 == 0):
        return "crossfade", "dynamic_alternation", out_beats, in_beats
    return "drop_in", "beatlocked_drop_in", out_beats, in_beats


def _measure_rhythm_vocal_runway_sec(
    seg: np.ndarray,
    max_sec: float = 34.0,
    sr: int = TARGET_SR,
) -> Tuple[float, float]:
    """
    Estimates (rhythm_runway_sec, low_vocal_runway_sec) starting at seg[0]:
    - rhythm_runway_sec: how long steady drum/low-band groove holds without fading dead.
    - low_vocal_runway_sec: how long the segment stays percussive/instrumental (using HPSS
      so crisp claps/snares/hi-hats are NOT mistaken for singing) before sustained vocals enter.
    """
    n = min(len(seg), int(max_sec * sr))
    if n < sr * 2:
        dur_s = len(seg) / float(sr)
        return dur_s, dur_s

    mono = np.mean(seg[:n], axis=1).astype(np.float32) if seg.ndim > 1 else seg[:n].astype(np.float32)
    step_ds = max(1, int(round(sr / 11025.0)))
    m_11k = mono[::step_ds]
    sr_11k = sr / float(step_ds)

    try:
        import librosa

        S = np.abs(librosa.stft(m_11k, n_fft=512, hop_length=256))
        if S.shape[1] >= 16:
            H, P = librosa.decompose.hpss(S, margin=(1.0, 2.0))
            freqs = librosa.fft_frequencies(sr=sr_11k, n_fft=512)
            vm = (freqs >= 300.0) & (freqs <= 3200.0)
            dm = (freqs >= 40.0) & (freqs <= 220.0)
            voc_f = np.sqrt(np.mean(H[vm, :] ** 2, axis=0))
            perc_f = np.sqrt(np.mean(P ** 2, axis=0))
            kick_f = np.sqrt(np.mean(P[dm, :] ** 2, axis=0))
            drum_f = perc_f + 0.8 * kick_f
            tot_f = np.sqrt(np.mean(S ** 2, axis=0)) + 1e-6

            fps = sr_11k / 256.0
            blk_f = max(2, int(round(0.5 * fps)))
            n_blk = len(tot_f) // blk_f
            if n_blk >= 4:
                d_blk = np.mean(drum_f[: n_blk * blk_f].reshape(n_blk, blk_f), axis=1)
                v_blk = np.mean(voc_f[: n_blk * blk_f].reshape(n_blk, blk_f), axis=1)
                t_blk = np.mean(tot_f[: n_blk * blk_f].reshape(n_blk, blk_f), axis=1) + 1e-6

                ref_drum = float(np.median(d_blk[: min(len(d_blk), 24)]))
                drum_floor = max(0.02, ref_drum * 0.32)
                # Bar-level (1.5s) smoothed drum energy prevents 0.5s offbeat break gaps from ending runway
                d_smooth = np.convolve(d_blk, np.ones(3, dtype=np.float32) / 3.0, mode="same") if len(d_blk) >= 3 else d_blk
                rhythm_blks = 0
                gap = 0
                for idx_b in range(len(d_blk)):
                    if float(d_blk[idx_b]) >= drum_floor or float(d_smooth[idx_b]) >= drum_floor:
                        rhythm_blks += 1
                        gap = 0
                    elif idx_b < 2:
                        rhythm_blks += 1
                    elif gap < 2:
                        rhythm_blks += 1
                        gap += 1
                    else:
                        break

                v_ratios = v_blk / t_blk
                vd_ratios = v_blk / (d_blk + 1e-4)
                init_vr = max(0.18, float(np.median(v_ratios[: min(6, len(v_ratios))])))
                init_vd = max(0.25, float(np.median(vd_ratios[: min(6, len(vd_ratios))])))
                init_v = float(np.median(v_blk[: min(6, len(v_blk))])) + 1e-6
                vr_thresh = max(0.45, init_vr * 1.45)
                vd_thresh = max(0.85, init_vd * 1.85)

                clean_blks = 0
                consec_voc = 0
                strong_voc = 0
                for i in range(len(v_ratios)):
                    rel_v = float(v_blk[i]) / init_v
                    is_sung = i >= 4 and float(t_blk[i]) > 0.05 and (
                        (float(vd_ratios[i]) > vd_thresh and rel_v > 1.55)
                        or (float(v_ratios[i]) > vr_thresh and rel_v > 2.10)
                    )
                    if is_sung:
                        consec_voc += 1
                        strong_voc = (strong_voc + 1) if rel_v >= 2.8 else 0
                        if consec_voc >= 3 or strong_voc >= 2:
                            clean_blks = max(2, i - (consec_voc - 1))
                            break
                    else:
                        consec_voc = 0
                        strong_voc = 0
                    clean_blks = i + 1

                return round(rhythm_blks * 0.5, 2), round(clean_blks * 0.5, 2)
    except Exception:
        pass

    mono_ds = mono[::4].astype(np.float32)
    sr_ds = max(1000, sr // 4)
    sos_drum = butter(2, [40.0, 220.0], btype="bandpass", fs=sr_ds, output="sos")
    sos_voc = butter(2, [400.0, 2800.0], btype="bandpass", fs=sr_ds, output="sos")
    d_sig = sosfilt(sos_drum, mono_ds)
    v_sig = sosfilt(sos_voc, mono_ds)

    step = max(1, int(0.5 * sr_ds))
    n_blk = len(mono_ds) // step
    if n_blk < 4:
        dur_s = n / float(sr)
        return dur_s, dur_s

    d_blk = np.sqrt(np.mean(d_sig[: n_blk * step].reshape(n_blk, step) ** 2, axis=1))
    v_blk = np.sqrt(np.mean(v_sig[: n_blk * step].reshape(n_blk, step) ** 2, axis=1))

    ref_drum = float(np.median(d_blk[: min(len(d_blk), 24)]))
    drum_floor = max(0.010, ref_drum * 0.35)

    rhythm_blks = 0
    gap = 0
    for idx_b, val in enumerate(d_blk):
        if float(val) >= drum_floor:
            rhythm_blks += 1
            gap = 0
        elif idx_b < 2:
            rhythm_blks += 1
        elif gap == 0 and rhythm_blks >= 4:
            rhythm_blks += 1
            gap = 1
        else:
            break

    ratios = v_blk / (d_blk + 1e-4)
    init_ratio = max(0.35, float(np.median(ratios[: min(6, len(ratios))])))
    vocal_spike_thresh = max(1.85, init_ratio * 2.25)

    clean_blks = 0
    consec_voc = 0
    for i, r in enumerate(ratios):
        if i >= 4 and float(r) > vocal_spike_thresh and float(v_blk[i]) > 0.035:
            consec_voc += 1
            if consec_voc >= 2:
                clean_blks = max(2, i - 1)
                break
        else:
            consec_voc = 0
        clean_blks = i + 1

    return round(rhythm_blks * 0.5, 2), round(clean_blks * 0.5, 2)


def assess_adaptive_transition_pace(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    tempo_ratio: float = 1.0,
    out_beats: Optional[np.ndarray] = None,
    in_beats: Optional[np.ndarray] = None,
    sr: int = TARGET_SR,
    short_mix: bool = False,
) -> Tuple[str, float, float, str]:
    """
    Decides dynamically whether the DJ transition should be:
    - 'long'   (16-28s / 32-56+ beats): extended 80s-style dual-groove ride when both tracks
               hold steady vocal-free rhythm over a long window.
    - 'medium' (9.5-13.5s / 18-24 beats): balanced groove transition.
    - 'quick'  (4.2-6.2s / 8-12 beats): crisp tight mix when vocals arrive early, tail is short,
               or local rhythm has higher jitter / wide tempo stretch.
    Returns (pace, target_sync_sec, hold_sec, reason).
    """
    in_start = max(0, min(max(0, len(audio_in) - sr), int(in_start_sample)))
    out_dur_s = len(out_tail) / float(sr)
    in_rem_s = (len(audio_in) - in_start) / float(sr)

    if out_dur_s < 6.5 or in_rem_s < 12.0:
        return "quick", min(5.5, max(3.5, out_dur_s * 0.80)), min(2.5, max(1.8, out_dur_s * 0.42)), "short_segment"

    out_rhythm_s, out_clean_s = _measure_rhythm_vocal_runway_sec(out_tail, max_sec=34.0, sr=sr)
    in_rhythm_s, in_clean_s = _measure_rhythm_vocal_runway_sec(audio_in[in_start:], max_sec=34.0, sr=sr)

    out_avail = min(out_dur_s, out_rhythm_s, out_clean_s)
    in_avail = min(max(0.0, in_rem_s - 4.0), in_rhythm_s, in_clean_s)
    shared_runway = min(out_avail, in_avail)

    bpm = max(float(anchor_bpm), 80.0)
    ob = out_beats if out_beats is not None and len(out_beats) >= 2 else extract_local_beat_samples(
        out_tail[: min(len(out_tail), 32 * sr)], bpm, sr=sr, allow_extrapolate=False
    )
    ib_raw = in_beats if in_beats is not None and len(in_beats) >= 2 else extract_local_beat_samples(
        audio_in[in_start : min(len(audio_in), in_start + 32 * sr)], bpm, sr=sr, allow_extrapolate=False
    ) + in_start

    out_cv = 0.0
    in_cv = 0.0
    if len(ob) >= 4:
        ibi = np.diff(ob).astype(np.float64) / sr
        out_cv = float(np.std(ibi) / max(float(np.mean(ibi)), 1e-6))
    else:
        out_cv = 0.25
    if len(ib_raw) >= 4:
        ibi = np.diff(ib_raw).astype(np.float64) / sr
        in_cv = float(np.std(ibi) / max(float(np.mean(ibi)), 1e-6))
    else:
        in_cv = 0.25

    max_cv = max(out_cv, in_cv)
    stretch_diff = abs(float(tempo_ratio) - 1.0)

    if short_mix:
        if shared_runway < 5.8 or out_dur_s < 6.8 or max_cv > 0.145 or stretch_diff > 0.075:
            t_sec = min(5.6, max(4.0, shared_runway * 0.85))
            h_sec = min(2.8, max(2.0, t_sec * 0.50))
            return "short", round(t_sec, 2), round(h_sec, 2), f"short_tight(runway={shared_runway:.1f}s)"
        t_sec = min(8.6, max(5.4, shared_runway * 0.72))
        h_sec = min(4.4, max(2.6, t_sec * 0.50))
        return "short", round(t_sec, 2), round(h_sec, 2), f"short_dynamic(runway={shared_runway:.1f}s,cv={max_cv:.2f})"

    if shared_runway < 7.2 or out_dur_s < 8.0 or max_cv > 0.135 or stretch_diff > 0.07:
        t_sec = min(6.2, max(4.2, shared_runway * 0.85))
        h_sec = min(3.0, max(2.0, t_sec * 0.50))
        return "quick", round(t_sec, 2), round(h_sec, 2), f"quick(runway={shared_runway:.1f}s,cv={max_cv:.2f})"

    if (
        shared_runway >= 16.0
        and out_dur_s >= 18.0
        and max_cv <= 0.045
        and stretch_diff <= 0.050
        and min(len(ob), len(ib_raw)) >= 20
    ):
        t_sec = min(34.0, max(22.0, shared_runway * 0.94))
        h_sec = min(21.0, max(12.0, t_sec * 0.66))
        return "long", round(t_sec, 2), round(h_sec, 2), f"perfect_lock_dual_ride(runway={shared_runway:.1f}s,cv={max_cv:.2f})"

    if (
        shared_runway >= 11.5
        and out_dur_s >= 13.0
        and max_cv <= 0.075
        and stretch_diff <= 0.055
        and min(len(ob), len(ib_raw)) >= 16
    ):
        t_sec = min(24.0, max(15.0, shared_runway * 0.90))
        h_sec = min(14.0, max(7.5, t_sec * 0.58))
        return "long", round(t_sec, 2), round(h_sec, 2), f"long_80s_ride(runway={shared_runway:.1f}s,cv={max_cv:.2f})"

    t_sec = min(13.5, max(9.5, shared_runway * 0.92))
    h_sec = min(6.5, max(4.5, t_sec * 0.52))
    return "medium", round(t_sec, 2), round(h_sec, 2), f"medium(runway={shared_runway:.1f}s,cv={max_cv:.2f})"


def _stretch_sync_segment(seg: np.ndarray, target_len: int) -> np.ndarray:
    """Micro-stretches a stereo segment cleanly to exact target_len samples preserving kick transients."""
    if target_len <= 0:
        return np.zeros((0, seg.shape[1] if seg.ndim > 1 else 2), dtype=np.float32)
    if len(seg) == target_len:
        return seg.astype(np.float32)
    if len(seg) <= 1:
        return np.repeat(seg[:1].astype(np.float32), target_len, axis=0)

    try:
        import soxr

        out = soxr.resample(seg.astype(np.float32), float(len(seg)), float(target_len), quality="HQ")
        if len(out) > target_len:
            return out[:target_len].astype(np.float32)
        if len(out) < target_len:
            pad = np.repeat(out[-1:], target_len - len(out), axis=0)
            return np.concatenate([out, pad], axis=0).astype(np.float32)
        return out.astype(np.float32)
    except Exception:
        x_old = np.linspace(0.0, 1.0, len(seg), dtype=np.float64)
        x_new = np.linspace(0.0, 1.0, target_len, dtype=np.float64)
        chans = [np.interp(x_new, x_old, seg[:, c]) for c in range(seg.shape[1])]
        return np.stack(chans, axis=1).astype(np.float32)


def render_drop_in_transition(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    min_sync_sec: float = 5.0,
    precomputed_out_beats: Optional[np.ndarray] = None,
    precomputed_in_beats: Optional[np.ndarray] = None,
    target_sync_sec: Optional[float] = None,
) -> Tuple[np.ndarray, int]:
    """
    Pro DJ Drop-In transition with local beatgrid phase locking & gradual fade-out:
    - Adapts phrase length cleanly from quick (~4.5-6s / 8-12 beats) and medium (~8-11s)
      up to extended 80s long rides (~12-21s / 24-40 beats) when target_sync_sec requests it.
    - Incoming track drops in cleanly on Beat 0 at 80% volume (15ms micro-attack + 200Hz HPF)
      and increases gradually up to 100% volume.
    - Outgoing track stays at 100% volume for at least min_sync_sec (e.g. 3s quick, 5s medium,
      6-10s long ride), then lowers gradually down to silence.
    Returns (transition_audio, resume_sample_in_audio_in).
    """
    in_start = max(0, min(max(0, len(audio_in) - TARGET_SR), int(in_start_sample)))
    if len(out_tail) < TARGET_SR or (len(audio_in) - in_start) < int(min_sync_sec * TARGET_SR):
        return out_tail.astype(np.float32), in_start

    bpm = max(float(anchor_bpm), 80.0)
    beat_sec = 60.0 / bpm
    goal_sec = float(target_sync_sec) if target_sync_sec is not None else max(8.2, min_sync_sec + 3.2)
    sync_beats = 64
    for cand_beats in (8, 12, 16, 20, 24, 28, 32, 36, 40, 44, 48, 56, 64):
        if cand_beats * beat_sec >= goal_sec:
            sync_beats = cand_beats
            break
    nominal_sync = int(round(max(min_sync_sec + 1.5, sync_beats * beat_sec) * TARGET_SR))
    min_sync_samples = int(math.ceil(min_sync_sec * TARGET_SR))

    scan_len = max(15, int(math.ceil(goal_sec)) + 4) * TARGET_SR
    out_scan_len = min(len(out_tail), scan_len)
    if precomputed_out_beats is not None and len(precomputed_out_beats) >= 2:
        out_beats = precomputed_out_beats
    else:
        out_beats = extract_local_beat_samples(out_tail[:out_scan_len], bpm, sr=TARGET_SR)

    in_scan_end = min(len(audio_in), in_start + scan_len)
    if precomputed_in_beats is not None and len(precomputed_in_beats) >= 2:
        in_beats = precomputed_in_beats
    else:
        in_beats_rel = extract_local_beat_samples(audio_in[in_start:in_scan_end], bpm, sr=TARGET_SR)
        in_beats = in_beats_rel + in_start

    # Align 4/4 downbeat phase between Track 1 and Track 2 so kicks & snares never land off-beat
    db_out_i, _, _ = align_downbeat_pair(
        out_tail,
        out_beats,
        audio_in,
        in_beats,
        in_start,
        min_remaining_out_samples=min_sync_samples,
        sr=TARGET_SR,
        pinned_in=True,
    )
    eff_out_beats = out_beats[db_out_i:] if 0 < db_out_i < len(out_beats) else out_beats

    # Choose out_beat_0 near start of eff_out_beats that leaves enough room for 3s hold + gradual fadeout
    out_beat_0 = 0
    sync_samples = min(len(out_tail), nominal_sync)
    for i, b in enumerate(eff_out_beats):
        b_int = int(b)
        if i + sync_beats < len(eff_out_beats):
            cand_len = int(eff_out_beats[i + sync_beats]) - b_int
            if cand_len >= min_sync_samples and (b_int + cand_len) <= len(out_tail):
                out_beat_0 = b_int
                sync_samples = cand_len
                break
        if (len(out_tail) - b_int) >= nominal_sync:
            out_beat_0 = b_int
            sync_samples = nominal_sync
            break

    if sync_samples < min_sync_samples and len(out_tail) >= min_sync_samples:
        out_beat_0 = 0
        sync_samples = min(len(out_tail), nominal_sync)

    # Lock incoming beat 0 -> beat K onto [out_beat_0 .. out_beat_0 + sync_samples]
    in_beat_0 = int(in_beats[0]) if len(in_beats) > 0 else in_start
    if in_beat_0 >= len(audio_in) - max(sync_samples, TARGET_SR * 4):
        in_beat_0 = in_start

    src_sync_len = _compute_sync_source_len(eff_out_beats, in_beats, in_beat_0, sync_beats, sync_samples, len(audio_in))

    # Ensure source slice stays valid inside audio_in
    max_avail_in = max(1, len(audio_in) - in_beat_0 - TARGET_SR)
    if src_sync_len > max_avail_in:
        src_sync_len = min(sync_samples, len(audio_in) - in_beat_0)
        sync_samples = min(sync_samples, src_sync_len)

    if sync_samples <= 0 or src_sync_len <= 0:
        return out_tail.astype(np.float32), in_beat_0

    prefix = out_tail[:out_beat_0].astype(np.float32) if out_beat_0 > 0 else np.zeros((0, 2), dtype=np.float32)
    out_sync = out_tail[out_beat_0 : out_beat_0 + sync_samples].astype(np.float32)
    in_sync, resume_sample = _stretch_sync_by_beats(
        out_sync,
        audio_in,
        in_beat_0=in_beat_0,
        out_beat_0=out_beat_0,
        out_beats=eff_out_beats,
        in_beats=in_beats,
        sync_beats=sync_beats,
        sync_samples=sync_samples,
        src_sync_len=src_sync_len,
        sr=TARGET_SR,
    )

    in_hp = apply_highpass_transition(in_sync, cutoff_hz=200.0)
    out_hp = apply_highpass_transition(out_sync, cutoff_hz=220.0)

    # Outgoing holds full punch for >= min_sync_sec, then descends gradually to 0
    if sync_samples > min_sync_samples + int(0.8 * TARGET_SR):
        hold_samples = min_sync_samples
    else:
        hold_samples = int(0.55 * sync_samples)
    hold_frac = min(0.78, hold_samples / float(sync_samples))

    t = np.linspace(0.0, 1.0, sync_samples, dtype=np.float32)[:, None]

    # Incoming track: enters in Drop-In at 80% volume (0.80) on Beat 0 and ramps smoothly up to 100% (1.00)
    # On extended dual rides (>=14s), reach 100% by 35% so BOTH tracks stay fully mixed together across the hold plateau.
    attack_len = max(1, int(0.015 * TARGET_SR))
    in_attack = np.ones((sync_samples, 1), dtype=np.float32)
    n_att = min(attack_len, sync_samples)
    in_attack[:n_att, 0] = np.linspace(0.0, 1.0, n_att, dtype=np.float32)

    in_ramp_end = 0.35 if sync_samples >= int(14.0 * TARGET_SR) else 0.85
    in_vol_u = np.clip(t / in_ramp_end, 0.0, 1.0)
    in_gain = (0.80 + 0.20 * 0.5 * (1.0 - np.cos(math.pi * in_vol_u))) * in_attack

    open_start = max(0.20, hold_frac - 0.06)
    open_span = max(0.15, min(0.28, 0.90 - open_start))
    in_open = np.clip((t - open_start) / open_span, 0.0, 1.0)
    in_blended = ((1.0 - in_open) * in_hp + in_open * in_sync) * in_gain

    # Outgoing track: stays at 1.0 for hold_frac (>= 3.0s), then gradually lowers volume via raised-cosine curve + gentle HPF
    fade_u = np.clip((t - hold_frac) / max(1e-4, 1.0 - hold_frac), 0.0, 1.0)
    out_gain = 0.5 * (1.0 + np.cos(math.pi * fade_u))
    out_hpf_mix = np.clip(fade_u / 0.45, 0.0, 1.0)
    out_blended = ((1.0 - out_hpf_mix) * out_sync + out_hpf_mix * out_hp) * out_gain

    mixed_sync = out_blended + in_blended
    peak = float(np.max(np.abs(mixed_sync)))
    if peak > 0.95:
        mixed_sync = np.tanh(mixed_sync / 0.95) * 0.95

    transition = np.concatenate([prefix, mixed_sync.astype(np.float32)], axis=0) if len(prefix) > 0 else mixed_sync.astype(np.float32)
    return transition, resume_sample


SUPPORTED_DJ_EFFECTS = ("none", "jet_flanger", "echo_out", "filter_sweep", "vinyl_brake")
SUPPORTED_TRANSITION_MODES = (
    "auto",
    "drop_in",
    "crossfade",
    "stem_echo_out",
    "loop_tease",
    "creative_layer",
    "echo_drop_in",
)


def apply_jet_flanger(
    audio: np.ndarray,
    bpm: float = 120.0,
    sr: int = TARGET_SR,
    feedback: float = 0.65,
    depth_ms: float = 3.8,
    wet: float = 0.62,
) -> np.ndarray:
    """
    80s DJ Jet/Flanger DSP effect:
    LFO-modulated short delay (0.5ms .. 4.3ms) with ~65% feedback resonance,
    ideal on instrumental builds or just before a Drop-In.
    """
    n = len(audio)
    if n < sr // 4:
        return audio.astype(np.float32)

    arr = audio.astype(np.float32)
    idx = np.arange(n, dtype=np.float64)
    lfo_hz = max(0.22, min(0.85, float(bpm) / 480.0))
    t_sec = idx / float(sr)
    min_d = 0.0005 * sr
    max_d = (0.0005 + max(0.001, depth_ms * 0.001)) * sr
    delay = min_d + 0.5 * (max_d - min_d) * (1.0 - np.cos(2.0 * math.pi * lfo_hz * t_sec))

    fb = max(0.0, min(0.78, float(feedback)))
    chans_out = []
    for c in range(arr.shape[1]):
        x = arr[:, c].astype(np.float64)
        comb = np.zeros(n, dtype=np.float64)
        # Vectorized Neumann feedback series: fb + fb^2 D + ... (8 passes -> <-30dB error)
        cur = x
        weight = fb
        for _ in range(8):
            pos = np.clip(idx - delay, 0.0, float(n - 1))
            cur = np.interp(pos, idx, cur)
            comb += weight * cur
            weight *= fb
        y = x * (1.0 - 0.35 * wet) + wet * comb
        chans_out.append(y)

    out = np.stack(chans_out, axis=1).astype(np.float32)
    return _apply_soft_peak_ceiling(out, knee_start=0.76, ceiling=0.95)


def apply_echo_out(
    audio: np.ndarray,
    bpm: float = 120.0,
    tail_pad_samples: int = 0,
    beats_window: float = 3.0,
    subdiv: float = 0.5,
    feedback: float = 0.52,
    sr: int = TARGET_SR,
) -> Tuple[np.ndarray, float]:
    """
    BPM-synchronized Echo-Out DSP effect:
    - Computes exact tempo delay: delay_ms = (60000 / bpm) * subdiv
      (subdiv=1.0 -> quarter note, subdiv=0.5 -> eighth note 'croche' = 30000 / bpm).
    - Captures the last 2..4 beats before cutoff and lets decaying warm low-passed
      echoes ring across tail_pad_samples.
    Returns (processed_audio_of_len_N_plus_pad, delay_ms).
    """
    eff_bpm = max(60.0, min(200.0, float(bpm)))
    delay_ms = (60000.0 / eff_bpm) * float(subdiv)
    delay_samp = max(1, int(round((delay_ms / 1000.0) * sr)))
    n = len(audio)
    if n < sr // 2:
        padded = np.vstack([audio.astype(np.float32), np.zeros((max(0, tail_pad_samples), audio.shape[1]), dtype=np.float32)])
        return padded, delay_ms

    beat_sec = 60.0 / eff_bpm
    win_samp = min(n, max(delay_samp, int(round(max(2.0, min(4.0, beats_window)) * beat_sec * sr))))
    pad = max(0, int(tail_pad_samples))
    out = np.zeros((n + pad, audio.shape[1]), dtype=np.float32)
    out[:n] = audio.astype(np.float32)

    # Smoothly fade dry audio over last 0.45 * win_samp down to cutoff at n
    dry_fade = min(win_samp, max(int(0.15 * sr), int(win_samp * 0.45)))
    out[n - dry_fade : n] *= np.linspace(1.0, 0.0, dry_fade, dtype=np.float32)[:, None]

    src_echo = audio[n - win_samp : n].astype(np.float32).copy()
    att = min(int(0.020 * sr), len(src_echo) // 4)
    if att > 0:
        src_echo[:att] *= np.linspace(0.0, 1.0, att, dtype=np.float32)[:, None]
        src_echo[-att:] *= np.linspace(1.0, 0.0, att, dtype=np.float32)[:, None]

    # Classic analog 80s BBD low-pass warmth (~3.2 kHz) per tap
    sos_lp = butter(2, 3200.0, btype="lowpass", fs=sr, output="sos")
    tap = src_echo
    fb = max(0.25, min(0.75, float(feedback)))
    gain = fb
    start_anchor = n - win_samp
    for k in range(1, 6):
        tap = sosfilt(sos_lp, tap, axis=0).astype(np.float32)
        pos = start_anchor + k * delay_samp
        if pos >= len(out):
            break
        copy_len = min(len(tap), len(out) - pos)
        if copy_len > 0:
            out[pos : pos + copy_len] += tap[:copy_len] * np.float32(gain)
        gain *= fb

    out = _apply_soft_peak_ceiling(out, knee_start=0.78, ceiling=0.95)
    return out, delay_ms


def apply_filter_sweep(
    audio: np.ndarray,
    direction: str = "highpass",
    start_hz: float = 70.0,
    end_hz: float = 2200.0,
    sr: int = TARGET_SR,
) -> np.ndarray:
    """
    Progressive frequency filter sweep (highpass or lowpass) using overlapping
    crossfaded Butterworth SOS stages so cutoff sweeps smoothly with zero clicks.
    """
    n = len(audio)
    if n < sr // 4:
        return audio.astype(np.float32)

    btype = "lowpass" if str(direction).lower() == "lowpass" else "highpass"
    n_bands = 14
    s_hz = max(30.0, min(sr * 0.42, float(start_hz)))
    e_hz = max(30.0, min(sr * 0.42, float(end_hz)))
    cutoffs = np.geomspace(s_hz, e_hz, n_bands)

    arr = audio.astype(np.float32)
    step = n / float(n_bands)
    half_win = max(int(step), int(0.06 * sr))
    out = np.zeros_like(arr, dtype=np.float32)
    weight_sum = np.zeros((n, 1), dtype=np.float32)

    for b_idx, fc in enumerate(cutoffs):
        sos = butter(2, float(fc), btype=btype, fs=sr, output="sos")
        # Run filter slightly ahead of window so transient settles cleanly
        center = int((b_idx + 0.5) * step)
        lo = max(0, center - half_win)
        hi = min(n, center + half_win)
        pre = max(0, lo - int(0.05 * sr))
        filt_full = sosfilt(sos, arr[pre:hi], axis=0).astype(np.float32)
        seg = filt_full[lo - pre :]

        w_len = hi - lo
        if b_idx == 0:
            w = np.linspace(1.0, 0.0, w_len, dtype=np.float32)[:, None] if n_bands > 1 else np.ones((w_len, 1), dtype=np.float32)
            # Keep full weight across left half of first window
            mid = w_len // 2
            w[:mid] = 1.0
            if w_len - mid > 1:
                u = np.linspace(0.0, 1.0, w_len - mid, dtype=np.float32)[:, None]
                w[mid:] = 0.5 * (1.0 + np.cos(math.pi * u))
        elif b_idx == n_bands - 1:
            w = np.ones((w_len, 1), dtype=np.float32)
            mid = w_len // 2
            if mid > 1:
                u = np.linspace(0.0, 1.0, mid, dtype=np.float32)[:, None]
                w[:mid] = 0.5 * (1.0 - np.cos(math.pi * u))
        else:
            u = np.linspace(0.0, 1.0, w_len, dtype=np.float32)[:, None]
            w = 0.5 * (1.0 - np.cos(2.0 * math.pi * u))

        out[lo:hi] += seg * w
        weight_sum[lo:hi] += w

    out = out / np.maximum(weight_sum, 1e-5)
    return _apply_soft_peak_ceiling(out, knee_start=0.78, ceiling=0.95)


def apply_vinyl_brake(
    audio: np.ndarray,
    brake_sec: float = 0.65,
    sr: int = TARGET_SR,
) -> np.ndarray:
    """
    Turntable vinyl-brake DSP effect:
    Rapidly slows down pitch & tempo on the final ~0.5-0.8s right before cutoff
    to create an authentic Technics SL-1200 power-off stop before a hard Drop-In.
    """
    n = len(audio)
    brake_len = min(n, max(int(0.25 * sr), int(round(max(0.45, min(0.95, float(brake_sec))) * sr))))
    if brake_len < int(0.2 * sr):
        return audio.astype(np.float32)

    out = audio.astype(np.float32).copy()
    start = n - brake_len
    tail = out[start:].astype(np.float64)

    u = np.linspace(0.0, 1.0, brake_len, dtype=np.float64)
    # Slowdown curve: rate starts near 1.0 and drops smoothly to ~0.07 at stop
    rate = np.maximum(0.07, 1.0 - 0.93 * (u ** 1.35))
    src_pos = np.cumsum(rate)
    src_pos = np.clip(src_pos - src_pos[0], 0.0, float(brake_len - 1))

    base_idx = np.arange(brake_len, dtype=np.float64)
    braked = np.stack([np.interp(src_pos, base_idx, tail[:, c]) for c in range(out.shape[1])], axis=1).astype(np.float32)

    fade_n = min(int(0.055 * sr), brake_len // 4)
    if fade_n > 0:
        braked[-fade_n:] *= np.linspace(1.0, 0.0, fade_n, dtype=np.float32)[:, None]

    out[start:] = braked
    return out


def choose_dynamic_effect(
    transition_mode: str,
    transition_index: int,
    energy_jump: float = 0.0,
    allow_auto_vinyl_brake: bool = True,
) -> str:
    """Selects a musical 80s DJ DSP effect dynamically when effect='auto'."""
    if transition_mode == "drop_in":
        if not allow_auto_vinyl_brake:
            cycle_smooth = ("jet_flanger", "filter_sweep", "echo_out")
            return cycle_smooth[(max(1, transition_index) - 1) % len(cycle_smooth)]
        cycle = ("jet_flanger", "filter_sweep", "vinyl_brake", "jet_flanger")
        if energy_jump >= 0.18 and transition_index > 1:
            return "vinyl_brake"
        return cycle[(max(1, transition_index) - 1) % len(cycle)]
    cycle_xf = ("filter_sweep", "echo_out", "none", "filter_sweep")
    return cycle_xf[(max(1, transition_index) - 1) % len(cycle_xf)]


def extract_transition_telemetry(
    work_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    transition_index: int,
    last_mode: Optional[str] = None,
    tempo_ratio: float = 1.0,
    too_wide_for_beatmatch: bool = False,
    short_mix: bool = False,
    prefer_best_mix: bool = False,
    curr_camelot: str = "",
    next_camelot: str = "",
    curr_energy: float = 0.5,
    next_energy: float = 0.5,
    refine_info: Optional[dict] = None,
    sr: int = TARGET_SR,
) -> Tuple[dict, np.ndarray, np.ndarray]:
    """
    Computes rich OpenAudio spectral, rhythmic, and vocal telemetry for the Pixel DJ Director
    bridge, reusing local beatgrids and HPSS runways without redundant DSP passes.
    Returns (telemetry_dict, out_beats, in_beats).
    """
    in_start = max(0, min(max(0, len(audio_in) - sr), int(in_start_sample)))
    out_tail_sec = len(work_tail) / float(sr)

    rhythmic_ok, rhythmic_reason, out_beats, in_beats = assess_rhythmic_mix_suitability(
        work_tail, audio_in, in_start, anchor_bpm=anchor_bpm, min_drop_in_sec=5.0
    )

    h_mode, h_reason, ob_mode, ib_mode = choose_transition_mode(
        work_tail,
        audio_in,
        in_start,
        anchor_bpm=anchor_bpm,
        transition_index=transition_index,
        last_mode=last_mode,
        tempo_ratio=tempo_ratio,
        min_drop_in_sec=5.0,
        short_mix=short_mix,
        prefer_best_mix=prefer_best_mix,
    )
    if len(ob_mode) > len(out_beats):
        out_beats = ob_mode
    if len(ib_mode) > len(in_beats):
        in_beats = ib_mode

    h_pace, h_sync_sec, h_hold_sec, _ = assess_adaptive_transition_pace(
        work_tail,
        audio_in,
        in_start,
        anchor_bpm=anchor_bpm,
        tempo_ratio=tempo_ratio,
        out_beats=out_beats,
        in_beats=in_beats,
        sr=sr,
        short_mix=short_mix,
    )

    out_rhy_s, out_clean_s = _measure_rhythm_vocal_runway_sec(work_tail, max_sec=34.0, sr=sr)
    in_rhy_s, in_clean_s = _measure_rhythm_vocal_runway_sec(audio_in[in_start:], max_sec=34.0, sr=sr)
    shared_clean = min(out_tail_sec, out_rhy_s, out_clean_s, in_rhy_s, in_clean_s)

    stem_ok = False
    out_vocal_ratio = 0.0
    if out_tail_sec >= 6.0 and len(audio_in) - in_start >= 8 * sr:
        try:
            stem_ok, out_vocal_ratio, _ = _assess_stem_echo_out_suitability(
                work_tail, audio_in, in_start, anchor_bpm=anchor_bpm, precomputed_out_beats=out_beats, sr=sr
            )
        except Exception:
            stem_ok = False

    intro_loop_ok = False
    if len(audio_in) - in_start >= 8 * sr:
        try:
            intro_loop_ok, _, _, _ = _detect_percussion_intro_bar(
                audio_in, in_start, anchor_bpm=anchor_bpm, precomputed_in_beats=in_beats, sr=sr
            )
        except Exception:
            intro_loop_ok = False

    out_cv = 0.25
    if len(out_beats) >= 4:
        d_o = np.diff(out_beats).astype(np.float64) / float(sr)
        out_cv = float(np.std(d_o) / max(float(np.mean(d_o)), 1e-6))
    in_cv = 0.25
    if len(in_beats) >= 4:
        d_i = np.diff(in_beats).astype(np.float64) / float(sr)
        in_cv = float(np.std(d_i) / max(float(np.mean(d_i)), 1e-6))

    energy_delta = float(next_energy) - float(curr_energy)
    h_eff = choose_dynamic_effect(
        h_mode,
        transition_index,
        energy_jump=energy_delta,
        allow_auto_vinyl_brake=(not prefer_best_mix),
    )

    ref = refine_info or {}
    kick_lock = float(ref.get("kick_lock", 0.72 if rhythmic_ok else 0.35))
    vocal_clash = float(ref.get("vocal_clash", max(0.0, out_vocal_ratio * 0.65) if in_clean_s < 8.0 else 0.08))
    cue_score = float(ref.get("score", 0.0))
    cam_score = int(camelot_distance(curr_camelot, next_camelot))
    max_beat_cv = max(float(out_cv), float(in_cv))
    perfect_lock = bool(
        rhythmic_ok
        and (not too_wide_for_beatmatch)
        and max_beat_cv <= 0.045
        and kick_lock >= 0.38
        and vocal_clash <= 0.16
        and shared_clean >= 16.0
        and abs(float(tempo_ratio) - 1.0) <= 0.050
        and (cam_score >= 12 or (not curr_camelot or not next_camelot))
    )

    telemetry = {
        "out_tail_sec": round(float(out_tail_sec), 2),
        "tempo_ratio": round(float(tempo_ratio), 4),
        "too_wide_for_beatmatch": bool(too_wide_for_beatmatch),
        "rhythmic_ok": bool(rhythmic_ok),
        "rhythmic_reason": str(rhythmic_reason),
        "perfect_lock": perfect_lock,
        "out_rhythm_runway_sec": round(float(out_rhy_s), 2),
        "out_clean_runway_sec": round(float(out_clean_s), 2),
        "in_rhythm_runway_sec": round(float(in_rhy_s), 2),
        "in_clean_runway_sec": round(float(in_clean_s), 2),
        "shared_clean_runway_sec": round(float(shared_clean), 2),
        "stem_echo_ok": bool(stem_ok),
        "out_vocal_ratio": round(float(out_vocal_ratio), 3),
        "intro_loop_ok": bool(intro_loop_ok),
        "out_beat_cv": round(float(out_cv), 4),
        "in_beat_cv": round(float(in_cv), 4),
        "kick_lock": round(float(kick_lock), 3),
        "vocal_clash": round(float(vocal_clash), 3),
        "cue_pair_score": round(float(cue_score), 3),
        "camelot_score": cam_score,
        "energy_delta": round(float(energy_delta), 3),
        "heuristic_mode": str(h_mode),
        "heuristic_reason": str(h_reason),
        "heuristic_pace": str(h_pace),
        "heuristic_sync_sec": round(float(h_sync_sec), 2),
        "heuristic_hold_sec": round(float(h_hold_sec), 2),
        "heuristic_effect": str(h_eff),
    }
    return telemetry, out_beats, in_beats


def consult_pixel_director(
    director_url: str,
    payload: dict,
    timeout_sec: float = 3.2,
) -> Optional[dict]:
    """
    Sends OpenAudio's musical telemetry to Pixel's DJ Director HTTP bridge (/api/dj/director/decide)
    and returns Pixel's artistic DJ decision, or None on timeout/offline so OpenAudio falls back
    seamlessly with zero audio interruption.
    """
    url = (director_url or "").strip()
    if not url:
        return None
    import urllib.request

    body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    req = urllib.request.Request(
        url,
        data=body,
        headers={"Content-Type": "application/json; charset=utf-8"},
        method="POST",
    )
    token = os.environ.get("PIXEL_API_TOKEN", "").strip()
    if token:
        req.add_header("Authorization", f"Bearer {token}")
    try:
        with urllib.request.urlopen(req, timeout=timeout_sec) as resp:
            if resp.status != 200:
                return None
            raw = resp.read().decode("utf-8", errors="replace")
            dec = json.loads(raw)
            return dec if isinstance(dec, dict) else None
    except Exception:
        return None


def find_best_jingle_spot_in_body(
    body_seg: np.ndarray,
    jingle_len: int,
    min_offset_sec: float = 4.0,
    sr: int = TARGET_SR,
    max_offset_sec: float = 14.0,
) -> int:
    """
    Finds the lowest vocal-presence instrumental window in body_seg
    (between min_offset_sec and max_offset_sec) for clean radio singel / Apertura placement.
    """
    max_start = len(body_seg) - jingle_len - int(2.0 * sr)
    min_start = min(max_start, int(min_offset_sec * sr))
    if max_start <= min_start:
        return max(TARGET_SR, min(max_start, int(min_offset_sec * sr)))

    search_hi = min(max_start, int(max(min_offset_sec, max_offset_sec) * sr))
    step = int(0.5 * sr)
    mono = np.mean(body_seg[: search_hi + min(jingle_len, 8 * sr)], axis=1).astype(np.float32)
    sos_voc = butter(2, [350.0, 3000.0], btype="bandpass", fs=sr, output="sos")
    sos_low = butter(2, 220.0, btype="lowpass", fs=sr, output="sos")
    voc_env = np.abs(sosfilt(sos_voc, mono))
    low_env = np.abs(sosfilt(sos_low, mono))

    eval_len = min(jingle_len, int(6.0 * sr))
    best_start = min_start
    best_score = 1e9
    for pos in range(min_start, search_hi + 1, step):
        v = float(np.mean(voc_env[pos : pos + eval_len]))
        l = float(np.mean(low_env[pos : pos + eval_len])) + 1e-6
        score = v / l + (pos / float(sr)) * 0.015
        if score < best_score:
            best_score = score
            best_start = pos
    return best_start


def find_best_echo_cue_in_tail(
    out_tail: np.ndarray,
    min_lead_sec: float = 1.5,
    max_search_sec: float = 8.0,
    sr: int = TARGET_SR,
) -> int:
    """
    Finds the best musical phrase crest in a low-percussion Track 1 outro window
    to trigger a BPM-synced Echo-Out right before a natural breathing dip.
    Returns sample index inside out_tail.
    """
    n = len(out_tail)
    if n <= int(1.6 * sr):
        return max(1, int(round(0.75 * n)))

    search_end = min(n, int(round(max_search_sec * sr)))
    hop = max(1, int(round(0.05 * sr)))
    n_hops = search_end // hop
    if n_hops < 8:
        return min(n, max(int(0.8 * sr), int(round(0.60 * n))))

    mono = (
        np.mean(out_tail[: n_hops * hop], axis=1)
        if out_tail.ndim > 1
        else out_tail[: n_hops * hop]
    ).astype(np.float32)
    frames = mono.reshape(n_hops, hop)
    env = np.sqrt(np.mean(frames * frames, axis=1) + 1e-12)
    kernel = np.ones(5, dtype=np.float32) / 5.0
    env_smooth = np.convolve(env, kernel, mode="same")

    lo_k = max(1, min(n_hops - 3, int(round(min_lead_sec / 0.05))))
    hi_k = max(lo_k, min(n_hops - 2, n_hops - int(round(0.45 / 0.05))))

    best_k = lo_k
    best_score = -1.0
    for k in range(lo_k, hi_k + 1):
        crest = float(env_smooth[k])
        f_lo = min(n_hops - 1, k + 2)
        f_hi = min(n_hops, k + 14)
        following = float(np.mean(env_smooth[f_lo:f_hi])) if f_hi > f_lo else crest
        dip_ratio = 1.0 - min(1.0, following / max(crest, 1e-6))
        t_sec = k * 0.05
        timing_bonus = 1.0 - 0.03 * abs(t_sec - 4.0)
        score = crest * (1.0 + 0.35 * dip_ratio) * max(0.80, timing_bonus)
        if score > best_score:
            best_score = score
            best_k = k

    cue_sample = int(best_k * hop)
    return max(min(n, int(0.8 * sr)), min(n, cue_sample))


def detect_stem_separator_backend() -> Optional[str]:
    """
    Detects whether an AI source-separation CLI/package ('demucs' or 'open-unmix')
    is available in the current environment; returns None when absent so callers
    use the zero-latency FFmpeg center-band fallback immediately.
    """
    if shutil.which("demucs") or importlib.util.find_spec("demucs") is not None:
        return "demucs"
    if (
        shutil.which("umx")
        or shutil.which("open-unmix")
        or importlib.util.find_spec("openunmix") is not None
    ):
        return "umx"
    return None


def _fit_stereo_length(audio: np.ndarray, target_len: int) -> np.ndarray:
    arr = np.asarray(audio, dtype=np.float32)
    if arr.ndim == 1:
        arr = np.stack([arr, arr], axis=1)
    elif arr.shape[1] == 1:
        arr = np.repeat(arr, 2, axis=1)
    elif arr.shape[1] > 2:
        arr = arr[:, :2]
    if len(arr) >= target_len:
        return arr[:target_len].astype(np.float32)
    pad = np.zeros((target_len - len(arr), 2), dtype=np.float32)
    return np.vstack([arr, pad]).astype(np.float32)


def separate_stems_with_cli(
    audio_clip: np.ndarray,
    sr: int = TARGET_SR,
    timeout_sec: float = 45.0,
) -> Optional[Tuple[np.ndarray, np.ndarray]]:
    """
    Runs asynchronous lookahead stem separation via 'demucs' or 'umx' when installed.
    Returns (vocals_stereo, instrumental_stereo) aligned 1:1 to audio_clip, or None.
    """
    backend = detect_stem_separator_backend()
    if backend is None or len(audio_clip) < sr:
        return None

    clip = _fit_stereo_length(audio_clip, len(audio_clip))
    try:
        with tempfile.TemporaryDirectory(prefix="openaudio_stem_") as tmpdir:
            in_wav = os.path.join(tmpdir, "tail.wav")
            out_dir = os.path.join(tmpdir, "stems")
            os.makedirs(out_dir, exist_ok=True)
            sf.write(in_wav, clip, sr, subtype="PCM_16")

            if backend == "demucs":
                cmd = (
                    [shutil.which("demucs")]
                    if shutil.which("demucs")
                    else [sys.executable, "-m", "demucs"]
                )
                cmd.extend(["--two-stems=vocals", "-o", out_dir, in_wav])
                subprocess.run(cmd, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=timeout_sec)
                voc_path = None
                inst_path = None
                for root, _, files in os.walk(out_dir):
                    for fn in files:
                        low = fn.lower()
                        if low == "vocals.wav":
                            voc_path = os.path.join(root, fn)
                        elif low in ("no_vocals.wav", "instrumental.wav", "accompaniment.wav"):
                            inst_path = os.path.join(root, fn)
                if voc_path and inst_path:
                    v_data, _ = sf.read(voc_path, dtype="float32", always_2d=True)
                    i_data, _ = sf.read(inst_path, dtype="float32", always_2d=True)
                    return _fit_stereo_length(v_data, len(clip)), _fit_stereo_length(i_data, len(clip))
            else:
                umx_bin = shutil.which("umx") or shutil.which("open-unmix")
                cmd = [umx_bin] if umx_bin else [sys.executable, "-m", "openunmix.predict"]
                cmd.extend([in_wav, "--outdir", out_dir])
                subprocess.run(cmd, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=timeout_sec)
                voc_data = None
                inst_sum = np.zeros((len(clip), 2), dtype=np.float32)
                inst_found = False
                for root, _, files in os.walk(out_dir):
                    for fn in files:
                        if not fn.lower().endswith(".wav"):
                            continue
                        low = fn.lower()
                        fp = os.path.join(root, fn)
                        stem_arr, _ = sf.read(fp, dtype="float32", always_2d=True)
                        stem_fit = _fit_stereo_length(stem_arr, len(clip))
                        if "vocal" in low:
                            voc_data = stem_fit
                        elif any(k in low for k in ("drum", "bass", "other", "inst", "accomp", "no_vocal")):
                            inst_sum += stem_fit
                            inst_found = True
                if voc_data is not None and inst_found:
                    return voc_data, inst_sum.astype(np.float32)
    except Exception:
        return None
    return None


class StemSeparationLookahead:
    """
    Runs non-blocking lookahead stem separation (T - 15s tail slice) in a background
    thread when demucs/open-unmix is available, falling back instantly when absent.
    """

    def __init__(self, max_workers: int = 1):
        self.backend: Optional[str] = detect_stem_separator_backend()
        self._lock = threading.Lock()
        self._futures: Dict[str, concurrent.futures.Future] = {}
        self._executor: Optional[concurrent.futures.ThreadPoolExecutor] = (
            concurrent.futures.ThreadPoolExecutor(max_workers=max_workers)
            if self.backend is not None
            else None
        )

    def schedule_tail_separation(
        self,
        key: str,
        tail_audio: np.ndarray,
        sr: int = TARGET_SR,
        lookahead_sec: float = 15.0,
    ) -> bool:
        if self._executor is None or len(tail_audio) < sr * 4:
            return False
        slice_n = min(len(tail_audio), int(max(lookahead_sec, 15.0) * sr))
        clip = np.asarray(tail_audio[:slice_n], dtype=np.float32).copy()
        with self._lock:
            fut = self._executor.submit(separate_stems_with_cli, clip, sr)
            self._futures[key] = fut
        return True

    def collect_stems(
        self,
        key: str,
        timeout_sec: float = 0.05,
    ) -> Optional[Tuple[np.ndarray, np.ndarray]]:
        with self._lock:
            fut = self._futures.pop(key, None)
        if fut is None:
            return None
        try:
            return fut.result(timeout=max(0.0, float(timeout_sec)))
        except Exception:
            return None

    def shutdown(self) -> None:
        with self._lock:
            for fut in self._futures.values():
                fut.cancel()
            self._futures.clear()
        if self._executor is not None:
            self._executor.shutdown(wait=False)
            self._executor = None


def _assess_stem_echo_out_suitability(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    precomputed_out_beats: Optional[np.ndarray] = None,
    sr: int = TARGET_SR,
) -> Tuple[bool, float, int]:
    """
    Detects whether Track A ends on sung lead vocals (320-3200 Hz center energy)
    while Track B opens cleanly on a rhythmic beat suitable for a 4s vocal echo overlay.
    Returns (suitable, vocal_ratio, cue_sample).
    """
    if len(out_tail) < int(7.5 * sr) or (len(audio_in) - int(in_start_sample)) < int(9.0 * sr):
        return False, 0.0, max(0, len(out_tail) // 2)

    in_rhy_s, in_clean_s = _measure_rhythm_vocal_runway_sec(audio_in[int(in_start_sample):], max_sec=10.0, sr=sr)
    if in_rhy_s < 3.5 or in_clean_s < 2.8:
        return False, 0.0, max(0, len(out_tail) // 2)

    out_rhy_s, out_clean_s = _measure_rhythm_vocal_runway_sec(out_tail, max_sec=14.0, sr=sr)
    win_n = min(len(out_tail) - int(1.8 * sr), int(10.0 * sr))
    if win_n < int(4.0 * sr):
        return False, 0.0, max(0, len(out_tail) // 2)

    seg = out_tail[:win_n].astype(np.float32)
    mid = 0.5 * (seg[:, 0] + seg[:, 1]) if seg.ndim == 2 else seg
    # Use HPSS harmonic separation on centered Mid signal so snares/claps/drums in 320-3200 Hz
    # never falsely trigger stem_echo_out on clean instrumental outros!
    voc_blk, tot_blk = _audition_vocal_envelope(mid, sr=sr, blk_sec=0.75)
    if len(voc_blk) > 0 and len(tot_blk) > 0:
        voc_ratio = float(np.mean(voc_blk / (tot_blk + 1e-6)))
    else:
        sos = butter(4, [320.0, min(3200.0, sr * 0.45)], btype="bandpass", fs=sr, output="sos")
        voc_band = sosfiltfilt(sos, mid) if len(mid) >= 64 else sosfilt(sos, mid)
        voc_ratio = float(np.sqrt(np.mean(voc_band ** 2))) / (float(np.sqrt(np.mean(mid ** 2))) + 1e-6)

    cue = _find_stem_echo_cue_sample(out_tail, anchor_bpm, pre_vocal_sec=9.0, inst_fade_sec=1.75, precomputed_out_beats=precomputed_out_beats, sr=sr)
    # Only engage stem_echo_out when Track A genuinely carries sustained HPSS harmonic vocals in the center channel
    suitable = voc_ratio >= 0.42
    return suitable, round(voc_ratio, 3), cue


def _find_stem_echo_cue_sample(
    out_tail: np.ndarray,
    anchor_bpm: float,
    pre_vocal_sec: float = 9.0,
    inst_fade_sec: float = 1.75,
    precomputed_out_beats: Optional[np.ndarray] = None,
    sr: int = TARGET_SR,
) -> int:
    """Finds the beat-locked mix cutoff T=0 after ~8-10s of outgoing Track A."""
    n = len(out_tail)
    min_post = int(round((max(1.5, min(2.0, inst_fade_sec)) + 0.10) * sr))
    max_cue = max(int(2.0 * sr), n - min_post)
    min_cue = min(max_cue, int(round(min(8.0, max(2.5, (n - min_post) / float(sr) * 0.65)) * sr)))
    target_cue = min(max_cue, max(min_cue, int(round(max(8.0, min(10.0, pre_vocal_sec)) * sr))))

    cue = target_cue
    if precomputed_out_beats is not None and len(precomputed_out_beats) >= 2:
        beats = np.asarray(precomputed_out_beats, dtype=np.int64)
        valid = beats[(beats >= min_cue) & (beats <= max_cue)]
        if len(valid) > 0:
            cue = int(valid[int(np.argmin(np.abs(valid - target_cue)))])
            return cue

    snapped = snap_beat_sample(out_tail[: min(n, max_cue + sr)], target_cue / float(sr), bpm_hint=max(float(anchor_bpm), 70.0))
    if min_cue <= snapped <= max_cue:
        cue = int(snapped)
    return cue


def _render_stem_echo_scipy(
    vocal_src: np.ndarray,
    bpm: float,
    echo_decay_sec: float = 4.0,
    sr: int = TARGET_SR,
) -> Tuple[np.ndarray, float, str]:
    """Pure SciPy/NumPy safety fallback mirroring FFmpeg bandpass + BPM quarter-note multi-tap."""
    pre_n = len(vocal_src)
    echo_n = max(sr, int(round(echo_decay_sec * sr)))
    mid = 0.5 * (vocal_src[:, 0] + vocal_src[:, 1]) if vocal_src.ndim == 2 else np.asarray(vocal_src, dtype=np.float32)
    sos = butter(4, [320.0, min(3200.0, sr * 0.45)], btype="bandpass", fs=sr, output="sos")
    filtered = sosfilt(sos, mid).astype(np.float32)

    quarter_ms = 60000.0 / max(float(bpm), 70.0)
    full_buf = np.zeros(pre_n + echo_n, dtype=np.float32)
    tap_idx = 1
    while tap_idx <= 10:
        d_ms = tap_idx * quarter_ms
        if d_ms > echo_decay_sec * 1000.0 - 50.0 and tap_idx > 3:
            break
        d_samples = max(1, int(round((d_ms / 1000.0) * sr)))
        gain = max(0.05, 0.72 * (0.68 ** (tap_idx - 1)))
        dst_start = d_samples
        src_len = min(pre_n, len(full_buf) - dst_start)
        if src_len > 0:
            full_buf[dst_start : dst_start + src_len] += filtered[:src_len] * gain
        tap_idx += 1

    tail_mono = full_buf[pre_n : pre_n + echo_n] * 0.88
    return np.stack([tail_mono, tail_mono], axis=1).astype(np.float32), quarter_ms, "scipy_fallback"


def _render_stem_echo_ffmpeg(
    vocal_src: np.ndarray,
    bpm: float,
    echo_decay_sec: float = 4.0,
    sr: int = TARGET_SR,
) -> Tuple[np.ndarray, float, str]:
    """
    Zero-latency native FFmpeg vocal echo chamber:
    pan=mono|c0=0.5*c0+0.5*c1 -> highpass=320,lowpass=3200 -> apad=pad_dur=4 -> BPM quarter-note aecho.
    Returns strictly the 4-second echo tail after cutoff T=0 in stereo float32.
    """
    quarter_ms = 60000.0 / max(float(bpm), 70.0)
    taps_ms: List[float] = []
    tap_idx = 1
    max_ms = max(1500.0, float(echo_decay_sec) * 1000.0 - 60.0)
    while len(taps_ms) < 10:
        d_ms = tap_idx * quarter_ms
        if d_ms > max_ms and len(taps_ms) >= 4:
            break
        taps_ms.append(min(3960.0, d_ms))
        tap_idx += 1
    decays = [max(0.05, 0.72 * (0.68 ** i)) for i in range(len(taps_ms))]
    delays_str = "|".join(f"{d:.1f}" for d in taps_ms)
    decays_str = "|".join(f"{g:.3f}" for g in decays)

    pre_stereo = _fit_stereo_length(vocal_src, len(vocal_src))
    pre_n = len(pre_stereo)
    echo_n = max(sr, int(round(echo_decay_sec * sr)))

    af = (
        "pan=mono|c0=0.5*c0+0.5*c1,"
        "highpass=f=320,lowpass=f=3200,"
        "highpass=f=320,lowpass=f=3200,"
        f"apad=pad_dur={echo_decay_sec:.3f},"
        f"aecho=0.8:0.88:{delays_str}:{decays_str}"
    )
    cmd = [
        "ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
        "-f", "f32le", "-ar", str(sr), "-ac", "2", "-i", "pipe:0",
        "-af", af,
        "-f", "f32le", "-ar", str(sr), "-ac", "1", "pipe:1",
    ]
    try:
        proc = subprocess.run(
            cmd,
            input=np.ascontiguousarray(pre_stereo, dtype="<f4").tobytes(),
            capture_output=True,
            timeout=15.0,
            check=True,
        )
        out_mono = np.frombuffer(proc.stdout, dtype="<f4").astype(np.float32)
        if len(out_mono) > pre_n:
            tail = out_mono[pre_n : pre_n + echo_n]
            if len(tail) < echo_n:
                tail = np.concatenate([tail, np.zeros(echo_n - len(tail), dtype=np.float32)])
            tail_stereo = np.stack([tail, tail], axis=1).astype(np.float32)
            backend_tag = "ffmpeg_native"
        else:
            tail_stereo, _, backend_tag = _render_stem_echo_scipy(pre_stereo, bpm, echo_decay_sec=echo_decay_sec, sr=sr)
    except Exception:
        tail_stereo, _, backend_tag = _render_stem_echo_scipy(pre_stereo, bpm, echo_decay_sec=echo_decay_sec, sr=sr)

    # Progressive 4-second decay envelope finishing cleanly at exact zero
    env = np.linspace(1.0, 0.25, echo_n, dtype=np.float32)
    tail_fade = min(echo_n, int(0.65 * sr))
    if tail_fade > 0:
        env[-tail_fade:] *= np.linspace(1.0, 0.0, tail_fade, dtype=np.float32)
    return (tail_stereo[:echo_n] * env[:, None]).astype(np.float32), quarter_ms, backend_tag


def _isolate_instrumental_fade_bed(
    post_seg: np.ndarray,
    sr: int = TARGET_SR,
    precomputed_inst_post: Optional[np.ndarray] = None,
) -> np.ndarray:
    """
    Produces Track A's post-cutoff instrumental bed (dry vocal suppressed sharply at T=0)
    ready for the fast 1.5-2.0s instrumental fade-out.
    """
    n = len(post_seg)
    if n <= 0:
        return np.zeros((0, 2), dtype=np.float32)
    if precomputed_inst_post is not None and len(precomputed_inst_post) >= n:
        return _fit_stereo_length(precomputed_inst_post[:n], n)

    stereo = _fit_stereo_length(post_seg, n)
    mid = 0.5 * (stereo[:, 0] + stereo[:, 1])
    sos = butter(4, [320.0, min(3200.0, sr * 0.45)], btype="bandpass", fs=sr, output="sos")
    center_vox = (sosfiltfilt(sos, mid) if n >= 64 else sosfilt(sos, mid)).astype(np.float32) * 0.90
    inst = stereo.copy()
    inst[:, 0] -= center_vox
    inst[:, 1] -= center_vox
    return inst.astype(np.float32)


def render_stem_echo_out_transition(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    precomputed_out_beats: Optional[np.ndarray] = None,
    precomputed_in_beats: Optional[np.ndarray] = None,
    stem_pair: Optional[Tuple[np.ndarray, np.ndarray]] = None,
    pre_vocal_sec: float = 9.0,
    inst_fade_sec: float = 1.75,
    echo_decay_sec: float = 4.0,
) -> Tuple[np.ndarray, int, str]:
    """
    DJ Transition 'stem_echo_out':
    1. Isolates Track A's lead vocal over the last ~8-10s before cue T=0
       (via Demucs/Open-Unmix lookahead stems when available, or native zero-latency FFmpeg center isolation).
    2. Sends the vocal stem into a BPM-synced 320-3200 Hz echo chamber (quarter-note delay 60000/BPM ms)
       decaying progressively across 4s after cutoff.
    3. At T=0: hard-cuts A's dry vocal, fast-fades A's instrumental (1.5-2.0s),
       drops Track B in at 100%, and overlays A's 4s vocal echo tail over B's intro.
    Returns (transition_audio, resume_sample, note).
    """
    sr = TARGET_SR
    bpm = max(float(anchor_bpm), 70.0)
    fade_sec = max(1.5, min(2.0, float(inst_fade_sec)))
    echo_sec = max(3.8, float(echo_decay_sec))

    cue_sample = _find_stem_echo_cue_sample(
        out_tail,
        bpm,
        pre_vocal_sec=pre_vocal_sec,
        inst_fade_sec=fade_sec,
        precomputed_out_beats=precomputed_out_beats,
        sr=sr,
    )
    out_pre = _fit_stereo_length(out_tail[:cue_sample], cue_sample)

    # Anti-click 10ms dry vocal cutoff right at cue_sample boundary
    cut_ramp = min(len(out_pre), max(1, int(0.010 * sr)))
    if cut_ramp > 1:
        end_vox = _isolate_instrumental_fade_bed(out_pre[-cut_ramp:], sr=sr)
        alpha = np.linspace(0.0, 1.0, cut_ramp, dtype=np.float32)[:, None]
        out_pre[-cut_ramp:] = out_pre[-cut_ramp:] * (1.0 - alpha) + end_vox * alpha

    # Step 1 & 2: Vocal isolation -> BPM-synced echo chamber (4s tail after T=0)
    has_ai_stems = (
        stem_pair is not None
        and len(stem_pair) == 2
        and len(stem_pair[0]) >= cue_sample
        and len(stem_pair[1]) >= cue_sample
    )
    vocal_input = stem_pair[0][:cue_sample] if has_ai_stems else out_pre
    echo_tail, delay_ms, echo_backend = _render_stem_echo_ffmpeg(
        vocal_input, bpm=bpm, echo_decay_sec=echo_sec, sr=sr
    )
    stem_tag = f"ai+{echo_backend}" if has_ai_stems else echo_backend

    # Step 3a: Instrumental bed of A fades out quickly over 1.5-2.0s from T=0
    fade_n = min(max(0, len(out_tail) - cue_sample), int(round(fade_sec * sr)))
    inst_post_ai = stem_pair[1][cue_sample : cue_sample + fade_n] if (has_ai_stems and len(stem_pair[1]) >= cue_sample + fade_n) else None
    inst_bed = _isolate_instrumental_fade_bed(
        out_tail[cue_sample : cue_sample + fade_n], sr=sr, precomputed_inst_post=inst_post_ai
    )
    if len(inst_bed) > 0:
        # Carve <185 Hz bass on Track A's fading tail so Track B's kick drops in cleanly with 0 bass mud
        inst_bed = apply_highpass_transition(inst_bed, cutoff_hz=185.0, sr=sr)
        fade_curve = (np.maximum(0.0, np.cos(np.linspace(0.0, math.pi * 0.5, len(inst_bed), dtype=np.float32))) ** 1.4)[:, None]
        inst_bed = inst_bed * fade_curve

    # Step 3b: Track B launches at T=0 in 100% Drop-in with kick phase lock
    echo_n = len(echo_tail)
    post_len = max(echo_n, len(inst_bed))
    in_start = max(0, min(max(0, len(audio_in) - sr), int(in_start_sample)))
    in_beat_0 = in_start
    if precomputed_in_beats is not None and len(precomputed_in_beats) > 0:
        cand_beat = int(precomputed_in_beats[0])
        if in_start <= cand_beat <= in_start + 3 * sr and (cand_beat + post_len + sr) <= len(audio_in):
            in_beat_0 = cand_beat
    else:
        cand_beat = snap_beat_sample(audio_in, in_start / float(sr), bpm_hint=bpm)
        if in_start <= cand_beat <= in_start + 3 * sr and (cand_beat + post_len + sr) <= len(audio_in):
            in_beat_0 = cand_beat

    avail_in = max(0, len(audio_in) - in_beat_0)
    overlap_b = min(post_len, avail_in)
    post_mix = np.zeros((post_len, 2), dtype=np.float32)
    applied_shift = 0

    if overlap_b > 0:
        in_seg = _fit_stereo_length(audio_in[in_beat_0 : in_beat_0 + overlap_b], overlap_b)
        if len(inst_bed) >= int(1.2 * sr) and overlap_b >= len(inst_bed):
            cont_pos = in_beat_0 + overlap_b
            in_cont = audio_in[cont_pos : min(len(audio_in), cont_pos + int(0.06 * sr))].astype(np.float32)
            in_seg, applied_shift = _refine_kick_phase_offset(
                out_tail[cue_sample : cue_sample + overlap_b],
                in_seg,
                sr=sr,
                max_shift_ms=42.0,
                in_continuation=in_cont,
            )
        att_n = min(overlap_b, max(1, int(0.012 * sr)))
        gain_b = np.ones((overlap_b, 1), dtype=np.float32)
        gain_b[:att_n, 0] = np.linspace(0.0, 1.0, att_n, dtype=np.float32)
        post_mix[:overlap_b] += in_seg * gain_b

    if len(inst_bed) > 0:
        post_mix[: len(inst_bed)] += inst_bed
    if echo_n > 0:
        post_mix[:echo_n] += echo_tail

    post_mix = _apply_soft_peak_ceiling(post_mix, knee_start=0.76, ceiling=0.95)
    if float(np.max(np.abs(out_pre))) > 0.95:
        out_pre = _apply_soft_peak_ceiling(out_pre, knee_start=0.76, ceiling=0.95)
    trans = np.vstack([out_pre, post_mix]).astype(np.float32)
    resume_sample = max(in_beat_0 + 1, min(len(audio_in) - 1, in_beat_0 + overlap_b - applied_shift))
    note = f"stem_echo_out({delay_ms:.0f}ms/{stem_tag})@{cue_sample / float(sr):.2f}s"
    return trans, resume_sample, note


def render_echo_drop_it_transition(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    precomputed_in_beats: Optional[np.ndarray] = None,
) -> Tuple[np.ndarray, int, str]:
    """
    When Track 1 lacks percussion sequences for beatmatched blending:
    - Finds the best phrase crest in Track 1's outro,
    - Fires a BPM-synced warm analog echo-out tail from that cue point,
    - Drops Track 2 in Drop-It style (zero-click 15ms micro-attack + 0.85->1.00 punch)
      right on the cue while the Track 1 echoes decay smoothly overhead.
    Returns (transition_audio, resume_sample, note).
    """
    bpm = max(float(anchor_bpm), 80.0)
    beat_sec = 60.0 / bpm
    cue_sample = find_best_echo_cue_in_tail(out_tail, sr=TARGET_SR)
    echo_tail_sec = max(2.5, min(3.6, 6.0 * beat_sec))
    echo_tail_samples = int(round(echo_tail_sec * TARGET_SR))

    out_prefix = out_tail[:cue_sample].astype(np.float32)
    if out_prefix.ndim == 1:
        out_prefix = np.stack([out_prefix, out_prefix], axis=1)
    echo_out_tail, delay_ms = apply_echo_out(
        out_prefix,
        bpm=bpm,
        tail_pad_samples=echo_tail_samples,
        beats_window=2.5,
        subdiv=0.5,
        feedback=0.54,
        sr=TARGET_SR,
    )

    in_start = max(0, min(max(0, len(audio_in) - TARGET_SR), int(in_start_sample)))
    in_beat_0 = in_start
    if precomputed_in_beats is not None and len(precomputed_in_beats) > 0:
        cand_beat = int(precomputed_in_beats[0])
        if in_start <= cand_beat <= in_start + 3 * TARGET_SR and (cand_beat + echo_tail_samples + TARGET_SR) <= len(audio_in):
            in_beat_0 = cand_beat
    else:
        cand_beat = snap_beat_sample(audio_in, in_start / float(TARGET_SR))
        if (cand_beat + echo_tail_samples + TARGET_SR) <= len(audio_in):
            in_beat_0 = cand_beat

    avail_in = max(0, len(audio_in) - in_beat_0)
    overlap_len = min(echo_tail_samples, max(0, len(echo_out_tail) - cue_sample), avail_in)
    if overlap_len <= 0:
        return echo_out_tail.astype(np.float32), in_beat_0, f"echo_drop_in+echo_out({delay_ms:.0f}ms)"

    in_seg = audio_in[in_beat_0 : in_beat_0 + overlap_len].astype(np.float32).copy()
    if in_seg.ndim == 1:
        in_seg = np.stack([in_seg, in_seg], axis=1)

    gain = np.ones((overlap_len, 1), dtype=np.float32)
    att_n = min(overlap_len, max(1, int(0.015 * TARGET_SR)))
    punch_n = min(overlap_len, max(att_n + 1, int(0.60 * TARGET_SR)))
    gain[:att_n, 0] = np.linspace(0.0, 0.85, att_n, dtype=np.float32)
    if punch_n > att_n:
        gain[att_n:punch_n, 0] = np.linspace(0.85, 1.0, punch_n - att_n, dtype=np.float32)

    trans = echo_out_tail.astype(np.float32).copy()
    trans[cue_sample : cue_sample + overlap_len] += in_seg * gain
    trans = _apply_soft_peak_ceiling(trans, knee_start=0.76, ceiling=0.95)
    resume_sample = in_beat_0 + overlap_len
    note = f"echo_drop_in+echo_out({delay_ms:.0f}ms)@{cue_sample / float(TARGET_SR):.2f}s"
    return trans, resume_sample, note


def render_vinyl_brake_echo_transition(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    transition_mode: str = "drop_in",
    precomputed_out_beats: Optional[np.ndarray] = None,
    precomputed_in_beats: Optional[np.ndarray] = None,
) -> Tuple[np.ndarray, int, str]:
    """
    Technics-style Vinyl Brake + Immediate Echo-Only Handoff:
    1. Plays outgoing out_tail up to a clean beat stop cue and fires the 0.62s turntable slowdown.
    2. Cuts dry Track 1 completely at the stop (zero beat clash!), applying BPM-synced
       analog echoes of the vinyl brake sweep itself starting right on the stop.
    3. Drops Track 2 cleanly on Beat 0 at the exact stop point and lets Track 2 continue
       at steady tempo while ONLY the vinyl-stop echo decays smoothly overhead.
    """
    bpm = max(float(anchor_bpm), 80.0)
    beat_sec = 60.0 / bpm
    sr = TARGET_SR

    # Choose beat-aligned vinyl brake stop cue inside [2.0s .. 4.5s] of out_tail
    cue_sample = min(len(out_tail), max(int(1.8 * sr), int(round(4.0 * beat_sec * sr))))
    if precomputed_out_beats is not None and len(precomputed_out_beats) >= 3:
        for b in precomputed_out_beats:
            b_i = int(b)
            if int(1.8 * sr) <= b_i <= min(len(out_tail), int(4.5 * sr)):
                cue_sample = b_i
                break

    brake_sec = 0.65
    out_pre = out_tail[:cue_sample].astype(np.float32)
    if out_pre.ndim == 1:
        out_pre = np.stack([out_pre, out_pre], axis=1)
    braked_pre = apply_vinyl_brake(out_pre, brake_sec=brake_sec, sr=sr)

    # Extract ONLY the braked slowdown tail itself for echoing (no dry beat carryover!),
    # then drive a pronounced >= 3.2s 80s analog Space Echo chamber so Track 1 hangs in echo overhead.
    brake_len = min(len(braked_pre), int(round(brake_sec * sr)))
    echo_src = braked_pre[len(braked_pre) - brake_len :].copy()
    att = min(int(0.020 * sr), len(echo_src) // 4)
    if att > 0:
        echo_src[:att] *= np.linspace(0.0, 1.0, att, dtype=np.float32)[:, None]

    delay_samp = max(int(0.24 * sr), min(int(0.65 * sr), int(round(0.75 * beat_sec * sr))))
    delay_ms = (delay_samp * 1000.0) / float(sr)
    num_taps = max(10, int(math.ceil(3.25 / (delay_samp / float(sr)))) + 1)
    echo_span = max(int(3.6 * sr), (num_taps - 1) * delay_samp + brake_len)

    # Incoming Track 2 starts cleanly at cue_sample on Beat 0 and plays uninterrupted
    in_start = max(0, min(max(0, len(audio_in) - sr), int(in_start_sample)))
    in_beat_0 = in_start
    if precomputed_in_beats is not None and len(precomputed_in_beats) > 0:
        cand = int(precomputed_in_beats[0])
        if in_start <= cand <= in_start + 3 * sr:
            in_beat_0 = cand
    else:
        cand = snap_beat_sample(audio_in, in_start / float(sr), bpm_hint=bpm)
        if in_start <= cand <= in_start + 3 * sr:
            in_beat_0 = cand

    avail_in = max(0, len(audio_in) - in_beat_0)
    play_in_len = min(avail_in, max(echo_span + int(0.8 * sr), int(6.0 * sr)))
    if play_in_len <= 0:
        return braked_pre, in_beat_0, f"{transition_mode}+vinyl_brake+echo({delay_ms:.0f}ms)"

    total_len = cue_sample + play_in_len
    trans = np.zeros((total_len, 2), dtype=np.float32)
    trans[:cue_sample] = braked_pre

    # Place pronounced low-passed 80s BBD echoes (>=3.2s decay) starting right on the stop
    sos_lp = butter(2, 2800.0, btype="lowpass", fs=sr, output="sos")
    tap = echo_src
    gain = 0.82
    last_tap_end = cue_sample
    for k in range(num_taps):
        tap = sosfilt(sos_lp, tap, axis=0).astype(np.float32)
        pos = cue_sample + k * delay_samp
        if pos >= total_len:
            break
        copy_n = min(len(tap), total_len - pos)
        if copy_n > 0:
            pan_l = np.float32(gain * (1.06 if k % 2 == 0 else 0.88))
            pan_r = np.float32(gain * (0.88 if k % 2 == 0 else 1.06))
            trans[pos : pos + copy_n, 0] += tap[:copy_n, 0] * pan_l
            trans[pos : pos + copy_n, 1] += tap[:copy_n, 1] * pan_r
            last_tap_end = max(last_tap_end, pos + copy_n)
        gain *= 0.75

    # Drop Track 2 cleanly on Beat 0 right after vinyl stop & let it continue steadily
    in_seg = audio_in[in_beat_0 : in_beat_0 + play_in_len].astype(np.float32).copy()
    if in_seg.ndim == 1:
        in_seg = np.stack([in_seg, in_seg], axis=1)
    att_n = min(len(in_seg), max(1, int(0.012 * sr)))
    in_seg[:att_n] *= np.linspace(0.0, 1.0, att_n, dtype=np.float32)[:, None]

    trans[cue_sample : cue_sample + play_in_len] += in_seg
    trans = _apply_soft_peak_ceiling(trans, knee_start=0.76, ceiling=0.95)
    resume_sample = in_beat_0 + play_in_len
    echo_dur_s = max(0.0, (last_tap_end - cue_sample) / float(sr))
    note = f"{transition_mode}+vinyl_brake+echo({delay_ms:.0f}ms/{echo_dur_s:.1f}s)@{cue_sample / float(sr):.2f}s"
    return trans, resume_sample, note


def _detect_percussion_intro_bar(
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    precomputed_in_beats: Optional[np.ndarray] = None,
    sr: int = TARGET_SR,
) -> Tuple[bool, int, int, np.ndarray]:
    """
    Detects whether Track 2 begins with a clean vocal-free rhythmic percussion bar
    suitable for a phase-locked background teaser loop.
    Returns (ok, bar_start_sample, bar_end_sample, in_beats).
    """
    in_start = max(0, min(max(0, len(audio_in) - sr), int(in_start_sample)))
    if len(audio_in) - in_start < int(10.0 * sr):
        return False, in_start, in_start, np.array([], dtype=np.int64)

    in_rhy_s, in_clean_s = _measure_rhythm_vocal_runway_sec(audio_in[in_start:], max_sec=10.0, sr=sr)
    if in_rhy_s < 3.5 or in_clean_s < 3.5:
        return False, in_start, in_start, np.array([], dtype=np.int64)

    bpm = max(float(anchor_bpm), 80.0)
    beat_sec = 60.0 / bpm
    ok_perc, _, beats = _assess_segment_percussion(audio_in[in_start : min(len(audio_in), in_start + 12 * sr)], bpm, sr=sr)
    if precomputed_in_beats is not None and len(precomputed_in_beats) >= 5:
        b_arr = precomputed_in_beats
    else:
        b_arr = beats + in_start

    if not ok_perc or len(b_arr) < 5:
        return False, in_start, in_start, b_arr

    b0 = int(b_arr[0])
    b4 = int(b_arr[4])
    bar_dur = (b4 - b0) / float(sr)
    expected_bar = 4.0 * beat_sec
    if bar_dur < expected_bar * 0.85 or bar_dur > expected_bar * 1.15 or b4 > len(audio_in):
        return False, in_start, in_start, b_arr
    return True, b0, b4, b_arr


def render_loop_tease_transition(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    loop_min_sec: float = 10.5,
    loop_gain: float = 0.70,
    precomputed_out_beats: Optional[np.ndarray] = None,
    precomputed_in_beats: Optional[np.ndarray] = None,
) -> Tuple[np.ndarray, int, str]:
    """
    Synchronized Background Percussion Loop Teaser:
    - Extracts a clean 4-beat percussive bar from Track 2's intro.
    - Stretches and phase-locks each repetition bar-by-bar to Track 1's beatgrid at 70% volume
      for >= 10 seconds in the background (with gentle sub-bass room carve).
    - Releases ("lâcher") the loop cleanly right on the drop downbeat so Track 2 plays
      full-scale uninterrupted while Track 1 exits cleanly.
    """
    sr = TARGET_SR
    bpm = max(float(anchor_bpm), 80.0)
    beat_sec = 60.0 / bpm
    in_start = max(0, min(max(0, len(audio_in) - sr), int(in_start_sample)))

    loop_ok, in_b0, in_b4, in_beats = _detect_percussion_intro_bar(
        audio_in, in_start, anchor_bpm=bpm, precomputed_in_beats=precomputed_in_beats, sr=sr
    )
    out_beats = (
        precomputed_out_beats
        if precomputed_out_beats is not None and len(precomputed_out_beats) >= 8
        else extract_local_beat_samples(out_tail, bpm, sr=sr)
    )
    if not loop_ok or len(out_beats) < 8:
        trans, res = render_drop_in_transition(
            out_tail, audio_in, in_start, anchor_bpm=bpm,
            precomputed_out_beats=out_beats, precomputed_in_beats=in_beats,
        )
        return trans, res, "drop_in+fallback"

    out_b0 = int(out_beats[0]) if int(out_beats[0]) < int(2.0 * sr) else 0
    # Choose number of 4-beat bars spanning >= loop_min_sec (>=10s) inside out_tail
    target_beats = max(20, int(math.ceil(loop_min_sec / beat_sec)))
    if target_beats % 4 != 0:
        target_beats += 4 - (target_beats % 4)
    # Leave enough out_tail after drop_sample for a smooth 2.5-4.0s crossfade exit on Track 1
    post_fade_sec = max(2.8, min(4.2, 8.0 * beat_sec))
    min_post_reserve = int((post_fade_sec if len(out_tail) >= int(16.5 * sr) else 2.2) * sr)
    max_beat_idx = len(out_beats) - 1
    chosen_beats = min(target_beats, (max_beat_idx // 4) * 4)
    while chosen_beats >= 20 and int(out_beats[chosen_beats]) > len(out_tail) - min_post_reserve:
        chosen_beats -= 4
    while chosen_beats >= 8 and int(out_beats[chosen_beats]) > len(out_tail) - int(0.8 * sr):
        chosen_beats -= 4
    if chosen_beats < 8:
        trans, res = render_drop_in_transition(
            out_tail, audio_in, in_start, anchor_bpm=bpm,
            precomputed_out_beats=out_beats, precomputed_in_beats=in_beats,
        )
        return trans, res, "drop_in+fallback"

    drop_sample = int(out_beats[chosen_beats])
    loop_len = drop_sample - out_b0
    loop_src = audio_in[in_b0:in_b4].astype(np.float32)
    if loop_src.ndim == 1:
        loop_src = np.stack([loop_src, loop_src], axis=1)

    # Gentle 105Hz HPF mix on the background loop so kicks align cleanly without booming
    sos_hp = butter(2, 105.0, btype="highpass", fs=sr, output="sos")
    loop_src_hp = sosfilt(sos_hp, loop_src, axis=0).astype(np.float32)
    loop_bar_clean = (0.40 * loop_src + 0.60 * loop_src_hp).astype(np.float32)

    loop_bed = np.zeros((loop_len, 2), dtype=np.float32)
    cursor = 0
    for b in range(0, chosen_beats, 4):
        bar_target_len = int(out_beats[b + 4]) - int(out_beats[b])
        if bar_target_len <= 0:
            continue
        stretched_bar = _stretch_sync_segment(loop_bar_clean, bar_target_len)
        end_pos = min(loop_len, cursor + len(stretched_bar))
        copy_n = end_pos - cursor
        if copy_n > 0:
            fade_edge = min(int(0.004 * sr), copy_n // 8)
            if fade_edge > 0:
                stretched_bar[:fade_edge] *= np.linspace(0.0, 1.0, fade_edge, dtype=np.float32)[:, None]
                stretched_bar[copy_n - fade_edge : copy_n] *= np.linspace(1.0, 0.0, fade_edge, dtype=np.float32)[:, None]
            loop_bed[cursor:end_pos] = stretched_bar[:copy_n]
        cursor = end_pos

    # Hold background loop firmly at ~70% volume after brief 2-beat smooth entry
    ramp_n = min(len(loop_bed), max(1, int(round(2.0 * beat_sec * sr))))
    bg_env = np.full((loop_len, 1), float(loop_gain), dtype=np.float32)
    bg_env[:ramp_n] = np.linspace(0.25 * float(loop_gain), float(loop_gain), ramp_n, dtype=np.float32)[:, None]

    # Outgoing Track 1 carries foreground during the loop tease, then crossfades smoothly out
    # over 2.5-4.0s after drop_sample instead of stopping abruptly at the drop point.
    out_full = out_tail[:drop_sample].astype(np.float32).copy()
    if out_full.ndim == 1:
        out_full = np.stack([out_full, out_full], axis=1)
    out_env = np.ones((drop_sample, 1), dtype=np.float32)
    rel_len = min(loop_len, int(round(2.0 * beat_sec * sr)))
    if rel_len > 0:
        out_env[-rel_len:] = np.linspace(1.0, 0.85, rel_len, dtype=np.float32)[:, None]

    prefix_out = out_full[:out_b0] * out_env[:out_b0] if out_b0 > 0 else np.zeros((0, 2), dtype=np.float32)
    tease_mix = out_full[out_b0:drop_sample] * out_env[out_b0:drop_sample] + loop_bed * bg_env

    # Release loop on the drop downbeat and let Track 2 run cleanly at 100% from Beat 0
    # while Track 1 continues through a smooth raised-cosine + 210Hz HPF fade-out.
    post_fade_n = min(max(0, len(out_tail) - drop_sample), int(round(post_fade_sec * sr)))
    post_drop_len = min(len(audio_in) - in_b0, max(int(5.0 * sr), post_fade_n + int(1.0 * sr)))
    in_drop_seg = audio_in[in_b0 : in_b0 + post_drop_len].astype(np.float32).copy()
    if in_drop_seg.ndim == 1:
        in_drop_seg = np.stack([in_drop_seg, in_drop_seg], axis=1)
    att_in = min(len(in_drop_seg), max(1, int(0.010 * sr)))
    in_drop_seg[:att_in] *= np.linspace(0.0, 1.0, att_in, dtype=np.float32)[:, None]

    fade_mix_n = min(post_fade_n, len(in_drop_seg))
    if fade_mix_n > int(0.25 * sr):
        out_post = out_tail[drop_sample : drop_sample + fade_mix_n].astype(np.float32).copy()
        if out_post.ndim == 1:
            out_post = np.stack([out_post, out_post], axis=1)
        out_post_hp = apply_highpass_transition(out_post, cutoff_hz=210.0)
        t_fade = np.linspace(0.0, 1.0, fade_mix_n, dtype=np.float32)[:, None]
        # Track 1 exits seamlessly from 0.85 -> 0.0 via raised-cosine with gentle low-end carve
        hpf_blend = np.clip(t_fade / 0.45, 0.0, 1.0)
        out_post_gain = 0.85 * 0.5 * (1.0 + np.cos(math.pi * t_fade))
        in_drop_seg[:fade_mix_n] += ((1.0 - hpf_blend) * out_post + hpf_blend * out_post_hp) * out_post_gain

    trans = np.concatenate([prefix_out, tease_mix, in_drop_seg], axis=0)
    trans = _apply_soft_peak_ceiling(trans, knee_start=0.76, ceiling=0.95)
    loop_dur_s = loop_len / float(sr)
    resume_sample = in_b0 + post_drop_len
    return trans, resume_sample, f"loop_tease({loop_dur_s:.1f}s@{int(round(loop_gain * 100))}%)"


def render_creative_superposition_transition(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    precomputed_out_beats: Optional[np.ndarray] = None,
    precomputed_in_beats: Optional[np.ndarray] = None,
    target_sync_sec: float = 24.0,
) -> Tuple[np.ndarray, int, str]:
    """
    Creative Extended Double-Track Superposition:
    When both tracks share a long vocal-free rhythmic instrumental sequence, locks them bar-for-bar
    over ~20-32s with a smooth creative plateau where both grooves play together in harmony
    and trade basslines cleanly before Track 1 exits.
    """
    sr = TARGET_SR
    in_start = max(0, min(max(0, len(audio_in) - sr), int(in_start_sample)))
    bpm = max(float(anchor_bpm), 80.0)
    beat_sec = 60.0 / bpm
    goal_sec = max(18.0, min(36.0, float(target_sync_sec)))
    sync_beats = 72
    for cand_b in (32, 36, 40, 44, 48, 52, 56, 60, 64, 68, 72):
        if cand_b * beat_sec >= goal_sec:
            sync_beats = cand_b
            break

    scan_limit = max(24, int(math.ceil(goal_sec)) + 6) * sr
    out_beats = (
        precomputed_out_beats
        if precomputed_out_beats is not None and len(precomputed_out_beats) >= 8
        else extract_local_beat_samples(out_tail[: min(len(out_tail), scan_limit)], bpm, sr=sr)
    )
    in_beats = (
        precomputed_in_beats
        if precomputed_in_beats is not None and len(precomputed_in_beats) >= 8
        else extract_local_beat_samples(audio_in[in_start : min(len(audio_in), in_start + scan_limit)], bpm, sr=sr) + in_start
    )

    db_out_i, _, _ = align_downbeat_pair(
        out_tail,
        out_beats,
        audio_in,
        in_beats,
        in_start,
        min_remaining_out_samples=TARGET_SR * 14,
        sr=sr,
        pinned_in=True,
    )
    eff_out_beats = out_beats[db_out_i:] if 0 < db_out_i < len(out_beats) else out_beats

    out_beat_0 = int(eff_out_beats[0]) if len(eff_out_beats) > 0 and int(eff_out_beats[0]) < int(3.5 * sr) and (len(out_tail) - int(eff_out_beats[0])) >= TARGET_SR * 14 else 0
    in_beat_0 = int(in_beats[0]) if len(in_beats) > 0 and abs(int(in_beats[0]) - in_start) < int(2.5 * sr) else in_start

    max_out_b = len(eff_out_beats) - 1
    usable_beats = min(sync_beats, max_out_b)
    if usable_beats >= 8:
        usable_beats -= usable_beats % 4

    sync_samples = min(len(out_tail) - out_beat_0, int(eff_out_beats[usable_beats]) - out_beat_0) if usable_beats >= 16 else 0
    src_sync_len = (
        _compute_sync_source_len(eff_out_beats, in_beats, in_beat_0, usable_beats, sync_samples, len(audio_in))
        if usable_beats >= 16 and sync_samples > 0
        else 0
    )
    if sync_samples < int(14.0 * sr) or src_sync_len < int(12.0 * sr) or (in_beat_0 + src_sync_len) >= (len(audio_in) - 3 * sr):
        xf, res = render_beatlocked_crossfade(
            out_tail, audio_in, in_start, anchor_bpm=bpm,
            precomputed_out_beats=eff_out_beats, precomputed_in_beats=in_beats, target_sync_sec=14.0,
        )
        return xf, res, "creative_layer+crossfade"

    prefix = out_tail[:out_beat_0].astype(np.float32) if out_beat_0 > 0 else np.zeros((0, 2), dtype=np.float32)
    out_sync = out_tail[out_beat_0 : out_beat_0 + sync_samples].astype(np.float32)
    in_sync, resume_sample = _stretch_sync_by_beats(
        out_sync, audio_in, in_beat_0=in_beat_0, out_beat_0=out_beat_0,
        out_beats=eff_out_beats, in_beats=in_beats, sync_beats=usable_beats,
        sync_samples=sync_samples, src_sync_len=src_sync_len, sr=sr,
    )

    n = len(out_sync)
    sos_hp = butter(2, 190.0, btype="highpass", fs=sr, output="sos")
    out_hp = sosfilt(sos_hp, out_sync, axis=0).astype(np.float32)
    in_hp = sosfilt(sos_hp, in_sync, axis=0).astype(np.float32)

    t = np.linspace(0.0, 1.0, n, dtype=np.float32)[:, None]
    # Extended full-presence dual groove plateau (14%..80%): BOTH tracks ride fully mixed together
    # at club presence while trading basslines cleanly around mid-plateau before Track 1 glides out.
    out_gain = np.where(t < 0.14, 1.0 - 0.04 * (t / 0.14),
               np.where(t <= 0.80, 0.96 - 0.10 * ((t - 0.14) / 0.66),
                        0.86 * 0.5 * (1.0 + np.cos(math.pi * (t - 0.80) / 0.20))))
    in_gain = np.where(t < 0.14, 0.90 * 0.5 * (1.0 - np.cos(math.pi * t / 0.14)),
              np.where(t <= 0.80, 0.90 + 0.08 * ((t - 0.14) / 0.66),
                       0.98 + 0.02 * ((t - 0.80) / 0.20)))
    bass_swap = np.clip((t - 0.46) / 0.14, 0.0, 1.0)

    out_blended = ((1.0 - bass_swap) * out_sync + bass_swap * out_hp) * out_gain
    in_blended = ((1.0 - bass_swap) * in_hp + bass_swap * in_sync) * in_gain
    layered = _apply_soft_peak_ceiling(out_blended + in_blended, knee_start=0.76, ceiling=0.95)
    trans = np.concatenate([prefix, layered], axis=0) if len(prefix) > 0 else layered
    return trans, resume_sample, f"creative_layer({n / float(sr):.1f}s)"


def apply_midtrack_jet_flourish(
    body_seg: np.ndarray,
    bpm: float = 120.0,
    start_sec: Optional[float] = None,
    sweep_sec: float = 5.0,
    sr: int = TARGET_SR,
) -> Tuple[np.ndarray, Optional[float]]:
    """
    Applies a standalone 80s DJ Jet Flanger wave (~4.5-5.5s) on a vocal-free
    instrumental break inside body_seg without introducing a mix transition.
    Returns (processed_body_seg, applied_offset_sec or None).
    """
    n = len(body_seg)
    sw_len = int(round(max(3.0, min(7.0, float(sweep_sec))) * sr))
    min_pos = int(16.0 * sr)
    max_pos = n - sw_len - int(16.0 * sr)
    if max_pos <= min_pos:
        return body_seg.astype(np.float32), None

    if start_sec is not None:
        pos = max(min_pos, min(max_pos, int(round(float(start_sec) * sr))))
    else:
        search_end = min(max_pos, int(180.0 * sr))
        hop = max(1, int(1.0 * sr))
        mono = (np.mean(body_seg[: search_end + sw_len], axis=1) if body_seg.ndim > 1 else body_seg[: search_end + sw_len]).astype(np.float32)
        sos_voc = butter(2, [350.0, 3000.0], btype="bandpass", fs=sr, output="sos")
        sos_low = butter(2, 220.0, btype="lowpass", fs=sr, output="sos")
        voc_env = np.abs(sosfilt(sos_voc, mono))
        low_env = np.abs(sosfilt(sos_low, mono))

        cands = []
        for p in range(min_pos, search_end + 1, hop):
            v = float(np.mean(voc_env[p : p + sw_len]))
            l = float(np.mean(low_env[p : p + sw_len])) + 1e-6
            cands.append((v / l, p))
        cands.sort(key=lambda x: x[0])
        top = [p for _, p in cands[: max(1, min(4, len(cands)))]]
        pos = random.choice(top)

    out = body_seg.astype(np.float32).copy()
    wet_seg = apply_jet_flanger(out[pos : pos + sw_len], bpm=bpm, sr=sr, feedback=0.67, depth_ms=3.9, wet=0.64)
    ramp_in = min(int(0.70 * sr), sw_len // 4)
    ramp_out = min(int(0.90 * sr), sw_len // 4)
    env = np.ones((sw_len, 1), dtype=np.float32)
    if ramp_in > 0:
        env[:ramp_in] = (0.5 * (1.0 - np.cos(math.pi * np.linspace(0.0, 1.0, ramp_in, dtype=np.float32))))[:, None]
    if ramp_out > 0:
        env[-ramp_out:] = (0.5 * (1.0 + np.cos(math.pi * np.linspace(0.0, 1.0, ramp_out, dtype=np.float32))))[:, None]

    out[pos : pos + sw_len] = out[pos : pos + sw_len] * (1.0 - env) + wet_seg * env
    return _apply_soft_peak_ceiling(out, knee_start=0.78, ceiling=0.95), round(pos / float(sr), 2)


def render_transition_with_effect(
    out_tail: np.ndarray,
    audio_in: np.ndarray,
    in_start_sample: int,
    anchor_bpm: float,
    transition_mode: str = "drop_in",
    effect: str = "none",
    precomputed_out_beats: Optional[np.ndarray] = None,
    precomputed_in_beats: Optional[np.ndarray] = None,
    min_drop_in_sec: float = 5.0,
    target_sync_sec: Optional[float] = None,
    stem_pair: Optional[Tuple[np.ndarray, np.ndarray]] = None,
) -> Tuple[np.ndarray, int, str]:
    """
    Renders 'drop_in', 'crossfade', 'stem_echo_out', 'loop_tease', 'creative_layer',
    or 'echo_drop_in' with optional 80s DJ DSP effect
    ('jet_flanger', 'echo_out', 'filter_sweep', 'vinyl_brake', or 'none').
    Returns (transition_audio, resume_sample, effect_metadata_note).
    """
    eff = (effect or "none").strip().lower()
    if eff not in SUPPORTED_DJ_EFFECTS:
        eff = "none"

    worked_tail = out_tail.astype(np.float32).copy()
    note = f"{transition_mode}+{eff}"

    if transition_mode == "stem_echo_out":
        return render_stem_echo_out_transition(
            worked_tail,
            audio_in,
            in_start_sample,
            anchor_bpm=anchor_bpm,
            precomputed_out_beats=precomputed_out_beats,
            precomputed_in_beats=precomputed_in_beats,
            stem_pair=stem_pair,
        )

    if transition_mode == "echo_drop_in":
        return render_echo_drop_it_transition(
            worked_tail,
            audio_in,
            in_start_sample,
            anchor_bpm=anchor_bpm,
            precomputed_in_beats=precomputed_in_beats,
        )

    if transition_mode == "loop_tease":
        return render_loop_tease_transition(
            worked_tail,
            audio_in,
            in_start_sample,
            anchor_bpm=anchor_bpm,
            precomputed_out_beats=precomputed_out_beats,
            precomputed_in_beats=precomputed_in_beats,
        )

    if transition_mode == "creative_layer":
        return render_creative_superposition_transition(
            worked_tail,
            audio_in,
            in_start_sample,
            anchor_bpm=anchor_bpm,
            precomputed_out_beats=precomputed_out_beats,
            precomputed_in_beats=precomputed_in_beats,
            target_sync_sec=float(target_sync_sec or 24.0),
        )

    if eff == "vinyl_brake" and len(worked_tail) >= int(2.5 * TARGET_SR):
        return render_vinyl_brake_echo_transition(
            worked_tail,
            audio_in,
            in_start_sample,
            anchor_bpm=anchor_bpm,
            transition_mode=transition_mode,
            precomputed_out_beats=precomputed_out_beats,
            precomputed_in_beats=precomputed_in_beats,
        )

    if transition_mode == "drop_in":
        trans, resume = render_drop_in_transition(
            worked_tail,
            audio_in,
            in_start_sample,
            anchor_bpm=anchor_bpm,
            min_sync_sec=min_drop_in_sec,
            precomputed_out_beats=precomputed_out_beats,
            precomputed_in_beats=precomputed_in_beats,
            target_sync_sec=target_sync_sec,
        )
        # Apply outgoing DSP flourish carefully to transition head / build (0.35s dry->wet ramp so sample 0 stays seamless)
        hold_n = min(len(trans), int(min_drop_in_sec * TARGET_SR))
        ramp_n = min(len(trans), int(0.35 * TARGET_SR))
        if eff == "jet_flanger" and hold_n > TARGET_SR:
            # Jet flanger build across the first ~3.5s of the sync hold into the fade
            fl_len = min(len(trans), int(4.0 * TARGET_SR))
            fl_dry = trans[:fl_len].copy()
            fl_wet = apply_jet_flanger(fl_dry, bpm=anchor_bpm, feedback=0.65, wet=0.58)
            if ramp_n > 0:
                rw = np.linspace(0.0, 1.0, min(ramp_n, fl_len), dtype=np.float32)[:, None]
                fl_wet[: len(rw)] = (1.0 - rw) * fl_dry[: len(rw)] + rw * fl_wet[: len(rw)]
            trans[:fl_len] = fl_wet
        elif eff == "filter_sweep" and hold_n > TARGET_SR * 2:
            sw_len = min(len(trans) - TARGET_SR, int(4.5 * TARGET_SR))
            if sw_len > TARGET_SR:
                swept = apply_filter_sweep(trans[TARGET_SR : TARGET_SR + sw_len], direction="highpass", start_hz=60.0, end_hz=1200.0)
                trans[TARGET_SR : TARGET_SR + sw_len] = 0.45 * trans[TARGET_SR : TARGET_SR + sw_len] + 0.55 * swept
        elif eff == "echo_out":
            echo_pad, delay_ms = apply_echo_out(worked_tail[: min(len(worked_tail), int(4.0 * TARGET_SR))], bpm=anchor_bpm, tail_pad_samples=int(2.5 * TARGET_SR), beats_window=2.5, subdiv=0.5)
            note = f"drop_in+echo_out({delay_ms:.0f}ms)"
            blend_n = min(len(trans), len(echo_pad))
            if blend_n > TARGET_SR:
                dry_head = trans[:blend_n].copy()
                blended = _apply_soft_peak_ceiling(0.75 * dry_head + 0.35 * echo_pad[:blend_n], ceiling=0.95)
                if ramp_n > 0:
                    rw = np.linspace(0.0, 1.0, min(ramp_n, blend_n), dtype=np.float32)[:, None]
                    blended[: len(rw)] = (1.0 - rw) * dry_head[: len(rw)] + rw * blended[: len(rw)]
                trans[:blend_n] = blended
        return trans, resume, note

    # Crossfade mode with DSP effect applied onto outgoing tail prior to crossfade blend
    eff_dur = max(12.0, float(target_sync_sec or 12.0))
    tail_eff_len = min(len(worked_tail), int(eff_dur * TARGET_SR))
    dry_tail = worked_tail[:tail_eff_len].copy() if tail_eff_len > 0 else None
    if eff == "jet_flanger" and tail_eff_len > TARGET_SR:
        worked_tail[:tail_eff_len] = apply_jet_flanger(worked_tail[:tail_eff_len], bpm=anchor_bpm, feedback=0.65, wet=0.60)
    elif eff == "filter_sweep" and tail_eff_len > TARGET_SR:
        worked_tail[:tail_eff_len] = apply_filter_sweep(worked_tail[:tail_eff_len], direction="highpass", start_hz=70.0, end_hz=2200.0)
    elif eff == "echo_out" and tail_eff_len > TARGET_SR:
        mid_cut = max(int(3.0 * TARGET_SR), tail_eff_len // 2)
        echo_seg, delay_ms = apply_echo_out(worked_tail[:mid_cut], bpm=anchor_bpm, tail_pad_samples=tail_eff_len - mid_cut, beats_window=3.0, subdiv=0.5)
        paste_len = min(len(worked_tail), len(echo_seg))
        worked_tail[:paste_len] = echo_seg[:paste_len]
        note = f"crossfade+echo_out({delay_ms:.0f}ms)"
    if dry_tail is not None and eff in ("jet_flanger", "filter_sweep") and tail_eff_len > TARGET_SR:
        ramp_n = min(tail_eff_len, int(0.35 * TARGET_SR))
        rw = np.linspace(0.0, 1.0, ramp_n, dtype=np.float32)[:, None]
        worked_tail[:ramp_n] = (1.0 - rw) * dry_tail[:ramp_n] + rw * worked_tail[:ramp_n]

    trans, resume = render_beatlocked_crossfade(
        worked_tail,
        audio_in,
        in_start_sample,
        anchor_bpm=anchor_bpm,
        precomputed_out_beats=precomputed_out_beats,
        precomputed_in_beats=precomputed_in_beats,
        target_sync_sec=target_sync_sec,
    )
    return trans, resume, note


def render_transition_between_files(
    track_a_path: str,
    track_b_path: str,
    out_path: str,
    transition_type: str = "drop_in",
    effect: str = "jet_flanger",
    mix_out_sec: Optional[float] = None,
    mix_in_sec: Optional[float] = None,
) -> dict:
    """
    Standalone deterministic CLI transition renderer between two local audio files.
    Outputs a beatmatched, LUFS-normalized snippet (5s pre-roll + transition + 6s incoming body).
    """
    mixxx_idx = load_mixxx_index()
    cache = load_analysis_cache()
    ta = ensure_track_mix_windows(analyze_track_openaudio(track_a_path, mixxx_idx, cache))
    tb = ensure_track_mix_windows(analyze_track_openaudio(track_b_path, mixxx_idx, cache))
    if not ta or not tb:
        raise RuntimeError("Impossible d'analyser les deux pistes audio fournies.")

    anchor_bpm = ta.bpm
    ratio = compute_stretch_ratio(tb.bpm, anchor_bpm)
    audio_a = decode_full_track_stretched(ta.path, tempo_ratio=1.0, target_rms_db=-14.0)
    audio_b = decode_full_track_stretched(tb.path, tempo_ratio=ratio, target_rms_db=-14.0)

    approx_out = float(mix_out_sec) if mix_out_sec is not None else ta.outro_start
    approx_in = float(mix_in_sec) if mix_in_sec is not None else (tb.intro_trim / max(ratio, 0.5))

    out_sample = snap_beat_sample(audio_a, max(8.0, min(len(audio_a) / TARGET_SR - 14.0, approx_out)))
    in_sample = snap_beat_sample(audio_b, max(0.0, min(len(audio_b) / TARGET_SR - 18.0, approx_in)))

    tail_a = audio_a[out_sample:]
    valid_modes = tuple(m for m in SUPPORTED_TRANSITION_MODES if m != "auto")
    mode = transition_type if transition_type in valid_modes else "drop_in"
    trans, resume, note = render_transition_with_effect(
        tail_a,
        audio_b,
        in_sample,
        anchor_bpm=anchor_bpm,
        transition_mode=mode,
        effect=effect,
        min_drop_in_sec=5.0,
    )

    pre = audio_a[max(0, out_sample - 5 * TARGET_SR) : out_sample]
    post = audio_b[resume : min(len(audio_b), resume + 6 * TARGET_SR)]
    snippet = np.vstack([pre, trans, post]).astype(np.float32)

    fmt = "wav" if out_path.lower().endswith(".wav") else ("mp3" if out_path.lower().endswith(".mp3") else "flac")
    os.makedirs(os.path.dirname(os.path.abspath(out_path)), exist_ok=True)
    if fmt == "wav":
        sf.write(out_path, snippet, TARGET_SR, subtype="PCM_16")
    else:
        write_audio_chunk(snippet, out_path, audio_format=fmt)

    return {
        "status": "ok",
        "track_a": ta.title,
        "track_b": tb.title,
        "anchor_bpm": anchor_bpm,
        "tempo_ratio": round(ratio, 4),
        "camelot_a": ta.camelot,
        "camelot_b": tb.camelot,
        "transition_type": mode,
        "effect": effect,
        "effect_detail": note,
        "transition_sec": round(len(trans) / TARGET_SR, 3),
        "total_snippet_sec": round(len(snippet) / TARGET_SR, 3),
        "peak": round(float(np.max(np.abs(snippet))), 4),
        "out_path": out_path,
    }


def find_concierto_apertura_path(marcas_dir: str = MARCAS_DIR) -> Optional[str]:
    """Finds Apertura-Concierto-Discoteque/Discotheque audio file in ~/Musique/Marcas."""
    if not os.path.isdir(marcas_dir):
        return None
    for name in APERTURA_FILENAMES:
        cand = os.path.join(marcas_dir, name)
        if os.path.isfile(cand):
            return cand
    for entry in sorted(os.listdir(marcas_dir)):
        full = os.path.join(marcas_dir, entry)
        if os.path.isfile(full) and Path(entry).suffix.lower() in AUDIO_EXTENSIONS:
            norm = normalize_token(entry)
            if "apertura" in norm and "concierto" in norm:
                return full
    return None


def collect_concierto_singels(
    singels_dir: str = MARCAS_SINGELS_DIR,
    marcas_dir: str = MARCAS_DIR,
) -> List[str]:
    """
    Collects brand jingles ('singels') from ~/Musique/Marcas/singels/.
    Falls back to non-Apertura jingles in ~/Musique/Marcas/ if singels/ is empty.
    """
    results: List[str] = []
    if os.path.isdir(singels_dir):
        for root, _, files in os.walk(singels_dir):
            for fn in sorted(files):
                if Path(fn).suffix.lower() in AUDIO_EXTENSIONS:
                    results.append(os.path.join(root, fn))
    if results:
        return results

    if os.path.isdir(marcas_dir):
        for fn in sorted(os.listdir(marcas_dir)):
            full = os.path.join(marcas_dir, fn)
            if os.path.isfile(full) and Path(fn).suffix.lower() in AUDIO_EXTENSIONS:
                if "apertura" not in normalize_token(fn):
                    results.append(full)
    return results


def trim_jingle_silence(jingle: np.ndarray, sr: int = TARGET_SR) -> np.ndarray:
    """
    Removes dead leading & trailing silence from radio jingles ('Apertura' / 'singels')
    so background music never stays ducked during trailing silent frames.
    """
    if len(jingle) < int(0.4 * sr):
        return jingle.astype(np.float32)

    mono = np.mean(jingle, axis=1) if jingle.ndim > 1 else jingle
    hop = max(1, int(0.020 * sr))
    n_hops = len(mono) // hop
    if n_hops < 4:
        return jingle.astype(np.float32)

    hop_rms = np.sqrt(np.mean(mono[: n_hops * hop].reshape(n_hops, hop) ** 2, axis=1))
    pk = float(np.max(hop_rms))
    if pk <= 1e-5:
        return jingle.astype(np.float32)

    lead_thresh = max(0.008, pk * 0.025)
    trail_thresh = max(0.015, pk * 0.045)
    lead_idx = np.where(hop_rms >= lead_thresh)[0]
    trail_idx = np.where(hop_rms >= trail_thresh)[0]
    if len(lead_idx) == 0 or len(trail_idx) == 0:
        return jingle.astype(np.float32)

    start_samp = max(0, int(lead_idx[0]) * hop - int(0.025 * sr))
    end_samp = min(len(jingle), (int(trail_idx[-1]) + 1) * hop + int(0.060 * sr))
    if end_samp - start_samp < int(0.25 * sr):
        return jingle.astype(np.float32)
    return jingle[start_samp:end_samp].astype(np.float32)


def decode_audio_clip_normalized(path: str, target_lufs: float = -13.0) -> np.ndarray:
    """Decodes an audio jingle/clip cleanly to stereo 44.1kHz float32, trims dead silence, and normalizes to target_lufs."""
    raw = decode_full_track_stretched(path, tempo_ratio=1.0, target_rms_db=target_lufs)
    return trim_jingle_silence(raw, sr=TARGET_SR)


def overlay_jingle_with_ducking(
    music: np.ndarray,
    jingle: np.ndarray,
    start_sample: int,
    music_duck_gain: float = 1.00,
    jingle_gain: float = 1.00,
) -> np.ndarray:
    """
    Mixes a radio/brand jingle cleanly over a background music bed:
    - Trims any trailing silence from the jingle so no empty air is mixed.
    - By default keeps music at 100% (music_duck_gain=1.00, no volume dip); if a lower
      music_duck_gain (< 1.0) is requested, smoothly dips and restores ~0.55s before jingle end.
    - Jingle plays at jingle_gain (100% volume) with clean micro-fades and peak safety ceiling.
    """
    trimmed_jingle = trim_jingle_silence(jingle, sr=TARGET_SR)
    if len(music) < TARGET_SR or len(trimmed_jingle) < int(0.25 * TARGET_SR):
        return music.astype(np.float32)

    start = max(0, min(max(0, len(music) - TARGET_SR // 2), int(start_sample)))
    n = min(len(trimmed_jingle), len(music) - start)
    if n < int(0.25 * TARGET_SR):
        return music.astype(np.float32)

    out = music.astype(np.float32).copy()
    music_seg = out[start : start + n]
    jingle_seg = trimmed_jingle[:n].astype(np.float32)

    duck_g = float(music_duck_gain)
    if duck_g >= 0.999:
        music_env = np.ones((n, 1), dtype=np.float32)
    else:
        music_env = np.full((n, 1), duck_g, dtype=np.float32)
        ramp_in = min(int(0.25 * TARGET_SR), max(1, n // 5))
        # Start bringing music volume back up ~0.55s before jingle tail finishes so it hits 100% cleanly on time
        ramp_out = min(int(0.55 * TARGET_SR), max(1, n // 3))

        u_in = np.linspace(0.0, 1.0, ramp_in, dtype=np.float32)[:, None]
        music_env[:ramp_in] = 1.0 - (1.0 - duck_g) * 0.5 * (1.0 - np.cos(math.pi * u_in))

        u_out = np.linspace(0.0, 1.0, ramp_out, dtype=np.float32)[:, None]
        music_env[-ramp_out:] = duck_g + (1.0 - duck_g) * 0.5 * (1.0 - np.cos(math.pi * u_out))

    jingle_env = np.full((n, 1), float(jingle_gain), dtype=np.float32)
    att = min(int(0.015 * TARGET_SR), max(1, n // 10))
    rel = min(int(0.045 * TARGET_SR), max(1, n // 10))
    jingle_env[:att, 0] *= np.linspace(0.0, 1.0, att, dtype=np.float32)
    jingle_env[-rel:, 0] *= np.linspace(1.0, 0.0, rel, dtype=np.float32)

    blended = music_seg * music_env + jingle_seg * jingle_env
    blended = _apply_soft_peak_ceiling(blended, knee_start=0.78, ceiling=0.95)
    out[start : start + n] = blended.astype(np.float32)
    return out


def write_audio_chunk(audio: np.ndarray, out_path: str, audio_format: str = "flac") -> str:
    os.makedirs(os.path.dirname(out_path), exist_ok=True)
    if audio_format == "mp3":
        wav_tmp = out_path + ".tmp.wav"
        sf.write(wav_tmp, audio, TARGET_SR, subtype="PCM_16")
        subprocess.run(
            ["ffmpeg", "-v", "error", "-y", "-i", wav_tmp, "-codec:a", "libmp3lame", "-b:a", "256k", out_path],
            check=True,
            timeout=60,
        )
        try:
            os.remove(wav_tmp)
        except OSError:
            pass
    else:
        sf.write(out_path, audio, TARGET_SR, subtype="PCM_16")
    return out_path

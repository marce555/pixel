#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Low-resource sequential folder analyzer for Pixel DJ Studio.
Runs at reduced CPU priority (nice + single-thread BLAS/OMP/Numba) with GC and cooldown
pauses between tracks so analyzing large folders never freezes audio playback or crashes RAM.
"""

from dataclasses import asdict
import gc
import json
import os
import sys
import time

# Force single-thread math libraries before importing numpy/librosa/numba
for _env_k in (
    "OMP_NUM_THREADS",
    "OPENBLAS_NUM_THREADS",
    "MKL_NUM_THREADS",
    "VECLIB_MAXIMUM_THREADS",
    "NUMEXPR_NUM_THREADS",
    "NUMBA_NUM_THREADS",
):
    os.environ.setdefault(_env_k, "1")

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

import openaudio_engine as eng  # noqa: E402


def atomic_write_json(path: str, payload: dict) -> None:
    tmp = path + ".tmp"
    try:
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(payload, f, ensure_ascii=False, indent=2)
        os.replace(tmp, path)
    except Exception:
        pass


def is_cache_up_to_date(path: str, cache: dict) -> bool:
    entry = cache.get(path)
    if not entry:
        return False
    try:
        st = os.stat(path)
    except OSError:
        return True  # Skip missing/unreadable files
    return (
        abs(float(entry.get("mtime", 0.0)) - float(st.st_mtime)) < 1e-3
        and int(entry.get("size", -1)) == int(st.st_size)
        and bool(entry.get("hpss_done", False))
        and int(entry.get("hpss_ver", 0)) >= 10
        and float(entry.get("bpm", 0.0)) > 0.0
    )


def main() -> None:
    if len(sys.argv) < 5:
        print("Usage: analyze_folder_worker.py <folder_path> <force_0_1> <status_json> <stop_file>", flush=True)
        sys.exit(2)

    target_dir = sys.argv[1]
    force = sys.argv[2].strip() in ("1", "true", "yes")
    status_path = sys.argv[3]
    stop_file = sys.argv[4]
    folder_label = sys.argv[5] if len(sys.argv) > 5 else os.path.basename(target_dir.rstrip(os.sep))

    try:
        os.nice(12)
    except Exception:
        pass

    files = sorted(eng.collect_audio_files(target_dir, recursive=True))
    total = len(files)
    done = 0
    analyzed = 0
    skipped = 0
    errors = 0

    def emit(running: bool, current_title: str = "", message: str = "") -> None:
        atomic_write_json(
            status_path,
            {
                "running": running,
                "finished": not running,
                "folder": folder_label or "Bibliothèque",
                "force": force,
                "total": total,
                "done": done,
                "analyzed": analyzed,
                "skipped": skipped,
                "errors": errors,
                "current_title": current_title,
                "message": message,
                "updated_at": time.time(),
            },
        )

    emit(True, "", "Initialisation de l'analyse douce...")
    mixxx = eng.load_mixxx_index()
    cache = eng.load_analysis_cache()

    stopped_early = False
    for path in files:
        if os.path.exists(stop_file):
            stopped_early = True
            break

        title = os.path.basename(path)
        emit(True, title)

        if (not force) and is_cache_up_to_date(path, cache):
            skipped += 1
            done += 1
            emit(True, title)
            time.sleep(0.01)
            continue

        try:
            if force:
                cache.pop(path, None)
            tr = eng.analyze_track_openaudio(path, mixxx, cache)
            if tr is not None:
                if force:
                    tr.hpss_done = False
                    tr.hpss_ver = 0
                tr = eng.ensure_track_mix_windows(tr)
                cache[path] = asdict(tr)
                analyzed += 1
                del tr
            else:
                skipped += 1
        except Exception:
            errors += 1

        done += 1
        emit(True, title)
        gc.collect()
        # Cooldown pause prevents CPU saturation / thermal spikes during background batch scans
        time.sleep(0.45)

    final_msg = (
        f"Analyse interrompue ({analyzed} analysées, {skipped} ignorées)"
        if stopped_early
        else f"Analyse terminée : {analyzed} analysées, {skipped} déjà à jour"
    )
    emit(False, "", final_msg)


if __name__ == "__main__":
    main()

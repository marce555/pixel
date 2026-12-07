#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Pixel DJ Studio — yt-dlp HQ Search, FLAC / MP3 320kbps Downloader & Same-BPM Theme Block Builder.

Modes:
  python3 dj_yt_search.py search '{"query":"Bananarama Venus","limit":10}'
  python3 dj_yt_search.py download '{"url":"https://...","title":"...","format":"mp3_320","dest_dir":"/home/.../YT-Downloads"}'
  python3 dj_yt_search.py theme_block '{"theme":"Italo Disco 80s","target_bpm":122,"tolerance":4.5,"count":10,"format":"flac","dest_dir":"...","status_file":"...","stop_file":"..."}'
"""

from __future__ import annotations

import json
import os
import random
import re
import shutil
import subprocess
import sys
import time
import urllib.request
from typing import Dict, List, Optional, Tuple

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

USER_AGENT = (
    "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"
)

REJECT_TITLE_KEYWORDS = (
    "karaoke",
    "karaoké",
    "instrumental cover",
    "guitar cover",
    "piano cover",
    "drum cover",
    "reaction",
    "tutorial",
    "how to play",
    "full album",
    "nonstop",
    "megamix",
    "1 hour",
    "2 hours",
    "3 hours",
    "slowed + reverb",
    "slowed and reverb",
    "8d audio",
    "nightcore",
    "teaser",
    "trailer",
)

STOP_WORDS = {
    "the", "a", "an", "and", "or", "but", "in", "on", "at", "to", "for",
    "with", "of", "by", "is", "are", "des", "les", "une", "qui", "que",
    "de", "la", "le", "du", "en", "pour", "avec", "par", "dans", "sur",
    "un", "et", "ou", "mix", "remix", "version", "edit", "extended",
    "club", "radio", "original", "official", "audio", "video", "hd", "hq",
}

STYLE_SEED_CATALOG: Dict[str, List[str]] = {
    "concierto discoteque": [
        "Kool & The Gang - Celebration (Extended Version)",
        "Indeep - Last Night a DJ Saved My Life (12 Inch Mix)",
        "Earth Wind & Fire - Boogie Wonderland (Extended Remix)",
        "The S.O.S. Band - Just Be Good to Me (12 Inch)",
        "KC & The Sunshine Band - Give It Up (Extended)",
        "Black Box - Ride On Time (Extended Remix)",
        "Shannon - Let the Music Play (Extended)",
        "Lipps Inc - Funkytown (12 Inch Version)",
        "Diana Ross - Upside Down (Extended Mix)",
        "Chic - Le Freak (Extended Remix)",
        "Yazoo - Don't Go (12 Inch Remix)",
        "Pet Shop Boys - West End Girls (Dance Mix)",
        "Bananarama - Venus (Extended Club Mix)",
        "Donna Summer - I Feel Love (12 Inch)",
        "Gloria Gaynor - I Will Survive (Extended 12 Inch)",
        "Pointer Sisters - I'm So Excited (Extended)",
        "Frankie Goes To Hollywood - Relax (Extended Mix)",
        "New Order - Blue Monday (12 Inch)",
    ],
    "italo disco": [
        "Baltimora - Tarzan Boy (Extended Version)",
        "Gazebo - I Like Chopin (Extended Mix)",
        "Ryan Paris - Dolce Vita (12 Inch)",
        "Ken Laszlo - Tonight (12 Inch Version)",
        "Righeira - Vamos A La Playa (Extended)",
        "Den Harrow - Future Brain (Extended Mix)",
        "P. Lion - Happy Children (12 Inch)",
        "Sabrina - Boys (Summertime Love Extended)",
        "Valerie Dore - The Night (Extended)",
        "Koto - Visitors (12 Inch Mix)",
        "Savage - Don't Cry Tonight (Extended)",
        "Fancy - Flames of Love (Extended)",
        "Scotch - Disco Band (12 Inch)",
        "Radiorama - Chance To Desire (Extended)",
        "Miko Mission - How Old Are You (Extended)",
        "Mike Mareen - Love Spy (12 Inch)",
    ],
    "funk soul 80s": [
        "Earth Wind & Fire - Let's Groove (Extended)",
        "Chic - Good Times (12 Inch)",
        "Sister Sledge - We Are Family (Extended)",
        "Shalamar - A Night To Remember (12 Inch)",
        "Evelyn Champagne King - Love Come Down (12 Inch)",
        "D-Train - You're The One For Me (12 Inch)",
        "Imagination - Just An Illusion (12 Inch)",
        "Zapp & Roger - More Bounce To The Ounce",
        "Delegation - You And I (Extended)",
        "Cameo - Word Up (Extended)",
        "Oliver Cheatham - Get Down Saturday Night (12 Inch)",
        "Patrice Rushen - Forget Me Nots (12 Inch)",
        "Midnight Star - No Parking On The Dance Floor",
        "Change - A Lover's Holiday (12 Inch)",
    ],
    "house french touch": [
        "Stardust - Music Sounds Better With You (12 Inch)",
        "Modjo - Lady (Hear Me Tonight)",
        "Daft Punk - Around The World",
        "Cassius - 1999 (Extended)",
        "Armand Van Helden - You Don't Know Me",
        "Bob Sinclar - I Feel For You",
        "Moloko - Sing It Back (Boris Musical Mix)",
        "Supermen Lovers - Starlight (Extended)",
        "Etienne De Crecy - Am I Wrong",
        "Michael Gray - The Weekend (Extended Vocal Mix)",
        "Alan Braxe & Fred Falke - Intro",
        "Room 5 - Make Luv (Extended)",
        "Robin S - Show Me Love (Extended)",
        "Nightcrawlers - Push The Feeling On (MK Dub)",
    ],
    "eurodance 90s": [
        "Snap! - Rhythm Is A Dancer (12 Inch)",
        "Haddaway - What Is Love (12 Inch)",
        "Corona - The Rhythm Of The Night (Club Mix)",
        "Culture Beat - Mr. Vain (Extended)",
        "La Bouche - Be My Lover (Club Mix)",
        "2 Unlimited - No Limit (Extended)",
        "Dr. Alban - It's My Life (Extended)",
        "Ace of Base - All That She Wants (Extended)",
        "Gala - Freed From Desire (Extended)",
        "C+C Music Factory - Gonna Make You Sweat",
        "Technotronic - Pump Up The Jam (Extended)",
        "Real McCoy - Another Night (Club Mix)",
        "Masterboy - Feel The Heat Of The Night",
        "Captain Hollywood Project - More And More",
    ],
    "synthwave new wave": [
        "Depeche Mode - Just Can't Get Enough (Schizo Mix)",
        "Yazoo - Situation (12 Inch Remix)",
        "Bronski Beat - Smalltown Boy (12 Inch)",
        "Human League - Don't You Want Me (Extended)",
        "Tears For Fears - Everybody Wants To Rule The World",
        "A-ha - Take On Me (Extended Mix)",
        "Talk Talk - It's My Life (Extended)",
        "Orchestral Manoeuvres In The Dark - Enola Gay",
        "Soft Cell - Tainted Love (12 Inch)",
        "Kavinsky - Nightcall",
        "Eurythmics - Sweet Dreams (Extended)",
        "Thompson Twins - Hold Me Now (Extended)",
        "Visage - Fade To Grey (12 Inch)",
        "Dead Or Alive - You Spin Me Round (Murder Mix)",
    ],
    "nu disco afro house": [
        "Purple Disco Machine - Hypnotized (Extended)",
        "Purple Disco Machine - Dished (Male Stripper)",
        "Dua Lipa - Don't Start Now (Purple Disco Machine Remix)",
        "Calvin Harris - Promises (Extended)",
        "Black Coffee & David Guetta - Drive",
        "Keinemusik - Move (Extended)",
        "Hugels - Morenita (Extended)",
        "Kungs - Never Going Home (Extended)",
        "Ofenbach - Katchi (Extended)",
        "Peggy Gou - (It Goes Like) Nanana",
        "Dom Dolla - Rhyme Dust",
        "Fred again.. - Delilah (pull me out of this)",
    ],
}


def sanitize_slug(text: str, max_len: int = 72) -> str:
    clean = re.sub(r"[^a-zA-Z0-9._-]+", "_", (text or "").strip()).strip("_")
    return (clean or "track")[:max_len]


def sanitize_filename(text: str, max_len: int = 110) -> str:
    cleaned = re.sub(r'[\\/*?:"<>|]+', "_", (text or "").strip())
    cleaned = re.sub(r"\s+", " ", cleaned).strip(" .")
    return (cleaned or "track")[:max_len]


def _is_rejected_title(title: str) -> bool:
    low = (title or "").lower()
    return any(bad in low for bad in REJECT_TITLE_KEYWORDS)


def parse_duration_seconds(val) -> int:
    if isinstance(val, (int, float)):
        return max(0, int(round(val)))
    if not val:
        return 0
    parts = [int(p) for p in re.findall(r"\d+", str(val))]
    if len(parts) == 2:
        return parts[0] * 60 + parts[1]
    if len(parts) == 3:
        return parts[0] * 3600 + parts[1] * 60 + parts[2]
    return 0


def format_duration(sec: int) -> str:
    if sec <= 0:
        return "--:--"
    m, s = divmod(sec, 60)
    h, m = divmod(m, 60)
    if h > 0:
        return f"{h}:{m:02d}:{s:02d}"
    return f"{m}:{s:02d}"


def normalize_audio_format(fmt: str) -> str:
    low = (fmt or "").strip().lower()
    if low == "flac":
        return "flac"
    return "mp3_320"


def _atomic_write_json(path: str, data: dict) -> None:
    if not path:
        return
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    tmp = path + ".tmp"
    try:
        with open(tmp, "w", encoding="utf-8") as f:
            json.dump(data, f, ensure_ascii=False, indent=2)
        os.replace(tmp, path)
    except Exception:
        pass


def _search_ytdlp_flat(query: str, limit: int = 12, timeout_sec: int = 22) -> List[dict]:
    fetch_n = max(6, min(25, limit * 2))
    cmd = [
        "yt-dlp",
        "-4",
        "--no-playlist",
        "--no-warnings",
        "--flat-playlist",
        "--dump-single-json",
        f"ytsearch{fetch_n}:{query}",
    ]
    if shutil.which("node"):
        cmd[1:1] = ["--js-runtimes", "node"]
    results: List[dict] = []
    try:
        res = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout_sec)
        if res.returncode != 0 or not res.stdout.strip():
            return []
        payload = json.loads(res.stdout)
        entries = payload.get("entries") or []
        for entry in entries:
            if not isinstance(entry, dict):
                continue
            vid = str(entry.get("id") or "").strip()
            title = str(entry.get("title") or "").strip()
            url = str(entry.get("webpage_url") or entry.get("url") or "").strip()
            if vid and not url.startswith("http"):
                url = f"https://www.youtube.com/watch?v={vid}"
            dur = parse_duration_seconds(entry.get("duration"))
            channel = str(entry.get("channel") or entry.get("uploader") or "").strip()
            thumb = str(entry.get("thumbnail") or "").strip()
            if not thumb and isinstance(entry.get("thumbnails"), list) and entry["thumbnails"]:
                thumb = str(entry["thumbnails"][-1].get("url") or "").strip()
            if not thumb and vid:
                thumb = f"https://i.ytimg.com/vi/{vid}/hqdefault.jpg"
            if not url or not title or _is_rejected_title(title):
                continue
            if dur > 0 and not (65 <= dur <= 780):
                continue
            results.append({
                "id": vid or sanitize_slug(title, 24),
                "title": title,
                "channel": channel,
                "duration": dur,
                "duration_str": format_duration(dur),
                "url": url,
                "thumbnail": thumb,
            })
            if len(results) >= limit:
                break
    except Exception:
        return []
    return results


def _search_innertube_fallback(query: str, limit: int = 10, timeout: int = 10) -> List[dict]:
    payload = {
        "context": {
            "client": {
                "clientName": "WEB",
                "clientVersion": "2.20261021.01.00",
                "hl": "fr",
                "gl": "FR",
            }
        },
        "query": query,
    }
    req = urllib.request.Request(
        "https://www.youtube.com/youtubei/v1/search?prettyPrint=false",
        data=json.dumps(payload).encode("utf-8"),
        headers={
            "Content-Type": "application/json",
            "User-Agent": USER_AGENT,
            "Accept-Language": "fr-FR,fr;q=0.9,en-US;q=0.8,en;q=0.7",
        },
        method="POST",
    )
    out: List[dict] = []
    seen = set()
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            data = json.loads(resp.read().decode("utf-8", errors="ignore"))

        def walk(obj):
            if len(out) >= limit:
                return
            if isinstance(obj, dict):
                if "videoRenderer" in obj:
                    vr = obj["videoRenderer"]
                    vid = str(vr.get("videoId") or "").strip()
                    runs = vr.get("title", {}).get("runs", [])
                    title = "".join(r.get("text", "") for r in runs).strip()
                    length_txt = str(vr.get("lengthText", {}).get("simpleText", "") or "")
                    dur = parse_duration_seconds(length_txt)
                    ch_runs = vr.get("ownerText", {}).get("runs", [])
                    channel = "".join(r.get("text", "") for r in ch_runs).strip()
                    if vid and vid not in seen and title and not _is_rejected_title(title):
                        if dur == 0 or (65 <= dur <= 780):
                            seen.add(vid)
                            out.append({
                                "id": vid,
                                "title": title,
                                "channel": channel,
                                "duration": dur,
                                "duration_str": format_duration(dur),
                                "url": f"https://www.youtube.com/watch?v={vid}",
                                "thumbnail": f"https://i.ytimg.com/vi/{vid}/hqdefault.jpg",
                            })
                else:
                    for v in obj.values():
                        walk(v)
            elif isinstance(obj, list):
                for item in obj:
                    walk(item)

        walk(data)
    except Exception:
        pass
    return out


def search_ytdlp(query: str, limit: int = 10) -> List[dict]:
    q = (query or "").strip()
    if not q:
        return []
    # Direct YouTube URL support: inspect single item via yt-dlp --dump-single-json
    if q.startswith("http://") or q.startswith("https://") or "youtube.com/" in q or "youtu.be/" in q:
        cmd = ["yt-dlp", "-4", "--no-playlist", "--no-warnings", "--dump-single-json", q]
        if shutil.which("node"):
            cmd[1:1] = ["--js-runtimes", "node"]
        try:
            res = subprocess.run(cmd, capture_output=True, text=True, timeout=20)
            if res.returncode == 0 and res.stdout.strip():
                info = json.loads(res.stdout)
                vid = str(info.get("id") or "")
                title = str(info.get("title") or q)
                dur = parse_duration_seconds(info.get("duration"))
                return [{
                    "id": vid or "url",
                    "title": title,
                    "channel": str(info.get("channel") or info.get("uploader") or ""),
                    "duration": dur,
                    "duration_str": format_duration(dur),
                    "url": str(info.get("webpage_url") or q),
                    "thumbnail": str(info.get("thumbnail") or (f"https://i.ytimg.com/vi/{vid}/hqdefault.jpg" if vid else "")),
                }]
        except Exception:
            pass
        return [{"id": "url", "title": q, "channel": "", "duration": 0, "duration_str": "--:--", "url": q, "thumbnail": ""}]

    res = _search_ytdlp_flat(q, limit=limit)
    if res:
        return res
    return _search_innertube_fallback(q, limit=limit)


def _match_seed_catalog(theme: str) -> List[str]:
    norm = re.sub(r"[^a-z0-9]+", " ", (theme or "").lower()).strip()
    if not norm:
        return []
    tokens = set(norm.split())
    pool: List[str] = []
    if "concierto" in tokens or "discoteque" in tokens or "discotheque" in tokens:
        pool.extend(STYLE_SEED_CATALOG["concierto discoteque"])
    if "italo" in tokens or "hinrg" in tokens or "nrg" in tokens:
        pool.extend(STYLE_SEED_CATALOG["italo disco"])
    if "funk" in tokens or "soul" in tokens or "disco" in tokens:
        pool.extend(STYLE_SEED_CATALOG["funk soul 80s"])
    if "house" in tokens or "french" in tokens or "club" in tokens:
        pool.extend(STYLE_SEED_CATALOG["house french touch"])
    if "eurodance" in tokens or "90s" in tokens or "dance" in tokens:
        pool.extend(STYLE_SEED_CATALOG["eurodance 90s"])
    if "synthwave" in tokens or "synthpop" in tokens or "wave" in tokens:
        pool.extend(STYLE_SEED_CATALOG["synthwave new wave"])
    if "afro" in tokens or "nu" in tokens or "melodic" in tokens:
        pool.extend(STYLE_SEED_CATALOG["nu disco afro house"])
    if not pool and ("80" in norm or "80s" in norm):
        pool.extend(STYLE_SEED_CATALOG["concierto discoteque"])
    uniq = list(dict.fromkeys(pool))
    random.shuffle(uniq)
    return uniq


def _extract_bpm_from_text(text: str) -> float:
    m = re.search(r"\b(\d{2,3}(?:\.\d+)?)\s*bpm\b", (text or ""), re.IGNORECASE)
    if m:
        v = float(m.group(1))
        if 65.0 <= v <= 185.0:
            return v
    return 0.0


def _discover_theme_candidates(theme: str, target_bpm: float = 0.0, desired_pool: int = 36) -> List[Tuple[str, str]]:
    """
    Returns ordered list of (query_or_url, display_label) matching theme & optional BPM.
    """
    clean_theme = re.sub(r"\b\d{2,3}(?:\.\d+)?\s*bpm\b", "", (theme or ""), flags=re.IGNORECASE).strip()
    if not clean_theme:
        clean_theme = (theme or "80s dance remix").strip()

    out: List[Tuple[str, str]] = []
    seen = set()

    def _add(target: str, label: str = ""):
        key = re.sub(r"\s+", " ", (label or target).lower()).strip()
        if target and key not in seen:
            seen.add(key)
            out.append((target.strip(), (label or target).strip()))

    # 1. Curated seeds matching style keywords
    for seed in _match_seed_catalog(clean_theme):
        _add(seed, seed)

    # 2. Live yt-dlp thematic searches (works for ANY style, e.g. Salsa, Techno, Zouk, Funk, Afro House)
    bpm_tag = f" {int(round(target_bpm))} bpm" if target_bpm > 0 else ""
    queries = [
        f"{clean_theme}{bpm_tag} extended mix",
        f"{clean_theme}{bpm_tag} club remix",
        f"best {clean_theme} dance track{bpm_tag}",
        f"{clean_theme} 12 inch original mix",
    ]
    for q in queries:
        if len(out) >= desired_pool:
            break
        hits = search_ytdlp(q, limit=12)
        for h in hits:
            _add(h["url"], h["title"])
            if len(out) >= desired_pool:
                break

    random.shuffle(out)
    return out[:desired_pool]


def _resolve_target_url_and_title(query_or_url: str, title_hint: str = "") -> Tuple[str, str]:
    raw = (query_or_url or "").strip()
    if raw.startswith("http://") or raw.startswith("https://") or "youtube.com/" in raw or "youtu.be/" in raw:
        return raw, (title_hint or raw).strip()
    hits = search_ytdlp(raw, limit=6)
    if hits:
        def _score_hit(h: dict) -> float:
            t_low = (h.get("title") or "").lower()
            c_low = (h.get("channel") or "").lower()
            dur = int(h.get("duration") or 0)
            sc = 0.0
            if " - topic" in c_low or "vevo" in c_low or "official" in c_low:
                sc += 6.0
            if any(k in t_low for k in ("official audio", "extended", "12 inch", "12\"", "club mix", "remaster", "original mix")):
                sc += 5.0
            if any(k in t_low for k in ("live", "concert", "festival", "cover", "acoustic", "lyrics", "tiktok", "shorts")):
                sc -= 6.0
            if 150 <= dur <= 480:
                sc += 3.0
            return sc
        best = max(hits, key=_score_hit)
        return best["url"], best["title"]
    return "", title_hint or raw


def _probe_audio_quality(path: str) -> dict:
    try:
        res = subprocess.run(
            ["ffprobe", "-v", "quiet", "-print_format", "json", "-show_format", "-show_streams", path],
            capture_output=True, text=True, timeout=15,
        )
        if res.returncode == 0 and res.stdout.strip():
            data = json.loads(res.stdout)
            fmt = data.get("format") or {}
            streams = [s for s in (data.get("streams") or []) if s.get("codec_type") == "audio"]
            a0 = streams[0] if streams else {}
            bit_rate = int(float(a0.get("bit_rate") or fmt.get("bit_rate") or 0))
            return {
                "codec": str(a0.get("codec_name") or ""),
                "sample_rate": int(a0.get("sample_rate") or 0),
                "bitrate_kbps": int(round(bit_rate / 1000.0)) if bit_rate > 0 else 0,
            }
    except Exception:
        pass
    return {"codec": "", "sample_rate": 0, "bitrate_kbps": 0}


def download_hq_audio(
    url_or_query: str,
    dest_dir: str,
    audio_format: str = "mp3_320",
    title_hint: str = "",
    timeout_sec: int = 180,
    progress_file: str = "",
) -> Optional[dict]:
    """
    Downloads a track via yt-dlp as a true FLAC or MP3 320 kbps file into dest_dir,
    runs OpenAudio BPM/Camelot/Mix-In-Out analysis, and returns full track metadata.
    """
    os.makedirs(dest_dir, exist_ok=True)
    fmt_norm = normalize_audio_format(audio_format)
    fmt_label = "FLAC Lossless" if fmt_norm == "flac" else "MP3 320 kbps"
    label_disp = (title_hint or url_or_query or "Piste").strip()

    def _emit_progress(stage: str, pct: float, msg: str, done: bool = False, err: str = "") -> None:
        if not progress_file:
            return
        _atomic_write_json(progress_file, {
            "stage": stage,
            "pct": max(0, min(100, int(round(pct)))),
            "message": msg,
            "title": label_disp,
            "format": fmt_norm,
            "done": done,
            "error": err,
            "updated_at": time.time(),
        })

    _emit_progress("search", 8, f"🔍 Recherche YouTube : {label_disp[:48]}...")
    video_url, chosen_title = _resolve_target_url_and_title(url_or_query, title_hint=title_hint)
    if not video_url:
        _emit_progress("error", 0, "Titre introuvable sur YouTube", done=True, err="Titre introuvable sur YouTube")
        return None
    if chosen_title and not title_hint:
        label_disp = chosen_title

    base_name = sanitize_filename(title_hint or chosen_title, max_len=96)
    expected_ext = "flac" if fmt_norm == "flac" else "mp3"
    target_path = os.path.join(dest_dir, f"{base_name}.{expected_ext}")
    if os.path.exists(target_path) and os.path.getsize(target_path) > 65536:
        base_name = f"{base_name}_{int(time.time()) % 10000}"
        target_path = os.path.join(dest_dir, f"{base_name}.{expected_ext}")

    out_tpl = os.path.join(dest_dir, f"{base_name}.%(ext)s")
    dl_cmd = [
        "yt-dlp",
        "-4",
        "--no-playlist",
        "--no-warnings",
        "--newline",
        "--progress",
        "--socket-timeout", "20",
        "--retries", "2",
        "--concurrent-fragments", "4",
        "--max-filesize", "120M",
        "-f", "bestaudio[asr>=44100]/bestaudio/best",
        "-x",
        "--audio-format", expected_ext,
        "--audio-quality", "0" if expected_ext == "flac" else "320K",
        "--add-metadata",
        "-o", out_tpl,
        video_url,
    ]
    if shutil.which("node"):
        dl_cmd[1:1] = ["--js-runtimes", "node"]

    _emit_progress("download", 14, f"⬇ Téléchargement YouTube ({fmt_label})...")
    t_start = time.time()
    proc = subprocess.Popen(
        dl_cmd,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        bufsize=1,
    )
    last_emit = 0.0
    try:
        assert proc.stdout is not None
        for line in proc.stdout:
            if time.time() - t_start > timeout_sec:
                proc.kill()
                _emit_progress("error", 0, "Délai dépassé lors du téléchargement yt-dlp", done=True, err="timeout")
                return None
            m_pct = re.search(r"\[download\]\s+(\d{1,3}(?:\.\d+)?)%", line)
            if m_pct:
                raw_pct = min(100.0, max(0.0, float(m_pct.group(1))))
                mapped = 15.0 + raw_pct * 0.57
                now_t = time.time()
                if now_t - last_emit >= 0.25 or raw_pct >= 99.5:
                    last_emit = now_t
                    _emit_progress("download", mapped, f"⬇ Téléchargement audio {raw_pct:.0f}% ({fmt_label})...")
            elif "[ExtractAudio]" in line or "[ffmpeg]" in line or "[Metadata]" in line:
                _emit_progress("encode", 76, f"🎧 Conversion Hi-Fi ({fmt_label})...")
        ret_code = proc.wait(timeout=max(5, int(timeout_sec - (time.time() - t_start))))
    except Exception:
        try:
            proc.kill()
        except Exception:
            pass
        _emit_progress("error", 0, "Erreur durant le téléchargement yt-dlp", done=True, err="yt-dlp failed")
        return None
    if ret_code != 0:
        _emit_progress("error", 0, "Téléchargement yt-dlp échoué", done=True, err=f"exit {ret_code}")
        return None

    final_path = ""
    if os.path.isfile(target_path) and os.path.getsize(target_path) > 65536:
        final_path = target_path
    else:
        for fn in os.listdir(dest_dir):
            if fn.startswith(base_name + ".") and not fn.endswith((".part", ".ytdl")):
                cand = os.path.join(dest_dir, fn)
                if os.path.isfile(cand) and os.path.getsize(cand) > 65536:
                    final_path = cand
                    break

    if not final_path:
        _emit_progress("error", 0, "Fichier audio introuvable après téléchargement", done=True, err="missing file")
        return None

    _emit_progress("analyze", 86, "🔬 Analyse OpenAudio (BPM, Camelot, Mix-In/Out)...")
    import openaudio_engine as eng

    cache = eng.load_analysis_cache()
    mixxx = eng.load_mixxx_index()
    tr = eng.analyze_track_openaudio(final_path, mixxx, cache)
    if tr is None:
        try:
            os.remove(final_path)
        except OSError:
            pass
        _emit_progress("error", 0, "Analyse OpenAudio impossible", done=True, err="analysis failed")
        return None
    tr = eng.ensure_track_mix_windows(tr)

    # Save/update cache entry with exclusive file lock so parallel yt-dlp downloads never clobber each other
    from dataclasses import asdict
    import fcntl

    lock_path = getattr(eng, "ANALYSIS_CACHE_FILE", os.path.join(eng.CACHE_DIR, "analysis_cache.json")) + ".lock"
    os.makedirs(os.path.dirname(os.path.abspath(lock_path)), exist_ok=True)
    with open(lock_path, "w", encoding="utf-8") as lock_f:
        fcntl.flock(lock_f.fileno(), fcntl.LOCK_EX)
        try:
            fresh_cache = eng.load_analysis_cache()
            fresh_cache[tr.path] = asdict(tr)
            eng.save_analysis_cache(fresh_cache)
        finally:
            fcntl.flock(lock_f.fileno(), fcntl.LOCK_UN)

    probe = _probe_audio_quality(final_path)
    music_root = os.path.abspath(eng.BASE_MUSIC_DIR)
    abs_final = os.path.abspath(final_path)
    try:
        rel_path = os.path.relpath(abs_final, music_root)
    except ValueError:
        rel_path = os.path.basename(abs_final)
    folder_label = rel_path.split(os.sep)[0] if os.sep in rel_path else os.path.basename(os.path.dirname(abs_final))

    _emit_progress("done", 98, f"✅ Prêt : {tr.title or chosen_title} ({tr.bpm:.1f} BPM • {tr.camelot})", done=True)
    return {
        "path": tr.path,
        "rel_path": rel_path,
        "folder": folder_label,
        "title": tr.title or chosen_title,
        "artist": tr.artist,
        "duration": round(float(tr.duration), 2),
        "bpm": round(float(tr.bpm), 2),
        "camelot": tr.camelot,
        "key": tr.key_name,
        "energy": round(float(tr.energy), 3),
        "rms_db": round(float(tr.rms_db), 2),
        "intro_trim": round(float(tr.intro_trim), 2),
        "outro_start": round(float(tr.outro_start), 2),
        "analyzed": True,
        "format": expected_ext,
        "codec": probe.get("codec", expected_ext),
        "sample_rate": probe.get("sample_rate", 44100),
        "bitrate_kbps": probe.get("bitrate_kbps", 320 if expected_ext == "mp3" else 0),
        "size_bytes": int(os.path.getsize(final_path)),
        "youtube_url": video_url,
    }


def _is_same_bpm(track_bpm: float, anchor_bpm: float, tolerance: float) -> bool:
    if track_bpm <= 0 or anchor_bpm <= 0:
        return False
    if abs(track_bpm - anchor_bpm) <= tolerance:
        return True
    # Check exact half/double harmonic octave equivalence only if close
    if abs(track_bpm * 2.0 - anchor_bpm) <= tolerance or abs(track_bpm / 2.0 - anchor_bpm) <= tolerance:
        return True
    return False


def build_theme_block(
    theme: str,
    dest_dir: str,
    target_bpm: float = 0.0,
    tolerance: float = 4.5,
    count: int = 10,
    audio_format: str = "mp3_320",
    status_file: str = "",
    stop_file: str = "",
) -> dict:
    """
    Downloads and validates a block of `count` tracks (default 10) matching `theme`
    and sharing the same BPM within `tolerance`. Tracks whose measured BPM misses
    are removed immediately so only clean BPM-locked tracks remain in `dest_dir`.
    """
    import openaudio_engine as eng

    fmt_norm = normalize_audio_format(audio_format)
    count = max(1, min(25, int(count or 10)))
    tolerance = max(1.0, min(12.0, float(tolerance or 4.5)))
    parsed_bpm = float(target_bpm or 0.0)
    if parsed_bpm <= 0.0:
        parsed_bpm = _extract_bpm_from_text(theme)

    music_root = os.path.abspath(eng.BASE_MUSIC_DIR)
    os.makedirs(dest_dir, exist_ok=True)
    rel_folder = os.path.basename(os.path.abspath(dest_dir))
    try:
        rel_p = os.path.relpath(os.path.abspath(dest_dir), music_root)
        if not rel_p.startswith(".."):
            rel_folder = rel_p
    except ValueError:
        pass

    state = {
        "running": True,
        "finished": False,
        "stopped": False,
        "theme": theme,
        "folder": rel_folder,
        "dest_dir": os.path.abspath(dest_dir),
        "format": fmt_norm,
        "target_bpm": parsed_bpm,
        "anchor_bpm": parsed_bpm,
        "tolerance": tolerance,
        "total": count,
        "done": 0,
        "skipped_bpm": 0,
        "failed": 0,
        "current_title": "",
        "tracks": [],
        "message": f"Recherche thématique yt-dlp pour « {theme} »...",
        "updated_at": time.time(),
    }
    _atomic_write_json(status_file, state)

    candidates = _discover_theme_candidates(theme, target_bpm=parsed_bpm, desired_pool=max(32, count * 4))
    if not candidates:
        state["running"] = False
        state["finished"] = True
        state["message"] = f"Aucun titre trouvé sur YouTube pour « {theme} »."
        state["updated_at"] = time.time()
        _atomic_write_json(status_file, state)
        return state

    anchor_bpm = parsed_bpm
    collected: List[dict] = []
    seen_urls = set()

    for cand_target, cand_label in candidates:
        if len(collected) >= count:
            break
        if stop_file and os.path.exists(stop_file):
            state["stopped"] = True
            break

        state["current_title"] = cand_label
        state["message"] = f"Téléchargement {fmt_norm.upper()} ({len(collected)}/{count}) : {cand_label}"
        state["updated_at"] = time.time()
        _atomic_write_json(status_file, state)

        dl = download_hq_audio(cand_target, dest_dir, audio_format=fmt_norm, title_hint=cand_label)
        if not dl:
            state["failed"] += 1
            continue
        if dl.get("youtube_url") in seen_urls:
            try:
                os.remove(dl["path"])
            except OSError:
                pass
            continue
        seen_urls.add(dl.get("youtube_url"))

        tr_bpm = float(dl.get("bpm") or 0.0)
        if anchor_bpm <= 0.0:
            # First valid track locks anchor BPM for the rest of the block
            anchor_bpm = tr_bpm
            state["anchor_bpm"] = round(anchor_bpm, 1)
        elif not _is_same_bpm(tr_bpm, anchor_bpm, tolerance):
            # Remove incompatible BPM track immediately so the folder remains 100% beatmatch-ready
            try:
                os.remove(dl["path"])
            except OSError:
                pass
            state["skipped_bpm"] += 1
            state["message"] = (
                f"Écarté ({tr_bpm:.1f} BPM vs {anchor_bpm:.1f} BPM ±{tolerance:.1f}) : {dl.get('title','')[:42]}"
            )
            state["updated_at"] = time.time()
            _atomic_write_json(status_file, state)
            continue

        collected.append(dl)
        state["done"] = len(collected)
        state["tracks"] = collected
        state["message"] = f"Ajouté ({len(collected)}/{count}) : {dl.get('title','')[:42]} [{tr_bpm:.1f} BPM • {dl.get('camelot','')}]"
        state["updated_at"] = time.time()
        _atomic_write_json(status_file, state)

    state["running"] = False
    state["finished"] = True
    state["current_title"] = ""
    if state["stopped"]:
        state["message"] = f"Bloc interrompu ({len(collected)}/{count} titres prêts dans {rel_folder})."
    elif len(collected) > 0:
        state["message"] = (
            f"Bloc prêt : {len(collected)} titre(s) {fmt_norm.upper()} à ~{anchor_bpm:.1f} BPM dans « {rel_folder} »"
            + (f" ({state['skipped_bpm']} écartés pour BPM)." if state["skipped_bpm"] else ".")
        )
    else:
        state["message"] = f"Aucun titre valide trouvé pour « {theme} »."
    state["updated_at"] = time.time()
    _atomic_write_json(status_file, state)
    return state


def main():
    if len(sys.argv) < 3:
        print(json.dumps({"status": "error", "error": "Usage: dj_yt_search.py <search|download|theme_block> <json>"}))
        sys.exit(1)

    mode = sys.argv[1].strip().lower()
    try:
        cfg = json.loads(sys.argv[2])
    except Exception as exc:
        print(json.dumps({"status": "error", "error": f"JSON invalide: {exc}"}))
        sys.exit(1)

    if mode == "search":
        q = str(cfg.get("query") or "").strip()
        limit = max(1, min(20, int(cfg.get("limit") or 10)))
        items = search_ytdlp(q, limit=limit)
        print(json.dumps({"status": "ok", "query": q, "results": items}, ensure_ascii=False))
        return

    if mode == "download":
        url_or_q = str(cfg.get("url") or cfg.get("query") or "").strip()
        title_hint = str(cfg.get("title") or "").strip()
        fmt = normalize_audio_format(str(cfg.get("format") or "mp3_320"))
        dest_dir = str(cfg.get("dest_dir") or "").strip()
        if not dest_dir:
            import openaudio_engine as eng
            dest_dir = os.path.join(eng.BASE_MUSIC_DIR, "YT-Downloads")
        progress_file = str(cfg.get("progress_file") or "").strip()
        if not url_or_q:
            print(json.dumps({"status": "error", "error": "Requête ou URL manquante"}))
            sys.exit(1)
        tr = download_hq_audio(url_or_q, dest_dir, audio_format=fmt, title_hint=title_hint, progress_file=progress_file)
        if not tr:
            print(json.dumps({"status": "error", "error": "Téléchargement ou analyse audio échoué"}))
            sys.exit(1)
        print(json.dumps({"status": "ok", "track": tr}, ensure_ascii=False))
        return

    if mode == "theme_block":
        theme = str(cfg.get("theme") or "").strip()
        if not theme:
            print(json.dumps({"status": "error", "error": "Thème manquant"}))
            sys.exit(1)
        dest_dir = str(cfg.get("dest_dir") or "").strip()
        fmt = normalize_audio_format(str(cfg.get("format") or "mp3_320"))
        target_bpm = float(cfg.get("target_bpm") or 0.0)
        tolerance = float(cfg.get("tolerance") or 4.5)
        count = int(cfg.get("count") or 10)
        status_file = str(cfg.get("status_file") or "")
        stop_file = str(cfg.get("stop_file") or "")
        res = build_theme_block(
            theme=theme,
            dest_dir=dest_dir,
            target_bpm=target_bpm,
            tolerance=tolerance,
            count=count,
            audio_format=fmt,
            status_file=status_file,
            stop_file=stop_file,
        )
        print(json.dumps({"status": "ok", "block": res}, ensure_ascii=False))
        return

    print(json.dumps({"status": "error", "error": f"Mode inconnu: {mode}"}))
    sys.exit(1)


if __name__ == "__main__":
    main()

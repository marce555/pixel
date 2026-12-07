#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Pixel DJ Studio — Multi-Source Specialized DJ & Mixing Website Scrapers.

Cleanly scrapes real specialized DJ, mixing, chart, and BPM websites:
  1. MixesDB (mixesdb.com) — Real DJ set tracklists (Boiler Room, NTS, Defected, Club sets)
  2. 1001Tracklists (1001tracklists.com) — Genre DJ tracklists & weekly club charts
  3. RemixRotation (remixrotation.com) — Aggregated Beatport Top 100 & Traxsource Top 100 JSON charts
  4. Deezer Curated DJ Playlists (api.deezer.com) — Thematic playlists + real Hit rank & 30s preview
  5. Official Charts Dance Singles (officialcharts.com) — UK Official Dance Club Top 40
  6. SongBPM (songbpm.com) — Parallel BPM + Musical Key / Camelot enrichment with persistent cache
"""

from __future__ import annotations

import html
import json
import os
import re
import threading
import time
import unicodedata
from concurrent.futures import ThreadPoolExecutor, as_completed
from dataclasses import dataclass, field
from typing import Dict, List, Optional, Tuple
import requests

USER_AGENT = (
    "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"
)

DEFAULT_HEADERS = {
    "User-Agent": USER_AGENT,
    "Accept-Language": "fr-FR,fr;q=0.9,en-US;q=0.8,en;q=0.7",
}

# Maps thematic keywords -> RemixRotation chart slugs (Beatport / Traxsource / Juno Top 100)
REMIXROTATION_GENRE_MAP: List[Tuple[Tuple[str, ...], List[str]]] = [
    (("afro", "amapiano", "tribal", "organic"), ["afro-house"]),
    (("nu disco", "nudisco", "italo", "disco", "indie dance", "french touch", "boogie", "synthwave", "80s", "concierto", "discoteque"), ["indie-dance-nu-disco", "funky-jackin-house"]),
    (("funk", "soul", "jackin", "groovy", "groove"), ["funky-jackin-house", "r-and-b-hip-hop-funk"]),
    (("tech house", "tech-house"), ["tech-house"]),
    (("deep house", "deep-house"), ["deep-house"]),
    (("melodic", "afterlife"), ["melodic-techno-house"]),
    (("electro house", "electro"), ["electro-house", "electro-electronica"]),
    (("eurodance", "90s", "dance", "club", "pop", "commercial", "hits"), ["dance-club-house", "house"]),
    (("progressive",), ["popular-progressive-house", "underground-progressive-house"]),
    (("house",), ["house", "funky-jackin-house"]),
    (("techno", "acid", "rave"), ["techno", "melodic-techno-house"]),
    (("minimal",), ["minimal"]),
    (("trance", "psytrance", "psy"), ["popular-hard-uplifting-trance", "psy-trance"]),
    (("dnb", "drum and bass", "drum & bass", "jungle"), ["drum-and-bass"]),
    (("dubstep", "riddim"), ["dubstep", "deep-dubstep-bass"]),
    (("bass house", "bass"), ["bass-house"]),
    (("garage", "ukg", "grime", "2-step"), ["uk-garage-bassline-grime"]),
    (("reggae", "dub", "dancehall"), ["reggae-dub"]),
    (("hip hop", "hip-hop", "rap", "r&b", "rnb"), ["r-and-b-hip-hop-funk", "trap-future-bass"]),
    (("trap", "future bass"), ["trap-future-bass"]),
    (("chill", "lounge", "downtempo", "ambient"), ["lounge-downtempo-chill-out"]),
    (("hardstyle", "hardcore", "hard techno"), ["hardcore-hardstyle-hard-dance"]),
    (("breaks", "breakbeat"), ["breaks-breakbeat"]),
    (("jazz", "broken beat"), ["broken-beat-nu-jazz"]),
]

# Maps thematic keywords -> 1001Tracklists genre slugs
TL1001_GENRE_MAP: List[Tuple[Tuple[str, ...], List[str]]] = [
    (("afro",), ["afro-house"]),
    (("amapiano",), ["amapiano"]),
    (("funk", "soul", "groove", "disco", "french touch"), ["funky-groove-house", "indie-dance"]),
    (("italo", "indie", "nu disco", "nudisco", "synthwave", "80s", "concierto", "discoteque"), ["indie-dance", "house"]),
    (("tech house", "tech-house"), ["tech-house"]),
    (("deep house", "deep-house"), ["deep-house"]),
    (("melodic",), ["melodic-house-techno"]),
    (("dance", "eurodance", "pop", "club", "90s", "hits"), ["dance-electro-pop", "house"]),
    (("house",), ["house", "funky-groove-house"]),
    (("techno",), ["techno", "melodic-house-techno"]),
    (("latin", "salsa", "reggaeton", "cumbia", "bachata", "latino"), ["latin-music"]),
    (("hip hop", "hip-hop", "rap", "rnb"), ["hip-hop"]),
    (("dnb", "drum and bass", "drum & bass"), ["drum-n-bass"]),
    (("trance",), ["trance"]),
    (("bass house",), ["bass-house"]),
    (("electro",), ["electro"]),
    (("hard", "hardstyle"), ["hard-dance"]),
    (("breaks",), ["breaks"]),
    (("garage", "grime"), ["bassline-garage-grime"]),
]

# Standard musical key -> Camelot wheel mapping (Major = B, Minor = A)
KEY_TO_CAMELOT: Dict[str, str] = {
    # Minor keys (A)
    "ab minor": "1A", "g# minor": "1A", "abm": "1A", "g#m": "1A",
    "eb minor": "2A", "d# minor": "2A", "ebm": "2A", "d#m": "2A",
    "bb minor": "3A", "a# minor": "3A", "bbm": "3A", "a#m": "3A",
    "f minor": "4A", "fm": "4A",
    "c minor": "5A", "cm": "5A",
    "g minor": "6A", "gm": "6A",
    "d minor": "7A", "dm": "7A",
    "a minor": "8A", "am": "8A",
    "e minor": "9A", "em": "9A",
    "b minor": "10A", "bm": "10A",
    "f# minor": "11A", "gb minor": "11A", "f#m": "11A", "gbm": "11A",
    "c# minor": "12A", "db minor": "12A", "c#m": "12A", "dbm": "12A",
    # Major keys (B)
    "b major": "1B", "b": "1B", "cb major": "1B",
    "f# major": "2B", "gb major": "2B", "f#": "2B", "gb": "2B",
    "db major": "3B", "c# major": "3B", "db": "3B", "c#": "3B",
    "ab major": "4B", "g# major": "4B", "ab": "4B", "g#": "4B",
    "eb major": "5B", "d# major": "5B", "eb": "5B", "d#": "5B",
    "bb major": "6B", "a# major": "6B", "bb": "6B", "a#": "6B",
    "f major": "7B", "f": "7B",
    "c major": "8B", "c": "8B",
    "g major": "9B", "g": "9B",
    "d major": "10B", "d": "10B",
    "a major": "11B", "a": "11B",
    "e major": "12B", "e": "12B",
}


def key_to_camelot(key_text: str, mode_hint: str = "") -> str:
    """Converts a musical key string (e.g. 'C♯/D♭', 'Am', 'F# minor') to Camelot notation."""
    if not key_text:
        return ""
    raw = html.unescape(key_text).strip()
    if re.match(r"^(?:1[0-2]|[1-9])[AB]$", raw.upper()):
        return raw.upper()
    norm = raw.replace("♯", "#").replace("♭", "b").strip()
    if "/" in norm:
        norm = norm.split("/")[0].strip()
    low = norm.lower()
    if mode_hint:
        m_low = mode_hint.lower().strip()
        if m_low in ("minor", "min", "m") and "minor" not in low and not low.endswith("m"):
            low = f"{low} minor"
        elif m_low in ("major", "maj") and "major" not in low and "minor" not in low:
            low = f"{low} major"
    return KEY_TO_CAMELOT.get(low, "")


def parse_duration_str(dur_str: str) -> int:
    if not dur_str:
        return 0
    parts = [int(p) for p in re.findall(r"\d+", str(dur_str))]
    if len(parts) == 2:
        return parts[0] * 60 + parts[1]
    if len(parts) == 3:
        return parts[0] * 3600 + parts[1] * 60 + parts[2]
    return 0


def format_duration(sec: int) -> str:
    if sec <= 0:
        return "--:--"
    m, s = divmod(int(sec), 60)
    h, m = divmod(m, 60)
    if h > 0:
        return f"{h}:{m:02d}:{s:02d}"
    return f"{m}:{s:02d}"


@dataclass
class ScrapedTrack:
    artist: str
    title: str
    source: str
    source_detail: str = ""
    bpm: float = 0.0
    key: str = ""
    camelot: str = ""
    duration: int = 0
    popularity: float = 0.0   # 0..100 normalized within source
    chart_rank: int = 0       # 1..100 if from a chart
    preview_url: str = ""
    thumbnail: str = ""
    tags: List[str] = field(default_factory=list)


def _clean_text(s: str) -> str:
    s = html.unescape(s or "")
    s = re.sub(r"\s+", " ", s).strip()
    return s


def _split_artist_title(raw: str) -> Tuple[str, str]:
    """Splits 'Artist - Title' cleanly, stripping leading track numbers, timestamps & trailing [Label]."""
    s = _clean_text(raw)
    # Remove leading bullets/numbers/timestamps: "# ", "01. ", "[12:34] ", "12:34 "
    s = re.sub(r"^\s*(?:[#*•]+|\d{1,3}[.)]|\[\d{1,2}:\d{2}(?::\d{2})?\]|\d{1,2}:\d{2}(?::\d{2})?)\s*", "", s)
    # Remove trailing [Label] or [Year]
    s = re.sub(r"\s*\[[^\]]{1,60}\]\s*$", "", s)
    s = s.strip(" -–—\t")
    for sep in (" - ", " – ", " — "):
        if sep in s:
            a, t = s.split(sep, 1)
            return a.strip(), t.strip()
    return "", s


# Era / retro keywords where contemporary Beatport/1001TL club charts should NOT override classic hits
RETRO_ERA_KEYWORDS = (
    "60s", "70s", "80s", "90s", "00s", "2000s",
    "annees 70", "années 70", "annees 80", "années 80", "annees 90", "années 90",
    "italo", "eurodance", "concierto", "discoteque", "discotheque",
    "old school", "oldschool", "retro", "rétro", "vintage", "classics", "classiques",
    "rock latino", "salsa", "bachata", "cumbia", "zouk", "kompa", "chanson",
)


def is_retro_or_classic_theme(theme: str) -> bool:
    low = (theme or "").lower()
    return any(k in low for k in RETRO_ERA_KEYWORDS)


def _match_slugs(theme: str, mapping: List[Tuple[Tuple[str, ...], List[str]]], max_slugs: int = 2) -> List[str]:
    low = f" {re.sub(r'[^a-z0-9&]+', ' ', (theme or '').lower()).strip()} "
    matched: List[str] = []
    for keywords, slugs in mapping:
        for kw in keywords:
            if f" {kw} " in low or kw in low:
                for sl in slugs:
                    if sl not in matched:
                        matched.append(sl)
                        if len(matched) >= max_slugs:
                            return matched
                break
    return matched


# ---------------------------------------------------------------------------
# 1. MixesDB Scraper (Real DJ Set Tracklists via MediaWiki API)
# ---------------------------------------------------------------------------
def scrape_mixesdb(theme: str, max_mixes: int = 6, timeout: float = 7.0) -> Tuple[List[ScrapedTrack], dict]:
    """Scrapes real DJ set tracklists from mixesdb.com matching the thematic keyword."""
    tracks: List[ScrapedTrack] = []
    meta = {"source": "MixesDB", "ok": False, "mixes": 0, "count": 0}
    try:
        r = requests.get(
            "https://www.mixesdb.com/w/api.php",
            params={
                "action": "query",
                "list": "search",
                "srsearch": theme,
                "srlimit": 12,
                "format": "json",
            },
            headers=DEFAULT_HEADERS,
            timeout=timeout,
        )
        if r.status_code != 200:
            return tracks, meta
        hits = r.json().get("query", {}).get("search", [])
        titles = [h.get("title", "") for h in hits if h.get("title")]
        if not titles:
            return tracks, meta

        # Fetch wikitext for up to 10 candidate mixes in one batched request
        r2 = requests.get(
            "https://www.mixesdb.com/w/api.php",
            params={
                "action": "query",
                "prop": "revisions",
                "rvprop": "content",
                "titles": "|".join(titles[:10]),
                "format": "json",
            },
            headers=DEFAULT_HEADERS,
            timeout=timeout,
        )
        if r2.status_code != 200:
            return tracks, meta
        pages = r2.json().get("query", {}).get("pages", {})
        mixes_used = 0
        for _, page in pages.items():
            if mixes_used >= max_mixes:
                break
            revs = page.get("revisions") or []
            if not revs:
                continue
            content = revs[0].get("*", "")
            mix_title = str(page.get("title") or "MixesDB Set")
            m = re.search(r"<list>(.*?)</list>", content, re.S)
            raw_lines = m.group(1).splitlines() if m else [
                ln for ln in content.splitlines() if ln.lstrip().startswith("#")
            ]
            mix_tracks = 0
            for idx, ln in enumerate(raw_lines):
                ln = ln.strip()
                if not ln or ln.startswith("<!--"):
                    continue
                artist, title = _split_artist_title(ln)
                if not artist or not title:
                    continue
                low_a = artist.lower()
                low_t = title.lower()
                if low_a in ("?", "id", "unknown", "tba") or low_t in ("?", "id", "unknown", "tba", "intro", "outro"):
                    continue
                if "???" in artist or "???" in title:
                    continue
                tracks.append(ScrapedTrack(
                    artist=artist,
                    title=title,
                    source="MixesDB",
                    source_detail=mix_title[:65],
                    popularity=max(45.0, 78.0 - idx * 0.8),
                    tags=["dj-set"],
                ))
                mix_tracks += 1
                if mix_tracks >= 20:
                    break
            if mix_tracks > 0:
                mixes_used += 1

        meta["ok"] = True
        meta["mixes"] = mixes_used
        meta["count"] = len(tracks)
    except Exception as exc:
        meta["error"] = str(exc)
    return tracks, meta


# ---------------------------------------------------------------------------
# 2. 1001Tracklists Scraper (Genre DJ Tracks & Weekly Club Charts)
# ---------------------------------------------------------------------------
def scrape_1001tracklists(theme: str, timeout: float = 7.0) -> Tuple[List[ScrapedTrack], dict]:
    """Scrapes 1001Tracklists genre track feeds (or weekly club charts if general/hits)."""
    tracks: List[ScrapedTrack] = []
    meta = {"source": "1001Tracklists", "ok": False, "pages": [], "count": 0}
    if is_retro_or_classic_theme(theme):
        return tracks, meta
    slugs = _match_slugs(theme, TL1001_GENRE_MAP, max_slugs=2)
    urls: List[Tuple[str, str]] = []
    for sl in slugs:
        urls.append((f"https://www.1001tracklists.com/genre/{sl}/index.html", f"1001TL {sl}"))
    if not urls and any(k in theme.lower() for k in ("club", "dj", "hit", "mix", "top", "chart", "party", "soiree", "soirée")):
        urls.append(("https://www.1001tracklists.com/charts/weekly/index.html", "1001TL Weekly Top"))
    if not urls:
        return tracks, meta

    try:
        for url, label in urls:
            r = requests.get(url, headers=DEFAULT_HEADERS, timeout=timeout)
            if r.status_code != 200:
                continue
            meta["pages"].append(label)
            seen_href = set()
            matches = re.findall(r'href="(/track/[^"]+)"[^>]*>(.*?)</a>', r.text, re.S)
            rank = 0
            for href, raw_inner in matches:
                if href in seen_href:
                    continue
                raw_name = _clean_text(re.sub(r"<[^>]+>", " ", raw_inner))
                if not raw_name or len(raw_name) > 150:
                    continue
                seen_href.add(href)
                artist, title = _split_artist_title(raw_name)
                if not artist or not title:
                    continue
                rank += 1
                tracks.append(ScrapedTrack(
                    artist=artist,
                    title=title,
                    source="1001Tracklists",
                    source_detail=label,
                    chart_rank=rank,
                    popularity=max(52.0, 86.0 - rank * 1.2),
                    tags=["club-chart"],
                ))
                if rank >= 25:
                    break
        meta["ok"] = len(meta["pages"]) > 0
        meta["count"] = len(tracks)
    except Exception as exc:
        meta["error"] = str(exc)
    return tracks, meta


# ---------------------------------------------------------------------------
# 3. RemixRotation Scraper (Aggregated Beatport & Traxsource Top 100 JSON)
# ---------------------------------------------------------------------------
def scrape_remixrotation(theme: str, timeout: float = 7.0) -> Tuple[List[ScrapedTrack], dict]:
    """Scrapes RemixRotation JSON feeds aggregating Beatport Top 100 & Traxsource Top 100."""
    tracks: List[ScrapedTrack] = []
    meta = {"source": "Beatport/Traxsource", "ok": False, "genres": [], "count": 0}
    if is_retro_or_classic_theme(theme):
        return tracks, meta
    slugs = _match_slugs(theme, REMIXROTATION_GENRE_MAP, max_slugs=2)
    if not slugs:
        return tracks, meta

    try:
        for slug in slugs:
            url = f"https://remixrotation.com/charts/tracks/{slug}-tracks.json"
            r = requests.get(url, headers=DEFAULT_HEADERS, timeout=timeout)
            if r.status_code != 200:
                continue
            data = r.json()
            raw_tracks = data.get("tracks") or []
            if not raw_tracks:
                continue
            meta["genres"].append(slug)

            # Parse numeric rank & sort best ranked (highest DJ hits) first
            parsed_rows = []
            for item in raw_tracks:
                title = _clean_text(str(item.get("name") or ""))
                info = _clean_text(str(item.get("info") or ""))
                parts = [p.strip() for p in info.split("•") if p.strip()]
                if not title or not parts:
                    continue
                artist = " & ".join(p.title() for p in parts[:2])
                rank_str = str(item.get("rank") or "")
                m_rank = re.search(r"(\d+)", rank_str)
                rk = int(m_rank.group(1)) if m_rank else 999
                count_charts = int(item.get("countInCharts") or 0)
                primary = _clean_text(str(item.get("primary") or ""))
                store = "Beatport/Traxsource"
                if "beatport" in primary.lower():
                    store = f"Beatport #{rk}" if rk < 999 else "Beatport Top 100"
                elif "traxsource" in primary.lower():
                    store = f"Traxsource #{rk}" if rk < 999 else "Traxsource Top 100"
                parsed_rows.append((rk, -count_charts, artist, title, store, str(item.get("tag") or slug)))

            parsed_rows.sort(key=lambda x: (x[0], x[1]))
            for rk, neg_cc, artist, title, store, subtag in parsed_rows[:25]:
                pop = max(50.0, 84.0 - (rk if rk < 100 else 65) * 0.40 + min(8.0, (-neg_cc) * 2.5))
                tracks.append(ScrapedTrack(
                    artist=artist,
                    title=title,
                    source="Beatport/Traxsource",
                    source_detail=store,
                    chart_rank=rk if rk < 999 else 0,
                    popularity=min(92.0, pop),
                    tags=[subtag.lower()] if subtag else [],
                ))
        meta["ok"] = len(meta["genres"]) > 0
        meta["count"] = len(tracks)
    except Exception as exc:
        meta["error"] = str(exc)
    return tracks, meta


# ---------------------------------------------------------------------------
# 4. Deezer Curated DJ Playlists & Real Hit Rank (api.deezer.com)
# ---------------------------------------------------------------------------
def scrape_deezer_playlists(theme: str, max_playlists: int = 5, timeout: float = 7.0) -> Tuple[List[ScrapedTrack], dict]:
    """
    Searches curated thematic playlists & top tracks on Deezer Public API.
    Provides real Hit popularity (`rank`), duration, artwork, and 30s audio preview URL.
    """
    tracks: List[ScrapedTrack] = []
    meta = {"source": "Deezer DJ Playlists", "ok": False, "playlists": 0, "count": 0}
    try:
        clean_theme = re.sub(r"\b\d{2,3}(?:\.\d+)?\s*bpm\b", "", theme, flags=re.I).strip() or theme
        playlist_ids: List[Tuple[int, str]] = []
        seen_pl = set()
        seen_pl_titles = set()

        # Search playlists with DJ/Hits/Mix variations (deduplicating cloned playlist titles)
        for q in (f"{clean_theme} hits", f"{clean_theme} dj mix", clean_theme):
            if len(playlist_ids) >= max_playlists:
                break
            r = requests.get(
                "https://api.deezer.com/search/playlist",
                params={"q": q, "limit": 10},
                headers=DEFAULT_HEADERS,
                timeout=timeout,
            )
            if r.status_code != 200:
                continue
            for pl in r.json().get("data") or []:
                pid = int(pl.get("id") or 0)
                nb = int(pl.get("nb_tracks") or 0)
                ptitle = _clean_text(str(pl.get("title") or ""))
                title_norm = re.sub(r"[^a-z0-9]+", " ", ptitle.lower()).strip()[:36]
                if pid and pid not in seen_pl and title_norm not in seen_pl_titles and nb >= 8:
                    seen_pl.add(pid)
                    seen_pl_titles.add(title_norm)
                    playlist_ids.append((pid, ptitle))
                    if len(playlist_ids) >= max_playlists:
                        break

        def _fetch_playlist(pid_title: Tuple[int, str]) -> List[ScrapedTrack]:
            pid, ptitle = pid_title
            out: List[ScrapedTrack] = []
            seen_in_pl = set()
            try:
                rp = requests.get(
                    f"https://api.deezer.com/playlist/{pid}/tracks",
                    params={"limit": 35},
                    headers=DEFAULT_HEADERS,
                    timeout=timeout,
                )
                if rp.status_code != 200:
                    return out
                for idx, tr in enumerate(rp.json().get("data") or []):
                    title = _clean_text(str(tr.get("title") or ""))
                    artist = _clean_text(str((tr.get("artist") or {}).get("name") or ""))
                    if not title or not artist:
                        continue
                    dedup_key = f"{artist.lower()}||{title.lower()}"
                    if dedup_key in seen_in_pl:
                        continue
                    seen_in_pl.add(dedup_key)
                    dur = int(tr.get("duration") or 0)
                    rank_raw = int(tr.get("rank") or 0)
                    # Deezer rank typically spans 100k..999k for big hits
                    pop = min(98.0, max(35.0, 22.0 + (rank_raw / 9500.0))) if rank_raw > 0 else max(45.0, 75.0 - idx)
                    album = tr.get("album") or {}
                    thumb = str(album.get("cover_medium") or album.get("cover_small") or album.get("cover") or "")
                    preview = str(tr.get("preview") or "")
                    out.append(ScrapedTrack(
                        artist=artist,
                        title=title,
                        source="Deezer DJ Playlists",
                        source_detail=ptitle[:55],
                        bpm=float(tr.get("bpm") or 0.0),
                        duration=dur,
                        popularity=pop,
                        preview_url=preview,
                        thumbnail=thumb,
                        tags=["hit-playlist"],
                    ))
            except Exception:
                pass
            return out

        if playlist_ids:
            with ThreadPoolExecutor(max_workers=min(5, len(playlist_ids))) as pool:
                for res_list in pool.map(_fetch_playlist, playlist_ids):
                    tracks.extend(res_list)

        # Also pull direct top tracks if playlists were sparse
        if len(tracks) < 12:
            rt = requests.get(
                "https://api.deezer.com/search/track",
                params={"q": clean_theme, "limit": 20},
                headers=DEFAULT_HEADERS,
                timeout=timeout,
            )
            if rt.status_code == 200:
                for tr in rt.json().get("data") or []:
                    title = _clean_text(str(tr.get("title") or ""))
                    artist = _clean_text(str((tr.get("artist") or {}).get("name") or ""))
                    if not title or not artist:
                        continue
                    rank_raw = int(tr.get("rank") or 0)
                    pop = min(100.0, max(30.0, rank_raw / 9500.0)) if rank_raw > 0 else 50.0
                    album = tr.get("album") or {}
                    tracks.append(ScrapedTrack(
                        artist=artist,
                        title=title,
                        source="Deezer Hits",
                        source_detail=f"Top {clean_theme}",
                        duration=int(tr.get("duration") or 0),
                        popularity=pop,
                        preview_url=str(tr.get("preview") or ""),
                        thumbnail=str(album.get("cover_medium") or album.get("cover_small") or ""),
                    ))

        meta["ok"] = True
        meta["playlists"] = len(playlist_ids)
        meta["count"] = len(tracks)
    except Exception as exc:
        meta["error"] = str(exc)
    return tracks, meta


# ---------------------------------------------------------------------------
# 5. Official Charts UK Dance Singles (officialcharts.com)
# ---------------------------------------------------------------------------
def scrape_official_dance_charts(theme: str, timeout: float = 7.0) -> Tuple[List[ScrapedTrack], dict]:
    """Scrapes UK Official Dance Singles Top 40 for club/dance/house/hits queries."""
    tracks: List[ScrapedTrack] = []
    meta = {"source": "Official Dance Charts", "ok": False, "count": 0}
    low = (theme or "").lower()
    if not any(k in low for k in ("dance", "club", "house", "hit", "chart", "top", "party", "soiree", "soirée", "electro", "uk")):
        return tracks, meta

    try:
        r = requests.get(
            "https://www.officialcharts.com/charts/dance-singles-chart/",
            headers=DEFAULT_HEADERS,
            timeout=timeout,
        )
        if r.status_code != 200:
            return tracks, meta
        songs = re.findall(r'class="chart-name[^"]*"[^>]*>(.*?)</a>', r.text, re.S)
        artists = re.findall(r'class="chart-artist[^"]*"[^>]*>(.*?)</a>', r.text, re.S)
        for idx, (s_raw, a_raw) in enumerate(zip(songs, artists), start=1):
            title = _clean_text(re.sub(r"<[^>]+>", "", s_raw)).title()
            artist = _clean_text(re.sub(r"<[^>]+>", "", a_raw)).title()
            if not title or not artist:
                continue
            tracks.append(ScrapedTrack(
                artist=artist,
                title=title,
                source="Official Dance Charts",
                source_detail=f"UK Dance #{idx}",
                chart_rank=idx,
                popularity=max(60.0, 96.0 - idx * 0.9),
                tags=["official-chart"],
            ))
            if idx >= 25:
                break
        meta["ok"] = len(tracks) > 0
        meta["count"] = len(tracks)
    except Exception as exc:
        meta["error"] = str(exc)
    return tracks, meta


# ---------------------------------------------------------------------------
# 6. SongBPM Enricher (Real BPM + Musical Key + Camelot with Local Cache)
# ---------------------------------------------------------------------------
class SongBPMEnricher:
    """Thread-safe SongBPM lookup with persistent disk cache (~/.cache/pixel_dj/songbpm_cache.json)."""

    def __init__(self, cache_path: Optional[str] = None):
        if cache_path is None:
            cache_dir = os.path.join(os.path.expanduser("~"), ".cache", "pixel_dj")
            os.makedirs(cache_dir, exist_ok=True)
            cache_path = os.path.join(cache_dir, "songbpm_cache.json")
        self.cache_path = cache_path
        self._lock = threading.Lock()
        self._cache: Dict[str, dict] = {}
        self._dirty = False
        self._load_cache()

    def _load_cache(self) -> None:
        try:
            if os.path.isfile(self.cache_path):
                with open(self.cache_path, "r", encoding="utf-8") as f:
                    data = json.load(f)
                if isinstance(data, dict):
                    self._cache = data
        except Exception:
            self._cache = {}

    def save_cache(self) -> None:
        with self._lock:
            if not self._dirty:
                return
            try:
                os.makedirs(os.path.dirname(os.path.abspath(self.cache_path)), exist_ok=True)
                tmp = self.cache_path + ".tmp"
                with open(tmp, "w", encoding="utf-8") as f:
                    json.dump(self._cache, f, ensure_ascii=False)
                os.replace(tmp, self.cache_path)
                self._dirty = False
            except Exception:
                pass

    @staticmethod
    def _strip_accents(text: str) -> str:
        return "".join(
            c for c in unicodedata.normalize("NFKD", text or "")
            if not unicodedata.combining(c)
        )

    @classmethod
    def _norm_key(cls, artist: str, title: str) -> str:
        base = cls._strip_accents(f"{artist} {title}").lower()
        base = re.sub(r"\([^)]*\)|\[[^\]]*\]", " ", base)
        base = re.sub(r"[^a-z0-9]+", " ", base).strip()
        return base

    def lookup(self, artist: str, title: str, timeout: float = 6.0) -> dict:
        """Returns {'bpm': float, 'key': str, 'camelot': str, 'duration': int}."""
        ckey = self._norm_key(artist, title)
        if not ckey:
            return {"bpm": 0.0, "key": "", "camelot": "", "duration": 0}

        with self._lock:
            cached = self._cache.get(ckey)
            if cached and float(cached.get("bpm") or 0.0) > 0 and (time.time() - cached.get("ts", 0)) < 30 * 86400:
                return cached

        # Clean query: strip accents, "(Extended Mix)", "(Remix)" etc. for best SongBPM match
        clean_title = re.sub(r"\([^)]*\)|\[[^\]]*\]", " ", self._strip_accents(title or ""))
        clean_artist = re.sub(r"\b(?:feat\.?|ft\.?|vs\.?|x)\b.*", "", self._strip_accents(artist or ""), flags=re.I)
        query = re.sub(r"\s+", " ", f"{clean_artist} {clean_title}").strip()
        if not query:
            return {"bpm": 0.0, "key": "", "camelot": "", "duration": 0}

        result = {"bpm": 0.0, "key": "", "camelot": "", "duration": 0, "ts": time.time()}
        try:
            r = requests.post(
                "https://songbpm.com/searches",
                data={"query": query},
                headers=DEFAULT_HEADERS,
                timeout=timeout,
                allow_redirects=True,
            )
            if r.status_code == 200:
                r.encoding = "utf-8"
                txt = re.sub(r"<script[^>]*>.*?</script>", " ", r.text, flags=re.S)
                txt = re.sub(r"<style[^>]*>.*?</style>", " ", txt, flags=re.S)
                links = re.findall(r'<a[^>]+href="(/@[^"]+)"[^>]*>(.*?)</a>', txt, re.S)

                target_tokens = set(re.findall(r"[a-z0-9]{2,}", ckey))
                best_score = -1.0
                best_parsed = None
                for _, inner in links[:6]:
                    parts = [_clean_text(p) for p in re.split(r"<[^>]+>", inner) if _clean_text(p)]
                    if len(parts) < 4:
                        continue
                    cand_artist = parts[0]
                    cand_title = parts[1]
                    bpm_val = 0.0
                    key_val = ""
                    dur_val = 0
                    for i, p in enumerate(parts):
                        pl = p.lower()
                        if pl == "bpm" and i + 1 < len(parts):
                            m_b = re.search(r"(\d{2,3}(?:\.\d+)?)", parts[i + 1])
                            if m_b:
                                v = float(m_b.group(1))
                                if 55.0 <= v <= 210.0:
                                    bpm_val = v
                        elif pl == "key" and i + 1 < len(parts):
                            key_val = parts[i + 1]
                        elif pl == "duration" and i + 1 < len(parts):
                            dur_val = parse_duration_str(parts[i + 1])
                    if bpm_val <= 0:
                        continue
                    cand_norm = self._strip_accents(f"{cand_artist} {cand_title}").lower()
                    cand_tokens = set(re.findall(r"[a-z0-9]{2,}", cand_norm))
                    overlap = len(target_tokens & cand_tokens) / max(1, len(target_tokens))
                    if overlap > best_score:
                        best_score = overlap
                        best_parsed = (bpm_val, key_val, dur_val)

                if best_parsed and best_score >= 0.30:
                    bpm_val, key_val, dur_val = best_parsed
                    result["bpm"] = bpm_val
                    result["key"] = key_val
                    result["camelot"] = key_to_camelot(key_val)
                    result["duration"] = dur_val
        except Exception:
            pass

        if result["bpm"] > 0:
            with self._lock:
                self._cache[ckey] = result
                self._dirty = True
        return result

    def enrich_batch(self, items: List[dict], max_workers: int = 6) -> None:
        """Enriches a list of candidate track dicts in parallel with BPM & Camelot key."""
        to_lookup = [it for it in items if float(it.get("bpm") or 0.0) <= 0.0]
        if not to_lookup:
            return
        with ThreadPoolExecutor(max_workers=min(max_workers, len(to_lookup))) as pool:
            futs = {pool.submit(self.lookup, it["artist"], it["title"]): it for it in to_lookup}
            for fut in as_completed(futs):
                it = futs[fut]
                try:
                    info = fut.result()
                    if info.get("bpm", 0.0) > 0:
                        it["bpm"] = round(float(info["bpm"]), 1)
                        if info.get("key") and not it.get("key"):
                            it["key"] = info["key"]
                        if info.get("camelot") and not it.get("camelot"):
                            it["camelot"] = info["camelot"]
                        if info.get("duration", 0) > 0 and not it.get("duration"):
                            it["duration"] = int(info["duration"])
                            it["duration_str"] = format_duration(it["duration"])
                except Exception:
                    pass
        self.save_cache()


# ---------------------------------------------------------------------------
# 7. Preview & Artwork Enricher (iTunes + Deezer fast parallel lookup)
# ---------------------------------------------------------------------------
class PreviewEnricher:
    """Enriches tracks lacking preview_url / thumbnail using iTunes (permanent URLs) & Deezer."""

    def __init__(self, cache_path: Optional[str] = None):
        if cache_path is None:
            cache_dir = os.path.join(os.path.expanduser("~"), ".cache", "pixel_dj")
            os.makedirs(cache_dir, exist_ok=True)
            cache_path = os.path.join(cache_dir, "preview_cache.json")
        self.cache_path = cache_path
        self._lock = threading.Lock()
        self._cache: Dict[str, dict] = {}
        self._dirty = False
        self._load_cache()

    def _load_cache(self) -> None:
        try:
            if os.path.isfile(self.cache_path):
                with open(self.cache_path, "r", encoding="utf-8") as f:
                    data = json.load(f)
                if isinstance(data, dict):
                    self._cache = data
        except Exception:
            self._cache = {}

    def save_cache(self) -> None:
        with self._lock:
            if not self._dirty:
                return
            try:
                os.makedirs(os.path.dirname(os.path.abspath(self.cache_path)), exist_ok=True)
                tmp = self.cache_path + ".tmp"
                with open(tmp, "w", encoding="utf-8") as f:
                    json.dump(self._cache, f, ensure_ascii=False)
                os.replace(tmp, self.cache_path)
                self._dirty = False
            except Exception:
                pass

    def lookup(self, artist: str, title: str, timeout: float = 4.0) -> dict:
        ckey = SongBPMEnricher._norm_key(artist, title)
        if not ckey:
            return {}
        now = time.time()
        with self._lock:
            cached = self._cache.get(ckey)
            if cached and cached.get("preview_url"):
                ttl = 30 * 86400 if cached.get("provider") == "itunes" else 900
                if (now - cached.get("ts", 0)) < ttl:
                    return cached

        clean_title = re.sub(r"\([^)]*\)|\[[^\]]*\]", " ", SongBPMEnricher._strip_accents(title or ""))
        clean_artist = re.sub(r"\b(?:feat\.?|ft\.?|vs\.?|&|x)\b.*", "", SongBPMEnricher._strip_accents(artist or ""), flags=re.I)
        query = re.sub(r"\s+", " ", f"{clean_artist} {clean_title}").strip()
        if not query:
            return {}

        out = {"preview_url": "", "thumbnail": "", "provider": "", "ts": now}
        # 1. Try iTunes Search API first (fast, non-expiring 30s M4A preview + artwork)
        try:
            r = requests.get(
                "https://itunes.apple.com/search",
                params={"term": query, "entity": "song", "limit": 2},
                headers=DEFAULT_HEADERS,
                timeout=timeout,
            )
            if r.status_code == 200:
                results = r.json().get("results") or []
                for item in results:
                    prev = str(item.get("previewUrl") or "").strip()
                    if prev:
                        out["preview_url"] = prev
                        out["thumbnail"] = str(item.get("artworkUrl100") or item.get("artworkUrl60") or "").strip()
                        out["provider"] = "itunes"
                        break
        except Exception:
            pass

        # 2. Fallback to Deezer Search API (30s MP3 preview + cover)
        if not out["preview_url"]:
            try:
                r2 = requests.get(
                    "https://api.deezer.com/search/track",
                    params={"q": query, "limit": 2},
                    headers=DEFAULT_HEADERS,
                    timeout=timeout,
                )
                if r2.status_code == 200:
                    for item in r2.json().get("data") or []:
                        prev = str(item.get("preview") or "").strip()
                        if prev:
                            album = item.get("album") or {}
                            out["preview_url"] = prev
                            out["thumbnail"] = str(album.get("cover_medium") or album.get("cover_small") or "").strip()
                            out["provider"] = "deezer"
                            break
            except Exception:
                pass

        if out["preview_url"]:
            with self._lock:
                self._cache[ckey] = out
                self._dirty = True
        return out

    def enrich_batch(self, items: List[dict], max_workers: int = 8) -> None:
        to_lookup = [it for it in items if not it.get("preview_url")]
        if not to_lookup:
            return
        with ThreadPoolExecutor(max_workers=min(max_workers, len(to_lookup))) as pool:
            futs = {pool.submit(self.lookup, it["artist"], it["title"]): it for it in to_lookup}
            for fut in as_completed(futs):
                it = futs[fut]
                try:
                    info = fut.result()
                    if info.get("preview_url"):
                        it["preview_url"] = info["preview_url"]
                    if info.get("thumbnail") and not it.get("thumbnail"):
                        it["thumbnail"] = info["thumbnail"]
                except Exception:
                    pass
        self.save_cache()

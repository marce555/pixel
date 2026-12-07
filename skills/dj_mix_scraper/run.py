#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Pixel DJ Studio — Advanced Thematic DJ Track Discovery & Web Scraper Skill.

Scrapes specialized DJ / mixing / chart / BPM websites in parallel, deduplicates
tracks, enriches real BPM & Camelot keys via SongBPM, scores Hit consensus and
BPM/harmonic mixability, and outputs a clean curated list ready for Hi-Fi yt-dlp
download (FLAC / MP3 320 kbps).

Usage:
  python3 run.py discover '{"theme":"Italo Disco 80s","target_bpm":120,"tolerance":5.0,"camelot":"8A","strict_bpm":false,"limit":25}'
  python3 run.py "French Touch House 124 bpm"
"""

from __future__ import annotations

import json
import math
import os
import re
import sys
import time
import unicodedata
from concurrent.futures import ThreadPoolExecutor, as_completed
from typing import Dict, List, Optional, Tuple

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

from scrapers import (
    PreviewEnricher,
    ScrapedTrack,
    SongBPMEnricher,
    format_duration,
    scrape_1001tracklists,
    scrape_deezer_playlists,
    scrape_mixesdb,
    scrape_official_dance_charts,
    scrape_remixrotation,
)

# Reject non-mixable tracks (karaoke, covers, long continuous sets, spoken tracks)
REJECT_KEYWORDS = (
    "karaoke",
    "karaoké",
    "tribute to",
    "made famous by",
    "in the style of",
    "lullaby",
    "piano version",
    "acoustic cover",
    "guitar cover",
    "drum cover",
    "8-bit",
    "ringtone",
    "megamix",
    "nonstop",
    "continuous mix",
    "full album",
    "dj mix)",
    "interview",
    "podcast",
    "commentary",
    "slowed + reverb",
    "nightcore",
)

# Thematic query expansion for specialty/regional DJ styles so web scrapers hit rich catalogs
THEME_EXPANSIONS: Dict[str, str] = {
    "concierto discoteque": "80s disco funk dance classics extended",
    "discoteque 80s": "80s disco funk dance classics",
    "discotheque 80s": "80s disco funk dance classics",
    "french touch": "french house french touch",
    "rock latino": "rock en espanol 80s 90s hits",
}


def strip_accents(text: str) -> str:
    return "".join(
        c for c in unicodedata.normalize("NFKD", text or "")
        if not unicodedata.combining(c)
    )


def extract_bpm_from_text(text: str) -> float:
    m = re.search(r"\b(\d{2,3}(?:\.\d+)?)\s*bpm\b", text or "", re.I)
    if m:
        val = float(m.group(1))
        if 60.0 <= val <= 200.0:
            return val
    return 0.0


def extract_camelot_from_text(text: str) -> str:
    m = re.search(r"\b(1[0-2]|[1-9])([AB])\b", text or "", re.I)
    if m:
        return f"{m.group(1)}{m.group(2).upper()}"
    return ""


def _canonical_track_key(artist: str, title: str) -> str:
    a = strip_accents(artist).lower()
    t = strip_accents(title).lower()
    # Strip featuring clauses from artist for merging
    a = re.sub(r"\b(?:feat\.?|ft\.?|featuring|with|vs\.?|&|and)\b.*", "", a)
    # Strip remaster / version / edit brackets from title for deduplication
    t = re.sub(r"\([^)]*\)|\[[^\]]*\]", " ", t)
    t = re.sub(r"\b(?:remaster(?:ed)?|radio edit|single version|album version|original mix|extended mix|club mix|12 inch|7 inch|\d{4})\b", " ", t)
    a = re.sub(r"[^a-z0-9]+", " ", a).strip()
    t = re.sub(r"[^a-z0-9]+", " ", t).strip()
    if not a or not t:
        return ""
    return f"{a}||{t}"


def _is_rejected_track(artist: str, title: str, duration: int = 0) -> bool:
    low = f"{artist} {title}".lower()
    if any(bad in low for bad in REJECT_KEYWORDS):
        return True
    if duration > 0 and not (95 <= duration <= 660):
        return True
    if len(artist.strip()) < 2 or len(title.strip()) < 2:
        return True
    return False


def _is_dj_extended_version(title: str) -> bool:
    low = (title or "").lower()
    return any(k in low for k in ("extended", "club mix", "12 inch", "12\"", "dub mix", "remix", "rework", "edit"))


def evaluate_bpm_compatibility(track_bpm: float, ref_bpm: float, tolerance: float) -> Tuple[str, float]:
    """
    Returns (status, delta_bpm) comparing track_bpm against ref_bpm (with half/double-time awareness).
    status in {'exact', 'compatible', 'stretch', 'incompatible', 'unknown'}.
    """
    if track_bpm <= 0.0 or ref_bpm <= 0.0:
        return "unknown", 999.0
    diffs = [
        abs(track_bpm - ref_bpm),
        abs(track_bpm * 2.0 - ref_bpm),
        abs(track_bpm / 2.0 - ref_bpm),
    ]
    best = min(diffs)
    exact_lim = min(2.5, max(1.5, tolerance * 0.55))
    if best <= exact_lim:
        return "exact", round(best, 1)
    if best <= tolerance:
        return "compatible", round(best, 1)
    if best <= tolerance * 1.65:
        return "stretch", round(best, 1)
    return "incompatible", round(best, 1)


def evaluate_camelot_compatibility(track_cam: str, ref_cam: str) -> Tuple[str, float]:
    """
    Computes Camelot harmonic mixing compatibility.
    Returns (status, bonus_points) where status in {'exact', 'harmonic', 'energy', 'neutral', 'unknown'}.
    """
    m1 = re.match(r"^(1[0-2]|[1-9])([AB])$", (track_cam or "").strip().upper())
    m2 = re.match(r"^(1[0-2]|[1-9])([AB])$", (ref_cam or "").strip().upper())
    if not m1 or not m2:
        return "unknown", 0.0
    n1, l1 = int(m1.group(1)), m1.group(2)
    n2, l2 = int(m2.group(1)), m2.group(2)
    if n1 == n2 and l1 == l2:
        return "exact", 14.0
    if n1 == n2 and l1 != l2:
        return "harmonic", 10.0  # Relative Major/Minor
    diff = (n1 - n2) % 12
    if l1 == l2 and diff in (1, 11):
        return "harmonic", 12.0  # Adjacent ±1 on Camelot wheel
    if l1 == l2 and diff == 2:
        return "energy", 6.0     # +2 energy boost
    return "neutral", 0.0


def find_dominant_bpm(items: List[dict], tolerance: float = 5.0) -> float:
    """Finds the weighted dominant BPM cluster among enriched tracks."""
    bpms = [(float(it["bpm"]), float(it.get("base_hit_score", 50.0))) for it in items if float(it.get("bpm") or 0.0) >= 65.0]
    if not bpms:
        return 0.0
    best_center = bpms[0][0]
    best_weight = -1.0
    for cand_bpm, _ in bpms:
        weight = 0.0
        weighted_sum = 0.0
        for b, sc in bpms:
            if abs(b - cand_bpm) <= tolerance:
                w = max(10.0, sc)
                weight += w
                weighted_sum += b * w
        if weight > best_weight:
            best_weight = weight
            best_center = weighted_sum / weight if weight > 0 else cand_bpm
    return round(best_center, 1)


def _expand_theme_for_search(theme: str) -> str:
    clean = re.sub(r"\b\d{2,3}(?:\.\d+)?\s*bpm\b", "", theme or "", flags=re.I).strip()
    low = strip_accents(clean).lower()
    for key, expanded in THEME_EXPANSIONS.items():
        if key in low:
            return expanded
    return clean or theme


def discover_thematic_hits(
    theme: str,
    target_bpm: float = 0.0,
    tolerance: float = 5.0,
    target_camelot: str = "",
    strict_bpm: bool = False,
    limit: int = 25,
    enrich_bpm: bool = True,
    enricher: Optional[SongBPMEnricher] = None,
) -> dict:
    """
    Full thematic DJ Hit discovery pipeline:
      1. Scrape specialized DJ & mixing websites in parallel
      2. Deduplicate & merge cross-source consensus
      3. Enrich BPM + Camelot Key via SongBPM
      4. Score & filter Hits by mixability (BPM + Camelot + DJ consensus + chart rank)
    """
    t0 = time.time()
    raw_theme = (theme or "").strip()
    if not raw_theme:
        return {"status": "error", "error": "Mot-clé thématique manquant"}

    if target_bpm <= 0.0:
        target_bpm = extract_bpm_from_text(raw_theme)
    if not target_camelot:
        target_camelot = extract_camelot_from_text(raw_theme)
    tolerance = max(1.0, min(15.0, float(tolerance or 5.0)))
    limit = max(5, min(50, int(limit or 25)))

    search_theme = _expand_theme_for_search(raw_theme)

    # 1. Parallel multi-source scraping across specialized DJ / mixing websites
    all_raw: List[ScrapedTrack] = []
    sources_stats: List[dict] = []

    scraper_jobs = [
        ("Deezer DJ Playlists", lambda: scrape_deezer_playlists(search_theme, max_playlists=5)),
        ("MixesDB", lambda: scrape_mixesdb(search_theme, max_mixes=6)),
        ("Beatport/Traxsource", lambda: scrape_remixrotation(raw_theme + " " + search_theme)),
        ("1001Tracklists", lambda: scrape_1001tracklists(raw_theme + " " + search_theme)),
        ("Official Dance Charts", lambda: scrape_official_dance_charts(raw_theme)),
    ]

    with ThreadPoolExecutor(max_workers=len(scraper_jobs)) as pool:
        futs = {pool.submit(fn): name for name, fn in scraper_jobs}
        for fut in as_completed(futs):
            try:
                tr_list, meta = fut.result()
                all_raw.extend(tr_list)
                sources_stats.append(meta)
            except Exception as exc:
                sources_stats.append({"source": futs[fut], "ok": False, "count": 0, "error": str(exc)})

    # 2. Deduplicate & merge consensus across specialized sites
    merged: Dict[str, dict] = {}
    for tr in all_raw:
        if _is_rejected_track(tr.artist, tr.title, tr.duration):
            continue
        ckey = _canonical_track_key(tr.artist, tr.title)
        if not ckey:
            continue
        existing = merged.get(ckey)
        if existing is None:
            merged[ckey] = {
                "artist": tr.artist,
                "title": tr.title,
                "bpm": round(float(tr.bpm), 1) if tr.bpm > 0 else 0.0,
                "key": tr.key,
                "camelot": tr.camelot,
                "duration": int(tr.duration or 0),
                "duration_str": format_duration(tr.duration),
                "popularity": float(tr.popularity or 0.0),
                "best_rank": int(tr.chart_rank or 0),
                "occurrences": 1,
                "sources": [tr.source],
                "source_details": [tr.source_detail] if tr.source_detail else [],
                "preview_url": tr.preview_url,
                "thumbnail": tr.thumbnail,
                "tags": list(tr.tags),
            }
        else:
            existing["occurrences"] += 1
            if tr.source not in existing["sources"]:
                existing["sources"].append(tr.source)
            if tr.source_detail and tr.source_detail not in existing["source_details"] and len(existing["source_details"]) < 4:
                existing["source_details"].append(tr.source_detail)
            if tr.popularity > existing["popularity"]:
                existing["popularity"] = float(tr.popularity)
            if tr.chart_rank > 0 and (existing["best_rank"] == 0 or tr.chart_rank < existing["best_rank"]):
                existing["best_rank"] = tr.chart_rank
            if tr.bpm > 0 and existing["bpm"] <= 0:
                existing["bpm"] = round(float(tr.bpm), 1)
            if tr.key and not existing["key"]:
                existing["key"] = tr.key
            if tr.camelot and not existing["camelot"]:
                existing["camelot"] = tr.camelot
            if tr.duration > 0 and existing["duration"] <= 0:
                existing["duration"] = int(tr.duration)
                existing["duration_str"] = format_duration(tr.duration)
            if tr.preview_url and not existing["preview_url"]:
                existing["preview_url"] = tr.preview_url
            if tr.thumbnail and not existing["thumbnail"]:
                existing["thumbnail"] = tr.thumbnail
            # Prefer Extended / Club Mix title if available for DJ mixing
            if _is_dj_extended_version(tr.title) and not _is_dj_extended_version(existing["title"]):
                existing["title"] = tr.title

    # Compute initial Hit score before BPM enrichment to pick top candidates to enrich
    candidates: List[dict] = list(merged.values())
    for it in candidates:
        src_count = len(it["sources"])
        occ = it["occurrences"]
        pop = it["popularity"]
        chart_bonus = 0.0
        if it["best_rank"] > 0:
            chart_bonus = max(4.0, 18.0 - it["best_rank"] * 0.25)
        dj_site_bonus = 0.0
        if any(s in ("MixesDB", "1001Tracklists", "Beatport/Traxsource") for s in it["sources"]):
            dj_site_bonus += 8.0
        if "Deezer DJ Playlists" in it["sources"] and pop >= 55.0:
            dj_site_bonus += 5.0
        ext_bonus = 4.0 if _is_dj_extended_version(it["title"]) else 0.0
        # Cross-source & cross-playlist consensus is the strongest signal of a genuine DJ Hit
        consensus_bonus = min(28.0, (src_count - 1) * 14.0 + min(5, occ - 1) * 4.5)
        base_score = min(100.0, pop * 0.62 + consensus_bonus + chart_bonus + dj_site_bonus + ext_bonus)
        it["base_hit_score"] = round(base_score, 1)

    candidates.sort(key=lambda x: (-x["base_hit_score"], -x["occurrences"], -x["popularity"]))

    # Keep a balanced pool across active sources so no single site crowds out others
    enrich_pool_size = min(len(candidates), max(limit + 8, 28))
    by_primary_src: Dict[str, List[dict]] = {}
    for c in candidates:
        primary_src = c["sources"][0] if c["sources"] else "other"
        by_primary_src.setdefault(primary_src, []).append(c)

    pool_to_enrich: List[dict] = []
    seen_ids = set()
    # First include all multi-source consensus hits
    for c in candidates:
        if len(c["sources"]) >= 2 or c["occurrences"] >= 2:
            if id(c) not in seen_ids:
                seen_ids.add(id(c))
                pool_to_enrich.append(c)
                if len(pool_to_enrich) >= enrich_pool_size:
                    break
    # Round-robin across sources for balanced representation
    src_lists = list(by_primary_src.values())
    idx_rr = 0
    while len(pool_to_enrich) < enrich_pool_size and src_lists:
        progressed = False
        for sl in src_lists:
            if idx_rr < len(sl):
                c = sl[idx_rr]
                if id(c) not in seen_ids:
                    seen_ids.add(id(c))
                    pool_to_enrich.append(c)
                    progressed = True
                    if len(pool_to_enrich) >= enrich_pool_size:
                        break
        if not progressed:
            break
        idx_rr += 1

    # 3. Parallel BPM & Camelot Key enrichment via SongBPM (cached on disk!)
    if enrich_bpm and pool_to_enrich:
        bpm_engine = enricher or SongBPMEnricher()
        bpm_engine.enrich_batch(pool_to_enrich, max_workers=6)
        sources_stats.append({
            "source": "SongBPM",
            "ok": True,
            "count": sum(1 for x in pool_to_enrich if float(x.get("bpm") or 0.0) > 0),
        })

    # 4. Determine reference BPM (user's target_bpm or auto-detected dominant BPM cluster)
    dominant_bpm = find_dominant_bpm(pool_to_enrich, tolerance=tolerance)
    ref_bpm = target_bpm if target_bpm > 0.0 else dominant_bpm

    # 5. Compute final BPM + Camelot compatibility & composite Hit + Mixability score
    final_list: List[dict] = []
    for it in pool_to_enrich:
        bpm_val = float(it.get("bpm") or 0.0)
        bpm_status, bpm_delta = evaluate_bpm_compatibility(bpm_val, ref_bpm, tolerance)
        harm_status, harm_bonus = evaluate_camelot_compatibility(it.get("camelot", ""), target_camelot)

        if strict_bpm and target_bpm > 0.0 and bpm_status not in ("exact", "compatible"):
            continue

        bpm_adjust = 0.0
        if target_bpm > 0.0:
            if bpm_status == "exact":
                bpm_adjust = 16.0
            elif bpm_status == "compatible":
                bpm_adjust = 10.0
            elif bpm_status == "stretch":
                bpm_adjust = -4.0
            elif bpm_status == "incompatible":
                bpm_adjust = -28.0
            else:
                bpm_adjust = -12.0
        elif dominant_bpm > 0.0:
            if bpm_status in ("exact", "compatible"):
                bpm_adjust = 8.0
            elif bpm_status == "incompatible":
                bpm_adjust = -6.0

        final_score = max(10, min(99, int(round(it["base_hit_score"] + bpm_adjust + harm_bonus * 0.7))))
        display_title = f"{it['artist']} - {it['title']}"
        # Craft optimal yt-dlp query (keeps Remix/Extended if present, else clean Artist - Title)
        yt_query = display_title

        final_list.append({
            "artist": it["artist"],
            "title": it["title"],
            "display_title": display_title,
            "yt_query": yt_query,
            "bpm": bpm_val,
            "key": it.get("key", ""),
            "camelot": it.get("camelot", ""),
            "duration": it.get("duration", 0),
            "duration_str": it.get("duration_str", "--:--"),
            "hit_score": final_score,
            "occurrences": it["occurrences"],
            "best_rank": it["best_rank"],
            "bpm_compat": bpm_status,
            "bpm_delta": bpm_delta if bpm_delta < 900 else None,
            "harmonic_compat": harm_status,
            "sources": it["sources"],
            "source_details": it["source_details"],
            "preview_url": it.get("preview_url", ""),
            "thumbnail": it.get("thumbnail", ""),
        })

    # If strict_bpm filtered everything out, fall back gracefully with warning note
    strict_fallback = False
    if strict_bpm and target_bpm > 0.0 and not final_list and pool_to_enrich:
        strict_fallback = True
        for it in pool_to_enrich[:limit]:
            bpm_val = float(it.get("bpm") or 0.0)
            bpm_status, bpm_delta = evaluate_bpm_compatibility(bpm_val, ref_bpm, tolerance)
            harm_status, _ = evaluate_camelot_compatibility(it.get("camelot", ""), target_camelot)
            display_title = f"{it['artist']} - {it['title']}"
            final_list.append({
                "artist": it["artist"],
                "title": it["title"],
                "display_title": display_title,
                "yt_query": display_title,
                "bpm": bpm_val,
                "key": it.get("key", ""),
                "camelot": it.get("camelot", ""),
                "duration": it.get("duration", 0),
                "duration_str": it.get("duration_str", "--:--"),
                "hit_score": int(round(it["base_hit_score"])),
                "occurrences": it["occurrences"],
                "best_rank": it["best_rank"],
                "bpm_compat": bpm_status,
                "bpm_delta": bpm_delta if bpm_delta < 900 else None,
                "harmonic_compat": harm_status,
                "sources": it["sources"],
                "source_details": it["source_details"],
                "preview_url": it.get("preview_url", ""),
                "thumbnail": it.get("thumbnail", ""),
            })

    compat_order = {"exact": 0, "compatible": 1, "stretch": 2, "unknown": 3, "incompatible": 4}
    if target_bpm > 0.0:
        final_list.sort(key=lambda x: (compat_order.get(x["bpm_compat"], 3), -x["hit_score"], -x["occurrences"]))
    else:
        final_list.sort(key=lambda x: (-x["hit_score"], compat_order.get(x["bpm_compat"], 3), -x["occurrences"]))

    final_list = final_list[:limit]
    # Enrich remaining tracks without 30s preview or cover art via iTunes/Deezer in parallel
    if enrich_bpm and final_list:
        PreviewEnricher().enrich_batch(final_list, max_workers=8)

    compat_count = sum(1 for x in final_list if x["bpm_compat"] in ("exact", "compatible"))
    active_sources = [s["source"] for s in sources_stats if s.get("ok") and s.get("count", 0) > 0]

    return {
        "status": "ok",
        "theme": raw_theme,
        "search_theme": search_theme,
        "target_bpm": target_bpm,
        "dominant_bpm": dominant_bpm,
        "reference_bpm": ref_bpm,
        "tolerance": tolerance,
        "target_camelot": target_camelot,
        "strict_bpm": strict_bpm,
        "strict_fallback": strict_fallback,
        "compatible_count": compat_count,
        "total_scraped": len(all_raw),
        "total_unique": len(candidates),
        "sources_active": active_sources,
        "sources_stats": sources_stats,
        "elapsed_sec": round(time.time() - t0, 2),
        "tracks": final_list,
    }


def _format_human_summary(res: dict) -> str:
    if res.get("status") != "ok":
        return f"Erreur recherche thématique DJ : {res.get('error', 'inconnue')}"
    tracks = res.get("tracks") or []
    sources = ", ".join(res.get("sources_active") or []) or "aucune"
    ref_bpm = res.get("reference_bpm") or 0
    header = (
        f"🔥 Idées de Mix & Hits pour « {res.get('theme')} » "
        f"({len(tracks)} titres, tempo de référence ~{ref_bpm} BPM, sources : {sources}) :\n"
    )
    lines = [header]
    for idx, t in enumerate(tracks[:15], start=1):
        bpm_txt = f"{t['bpm']:.0f} BPM" if t.get("bpm") else "BPM ?"
        cam_txt = f" • {t['camelot']}" if t.get("camelot") else ""
        src_txt = ", ".join(t.get("sources") or [])
        lines.append(f"{idx}. {t['display_title']} [{bpm_txt}{cam_txt} | Score {t['hit_score']}/100 | {src_txt}]")
    return "\n".join(lines)


def main():
    # Mode 1: structured JSON CLI -> run.py discover '{"theme":...}'
    if len(sys.argv) >= 3 and sys.argv[1].strip().lower() == "discover":
        try:
            cfg = json.loads(sys.argv[2])
        except Exception as exc:
            print(json.dumps({"status": "error", "error": f"JSON invalide: {exc}"}))
            sys.exit(1)
        res = discover_thematic_hits(
            theme=str(cfg.get("theme") or cfg.get("query") or "").strip(),
            target_bpm=float(cfg.get("target_bpm") or 0.0),
            tolerance=float(cfg.get("tolerance") or 5.0),
            target_camelot=str(cfg.get("camelot") or "").strip(),
            strict_bpm=bool(cfg.get("strict_bpm", False)),
            limit=int(cfg.get("limit") or 25),
            enrich_bpm=bool(cfg.get("enrich_bpm", True)),
        )
        print(json.dumps(res, ensure_ascii=False))
        return

    # Mode 2: conversational Pixel SkillManager invocation -> run.py "Italo Disco 120 bpm"
    query = " ".join(sys.argv[1:]).strip()
    if not query:
        print("Indique un mot-clé thématique musical (ex: Italo Disco 80s 120 BPM, French Touch, Afro House).")
        sys.exit(1)
    if query.startswith("--json "):
        q_clean = query[len("--json "):].strip()
        res = discover_thematic_hits(theme=q_clean, limit=25)
        print(json.dumps(res, ensure_ascii=False))
        return

    res = discover_thematic_hits(theme=query, limit=20)
    print(_format_human_summary(res))


if __name__ == "__main__":
    main()

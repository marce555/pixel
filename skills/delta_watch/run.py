#!/usr/bin/env python3
"""
delta_watch — Veille différentielle persistante multi-sources pour Pixel.

Principe : maintenir un état local persistant (state.json) des identifiants déjà vus
et des derniers points de séries chiffrées, afin de ne remonter QUE les deltas réels
("ceci est apparu depuis le dernier passage") plutôt qu'un flux trié à froid.

Flux primaires supportés :
1. preprints  : arXiv (IA/ML/CL/Neuro/Audio), bioRxiv, OpenAlex preprints (SSRN/OSF/HAL)
2. regulatory : EUR-Lex (JOUE), EU Digital/AI Office (AI Act), CNIL, Vie-publique (législation FR)
3. series     : Eurostat (Euribor 3M, OAT 10 ans FR, Inflation IPCH FR, Chômage FR) + DVF immobilier par commune (files.data.gouv.fr + geo.api.gouv.fr)
4. code       : Releases d'architectures LLM (llama.cpp, vLLM, transformers, ollama, sglang) + GitHub trending + Hugging Face trending models
"""

import concurrent.futures
import csv
import gzip
import html
import io
import json
import os
import re
import statistics
import sys
import unicodedata
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET
from datetime import datetime, timedelta, timezone

USER_AGENT = "PixelDeltaWatch/1.0 (https://appliyou.fr; mailto:pixel@appliyou.fr)"
HTTP_TIMEOUT = 10.0
ALL_STREAMS = ("preprints", "regulatory", "series", "code")
SPARK_CHARS = "▁▂▃▄▅▆▇█"

CORE_GITHUB_REPOS = (
    "ggml-org/llama.cpp",
    "vllm-project/vllm",
    "huggingface/transformers",
    "ollama/ollama",
    "sgl-project/sglang",
)

REGULATORY_FEEDS = (
    ("EUR-Lex JOUE", "https://eur-lex.europa.eu/EN/display-feed.rss?rssId=162"),
    ("EU AI Office / Digital", "https://digital-strategy.ec.europa.eu/en/rss.xml"),
    ("CNIL", "https://www.cnil.fr/fr/rss.xml"),
    ("Vie-publique (FR)", "https://www.vie-publique.fr/actualites-feeds.xml"),
)


def now_iso():
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def today_str():
    return datetime.now(timezone.utc).strftime("%Y-%m-%d")


def strip_accents(text):
    nfkd = unicodedata.normalize("NFKD", text or "")
    return "".join(ch for ch in nfkd if not unicodedata.combining(ch))


def clean_text(text, max_len=240):
    s = html.unescape(text or "")
    s = re.sub(r"<[^>]+>", " ", s)
    s = html.unescape(s)
    s = re.sub(r"\s+", " ", s).strip()
    if max_len and len(s) > max_len:
        return s[: max_len - 1].rstrip() + "…"
    return s


def http_get_text(url, timeout=HTTP_TIMEOUT, extra_headers=None):
    headers = {
        "User-Agent": USER_AGENT,
        "Accept": "application/json, application/xml, text/xml, text/csv, */*",
        "Accept-Encoding": "gzip, identity",
    }
    if extra_headers:
        headers.update(extra_headers)
    req = urllib.request.Request(url, headers=headers)
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        raw = resp.read()
        if resp.headers.get("Content-Encoding", "").lower() == "gzip" or raw[:2] == b"\x1f\x8b":
            try:
                raw = gzip.decompress(raw)
            except Exception:
                pass
        return raw.decode("utf-8", errors="replace")


def resolve_state_path():
    state_dir = os.environ.get("PIXEL_DELTA_STATE_DIR")
    if not state_dir:
        script_dir = os.path.dirname(os.path.abspath(__file__))
        state_dir = os.path.join(script_dir, ".state")
    os.makedirs(state_dir, exist_ok=True)
    return os.path.join(state_dir, "state.json")


def load_state(state_path):
    if not os.path.exists(state_path):
        return {
            "version": 1,
            "last_run_at": "",
            "seen": {s: {} for s in ("preprints", "regulatory", "code")},
            "series": {},
        }
    try:
        with open(state_path, "r", encoding="utf-8") as f:
            st = json.load(f)
        st.setdefault("seen", {})
        for s in ("preprints", "regulatory", "code"):
            st["seen"].setdefault(s, {})
        st.setdefault("series", {})
        return st
    except Exception:
        return {
            "version": 1,
            "last_run_at": "",
            "seen": {s: {} for s in ("preprints", "regulatory", "code")},
            "series": {},
        }


def save_state(state_path, state):
    # Borne l'historique seen à 1500 entrées les plus récentes par flux
    for stream_name, mapping in state.get("seen", {}).items():
        if len(mapping) > 1500:
            items = sorted(mapping.items(), key=lambda kv: kv[1], reverse=True)[:1200]
            state["seen"][stream_name] = dict(items)
    tmp = state_path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(state, f, ensure_ascii=False, indent=2)
    os.replace(tmp, state_path)


def sparkline(values):
    if not values:
        return ""
    lo = min(values)
    hi = max(values)
    if hi - lo < 1e-9:
        return SPARK_CHARS[len(SPARK_CHARS) // 2] * len(values)
    out = []
    scale = len(SPARK_CHARS) - 1
    for v in values:
        idx = int(round(((v - lo) / (hi - lo)) * scale))
        idx = max(0, min(scale, idx))
        out.append(SPARK_CHARS[idx])
    return "".join(out)


# ─────────────────────────────────────────────────────────────────────────────
# 1. FLUX PREPRINTS (arXiv, bioRxiv, OpenAlex preprints / SSRN / OSF / HAL)
# ─────────────────────────────────────────────────────────────────────────────

def fetch_arxiv_preprints(keyword="", limit=6):
    if keyword:
        q = f"all:{keyword}"
    else:
        q = "cat:cs.AI OR cat:cs.LG OR cat:cs.CL OR cat:q-bio.NC OR cat:cs.SD"
    params = urllib.parse.urlencode({
        "search_query": q,
        "start": "0",
        "max_results": str(limit),
        "sortBy": "submittedDate",
        "sortOrder": "descending",
    })
    raw = http_get_text(f"https://export.arxiv.org/api/query?{params}")
    root = ET.fromstring(raw)
    ns = {"atom": "http://www.w3.org/2005/Atom", "arxiv": "http://arxiv.org/schemas/atom"}
    items = []
    for entry in root.findall("atom:entry", ns):
        eid = (entry.findtext("atom:id", default="", namespaces=ns) or "").strip()
        title = clean_text(entry.findtext("atom:title", default="", namespaces=ns), 180)
        summary = clean_text(entry.findtext("atom:summary", default="", namespaces=ns), 200)
        pub = (entry.findtext("atom:published", default="", namespaces=ns) or "")[:10]
        cat_el = entry.find("arxiv:primary_category", ns)
        cat = cat_el.attrib.get("term", "") if cat_el is not None else ""
        if not eid or not title:
            continue
        items.append({
            "id": f"arxiv:{eid.split('/')[-1]}",
            "source": f"arXiv ({cat})" if cat else "arXiv",
            "date": pub,
            "title": title,
            "url": eid,
            "summary": summary,
        })
    return items


def fetch_biorxiv_preprints(keyword="", limit=6):
    end = datetime.now(timezone.utc)
    start = end - timedelta(days=7)
    url = f"https://api.biorxiv.org/details/biorxiv/{start.strftime('%Y-%m-%d')}/{end.strftime('%Y-%m-%d')}/0"
    data = json.loads(http_get_text(url))
    kw_norm = strip_accents(keyword).lower().strip()
    items = []
    for p in data.get("collection") or []:
        title = clean_text(p.get("title") or "", 180)
        abstract = clean_text(p.get("abstract") or "", 200)
        cat = (p.get("category") or "biology").strip()
        doi = (p.get("doi") or "").strip()
        date = (p.get("date") or "")[:10]
        if not doi or not title:
            continue
        if kw_norm and kw_norm not in strip_accents(f"{title} {abstract} {cat}").lower():
            continue
        items.append({
            "id": f"biorxiv:{doi}",
            "source": f"bioRxiv ({cat})",
            "date": date,
            "title": title,
            "url": f"https://doi.org/{doi}",
            "summary": abstract,
        })
        if len(items) >= limit:
            break
    return items


def fetch_openalex_preprints(keyword="", limit=5):
    params = {
        "filter": f"type:preprint,to_publication_date:{today_str()}",
        "sort": "publication_date:desc",
        "per-page": str(limit),
    }
    if keyword:
        params["search"] = keyword
    url = f"https://api.openalex.org/works?{urllib.parse.urlencode(params)}"
    data = json.loads(http_get_text(url))
    items = []
    for w in data.get("results") or []:
        wid = (w.get("id") or "").split("/")[-1]
        title = clean_text(w.get("display_name") or "", 180)
        doi = (w.get("doi") or "").strip()
        date = (w.get("publication_date") or "")[:10]
        src_name = (((w.get("primary_location") or {}).get("source") or {}).get("display_name") or "Preprint Repo").strip()
        if not wid or not title:
            continue
        items.append({
            "id": f"oa:{doi or wid}",
            "source": f"OpenAlex/{src_name}",
            "date": date,
            "title": title,
            "url": doi or (w.get("id") or ""),
            "summary": "",
        })
    return items


def collect_preprints(keyword="", limit=6):
    items = []
    status = {}
    tasks = {
        "arXiv": (fetch_arxiv_preprints, (keyword, limit)),
        "bioRxiv": (fetch_biorxiv_preprints, (keyword, limit)),
        "OpenAlex": (fetch_openalex_preprints, (keyword, max(4, limit - 1))),
    }
    with concurrent.futures.ThreadPoolExecutor(max_workers=3) as ex:
        futs = {ex.submit(fn, *args): name for name, (fn, args) in tasks.items()}
        for fut in concurrent.futures.as_completed(futs):
            name = futs[fut]
            try:
                res = fut.result()
                items.extend(res)
                status[name] = f"OK ({len(res)})"
            except Exception as e:
                status[name] = f"err ({type(e).__name__})"
    items.sort(key=lambda x: x.get("date", ""), reverse=True)
    return items, status


# ─────────────────────────────────────────────────────────────────────────────
# 2. FLUX RÉGLEMENTAIRE & LÉGISLATIF (EUR-Lex JOUE, EU AI Office, CNIL, FR)
# ─────────────────────────────────────────────────────────────────────────────

def parse_rss_or_atom(xml_text, source_name, limit=8):
    root = ET.fromstring(xml_text)
    items = []
    # RSS 2.0
    for el in root.findall(".//item")[:limit]:
        title = clean_text(el.findtext("title") or "", 190)
        link = (el.findtext("link") or "").strip()
        guid = (el.findtext("guid") or link or title).strip()
        pub = (el.findtext("pubDate") or el.findtext("{http://purl.org/dc/elements/1.1/}date") or "").strip()
        desc = clean_text(el.findtext("description") or "", 200)
        if title:
            items.append({
                "id": f"reg:{source_name}:{guid}",
                "source": source_name,
                "date": pub[:16],
                "title": title,
                "url": link,
                "summary": desc,
            })
    if items:
        return items
    # Atom fallback
    ns = {"a": "http://www.w3.org/2005/Atom"}
    for el in root.findall(".//a:entry", ns)[:limit]:
        title = clean_text(el.findtext("a:title", default="", namespaces=ns), 190)
        link_el = el.find("a:link", ns)
        link = link_el.attrib.get("href", "") if link_el is not None else ""
        eid = (el.findtext("a:id", default="", namespaces=ns) or link or title).strip()
        pub = (el.findtext("a:updated", default="", namespaces=ns) or "")[:10]
        desc = clean_text(el.findtext("a:summary", default="", namespaces=ns), 200)
        if title:
            items.append({
                "id": f"reg:{source_name}:{eid}",
                "source": source_name,
                "date": pub,
                "title": title,
                "url": link,
                "summary": desc,
            })
    return items


def collect_regulatory(keyword="", limit=8):
    items = []
    status = {}
    kw_norm = strip_accents(keyword).lower().strip()

    def fetch_one(name, url):
        xml_txt = http_get_text(url)
        return parse_rss_or_atom(xml_txt, name, limit=limit)

    with concurrent.futures.ThreadPoolExecutor(max_workers=len(REGULATORY_FEEDS)) as ex:
        futs = {ex.submit(fetch_one, name, url): name for name, url in REGULATORY_FEEDS}
        for fut in concurrent.futures.as_completed(futs):
            name = futs[fut]
            try:
                res = fut.result()
                if kw_norm:
                    res = [
                        it for it in res
                        if kw_norm in strip_accents(f"{it['title']} {it['summary']} {it['source']}").lower()
                    ]
                items.extend(res)
                status[name] = f"OK ({len(res)})"
            except Exception as e:
                status[name] = f"err ({type(e).__name__})"
    return items, status


# ─────────────────────────────────────────────────────────────────────────────
# 3. FLUX SÉRIES CHIFFRÉES & COURBES (Eurostat + DVF immobilier par commune)
# ─────────────────────────────────────────────────────────────────────────────

def parse_eurostat_series(url, series_id, label, unit):
    data = json.loads(http_get_text(url))
    time_dim = ((data.get("dimension") or {}).get("time") or {}).get("category") or {}
    time_index = time_dim.get("index") or {}
    values = data.get("value") or {}
    if not time_index or not values:
        return None

    ordered_periods = sorted(time_index.items(), key=lambda kv: kv[1])
    points = []
    for period, pos in ordered_periods:
        val = values.get(str(pos))
        if val is None:
            continue
        points.append((period, float(val)))
    if not points:
        return None
    return {
        "id": series_id,
        "label": label,
        "unit": unit,
        "source": "Eurostat / INSEE",
        "points": points,
    }


def resolve_commune_insee(commune_query):
    q = (commune_query or "").strip() or "Colombes"
    if re.fullmatch(r"\d{5}", q):
        url = f"https://geo.api.gouv.fr/communes/{q}?fields=nom,code"
        d = json.loads(http_get_text(url))
        return d.get("code", q), d.get("nom", q)
    url = f"https://geo.api.gouv.fr/communes?{urllib.parse.urlencode({'nom': q, 'fields': 'nom,code', 'limit': '1'})}"
    arr = json.loads(http_get_text(url))
    if not arr:
        return None, None
    return arr[0].get("code"), arr[0].get("nom")


def fetch_dvf_commune_series(commune_query="Colombes"):
    code, nom = resolve_commune_insee(commune_query)
    if not code:
        return None
    dept = code[:3] if code.startswith("97") else code[:2]
    cur_year = datetime.now(timezone.utc).year
    years = [cur_year - 4, cur_year - 3, cur_year - 2, cur_year - 1, cur_year]

    def fetch_year(y):
        url = f"https://files.data.gouv.fr/geo-dvf/latest/csv/{y}/communes/{dept}/{code}.csv"
        try:
            csv_txt = http_get_text(url, timeout=9.0)
        except Exception:
            return y, None
        reader = csv.DictReader(io.StringIO(csv_txt))
        seen_mutations = set()
        prices_m2 = []
        for row in reader:
            if row.get("nature_mutation") != "Vente":
                continue
            if row.get("type_local") not in ("Appartement", "Maison"):
                continue
            mid = row.get("id_mutation") or ""
            if mid in seen_mutations:
                continue
            try:
                val = float(row.get("valeur_fonciere") or 0)
                surf = float(row.get("surface_reelle_bati") or 0)
            except ValueError:
                continue
            if val <= 10000 or surf < 12 or surf > 500:
                continue
            pm2 = val / surf
            if 500 <= pm2 <= 25000:
                seen_mutations.add(mid)
                prices_m2.append(pm2)
        if len(prices_m2) < 5:
            return y, None
        return y, round(statistics.median(prices_m2), 0)

    points = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=len(years)) as ex:
        for y, med in ex.map(fetch_year, years):
            if med is not None:
                points.append((str(y), med))

    if not points:
        return None
    return {
        "id": f"dvf_{code}",
        "label": f"Immobilier médian {nom} ({code}) — Appartements & Maisons",
        "unit": "€/m²",
        "source": "DVF Etalab / DGFiP",
        "points": points,
    }


def collect_series(commune_query="Colombes"):
    eurostat_specs = (
        (
            "euribor_3m",
            "Taux monétaire Euribor 3 mois (Zone Euro)",
            "%",
            "https://ec.europa.eu/eurostat/api/dissemination/statistics/1.0/data/irt_st_m?geo=EA&int_rt=IRT_M3&lastTimePeriod=12",
        ),
        (
            "oat_10y_fr",
            "Taux obligataire OAT 10 ans (France)",
            "%",
            "https://ec.europa.eu/eurostat/api/dissemination/statistics/1.0/data/irt_lt_mcby_m?geo=FR&lastTimePeriod=12",
        ),
        (
            "hicp_fr",
            "Inflation IPCH France (glissement annuel)",
            "%",
            "https://ec.europa.eu/eurostat/api/dissemination/statistics/1.0/data/prc_hicp_manr?geo=FR&coicop=CP00&lastTimePeriod=12",
        ),
        (
            "unemp_fr",
            "Taux de chômage harmonisé France",
            "%",
            "https://ec.europa.eu/eurostat/api/dissemination/statistics/1.0/data/une_rt_m?geo=FR&s_adj=SA&age=TOTAL&sex=T&unit=PC_ACT&lastTimePeriod=12",
        ),
    )

    series_list = []
    status = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=5) as ex:
        futs = {
            ex.submit(parse_eurostat_series, url, sid, label, unit): sid
            for sid, label, unit, url in eurostat_specs
        }
        dvf_fut = ex.submit(fetch_dvf_commune_series, commune_query or "Colombes")
        futs[dvf_fut] = f"dvf:{commune_query or 'Colombes'}"

        for fut in concurrent.futures.as_completed(futs):
            key = futs[fut]
            try:
                res = fut.result()
                if res:
                    series_list.append(res)
                    status[key] = f"OK ({len(res['points'])} pts)"
                else:
                    status[key] = "vide"
            except Exception as e:
                status[key] = f"err ({type(e).__name__})"

    series_list.sort(key=lambda s: s["id"])
    return series_list, status


# ─────────────────────────────────────────────────────────────────────────────
# 4. FLUX CODE & LOGS D'ARCHITECTURES (GitHub releases + trending + HuggingFace)
# ─────────────────────────────────────────────────────────────────────────────

def fetch_github_releases():
    items = []
    gh_headers = {"Accept": "application/vnd.github+json"}
    token = os.environ.get("GITHUB_TOKEN", "").strip()
    if token:
        gh_headers["Authorization"] = f"Bearer {token}"

    for repo in CORE_GITHUB_REPOS:
        try:
            url = f"https://api.github.com/repos/{repo}/releases?per_page=2"
            data = json.loads(http_get_text(url, timeout=7.0, extra_headers=gh_headers))
            if not isinstance(data, list):
                continue
            for rel in data[:2]:
                tag = (rel.get("tag_name") or "").strip()
                name = clean_text(rel.get("name") or tag, 140)
                body = clean_text(rel.get("body") or "", 200)
                pub = (rel.get("published_at") or "")[:10]
                link = (rel.get("html_url") or "").strip()
                if not tag:
                    continue
                items.append({
                    "id": f"gh_rel:{repo}:{tag}",
                    "source": f"GitHub Release ({repo})",
                    "date": pub,
                    "title": f"{repo} {tag} — {name}" if name != tag else f"{repo} {tag}",
                    "url": link,
                    "summary": body,
                })
        except Exception:
            continue
    return items


def fetch_github_trending(keyword="", limit=5):
    since = (datetime.now(timezone.utc) - timedelta(days=14)).strftime("%Y-%m-%d")
    topic_q = keyword if keyword else "llm OR inference OR transformer OR agent OR audio"
    q = f"({topic_q}) created:>{since}"
    params = urllib.parse.urlencode({"q": q, "sort": "stars", "order": "desc", "per_page": str(limit)})
    gh_headers = {"Accept": "application/vnd.github+json"}
    token = os.environ.get("GITHUB_TOKEN", "").strip()
    if token:
        gh_headers["Authorization"] = f"Bearer {token}"
    data = json.loads(http_get_text(f"https://api.github.com/search/repositories?{params}", extra_headers=gh_headers))
    items = []
    for r in (data.get("items") or [])[:limit]:
        full_name = r.get("full_name") or ""
        stars = int(r.get("stargazers_count") or 0)
        desc = clean_text(r.get("description") or "", 180)
        lang = r.get("language") or ""
        created = (r.get("created_at") or "")[:10]
        if not full_name:
            continue
        items.append({
            "id": f"gh_repo:{full_name}",
            "source": f"GitHub Trending ({lang or 'Code'} · ★{stars})",
            "date": created,
            "title": full_name,
            "url": r.get("html_url") or "",
            "summary": desc,
        })
    return items


def fetch_huggingface_trending(keyword="", limit=6):
    params = {"sort": "trendingScore", "direction": "-1", "limit": str(limit)}
    if keyword:
        params["search"] = keyword
    url = f"https://huggingface.co/api/models?{urllib.parse.urlencode(params)}"
    data = json.loads(http_get_text(url))
    items = []
    for m in data[:limit]:
        mid = (m.get("id") or "").strip()
        if not mid:
            continue
        likes = int(m.get("likes") or 0)
        downloads = int(m.get("downloads") or 0)
        pipe = (m.get("pipeline_tag") or "model").strip()
        created = (m.get("createdAt") or "")[:10]
        items.append({
            "id": f"hf:{mid}",
            "source": f"HuggingFace ({pipe} · ♥{likes})",
            "date": created,
            "title": mid,
            "url": f"https://huggingface.co/{mid}",
            "summary": f"Téléchargements récents : {downloads:,}".replace(",", " "),
        })
    return items


def collect_code(keyword="", limit=6):
    items = []
    status = {}
    tasks = {
        "GitHub Releases": (fetch_github_releases, ()),
        "GitHub Trending": (fetch_github_trending, (keyword, limit)),
        "HuggingFace": (fetch_huggingface_trending, (keyword, limit)),
    }
    with concurrent.futures.ThreadPoolExecutor(max_workers=3) as ex:
        futs = {ex.submit(fn, *args): name for name, (fn, args) in tasks.items()}
        for fut in concurrent.futures.as_completed(futs):
            name = futs[fut]
            try:
                res = fut.result()
                items.extend(res)
                status[name] = f"OK ({len(res)})"
            except Exception as e:
                status[name] = f"err ({type(e).__name__})"
    items.sort(key=lambda x: x.get("date", ""), reverse=True)
    return items, status


# ─────────────────────────────────────────────────────────────────────────────
# MOTEUR DIFFÉRENTIEL & FORMATTING
# ─────────────────────────────────────────────────────────────────────────────

def compute_item_deltas(stream_name, items, state, show_all=False, top_n=6):
    seen_map = state["seen"].setdefault(stream_name, {})
    was_empty = len(seen_map) == 0
    now_ts = now_iso()

    new_items = []
    for it in items:
        iid = it["id"]
        if iid not in seen_map:
            seen_map[iid] = now_ts
            it_copy = dict(it)
            it_copy["is_new"] = True
            new_items.append(it_copy)

    if show_all:
        display = [dict(it, is_new=(it["id"] in {x["id"] for x in new_items})) for it in items[:top_n]]
    else:
        display = new_items[:top_n]
    return display, len(new_items), was_empty


def compute_series_deltas(series_list, state, show_all=False):
    prev_map = state.setdefault("series", {})
    out = []
    changed_count = 0
    for s in series_list:
        pts = s["points"]
        last_period, last_val = pts[-1]
        prev_period, prev_val = pts[-2] if len(pts) >= 2 else (None, None)
        first_period, first_val = pts[0]

        step_delta = (last_val - prev_val) if prev_val is not None else None
        span_delta = (last_val - first_val) if len(pts) >= 2 else None

        saved = prev_map.get(s["id"])
        is_new_point = (saved is None) or (saved.get("last_period") != last_period) or (abs(float(saved.get("last_value", 0)) - last_val) > 1e-6)
        if is_new_point:
            changed_count += 1
        prev_map[s["id"]] = {
            "last_period": last_period,
            "last_value": last_val,
            "updated_at": now_iso(),
        }

        if show_all or is_new_point or saved is None:
            out.append({
                "id": s["id"],
                "label": s["label"],
                "unit": s["unit"],
                "source": s["source"],
                "points": pts,
                "last_period": last_period,
                "last_value": last_val,
                "step_delta": step_delta,
                "span_delta": span_delta,
                "first_period": first_period,
                "sparkline": sparkline([v for _, v in pts]),
                "is_new_point": is_new_point,
                "prev_known_period": saved.get("last_period") if saved else None,
            })
    return out, changed_count


def parse_args(raw_query):
    text = (raw_query or "").strip()
    opts = {
        "streams": list(ALL_STREAMS),
        "keyword": "",
        "commune": "Colombes",
        "show_all": False,
        "reset": False,
        "as_json": False,
        "top": 5,
    }

    m = re.search(r"--top\s+(\d+)", text)
    if m:
        opts["top"] = max(1, min(15, int(m.group(1))))
        text = (text[:m.start()] + text[m.end():]).strip()

    for flag, key in (("--all", "show_all"), ("--baseline", "show_all"), ("--reset", "reset"), ("--json", "as_json")):
        if flag in text:
            opts[key] = True
            text = text.replace(flag, "").strip()

    parts = text.split()
    if parts:
        head = strip_accents(parts[0]).lower()
        rest = " ".join(parts[1:]).strip()
        stream_aliases = {
            "all": list(ALL_STREAMS),
            "tout": list(ALL_STREAMS),
            "delta": list(ALL_STREAMS),
            "preprints": ["preprints"],
            "preprint": ["preprints"],
            "arxiv": ["preprints"],
            "biorxiv": ["preprints"],
            "ssrn": ["preprints"],
            "regulatory": ["regulatory"],
            "reglementaire": ["regulatory"],
            "droit": ["regulatory"],
            "lois": ["regulatory"],
            "joue": ["regulatory"],
            "cnil": ["regulatory"],
            "aiact": ["regulatory"],
            "series": ["series"],
            "courbes": ["series"],
            "chiffres": ["series"],
            "insee": ["series"],
            "dvf": ["series"],
            "immobilier": ["series"],
            "taux": ["series"],
            "code": ["code"],
            "github": ["code"],
            "models": ["code"],
            "modeles": ["code"],
            "huggingface": ["code"],
        }
        if head in stream_aliases:
            opts["streams"] = stream_aliases[head]
            if opts["streams"] == ["series"] and rest:
                opts["commune"] = rest
            else:
                opts["keyword"] = rest
        else:
            # Détection souple dans une phrase libre
            low = strip_accents(text).lower()
            chosen = []
            if any(w in low for w in ("preprint", "arxiv", "biorxiv", "ssrn")):
                chosen.append("preprints")
            if any(w in low for w in ("legifrance", "joue", "ai act", "cnil", "reglement", "juridiction", "loi")):
                chosen.append("regulatory")
            if any(w in low for w in ("taux", "insee", "inflation", "chomage", "immobilier", "dvf", "courbe", "serie")):
                chosen.append("series")
            if any(w in low for w in ("github", "trending", "release", "hugging", "llama.cpp", "vllm", "modele")):
                chosen.append("code")
            if chosen:
                opts["streams"] = chosen
            # Extraction éventuelle d'une commune ("immobilier à Lyon", "DVF Nanterre")
            cm = re.search(r"(?:commune|immobilier|dvf)\s+(?:de|d'|[aà]|pour)?\s*([A-Za-zÀ-ÿ\-]{3,}|\d{5})", text, re.I)
            if cm:
                opts["commune"] = cm.group(1).strip()

    return opts


def run_delta_watch(raw_query):
    opts = parse_args(raw_query)
    state_path = resolve_state_path()
    if opts["reset"] and os.path.exists(state_path):
        os.remove(state_path)

    state = load_state(state_path)
    prev_run = state.get("last_run_at") or ""

    results = {}
    statuses = {}
    total_deltas = 0

    for stream in opts["streams"]:
        if stream == "preprints":
            items, st = collect_preprints(opts["keyword"], limit=max(6, opts["top"]))
            display, new_cnt, baseline = compute_item_deltas("preprints", items, state, opts["show_all"], opts["top"])
            results["preprints"] = {"items": display, "new_count": new_cnt, "baseline": baseline}
            statuses["preprints"] = st
            total_deltas += new_cnt
        elif stream == "regulatory":
            items, st = collect_regulatory(opts["keyword"], limit=max(8, opts["top"]))
            display, new_cnt, baseline = compute_item_deltas("regulatory", items, state, opts["show_all"], opts["top"])
            results["regulatory"] = {"items": display, "new_count": new_cnt, "baseline": baseline}
            statuses["regulatory"] = st
            total_deltas += new_cnt
        elif stream == "series":
            series_list, st = collect_series(opts["commune"])
            display, new_cnt = compute_series_deltas(series_list, state, show_all=True)
            results["series"] = {"items": display, "new_count": new_cnt, "commune": opts["commune"]}
            statuses["series"] = st
            total_deltas += new_cnt
        elif stream == "code":
            items, st = collect_code(opts["keyword"], limit=max(6, opts["top"]))
            display, new_cnt, baseline = compute_item_deltas("code", items, state, opts["show_all"], opts["top"])
            results["code"] = {"items": display, "new_count": new_cnt, "baseline": baseline}
            statuses["code"] = st
            total_deltas += new_cnt

    state["last_run_at"] = now_iso()
    save_state(state_path, state)

    if opts["as_json"]:
        return json.dumps({
            "previous_run_at": prev_run or None,
            "current_run_at": state["last_run_at"],
            "total_new_deltas": total_deltas,
            "streams": results,
            "sources_status": statuses,
        }, ensure_ascii=False, indent=2)

    lines = []
    if prev_run:
        lines.append(f"### Delta Watch — Nouveautés depuis le {prev_run[:16].replace('T', ' ')} UTC ({total_deltas} delta(s))")
    else:
        lines.append(f"### Delta Watch — Baseline initialisée le {today_str()} ({total_deltas} éléments indexés)")
        lines.append("*À partir du prochain passage, seuls les éléments réellement nouveaux (deltas) seront remontés.*")
    lines.append("")

    stream_titles = {
        "preprints": "1. Préprints & Dépôts primaires (arXiv, bioRxiv, OpenAlex/SSRN)",
        "regulatory": "2. Sources primaires réglementaires & juridiques (JOUE, AI Office, CNIL, FR)",
        "series": "3. Séries chiffrées & Courbes (Taux, Inflation, Chômage, Immobilier DVF)",
        "code": "4. Code & Logs d'architectures (GitHub Releases/Trending, Hugging Face)",
    }

    for stream in opts["streams"]:
        block = results.get(stream) or {}
        lines.append(f"#### {stream_titles[stream]}")
        st_str = " · ".join(f"{k}: {v}" for k, v in sorted((statuses.get(stream) or {}).items()))
        if st_str:
            lines.append(f"*Sources : {st_str}*")

        if stream == "series":
            s_items = block.get("items") or []
            if not s_items:
                lines.append("- Aucune série disponible pour le moment.")
            for s in s_items:
                tag = "🆕 NOUVEAU POINT" if (s["is_new_point"] and prev_run) else "courbe"
                step_str = f"Δ période : {s['step_delta']:+.2f} {s['unit']}" if s["step_delta"] is not None else ""
                span_str = f"Δ depuis {s['first_period']} : {s['span_delta']:+.2f} {s['unit']}" if s["span_delta"] is not None else ""
                val_fmt = f"{s['last_value']:.0f}" if s["unit"] == "€/m²" else f"{s['last_value']:.2f}"
                lines.append(
                    f"- **{s['label']}** ({tag}) : **{val_fmt} {s['unit']}** ({s['last_period']}) · `{s['sparkline']}` · {step_str} · {span_str}"
                )
            lines.append("")
            continue

        items = block.get("items") or []
        new_cnt = block.get("new_count", 0)
        if not items:
            lines.append("- *Rien de nouveau depuis le dernier passage (0 delta).*")
            lines.append("")
            continue

        if prev_run and not opts["show_all"]:
            lines.append(f"*{new_cnt} nouveauté(s) apparue(s) depuis le dernier relevé :*")
        for it in items:
            date_part = f" ({it['date']})" if it.get("date") else ""
            badge = "🆕 " if (it.get("is_new") and prev_run) else ""
            lines.append(f"- {badge}**[{it['source']}]** {it['title']}{date_part} — {it.get('url', '')}")
            if it.get("summary"):
                lines.append(f"  > {it['summary']}")
        lines.append("")

    return "\n".join(lines).strip()


def main():
    try:
        raw_query = sys.argv[1] if len(sys.argv) > 1 else "all"
        print(run_delta_watch(raw_query))
    except Exception as e:
        print(f"Erreur delta_watch : {e}")


if __name__ == "__main__":
    main()

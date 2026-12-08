#!/usr/bin/env python3
"""
ltm_bridge_finder — Moteur d'intuition et de sérendipité sur la LTM vectorielle de Pixel.

Découvre des ponts conceptuels non évidents dans pixel_ltm_vectors.json en combinant :
1. Centrage par source (soustraction du centroïde propre à chaque source : conversation,
   curiosity, self_expression, gemini_exchange) pour annuler le biais de formulation
   ("Marcelo a confirmé...", "J'ai découvert que...") et isoler le contenu conceptuel pur.
2. Divergence lexicale (faible recouvrement de mots-clés / Jaccard) pour éliminer les doublons
   et privilégier les vraies analogies inter-domaines.
3. Filtrage du bruit opérationnel (vision, alertes serveur/logs routiniers, messages triviaux).
4. Bonus de croisement (source/catégorie différente + écart temporel + diversité vectorielle).
5. Cache binaire float32 local invalidé automatiquement dès que la LTM change.
"""

import array
import json
import math
import os
import re
import sys
import unicodedata
from collections import Counter, defaultdict
from datetime import datetime, timezone

STOPWORDS = {
    # Français
    "a", "ai", "ainsi", "alors", "apres", "au", "aucun", "aura", "aussi", "autre", "autres",
    "aux", "avaient", "avais", "avait", "avant", "avec", "avoir", "bon", "car", "ce", "cela",
    "celle", "celles", "celui", "ces", "cet", "cette", "ceux", "chaque", "chez", "comme",
    "comment", "dans", "de", "debut", "dedans", "dehors", "dela", "depuis", "des", "desormais",
    "deux", "devrait", "doit", "donc", "dont", "du", "elle", "elles", "en", "encore", "entre",
    "est", "et", "etaient", "etais", "etait", "etant", "etc", "ete", "etre", "eu", "fait",
    "faites", "fois", "font", "hors", "ici", "il", "ils", "je", "juste", "la", "le", "les",
    "leur", "leurs", "lui", "ma", "maintenant", "mais", "me", "meme", "mes", "mien", "moins",
    "mon", "mot", "ne", "ni", "nom", "non", "nos", "notre", "nous", "nouveau", "on", "ont",
    "ou", "par", "parce", "parmi", "pas", "peu", "peut", "peuvent", "pixel", "plus", "pour",
    "pourquoi", "quand", "que", "quel", "quelle", "quelles", "quels", "qui", "quoi", "sa",
    "sans", "se", "selon", "sera", "serait", "ses", "seulement", "si", "sien", "son", "sont",
    "sous", "soyez", "suis", "sujet", "sur", "ta", "tandis", "te", "tel", "telle", "tes",
    "ton", "toujours", "tous", "tout", "toute", "toutes", "tres", "trop", "tu", "un", "une",
    "utilisateur", "marcelo", "vers", "voici", "voila", "vont", "vos", "votre", "vous", "vu",
    "demande", "demander", "developpe", "explore", "exploration", "note", "notes", "reflexion",
    "pensee", "discussion", "echange", "article", "these", "idee", "idees", "pont", "ponts",
    "lien", "liens", "memoire", "souvenir", "souvenirs", "ltm", "trouve", "trouver", "cherche",
    "chercher", "fais", "faire", "serendipity", "serendipite", "auto", "intuition", "objectifs",
    "goals", "analogie", "analogies", "originaux", "original", "resonance", "resonances",
    "decouvert", "decouverte", "confirme", "explique", "signale", "partage", "affirme",
    # Anglais
    "the", "and", "for", "that", "this", "with", "from", "have", "has", "was", "were", "are",
    "not", "but", "what", "when", "where", "which", "who", "how", "why", "about", "into",
    "over", "after", "between", "under", "again", "more", "most", "some", "such", "only",
    "own", "same", "than", "too", "very", "can", "will", "just", "should", "now", "your",
}

OPERATIONAL_NOISE_PATTERNS = (
    "est injoignable",
    "alerte serveur",
    "alerte e-mail",
    "pixel a prevenu marcelo d'un e-mail",
    "verifie les logs",
    "tout est stable",
    "aucun incident",
    "connexion ssh",
    "timeout ssh",
    "disque plein",
    "redemarrage du service",
    "aucun email",
    "aucun nouveau message",
    "boite de reception",
    "pilotage mains libre",
    "mode main libre",
    "mode mains libres",
    "cadrage temporel",
    "volume de tom",
    "brouillon draft_",
    "rapport de verification",
    "lancee en fond sonore",
    "lancer la piste",
    "n'etait pas encore l'heure de se reveiller",
    "pronostic pour un match",
    "voyage prive",
    "recette detaillee",
)

SERENDIPITY_KEYWORDS = {
    "", "auto", "serendipity", "serendipite", "intuition", "objectifs", "goals",
    "surprise", "ponts", "liens", "discover", "decouverte",
}

CACHE_VERSION = 2
HAS_SUMPROD = hasattr(math, "sumprod")


def dot_prod(a, b):
    if HAS_SUMPROD:
        return math.sumprod(a, b)
    return sum(x * y for x, y in zip(a, b))


def strip_accents(text):
    nfkd = unicodedata.normalize("NFKD", text or "")
    return "".join(ch for ch in nfkd if not unicodedata.combining(ch))


def tokenize(text):
    clean = strip_accents(text).lower()
    words = re.findall(r"[a-z0-9]{3,}", clean)
    return [w for w in words if w not in STOPWORDS and not w.isdigit()]


def parse_timestamp(ts_str):
    if not ts_str:
        return None
    try:
        s = ts_str.strip()
        if s.endswith("Z"):
            s = s[:-1] + "+00:00"
        s = re.sub(r"\.(\d{6})\d+", r".\1", s)
        dt = datetime.fromisoformat(s)
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=timezone.utc)
        return dt.timestamp()
    except Exception:
        return None


def resolve_paths():
    script_dir = os.path.dirname(os.path.abspath(__file__))
    repo_root = os.path.abspath(os.path.join(script_dir, "..", ".."))

    ltm_path = os.environ.get("PIXEL_LTM_PATH") or os.path.join(repo_root, "pixel_ltm_vectors.json")
    core_path = os.environ.get("PIXEL_CORE_MEMORY_PATH") or os.path.join(repo_root, "pixel_core_memory.json")
    cache_dir = os.environ.get("PIXEL_LTM_CACHE_DIR") or os.path.join(script_dir, ".cache")
    return ltm_path, core_path, cache_dir


def is_substantive_entry(entry):
    if entry.get("source") == "vision":
        return False
    emb = entry.get("embedding")
    if not isinstance(emb, list) or len(emb) < 4:
        return False
    title = (entry.get("title") or "").strip()
    summary = (entry.get("action_summary") or "").strip()
    if len(summary) < 60 or len(title) + len(summary) < 80:
        return False
    return True


def is_operational_noise(entry):
    if entry.get("source") == "sysadmin":
        return True
    text = strip_accents(f"{entry.get('title', '')} {entry.get('summary', '')}").lower()
    return any(p in text for p in OPERATIONAL_NOISE_PATTERNS)


def build_and_save_cache(ltm_path, cache_dir):
    stat = os.stat(ltm_path)
    with open(ltm_path, "r", encoding="utf-8") as f:
        raw_entries = json.load(f)

    dim_counts = Counter(
        len(e.get("embedding") or [])
        for e in raw_entries
        if isinstance(e.get("embedding"), list) and len(e.get("embedding") or []) >= 4
    )
    if not dim_counts:
        return [], [], 0
    dim = dim_counts.most_common(1)[0][0]

    kept = []
    unit_vecs = []
    by_source = defaultdict(list)
    global_mean = [0.0] * dim

    for e in raw_entries:
        if not is_substantive_entry(e):
            continue
        emb = e["embedding"]
        if len(emb) != dim:
            continue
        norm = math.sqrt(dot_prod(emb, emb))
        if norm <= 1e-12:
            continue
        inv = 1.0 / norm
        u = [x * inv for x in emb]
        for k in range(dim):
            global_mean[k] += u[k]

        title = (e.get("title") or "").strip()
        summary = (e.get("action_summary") or "").strip()
        src = (e.get("source") or "unknown").strip()
        tags = e.get("tags") or []
        if not isinstance(tags, list):
            tags = []
        tokens = sorted(set(tokenize(f"{title} {summary} {' '.join(str(t) for t in tags)}")))
        title_tokens = sorted(set(tokenize(title)))
        ts = parse_timestamp(e.get("timestamp"))

        idx = len(kept)
        kept.append({
            "id": str(e.get("id") or idx),
            "title": title,
            "summary": summary,
            "category": (e.get("category") or "Other").strip(),
            "source": src,
            "importance": float(e.get("importance") or 0.1),
            "timestamp": e.get("timestamp") or "",
            "ts": ts,
            "tokens": tokens,
            "title_tokens": title_tokens,
        })
        unit_vecs.append(u)
        by_source[src].append(idx)

    n = len(kept)
    if n == 0:
        return [], [], dim

    # Centrage par source (quand une source a >= 10 entrées), sinon centroïde global
    use_global_centering = n >= 8
    if use_global_centering:
        inv_n = 1.0 / n
        for k in range(dim):
            global_mean[k] *= inv_n

    source_means = {}
    for src, idxs in by_source.items():
        if len(idxs) >= 10:
            m = [0.0] * dim
            for i in idxs:
                v = unit_vecs[i]
                for k in range(dim):
                    m[k] += v[k]
            inv_s = 1.0 / len(idxs)
            source_means[src] = [x * inv_s for x in m]

    centered_vecs = []
    flat = array.array("f")
    for idx, u in enumerate(unit_vecs):
        src = kept[idx]["source"]
        mean_vec = source_means.get(src) or (global_mean if use_global_centering else None)
        if mean_vec is not None:
            c = [u[k] - mean_vec[k] for k in range(dim)]
            cnorm = math.sqrt(dot_prod(c, c))
            if cnorm > 1e-12:
                cinv = 1.0 / cnorm
                arr = array.array("f", (x * cinv for x in c))
            else:
                arr = array.array("f", u)
        else:
            arr = array.array("f", u)
        centered_vecs.append(arr)
        flat.extend(arr)

    try:
        os.makedirs(cache_dir, exist_ok=True)
        meta_path = os.path.join(cache_dir, "ltm_meta.json")
        bin_path = os.path.join(cache_dir, "ltm_vecs.f32")
        header = {
            "version": CACHE_VERSION,
            "ltm_path": os.path.abspath(ltm_path),
            "mtime_ns": stat.st_mtime_ns,
            "size": stat.st_size,
            "dim": dim,
            "count": n,
            "entries": kept,
        }
        tmp_bin = bin_path + ".tmp"
        tmp_meta = meta_path + ".tmp"
        with open(tmp_bin, "wb") as bf:
            flat.tofile(bf)
        with open(tmp_meta, "w", encoding="utf-8") as mf:
            json.dump(header, mf, ensure_ascii=False)
        os.replace(tmp_bin, bin_path)
        os.replace(tmp_meta, meta_path)
    except Exception:
        pass

    return kept, centered_vecs, dim


def load_ltm_index(ltm_path, cache_dir):
    if not os.path.exists(ltm_path):
        raise FileNotFoundError(f"Fichier LTM introuvable : {ltm_path}")

    stat = os.stat(ltm_path)
    meta_path = os.path.join(cache_dir, "ltm_meta.json")
    bin_path = os.path.join(cache_dir, "ltm_vecs.f32")

    if os.path.exists(meta_path) and os.path.exists(bin_path):
        try:
            with open(meta_path, "r", encoding="utf-8") as mf:
                header = json.load(mf)
            if (
                header.get("version") == CACHE_VERSION
                and header.get("ltm_path") == os.path.abspath(ltm_path)
                and header.get("mtime_ns") == stat.st_mtime_ns
                and header.get("size") == stat.st_size
            ):
                dim = header["dim"]
                count = header["count"]
                flat = array.array("f")
                with open(bin_path, "rb") as bf:
                    flat.fromfile(bf, dim * count)
                vecs = [flat[i * dim:(i + 1) * dim] for i in range(count)]
                return header["entries"], vecs, dim
        except Exception:
            pass

    return build_and_save_cache(ltm_path, cache_dir)


def load_active_goals(core_path):
    if not os.path.exists(core_path):
        return []
    try:
        with open(core_path, "r", encoding="utf-8") as f:
            core = json.load(f)
        goals = core.get("dynamic_goals") or []
        active = [g for g in goals if g.get("status", "active") == "active"]
        active.sort(key=lambda g: float(g.get("priority") or 0.0), reverse=True)
        return active
    except Exception:
        return []


def compute_idf(entries):
    df = Counter()
    n = len(entries)
    for e in entries:
        for tok in e["tokens"]:
            df[tok] += 1
    return {tok: math.log((n + 1.0) / (cnt + 1.0)) + 1.0 for tok, cnt in df.items()}


def lexical_match_entries(query_tokens, entries, idf, include_ops=False, limit=8):
    if not query_tokens:
        return []
    qset = set(query_tokens)
    scored = []
    for idx, e in enumerate(entries):
        if not include_ops and is_operational_noise(e):
            continue
        etoks = set(e["tokens"])
        overlap = qset & etoks
        if not overlap:
            continue
        ttoks = set(e["title_tokens"])
        score = sum(idf.get(t, 1.0) * (2.2 if t in ttoks else 1.0) for t in overlap)
        coverage = len(overlap) / max(1, len(qset))
        richness = min(1.25, 0.7 + len(e["summary"]) / 280.0)
        score = score * (0.45 + 0.55 * coverage) * richness / math.sqrt(max(8, len(etoks)))
        score *= (0.85 + 0.35 * min(1.0, e["importance"]))
        scored.append((score, idx))
    scored.sort(key=lambda x: x[0], reverse=True)
    return scored[:limit]


def jaccard_similarity(toks_a, toks_b):
    if not toks_a or not toks_b:
        return 0.0
    sa = set(toks_a)
    sb = set(toks_b)
    inter = len(sa & sb)
    if inter == 0:
        return 0.0
    return inter / float(len(sa | sb))


def format_date(ts_str):
    if not ts_str:
        return "date inconnue"
    return ts_str[:10]


def truncate(text, max_len=240):
    text = re.sub(r"\s+", " ", (text or "").strip())
    if len(text) <= max_len:
        return text
    return text[: max_len - 1].rstrip() + "…"


def find_bridges_for_anchor(
    anchor_idx,
    anchor_label,
    entries,
    vecs,
    include_ops=False,
    min_sim=0.28,
    max_sim=0.78,
    max_jaccard=0.14,
    min_target_len=100,
    excluded_ids=None,
    top_candidates=14,
):
    anchor = entries[anchor_idx]
    avec = vecs[anchor_idx]
    atoks = anchor["tokens"]
    atitle_norm = strip_accents(anchor["title"]).lower()
    ats = anchor["ts"]
    excluded_ids = excluded_ids or set()

    candidates = []
    for idx, cand in enumerate(entries):
        if idx == anchor_idx or cand["id"] in excluded_ids:
            continue
        if len(cand["summary"]) < min_target_len:
            continue
        if not include_ops and is_operational_noise(cand):
            continue

        sim = dot_prod(avec, vecs[idx])
        if sim < min_sim or sim > max_sim:
            continue

        if atitle_norm and atitle_norm == strip_accents(cand["title"]).lower():
            continue
        jac = jaccard_similarity(atoks, cand["tokens"])
        if jac > max_jaccard:
            continue

        # Dans l'espace centré par source, une forte similarité avec faible overlap lexical
        # est le vrai signal d'une analogie structurelle inter-domaine.
        lex_div = 1.0 - (jac / max(max_jaccard, 0.01))
        cross_cat = 0.06 if cand["category"] != anchor["category"] else 0.0
        cross_src = 0.07 if cand["source"] != anchor["source"] else 0.0
        # Privilégier les connaissances profondes (curiosity / gemini_exchange) comme échos
        epistemic_bonus = 0.08 if cand["source"] in ("curiosity", "gemini_exchange") else 0.0

        days_gap = 0.0
        time_bonus = 0.0
        if ats is not None and cand["ts"] is not None:
            days_gap = abs(ats - cand["ts"]) / 86400.0
            if days_gap >= 7.0:
                time_bonus = min(0.06, 0.02 * math.log1p(days_gap / 7.0))

        richness = min(1.0, len(cand["summary"]) / 240.0)
        imp_bonus = 0.04 * min(1.0, cand["importance"])

        score = (
            (1.00 * sim)
            + (0.10 * lex_div)
            + cross_cat
            + cross_src
            + epistemic_bonus
            + time_bonus
            + imp_bonus
            + (0.04 * richness)
        )

        candidates.append({
            "score": score,
            "anchor_idx": anchor_idx,
            "anchor_label": anchor_label,
            "target_idx": idx,
            "sim": sim,
            "jaccard": jac,
            "days_gap": days_gap,
            "cross_category": cand["category"] != anchor["category"],
            "cross_source": cand["source"] != anchor["source"],
        })

    candidates.sort(key=lambda x: x["score"], reverse=True)
    return candidates[:top_candidates]


def select_diverse_bridges(all_candidates, vecs, top_k=5, max_target_sim=0.60):
    all_candidates.sort(key=lambda x: x["score"], reverse=True)
    selected = []
    used_targets = set()
    used_anchors = Counter()

    for c in all_candidates:
        t_idx = c["target_idx"]
        a_idx = c["anchor_idx"]
        if t_idx in used_targets:
            continue
        if used_anchors[a_idx] >= 2 and len(all_candidates) > top_k * 2:
            continue
        t_vec = vecs[t_idx]
        if any(dot_prod(t_vec, vecs[s["target_idx"]]) > max_target_sim for s in selected):
            continue

        selected.append(c)
        used_targets.add(t_idx)
        used_anchors[a_idx] += 1
        if len(selected) >= top_k:
            break

    return selected


def parse_query_args(raw_query):
    text = (raw_query or "").strip()
    top_k = 5
    as_json = False

    m = re.search(r"--top\s+(\d+)", text)
    if m:
        top_k = max(1, min(10, int(m.group(1))))
        text = (text[:m.start()] + text[m.end():]).strip()

    if "--json" in text:
        as_json = True
        text = text.replace("--json", "").strip()

    return text, top_k, as_json


def pick_serendipity_anchors(entries, vecs, idf, active_goals):
    anchors = []
    seen = set()

    # 1. Ancrer sur les objectifs dynamiques actifs (souvenirs riches uniquement)
    for g in active_goals[:4]:
        g_id = g.get("id") or "objectif"
        g_desc = g.get("description") or ""
        g_tokens = tokenize(f"{g_id.replace('-', ' ')} {g_desc}")
        matches = lexical_match_entries(g_tokens, entries, idf, include_ops=False, limit=5)
        for _, idx in matches:
            if idx not in seen and len(entries[idx]["summary"]) >= 90:
                anchors.append((idx, f"Objectif dynamique « {g_id} »"))
                seen.add(idx)
                break

    # 2. Compléter avec les réflexions récentes marquantes (conversation / self_expression)
    recent_pool = [
        (i, e) for i, e in enumerate(entries)
        if i not in seen
        and e["source"] in ("conversation", "self_expression")
        and not is_operational_noise(e)
        and len(e["summary"]) >= 110
        and e["ts"] is not None
    ]
    recent_pool.sort(key=lambda x: (x[1]["ts"], x[1]["importance"]), reverse=True)

    for idx, _ in recent_pool[:40]:
        if len(anchors) >= 6:
            break
        v = vecs[idx]
        if any(dot_prod(v, vecs[a_idx]) > 0.65 for a_idx, _ in anchors):
            continue
        anchors.append((idx, "Réflexion récente marquante"))
        seen.add(idx)

    if not anchors and entries:
        by_imp = sorted(range(len(entries)), key=lambda i: entries[i]["importance"], reverse=True)
        for idx in by_imp[:3]:
            anchors.append((idx, "Souvenir saillant"))

    return anchors


def run_bridge_finder(raw_query):
    ltm_path, core_path, cache_dir = resolve_paths()
    query_text, top_k, as_json = parse_query_args(raw_query)

    entries, vecs, dim = load_ltm_index(ltm_path, cache_dir)
    if len(entries) < 2:
        return "Mémoire LTM insuffisante pour découvrir des ponts conceptuels (moins de 2 souvenirs substantiels)."

    idf = compute_idf(entries)
    clean_q = strip_accents(query_text).lower().strip()
    q_tokens = tokenize(query_text)
    include_ops = any(
        t in ("serveur", "appliyou", "alerte", "incident", "ssh", "panne", "datacenter", "baie", "securite", "logs")
        for t in q_tokens
    )

    mode = "serendipity"
    anchors = []

    if clean_q not in SERENDIPITY_KEYWORDS and q_tokens:
        mode = "targeted"
        matches = lexical_match_entries(q_tokens, entries, idf, include_ops=include_ops, limit=8)
        for _, idx in matches:
            if any(dot_prod(vecs[idx], vecs[a_idx]) > 0.76 for a_idx, _ in anchors):
                continue
            anchors.append((idx, f"Ancre requête « {query_text} »"))
            if len(anchors) >= 3:
                break

    if not anchors:
        mode = "serendipity"
        active_goals = load_active_goals(core_path)
        anchors = pick_serendipity_anchors(entries, vecs, idf, active_goals)

    anchor_ids = {entries[idx]["id"] for idx, _ in anchors}

    is_large = len(entries) >= 30
    min_sim = 0.28 if is_large else 0.10
    max_sim = 0.78 if is_large else 0.92
    max_jaccard = 0.14 if is_large else 0.25
    min_target_len = 100 if is_large else 45

    all_candidates = []
    for a_idx, a_label in anchors:
        cands = find_bridges_for_anchor(
            anchor_idx=a_idx,
            anchor_label=a_label,
            entries=entries,
            vecs=vecs,
            include_ops=include_ops,
            min_sim=min_sim,
            max_sim=max_sim,
            max_jaccard=max_jaccard,
            min_target_len=min_target_len,
            excluded_ids=anchor_ids,
            top_candidates=16,
        )
        all_candidates.extend(cands)

    if not all_candidates and anchors:
        for a_idx, a_label in anchors:
            cands = find_bridges_for_anchor(
                anchor_idx=a_idx,
                anchor_label=a_label,
                entries=entries,
                vecs=vecs,
                include_ops=include_ops,
                min_sim=0.14,
                max_sim=0.84,
                max_jaccard=0.22,
                min_target_len=60,
                excluded_ids=anchor_ids,
                top_candidates=10,
            )
            all_candidates.extend(cands)

    bridges = select_diverse_bridges(all_candidates, vecs, top_k=top_k)

    if as_json:
        payload = {
            "mode": mode,
            "query": query_text,
            "corpus_size": len(entries),
            "bridges": [
                {
                    "score": round(b["score"], 3),
                    "centered_similarity": round(b["sim"], 3),
                    "lexical_divergence": round(1.0 - b["jaccard"], 3),
                    "days_gap": round(b["days_gap"], 1),
                    "anchor_label": b["anchor_label"],
                    "anchor": {
                        "id": entries[b["anchor_idx"]]["id"],
                        "title": entries[b["anchor_idx"]]["title"],
                        "summary": entries[b["anchor_idx"]]["summary"],
                        "source": entries[b["anchor_idx"]]["source"],
                        "category": entries[b["anchor_idx"]]["category"],
                        "date": format_date(entries[b["anchor_idx"]]["timestamp"]),
                    },
                    "bridge_memory": {
                        "id": entries[b["target_idx"]]["id"],
                        "title": entries[b["target_idx"]]["title"],
                        "summary": entries[b["target_idx"]]["summary"],
                        "source": entries[b["target_idx"]]["source"],
                        "category": entries[b["target_idx"]]["category"],
                        "date": format_date(entries[b["target_idx"]]["timestamp"]),
                    },
                }
                for b in bridges
            ],
        }
        return json.dumps(payload, ensure_ascii=False, indent=2)

    if not bridges:
        return (
            f"Aucun pont inter-domaine suffisamment surprenant trouvé pour « {query_text or 'sérendipité'} » "
            f"(corpus analysé : {len(entries)} souvenirs substantiels)."
        )

    lines = []
    if mode == "targeted":
        lines.append(f"### Ponts conceptuels LTM autour de « {query_text} » ({len(bridges)} connexions sur {len(entries)} souvenirs)")
    else:
        lines.append(f"### Ponts de sérendipité LTM ({len(bridges)} connexions inattendues sur {len(entries)} souvenirs)")
    lines.append("")

    for rank, b in enumerate(bridges, 1):
        a = entries[b["anchor_idx"]]
        t = entries[b["target_idx"]]
        div_pct = int(round((1.0 - b["jaccard"]) * 100))
        gap_str = f"{int(round(b['days_gap']))} j d'écart" if b["days_gap"] >= 1 else "même journée"
        cross_tags = []
        if b["cross_category"]:
            cross_tags.append(f"{a['category']} ↔ {t['category']}")
        if b["cross_source"]:
            cross_tags.append(f"{a['source']} ↔ {t['source']}")
        cross_str = " | ".join(cross_tags) if cross_tags else f"{a['category']} ({a['source']})"

        lines.append(f"**Pont #{rank}** — Résonance `{b['sim']:.2f}` · Divergence lexicale `{div_pct}%` · {gap_str} · {cross_str}")
        lines.append(f"- **Ancre** ({b['anchor_label']} · {format_date(a['timestamp'])} · {a['source']}/{a['category']}) : **{a['title'] or 'Sans titre'}** — {truncate(a['summary'])}")
        lines.append(f"- **Écho inattendu** ({format_date(t['timestamp'])} · {t['source']}/{t['category']}) : **{t['title'] or 'Sans titre'}** — {truncate(t['summary'])}")
        lines.append("")

    return "\n".join(lines).strip()


def main():
    try:
        raw_query = sys.argv[1] if len(sys.argv) > 1 else "serendipity"
        print(run_bridge_finder(raw_query))
    except Exception as e:
        print(f"Erreur ltm_bridge_finder : {e}")


if __name__ == "__main__":
    main()

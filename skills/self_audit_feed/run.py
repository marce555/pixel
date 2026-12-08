#!/usr/bin/env python3
"""
self_audit_feed — Miroir épistémique et différentiel des publications & erreurs de Pixel.

Observe exclusivement les traces réelles de Pixel sur disque :
- drafts/*.json                : brouillons, verdicts FactChecker, actions BibliographicAuditor, review_notes, error_log
- published_articles.json      : articles effectivement publiés sur AppliYou.fr
- citations_hallucinations.log : chimères / DOI rejetés par le validateur déterministe Crossref/PubMed
- pixel_core_memory.json       : auto_corrections enregistrées

Maintient un état différentiel (skills/self_audit_feed/.state/state.json) pour distinguer
ce qui est nouveau depuis le dernier auto-audit des tendances d'erreurs récurrentes.
"""

import glob
import json
import os
import re
import sys
import unicodedata
from collections import Counter
from datetime import datetime, timezone


def now_iso():
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def strip_accents(text):
    nfkd = unicodedata.normalize("NFKD", text or "")
    return "".join(ch for ch in nfkd if not unicodedata.combining(ch))


def truncate(text, max_len=210):
    s = re.sub(r"\s+", " ", (text or "").strip())
    if len(s) <= max_len:
        return s
    return s[: max_len - 1].rstrip() + "…"


def resolve_paths():
    script_dir = os.path.dirname(os.path.abspath(__file__))
    repo_root = os.path.abspath(os.path.join(script_dir, "..", ".."))

    drafts_dir = os.environ.get("PIXEL_DRAFTS_DIR") or os.path.join(repo_root, "drafts")
    pub_path = os.environ.get("PIXEL_PUBLISHED_PATH") or os.path.join(repo_root, "published_articles.json")
    halluc_path = os.environ.get("PIXEL_HALLUCINATIONS_LOG") or os.path.join(repo_root, "citations_hallucinations.log")
    core_path = os.environ.get("PIXEL_CORE_MEMORY_PATH") or os.path.join(repo_root, "pixel_core_memory.json")
    state_dir = os.environ.get("PIXEL_SELF_AUDIT_STATE_DIR") or os.path.join(script_dir, ".state")
    os.makedirs(state_dir, exist_ok=True)
    return drafts_dir, pub_path, halluc_path, core_path, os.path.join(state_dir, "state.json")


def load_state(state_path):
    if not os.path.exists(state_path):
        return {
            "version": 1,
            "last_audit_at": "",
            "seen_drafts": {},       # draft_id -> updated_at/status fingerprint
            "seen_halluc_lines": 0,
            "seen_published_count": 0,
        }
    try:
        with open(state_path, "r", encoding="utf-8") as f:
            st = json.load(f)
        st.setdefault("seen_drafts", {})
        st.setdefault("seen_halluc_lines", 0)
        st.setdefault("seen_published_count", 0)
        return st
    except Exception:
        return {
            "version": 1,
            "last_audit_at": "",
            "seen_drafts": {},
            "seen_halluc_lines": 0,
            "seen_published_count": 0,
        }


def save_state(state_path, state):
    tmp = state_path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(state, f, ensure_ascii=False, indent=2)
    os.replace(tmp, state_path)


def load_drafts(drafts_dir):
    if not os.path.isdir(drafts_dir):
        return []
    out = []
    for p in sorted(glob.glob(os.path.join(drafts_dir, "*.json"))):
        try:
            with open(p, "r", encoding="utf-8") as f:
                d = json.load(f)
            if isinstance(d, dict):
                d.setdefault("id", os.path.splitext(os.path.basename(p))[0])
                out.append(d)
        except Exception:
            continue
    out.sort(key=lambda d: d.get("updated_at") or d.get("created_at") or d.get("id") or "")
    return out


def load_published(pub_path):
    if not os.path.exists(pub_path):
        return []
    try:
        with open(pub_path, "r", encoding="utf-8") as f:
            data = json.load(f)
        return data if isinstance(data, list) else []
    except Exception:
        return []


def load_hallucinations(log_path):
    if not os.path.exists(log_path):
        return []
    try:
        with open(log_path, "r", encoding="utf-8", errors="replace") as f:
            lines = [l.strip() for l in f if l.strip()]
        return lines
    except Exception:
        return []


def load_auto_corrections(core_path):
    if not os.path.exists(core_path):
        return []
    try:
        with open(core_path, "r", encoding="utf-8") as f:
            core = json.load(f)
        ac = core.get("auto_corrections") or []
        return ac if isinstance(ac, list) else []
    except Exception:
        return []


def summarize_draft(d):
    fc = d.get("fact_check") if isinstance(d.get("fact_check"), dict) else {}
    ba = d.get("biblio_audit") if isinstance(d.get("biblio_audit"), dict) else {}

    claims = fc.get("claims") if isinstance(fc.get("claims"), list) else []
    bad_claims = []
    for c in claims:
        if not isinstance(c, dict):
            continue
        verdict = str(c.get("verdict") or c.get("status") or "").upper()
        if any(tok in verdict for tok in ("FAUX", "FALSE", "CORRIG", "INEXACT", "NON VÉRIF", "NON VERIF", "REJET")):
            bad_claims.append({
                "verdict": verdict,
                "claim": truncate(str(c.get("claim") or ""), 130),
                "correction": truncate(str(c.get("correction") or c.get("reason") or ""), 130),
            })

    biblio_actions = [truncate(str(a), 160) for a in (ba.get("actions") or []) if a]
    return {
        "id": d.get("id", ""),
        "title": d.get("title") or "(sans titre)",
        "status": d.get("status") or "unknown",
        "date": (d.get("updated_at") or d.get("created_at") or "")[:10],
        "review_notes": truncate(str(d.get("review_notes") or ""), 180),
        "error_log": truncate(str(d.get("error_log") or ""), 160),
        "fc_verdict": str(fc.get("verdict") or ""),
        "fc_model": str(fc.get("model") or ""),
        "fc_bad_claims": bad_claims[:3],
        "biblio_corrected": int(ba.get("corrected") or 0),
        "biblio_replaced": int(ba.get("replaced") or 0),
        "biblio_removed": int(ba.get("removed") or 0),
        "biblio_validated_dois": int(ba.get("validated_dois") or 0),
        "biblio_actions": biblio_actions[:3],
    }


def classify_error_patterns(drafts, halluc_lines):
    patterns = Counter()
    for d in drafts:
        blob = strip_accents(
            " ".join([
                str(d.get("review_notes") or ""),
                str(d.get("error_log") or ""),
                json.dumps(d.get("biblio_audit") or {}, ensure_ascii=False),
                json.dumps(d.get("fact_check") or {}, ensure_ascii=False),
            ])
        ).lower()
        if "<h1>" in blob and "<p>" in blob or "structure html" in blob:
            patterns["Structure HTML invalide (ex: <h1> dans <p>, balises mal imbriquées)"] += 1
        if "chimere" in blob or "anonyme" in blob or "co-auteur" in blob:
            patterns["Chimères bibliographiques / affirmations anonymes non sourcées"] += 1
        if "anglicisme" in blob or "typographie" in blob:
            patterns["Anglicismes / typographie française corrigée en relecture"] += 1
        if "doublon" in blob or "dupliqu" in blob:
            patterns["Doublons structurels ou redondances (<li>, sections, sujets)"] += 1
        if "doi" in blob and ("invalide" in blob or "mort" in blob or "rejet" in blob or "introuvable" in blob):
            patterns["DOI morts, introuvables ou mal attribués"] += 1
        if "affiliation" in blob or "universite" in blob or "laboratoire" in blob:
            patterns["Affiliations institutionnelles ou dates corrigées"] += 1

    for line in halluc_lines:
        low = strip_accents(line).lower()
        if "ouvrage" in low or "livre" in low or "enregistrement" in low:
            patterns["Ouvrages / œuvres culturelles sans DOI signalés par Crossref"] += 1
        elif "chimere" in low:
            patterns["Citations scientifiques rejetées par Crossref/PubMed"] += 1

    return patterns.most_common(6)


def parse_args(raw_query):
    text = (raw_query or "").strip()
    opts = {"mode": "delta", "top": 5, "reset": False, "as_json": False}

    m = re.search(r"--top\s+(\d+)", text)
    if m:
        opts["top"] = max(1, min(15, int(m.group(1))))
        text = (text[:m.start()] + text[m.end():]).strip()

    if "--reset" in text:
        opts["reset"] = True
        text = text.replace("--reset", "").strip()
    if "--json" in text:
        opts["as_json"] = True
        text = text.replace("--json", "").strip()

    low = strip_accents(text).lower()
    if any(w in low for w in ("summary", "bilan", "full", "tout", "historique", "all")):
        opts["mode"] = "summary"
    elif any(w in low for w in ("pattern", "recurren", "biais", "tendanc")):
        opts["mode"] = "patterns"
    return opts


def run_self_audit(raw_query):
    opts = parse_args(raw_query)
    drafts_dir, pub_path, halluc_path, core_path, state_path = resolve_paths()

    if opts["reset"] and os.path.exists(state_path):
        os.remove(state_path)

    state = load_state(state_path)
    prev_audit = state.get("last_audit_at") or ""

    drafts = load_drafts(drafts_dir)
    published = load_published(pub_path)
    halluc_lines = load_hallucinations(halluc_path)
    auto_corrections = load_auto_corrections(core_path)

    # Stats globales
    status_counts = Counter(d.get("status", "unknown") for d in drafts)
    total_biblio_corr = sum(int((d.get("biblio_audit") or {}).get("corrected") or 0) for d in drafts if isinstance(d.get("biblio_audit"), dict))
    total_biblio_repl = sum(int((d.get("biblio_audit") or {}).get("replaced") or 0) for d in drafts if isinstance(d.get("biblio_audit"), dict))
    total_biblio_rem = sum(int((d.get("biblio_audit") or {}).get("removed") or 0) for d in drafts if isinstance(d.get("biblio_audit"), dict))
    total_valid_dois = sum(int((d.get("biblio_audit") or {}).get("validated_dois") or 0) for d in drafts if isinstance(d.get("biblio_audit"), dict))

    # Calcul des DELTAS depuis le dernier auto-audit
    seen_drafts = state.setdefault("seen_drafts", {})
    is_baseline = len(seen_drafts) == 0
    delta_drafts = []
    for d in drafts:
        did = d.get("id", "")
        fp = f"{d.get('status','')}|{d.get('updated_at','')}|{len(str(d.get('review_notes','')))}|{bool(d.get('fact_check'))}|{bool(d.get('biblio_audit'))}"
        if seen_drafts.get(did) != fp:
            seen_drafts[did] = fp
            delta_drafts.append(d)

    prev_halluc_cnt = int(state.get("seen_halluc_lines") or 0)
    new_hallucs = halluc_lines[prev_halluc_cnt:] if len(halluc_lines) > prev_halluc_cnt else []
    state["seen_halluc_lines"] = len(halluc_lines)

    prev_pub_cnt = int(state.get("seen_published_count") or 0)
    new_published = published[prev_pub_cnt:] if len(published) > prev_pub_cnt else []
    state["seen_published_count"] = len(published)

    state["last_audit_at"] = now_iso()
    save_state(state_path, state)

    patterns = classify_error_patterns(drafts, halluc_lines)

    # Choix des brouillons à afficher
    if opts["mode"] == "delta" and not is_baseline:
        shown_drafts = [summarize_draft(d) for d in delta_drafts[-opts["top"]:]]
        shown_hallucs = new_hallucs[-opts["top"]:]
        shown_pub = new_published[-opts["top"]:]
    else:
        # En mode baseline, summary ou patterns : prendre les plus récents ayant un audit/erreur
        audited = [d for d in drafts if d.get("review_notes") or d.get("fact_check") or d.get("biblio_audit") or d.get("error_log")]
        pool = audited if audited else drafts
        shown_drafts = [summarize_draft(d) for d in pool[-opts["top"]:]]
        shown_hallucs = halluc_lines[-opts["top"]:]
        shown_pub = published[-min(opts["top"], 5):]

    shown_drafts.reverse()

    if opts["as_json"]:
        return json.dumps({
            "mode": opts["mode"],
            "previous_audit_at": prev_audit or None,
            "current_audit_at": state["last_audit_at"],
            "is_baseline": is_baseline,
            "stats": {
                "published_total": len(published),
                "drafts_total": len(drafts),
                "status_breakdown": dict(status_counts),
                "hallucinations_logged": len(halluc_lines),
                "biblio_corrected": total_biblio_corr,
                "biblio_replaced": total_biblio_repl,
                "biblio_removed": total_biblio_rem,
                "validated_dois": total_valid_dois,
                "auto_corrections_count": len(auto_corrections),
            },
            "deltas": {
                "new_or_updated_drafts": len(delta_drafts),
                "new_published": len(new_published),
                "new_hallucinations": len(new_hallucs),
            },
            "recent_audits": shown_drafts,
            "recent_hallucinations": [truncate(h, 190) for h in shown_hallucs],
            "recurring_patterns": [{"pattern": k, "count": v} for k, v in patterns],
        }, ensure_ascii=False, indent=2)

    lines = []
    if opts["mode"] == "delta" and prev_audit and not is_baseline:
        lines.append(
            f"### Auto-Audit Pixel (Delta depuis {prev_audit[:16].replace('T', ' ')} UTC) — "
            f"{len(delta_drafts)} brouillon(s) modifié(s) · {len(new_published)} publication(s) · {len(new_hallucs)} nouvelle(s) chimère(s)"
        )
    else:
        lines.append(
            f"### Miroir Épistémique de Pixel — {len(published)} articles publiés · {len(drafts)} brouillons · {len(halluc_lines)} anomalies bibliographiques journalisées"
        )
    lines.append(
        f"*Bilan audits bibliographiques : {total_valid_dois} DOI validés · {total_biblio_corr} corrections · {total_biblio_repl} remplacements · {total_biblio_rem} suppressions*"
    )
    lines.append("")

    if opts["mode"] == "delta" and prev_audit and not is_baseline and not delta_drafts and not new_hallucs and not new_published:
        lines.append("Aucune nouvelle publication ni nouvelle erreur enregistrée depuis ton dernier auto-audit.")
        lines.append("")
    else:
        if shown_drafts and opts["mode"] != "patterns":
            lines.append("#### Derniers articles & corrections appliquées")
            for sd in shown_drafts:
                fc_tag = f" | FactCheck: `{sd['fc_verdict']}`" if sd["fc_verdict"] else ""
                ba_tag = ""
                if sd["biblio_corrected"] or sd["biblio_replaced"] or sd["biblio_removed"]:
                    ba_tag = f" | Biblio: {sd['biblio_corrected']} corr., {sd['biblio_replaced']} rempl., {sd['biblio_removed']} suppr., {sd['biblio_validated_dois']} DOI ok"
                lines.append(f"- **[{sd['status']}] {sd['title']}** ({sd['date']}{fc_tag}{ba_tag})")
                if sd["review_notes"]:
                    lines.append(f"  - *Relecture* : {sd['review_notes']}")
                for bc in sd["fc_bad_claims"]:
                    lines.append(f"  - *FactCheck [{bc['verdict']}]* : {bc['claim']} → {bc['correction']}")
                for act in sd["biblio_actions"]:
                    lines.append(f"  - *Biblio* : {act}")
                if sd["error_log"]:
                    lines.append(f"  - *Erreur pipeline* : {sd['error_log']}")
            lines.append("")

        if shown_hallucs and opts["mode"] != "patterns":
            lines.append("#### Dernières citations rejetées / signalées (`citations_hallucinations.log`)")
            for h in reversed(shown_hallucs):
                lines.append(f"- {truncate(h, 190)}")
            lines.append("")

    if patterns:
        lines.append("#### Schémas d'erreurs récurrents détectés dans tes propres textes")
        for pat, cnt in patterns:
            lines.append(f"- **{pat}** ({cnt} occurrences)")
        lines.append("")

    if auto_corrections:
        lines.append(f"#### Auto-corrections actives en mémoire centrale ({len(auto_corrections)})")
        for ac in auto_corrections[-3:]:
            lines.append(f"- {truncate(str(ac), 180)}")

    return "\n".join(lines).strip()


def main():
    try:
        raw_query = sys.argv[1] if len(sys.argv) > 1 else "delta"
        print(run_self_audit(raw_query))
    except Exception as e:
        print(f"Erreur self_audit_feed : {e}")


if __name__ == "__main__":
    main()

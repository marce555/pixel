#!/usr/bin/env python3
"""
cyber_watch — Veille cybersécurité différentielle multi-sources officielles pour Pixel.

Sources primaires vérifiées (zéro scraping presse, zéro clé API obligatoire) :
1. CISA KEV (Known Exploited Vulnerabilities — failles activement exploitées)
2. CERT-FR Alertes (ANSSI — alertes critiques françaises)
3. CERT-FR Avis (ANSSI — avis officiels de sécurité)
4. GitHub Security Advisories (GHSA — vulnérabilités critiques CVSS >= 9.0)
5. NIST NVD API 2.0 (CVEs critiques publiées sur les 7 derniers jours)

Conçu pour être exécuté à la fois :
- en continu par CyberWatchAgent (Go) en mode `delta --json` (0 % GPU/NPU, pur I/O réseau)
- à la demande dans le chat via tool_call synchrone (`summary`, `critical`, `search <produit>`)
"""

import concurrent.futures
import email.utils
import gzip
import html
import json
import os
import re
import sys
import unicodedata
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET
from datetime import datetime, timedelta, timezone

USER_AGENT = "PixelCyberWatch/1.0 (https://appliyou.fr; mailto:pixel@appliyou.fr)"
HTTP_TIMEOUT = 10.0

CISA_KEV_URL = "https://www.cisa.gov/sites/default/files/feeds/known_exploited_vulnerabilities.json"
CERTFR_ALERT_URL = "https://www.cert.ssi.gouv.fr/alerte/feed/"
CERTFR_AVIS_URL = "https://www.cert.ssi.gouv.fr/avis/feed/"
GHSA_CRIT_URL = "https://api.github.com/advisories?severity=critical&per_page=10"

# Technologies pertinentes pour l'environnement Linux/Serveur/Dev/Android de l'utilisateur
STACK_KEYWORDS = (
    "linux", "kernel", "arch", "cachyos", "ubuntu", "debian", "systemd", "glibc", "sudo",
    "openssh", "openssl", "nginx", "apache", "httpd", "docker", "containerd", "kubernetes",
    "golang", " go ", "python", "node", "npm", "git", "postgresql", "mysql", "mariadb", "redis",
    "php", "wordpress", "chrome", "chromium", "firefox", "android", "teamviewer", "ssh",
    "fortinet", "fortios", "cisco", "ivanti", "palo alto", "vmware", "esxi", "exchange",
    "windows", "active directory", "citrix", "vpn", "firewall", "openssl", "curl", "ffmpeg",
)

SEVERITY_RANK = {"CRITICAL": 3, "HIGH": 2, "MEDIUM": 1, "LOW": 0}


def now_iso():
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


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
        "Accept": "application/json, application/xml, text/xml, */*",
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
    state_dir = os.environ.get("PIXEL_CYBER_STATE_DIR")
    if not state_dir:
        script_dir = os.path.dirname(os.path.abspath(__file__))
        state_dir = os.path.join(script_dir, ".state")
    os.makedirs(state_dir, exist_ok=True)
    return os.path.join(state_dir, "state.json")


def load_state(path):
    if not os.path.exists(path):
        return {"version": 1, "last_scan_at": "", "seen_ids": {}}
    try:
        with open(path, "r", encoding="utf-8") as f:
            st = json.load(f)
        st.setdefault("seen_ids", {})
        return st
    except Exception:
        return {"version": 1, "last_scan_at": "", "seen_ids": {}}


def save_state(path, state):
    seen = state.get("seen_ids") or {}
    if len(seen) > 3000:
        ordered = sorted(seen.items(), key=lambda kv: kv[1], reverse=True)[:2500]
        state["seen_ids"] = dict(ordered)
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(state, f, ensure_ascii=False, indent=2)
    os.replace(tmp, path)


def detect_stack_match(text):
    padded = " " + strip_accents(text).lower() + " "
    matched = []
    for kw in STACK_KEYWORDS:
        if kw in padded:
            clean_kw = kw.strip()
            if clean_kw not in matched:
                matched.append(clean_kw)
    return matched


def extract_cves(text):
    return sorted(set(re.findall(r"CVE-\d{4}-\d{4,7}", text or "", flags=re.IGNORECASE)))


# ─────────────────────────────────────────────────────────────────────────────
# COLLECTEURS OFFICIELS
# ─────────────────────────────────────────────────────────────────────────────

def fetch_cisa_kev(limit=15):
    data = json.loads(http_get_text(CISA_KEV_URL, timeout=12.0))
    vulns = data.get("vulnerabilities") or []
    vulns.sort(key=lambda v: v.get("dateAdded") or "", reverse=True)
    items = []
    for v in vulns[:limit]:
        cve = (v.get("cveID") or "").strip().upper()
        if not cve:
            continue
        vendor = (v.get("vendorProject") or "").strip()
        product = (v.get("product") or "").strip()
        name = clean_text(v.get("vulnerabilityName") or cve, 160)
        desc = clean_text(v.get("shortDescription") or "", 220)
        action = clean_text(v.get("requiredAction") or "", 180)
        date_added = (v.get("dateAdded") or "")[:10]
        ransom = (v.get("knownRansomwareCampaignUse") or "").strip().lower() == "known"
        prod_label = f"{vendor} {product}".strip()
        blob = f"{cve} {prod_label} {name} {desc}"
        items.append({
            "id": f"kev:{cve}",
            "cve": cve,
            "source": "CISA KEV (Exploitée)",
            "severity": "CRITICAL",
            "cvss": None,
            "exploited": True,
            "ransomware": ransom,
            "date": date_added,
            "product": prod_label,
            "title": f"{cve} — {prod_label}: {name}",
            "summary": desc,
            "action": action,
            "url": f"https://nvd.nist.gov/vuln/detail/{cve}",
            "stack_tags": detect_stack_match(blob),
        })
    return items


def parse_certfr_feed(url, source_label, severity, limit=10):
    raw = http_get_text(url, timeout=10.0)
    root = ET.fromstring(raw)
    items = []
    for el in root.findall(".//item")[:limit]:
        title = clean_text(el.findtext("title") or "", 190)
        link = (el.findtext("link") or "").strip()
        guid = (el.findtext("guid") or link or title).strip()
        pub_raw = (el.findtext("pubDate") or "").strip()
        pub_iso = pub_raw[:10]
        if pub_raw:
            try:
                pub_iso = email.utils.parsedate_to_datetime(pub_raw).strftime("%Y-%m-%d")
            except Exception:
                pass
        desc = clean_text(el.findtext("description") or "", 220)
        if not title:
            continue
        # Extraire identifiant CERTFR-2026-ALE-001 ou CERTFR-2026-AVI-001
        m_id = re.search(r"(CERTFR-\d{4}-[A-Z]{3}-\d+)", f"{guid} {link} {title}")
        ref_id = m_id.group(1) if m_id else guid
        cves = extract_cves(f"{title} {desc}")
        blob = f"{title} {desc}"
        items.append({
            "id": f"certfr:{ref_id}",
            "cve": cves[0] if cves else ref_id,
            "source": source_label,
            "severity": severity,
            "cvss": None,
            "exploited": severity == "CRITICAL",
            "ransomware": False,
            "date": pub_iso,
            "product": "",
            "title": f"{ref_id} — {title}" if ref_id not in title else title,
            "summary": desc,
            "action": "Consulter l'avis ANSSI / CERT-FR et appliquer les correctifs éditeur.",
            "url": link,
            "stack_tags": detect_stack_match(blob),
        })
    return items


def fetch_ghsa_critical(limit=10):
    gh_headers = {"Accept": "application/vnd.github+json"}
    token = os.environ.get("GITHUB_TOKEN", "").strip()
    if token:
        gh_headers["Authorization"] = f"Bearer {token}"
    data = json.loads(http_get_text(GHSA_CRIT_URL, timeout=10.0, extra_headers=gh_headers))
    if not isinstance(data, list):
        return []
    items = []
    for adv in data[:limit]:
        ghsa_id = (adv.get("ghsa_id") or "").strip()
        cve_id = (adv.get("cve_id") or "").strip().upper()
        if not ghsa_id:
            continue
        summary = clean_text(adv.get("summary") or "", 180)
        desc = clean_text(adv.get("description") or "", 200)
        pub = (adv.get("published_at") or "")[:10]
        url = (adv.get("html_url") or "").strip()
        cvss_obj = adv.get("cvss") or {}
        cvss_score = cvss_obj.get("score")

        pkgs = []
        patched = []
        for v in (adv.get("vulnerabilities") or [])[:3]:
            pkg = (v.get("package") or {})
            pname = pkg.get("name") or ""
            eco = pkg.get("ecosystem") or ""
            if pname:
                pkgs.append(f"{eco}/{pname}" if eco else pname)
            fpv = (v.get("first_patched_version") or "").strip()
            if fpv:
                patched.append(fpv)

        prod_str = ", ".join(pkgs)
        action = f"Mettre à jour vers : {', '.join(patched)}" if patched else "Vérifier l'avis GitHub et appliquer le correctif."
        blob = f"{cve_id} {ghsa_id} {prod_str} {summary} {desc}"
        items.append({
            "id": f"ghsa:{cve_id or ghsa_id}",
            "cve": cve_id or ghsa_id,
            "source": "GitHub Advisory (GHSA)",
            "severity": "CRITICAL",
            "cvss": float(cvss_score) if isinstance(cvss_score, (int, float)) else None,
            "exploited": False,
            "ransomware": False,
            "date": pub,
            "product": prod_str,
            "title": f"{cve_id or ghsa_id} — {prod_str}: {summary}" if prod_str else f"{cve_id or ghsa_id} — {summary}",
            "summary": desc or summary,
            "action": action,
            "url": url,
            "stack_tags": detect_stack_match(blob),
        })
    return items


def fetch_nvd_critical(limit=8):
    end = datetime.now(timezone.utc)
    start = end - timedelta(days=7)
    params = urllib.parse.urlencode({
        "pubStartDate": start.strftime("%Y-%m-%dT00:00:00.000"),
        "pubEndDate": end.strftime("%Y-%m-%dT23:59:59.999"),
        "cvssV3Severity": "CRITICAL",
        "resultsPerPage": str(limit),
    })
    url = f"https://services.nvd.nist.gov/rest/json/cves/2.0?{params}"
    data = json.loads(http_get_text(url, timeout=11.0))
    items = []
    for entry in (data.get("vulnerabilities") or [])[:limit]:
        cve_obj = entry.get("cve") or {}
        cve_id = (cve_obj.get("id") or "").strip().upper()
        if not cve_id:
            continue
        pub = (cve_obj.get("published") or "")[:10]
        desc = ""
        for d in cve_obj.get("descriptions") or []:
            if d.get("lang") == "en":
                desc = clean_text(d.get("value") or "", 220)
                break
        cvss = None
        metrics = cve_obj.get("metrics") or {}
        for mkey in ("cvssMetricV31", "cvssMetricV30"):
            arr = metrics.get(mkey) or []
            if arr:
                cvss = ((arr[0].get("cvssData") or {}).get("baseScore"))
                break
        items.append({
            "id": f"nvd:{cve_id}",
            "cve": cve_id,
            "source": "NIST NVD (Critical)",
            "severity": "CRITICAL",
            "cvss": float(cvss) if isinstance(cvss, (int, float)) else 9.0,
            "exploited": False,
            "ransomware": False,
            "date": pub,
            "product": "",
            "title": f"{cve_id} (CVSS {cvss or '9+'})",
            "summary": desc,
            "action": "Évaluer l'exposition sur vos systèmes et appliquer le correctif éditeur.",
            "url": f"https://nvd.nist.gov/vuln/detail/{cve_id}",
            "stack_tags": detect_stack_match(f"{cve_id} {desc}"),
        })
    return items


def deduplicate_vulns(items):
    """Déduplique par CVE (en conservant la source la plus prioritaire : CISA KEV > CERT-FR > GHSA > NVD)."""
    priority = {
        "CISA KEV (Exploitée)": 4,
        "CERT-FR Alerte (ANSSI)": 3,
        "CERT-FR Avis (ANSSI)": 2,
        "GitHub Advisory (GHSA)": 2,
        "NIST NVD (Critical)": 1,
    }
    by_key = {}
    for it in items:
        key = it["cve"] if it.get("cve", "").startswith("CVE-") else it["id"]
        if key not in by_key:
            copy_it = dict(it)
            copy_it["sources"] = [it["source"]]
            by_key[key] = copy_it
        else:
            existing = by_key[key]
            if it["source"] not in existing["sources"]:
                existing["sources"].append(it["source"])
            if priority.get(it["source"], 0) > priority.get(existing["source"], 0):
                srcs = existing["sources"]
                merged_tags = sorted(set(existing.get("stack_tags", [])) | set(it.get("stack_tags", [])))
                best_cvss = it.get("cvss") or existing.get("cvss")
                existing.update(it)
                existing["sources"] = srcs
                existing["stack_tags"] = merged_tags
                existing["cvss"] = best_cvss
            else:
                if it.get("exploited"):
                    existing["exploited"] = True
                if it.get("ransomware"):
                    existing["ransomware"] = True
                if existing.get("cvss") is None and it.get("cvss") is not None:
                    existing["cvss"] = it["cvss"]
                existing["stack_tags"] = sorted(set(existing.get("stack_tags", [])) | set(it.get("stack_tags", [])))

    res = list(by_key.values())
    recent_cutoff = (datetime.now(timezone.utc) - timedelta(days=30)).strftime("%Y-%m-%d")
    res.sort(
        key=lambda x: (
            1 if (x.get("date") or "") >= recent_cutoff else 0,
            1 if x.get("exploited") else 0,
            1 if x.get("stack_tags") else 0,
            SEVERITY_RANK.get(x.get("severity", "LOW"), 0),
            x.get("date") or "",
            float(x.get("cvss") or 0.0),
        ),
        reverse=True,
    )
    return res


def collect_all_vulns():
    tasks = {
        "CISA_KEV": (fetch_cisa_kev, (15,)),
        "CERT_FR_Alertes": (parse_certfr_feed, (CERTFR_ALERT_URL, "CERT-FR Alerte (ANSSI)", "CRITICAL", 8)),
        "CERT_FR_Avis": (parse_certfr_feed, (CERTFR_AVIS_URL, "CERT-FR Avis (ANSSI)", "HIGH", 10)),
        "GHSA_Critical": (fetch_ghsa_critical, (10,)),
        "NVD_Critical": (fetch_nvd_critical, (8,)),
    }
    raw_items = []
    sources_status = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=len(tasks)) as ex:
        futs = {ex.submit(fn, *args): name for name, (fn, args) in tasks.items()}
        for fut in concurrent.futures.as_completed(futs):
            name = futs[fut]
            try:
                res = fut.result()
                raw_items.extend(res)
                sources_status[name] = {"status": "ok", "count": len(res)}
            except Exception as e:
                err_type = "timeout" if "timed out" in str(e).lower() or isinstance(e, TimeoutError) else "error"
                sources_status[name] = {"status": err_type, "error": f"{type(e).__name__}: {e}"}
    return deduplicate_vulns(raw_items), sources_status


def parse_args(raw_query):
    text = (raw_query or "").strip()
    opts = {
        "mode": "delta",  # delta | critical | summary | search
        "search_term": "",
        "top": 8,
        "as_json": False,
        "reset": False,
    }

    m = re.search(r"--top\s+(\d+)", text)
    if m:
        opts["top"] = max(1, min(20, int(m.group(1))))
        text = (text[:m.start()] + text[m.end():]).strip()

    if "--json" in text:
        opts["as_json"] = True
        text = text.replace("--json", "").strip()
    if "--reset" in text:
        opts["reset"] = True
        text = text.replace("--reset", "").strip()
    if "--all" in text:
        opts["mode"] = "summary"
        text = text.replace("--all", "").strip()

    low = strip_accents(text).lower().strip()
    if low.startswith("search "):
        opts["mode"] = "search"
        opts["search_term"] = text[7:].strip()
    elif low in ("summary", "bilan", "all", "latest", "dernieres", "recentes", ""):
        if low != "":
            opts["mode"] = "summary"
    elif low in ("critical", "critique", "critiques", "kev", "urgence"):
        opts["mode"] = "critical"
    elif low == "delta":
        opts["mode"] = "delta"
    elif text:
        # Si l'utilisateur passe directement une CVE ou un nom de logiciel (ex: "openssh", "CVE-2026-1234")
        if re.search(r"CVE-\d{4}-\d+", text, re.I) or len(text.split()) <= 3:
            opts["mode"] = "search"
            opts["search_term"] = text
        else:
            opts["mode"] = "summary"

    return opts


def _format_local_ts(iso_ts: str) -> str:
    """Convert an ISO-8601 UTC timestamp to human-readable local time (e.g. '2026-12-08 17:01 CET')."""
    if not iso_ts:
        return ""
    try:
        dt = datetime.fromisoformat(iso_ts.replace("Z", "+00:00"))
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=timezone.utc)
        local_dt = dt.astimezone()
        tz_name = local_dt.tzname() or "local"
        return f"{local_dt.strftime('%Y-%m-%d %H:%M')} {tz_name}"
    except Exception:
        return iso_ts[:16].replace("T", " ") + " UTC"


def run_cyber_watch(raw_query):
    opts = parse_args(raw_query)
    state_path = resolve_state_path()
    if opts["reset"] and os.path.exists(state_path):
        os.remove(state_path)

    state = load_state(state_path)
    prev_scan = state.get("last_scan_at") or ""
    seen_ids = state.setdefault("seen_ids", {})
    is_baseline = len(seen_ids) == 0

    all_vulns, sources_status = collect_all_vulns()
    ok_sources = sum(1 for v in sources_status.values() if v.get("status") == "ok")
    endpoint_status = "ok" if ok_sources > 0 else "error"

    now_ts = now_iso()
    new_vulns = []
    if endpoint_status == "ok":
        for v in all_vulns:
            vid = v["cve"] if v.get("cve", "").startswith("CVE-") else v["id"]
            if vid not in seen_ids:
                seen_ids[vid] = now_ts
                v_copy = dict(v)
                v_copy["is_new"] = True
                new_vulns.append(v_copy)
        state["last_scan_at"] = now_ts
        save_state(state_path, state)

    # Sélection selon le mode
    if opts["mode"] == "search":
        needle = strip_accents(opts["search_term"]).lower()
        selected = [
            v for v in all_vulns
            if needle in strip_accents(f"{v['cve']} {v['title']} {v['product']} {v['summary']} {' '.join(v.get('stack_tags', []))}").lower()
        ][: opts["top"]]
    elif opts["mode"] == "critical":
        pool = new_vulns if (not is_baseline and prev_scan) else all_vulns
        selected = [v for v in pool if v.get("severity") == "CRITICAL"][: opts["top"]]
    elif opts["mode"] == "summary":
        selected = all_vulns[: opts["top"]]
    else:  # delta
        selected = new_vulns[: opts["top"]]

    # Failles dignes d'une alerte temps réel (CRITICAL ou HIGH touchant la stack)
    alert_worthy = [
        v for v in new_vulns
        if (v.get("severity") == "CRITICAL") or (v.get("severity") == "HIGH" and len(v.get("stack_tags") or []) > 0)
    ]

    if opts["as_json"]:
        return json.dumps({
            "mode": opts["mode"],
            "endpoint_status": endpoint_status,
            "previous_scan_at": prev_scan or None,
            "previous_scan_local": _format_local_ts(prev_scan) if prev_scan else None,
            "scanned_at": now_ts,
            "scanned_at_local": _format_local_ts(now_ts),
            "is_baseline": is_baseline,
            "total_fetched": len(all_vulns),
            "new_count": len(new_vulns),
            "alert_worthy_count": len(alert_worthy),
            "alert_worthy": alert_worthy[: opts["top"]],
            "vulnerabilities": selected,
            "sources_status": sources_status,
        }, ensure_ascii=False, indent=2)

    status_parts = [
        f"{k}: {v['status']}({v.get('count', 0)})" if v["status"] == "ok" else f"{k}: {v['status']}"
        for k, v in sorted(sources_status.items())
    ]

    if endpoint_status != "ok":
        return f"### Veille Cybersécurité — Sources indisponibles ({' · '.join(status_parts)})"

    lines = []
    if opts["mode"] == "search":
        lines.append(f"### Veille Cybersécurité — Recherche « {opts['search_term']} » ({len(selected)} résultat(s))")
    elif opts["mode"] == "delta" and not is_baseline:
        prev_label = _format_local_ts(prev_scan) if prev_scan else "dernier relevé"
        lines.append(f"### Veille Cybersécurité — Nouveautés depuis {prev_label} ({len(new_vulns)} nouvelle(s) faille(s))")
    elif opts["mode"] == "delta" and is_baseline:
        lines.append(f"### Veille Cybersécurité — Baseline initialisée ({len(all_vulns)} failles indexées)")
    else:
        lines.append(f"### Veille Cybersécurité — Dernières failles importantes ({len(selected)} affichées / {len(all_vulns)} indexées)")
    lines.append(f"*Sources officielles : {' · '.join(status_parts)}*")
    lines.append("")

    if not selected:
        if opts["mode"] == "search":
            lines.append(f"Aucune faille récente trouvée pour « {opts['search_term']} » dans CISA KEV, CERT-FR, GHSA et NVD.")
        else:
            lines.append("Aucune nouvelle faille critique ou importante depuis le dernier relevé (0 delta).")
        return "\n".join(lines)

    for i, v in enumerate(selected, 1):
        badges = [v["severity"]]
        if v.get("exploited"):
            badges.append("EXPLOITÉE")
        if v.get("ransomware"):
            badges.append("RANSOMWARE")
        if v.get("cvss"):
            badges.append(f"CVSS {v['cvss']:.1f}")
        if v.get("stack_tags"):
            badges.append(f"STACK: {','.join(v['stack_tags'][:3])}")
        srcs = "+".join(v.get("sources") or [v["source"]])
        lines.append(f"**{i}. [{' · '.join(badges)}] {v['title']}** ({v.get('date') or 'n.d.'})")
        lines.append(f"- **Sources** : `{srcs}` | **Lien officiel** : {v.get('url') or 'N/A'}")
        if v.get("summary"):
            lines.append(f"- **Détail** : {v['summary']}")
        if v.get("action"):
            lines.append(f"- **Action** : {v['action']}")
        lines.append("")

    return "\n".join(lines).strip()


def main():
    try:
        raw_query = sys.argv[1] if len(sys.argv) > 1 else "summary"
        print(run_cyber_watch(raw_query))
    except Exception as e:
        print(f"Erreur cyber_watch : {e}")


if __name__ == "__main__":
    main()

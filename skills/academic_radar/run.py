#!/usr/bin/env python3
"""
academic_radar — Recherche scientifique primaire multi-sources pour Pixel.

Interroge en parallèle 4 bases académiques ouvertes (sans clé API requise) :
- OpenAlex (index scientifique mondial, résumés reconstruits, citations, OA PDF, graphe de citations)
- arXiv (prépublications physique, IA, maths, informatique, bio quantitative, audio/DSP)
- PubMed / NCBI E-utilities (neurosciences, psychologie cognitive, biologie, médecine)
- CrossRef (DOI officiels, Nature, Science, IEEE, ACM, Cairn, revues & ouvrages)

Options acceptées dans la requête (sys.argv[1]) :
- --top N            : nombre de résultats (défaut: 6, max: 12)
- --recent           : privilégie les travaux des 3 dernières années
- --cited            : privilégie les articles fondateurs les plus cités
- --counterpoint     : cherche critiques, limites, réplications échouées et hypothèses alternatives
- --citing <DOI>     : trouve les études récentes qui citent un DOI précis (via OpenAlex)
- --sources a,b      : restreint aux sources demandées (openalex,arxiv,pubmed,crossref)
- --json             : sortie JSON structurée
"""

import concurrent.futures
import json
import math
import re
import sys
import unicodedata
import urllib.error
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET
from datetime import datetime, timezone

USER_AGENT = "PixelAcademicRadar/1.0 (https://appliyou.fr; mailto:pixel@appliyou.fr)"
HTTP_TIMEOUT = 8.0
ALL_SOURCES = ("openalex", "arxiv", "pubmed", "crossref")

STOPWORDS = {
    "a", "au", "aux", "avec", "ce", "ces", "dans", "de", "des", "du", "en", "et", "est",
    "il", "elle", "la", "le", "les", "leur", "leurs", "ou", "par", "pas", "plus", "pour",
    "que", "qui", "sa", "se", "ses", "son", "sur", "un", "une", "vos", "votre", "the",
    "and", "for", "with", "from", "that", "this", "into", "about", "or", "not", "study", "studies",
    "paper", "papers", "article", "articles", "etude", "etudes", "recherche", "scientifique",
    "scientifiques", "source", "sources", "academique", "academiques", "cherche", "trouve",
}


def strip_accents(text):
    nfkd = unicodedata.normalize("NFKD", text or "")
    return "".join(ch for ch in nfkd if not unicodedata.combining(ch))


def normalize_title(title):
    s = strip_accents(title or "").lower()
    s = re.sub(r"[^a-z0-9]+", " ", s).strip()
    return s


def normalize_doi(doi):
    if not doi:
        return ""
    d = doi.strip()
    d = re.sub(r"^https?://(dx\.)?doi\.org/", "", d, flags=re.IGNORECASE)
    d = re.sub(r"^doi:\s*", "", d, flags=re.IGNORECASE)
    return d.strip().lower()


def clean_html(text):
    if not text:
        return ""
    text = re.sub(r"<[^>]+>", " ", text)
    text = re.sub(r"\s+", " ", text)
    return text.strip()


def truncate(text, max_len=320):
    text = re.sub(r"\s+", " ", (text or "").strip())
    if len(text) <= max_len:
        return text
    return text[: max_len - 1].rstrip() + "…"


def tokenize(text):
    words = re.findall(r"[a-z0-9]{2,}", strip_accents(text).lower())
    return [w for w in words if w not in STOPWORDS]


def http_get(url, timeout=HTTP_TIMEOUT):
    req = urllib.request.Request(
        url,
        headers={
            "User-Agent": USER_AGENT,
            "Accept": "application/json, application/xml, text/xml, */*",
        },
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return resp.read().decode("utf-8", errors="replace")


def reconstruct_openalex_abstract(inverted_index):
    if not isinstance(inverted_index, dict) or not inverted_index:
        return ""
    pairs = []
    for word, positions in inverted_index.items():
        if not isinstance(positions, list):
            continue
        for pos in positions:
            if isinstance(pos, int):
                pairs.append((pos, word))
    if not pairs:
        return ""
    pairs.sort(key=lambda x: x[0])
    return " ".join(w for _, w in pairs)


def parse_openalex_work(w):
    title = (w.get("display_name") or w.get("title") or "").strip()
    if not title:
        return None
    doi = normalize_doi(w.get("doi") or "")
    year = w.get("publication_year")
    cited = int(w.get("cited_by_count") or 0)

    authors = []
    for auth in (w.get("authorships") or [])[:5]:
        name = ((auth.get("author") or {}).get("display_name") or "").strip()
        if name:
            authors.append(name)

    venue = ""
    primary_loc = w.get("primary_location") or {}
    src = primary_loc.get("source") or {}
    venue = (src.get("display_name") or "").strip()

    oa = w.get("open_access") or {}
    oa_url = (oa.get("oa_url") or primary_loc.get("pdf_url") or "").strip()
    landing_url = (primary_loc.get("landing_page_url") or "").strip()
    url = f"https://doi.org/{doi}" if doi else (landing_url or (w.get("id") or ""))

    abstract = reconstruct_openalex_abstract(w.get("abstract_inverted_index"))
    concepts = [
        c.get("display_name")
        for c in (w.get("concepts") or [])[:4]
        if isinstance(c, dict) and c.get("display_name")
    ]

    return {
        "title": clean_html(title),
        "authors": authors,
        "year": year,
        "venue": venue,
        "doi": doi,
        "url": url,
        "pdf_url": oa_url,
        "citations": cited,
        "abstract": clean_html(abstract),
        "concepts": concepts,
        "sources": ["OpenAlex"],
    }


def search_openalex(query, limit=8, mode="relevance"):
    params = {
        "search": query,
        "per-page": str(limit),
    }
    if mode == "cited":
        params["sort"] = "cited_by_count:desc"
    elif mode == "recent":
        cur_year = datetime.now(timezone.utc).year
        params["filter"] = f"from_publication_date:{cur_year - 3}-01-01"
        params["sort"] = "relevance_score:desc"
    else:
        params["sort"] = "relevance_score:desc"

    url = f"https://api.openalex.org/works?{urllib.parse.urlencode(params)}"
    raw = http_get(url)
    data = json.loads(raw)
    results = []
    for w in data.get("results") or []:
        parsed = parse_openalex_work(w)
        if parsed:
            results.append(parsed)
    return results


def search_openalex_citing(doi_str, limit=8):
    doi = normalize_doi(doi_str)
    if not doi:
        return [], None

    work_url = f"https://api.openalex.org/works/https://doi.org/{urllib.parse.quote(doi, safe='/')}"
    seed_raw = http_get(work_url)
    seed_work = json.loads(seed_raw)
    oa_id = (seed_work.get("id") or "").split("/")[-1]
    seed_parsed = parse_openalex_work(seed_work)
    if not oa_id:
        return [], seed_parsed

    params = {
        "filter": f"cites:{oa_id}",
        "sort": "publication_year:desc,cited_by_count:desc",
        "per-page": str(limit),
    }
    url = f"https://api.openalex.org/works?{urllib.parse.urlencode(params)}"
    data = json.loads(http_get(url))
    results = []
    for w in data.get("results") or []:
        parsed = parse_openalex_work(w)
        if parsed:
            results.append(parsed)
    return results, seed_parsed


def search_arxiv(query, limit=6, mode="relevance"):
    tokens = tokenize(query)
    if not tokens:
        return []
    # arXiv fonctionne mieux avec des termes concis reliés par AND (max 5 termes)
    q_expr = " AND ".join(f"all:{t}" for t in tokens[:5])
    sort_by = "submittedDate" if mode == "recent" else "relevance"
    params = {
        "search_query": q_expr,
        "start": "0",
        "max_results": str(limit),
        "sortBy": sort_by,
        "sortOrder": "descending",
    }
    url = f"https://export.arxiv.org/api/query?{urllib.parse.urlencode(params)}"
    raw = http_get(url)
    root = ET.fromstring(raw)
    ns = {"atom": "http://www.w3.org/2005/Atom", "arxiv": "http://arxiv.org/schemas/atom"}

    results = []
    for entry in root.findall("atom:entry", ns):
        title = clean_html(entry.findtext("atom:title", default="", namespaces=ns))
        if not title:
            continue
        summary = clean_html(entry.findtext("atom:summary", default="", namespaces=ns))
        entry_id = (entry.findtext("atom:id", default="", namespaces=ns) or "").strip()
        published = (entry.findtext("atom:published", default="", namespaces=ns) or "").strip()
        year = int(published[:4]) if len(published) >= 4 and published[:4].isdigit() else None

        authors = [
            (a.findtext("atom:name", default="", namespaces=ns) or "").strip()
            for a in entry.findall("atom:author", ns)[:5]
        ]
        authors = [a for a in authors if a]

        doi_el = entry.find("arxiv:doi", ns)
        doi = normalize_doi(doi_el.text if doi_el is not None else "")

        pdf_url = ""
        for link in entry.findall("atom:link", ns):
            if link.attrib.get("title") == "pdf" or link.attrib.get("type") == "application/pdf":
                pdf_url = link.attrib.get("href", "")
                break
        if not pdf_url and "/abs/" in entry_id:
            pdf_url = entry_id.replace("/abs/", "/pdf/")

        cat_el = entry.find("arxiv:primary_category", ns)
        cat = cat_el.attrib.get("term", "") if cat_el is not None else ""
        venue = f"arXiv ({cat})" if cat else "arXiv"

        results.append({
            "title": title,
            "authors": authors,
            "year": year,
            "venue": venue,
            "doi": doi,
            "url": entry_id or (f"https://doi.org/{doi}" if doi else ""),
            "pdf_url": pdf_url,
            "citations": 0,
            "abstract": summary,
            "concepts": [cat] if cat else [],
            "sources": ["arXiv"],
        })
    return results


def search_pubmed(query, limit=6, mode="relevance"):
    sort_param = "pub+date" if mode == "recent" else "relevance"
    esearch_params = urllib.parse.urlencode({
        "db": "pubmed",
        "term": query,
        "retmode": "json",
        "retmax": str(limit),
        "sort": sort_param,
    })
    search_data = json.loads(http_get(f"https://eutils.ncbi.nlm.nih.gov/entrez/eutils/esearch.fcgi?{esearch_params}"))
    id_list = (search_data.get("esearchresult") or {}).get("idlist") or []
    if not id_list:
        return []

    esum_params = urllib.parse.urlencode({
        "db": "pubmed",
        "id": ",".join(id_list),
        "retmode": "json",
    })
    sum_data = json.loads(http_get(f"https://eutils.ncbi.nlm.nih.gov/entrez/eutils/esummary.fcgi?{esum_params}"))
    res_map = sum_data.get("result") or {}

    results = []
    for pmid in id_list:
        item = res_map.get(pmid)
        if not isinstance(item, dict):
            continue
        title = clean_html(item.get("title") or "").rstrip(".")
        if not title:
            continue
        pubdate = item.get("pubdate") or ""
        ym = re.search(r"\b(19\d\d|20\d\d)\b", pubdate)
        year = int(ym.group(1)) if ym else None

        authors = [a.get("name", "").strip() for a in (item.get("authors") or [])[:5] if isinstance(a, dict)]
        authors = [a for a in authors if a]

        doi = ""
        for aid in item.get("articleids") or []:
            if isinstance(aid, dict) and aid.get("idtype") == "doi":
                doi = normalize_doi(aid.get("value") or "")
                break

        venue = (item.get("fulljournalname") or item.get("source") or "PubMed").strip()
        results.append({
            "title": title,
            "authors": authors,
            "year": year,
            "venue": venue,
            "doi": doi,
            "url": f"https://pubmed.ncbi.nlm.nih.gov/{pmid}/",
            "pdf_url": "",
            "citations": 0,
            "abstract": "",
            "concepts": [],
            "sources": ["PubMed"],
        })
    return results


def search_crossref(query, limit=6, mode="relevance"):
    params = {
        "query": query,
        "rows": str(limit),
    }
    if mode == "cited":
        params["sort"] = "is-referenced-by-count"
        params["order"] = "desc"
    elif mode == "recent":
        cur_year = datetime.now(timezone.utc).year
        params["filter"] = f"from-pub-date:{cur_year - 3}-01-01"

    url = f"https://api.crossref.org/works?{urllib.parse.urlencode(params)}"
    data = json.loads(http_get(url))
    items = (data.get("message") or {}).get("items") or []

    results = []
    for it in items:
        titles = it.get("title") or []
        title = clean_html(titles[0]) if titles else ""
        if not title:
            continue
        doi = normalize_doi(it.get("DOI") or "")

        year = None
        for date_field in ("published-print", "published-online", "issued", "created"):
            parts = ((it.get(date_field) or {}).get("date-parts") or [[]])[0]
            if parts and isinstance(parts[0], int):
                year = parts[0]
                break

        authors = []
        for a in (it.get("author") or [])[:5]:
            if not isinstance(a, dict):
                continue
            full = f"{a.get('given', '')} {a.get('family', '')}".strip() or a.get("name", "").strip()
            if full:
                authors.append(full)

        containers = it.get("container-title") or []
        venue = clean_html(containers[0]) if containers else (it.get("publisher") or "").strip()
        abstract = clean_html(it.get("abstract") or "")
        cited = int(it.get("is-referenced-by-count") or 0)

        results.append({
            "title": title,
            "authors": authors,
            "year": year,
            "venue": venue,
            "doi": doi,
            "url": f"https://doi.org/{doi}" if doi else (it.get("URL") or ""),
            "pdf_url": "",
            "citations": cited,
            "abstract": abstract,
            "concepts": [],
            "sources": ["CrossRef"],
        })
    return results


def merge_papers(papers):
    """Déduplique par DOI puis par titre normalisé, en fusionnant les métadonnées."""
    by_key = {}
    doi_to_key = {}

    for p in papers:
        doi = normalize_doi(p.get("doi") or "")
        ntitle = normalize_title(p.get("title") or "")
        if not ntitle:
            continue

        key = None
        if doi and doi in doi_to_key:
            key = doi_to_key[doi]
        elif ntitle in by_key:
            key = ntitle
        else:
            key = ntitle

        if key not in by_key:
            entry = dict(p)
            entry["doi"] = doi
            entry["sources"] = list(dict.fromkeys(p.get("sources") or []))
            by_key[key] = entry
        else:
            existing = by_key[key]
            for s in p.get("sources") or []:
                if s not in existing["sources"]:
                    existing["sources"].append(s)
            if not existing.get("doi") and doi:
                existing["doi"] = doi
                existing["url"] = f"https://doi.org/{doi}"
            if len(p.get("abstract") or "") > len(existing.get("abstract") or ""):
                existing["abstract"] = p["abstract"]
            if int(p.get("citations") or 0) > int(existing.get("citations") or 0):
                existing["citations"] = int(p["citations"])
            if not existing.get("pdf_url") and p.get("pdf_url"):
                existing["pdf_url"] = p["pdf_url"]
            if not existing.get("year") and p.get("year"):
                existing["year"] = p["year"]
            if len(p.get("authors") or []) > len(existing.get("authors") or []):
                existing["authors"] = p["authors"]
            if not existing.get("venue") and p.get("venue"):
                existing["venue"] = p["venue"]

        if doi:
            doi_to_key[doi] = key

    return list(by_key.values())


def score_and_rank(papers, query, mode="relevance"):
    q_tokens = set(tokenize(query))
    cur_year = datetime.now(timezone.utc).year

    scored = []
    for p in papers:
        t_tokens = set(tokenize(p.get("title") or ""))
        a_tokens = set(tokenize(p.get("abstract") or ""))

        title_match = len(q_tokens & t_tokens) / max(1, len(q_tokens)) if q_tokens else 0.5
        abs_match = len(q_tokens & a_tokens) / max(1, len(q_tokens)) if q_tokens else 0.3

        # Corroboration multi-bases (signal de fiabilité bibliographique fort)
        corrob = 0.22 * (len(p.get("sources") or []) - 1)

        # Impact citations (logarithmique pour ne pas écraser les prépublications récentes)
        cites = int(p.get("citations") or 0)
        cite_score = math.log1p(cites) / 8.0

        # Récence
        year = p.get("year")
        recency = 0.0
        if isinstance(year, int):
            age = max(0, cur_year - year)
            recency = max(0.0, 1.0 - (age / 12.0))

        # Bonus présence d'un résumé exploitable + DOI
        has_abs = 0.15 if len(p.get("abstract") or "") >= 80 else 0.0
        has_doi = 0.08 if p.get("doi") else 0.0

        if mode == "cited":
            score = (0.90 * title_match) + (0.40 * abs_match) + (0.75 * cite_score) + corrob + has_abs + has_doi
        elif mode == "recent":
            score = (1.00 * title_match) + (0.50 * abs_match) + (0.55 * recency) + (0.20 * cite_score) + corrob + has_abs + has_doi
        else:
            score = (1.10 * title_match) + (0.55 * abs_match) + (0.30 * cite_score) + (0.18 * recency) + corrob + has_abs + has_doi

        p_copy = dict(p)
        p_copy["score"] = round(score, 3)
        scored.append(p_copy)

    scored.sort(key=lambda x: x["score"], reverse=True)
    return scored


def parse_args(raw_query):
    text = (raw_query or "").strip()
    opts = {
        "top": 6,
        "mode": "relevance",
        "counterpoint": False,
        "citing_doi": "",
        "sources": list(ALL_SOURCES),
        "as_json": False,
    }

    m = re.search(r"--top\s+(\d+)", text)
    if m:
        opts["top"] = max(1, min(12, int(m.group(1))))
        text = (text[:m.start()] + text[m.end():]).strip()

    m = re.search(r"--citing\s+(\S+)", text)
    if m:
        opts["citing_doi"] = m.group(1).strip()
        text = (text[:m.start()] + text[m.end():]).strip()

    m = re.search(r"--sources\s+([a-zA-Z,]+)", text)
    if m:
        req = [s.strip().lower() for s in m.group(1).split(",") if s.strip().lower() in ALL_SOURCES]
        if req:
            opts["sources"] = req
        text = (text[:m.start()] + text[m.end():]).strip()

    for flag, key, val in (
        ("--recent", "mode", "recent"),
        ("--cited", "mode", "cited"),
        ("--counterpoint", "counterpoint", True),
        ("--critique", "counterpoint", True),
        ("--json", "as_json", True),
    ):
        if flag in text:
            opts[key] = val
            text = text.replace(flag, "").strip()

    text = re.sub(r"\s+", " ", text).strip()
    return text, opts


def format_authors(authors):
    if not authors:
        return "Auteurs non précisés"
    if len(authors) <= 3:
        return ", ".join(authors)
    return f"{', '.join(authors[:3])} et al."


def run_academic_radar(raw_query):
    query_text, opts = parse_args(raw_query)

    # Mode exploration du graphe de citations d'un DOI précis
    if opts["citing_doi"]:
        try:
            papers, seed = search_openalex_citing(opts["citing_doi"], limit=opts["top"] + 2)
        except Exception as e:
            return f"Erreur lors de l'exploration des citations pour '{opts['citing_doi']}' : {e}"

        papers = papers[: opts["top"]]
        if opts["as_json"]:
            return json.dumps({"mode": "citing", "seed": seed, "results": papers}, ensure_ascii=False, indent=2)

        lines = [f"### Études citant `{normalize_doi(opts['citing_doi'])}` ({len(papers)} résultats récents via OpenAlex)"]
        if seed:
            lines.append(f"- **Article source** : *{seed['title']}* ({format_authors(seed['authors'])}, {seed.get('year') or 'n.d.'} — {seed.get('citations', 0)} citations)")
        lines.append("")
        if not papers:
            lines.append("Aucun papier citant trouvé dans OpenAlex pour ce DOI.")
            return "\n".join(lines)
        for i, p in enumerate(papers, 1):
            lines.append(format_paper_md(i, p))
        return "\n".join(lines).strip()

    if not query_text:
        return "Erreur : fournis des mots-clés scientifiques (ex: 'predictive coding music expectation' ou '--citing 10.1038/...')."

    search_query = query_text
    if opts["counterpoint"]:
        search_query = f"{query_text} critique limitations challenge"

    dispatch = {
        "openalex": search_openalex,
        "arxiv": search_arxiv,
        "pubmed": search_pubmed,
        "crossref": search_crossref,
    }

    raw_papers = []
    source_status = {}

    with concurrent.futures.ThreadPoolExecutor(max_workers=len(opts["sources"])) as ex:
        fut_map = {
            ex.submit(dispatch[src], search_query, max(6, opts["top"]), opts["mode"]): src
            for src in opts["sources"]
        }
        for fut in concurrent.futures.as_completed(fut_map):
            src = fut_map[fut]
            try:
                res = fut.result()
                raw_papers.extend(res)
                source_status[src] = f"OK ({len(res)})"
            except Exception as e:
                source_status[src] = f"err ({type(e).__name__})"

    merged = merge_papers(raw_papers)
    ranked = score_and_rank(merged, query_text, mode=opts["mode"])[: opts["top"]]

    if opts["as_json"]:
        return json.dumps(
            {
                "query": query_text,
                "mode": "counterpoint" if opts["counterpoint"] else opts["mode"],
                "sources_status": source_status,
                "count": len(ranked),
                "results": ranked,
            },
            ensure_ascii=False,
            indent=2,
        )

    if not ranked:
        status_str = ", ".join(f"{k}: {v}" for k, v in sorted(source_status.items()))
        return f"Aucune étude primaire trouvée pour « {query_text} » ({status_str})."

    mode_label = "Contre-thèses & limites" if opts["counterpoint"] else {
        "recent": "Travaux récents",
        "cited": "Études fondatrices les plus citées",
        "relevance": "Pertinence multi-sources",
    }[opts["mode"]]
    status_str = " · ".join(f"{k}: {v}" for k, v in sorted(source_status.items()))

    lines = [
        f"### Academic Radar — « {query_text} » ({len(ranked)} études vérifiées · {mode_label})",
        f"*Bases interrogées : {status_str}*",
        "",
    ]
    for i, p in enumerate(ranked, 1):
        lines.append(format_paper_md(i, p))

    return "\n".join(lines).strip()


def format_paper_md(rank, p):
    year = p.get("year") or "n.d."
    venue = p.get("venue") or "Revue/Prépublication"
    cites = int(p.get("citations") or 0)
    cite_str = f" · {cites} citations" if cites > 0 else ""
    srcs = "+".join(p.get("sources") or [])
    doi_str = f" · DOI: `{p['doi']}`" if p.get("doi") else ""
    pdf_str = f" · [PDF OA]({p['pdf_url']})" if p.get("pdf_url") else ""

    block = [
        f"**{rank}. {p['title']}** ({year})",
        f"- **Auteurs** : {format_authors(p.get('authors') or [])} | **Source** : {venue}{cite_str} | **Index** : `{srcs}`",
        f"- **Lien vérifié** : {p.get('url') or 'N/A'}{doi_str}{pdf_str}",
    ]
    if p.get("abstract"):
        block.append(f"- **Résumé** : {truncate(p['abstract'], 300)}")
    block.append("")
    return "\n".join(block)


def main():
    try:
        raw_query = sys.argv[1] if len(sys.argv) > 1 else ""
        print(run_academic_radar(raw_query))
    except Exception as e:
        print(f"Erreur academic_radar : {e}")


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
import json
import unittest
from unittest import mock

import run as ar

SAMPLE_OPENALEX = json.dumps({
    "results": [
        {
            "id": "https://openalex.org/W123",
            "display_name": "Rhythmic complexity and predictive coding",
            "doi": "https://doi.org/10.3389/fpsyg.2014.01111",
            "publication_year": 2014,
            "cited_by_count": 380,
            "authorships": [
                {"author": {"display_name": "Peter Vuust"}},
                {"author": {"display_name": "Maria Witek"}},
            ],
            "primary_location": {
                "source": {"display_name": "Frontiers in Psychology"},
                "pdf_url": "https://example.org/vuust.pdf",
            },
            "open_access": {"oa_url": "https://example.org/vuust.pdf"},
            "abstract_inverted_index": {
                "Predictive": [0],
                "coding": [1],
                "explains": [2],
                "musical": [3],
                "rhythm": [4],
                "expectation": [5],
                "and": [6],
                "groove": [7],
                "perception": [8],
                "in": [9],
                "humans.": [10],
            },
            "concepts": [{"display_name": "Predictive coding"}],
        }
    ]
})

SAMPLE_ARXIV = """<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:arxiv="http://arxiv.org/schemas/atom">
  <entry>
    <id>http://arxiv.org/abs/2501.00001v1</id>
    <published>2025-01-10T00:00:00Z</published>
    <title>Neural Prediction Error in Syncopated Groove</title>
    <summary>We measure cortical prediction error responses to rhythmic syncopation.</summary>
    <author><name>Alice Martin</name></author>
    <arxiv:primary_category term="q-bio.NC"/>
    <link title="pdf" href="http://arxiv.org/pdf/2501.00001v1" type="application/pdf"/>
  </entry>
</feed>
"""

SAMPLE_PUBMED_SEARCH = json.dumps({"esearchresult": {"idlist": ["25324813"]}})
SAMPLE_PUBMED_SUMMARY = json.dumps({
    "result": {
        "25324813": {
            "title": "Rhythmic complexity and predictive coding.",
            "pubdate": "2014 Oct",
            "fulljournalname": "Frontiers in Psychology",
            "authors": [{"name": "Vuust P"}, {"name": "Witek MA"}],
            "articleids": [{"idtype": "doi", "value": "10.3389/fpsyg.2014.01111"}],
        }
    }
})

SAMPLE_CROSSREF = json.dumps({
    "message": {
        "items": [
            {
                "DOI": "10.3389/fpsyg.2014.01111",
                "title": ["Rhythmic complexity and predictive coding"],
                "published-online": {"date-parts": [[2014, 10, 1]]},
                "author": [{"given": "Peter", "family": "Vuust"}],
                "container-title": ["Frontiers in Psychology"],
                "is-referenced-by-count": 350,
            }
        ]
    }
})

SAMPLE_OPENALEX_SEED = json.dumps({
    "id": "https://openalex.org/W123",
    "display_name": "Rhythmic complexity and predictive coding",
    "doi": "https://doi.org/10.3389/fpsyg.2014.01111",
    "publication_year": 2014,
    "cited_by_count": 380,
    "authorships": [{"author": {"display_name": "Peter Vuust"}}],
    "primary_location": {"source": {"display_name": "Frontiers in Psychology"}},
    "open_access": {},
})


def fake_http_get(url, timeout=8.0):
    if "api.openalex.org/works/https://doi.org/" in url:
        return SAMPLE_OPENALEX_SEED
    if "api.openalex.org" in url:
        return SAMPLE_OPENALEX
    if "export.arxiv.org" in url:
        return SAMPLE_ARXIV
    if "esearch.fcgi" in url:
        return SAMPLE_PUBMED_SEARCH
    if "esummary.fcgi" in url:
        return SAMPLE_PUBMED_SUMMARY
    if "api.crossref.org" in url:
        return SAMPLE_CROSSREF
    raise RuntimeError(f"Unexpected URL: {url}")


class TestAcademicRadar(unittest.TestCase):
    def test_reconstruct_abstract(self):
        text = ar.reconstruct_openalex_abstract({"hello": [0], "world": [1], "!": [2]})
        self.assertEqual(text, "hello world !")

    def test_parse_args_flags(self):
        q, opts = ar.parse_args("predictive coding --recent --top 4 --counterpoint --sources openalex,arxiv --json")
        self.assertEqual(q, "predictive coding")
        self.assertEqual(opts["top"], 4)
        self.assertEqual(opts["mode"], "recent")
        self.assertTrue(opts["counterpoint"])
        self.assertTrue(opts["as_json"])
        self.assertEqual(opts["sources"], ["openalex", "arxiv"])

    @mock.patch.object(ar, "http_get", side_effect=fake_http_get)
    def test_multi_source_merge_and_dedup(self, _):
        out = ar.run_academic_radar("predictive coding rhythm --json --top 5")
        data = json.loads(out)
        # Les 3 occurrences du même DOI (OpenAlex, PubMed, CrossRef) doivent fusionner en 1 seul résultat + 1 arXiv = 2
        self.assertEqual(data["count"], 2)
        top = data["results"][0]
        self.assertEqual(top["doi"], "10.3389/fpsyg.2014.01111")
        self.assertEqual(set(top["sources"]), {"OpenAlex", "PubMed", "CrossRef"})
        self.assertEqual(top["citations"], 380)
        self.assertIn("Predictive coding explains", top["abstract"])

    @mock.patch.object(ar, "http_get", side_effect=fake_http_get)
    def test_citing_mode(self, _):
        out = ar.run_academic_radar("--citing 10.3389/fpsyg.2014.01111 --top 3")
        self.assertIn("Études citant `10.3389/fpsyg.2014.01111`", out)
        self.assertIn("Peter Vuust", out)

    def test_graceful_degradation_on_partial_failure(self):
        def partial_fail(url, timeout=8.0):
            if "api.crossref.org" in url:
                raise TimeoutError("simulated timeout")
            return fake_http_get(url, timeout=timeout)

        with mock.patch.object(ar, "http_get", side_effect=partial_fail):
            out = ar.run_academic_radar("predictive coding --json")
            data = json.loads(out)
            self.assertGreaterEqual(data["count"], 1)
            self.assertIn("err", data["sources_status"]["crossref"])


if __name__ == "__main__":
    unittest.main()

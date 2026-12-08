#!/usr/bin/env python3
import json
import os
import tempfile
import unittest
from unittest import mock

import run as dw

SAMPLE_ARXIV = """<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:arxiv="http://arxiv.org/schemas/atom">
  <entry>
    <id>http://arxiv.org/abs/2612.00001v1</id>
    <published>2026-12-07T00:00:00Z</published>
    <title>Sparse Attention Decoding Failures</title>
    <summary>Analysis of attention sink errors in quantized KV caches.</summary>
    <arxiv:primary_category term="cs.LG"/>
  </entry>
</feed>
"""

SAMPLE_ARXIV_DAY2 = """<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:arxiv="http://arxiv.org/schemas/atom">
  <entry>
    <id>http://arxiv.org/abs/2612.00002v1</id>
    <published>2026-12-08T00:00:00Z</published>
    <title>New Post-Training Failure Modes</title>
    <summary>Appeared yesterday and was not there on Tuesday.</summary>
    <arxiv:primary_category term="cs.AI"/>
  </entry>
  <entry>
    <id>http://arxiv.org/abs/2612.00001v1</id>
    <published>2026-12-07T00:00:00Z</published>
    <title>Sparse Attention Decoding Failures</title>
    <summary>Analysis of attention sink errors in quantized KV caches.</summary>
    <arxiv:primary_category term="cs.LG"/>
  </entry>
</feed>
"""

SAMPLE_BIORXIV = json.dumps({
    "collection": [
        {
            "doi": "10.1101/2026.12.07.001",
            "title": "Predictive Coding in Auditory Cortex",
            "abstract": "Cortical error signals in rhythmic tasks.",
            "category": "neuroscience",
            "date": "2026-12-07",
        }
    ]
})

SAMPLE_OPENALEX = json.dumps({
    "results": [
        {
            "id": "https://openalex.org/W999",
            "display_name": "Governance of Open-Weight Models",
            "doi": "https://doi.org/10.2139/ssrn.9999999",
            "publication_date": "2026-12-06",
            "primary_location": {"source": {"display_name": "SSRN"}},
        }
    ]
})

SAMPLE_RSS = """<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Délibération AI Act et confidentialité des modèles</title>
    <link>https://www.cnil.fr/fr/deliberation-test</link>
    <guid>cnil-2026-001</guid>
    <pubDate>Tue, 08 Dec 2026 09:00:00 +0100</pubDate>
    <description>Décision officielle sur l&amp;apos;audit des modèles.</description>
  </item>
</channel></rss>
"""

SAMPLE_EUROSTAT = json.dumps({
    "dimension": {
        "time": {"category": {"index": {"2026-09": 0, "2026-10": 1, "2026-11": 2}}}
    },
    "value": {"0": 2.50, "1": 2.64, "2": 2.79},
})

SAMPLE_GEO = json.dumps([{"nom": "Colombes", "code": "92025"}])

SAMPLE_DVF_CSV = "\n".join([
    "id_mutation,date_mutation,nature_mutation,valeur_fonciere,type_local,surface_reelle_bati",
    "m1,2025-01-10,Vente,250000,Appartement,50",
    "m2,2025-02-10,Vente,260000,Appartement,50",
    "m3,2025-03-10,Vente,270000,Appartement,50",
    "m4,2025-04-10,Vente,280000,Appartement,50",
    "m5,2025-05-10,Vente,290000,Appartement,50",
])

SAMPLE_GH_REL = json.dumps([
    {"tag_name": "b13077", "name": "b13077", "body": "CUDA sparse flash attention", "published_at": "2026-12-08T10:00:00Z", "html_url": "https://github.com/ggml-org/llama.cpp/releases/tag/b13077"}
])

SAMPLE_GH_TREND = json.dumps({
    "items": [
        {"full_name": "org/fast-kv", "stargazers_count": 420, "description": "Fast KV compression", "language": "Rust", "created_at": "2026-12-05T00:00:00Z", "html_url": "https://github.com/org/fast-kv"}
    ]
})

SAMPLE_HF = json.dumps([
    {"id": "Qwen/Qwen4-35B-A3B", "likes": 6700, "downloads": 50000, "pipeline_tag": "text-generation", "createdAt": "2026-12-01T00:00:00Z"}
])


class TestDeltaWatch(unittest.TestCase):
    def setUp(self):
        self.tmpdir = tempfile.TemporaryDirectory()
        os.environ["PIXEL_DELTA_STATE_DIR"] = self.tmpdir.name
        self.arxiv_payload = SAMPLE_ARXIV

    def tearDown(self):
        os.environ.pop("PIXEL_DELTA_STATE_DIR", None)
        self.tmpdir.cleanup()

    def fake_get(self, url, timeout=10.0, extra_headers=None):
        if "export.arxiv.org" in url:
            return self.arxiv_payload
        if "api.biorxiv.org" in url:
            return SAMPLE_BIORXIV
        if "api.openalex.org" in url:
            return SAMPLE_OPENALEX
        if "cnil.fr" in url or "eur-lex" in url or "vie-publique" in url or "digital-strategy" in url:
            return SAMPLE_RSS
        if "ec.europa.eu/eurostat" in url:
            return SAMPLE_EUROSTAT
        if "geo.api.gouv.fr" in url:
            return SAMPLE_GEO
        if "files.data.gouv.fr" in url:
            return SAMPLE_DVF_CSV
        if "api.github.com/repos/" in url:
            return SAMPLE_GH_REL
        if "api.github.com/search/repositories" in url:
            return SAMPLE_GH_TREND
        if "huggingface.co/api/models" in url:
            return SAMPLE_HF
        raise RuntimeError(f"Unexpected URL: {url}")

    def test_stateful_delta_preprints_three_passes(self):
        with mock.patch.object(dw, "http_get_text", side_effect=self.fake_get):
            # Pass 1: baseline -> 3 items (1 arxiv + 1 biorxiv + 1 openalex)
            p1 = json.loads(dw.run_delta_watch("preprints --json"))
            self.assertEqual(p1["streams"]["preprints"]["new_count"], 3)

            # Pass 2: unchanged -> 0 deltas!
            p2 = json.loads(dw.run_delta_watch("preprints --json"))
            self.assertEqual(p2["streams"]["preprints"]["new_count"], 0)
            self.assertEqual(len(p2["streams"]["preprints"]["items"]), 0)

            # Pass 3: 1 brand-new arXiv paper appears -> ONLY that 1 delta is returned!
            self.arxiv_payload = SAMPLE_ARXIV_DAY2
            p3 = json.loads(dw.run_delta_watch("preprints --json"))
            self.assertEqual(p3["streams"]["preprints"]["new_count"], 1)
            self.assertEqual(p3["streams"]["preprints"]["items"][0]["title"], "New Post-Training Failure Modes")

    def test_series_curve_and_dvf_median(self):
        with mock.patch.object(dw, "http_get_text", side_effect=self.fake_get):
            out = dw.run_delta_watch("series Colombes")
            self.assertIn("Colombes (92025)", out)
            self.assertIn("5400 €/m²", out)
            self.assertIn("2.79 %", out)

    def test_all_streams_end_to_end(self):
        with mock.patch.object(dw, "http_get_text", side_effect=self.fake_get):
            out = dw.run_delta_watch("all --top 3")
            self.assertIn("Préprints", out)
            self.assertIn("réglementaires", out)
            self.assertIn("Séries chiffrées", out)
            self.assertIn("Code & Logs", out)


if __name__ == "__main__":
    unittest.main()

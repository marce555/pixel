#!/usr/bin/env python3
import json
import os
import tempfile
import unittest
from unittest import mock

import run as cw

SAMPLE_CISA_KEV = json.dumps({
    "vulnerabilities": [
        {
            "cveID": "CVE-2026-99001",
            "vendorProject": "OpenSSH",
            "product": "OpenSSH Server",
            "vulnerabilityName": "Remote Pre-Auth Code Execution",
            "dateAdded": "2026-12-08",
            "shortDescription": "Critical RCE in OpenSSH server on Linux systems.",
            "requiredAction": "Patch immediately to OpenSSH 10.1.",
            "knownRansomwareCampaignUse": "Known",
        }
    ]
})

SAMPLE_CISA_KEV_PASS2 = json.dumps({
    "vulnerabilities": [
        {
            "cveID": "CVE-2026-99002",
            "vendorProject": "Nginx",
            "product": "Nginx HTTP Server",
            "vulnerabilityName": "HTTP/3 Memory Corruption",
            "dateAdded": "2026-12-08",
            "shortDescription": "Heap overflow in Nginx QUIC module.",
            "requiredAction": "Upgrade Nginx immediately.",
            "knownRansomwareCampaignUse": "Unknown",
        },
        {
            "cveID": "CVE-2026-99001",
            "vendorProject": "OpenSSH",
            "product": "OpenSSH Server",
            "vulnerabilityName": "Remote Pre-Auth Code Execution",
            "dateAdded": "2026-12-08",
            "shortDescription": "Critical RCE in OpenSSH server on Linux systems.",
            "requiredAction": "Patch immediately to OpenSSH 10.1.",
            "knownRansomwareCampaignUse": "Known",
        },
    ]
})

SAMPLE_CERTFR = """<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Vulnérabilité critique dans OpenSSH</title>
    <link>https://www.cert.ssi.gouv.fr/alerte/CERTFR-2026-ALE-010/</link>
    <guid>https://www.cert.ssi.gouv.fr/alerte/CERTFR-2026-ALE-010/</guid>
    <pubDate>Tue, 08 Dec 2026 10:00:00 +0100</pubDate>
    <description>Faille critique CVE-2026-99001 activement exploitée sur Linux.</description>
  </item>
</channel></rss>
"""

SAMPLE_GHSA = json.dumps([
    {
        "ghsa_id": "GHSA-aaaa-bbbb-cccc",
        "cve_id": "CVE-2026-99003",
        "summary": "Critical Go crypto/tls bypass",
        "description": "Improper certificate verification in Go standard library.",
        "published_at": "2026-12-08T08:00:00Z",
        "html_url": "https://github.com/advisories/GHSA-aaaa-bbbb-cccc",
        "cvss": {"score": 9.8},
        "vulnerabilities": [{"package": {"name": "stdlib", "ecosystem": "go"}, "first_patched_version": "1.24.2"}],
    }
])

SAMPLE_NVD = json.dumps({
    "vulnerabilities": [
        {
            "cve": {
                "id": "CVE-2026-99001",
                "published": "2026-12-08T07:00:00.000",
                "descriptions": [{"lang": "en", "value": "Critical RCE in OpenSSH."}],
                "metrics": {"cvssMetricV31": [{"cvssData": {"baseScore": 9.8}}]},
            }
        }
    ]
})


class TestCyberWatch(unittest.TestCase):
    def setUp(self):
        self.tmpdir = tempfile.TemporaryDirectory()
        os.environ["PIXEL_CYBER_STATE_DIR"] = self.tmpdir.name
        self.kev_payload = SAMPLE_CISA_KEV

    def tearDown(self):
        os.environ.pop("PIXEL_CYBER_STATE_DIR", None)
        self.tmpdir.cleanup()

    def fake_get(self, url, timeout=10.0, extra_headers=None):
        if "known_exploited_vulnerabilities" in url:
            return self.kev_payload
        if "cert.ssi.gouv.fr" in url:
            return SAMPLE_CERTFR
        if "api.github.com/advisories" in url:
            return SAMPLE_GHSA
        if "services.nvd.nist.gov" in url:
            return SAMPLE_NVD
        raise RuntimeError(f"Unexpected URL: {url}")

    def test_dedup_stack_match_and_delta_three_passes(self):
        with mock.patch.object(cw, "http_get_text", side_effect=self.fake_get):
            # Pass 1: baseline — CVE-2026-99001 appears in CISA KEV + CERT-FR + NVD -> deduplicated to 1!
            p1 = json.loads(cw.run_cyber_watch("delta --json"))
            self.assertTrue(p1["is_baseline"])
            self.assertEqual(p1["endpoint_status"], "ok")
            self.assertEqual(p1["total_fetched"], 2)  # CVE-2026-99001 + CVE-2026-99003
            top = p1["vulnerabilities"][0]
            self.assertEqual(top["cve"], "CVE-2026-99001")
            self.assertTrue(top["exploited"])
            self.assertIn("openssh", top["stack_tags"])
            self.assertGreaterEqual(len(top["sources"]), 2)

            # Pass 2: unchanged -> 0 deltas
            p2 = json.loads(cw.run_cyber_watch("delta --json"))
            self.assertFalse(p2["is_baseline"])
            self.assertEqual(p2["new_count"], 0)
            self.assertEqual(p2["alert_worthy_count"], 0)

            # Pass 3: new Nginx KEV CVE appears -> ONLY that 1 delta is alert_worthy!
            self.kev_payload = SAMPLE_CISA_KEV_PASS2
            p3 = json.loads(cw.run_cyber_watch("delta --json"))
            self.assertEqual(p3["new_count"], 1)
            self.assertEqual(p3["alert_worthy_count"], 1)
            self.assertEqual(p3["alert_worthy"][0]["cve"], "CVE-2026-99002")

    def test_search_mode(self):
        with mock.patch.object(cw, "http_get_text", side_effect=self.fake_get):
            out = cw.run_cyber_watch("search openssh")
            self.assertIn("CVE-2026-99001", out)
            self.assertNotIn("CVE-2026-99003", out)

    def test_local_timestamp_formatting(self):
        formatted = cw._format_local_ts("2026-12-08T16:01:41Z")
        self.assertRegex(formatted, r"^2026-12-08 \d{2}:01 \S+$")
        with mock.patch.object(cw, "http_get_text", side_effect=self.fake_get):
            p1 = json.loads(cw.run_cyber_watch("delta --json"))
            self.assertTrue(p1.get("scanned_at_local"))
            md_delta = cw.run_cyber_watch("delta")
            self.assertIn("Nouveautés depuis", md_delta)
            self.assertNotIn("UTC (", md_delta)


if __name__ == "__main__":
    unittest.main()

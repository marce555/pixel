#!/usr/bin/env python3
import json
import os
import tempfile
import unittest

import run as sa


class TestSelfAuditFeed(unittest.TestCase):
    def setUp(self):
        self.tmpdir = tempfile.TemporaryDirectory()
        self.drafts_dir = os.path.join(self.tmpdir.name, "drafts")
        os.makedirs(self.drafts_dir, exist_ok=True)
        self.pub_path = os.path.join(self.tmpdir.name, "published.json")
        self.halluc_path = os.path.join(self.tmpdir.name, "halluc.log")
        self.core_path = os.path.join(self.tmpdir.name, "core.json")
        self.state_dir = os.path.join(self.tmpdir.name, "state")

        with open(os.path.join(self.drafts_dir, "draft_01.json"), "w", encoding="utf-8") as f:
            json.dump({
                "id": "draft_01",
                "title": "Article Test 1",
                "status": "published",
                "updated_at": "2026-12-07T10:00:00Z",
                "review_notes": "Correction de structure HTML invalide (<h1> dans <p>).",
                "fact_check": {
                    "verdict": "CORRIGÉ",
                    "claims": [{"verdict": "FAUX", "claim": "Date erronée 2014", "correction": "Corrigé en 2007"}],
                },
                "biblio_audit": {
                    "corrected": 2,
                    "replaced": 1,
                    "removed": 0,
                    "validated_dois": 3,
                    "actions": ["[CORRIGÉ] Affirmation anonyme corrigée"],
                },
            }, f, ensure_ascii=False)

        with open(self.pub_path, "w", encoding="utf-8") as f:
            json.dump(["Article Test 1"], f)
        with open(self.halluc_path, "w", encoding="utf-8") as f:
            f.write("[2026-12-07 10:00:00] CHIMÈRE DÉTECTÉE : DOI mort 10.9999/fake\n")
        with open(self.core_path, "w", encoding="utf-8") as f:
            json.dump({"auto_corrections": ["Ne jamais inventer un DOI."]}, f)

        os.environ["PIXEL_DRAFTS_DIR"] = self.drafts_dir
        os.environ["PIXEL_PUBLISHED_PATH"] = self.pub_path
        os.environ["PIXEL_HALLUCINATIONS_LOG"] = self.halluc_path
        os.environ["PIXEL_CORE_MEMORY_PATH"] = self.core_path
        os.environ["PIXEL_SELF_AUDIT_STATE_DIR"] = self.state_dir

    def tearDown(self):
        for k in (
            "PIXEL_DRAFTS_DIR",
            "PIXEL_PUBLISHED_PATH",
            "PIXEL_HALLUCINATIONS_LOG",
            "PIXEL_CORE_MEMORY_PATH",
            "PIXEL_SELF_AUDIT_STATE_DIR",
        ):
            os.environ.pop(k, None)
        self.tmpdir.cleanup()

    def test_delta_tracks_new_errors_and_publications(self):
        # Pass 1: baseline
        p1 = json.loads(sa.run_self_audit("delta --json"))
        self.assertTrue(p1["is_baseline"])
        self.assertEqual(p1["stats"]["biblio_corrected"], 2)
        self.assertEqual(p1["stats"]["hallucinations_logged"], 1)

        # Pass 2: no change -> 0 deltas
        p2 = json.loads(sa.run_self_audit("delta --json"))
        self.assertFalse(p2["is_baseline"])
        self.assertEqual(p2["deltas"]["new_or_updated_drafts"], 0)
        self.assertEqual(p2["deltas"]["new_hallucinations"], 0)

        # Pass 3: add a new rejected draft & hallucination -> detected as delta!
        with open(os.path.join(self.drafts_dir, "draft_02.json"), "w", encoding="utf-8") as f:
            json.dump({
                "id": "draft_02",
                "title": "Article Test 2",
                "status": "rejected",
                "updated_at": "2026-12-08T12:00:00Z",
                "error_log": "Rejeté par FactChecker",
            }, f)
        with open(self.halluc_path, "a", encoding="utf-8") as f:
            f.write("[2026-12-08 12:00:00] CHIMÈRE DÉTECTÉE : Co-auteurs fictifs\n")

        p3 = json.loads(sa.run_self_audit("delta --json"))
        self.assertEqual(p3["deltas"]["new_or_updated_drafts"], 1)
        self.assertEqual(p3["deltas"]["new_hallucinations"], 1)
        self.assertEqual(p3["recent_audits"][0]["id"], "draft_02")

    def test_markdown_patterns_report(self):
        out = sa.run_self_audit("summary")
        self.assertIn("Miroir Épistémique", out)
        self.assertIn("Structure HTML invalide", out)
        self.assertIn("Ne jamais inventer un DOI", out)


if __name__ == "__main__":
    unittest.main()

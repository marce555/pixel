#!/usr/bin/env python3
# -*- coding: utf-8 -*-
import os
import sys
import unittest
from unittest.mock import patch

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

from scrapers import ScrapedTrack, is_retro_or_classic_theme, key_to_camelot
from run import (
    discover_thematic_hits,
    evaluate_bpm_compatibility,
    evaluate_camelot_compatibility,
    find_dominant_bpm,
)


class MockEnricher:
    def enrich_batch(self, items, max_workers=6):
        bpms = {
            "ryan paris": (121.0, "C#", "3B"),
            "baltimora": (107.0, "F", "7B"),
            "gazebo": (122.0, "A minor", "8A"),
            "new order": (119.5, "D minor", "7A"),
        }
        for it in items:
            low_a = it["artist"].lower()
            for k, (b, key_name, cam) in bpms.items():
                if k in low_a:
                    it["bpm"] = b
                    it["key"] = key_name
                    it["camelot"] = cam
                    break


class TestDJMixScraper(unittest.TestCase):
    def test_key_to_camelot(self):
        self.assertEqual(key_to_camelot("A minor"), "8A")
        self.assertEqual(key_to_camelot("C♯/D♭"), "3B")
        self.assertEqual(key_to_camelot("F", "minor"), "4A")
        self.assertEqual(key_to_camelot("G"), "9B")
        self.assertEqual(key_to_camelot("11A"), "11A")

    def test_retro_detection(self):
        self.assertTrue(is_retro_or_classic_theme("Italo Disco 80s"))
        self.assertTrue(is_retro_or_classic_theme("Concierto Discoteque"))
        self.assertTrue(is_retro_or_classic_theme("Eurodance 90s"))
        self.assertFalse(is_retro_or_classic_theme("Afro House"))
        self.assertFalse(is_retro_or_classic_theme("Tech House"))

    def test_bpm_and_camelot_compatibility(self):
        self.assertEqual(evaluate_bpm_compatibility(121.0, 120.0, 5.0)[0], "exact")
        self.assertEqual(evaluate_bpm_compatibility(124.0, 120.0, 5.0)[0], "compatible")
        self.assertEqual(evaluate_bpm_compatibility(60.0, 120.0, 5.0)[0], "exact")  # half/double time
        self.assertEqual(evaluate_bpm_compatibility(145.0, 120.0, 5.0)[0], "incompatible")

        self.assertEqual(evaluate_camelot_compatibility("8A", "8A")[0], "exact")
        self.assertEqual(evaluate_camelot_compatibility("9A", "8A")[0], "harmonic")
        self.assertEqual(evaluate_camelot_compatibility("8B", "8A")[0], "harmonic")
        self.assertEqual(evaluate_camelot_compatibility("10A", "8A")[0], "energy")
        self.assertEqual(evaluate_camelot_compatibility("3B", "8A")[0], "neutral")

    def test_dominant_bpm_clustering(self):
        items = [
            {"bpm": 120.0, "base_hit_score": 85},
            {"bpm": 122.0, "base_hit_score": 90},
            {"bpm": 121.0, "base_hit_score": 80},
            {"bpm": 92.0, "base_hit_score": 50},
        ]
        dom = find_dominant_bpm(items, tolerance=4.5)
        self.assertTrue(120.0 <= dom <= 122.0, f"unexpected dominant bpm: {dom}")

    @patch("run.scrape_official_dance_charts")
    @patch("run.scrape_1001tracklists")
    @patch("run.scrape_remixrotation")
    @patch("run.scrape_mixesdb")
    @patch("run.scrape_deezer_playlists")
    def test_discover_dedup_consensus_and_strict_bpm(
        self, mock_dz, mock_mx, mock_rr, mock_1001, mock_off
    ):
        mock_dz.return_value = (
            [
                ScrapedTrack(artist="Ryan Paris", title="Dolce Vita", source="Deezer DJ Playlists", popularity=82.0, duration=240),
                ScrapedTrack(artist="Baltimora", title="Tarzan Boy", source="Deezer DJ Playlists", popularity=88.0, duration=230),
                ScrapedTrack(artist="Karaoke Band", title="Dolce Vita (Karaoke)", source="Deezer DJ Playlists", popularity=90.0, duration=240),
            ],
            {"source": "Deezer DJ Playlists", "ok": True, "count": 3},
        )
        mock_mx.return_value = (
            [
                ScrapedTrack(artist="Ryan Paris", title="Dolce Vita (Extended Mix)", source="MixesDB", popularity=75.0),
                ScrapedTrack(artist="New Order", title="Bizarre Love Triangle (12 Inch)", source="MixesDB", popularity=78.0),
                ScrapedTrack(artist="Gazebo", title="I Like Chopin", source="MixesDB", popularity=76.0),
            ],
            {"source": "MixesDB", "ok": True, "count": 3},
        )
        mock_rr.return_value = ([], {"source": "Beatport/Traxsource", "ok": False, "count": 0})
        mock_1001.return_value = ([], {"source": "1001Tracklists", "ok": False, "count": 0})
        mock_off.return_value = ([], {"source": "Official Dance Charts", "ok": False, "count": 0})

        res = discover_thematic_hits(
            theme="Italo Disco 80s",
            target_bpm=120.0,
            tolerance=4.5,
            target_camelot="8A",
            strict_bpm=True,
            limit=10,
            enricher=MockEnricher(),
        )
        self.assertEqual(res["status"], "ok")
        titles = [t["display_title"] for t in res["tracks"]]
        # Karaoke must be rejected; Baltimora (107 BPM) must be filtered out by strict_bpm=True
        self.assertFalse(any("Karaoke" in t for t in titles))
        self.assertFalse(any("Baltimora" in t for t in titles))
        # Ryan Paris appeared in both Deezer & MixesDB -> merged into 1 entry with Extended Mix kept
        ryan = [t for t in res["tracks"] if "Ryan Paris" in t["artist"]]
        self.assertEqual(len(ryan), 1)
        self.assertIn("Extended Mix", ryan[0]["title"])
        self.assertEqual(ryan[0]["occurrences"], 2)
        self.assertIn("Deezer DJ Playlists", ryan[0]["sources"])
        self.assertIn("MixesDB", ryan[0]["sources"])
        # Gazebo is 8A (exact harmonic match to target_camelot=8A)
        gazebo = [t for t in res["tracks"] if "Gazebo" in t["artist"]][0]
        self.assertEqual(gazebo["harmonic_compat"], "exact")


if __name__ == "__main__":
    unittest.main()

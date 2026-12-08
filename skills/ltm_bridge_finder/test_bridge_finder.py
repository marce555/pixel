#!/usr/bin/env python3
import json
import os
import tempfile
import unittest

import run as bf


def make_entry(eid, title, summary, source, category, emb, ts="2026-12-01T10:00:00Z", imp=0.7):
    return {
        "id": eid,
        "title": title,
        "action_summary": summary,
        "source": source,
        "category": category,
        "embedding": emb,
        "timestamp": ts,
        "importance": imp,
        "tags": [],
    }


class TestLTMBridgeFinder(unittest.TestCase):
    def setUp(self):
        self.tmpdir = tempfile.TemporaryDirectory()
        self.ltm_path = os.path.join(self.tmpdir.name, "ltm.json")
        self.core_path = os.path.join(self.tmpdir.name, "core.json")
        self.cache_dir = os.path.join(self.tmpdir.name, "cache")

        entries = [
            # Ancre musicale (Billie Jean / erreur de prédiction)
            make_entry(
                "1",
                "Thèse Billie Jean rupture rythmique",
                "Une boucle parfaitement prédictible n'encode rien : c'est le silence avant le hee de Billie Jean et l'erreur de prédiction qui ancrent la trace mémorielle.",
                "self_expression",
                "Other",
                [0.85, 0.45, 0.10, 0.05, 0.05, 0.05, 0.05, 0.05],
                ts="2026-12-07T10:00:00Z",
                imp=0.92,
            ),
            # Quasi-doublon lexical (doit être écarté par Jaccard / titre)
            make_entry(
                "2",
                "Thèse Billie Jean rupture rythmique",
                "Une boucle parfaitement prédictible n'encode rien : le silence de Billie Jean et l'erreur de prédiction créent la trace mémorielle.",
                "self_expression",
                "Other",
                [0.86, 0.44, 0.10, 0.05, 0.05, 0.05, 0.05, 0.05],
                ts="2026-12-07T11:00:00Z",
                imp=0.90,
            ),
            # Vrai pont inter-domaine (neurosciences / John Cage, zéro mot commun, résonance modérée ~0.62)
            make_entry(
                "3",
                "Exploration : John Cage 4m33 et perception auditive",
                "En acoustique cognitive, la suspension brutale d'un stimulus sonore provoque un pic d'activité dans le cortex auditif et révèle l'architecture de l'écoute.",
                "curiosity",
                "Technical",
                [0.52, 0.32, 0.78, 0.05, 0.05, 0.05, 0.05, 0.05],
                ts="2026-10-15T10:00:00Z",
                imp=0.75,
            ),
            # Souvenir vision (doit être filtré)
            make_entry(
                "4",
                "Vision webcam",
                "L'image est entièrement noire et ne montre aucune personne ni aucun détail visible dans la pièce.",
                "vision",
                "Personal",
                [0.74, 0.56, 0.15, 0.05, 0.05, 0.05, 0.05, 0.05],
                ts="2026-12-06T10:00:00Z",
                imp=0.80,
            ),
            # Alerte e-mail opérationnelle (doit être filtrée)
            make_entry(
                "5",
                "Alerte e-mail : Signal Conso",
                "Pixel a prévenu Marcelo d'un e-mail automatique provenant de Signal Conso concernant une réponse administrative en attente.",
                "self_expression",
                "Personal",
                [0.70, 0.60, 0.15, 0.05, 0.05, 0.05, 0.05, 0.05],
                ts="2026-12-08T09:00:00Z",
                imp=0.85,
            ),
            # Domaine orthogonale (sécurité datacenter)
            make_entry(
                "6",
                "Sécurité physique baie datacenter",
                "La porte d'une baie serveur a été ouverte avec une clé mécanique perdue, empêchant le verrouillage par digicode et posant un risque de traçabilité.",
                "conversation",
                "Technical",
                [0.05, 0.05, 0.05, 0.85, 0.45, 0.10, 0.05, 0.05],
                ts="2026-12-06T18:00:00Z",
                imp=0.82,
            ),
            # Pont sécurité <-> ITIL / gouvernance (résonance modérée ~0.62)
            make_entry(
                "7",
                "Exploration : gestion des incidents ITIL",
                "Les audits de résilience en infrastructure critique recommandent un journal horodaté des accès physiques et une séparation stricte des clés maîtresses.",
                "curiosity",
                "Project",
                [0.05, 0.05, 0.05, 0.52, 0.32, 0.78, 0.05, 0.05],
                ts="2026-09-20T12:00:00Z",
                imp=0.70,
            ),
        ]

        core = {
            "dynamic_goals": [
                {
                    "id": "prediction-erreur-memoire-rupture",
                    "status": "active",
                    "priority": 0.9,
                    "description": "Explorer l'erreur de prédiction et la rupture rythmique dans Billie Jean.",
                }
            ]
        }

        with open(self.ltm_path, "w", encoding="utf-8") as f:
            json.dump(entries, f, ensure_ascii=False)
        with open(self.core_path, "w", encoding="utf-8") as f:
            json.dump(core, f, ensure_ascii=False)

        os.environ["PIXEL_LTM_PATH"] = self.ltm_path
        os.environ["PIXEL_CORE_MEMORY_PATH"] = self.core_path
        os.environ["PIXEL_LTM_CACHE_DIR"] = self.cache_dir

    def tearDown(self):
        for var in ("PIXEL_LTM_PATH", "PIXEL_CORE_MEMORY_PATH", "PIXEL_LTM_CACHE_DIR"):
            os.environ.pop(var, None)
        self.tmpdir.cleanup()

    def test_targeted_bridge_finds_john_cage_and_filters_noise(self):
        out = bf.run_bridge_finder("Billie Jean rupture rythmique --json --top 3")
        data = json.loads(out)
        self.assertEqual(data["mode"], "targeted")
        self.assertGreaterEqual(len(data["bridges"]), 1)
        top_bridge = data["bridges"][0]
        self.assertEqual(top_bridge["bridge_memory"]["id"], "3")
        # Aucun souvenir vision, doublon ou alerte e-mail ne doit apparaître
        returned_ids = {b["bridge_memory"]["id"] for b in data["bridges"]}
        self.assertNotIn("2", returned_ids)
        self.assertNotIn("4", returned_ids)
        self.assertNotIn("5", returned_ids)

    def test_serendipity_mode_uses_dynamic_goal_and_cache(self):
        out1 = bf.run_bridge_finder("serendipity --json --top 2")
        data1 = json.loads(out1)
        self.assertEqual(data1["mode"], "serendipity")
        self.assertGreaterEqual(len(data1["bridges"]), 1)
        self.assertTrue(os.path.exists(os.path.join(self.cache_dir, "ltm_vecs.f32")))

        # Second appel doit relire le cache et produire le même résultat
        out2 = bf.run_bridge_finder("serendipity --json --top 2")
        self.assertEqual(out1, out2)

    def test_markdown_output_contains_metrics(self):
        out = bf.run_bridge_finder("baie datacenter --top 2")
        self.assertIn("Pont #1", out)
        self.assertIn("ITIL", out)
        self.assertIn("Divergence lexicale", out)


if __name__ == "__main__":
    unittest.main()

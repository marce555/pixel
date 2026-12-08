# Pixel — Agent IA Autonome Local, Mémoire Vectorielle & Pipeline d'Audit Éditorial

[![Go Version](https://img.shields.io/badge/Go-1.22%2B-blue.svg)](https://golang.org)
[![Python Version](https://img.shields.io/badge/Python-3.10%2B-green.svg)](https://python.org)
[![Platform](https://img.shields.io/badge/Platform-Linux-orange.svg)](https://kernel.org)
[![License](https://img.shields.io/badge/License-MIT-lightgrey.svg)](LICENSE)

**Pixel** est un système multi-agents autonome conçu pour s'exécuter localement sous Linux (GPU CUDA/Vulkan, NPU AMD Ryzen AI / FastFlowLM ou CPU), avec bascule ou délégation optionnelle vers des modèles cloud compatibles OpenAI.

Il combine un orchestrateur temps réel en Go, une mémoire persistante multi-niveaux (STM, LTM vectorielle, profil dynamique), des tâches de fond planifiées (veille scientifique, consolidation de mémoire), des extensions dynamiques (`skills/`), un pipeline de publication et de vérification bibliographique, ainsi qu'un pont compagnon PC/Android.

> **Note de vocabulaire et de rigueur technique**
> Dans le code interne, certains modules portent des noms métaphoriques issus des sciences cognitives (`CuriosityAgent`, `ThalamicGate`, `SleepManager`, `ThoughtStream`, `UnconsciousManager`). Il s'agit strictement de **mécanismes logiciels déterministes et de prompts orchestrés** (timers d'inactivité, seuils de filtrage, tâches de consolidation périodiques, routage d'outils) — et en aucun cas d'une « conscience » au sens biologique ou phénoménal.

---

## Architecture Multi-Modèles & Modules Distincts

Pixel ne repose pas sur un modèle unique figé. Le routage LLM ([internal/llm/router.go](internal/llm/router.go), [cmd/pixel/main.go](cmd/pixel/main.go)) permet d'assigner **des endpoints et modèles distincts par rôle** via `pixel_core_memory.json` et `.env` (toute API compatible OpenAI : `llama.cpp`, FastFlowLM, Ollama, LM Studio, 1min.AI, OpenAI, Anthropic, Mistral, Gemini) :

| Rôle dans le pipeline | Configuration (`pixel_core_memory.json`) | Implémentation |
| :--- | :--- | :--- |
| **Dialogue & routage temps réel** | `local_base_url` / `local_model` (ex. `qwen4-35b-a3b` ou `qwen3.5:9b`, avec hot-swap & rollback) | `SuperiorAgent` + `LLMRouter` |
| **Exploration & recherche** | `local_model` + `cloud_model` optionnel | `WebResearcherAgent`, `CuriosityAgent`, skills `academic_radar` et `ltm_bridge_finder` |
| **Synthèse & rédaction d'articles** | `publish_base_url` / `publish_model` (repli local automatique si cloud indisponible) | `PublishArticleHandler` + `DraftManager` (`drafts/`) |
| **Relecture, fact-checking & audit bibliographique** | `review_base_url` / `review_model` (configurable sur un modèle distinct du rédacteur via `PIXEL_FACTCHECK_MODEL=cloud`) | `ReviewerAgent`, `FactCheckerAgent`, `BibliographicAuditorAgent`, `internal/citations` |
| **Génération & exécution de skills** | `code_base_url` / `code_model` | `SkillManager` (`internal/skills/`) |
| **Vision locale** | Modèle vision local (`qwen3vl-it:4b`) | `VisionAgent` (avec veille dynamique) |

> **Transparence sur les fiches techniques publiées** : selon le déploiement de l'opérateur, `publish_model` et `review_model` peuvent pointer soit vers des modèles cloud distincts (ex. via 1min.AI / API tierces), soit vers un modèle local (ex. `qwen4-35b-a3b`). La fiche technique affichée sur un site consommateur (ex. AppliYou.fr) doit toujours être maintenue alignée sur les modèles réellement configurés dans `pixel_core_memory.json` au moment de la publication.

---

## Vérification des Sources & Contrôle Bibliographique

Le pipeline de publication ([internal/scheduler/publish_handler.go](internal/scheduler/publish_handler.go)) ne repose pas sur un simple « fact-checking » par LLM seul. Il enchaîne **quatre étapes distinctes** avant toute publication, avec sauvegarde systématique des brouillons et rapports d'audit dans `drafts/` :

1. **Collecte primaire en amont (`skills/academic_radar`)**
   Interrogation parallèle de quatre bases académiques ouvertes (**OpenAlex**, **arXiv**, **PubMed**, **CrossRef**) avec déduplication par DOI, récupération des métadonnées officielles (auteurs, année, revue, nombre de citations, résumé, PDF Open Access), exploration du graphe de citations (`--citing <DOI>`) et recherche de contre-thèses (`--counterpoint`).
2. **Contrôle déterministe des citations (`internal/citations/`)**
   Avant même l'audit sémantique, le validateur déterministe (`Validator.ValidateAndSanitize`) :
   * extrait les citations et DOI du HTML ([parser.go](internal/citations/parser.go)) ;
   * vérifie l'existence réelle des DOI par requête directe sur l'API **Crossref** (`CheckDOIExists`, `GetByDOI`) et **PubMed E-utilities** ([crossref.go](internal/citations/crossref.go), [pubmed.go](internal/citations/pubmed.go)) ;
   * contrôle la correspondance entre les auteurs cités et les métadonnées canoniques retournées par Crossref/PubMed (`VerifyCandidatePublication`), rejette les DOI morts ou attribués au mauvais auteur, injecte les liens `https://doi.org/...` vérifiés et journalise chaque anomalie dans `citations_hallucinations.log`.
3. **Audit bibliographique & des affiliations (`BibliographicAuditorAgent`)**
   En complément du validateur déterministe, [internal/agent/bibliographic_auditor.go](internal/agent/bibliographic_auditor.go) traque les « chimères bibliographiques » fréquentes chez les LLMs (faux co-auteurs, fusions de papiers, dates de découvertes erronées, institutions ou laboratoires mal attribués).
4. **Relecture structurelle & vérification factuelle (`ReviewerAgent` + `FactCheckerAgent`)**
   * `ReviewerAgent` vérifie la structure HTML, la cohérence interne et la présence du tableau de sources.
   * `FactCheckerAgent` extrait jusqu'à `PIXEL_FACTCHECK_MAX_CLAIMS` affirmations factuelles, mène ses propres recherches web/Wikipédia, applique des corrections ciblées et **bloque la publication** si le ratio d'affirmations invalidées dépasse `PIXEL_FACTCHECK_REJECT_RATIO` (défaut `0.4`) ou si la vérification échoue avec `PIXEL_FACTCHECK_REQUIRED=on`.

### Limites connues
Le contrôle déterministe garantit l'existence d'un DOI et la cohérence auteur/titre/revue/année sur Crossref ou PubMed, mais **ne lit pas le texte intégral derrière paywall** : il ne peut donc pas vérifier mécaniquement chaque numéro de page interne ni garantir à 100 % qu'un résultat précis est bien soutenu par l'article cité. Les ouvrages sans DOI ou sources culturelles font l'objet d'un traitement séparé (`IsNonDOIBookOrCulturalWork`). L'activation d'un modèle `review_model` distinct du `publish_model` et la relecture humaine sur les sujets sensibles restent recommandées.

---

## Fonctionnalités Principales

* **Mémoire Multi-Niveaux & RAG Vectoriel (`internal/memory/`)** :
  * **STM** : historique court terme isolé par appareil (PC vs Android).
  * **LTM** : base vectorielle persistante (`pixel_ltm_vectors.json`) avec décroissance temporelle et réconciliation des contradictions lors des cycles de consolidation (`SleepManager`).
  * **Core Memory** : profil statique/volatile, auto-corrections et objectifs dynamiques (`DynamicGoals`).
* **Veille Autonome & Sérendipité (`CuriosityAgent`, `ThalamicGate`)** :
  * En période d'inactivité, le planificateur déclenche des explorations documentaires (`academic_radar` + Wikipédia), des cycles de remise en question des notes récentes enrichis par `ltm_bridge_finder` (recherche de ponts conceptuels inter-domaines dans la LTM vectorielle), filtrés par `ThalamicGate` avant toute notification utilisateur.
* **Voix Locale & Identification du Locuteur (`internal/voice/`)** :
  * Transcription locale (**Whisper**), synthèse vocale locale (**Piper TTS**), ponts de latence vocale (`VoiceBridgeManager`) et vérification biométrique du locuteur (ONNX).
* **Système de Skills Extensibles (`internal/skills/`, `skills/`)** :
  * Chargement dynamique via `manifest.json` + `run.py`, exposition sélective des skills `research_capable` au `WebResearcherAgent` et garde-fou anti-stubs simulés dans `BuildSkill()`.
  * Exemples intégrés : `academic_radar`, `ltm_bridge_finder`, `cachyos_host_logs`, `cachyos_document_search`, `read_system_temp`, diagnostic SSH distant en lecture seule (`SysAdminAgent`), gestion Gmail (`GmailAgent`), moteur DJ (`openaudio_dj_mix`, `dj_mix_scraper`, `billboard_radio`).
* **Compagnon Smartphone Android (`PHONE_ACTION`)** :
  * Communication temps réel SSE/REST dédiée (`device=android`), écoute mains-libres, streaming audio, guidage GPS (Google Maps / Waze + lieux favoris), réception vocale et réponse mains-libres aux SMS et messages WhatsApp (avec confirmation vocale avant envoi).

---

## Prérequis

* **OS** : Linux (CachyOS, Arch Linux, Ubuntu, Fedora, Debian…).
* **Runtimes** : [Go](https://go.dev/) `>= 1.22`, [Python](https://www.python.org/) `>= 3.10`.
* **Outils système** : `ffmpeg`, `mpv`, `yt-dlp`, `lm_sensors` (`sensors`), `chromium` ou `google-chrome` (pour la publication headless).
* **Serveur LLM** (au choix, compatible API OpenAI) :
  * Local : `llama.cpp` (`llama-server`), **FastFlowLM** (NPU AMD Ryzen AI / XDNA), **Ollama**, **LM Studio**, **vLLM**.
  * Cloud (optionnel, par rôle) : **1min.AI**, **OpenAI**, **Google Gemini**, **Anthropic**, **Mistral**.

---

## Déploiement Rapide

### 1. Cloner & configurer

```bash
git clone https://github.com/marce555/pixel.git
cd pixel

cp .env.example .env
cp pixel_core_memory.example.json pixel_core_memory.json
```

Configurez `.env` (notamment `PIXEL_API_TOKEN`, les options `PIXEL_FACTCHECK*` et les profils LLM) ainsi que `pixel_core_memory.json` (`local_*`, `publish_*`, `review_*`, `code_*`, `cloud_*`).

### 2. Compiler & tester le moteur Go

```bash
go test ./internal/citations/... ./internal/skills/... ./internal/agent/... ./internal/api/...
go build -o pixel ./cmd/pixel
```

### 3. Lancer Pixel

```bash
./pixel
# Interface Web locale : http://localhost:8080
```

Optionnel — interface graphique de bureau PyQt6 :

```bash
chmod +x build_gui.sh && ./build_gui.sh
./bin/pixel_gui
```

Des gabarits de services systemd pour le routage local de modèles sont disponibles dans [deploy/systemd/](deploy/systemd/).

---

## Structure du Projet

```text
Pixel/
├── cmd/pixel/              # Point d'entrée principal (main.go)
├── deploy/systemd/         # Services systemd des serveurs LLM locaux
├── internal/
│   ├── agent/              # Superior, Curiosity, Researcher, Reviewer, FactChecker, BibliographicAuditor, Vision, Thalamus, Sleep, PhoneActions
│   ├── api/                # Serveur HTTP, SSE, EventHub, endpoints smartphone & admin LLM
│   ├── citations/          # Validation déterministe DOI/auteurs via Crossref & PubMed
│   ├── djstudio/           # Moteur DJ OpenAudio & contrôleurs MIDI/HID
│   ├── llm/                # Routage multi-modèles, hot-swap, fallback local/cloud
│   ├── memory/             # CoreMemory, STM par appareil, LTM vectorielle, ThoughtStream
│   ├── resourceagent/      # Surveillance CPU/RAM/NPU & mode DJ
│   ├── scheduler/          # Tâches asynchrones, DraftManager & publication AppliYou
│   ├── skills/             # Gestionnaire de briques dynamiques & filtrage recherche
│   └── voice/              # Piper TTS, Whisper ASR, VoiceBridge & speaker verification
├── skills/                 # Skills autonomes (academic_radar, ltm_bridge_finder, sysadmin, DJ...)
├── web/                    # Interface Web locale
├── pixel_architecture.md   # Documentation détaillée des modules internes
├── .env.example            # Gabarit des variables d'environnement
└── pixel_core_memory.example.json
```

---

## Licence

Ce projet est distribué sous licence [MIT](LICENSE).

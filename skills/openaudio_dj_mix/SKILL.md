---
name: openaudio_dj_mix
description: Moteur DJ OpenAudio (librosa, Mixxx DB, FFmpeg Rubberband, SciPy/NumPy DSP) avec normalisation EBU R128 (-14 LUFS), effets 80s (jet_flanger, echo_out, filter_sweep, vinyl_brake), sélection harmonique Camelot, courbe d'énergie Storytelling et mode radio Concierto Discoteque.
---

# OpenAudio Pro DJ Mix Skill

## Architecture & Non-Blocking Design
- **`skills/openaudio_dj_mix/manifest.json`** : Déclaration chargée par `internal/skills/manager.go`.
- **`skills/openaudio_dj_mix/run.py`** : Point d'entrée rapide. Décode uniquement la piste #1 (`part_000`) en solo depuis le début réel (`find_leading_silence_sample`), écrit `plan.json` et lance le worker détaché `openaudio_mix_worker.py` en arrière-plan pour ne **jamais bloquer** le thread principal Go. Mode **continu sans fin par défaut** sur PC sauf si un nombre explicite de titres est demandé (`5 titres`, `--max-tracks N`).
- **`skills/openaudio_dj_mix/openaudio_mix_worker.py`** : Génère progressivement `part_001 ..` en avance sur la lecture (`mpv` IPC gapless sur PC, `--live-stream` continu sur Smartphone via `/api/media/live_radio` et dans `Pixel DJ Studio`), en consultant en temps réel le pont **`Pixel DJ Director`** (`POST /api/dj/director/decide`) pour la sélection artistique et la chorégraphie des transitions.
- **`skills/openaudio_dj_mix/openaudio_engine.py`** : Cerveau d'analyse haute précision (BPM continu `±0,01 BPM` par régression de Theil-Sen + auto-guérison `bpm_ver = 2`, détection de kick zéro-phase `sosfiltfilt`, identification du **Temps 1 / Downbeat 4/4**, recalage élastique **battement par battement** `Rubberband --timemap --centre-focus` en RAM `/dev/shm`, roue Camelot, HPSS intro/outro) partagé à 100 % entre le skill (PC & Smartphone Concierto Discoteque) et `Pixel DJ Studio`.
- **Routage Go** : `internal/agent/superior.go` (`detectOpenAudioMixIntent` / `handleOpenAudioMixDirect`) et `internal/scheduler/handlers.go`.

---

## Paramètres CLI & JSON Exposés

Le script `run.py` accepte les requêtes naturelles (`"lance un mix avec Hits-Remix"`, `"concierto discoteque"`, `"lance Concierto Discoteque Hits-Remix en commençant par ..."`) ainsi que des paramètres explicites en CLI ou en objet JSON :

- **Mot-clé `"concierto discoteque"` (sans dossier explicite)** : sélectionne automatiquement au hasard les titres dans les 12 dossiers dédiés (`Remix01`, `Club_danse_party`, `Hits-Remix`, `Remix-80`, `MIX-EXTENDED`, `SOS-BAND`, `KC`, `Soul-80`, `125-BPM-80`, `Remix`, `hits-discoteque`, `Eart-Wind-And-Fire`), privilégie et ajuste les rythmes `120–125 BPM` + clé Camelot pour des mixes compatibles à parfaits, rejette les titres incompatibles (ou passe sur `vinyl_brake` en ultime repli si un titre forcé/hors tempo ne correspond pas) et privilégie les meilleures transitions (`creative_layer`, `stem_echo_out`, `loop_tease`, `crossfade`, `drop_in` sans `vinyl_brake` gratuit).

| Paramètre | Valeurs possibles | Défaut | Description |
| :--- | :--- | :--- | :--- |
| `transition_type` (`--transition-type`) | `auto`, `drop_in`, `crossfade`, `stem_echo_out`, `loop_tease`, `creative_layer`, `echo_drop_in` | `auto` | `drop_in` (entrée 80%→100%, maintien 5 s + fondu progressif), `crossfade` (Bass-Swap ~10–12 s beat-locked), `stem_echo_out` (isolation vocale 8–10 s avant mix + écho BPM `60000/BPM` ms sur Drop-in 100% + fade inst 1,5–2 s), `loop_tease`, `creative_layer`, ou `auto`. |
| `effect` (`--effect`) | `auto`, `none`, `jet_flanger`, `echo_out`, `filter_sweep`, `vinyl_brake` | `auto` | Effet DSP appliqué sur la piste sortante / montée de transition (`auto` sélectionne dynamiquement l'effet adapté au passage). |
| `mix_in_sec` (`--mix-in-sec`) | `float` (secondes) | `None` (HPSS auto) | Point d'entrée forcé (en secondes) sur les pistes entrantes `1..N`. |
| `mix_out_sec` (`--mix-out-sec`) | `float` (secondes) | `None` (HPSS auto) | Point de sortie forcé (en secondes) avant la transition. |
| `short_mix` (`--short-mix`) | `bool` | `False` | Variante **Mix Courts** : détecte la fin du 1er refrain via HPSS + enveloppe énergétique et enchaîne dynamiquement juste après sans laisser la piste continuer après le 1er refrain (`pace: short`). |
| `folder` | `string` | `""` | Nom du répertoire cible dans `~/Musique`. |
| `start_track` | `string` | `""` | Titre/fichier exact ou partiel pour imposer la piste #1. |
| `--render-transition-test` | `<trackA> <trackB> --out <file>` | — | Mode validation CLI isolé rendant uniquement une transition test (`5 s` avant + transition + `6 s` après). |

### Exemple d'appel JSON structuré
```bash
skills/openaudio_dj_mix/venv/bin/python skills/openaudio_dj_mix/run.py \
  '{"folder":"Hits-Remix","start_track":"Celebration","transition_type":"drop_in","effect":"jet_flanger"}'
```

---

## Moteur d'Effets Audio DSP (Années 80)

1. **`jet_flanger` (`apply_jet_flanger` & `apply_midtrack_jet_flourish`)** : Flanger/comb LFO modulé entre `0,5 ms` et `4,3 ms` avec feedback élevé (`0.65`) synchronisé au tempo sur les montées instrumentales, avant les Drop-In, et en **effet standalone aléatoire** (~4–6 s) sur une plage instrumentale en plein milieu de morceau sans introduire de mix.
2. **`echo_out` (`apply_echo_out`)** : Calcul dynamique du délai selon le BPM sortant (`delay_ms = 60000 / bpm` à la noire, `30000 / bpm` à la croche par défaut), appliqué sur les `2` à `4` derniers temps avant coupure avec réchauffement passe-bas BBD (`3,2 kHz`).
3. **`filter_sweep` (`apply_filter_sweep`)** : Balayage progressif de fréquence passe-haut (`70 Hz → 2200 Hz`, ou passe-bas `lowpass`) multi-bandes sans clic pour dégager les basses pendant l'entrée de la piste suivante.
4. **`vinyl_brake` (`render_vinyl_brake_echo_transition`)** : Ralentissement rapide du pitch/tempo (`~0,65 s`) suivi d'une **chambre d'écho style 80 prononcée (`>= 3,2 s`)** sur l'arrêt seul pendant que la piste suivante continue au tempo exact.
5. **`loop_tease` (`render_loop_tease_transition`)** : Lorsque le nouveau titre démarre sur une séquence percussive rythmée, extraction d'une boucle 4 temps synchronisée barre par barre sur le morceau sortant pendant **`>= 10 s` en arrière-plan à `70 %` de volume**, puis lâcher exact sur le temps au moment du mix.
6. **`creative_layer` (`render_creative_superposition_transition`)** : Sur deux morceaux dotés d'une longue séquence rythmique sans paroles (`>= 18 s`), superposition créative longue (`20–32 s`) avec échange progressif des basses.
7. **`stem_echo_out` (`render_stem_echo_out_transition`)** :
   - **Quand déclencher** : Idéalement sur des **fins de couplets ou refrains chantés de la piste A vers une intro rythmique de la piste B** (sélectionné automatiquement par `choose_transition_mode` via `_assess_stem_echo_out_suitability`, ou explicitement via `--transition-type stem_echo_out` / JSON / requête Pixel `stem_echo_out` / `écho vocal`).
   - **Pipeline sonore** : Sur les `8–10 s` précédant `T = 0`, isolation du stem vocal → filtre passe-bande `320–3200 Hz` (`highpass=f=320, lowpass=f=3200`) → chambre d'écho multi-tap synchronisée à la noire (`delay_ms = 60000 / BPM`, taps `k * 60000 / BPM`, `apad=pad_dur=4`, décroissance progressive sur `4 s` après coupure). À `T = 0` : coupure nette de la voix sèche de A, fade-out rapide (`1,5–2,0 s`) de l'instrumentale de A, lancement de B en **Drop-in à 100 %**, et superposition de la traînée d'écho vocale (`4 s`) par-dessus le début de B sans clipping.
   - **Stratégie de séparation** : Fallback natif **FFmpeg zéro-latence** (`pan=mono|c0=0.5*c0+0.5*c1`, `highpass=f=320,lowpass=f=3200`, `apad=pad_dur=4`, `aecho`) actif instantanément ; si `demucs` ou `open-unmix` (`umx`) est présent (`detect_stem_separator_backend`), exécution asynchrone en lookahead (`T - 15 s`, `StemSeparationLookahead`) pendant la lecture de la piste A.

---

## Règles de Direction Artistique DJ ("Creative Set Builder")

1. **Règle Harmonique (Camelot Wheel)** :
   - Privilégier strictement les transitions compatibles : même clé (`8A → 8A`, score +30), déplacement `±1` sur la roue (`8A → 9A` / `7A`, +25) ou passage relatif Majeur/Mineur (`8A ↔ 8B`, +22).
2. **Pré-écoute DJ en Arrière-Plan (`prelisten_cue_pair_from_arrays`, `refine_cue_pair_on_tail`, `BackgroundPreListener`) & Versions Longues** :
   - Le détecteur HPSS (`find_mix_windows_from_pcm`, `hpss_ver = 7`) étend la recherche sur les **versions longues / maxi (`>= 4 min`)** jusqu'à `~150 s` avant la fin et privilégie le premier groove instrumental énergique juste après le dernier refrain chanté au lieu de dériver vers la fin qui s'éteint.
   - Avant de trancher le point de coupe de la piste A et l'entrée de la piste B, Pixel effectue une **pré-écoute silencieuse en arrière-plan** (`BackgroundPreListener` / `prelisten_track_pair_background`) sur plusieurs couples `(out_cand, in_cand)` alignés à la phrase (corrélation kick `<180 Hz`, absence de conflit vocal `320–3200 Hz`, continuité rythmique et punch d'entrée), puis réalise un verrouillage fin à `44,1 kHz` (`refine_cue_pair_on_tail`) une fois les deux pistes décodées.
3. **Interdiction de Superposer Deux Voix** :
   - Le détecteur HPSS (`find_mix_windows_from_pcm`) sépare harmoniques vocales (`300–3200 Hz`) et percussions/kicks (`40–200 Hz`) pour placer `mix_in_sec` sur une zone batterie sans chant et `mix_out_sec` sur un break/outro instrumental.
   - En mode **Concierto Discoteque**, les singels (`~/Musique/Marcas/singels/` ou `~/Musique/Marcas/`) et l'Apertura sont placés après `4–5 s` sur la zone la moins vocale (`find_best_jingle_spot_in_body`) avec la musique maintenue à `100 %` (sans baisse de volume).
3. **Gestion de la Courbe BPM & Énergie (Storytelling) & Durée Adaptative de Mix** :
   - **Durée adaptative automatique (`assess_adaptive_transition_pace`)** :
     - **`long` (`12–21 s` / `24–40+` temps)** : style *Concierto années 80* lorsque les deux morceaux ont une piste rythmique stable (`CV <= 0.115`) et un long couloir sans conflit vocal (`>= 12,5 s`).
     - **`medium` (`8,2–11,2 s` / `16–20` temps)** : transition équilibrée par défaut (`5 s` de maintien en Drop-In).
     - **`quick` (`4,2–6,2 s` / `8–12` temps)** : passage serré dès que les voix arrivent vite, que la queue est courte ou que le tempo d'origine est instable.
   - Démarrage mid-tempo (`~108–118 BPM` lorsque le répertoire le permet, sauf si un titre de départ est imposé — qui démarre alors depuis le vrai début via `find_leading_silence_sample`).
   - Montée progressive vers le pic d'énergie (`~122–128 BPM`) sur le cœur du set, puis respiration légère sur le final.
   - Stretch **Rubberband Master Tempo** borné à `±8 %` pour conserver le timbre naturel, suivi d'une normalisation **EBU R128 (`-14.0 LUFS`)** sur l'intégralité de chaque piste.
4. **Cache JSON Local par Répertoire** :
   - Chaque répertoire analysé est mis en cache dans `~/.cache/pixel_openaudio_dj/folders/<dossier>_<hash>.json` (BPM, clé Camelot, `mix_in_sec`, `mix_out_sec`, énergie, `vocal_ratio`).

---

## Validation CLI

Tester une transition avec `jet_flanger` ou `echo_out` entre deux pistes locales :
```bash
/home/marceloc/Documents/Pixel/skills/openaudio_dj_mix/venv/bin/python \
  /home/marceloc/Documents/Pixel/skills/openaudio_dj_mix/run.py \
  --render-transition-test "<chemin_piste_A.mp3>" "<chemin_piste_B.mp3>" \
  --transition-type drop_in --effect jet_flanger --out /tmp/test_jet.flac
```

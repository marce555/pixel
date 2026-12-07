---
name: dj_mix_scraper
description: Scraping multi-sources de sites spécialisés DJ & mixage (MixesDB, 1001Tracklists, RemixRotation Beatport/Traxsource, Deezer Curated DJ Playlists, Official Dance Charts, SongBPM) pour recommander des listes thématiques de véritables Hits compatibles en BPM et clé Camelot, prêts à télécharger via yt-dlp en qualité Hi-Fi (FLAC / MP3 320 kbps).
---

# DJ Mix Scraper — Recherche Avancée Thématique & BPM

## Sources spécialisées scrapées en parallèle
1. **MixesDB (`mixesdb.com`)** — Wiki de tracklists réels de sets DJ (Boiler Room, NTS, Defected, clubs). Mesure le consensus inter-sets.
2. **1001Tracklists (`1001tracklists.com`)** — Pages de genres DJ et classements club hebdomadaires / trending.
3. **RemixRotation (`remixrotation.com`)** — Agrégateur JSON des Top 100 **Beatport**, **Traxsource** et **Juno Download** sur 30 genres DJ.
4. **Deezer Curated DJ Playlists (`api.deezer.com`)** — Playlists thématiques DJ et classement de popularité réel (`rank` Hits) + extraits audio 30s.
5. **Official Charts Dance Singles (`officialcharts.com`)** — Top 40 officiel des singles Dance / Club UK.
6. **SongBPM (`songbpm.com`)** — Enrichissement parallèle du **BPM réel** et de la **clé musicale / roue Camelot** avec cache local persistant.

## Utilisation CLI
```bash
# Mode structuré JSON (utilisé par Pixel DJ Studio)
python3 skills/dj_mix_scraper/run.py discover '{"theme":"Italo Disco 80s","target_bpm":120,"tolerance":5.0,"camelot":"8A","limit":25}'

# Mode conversationnel (utilisé par Pixel SkillManager)
python3 skills/dj_mix_scraper/run.py "Afro House 122 bpm"
```

#!/usr/bin/env bash
# Télécharge Qwen4-35B-A3B (GGUF + mmproj vision) depuis Hugging Face vers ~/models/qwen4-35b-a3b/
# Usage:
#   ./scripts/download-qwen4.sh                  # UD-IQ4_XS (recommandé pour RTX 5060 8 Go + 32 Go RAM)
#   ./scripts/download-qwen4.sh Q4_K_S           # Variante Q4_K_S
#   QUANT=UD-IQ4_XS HF_REPO=unsloth/Qwen4-35B-A3B-GGUF ./scripts/download-qwen4.sh
set -euo pipefail

QUANT="${1:-${QUANT:-UD-IQ4_XS}}"
HF_REPO="${HF_REPO:-unsloth/Qwen4-35B-A3B-GGUF}"
DEST_DIR="${PIXEL_QWEN4_DIR:-${HOME}/models/qwen4-35b-a3b}"
MMPROJ_PREF="${PIXEL_QWEN4_MMPROJ_PREF:-mmproj-BF16.gguf mmproj-F16.gguf mmproj-Qwen4-35B-A3B-BF16.gguf mmproj-Qwen4-35B-A3B-F16.gguf}"

mkdir -p "${DEST_DIR}"

echo "============================================================"
echo "  Téléchargement Qwen4-35B-A3B (${QUANT})"
echo "  Dépôt HF  : ${HF_REPO}"
echo "  Destination: ${DEST_DIR}"
echo "============================================================"

# Si hf ou huggingface-cli est disponible, l'utiliser en priorité
if command -v hf >/dev/null 2>&1; then
    echo "[HF] Utilisation de 'hf download'..."
    hf download "${HF_REPO}" \
        --local-dir "${DEST_DIR}" \
        --include "*${QUANT}*.gguf" \
        --include "*mmproj*F16*.gguf" \
        --include "*mmproj*BF16*.gguf"
    echo "[OK] Fichiers disponibles dans ${DEST_DIR}:"
    ls -lh "${DEST_DIR}"
    exit 0
elif command -v huggingface-cli >/dev/null 2>&1; then
    echo "[HF] Utilisation de 'huggingface-cli download'..."
    huggingface-cli download "${HF_REPO}" \
        --local-dir "${DEST_DIR}" \
        --include "*${QUANT}*.gguf" \
        --include "*mmproj*F16*.gguf" \
        --include "*mmproj*BF16*.gguf"
    echo "[OK] Fichiers disponibles dans ${DEST_DIR}:"
    ls -lh "${DEST_DIR}"
    exit 0
fi

# Fallback sans dépendance Python : interrogation API Hugging Face + curl avec reprise (-C -)
echo "[HF] 'hf'/'huggingface-cli' absent : découverte via API Hugging Face + téléchargement curl (reprise activée)..."

AUTH_HEADER=()
if [ -n "${HF_TOKEN:-}" ]; then
    AUTH_HEADER=(-H "Authorization: Bearer ${HF_TOKEN}")
fi

FILES_JSON="$(curl -fsSL "${AUTH_HEADER[@]}" "https://huggingface.co/api/models/${HF_REPO}/tree/main?recursive=true")"

mapfile -t TARGET_FILES < <(printf '%s' "${FILES_JSON}" | python3 -c '
import json, sys

quant = sys.argv[1].lower()
mmproj_prefs = sys.argv[2].split()
entries = json.load(sys.stdin)

paths = [e.get("path", "") for e in entries if e.get("type") == "file" and e.get("path", "").endswith(".gguf")]

# 1. Sélectionner tous les shards correspondant à la quantification demandée
model_files = sorted([p for p in paths if quant in p.lower() and "mmproj" not in p.lower()])
if not model_files:
    model_files = sorted([p for p in paths if quant.replace("_", "-") in p.lower() and "mmproj" not in p.lower()])

# 2. Sélectionner le meilleur projecteur multimodal mmproj
mmproj_file = None
mmprojs = [p for p in paths if "mmproj" in p.lower()]
for pref in mmproj_prefs:
    for p in mmprojs:
        if p.lower().endswith(pref.lower()):
            mmproj_file = p
            break
    if mmproj_file:
        break
if not mmproj_file and mmprojs:
    for kw in ("bf16", "f16", "q8_0"):
        for p in mmprojs:
            if kw in p.lower():
                mmproj_file = p
                break
        if mmproj_file:
            break
    if not mmproj_file:
        mmproj_file = sorted(mmprojs)[0]

for f in model_files:
    print(f)
if mmproj_file:
    print(mmproj_file)
' "${QUANT}" "${MMPROJ_PREF}")

if [ "${#TARGET_FILES[@]}" -eq 0 ]; then
    echo "[ERREUR] Aucun fichier GGUF trouvé pour '${QUANT}' dans ${HF_REPO}." >&2
    echo "Vérifiez le nom du dépôt ou la quantification (ex: UD-IQ4_XS, Q4_K_S)." >&2
    exit 1
fi

echo "[HF] Fichiers sélectionnés (${#TARGET_FILES[@]}) :"
for f in "${TARGET_FILES[@]}"; do
    echo "  - ${f}"
done

for rel_path in "${TARGET_FILES[@]}"; do
    out_file="${DEST_DIR}/$(basename "${rel_path}")"
    url="https://huggingface.co/${HF_REPO}/resolve/main/${rel_path}?download=true"
    echo ""
    echo "[Download] ${rel_path} -> ${out_file}"
    curl -fL --retry 5 --retry-delay 3 -C - "${AUTH_HEADER[@]}" -o "${out_file}" "${url}"
done

echo ""
echo "[OK] Téléchargement terminé ! Contenu de ${DEST_DIR} :"
ls -lh "${DEST_DIR}"

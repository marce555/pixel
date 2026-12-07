#!/usr/bin/env bash
# Démarre llama-server pour Qwen4-35B-A3B en mode hybride optimisé :
#   - RTX 5060 8 Go VRAM : attention partagée, routeur MoE, embeddings I/O, KV cache q8_0 (~6,6 à 7,2 Go max)
#   - 32 Go RAM LPDDR5X + SSD NVMe (mmap, --no-mlock) : experts MoE et table n-gram (20,5B)
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MODEL_DIR="${PIXEL_QWEN4_DIR:-${HOME}/models/qwen4-35b-a3b}"
HOST="${PIXEL_QWEN4_HOST:-127.0.0.1}"
PORT="${PIXEL_QWEN4_PORT:-52627}"
# --ctx-size est divisé par -np (2 slots) dans llama-server : 65536 = 32768 tokens garantis par slot.
# Sur Qwen4-35B-A3B (10 couches full-attention / 31 DeltaNet, KV q8_0 ≈ 10,9 Ko/token), 65536 ne consomme que ~696 Mo de VRAM.
CTX_SIZE="${PIXEL_QWEN4_CTX_SIZE:-65536}"
PARALLEL_SLOTS="${PIXEL_QWEN4_NP:-2}"
THREADS="${PIXEL_QWEN4_THREADS:-12}"
THREADS_BATCH="${PIXEL_QWEN4_THREADS_BATCH:-16}"
GPU_LAYERS="${PIXEL_QWEN4_NGL:-99}"
# Offloading strict : garde attention/routeur/KV en VRAM et décharge experts MoE + table n-gram en RAM/NVMe mmap
TENSOR_OVERRIDES="${PIXEL_QWEN4_OT:-blk\.[0-9]+\.ffn_.*_exps\.weight=CPU,(ple_ngram_embd|per_layer_token_embd).*=CPU}"
MMPROJ_OFFLOAD="${PIXEL_QWEN4_MMPROJ_OFFLOAD:-auto}" # auto|on|off (mettre 'off' si VRAM trop serrée avec llama-embed)

# 1. Résolution du binaire llama-server avec CUDA
LLAMA_SERVER="${PIXEL_LLAMA_CUDA_BIN:-}"
if [ -z "${LLAMA_SERVER}" ]; then
    if [ -x "${SCRIPT_DIR}/llama-server-cuda" ]; then
        LLAMA_SERVER="${SCRIPT_DIR}/llama-server-cuda"
    elif [ -x "/usr/local/bin/llama-server" ]; then
        LLAMA_SERVER="/usr/local/bin/llama-server"
    else
        LLAMA_SERVER="$(command -v llama-server || true)"
    fi
fi

if [ -z "${LLAMA_SERVER}" ] || [ ! -x "${LLAMA_SERVER}" ]; then
    echo "[Qwen4 LLM] ERREUR : binaire llama-server introuvable. Lancez ./scripts/build-llama-cuda.sh" >&2
    exit 1
fi

if [ -d "${SCRIPT_DIR}/llama-cuda-libs" ]; then
    export LD_LIBRARY_PATH="${SCRIPT_DIR}/llama-cuda-libs:/opt/cuda/lib64:${LD_LIBRARY_PATH:-}"
elif [ -d "/opt/cuda/lib64" ]; then
    export LD_LIBRARY_PATH="/opt/cuda/lib64:${LD_LIBRARY_PATH:-}"
fi
export CUDA_VISIBLE_DEVICES="${CUDA_VISIBLE_DEVICES:-0}"

# 2. Résolution automatique du fichier GGUF principal (shard 00001 ou mono-fichier)
MODEL_PATH="${PIXEL_QWEN4_MODEL_PATH:-}"
if [ -z "${MODEL_PATH}" ]; then
    # Priorité : UD-IQ4_XS shard 1, puis UD-IQ4_XS unique, puis Q4_K_S shard 1, puis tout Qwen4 GGUF hors mmproj
    for pattern in \
        "*UD-IQ4_XS*00001*.gguf" \
        "*UD-IQ4_XS*.gguf" \
        "*Q4_K_S*00001*.gguf" \
        "*Q4_K_S*.gguf" \
        "*Qwen4*00001*.gguf" \
        "*Qwen4*.gguf"; do
        found="$(find "${MODEL_DIR}" -maxdepth 2 -type f -iname "${pattern}" ! -iname "*mmproj*" 2>/dev/null | sort | head -n 1 || true)"
        if [ -n "${found}" ]; then
            MODEL_PATH="${found}"
            break
        fi
    done
fi

if [ -z "${MODEL_PATH}" ] || [ ! -f "${MODEL_PATH}" ]; then
    echo "[Qwen4 LLM] ERREUR : modèle GGUF introuvable dans ${MODEL_DIR}." >&2
    echo "[Qwen4 LLM] Exécutez d'abord : ./scripts/download-qwen4.sh" >&2
    exit 1
fi

# 3. Résolution automatique du projecteur multimodal mmproj (Vision native)
MMPROJ_PATH="${PIXEL_QWEN4_MMPROJ_PATH:-}"
if [ -z "${MMPROJ_PATH}" ]; then
    for pattern in "*mmproj*BF16*.gguf" "*mmproj*F16*.gguf" "*mmproj*Q8_0*.gguf" "*mmproj*.gguf"; do
        found="$(find "${MODEL_DIR}" -maxdepth 2 -type f -iname "${pattern}" 2>/dev/null | sort | head -n 1 || true)"
        if [ -n "${found}" ]; then
            MMPROJ_PATH="${found}"
            break
        fi
    done
fi

ARGS=(
    -m "${MODEL_PATH}"
    --host "${HOST}"
    --port "${PORT}"
    -ngl "${GPU_LAYERS}"
    -ot "${TENSOR_OVERRIDES}"
    --load-mode mmap
    --flash-attn on
    -ctk q8_0
    -ctv q8_0
    --ctx-size "${CTX_SIZE}"
    -b 1024
    -ub 512
    -np "${PARALLEL_SLOTS}"
    -sps 0.5
    -t "${THREADS}"
    -tb "${THREADS_BATCH}"
    --jinja
    --reasoning-format deepseek
    -a "qwen4-35b-a3b,qwen4,Qwen4-35B-A3B,default"
)

if [ -n "${MMPROJ_PATH}" ] && [ -f "${MMPROJ_PATH}" ]; then
    ARGS+=(--mmproj "${MMPROJ_PATH}")
    if [ "${MMPROJ_OFFLOAD}" = "off" ]; then
        ARGS+=(--no-mmproj-offload)
    fi
fi

echo "[Qwen4 LLM] Démarrage llama-server sur http://${HOST}:${PORT}"
echo "[Qwen4 LLM] Binaire  : ${LLAMA_SERVER}"
echo "[Qwen4 LLM] Modèle   : ${MODEL_PATH}"
echo "[Qwen4 LLM] MMProj   : ${MMPROJ_PATH:-"(aucun - texte seul)"}"
echo "[Qwen4 LLM] Contexte : ${CTX_SIZE} tokens (${PARALLEL_SLOTS} slots, $((CTX_SIZE / PARALLEL_SLOTS)) tokens/slot) | KV: q8_0 | Offload: ${TENSOR_OVERRIDES}"

exec "${LLAMA_SERVER}" "${ARGS[@]}"

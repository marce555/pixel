#!/usr/bin/env bash
# Compile llama-server avec support CUDA natif pour NVIDIA RTX 5060 (Blackwell sm_120) sous CachyOS
# afin de supporter l'architecture Qwen4-35B-A3B, --jinja, --reasoning-effort, -ot et --mmproj.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PIXEL_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
SRC_DIR="${PIXEL_LLAMA_CPP_SRC:-${HOME}/tools/llama.cpp}"
BUILD_DIR="${SRC_DIR}/build-cuda"
OUT_BIN="${PIXEL_DIR}/bin/llama-server-cuda"
OUT_LIB_DIR="${PIXEL_DIR}/bin/llama-cuda-libs"
CUDA_ARCH="${PIXEL_CUDA_ARCH:-120}"

export PATH="/opt/cuda/bin:${PATH}"

if ! command -v nvcc >/dev/null 2>&1; then
    echo "[ERREUR] nvcc introuvable. Installez CUDA (/opt/cuda/bin) avant de compiler." >&2
    exit 1
fi

mkdir -p "$(dirname "${SRC_DIR}")" "${OUT_LIB_DIR}"

if [ -d "${SRC_DIR}/.git" ]; then
    echo "[Build] Mise à jour de ${SRC_DIR}..."
    git -C "${SRC_DIR}" fetch --depth 1 origin master || git -C "${SRC_DIR}" fetch origin
    git -C "${SRC_DIR}" reset --hard origin/master || git -C "${SRC_DIR}" pull --ff-only
else
    echo "[Build] Clonage de ggml-org/llama.cpp dans ${SRC_DIR}..."
    git clone --depth 1 https://github.com/ggml-org/llama.cpp.git "${SRC_DIR}"
fi

echo "[Build] Configuration CMake CUDA (sm_${CUDA_ARCH}, Flash Attention, Ninja)..."
cmake -S "${SRC_DIR}" -B "${BUILD_DIR}" -G Ninja \
    -DCMAKE_BUILD_TYPE=Release \
    -DGGML_CUDA=ON \
    -DCMAKE_CUDA_ARCHITECTURES="${CUDA_ARCH}" \
    -DGGML_CUDA_FA_ALL_QUANTS=ON \
    -DGGML_NATIVE=ON \
    -DBUILD_SHARED_LIBS=ON \
    -DLLAMA_BUILD_TESTS=OFF \
    -DLLAMA_BUILD_EXAMPLES=OFF

echo "[Build] Compilation de llama-server sur $(nproc) threads..."
cmake --build "${BUILD_DIR}" --target llama-server -j "$(nproc)"

cp -f "${BUILD_DIR}/bin/llama-server" "${OUT_BIN}"
chmod +x "${OUT_BIN}"

# Copier les bibliothèques partagées ggml/llama/mtmd fraîchement compilées
find "${BUILD_DIR}/bin" -maxdepth 1 -name 'lib*.so*' -exec cp -Pf {} "${OUT_LIB_DIR}/" \;
if [ -d "${BUILD_DIR}/src" ]; then
    find "${BUILD_DIR}/src" -maxdepth 2 -name 'lib*.so*' -exec cp -Pf {} "${OUT_LIB_DIR}/" \;
fi
if [ -d "${BUILD_DIR}/ggml" ]; then
    find "${BUILD_DIR}/ggml" -maxdepth 3 -name 'lib*.so*' -exec cp -Pf {} "${OUT_LIB_DIR}/" \;
fi
if [ -d "${BUILD_DIR}/tools/mtmd" ]; then
    find "${BUILD_DIR}/tools/mtmd" -maxdepth 2 -name 'lib*.so*' -exec cp -Pf {} "${OUT_LIB_DIR}/" \;
fi

echo ""
echo "[OK] Binaire installé : ${OUT_BIN}"
echo "[Check] Périphériques détectés :"
LD_LIBRARY_PATH="${OUT_LIB_DIR}:/opt/cuda/lib64:${LD_LIBRARY_PATH:-}" "${OUT_BIN}" --list-devices

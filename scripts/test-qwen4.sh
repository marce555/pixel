#!/usr/bin/env bash
# Script de validation complète Qwen4-35B-A3B pour Pixel (RTX 5060 8 Go + 32 Go RAM CachyOS)
# Valide :
#   1. Empreinte mémoire VRAM (nvidia-smi) et RAM (free -h) + exclusivité (pas de double modèle)
#   2. Débit en tokens/s en mode temps réel (reasoning_effort: "none", enable_thinking: false)
#   3. Fonctionnement d'un tool_call strict et séparation propre reasoning_content vs content en mode "high"
set -euo pipefail

QWEN4_URL="${PIXEL_QWEN4_URL:-http://127.0.0.1:52627/v1}"
QWEN4_HEALTH="${QWEN4_URL%/v1}/health"
QWEN4_MODEL="${PIXEL_QWEN4_MODEL:-qwen4-35b-a3b}"
PIXEL_API="${PIXEL_API_URL:-http://127.0.0.1:8080}"

echo "============================================================"
echo "  Validation Qwen4-35B-A3B pour Pixel"
echo "  Endpoint : ${QWEN4_URL} (modèle: ${QWEN4_MODEL})"
echo "============================================================"

echo ""
echo "── [1/4] Empreinte Mémoire VRAM / RAM & Exclusivité Services ──"
if command -v nvidia-smi >/dev/null 2>&1; then
    nvidia-smi --query-gpu=name,memory.used,memory.total,memory.free,utilization.gpu --format=csv
else
    echo "[WARN] nvidia-smi introuvable."
fi
echo ""
free -h

echo ""
echo "Services systemd utilisateur actifs :"
for unit in pixel-llm-qwen4.service pixel-llm-qwen35.service llama-cuda.service llama-vulkan.service llama-embed.service; do
    st="$(systemctl --user is-active "${unit}" 2>/dev/null || true)"
    printf "  %-28s : %s\n" "${unit}" "${st:-inactive}"
done

# Vérifier qu'on ne garde pas Qwen3.5 et Qwen4 chargés simultanément
q4_active="$(systemctl --user is-active pixel-llm-qwen4.service 2>/dev/null || true)"
q35_active="$(systemctl --user is-active pixel-llm-qwen35.service 2>/dev/null || true)"
legacy_active="$(systemctl --user is-active llama-cuda.service 2>/dev/null || true)"
if [ "${q4_active}" = "active" ] && { [ "${q35_active}" = "active" ] || [ "${legacy_active}" = "active" ]; }; then
    echo "[ALERTE] Qwen4 ET Qwen3.5 semblent actifs simultanément ! Risque de saturation VRAM/RAM." >&2
    exit 1
fi

echo ""
echo "── [2/4] Vérification Santé (/health) ──"
if ! health_resp="$(curl -fsS --max-time 5 "${QWEN4_HEALTH}")"; then
    echo "[ERREUR] ${QWEN4_HEALTH} injoignable. Démarrez d'abord : systemctl --user start pixel-llm-qwen4.service" >&2
    exit 1
fi
echo "Réponse /health : ${health_resp}"

echo ""
echo "── [3/4] Benchmark Temps Réel (reasoning_effort=none / enable_thinking=false) ──"
python3 - "${QWEN4_URL}" "${QWEN4_MODEL}" <<'PY'
import json, sys, time, urllib.request

base_url, model = sys.argv[1].rstrip("/"), sys.argv[2]
payload = {
    "model": model,
    "messages": [
        {"role": "system", "content": "Tu es Pixel. Réponds de façon concise en français."},
        {"role": "user", "content": "Explique en 3 phrases courtes comment fonctionne un modèle Mixture-of-Experts."}
    ],
    "max_tokens": 180,
    "temperature": 0.2,
    "reasoning_effort": "none",
    "chat_template_kwargs": {"enable_thinking": False},
}
req = urllib.request.Request(
    base_url + "/chat/completions",
    data=json.dumps(payload).encode(),
    headers={"Content-Type": "application/json"},
)
t0 = time.perf_counter()
with urllib.request.urlopen(req, timeout=120) as resp:
    data = json.loads(resp.read().decode())
dt = time.perf_counter() - t0

msg = data["choices"][0]["message"]
content = (msg.get("content") or "").strip()
reasoning = (msg.get("reasoning_content") or "").strip()
usage = data.get("usage", {})
comp_toks = usage.get("completion_tokens", 0)
timings = data.get("timings", {})
tps = timings.get("predicted_per_second") or (comp_toks / dt if dt > 0 else 0.0)
ttft_ms = timings.get("prompt_ms", 0.0)

print(f"  Durée totale     : {dt:.2f}s (prefill: {ttft_ms:.0f} ms)")
print(f"  Tokens générés   : {comp_toks}")
print(f"  Vitesse estimée  : {tps:.2f} tokens/s")
print(f"  Reasoning leaks  : {'NON (propre)' if not reasoning and '<think>' not in content.lower() else 'OUI -> ' + repr(reasoning[:80])}")
print(f"  Réponse          : {content}")
if not content:
    sys.exit("ERREUR: contenu vide en mode temps réel")
PY

echo ""
echo "── [4/4] Validation Mode Analytique (high) : tool_call + séparation reasoning_content ──"
python3 - "${QWEN4_URL}" "${QWEN4_MODEL}" <<'PY'
import json, sys, time, urllib.request

base_url, model = sys.argv[1].rstrip("/"), sys.argv[2]
payload = {
    "model": model,
    "messages": [
        {"role": "system", "content": "Tu es Pixel. Utilise l'outil fourni pour vérifier l'état d'un serveur."},
        {"role": "user", "content": "Peux-tu vérifier le statut du serveur appliyou.fr et son utilisation disque ?"}
    ],
    "max_tokens": 512,
    "temperature": 0.2,
    "reasoning_effort": "high",
    "chat_template_kwargs": {"enable_thinking": True, "reasoning_effort": "high"},
    "tools": [
        {
            "type": "function",
            "function": {
                "name": "check_server_health",
                "description": "Vérifie l'état de santé et le disque d'un serveur distant.",
                "parameters": {
                    "type": "object",
                    "properties": {
                        "host": {"type": "string", "description": "Nom d'hôte du serveur"},
                        "check_disk": {"type": "boolean", "description": "Inclure l'état disque"}
                    },
                    "required": ["host"]
                }
            }
        }
    ],
    "tool_choice": "auto",
}
req = urllib.request.Request(
    base_url + "/chat/completions",
    data=json.dumps(payload).encode(),
    headers={"Content-Type": "application/json"},
)
t0 = time.perf_counter()
with urllib.request.urlopen(req, timeout=180) as resp:
    data = json.loads(resp.read().decode())
dt = time.perf_counter() - t0

choice = data["choices"][0]
msg = choice["message"]
reasoning = (msg.get("reasoning_content") or "").strip()
content = (msg.get("content") or "").strip()
tool_calls = msg.get("tool_calls") or []

print(f"  Durée analytique : {dt:.2f}s | finish_reason={choice.get('finish_reason')}")
print(f"  reasoning_content: {len(reasoning)} car. ({reasoning[:120]!r}...)")
print(f"  content final    : {content!r}")
print(f"  tool_calls ({len(tool_calls)}) : {json.dumps(tool_calls, ensure_ascii=False)}")

if not tool_calls:
    sys.exit("ERREUR: aucun tool_call généré par Qwen4")
if "<think>" in content.lower():
    sys.exit("ERREUR: balise <think> présente dans content au lieu de reasoning_content")
print("  [OK] tool_call valide et séparation reasoning_content confirmée !")
PY

echo ""
echo "── Bonus : État de l'API Admin Pixel (${PIXEL_API}/api/admin/llm/status) ──"
if curl -fsS --max-time 3 "${PIXEL_API}/api/admin/llm/status" >/tmp/pixel_llm_status.json 2>/dev/null; then
    python3 -m json.tool /tmp/pixel_llm_status.json | head -n 35
    rm -f /tmp/pixel_llm_status.json
else
    echo "  (Pixel HTTP non démarré ou sur un autre port — ignoré)"
fi

echo ""
echo "[SUCCÈS] Toutes les validations Qwen4-35B-A3B sont passées."

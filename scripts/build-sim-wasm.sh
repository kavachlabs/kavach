#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KAVACH_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
OUT_DIR="${1:-${KAVACH_ROOT}/../web/public/wasm}"

mkdir -p "${OUT_DIR}"

WASM_OUT="${OUT_DIR}/kavach-sim.wasm"
BR_OUT="${OUT_DIR}/kavach-sim.wasm.br"
EXEC_OUT="${OUT_DIR}/wasm_exec.js"

echo "==> Building kavach-sim.wasm (GOOS=js GOARCH=wasm)..."
(
  cd "${KAVACH_ROOT}"
  GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o "${WASM_OUT}" ./cmd/kavach-wasm
)

GOROOT_DIR="$(go env GOROOT)"
if [[ -f "${GOROOT_DIR}/lib/wasm/wasm_exec.js" ]]; then
  cp "${GOROOT_DIR}/lib/wasm/wasm_exec.js" "${EXEC_OUT}"
elif [[ -f "${GOROOT_DIR}/misc/wasm/wasm_exec.js" ]]; then
  cp "${GOROOT_DIR}/misc/wasm/wasm_exec.js" "${EXEC_OUT}"
else
  echo "error: wasm_exec.js not found under ${GOROOT_DIR}" >&2
  exit 1
fi

if command -v brotli >/dev/null 2>&1; then
  echo "==> Compressing kavach-sim.wasm with brotli -9..."
  brotli -9 -f -k "${WASM_OUT}"
else
  echo "error: brotli CLI not found in PATH" >&2
  exit 1
fi

RAW_BYTES=$(wc -c < "${WASM_OUT}" | tr -d ' ')
BR_BYTES=$(wc -c < "${BR_OUT}" | tr -d ' ')
EXEC_BYTES=$(wc -c < "${EXEC_OUT}" | tr -d ' ')

RAW_MB=$(awk "BEGIN { printf \"%.2f\", ${RAW_BYTES} / 1048576 }")
BR_MB=$(awk "BEGIN { printf \"%.2f\", ${BR_BYTES} / 1048576 }")

echo "==> Build complete:"
echo "    ${WASM_OUT}: ${RAW_BYTES} bytes (${RAW_MB} MB)"
echo "    ${BR_OUT}:   ${BR_BYTES} bytes (${BR_MB} MB)"
echo "    ${EXEC_OUT}: ${EXEC_BYTES} bytes"

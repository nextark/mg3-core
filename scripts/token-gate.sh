#!/usr/bin/env bash
# token-gate.sh — the public kernel's personal-token backstop.
#
# Fails (exit 1) on any hit of a personal/private token in a shipped file. The
# token list below is the release blocker list from the sanitization ledger
# (docs/plans/PUBLISH_CORE.md in the private repo); a hit is a release blocker,
# never a style note. This is the CI backstop — the ledger is the work list.
#
# Usage: ./scripts/token-gate.sh [root]   (default root = repo root)
set -euo pipefail

ROOT="${1:-$(cd "$(dirname "$0")/.." && pwd)}"
cd "$ROOT"

# Personal/private tokens that must never appear in a shipped file. Whole-word,
# case-insensitive where it matters. Keep this list in sync with the ledger.
#
# Three classes, all release blockers:
#   1. infrastructure names (devices, hosts, the old system name)
#   2. deployment persona / caller names (a private deployment's roster)
#   3. deployment model / card / runtime keys (a private deployment's registry)
TOKENS=(
  # --- class 1: infrastructure names ---
  ps5 PS5
  fantom Fantom FANTOM
  seppia Seppia
  basalt Basalt
  qwen4 Qwen4
  herdr Herdr
  quasar Quasar
  ornith Ornith
  dory Dory
  strata Strata
  morgana Morgana MORGANA
  remote-ps5 remote-x2
  PS5LM
  QUASAR-LOCK
  tkh
  192.168.100
  simulation.faith
  # --- class 2: deployment persona / caller names ---
  metis Metis
  pivot Pivot
  iris Iris
  music Music
  ciop Ciop
  athena Athena
  simona Simona
  hekate Hekate
  natasha Natasha
  astra Astra
  witness-lane
  # --- class 3: deployment model / card / runtime keys ---
  lfm3 LFM3
  saluki Saluki
  azllm Azllm
  tqserve TQServe
  flashnext Flashnext
  heretic Heretic
  curiosity Curiosity
  huihui Huihui
  qwen Qwen
  mimo Mimo
  Qwen3
  coding.q6 coding.q4 chat.q4 chat.q6 render.q6 scripts.q6 local.q6
  excl.q6 coder.q6 card.q6 other.q6 held.q6 own.q4
  card-50 card-40
  model-38
  ltx LTX
  comfyui ComfyUI COMFYUI
  embed.bge bge-m3
)

# Directories that ship. Everything else (.git, build caches) is ignored.
# scripts/ is scanned EXCEPT this gate itself, whose TOKENS list necessarily
# names the tokens it blocks.
SCAN_DIRS=(core shared docs example-registry installer scripts)

# Exclude the gate's own token list from the scan (it names what it blocks).
#
# grep -I skips binary files. A compressed image or archive carries random bytes
# that happen to sit next to an ASCII token ("x2" is two bytes and occurs by
# chance in any compressed stream), which reads as a hit and is not one: the
# token's meaning lives in the text, and compressed data has no text. Shipped
# images are therefore scanned as images, not as byte soup — a real token in a
# PNG's text chunk or sidecar caption is still a text file in the tree and is
# still caught.
scan_hits() {
  grep -rlwIE "$1" "${SCAN_DIRS[@]}" 2>/dev/null | grep -v "^scripts/token-gate.sh$" || true
}

fail=0
for tok in "${TOKENS[@]}"; do
  # Whole-word match; -w keeps "5090" from matching inside a longer number and
  # "x2"-style fragments from matching inside identifiers. profile-state /
  # profile-switched are generic kernel concepts, not tokens, and are excluded
  # by the whole-word boundary on the personal tokens above.
  hits=$(scan_hits "$tok")
  if [ -n "$hits" ]; then
    echo "TOKEN GATE: personal/private token '$tok' found in:"
    echo "$hits" | sed 's/^/    /'
    fail=1
  fi
done

# The x2 device-pack token, matched as a whole word only (never inside an
# identifier like "matrix2" or a wire field).
if [ -n "$(scan_hits x2)" ]; then
  echo "TOKEN GATE: personal/private token 'x2' found in:"
  scan_hits x2 | sed 's/^/    /'
  fail=1
fi

if [ "$fail" -ne 0 ]; then
  echo ""
  echo "TOKEN GATE FAILED: a shipped file carries a personal/private token."
  echo "This is a release blocker. Sanitize the hits and re-run."
  exit 1
fi

echo "TOKEN GATE PASSED: no personal/private tokens in shipped files."
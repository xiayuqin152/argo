#!/usr/bin/env bash
# One command for the perf bench. Builds this worktree's loomd, then runs
# run-perf.mjs inside sandbox.sh with the seeded live data under the machine-
# wide heavy admission.
#
#   web/dev/perf/run-perf.sh                       # both engines, 3 nets, 30 iters
#   web/dev/perf/run-perf.sh --quick               # 10 iters, no soak (smoke run)
#   web/dev/perf/run-perf.sh --soak-minutes 20     # interact + 20 min soak
#   web/dev/perf/run-perf.sh --engines webkit --nets 85 --iters 30
#   web/dev/perf/run-perf.sh --bin /tmp/my-loomd --out /tmp/perf-out
#
# Options after the first non-option are passed to run-perf.mjs:
#   --engines chromium,webkit  --nets 0,85,jitter  --iters N  --cold N
#   --soak-minutes N  --phase interact|soak|all  --only a,b  --label text
#
# It never touches the live install/state/config: sandbox.sh replaces those
# with a private copy; ~/.cache is redirected to the run's own directory. The
# live tree is only read for --seed-live.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
REAL_HOME="${HOME:-/root}"

ARGS=()
OUT=""
BIN=""
ENGINES="chromium,webkit"
ITERS=30
COLD=30
SOAK=20
while (($#)); do
  case "$1" in
    --quick)
      ITERS=10; COLD=10; SOAK=0; shift ;;
    --no-soak)
      SOAK=0; shift ;;
    --out) OUT="${2:-}"; shift 2 ;;
    --out=*) OUT="${1#--out=}"; shift ;;
    --bin) BIN="${2:-}"; shift 2 ;;
    --bin=*) BIN="${1#--bin=}"; shift ;;
    --engines) ENGINES="${2:-}"; ARGS+=("$1" "$2"); shift 2 ;;
    --engines=*) ENGINES="${1#--engines=}"; ARGS+=("$1"); shift ;;
    --iters) ITERS="$2"; ARGS+=("$1" "$2"); shift 2 ;;
    --cold) COLD="$2"; ARGS+=("$1" "$2"); shift 2 ;;
    --soak-minutes) SOAK="$2"; ARGS+=("$1" "$2"); shift 2 ;;
    *) ARGS+=("$1"); shift ;;
  esac
done
if [[ -z "$OUT" ]]; then OUT="/tmp/argo-feedback-20261101/perf-bench-$(date +%Y%m%d-%H%M%S)"; fi
mkdir -p "$OUT"

if [[ -z "$BIN" ]]; then
  export PATH="/usr/local/go/bin:$REAL_HOME/.local/bin:$PATH"
  export GOFLAGS="${GOFLAGS:--buildvcs=false}"
  BIN="$OUT/bin/argo"
  mkdir -p "$OUT/bin"
  /tmp/argo-feedback-20261101/heavy.sh bash -c "cd '$REPO' && nice -n 10 go build -o '$BIN' ./cmd/loomd"
fi
BIN="$(readlink -f "$BIN")"

# WebKit needs the private WPE/EGL tree and playwright-core from mac_perf.
export PLAYWRIGHT_BROWSERS_PATH="${PLAYWRIGHT_BROWSERS_PATH:-$REAL_HOME/.cache/ms-playwright}"
export LOOM_PLAYWRIGHT="${LOOM_PLAYWRIGHT:-/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs}"
if [[ ",$ENGINES," == *",webkit,"* ]]; then
  WK_ENV="${LOOM_WEBKIT_ENV:-/tmp/mac_perf-wk/wk-env.sh}"
  if [[ ! -f "$WK_ENV" ]]; then echo "WebKit 环境不可用：缺少 $WK_ENV" >&2; exit 2; fi
  # shellcheck disable=SC1090
  source "$WK_ENV"
fi
if [[ -z "${LOOM_CHROME:-}" ]]; then
  for c in \
    "$REAL_HOME/.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell" \
    "$REAL_HOME/.cache/ms-playwright/chromium-1248/chrome-linux64/chrome"; do
    [[ -x "$c" ]] && LOOM_CHROME="$c" && break
  done
fi
[[ -n "${LOOM_CHROME:-}" && -x "$LOOM_CHROME" ]] || { echo "LOOM_CHROME not found" >&2; exit 2; }
export LOOM_CHROME

SB="$OUT/sandbox"
if [[ -e "$SB" ]]; then chmod -R u+rwx "$SB" 2>/dev/null || true; rm -rf "$SB" 2>/dev/null || true; fi
mkdir -p "$SB/run"
chmod 700 "$SB/run"
NODE_ARGS=(--bin "$BIN" --out "$OUT" --engines "$ENGINES" --iters "$ITERS" --cold "$COLD")
# Only a real soak names it: heavy admission refuses soak runs to workers, and
# a 0-minute "soak" is not one.
((SOAK > 0)) && NODE_ARGS+=(--soak-minutes "$SOAK")
NODE_ARGS+=("${ARGS[@]}")

echo "perf bench: out=$OUT bin=$BIN engines=$ENGINES iters=$ITERS cold=$COLD soak=${SOAK}m"
bash /tmp/argo-feedback-20261101/live-guard.sh check /tmp/argo-feedback-20261101/live-guard-baseline.txt
set +e
/tmp/argo-feedback-20261101/heavy.sh bash /tmp/argo-feedback-20261101/sandbox.sh "$SB" --seed-live -- \
  env OUT="$OUT" XDG_RUNTIME_DIR="$SB/run" \
  PLAYWRIGHT_BROWSERS_PATH="$PLAYWRIGHT_BROWSERS_PATH" LOOM_PLAYWRIGHT="$LOOM_PLAYWRIGHT" LOOM_CHROME="$LOOM_CHROME" \
  node "$HERE/run-perf.mjs" "${NODE_ARGS[@]}"
rc=$?
set -e
bash /tmp/argo-feedback-20261101/live-guard.sh check /tmp/argo-feedback-20261101/live-guard-baseline.txt
chmod -R u+rwx "$SB" 2>/dev/null || true
rm -rf "$SB"
echo "perf bench: exit $rc, summary -> $OUT/summary.md"
exit "$rc"

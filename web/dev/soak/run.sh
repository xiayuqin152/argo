#!/usr/bin/env bash
# One-command soak-monkey run.
#
#   web/dev/soak/run.sh                 # 64 minutes: WebKit 32m + WebKit 16m + Chromium 16m
#   web/dev/soak/run.sh --quick         # ~6 minutes, for a smoke check
#   web/dev/soak/run.sh --plan "7:20:webkit,8:20:chromium"
#   OUT=/tmp/my-run web/dev/soak/run.sh
#
# The whole run happens inside web/dev/sandbox.sh: a private PID/network/mount
# namespace, private loom state, and the real ~/.claude as a read-only overlay
# so session search sees a realistic corpus. Heavy admission is inherited from
# sandbox.sh (the command path contains "soak"), and this script adds nice -n 10.
#
# live-guard is checked before and after. A change aborts the run before any
# test process starts.
set -euo pipefail

SELF=$(cd "$(dirname "$0")" && pwd -P)
ROOT=$(cd "$SELF/../../.." && pwd -P)
REAL_HOME=${HOME}

QUICK=0
PLAN=${PLAN:-}
BUILD=0
while (($#)); do
  case "$1" in
    --quick) QUICK=1 ;;
    --plan) PLAN=${2:?--plan 需要参数}; shift ;;
    --build) BUILD=1 ;;
    -h|--help) sed -n '1,20p' "$0"; exit 0 ;;
    *) echo "未知参数：$1" >&2; exit 2 ;;
  esac
  shift
done
if ((QUICK)); then PLAN=${PLAN:-"1:3:webkit,2:3:chromium"}; fi
PLAN=${PLAN:-"1101:20:webkit,1102:12:webkit,1103:32:chromium"}

STAMP=$(date +%Y%m%d-%H%M%S)
OUT=${OUT:-/tmp/argo-feedback-20261101/soak-monkey-$STAMP}
mkdir -p "$OUT"
BIN=${BIN:-$OUT/bin/argo}
mkdir -p "$(dirname "$BIN")"

if ((BUILD)) || [[ ! -x $BIN ]]; then
  echo "构建 loomd（本分支，含内嵌 web/）：$BIN"
  ( cd "$ROOT" && nice -n 10 env PATH="/usr/local/go/bin:$REAL_HOME/.local/bin:$PATH" GOFLAGS=-buildvcs=false \
      go build -o "$BIN" ./cmd/loomd )
fi

# WebKit needs the private Playwright/WPE tree; source it before the sandbox so
# the environment is inherited by the browser process.
WK_ENV=${LOOM_WEBKIT_ENV:-/tmp/mac_perf-wk/wk-env.sh}
if grep -q webkit <<<"$PLAN"; then
  if [[ ! -f $WK_ENV ]]; then
    echo "WebKit 环境不可用：缺少 $WK_ENV（设置 LOOM_WEBKIT_ENV）" >&2
    exit 2
  fi
  # shellcheck disable=SC1090
  source "$WK_ENV"
  export PLAYWRIGHT_BROWSERS_PATH="${PLAYWRIGHT_BROWSERS_PATH:-$REAL_HOME/.cache/ms-playwright}"
  export LOOM_PLAYWRIGHT="${LOOM_PLAYWRIGHT:-/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs}"
  if ! compgen -G "$PLAYWRIGHT_BROWSERS_PATH/webkit*" >/dev/null; then
    echo "WebKit 环境不可用：$PLAYWRIGHT_BROWSERS_PATH 下没有 Playwright WebKit" >&2
    exit 2
  fi
  if [[ ! -f $LOOM_PLAYWRIGHT ]]; then
    echo "WebKit 环境不可用：找不到 playwright-core（$LOOM_PLAYWRIGHT）" >&2
    exit 2
  fi
fi
export LOOM_CHROME="${LOOM_CHROME:-$REAL_HOME/.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell}"

LG=/tmp/argo-feedback-20261101/live-guard.sh
LGB=/tmp/argo-feedback-20261101/live-guard-baseline.txt
guard() {
  local phase=$1
  if [[ -x $LG && -f $LGB ]]; then
    echo "live-guard（$phase）"
    if ! "$LG" check "$LGB" | tee "$OUT/live-guard-$phase.txt"; then
      echo "live-guard 在$phase不一致；停止本次浸泡，请报告 LD" >&2
      exit 3
    fi
  else
    echo "live-guard 缺失（$LG 或基线），跳过" | tee "$OUT/live-guard-$phase.txt"
  fi
}
guard start

SANDBOX_DIR=$OUT/sandbox
mkdir -p "$SANDBOX_DIR"
set +e
nice -n 10 "$ROOT/web/dev/sandbox.sh" "$SANDBOX_DIR" -- \
  env SANDBOX_DIR="$SANDBOX_DIR" \
      LOOM_PLAYWRIGHT="${LOOM_PLAYWRIGHT:-}" \
      PLAYWRIGHT_BROWSERS_PATH="${PLAYWRIGHT_BROWSERS_PATH:-}" \
      LOOM_CHROME="${LOOM_CHROME:-}" \
      node "$SELF/monkey.mjs" --bin "$BIN" --out "$OUT" --plan "$PLAN"
RUN_CODE=$?
set -e

guard end
chmod -R u+rwx "$SANDBOX_DIR" 2>/dev/null || true
rm -rf "$SANDBOX_DIR"

echo "退出码 $RUN_CODE"
echo "结果：$OUT/summary.json"
echo "报告数据：$OUT/report-data.md"
exit "$RUN_CODE"

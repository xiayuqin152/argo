#!/usr/bin/env bash
# Run the local web/dev end-to-end suites (no GitHub Actions, no network).
#
# Every script gets its own throwaway HOME/XDG tree, its own copy of loomd and
# allocates free loopback ports itself (mock listens on :0, loomd tests use
# freePort()). Chromium comes from LOOM_CHROME (defaults to the local
# Playwright headless shell).
#
#   web/dev/run-e2e.sh                 run the mock/local-fixture suite (default)
#   web/dev/run-e2e.sh --real          run the real-loomd suite
#   web/dev/run-e2e.sh --all           run both suites
#   web/dev/run-e2e.sh e2e-fork.mjs    run selected scripts only
#   web/dev/run-e2e.sh -j 8 --all      run up to 8 scripts at once
#   web/dev/run-e2e.sh --loomd <path> --all   reuse a prebuilt loomd
#   web/dev/run-e2e.sh --engine webkit --all  run every scenario on WebKit
#   web/dev/run-e2e.sh --engine chromium --all run every scenario on Chromium
#   web/dev/run-e2e.sh --webkit        also run the core interactions on Playwright WebKit
#   E2E_TIMEOUT=900 web/dev/run-e2e.sh increase the per-script timeout (s)
#
# E2E_WEBKIT_BRIDGE can pin the test adapter for read-only revision comparisons.
# --webkit adds e2e-webkit.mjs, which drives the same scenario on WebKit and on
# Chromium and prints a per-item comparison. It needs the private Playwright/WPE
# tree from mac_perf: source LOOM_WEBKIT_ENV (default /tmp/mac_perf-wk/wk-env.sh)
# for the software EGL/LIBGL paths, and LOOM_PLAYWRIGHT for playwright-core.
# If the WebKit environment is missing the run fails with 「WebKit 环境不可用」;
# it is never silently skipped.
#
# -j defaults to nproc/4 (at least 1). The summary keeps the suite order even
# when scripts finish out of order. Each script gets a private copy named
# `loomd` so `loomd stop` can verify its own supervisor.
#
# Every script gets a unique ARGO_E2E_RUN=$run_home marker; scripts copy it
# into the environments of loomd/ptyd/terminals/Chromium, so after the script
# exits the harness can find anything it left behind by /proc/*/environ. A
# leftover fails that script's row (PID:comm) and is killed. A timeout sends
# TERM first so the script's own tracker can reap, then KILL, and the harness
# runs the same scan. INT/TERM/HUP on the harness cleans every in-flight
# run_home before it exits. Production daemons keep their normal Setsid.
#
# loomd is built from this worktree once per run unless --loomd (or E2E_LOOMD)
# names an existing binary.
#
# Exit status is non-zero if a script fails or needs an unsupported native
# capability. UNSUPPORTED is reported separately and never counts as PASS.
set -u

# Bash reads a script lazily. Keep an in-flight run independent of edits to
# the runner while failures are being fixed in this worktree.
if [[ -z "${ARGO_E2E_HARNESS_COPY:-}" ]]; then
  harness_root="$(mktemp -d "${TMPDIR:-/tmp}/argo-e2e-harness-XXXXXX")"
  harness_copy="$harness_root/runner.sh"
  cp "${BASH_SOURCE[0]}" "$harness_copy"
  export ARGO_E2E_HARNESS_COPY=1 ARGO_E2E_SUITE_ROOT="$harness_root"
  # Include this in the exec environment: forked Bash jobs then expose the
  # same exact marker even before their first exec (after the suite dies).
  export ARGO_E2E_SUITE_RUN="$harness_root" ARGO_E2E_REGISTRY="$harness_root"
  export ARGO_E2E_SOURCE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
  exec bash "$harness_copy" "$@"
fi

HERE="${ARGO_E2E_SOURCE_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"
REPO="$(cd "$HERE/../.." && pwd)"
REAL_HOME="${HOME:-/root}"
NODE="$(command -v node)"
# Own the suite before argument validation, builds or load admission. This
# uses the same watcher as standalone scenarios; it polls the captured Bash
# identity because shell descriptors can otherwise be inherited by children.
ARGO_E2E_SUITE_OWNER="$("$NODE" "$HERE/test-resources.mjs" --init-suite "$ARGO_E2E_SUITE_ROOT" "$$")" || exit 1
export ARGO_E2E_SUITE_RUN="$ARGO_E2E_SUITE_ROOT" ARGO_E2E_REGISTRY="$ARGO_E2E_SUITE_ROOT"
ARGO_E2E_RESOURCE_WATCHER="$ARGO_E2E_SUITE_ROOT" setsid "$NODE" "$HERE/test-resources.mjs" --watch "$ARGO_E2E_SUITE_ROOT" &
SUITE_WATCHER=$!
cleanup_suite() {
  local code=$?
  trap - EXIT
  : >"$ARGO_E2E_SUITE_ROOT/complete" || code=1
  wait "$SUITE_WATCHER" || code=1
  rm -rf "$ARGO_E2E_SUITE_ROOT" || code=1
  exit "$code"
}
trap cleanup_suite EXIT
"$NODE" "$HERE/test-resources.mjs" --ready "$ARGO_E2E_SUITE_ROOT" "$SUITE_WATCHER" || exit 1
TIMEOUT="${E2E_TIMEOUT:-900}"
# E2E_LOGDIR is a caller-owned parent; each suite retains unique artifacts.
if [[ -n "${E2E_LOGDIR:-}" ]]; then
  mkdir -p "$E2E_LOGDIR" || exit 1
  LOGDIR="$(mktemp -d "$E2E_LOGDIR/suite-XXXXXX")" || exit 1
else
  LOGDIR="$(mktemp -d "${TMPDIR:-/tmp}/loom-e2e-XXXXXX")" || exit 1
fi
MODE=mock
LOOMD="${E2E_LOOMD:-}"
WEBKIT=0
ENGINE=""
NPROC="$(nproc 2>/dev/null || echo 4)"
JOBS=$((NPROC / 4))
((JOBS < 1)) && JOBS=1
SELECTED=()
while (($#)); do
  case "$1" in
    --real) MODE=real ;;
    --all) MODE=all ;;
    --mock) MODE=mock ;;
    --webkit) WEBKIT=1 ;;
    --engine) ENGINE="${2:-}"; shift ;;
    --engine=*) ENGINE="${1#--engine=}" ;;
    --loomd) LOOMD="${2:-}"; shift ;;
    --loomd=*) LOOMD="${1#--loomd=}" ;;
    -j|--jobs)
      # A bare -j keeps the default; -j <N> sets the worker count.
      if [[ "${2:-}" =~ ^[1-9][0-9]*$ ]]; then JOBS="$2"; shift; fi
      ;;
    -j*) JOBS="${1#-j}" ;;
    --jobs=*) JOBS="${1#--jobs=}" ;;
    -h|--help) sed -n '2,32p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    -*) echo "unknown option: $1" >&2; exit 2 ;;
    *) SELECTED+=("$1") ;;
  esac
  shift
done
if ! [[ "$JOBS" =~ ^[1-9][0-9]*$ ]]; then
  echo "-j 需要正整数，收到：$JOBS" >&2
  exit 2
fi
if [[ -n "$ENGINE" && "$ENGINE" != chromium && "$ENGINE" != webkit ]]; then
  echo "--engine requires chromium or webkit" >&2; exit 2
fi
[[ "$ENGINE" == webkit ]] && WEBKIT=1
mkdir -p "$LOGDIR"
ROWDIR="$ARGO_E2E_SUITE_ROOT/rows"
mkdir -m 700 "$ROWDIR"

# A suite-wide chunk of ports below the kernel's ephemeral range. Each script
# gets an 8-port block from it (ARGO_E2E_PORT_BASE/COUNT), so two scripts in
# this suite cannot be handed the same :0 port between the probe and the
# daemon's bind. Each suite removes only the chunk it allocated.
PORT_CHUNK_DIR="${TMPDIR:-/tmp}/loom-e2e-portchunks"
mkdir -p "$PORT_CHUNK_DIR"
SUITE_PORT_BASE=0
for _ in $(seq 1 24); do
  candidate=$((2000 + (RANDOM % 19) * 400))
  "$NODE" "$HERE/test-resources.mjs" --suite-port "$ARGO_E2E_SUITE_ROOT" "$PORT_CHUNK_DIR/$candidate"
  claim_code=$?
  if ((claim_code == 0)); then SUITE_PORT_BASE=$candidate; break; fi
  ((claim_code == 3)) || exit "$claim_code"
done
# Scripts, standalone runs and this runner share one identity/exit checker.
on_signal() {
  trap - INT TERM HUP
  # The suite watcher owns every scenario by this suite's exact marker. The
  # EXIT trap awaits it; a shared log directory never determines ownership.
  exit "$1"
}
trap 'on_signal 130' INT
trap 'on_signal 143' TERM
trap 'on_signal 129' HUP

# Resolve Chromium before HOME is replaced for the child scripts.
if [[ -z "${LOOM_CHROME:-}" ]]; then
  for c in \
    "$REAL_HOME/.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell" \
    "$REAL_HOME/.cache/ms-playwright/chromium-1248/chrome-linux64/chrome"; do
    [[ -x "$c" ]] && LOOM_CHROME="$c" && break
  done
fi
if [[ -z "${LOOM_CHROME:-}" || ! -x "$LOOM_CHROME" ]]; then
  echo "LOOM_CHROME is not a Chromium executable; set LOOM_CHROME=/path/to/chrome" >&2
  echo "（Playwright 默认路径：$REAL_HOME/.cache/ms-playwright/...）" >&2
  exit 2
fi
export LOOM_CHROME
# The standalone browser prototype stays on Chromium when the UI uses WebKit.
export LOOM_PROTOTYPE_CHROME="${LOOM_PROTOTYPE_CHROME:-$LOOM_CHROME}"

# WebKit must be resolved before HOME is replaced: the Playwright cache lives
# in the real home, and the WPE port needs mac_perf's private EGL/lib tree.
if ((WEBKIT)); then
  WK_ENV="${LOOM_WEBKIT_ENV:-/tmp/mac_perf-wk/wk-env.sh}"
  if [[ ! -f "$WK_ENV" ]]; then
    echo "WebKit 环境不可用：缺少 $WK_ENV（设置 LOOM_WEBKIT_ENV）" >&2
    exit 2
  fi
  # shellcheck disable=SC1090
  if ! source "$WK_ENV"; then
    echo "WebKit 环境不可用：source $WK_ENV 失败" >&2
    exit 2
  fi
  export PLAYWRIGHT_BROWSERS_PATH="${PLAYWRIGHT_BROWSERS_PATH:-$REAL_HOME/.cache/ms-playwright}"
  export LOOM_PLAYWRIGHT="${LOOM_PLAYWRIGHT:-/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs}"
  if ! compgen -G "$PLAYWRIGHT_BROWSERS_PATH/webkit*" >/dev/null; then
    echo "WebKit 环境不可用：$PLAYWRIGHT_BROWSERS_PATH 下没有 Playwright WebKit" >&2
    exit 2
  fi
  if [[ ! -f "$LOOM_PLAYWRIGHT" ]]; then
    echo "WebKit 环境不可用：找不到 playwright-core（$LOOM_PLAYWRIGHT）" >&2
    exit 2
  fi
fi

# Resolve the optional test dependency before replacing HOME. Fixtures use
# provideRipgrep's existing handoff, so they never download rg or recover a
# stripped user PATH from inside their private environment.
if [[ -z "${LOOM_TEST_RG+x}" ]]; then
  LOOM_TEST_RG="$("$NODE" --input-type=module -e 'const { hostRipgrep } = await import(process.argv[1]); console.log(hostRipgrep());' "$HERE/safe-path.mjs")" || exit 1
fi
export LOOM_TEST_RG
if [[ -z "${LOOM_TEST_HERDR_CORE+x}" ]]; then
  LOOM_TEST_HERDR_CORE="$("$NODE" --input-type=module -e 'const { hostHerdrCore } = await import(process.argv[1]); console.log(hostHerdrCore());' "$HERE/safe-path.mjs")" || exit 1
fi
while IFS='=' read -r _k _; do
  case "$_k" in
    HC_*|HERDR_*) unset "$_k" ;;
  esac
done < <(env)
export HC_LAUNCHD_DIRECT=1
SUITE_HC_SEED=""
if [[ -n "$LOOM_TEST_HERDR_CORE" ]]; then
  SUITE_HC_SEED="$("$NODE" --input-type=module -e 'const { stageHerdrCoreSeed } = await import(process.argv[1]); console.log(stageHerdrCoreSeed(process.argv[2], process.argv[3]));' "$HERE/safe-path.mjs" "$ARGO_E2E_SUITE_ROOT/seed" "$LOOM_TEST_HERDR_CORE")" || exit 1
  LOOM_TEST_HERDR_CORE="$SUITE_HC_SEED"
fi
export LOOM_TEST_HERDR_CORE
# Go module/build caches live in the real home; the private HOME only isolates
# user data. Children (loomd/mock/ptyd) inherit the private dirs.
export GOMODCACHE="${GOMODCACHE:-$REAL_HOME/go/pkg/mod}"
export GOCACHE="${GOCACHE:-$REAL_HOME/.cache/go-build}"
export PATH="/usr/local/go/bin:$PATH"
export GOFLAGS="${GOFLAGS:--buildvcs=false}"
# e2e-version-skew compiles A2's and this checkout's LoomKit with a native
# swiftc; resolve it before HOME becomes private.
if [[ -z "${LOOM_SWIFTC:-}" ]]; then
  LOOM_SWIFTC="$(command -v swiftc || echo "$REAL_HOME/.local/share/argo-build/swift-6.0.3-RELEASE-debian12/usr/bin/swiftc")"
fi
export LOOM_SWIFTC

# Mock-backend / local-fixture scripts owned by this suite.
MOCK_SCRIPTS=(
  e2e-xterm-selection.mjs
  e2e-xterm-atlas.mjs
  e2e-engine-driver.mjs
  e2e-engine-capabilities.mjs
  e2e-mock-csp.mjs
  e2e-composer-layout.mjs
  e2e-chat-keyboard.mjs
  e2e-usage-popover.mjs
  e2e.mjs
  e2e-fork.mjs
  e2e-misc.mjs
  e2e-editor-capability.mjs
  e2e-editor-panel.mjs
  e2e-orca-sidebar.mjs
  e2e-agent-title.mjs
  e2e-click-loss.mjs
  e2e-focus-rerender.mjs
  e2e-a11y-more.mjs
  e2e-mac-perf.mjs
  e2e-browser-zoom.mjs
  e2e-browser-focus.mjs
  e2e-browser-dark.mjs
  e2e-shell-caps.mjs
  e2e-mac-reconnect.mjs
  e2e-browser-idle.mjs
  e2e-browser-overlay-scroll.mjs
  e2e-freezewatch.mjs
  e2e-settings-nav.mjs
  e2e-session-start.mjs
  e2e-shell-boot-event.mjs
  e2e-palette-ia.mjs
  e2e-recent-terminals.mjs
  e2e-custom-shortcuts.mjs
  e2e-notify-settings.mjs
  e2e-page-state.mjs
  e2e-hover-stability.mjs
  e2e-term-retention.mjs
  e2e-web-perf.mjs
  e2e-request-limits.mjs
  e2e-pointer-quiet.mjs
  e2e-agent-click-loading.mjs
  e2e-browser-cookies.mjs
  e2e-workspace-focus.mjs
  e2e-review.mjs
  e2e-review-open.mjs
  e2e-agent-rail.mjs
  e2e-boot-parallel.mjs
  e2e-add-menu.mjs
  e2e-terminal-links.mjs
  e2e-browser-server.mjs
  e2e-maccap-ux.mjs
  e2e-device-tools.mjs
  e2e-input.mjs
  e2e-images.mjs
  e2e-drop.mjs
  e2e-mac-clip.mjs
  e2e-vscode-ux.mjs
  e2e-error-detail.mjs
  e2e-a11y-keys.mjs
  e2e-away-return.mjs
  e2e-restore-bar.mjs
  e2e-toasts.mjs
  e2e-sidebar-tabs.mjs
  e2e-morph.mjs
  e2e-data-viewer.mjs
  e2e-hostmon.mjs
  e2e-hidden-polling.mjs
  e2e-modal-draft.mjs
  e2e-next-attention.mjs
  e2e-activity-timeline.mjs
  e2e-overview-nav.mjs
  e2e-open-in-app.mjs
  e2e-quota-resume.mjs
  e2e-pane-nav.mjs
  e2e-appearance.mjs
)

# Scripts that drive a real loomd + ptyd + Chromium with private state.
REAL_SCRIPTS=(
  e2e-agent-chat.mjs
  e2e-chat-source.mjs
  e2e-chat-message-quote.mjs
  e2e-chat-record-window.mjs
  e2e-chat-scroll-follow.mjs
  e2e-simulator.mjs
  e2e-dependencies.mjs
  e2e-term-qol.mjs
  e2e-term-scope.mjs
  e2e-webui-audit.mjs
  e2e-broadcast-input.mjs
  e2e-terminal-search.mjs
  e2e-session-search.mjs
  e2e-session-view.mjs
  e2e-external-sessions.mjs
  e2e-tmux-delivery.mjs
  e2e-session-vault.mjs
  e2e-session-favorites.mjs
  e2e-agent-history.mjs
  e2e-agent-approvals.mjs
  e2e-agent-wakes.mjs
  e2e-terminal-continue.mjs
  e2e-terminal-compact.mjs
  e2e-conditional-wakes.mjs
  e2e-skills-center.mjs
  e2e-readonly-consult.mjs
  e2e-review-debate.mjs
  e2e-agent-race.mjs
  e2e-team-board.mjs
  e2e-agent-plan.mjs
  e2e-file-conflicts.mjs
  e2e-agent-rail-real.mjs
  e2e-agent-answer.mjs
  e2e-manual-targets.mjs
  e2e-manual-loop.mjs
  e2e-agent-kit.mjs
  e2e-checkpoints.mjs
  e2e-checkpoint-compare.mjs
  e2e-image-diff.mjs
  # Delivery history, storage failure and manual retry on Chromium/WebKit.
  e2e-notify-webhook.mjs
  e2e-notify-sound.mjs
  e2e-appearance-real.mjs
  e2e-appearance-features.mjs
  e2e-budget-guard.mjs
  e2e-project-workspaces.mjs
  e2e-repo-import.mjs
  e2e-sidebar-select.mjs
  e2e-bgtasks.mjs
  e2e-bughunt-web.mjs
  e2e-user-day.mjs
  e2e-worktree-manager.mjs
  e2e-worktree-precheck.mjs
  e2e-worktree-precheck-race.mjs
  e2e-external-worktrees.mjs
  e2e-sparse-checkout.mjs
  e2e-cleanup-protection.mjs
  e2e-ws-add.mjs
  e2e-ws-manage.mjs
  e2e-code-context.mjs
  e2e-file-links.mjs
  e2e-files.mjs
  e2e-file-search-404.mjs
  e2e-quick-open-docs.mjs
  e2e-rich-markdown.mjs
  e2e-misc-real.mjs
  e2e-git-cache.mjs
  e2e-boot-snapshot.mjs
  e2e-boot-preconnect.mjs
  e2e-quick-commands.mjs
  e2e-agent-recipes.mjs
  e2e-task-flow.mjs
  e2e-term-connect.mjs
  e2e-switch-latency.mjs
  e2e-window-events.mjs
  e2e-agent-events.mjs
  e2e-switch-cached.mjs
  e2e-assets.mjs
  e2e-term-fit.mjs
  e2e-terminal-theme-fit.mjs
  e2e-term-nav.mjs
  e2e-floating-terminal.mjs
  e2e-term-tm.mjs
  e2e-term-more.mjs
  e2e-tab-search.mjs
  e2e-browser-agent-tabs.mjs
  e2e-browser-agent-efficiency.mjs
  e2e-browser-agent-engines.mjs
  e2e-browser-agent-claim.mjs
  e2e-browser-sessions.mjs
  e2e-unsplit-panes.mjs
  e2e-pane-zoom.mjs
  e2e-board-lane-add.mjs
  e2e-multihost.mjs
  e2e-multihost-sidebar.mjs
  e2e-cli-env.mjs
  e2e-keep-awake.mjs
  e2e-editor-remote.mjs
  e2e-editor-stub.mjs
  e2e-end-reason.mjs
  e2e-agent-exit-shell.mjs
  e2e-agent-exit-shell-legacy.mjs
  e2e-agent-exit-shell-matrix.mjs
  e2e-agent-input-handoff.mjs
  e2e-agent-insight.mjs
  e2e-agent-discovery.mjs
  e2e-takeover.mjs
  e2e-auto-continue.mjs
  e2e-browser-agent.mjs
  e2e-browser-toolbar.mjs
  e2e-browser-hard-reload.mjs
  e2e-browser-hard-reload-cache.mjs
  e2e-evidence-pack.mjs
  e2e-daily-digest.mjs
  e2e-diag-bundle.mjs
  e2e-mac-channel.mjs
  e2e-port-forward.mjs
  e2e-ports.mjs
  e2e-profile-switch.mjs
  e2e-layout-sync.mjs
  e2e-scheduled-tasks.mjs
  e2e-scheduled-precheck.mjs
  e2e-session-persistence.mjs
  e2e-terminal-audit.mjs
  e2e-terminal-geometry.mjs
  # Repository expansion and price-table editing also run with --engine webkit.
  e2e-usage-stats.mjs
  e2e-tps-usage.mjs
  e2e-worktree-setup.mjs
  e2e-overview-filters.mjs
  e2e-overview-hosts.mjs
  e2e-statusbar-agents.mjs
  e2e-file-changes.mjs
  e2e-code-reader.mjs
  e2e-workspace-notes.mjs
  e2e-workspace-status.mjs
  e2e-workspace-lineage.mjs
  e2e-review-vscode.mjs
  e2e-terminal-rendering.mjs
  e2e-terminal-resume-order.mjs
  e2e-ld-orchestration.mjs
  e2e-model-tiers.mjs
  e2e-editor-tabs.mjs
  e2e-editor-restore.mjs
  e2e-hostmon-real.mjs
  e2e-resource-kill.mjs
  e2e-resource-lifecycle.mjs
  e2e-regress.mjs
  e2e-version-skew.mjs
  soak-web.mjs
)

if ((${#SELECTED[@]})); then
  SCRIPTS=("${SELECTED[@]}")
else
  case "$MODE" in
    mock) SCRIPTS=("${MOCK_SCRIPTS[@]}") ;;
    real) SCRIPTS=("${REAL_SCRIPTS[@]}") ;;
    all)
      SCRIPTS=("${MOCK_SCRIPTS[@]}" "${REAL_SCRIPTS[@]}" "$HERE"/e2e-*.mjs "$HERE/e2e.mjs")
      declare -A suite_seen=()
      unique_scripts=()
      for script in "${SCRIPTS[@]}"; do
        name="${script##*/}"
        if [[ -z "${suite_seen[$name]:-}" ]]; then
          suite_seen[$name]=1
          unique_scripts+=("$script")
        fi
      done
      SCRIPTS=("${unique_scripts[@]}")
      ;;
  esac
fi
if [[ -z "$ENGINE" ]] && ((WEBKIT)) && [[ " ${SCRIPTS[*]} " != *" e2e-webkit.mjs "* ]]; then
  SCRIPTS+=("e2e-webkit.mjs")
fi
# The browser pane's shortcuts and in-page find (⌘F/⌘L/⌘R/⌘[/⌘]); it drives the
# Mac shell's engine (Playwright WebKit), so it belongs to the --webkit pass.
if [[ -z "$ENGINE" ]] && ((WEBKIT)) && [[ " ${SCRIPTS[*]} " != *" e2e-browser-keys.mjs "* ]]; then
  SCRIPTS+=("e2e-browser-keys.mjs")
fi
# Native fit decisions and real nested-table wheels use the Mac shell's engine.
if [[ -z "$ENGINE" ]] && ((WEBKIT)) && [[ " ${SCRIPTS[*]} " != *" e2e-browser-hscroll.mjs "* ]]; then
  SCRIPTS+=("e2e-browser-hscroll.mjs")
fi
# OR-004/010/023/024/027 status words, type scale and status bar layout on
# WebKit and Chromium.
if [[ -z "$ENGINE" ]] && ((WEBKIT)) && [[ " ${SCRIPTS[*]} " != *" e2e-or-vis.mjs "* ]]; then
  SCRIPTS+=("e2e-or-vis.mjs")
fi
# The address bar's completion (open tabs + Mac-local visits) also drives WebKit.
if [[ -z "$ENGINE" ]] && ((WEBKIT)) && [[ " ${SCRIPTS[*]} " != *" e2e-browser-address.mjs "* ]]; then
  SCRIPTS+=("e2e-browser-address.mjs")
fi

# Typing into a new terminal at once (PS-1 order, PS-2 editor focus) on real
# loomd behind a delay proxy, in Chromium and WebKit.
if [[ -z "$ENGINE" ]] && ((WEBKIT)) && [[ " ${SCRIPTS[*]} " != *" e2e-early-input.mjs "* ]]; then
  SCRIPTS+=("e2e-early-input.mjs")
fi

# Build loomd once for the whole run. Scripts that do not use it simply never
# read the flag.
if [[ -n "$LOOMD" && ! -x "$LOOMD" ]]; then
  echo "given loomd is not executable: $LOOMD" >&2
  exit 2
fi
if [[ -z "$LOOMD" ]]; then
  LOOMD="$LOGDIR/argo"
  echo "building loomd -> $LOOMD" >&2
  (cd "$REPO" && go build -o "$LOOMD" ./cmd/loomd) || { echo "go build ./cmd/loomd failed" >&2; exit 2; }
fi
LOOMD="$(cd "$(dirname "$LOOMD")" && pwd)/$(basename "$LOOMD")"

# run_script runs one script in its own private tree and writes its summary row
# to $ROWDIR/<index>.row. It never shares a loomd binary with another script.
run_script() {
  local index="$1" script="$2" name="$3" row
  if [[ ! -f "$script" ]]; then
    printf '%s|SKIP|0.0|file not found\n' "$name" >"$ROWDIR/$index.row"
    return
  fi
  if [[ "$name" == e2e-args.mjs || "$name" == e2e-browser.mjs ]]; then
    printf '%s|SKIP|0.0|shared fixture module, exercised by executable scenarios\n' "$name" >"$ROWDIR/$index.row"
    return
  fi
  # Scripts whose header names a resource they need are skipped explicitly
  # rather than failing on a missing external artifact.
  if [[ "$name" == e2e-agent-exit-shell-legacy.mjs || "$name" == e2e-agent-exit-shell-matrix.mjs ]]; then
    if [[ ! -f "${ARGO_E2E_OLD_PTYD:-}" || ! -x "${ARGO_E2E_OLD_PTYD:-}" ]]; then
      printf '%s|SKIP|0.0|需要 ARGO_E2E_OLD_PTYD 指向 release-agent 之前的可执行旧 Argo binary\n' "$name" >"$ROWDIR/$index.row"
      return
    fi
  fi
  if grep -q 'openvscode-server-v1\.109\.5-linux-x64\.tar\.gz' "$script" 2>/dev/null; then
    local tar="${LOOM_VSCODE_TARBALL:-/tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz}"
    if [[ ! -f "$tar" ]]; then
      printf '%s|SKIP|0.0|需要 openvscode-server tarball（%s）\n' "$name" "$tar" >"$ROWDIR/$index.row"
      return
    fi
  fi
  # A real workbench also needs the pinned language pack, which is a private
  # fixture (not downloaded by the suite).
  if grep -q 'LOOM_VSCODE_LANGPACK' "$script" 2>/dev/null; then
    if [[ -z "${LOOM_VSCODE_LANGPACK:-}" || ! -f "${LOOM_VSCODE_LANGPACK}/package.json" ]]; then
      printf '%s|SKIP|0.0|需要 LOOM_VSCODE_LANGPACK（已解包的简体中文语言包）\n' "$name" >"$ROWDIR/$index.row"
      return
    fi
  fi
  if [[ "$name" == "e2e-version-skew.mjs" && ! -x "$LOOM_SWIFTC" ]]; then
    printf '%s|SKIP|0.0|需要 swiftc（LOOM_SWIFTC=%s 不可执行）\n' "$name" "$LOOM_SWIFTC" >"$ROWDIR/$index.row"
    return
  fi
  if [[ "$name" == "e2e-session-search.mjs" || "$name" == "e2e-session-view.mjs" ]] && ! command -v rg >/dev/null; then
    printf '%s|SKIP|0.0|需要 rg（PATH 中未找到）\n' "$name" >"$ROWDIR/$index.row"
    return
  fi
  # An unexecutable native requirement is its own outcome, never a green
  # assertion or a generic error-message match. Other scripts still run.
  if [[ -n "$ENGINE" ]]; then
    local unsupported
    if ! unsupported="$("$NODE" "$HERE/engine-capabilities.mjs" "$ENGINE" "$name")"; then
      printf '%s|FAIL|0.0|capability requirement lookup failed\n' "$name" >"$ROWDIR/$index.row"
      return
    fi
    if [[ -n "$unsupported" ]]; then
      printf '%s|UNSUPPORTED|0.0|%s\n' "$name" "$unsupported" >"$ROWDIR/$index.row"
      return
    fi
  fi
  local run_home script_loomd script_hc_dir="" script_hc_sock="" log start end dur code reason
  local -a extra=()
  if [[ -n "$ENGINE" ]]; then
    extra=(--engine "$ENGINE" --engines "$ENGINE")
  else
  if [[ "$name" == "e2e-webkit.mjs" ]]; then extra=(--both); fi
  if [[ "$name" == "e2e-browser-sessions.mjs" || "$name" == "e2e-browser-agent-claim.mjs" || "$name" == "e2e-unsplit-panes.mjs" || "$name" == "e2e-pane-zoom.mjs" || "$name" == "e2e-board-lane-add.mjs" ]] && ((WEBKIT)); then extra=(--both); fi
  # Per-kind notification settings prove the same real-daemon page on both engines.
  if [[ "$name" == "e2e-notify-sound.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # 界面外观 / 终端配色: Chromium by default, both engines (the Mac shell runs WebKit) with --webkit.
  # e2e-appearance-features.mjs runs the other features' own scripts (budget, consult, skills, worktrees,
  # shortcuts, recipes, image diff, checkpoint compare, workspace details, keep-awake) in the light look.
  if [[ "$name" == "e2e-appearance.mjs" || "$name" == "e2e-appearance-real.mjs" || "$name" == "e2e-appearance-features.mjs" || "$name" == "e2e-terminal-theme-fit.mjs" ]]; then
    if ((WEBKIT)); then extra=(--engine both); else extra=(--engine chromium); fi
  fi
  # feat/custom-shortcuts: the override layer and capture run on both engines.
  if [[ "$name" == "e2e-custom-shortcuts.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # The budget guard's panel, chip and notice run on both engines in a --webkit run.
  if [[ "$name" == "e2e-budget-guard.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # The usage popover's live section (U162) drives the same page on WebKit when
  # the WebKit environment is set up.
  if [[ "$name" == "e2e-tps-usage.mjs" ]] && ((WEBKIT)); then extra=(--engine webkit); fi
  # Shell-owned cookie/sleep/keep-awake settings run on the requested engine.
  if [[ "$name" == "e2e-browser-cookies.mjs" ]] && ((WEBKIT)); then extra=(--engine webkit); fi
  # Mac capability UX is checked with the requested engine.
  if [[ "$name" == "e2e-maccap-ux.mjs" ]]; then
    if ((WEBKIT)); then extra=(--engine webkit); else extra=(--engine chromium); fi
  fi
  if [[ "$name" == "e2e-device-tools.mjs" ]] && ((WEBKIT)); then extra=(--both); fi
  # The cross-host overview drives the same mocked two-host wall on both
  # engines when a WebKit environment is requested.
  if [[ "$name" == "e2e-overview-hosts.mjs" ]]; then
    if ((WEBKIT)); then extra=(--engine both); else extra=(--engine chromium); fi
  fi
  # The workspace-bound iOS Simulator pane runs in the Mac shell's WebKit:
  # a --webkit pass drives the same private paired-Mac fixture on both engines.
  if [[ "$name" == "e2e-simulator.mjs" ]]; then
    if ((WEBKIT)); then extra=(--engine both); else extra=(--engine chromium); fi
  fi
  # The morph primitive runs on both engines when the WebKit environment is set
  # up (--webkit), on Chromium otherwise.
  if [[ "$name" == "e2e-morph.mjs" ]]; then
    if ((WEBKIT)); then extra=(--engine both); else extra=(--engine chromium); fi
  fi
  # The hashed-asset scan runs on WebKit too when the WebKit environment is set up.
  if [[ "$name" == "e2e-assets.mjs" ]] && ((WEBKIT)); then extra=(--both); fi
  # The geometry suite runs Chromium by default; a --webkit run also drives the
  # same scenario on Playwright WebKit (the Mac shell's engine).
  if [[ "$name" == "e2e-term-fit.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  if [[ "$name" == "e2e-terminal-resume-order.mjs" ]] && ((WEBKIT)); then extra=(--engine webkit); fi
  if [[ "$name" == "e2e-xterm-selection.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  if [[ "$name" == "e2e-xterm-atlas.mjs" ]]; then
    if ((WEBKIT)); then extra=(--engine webkit); else extra=(--engine chromium); fi
  fi
  if [[ "$name" == "e2e-browser-overlay-scroll.mjs" ]]; then
    if ((WEBKIT)); then extra=(--engine both); else extra=(--engine chromium); fi
  fi
  if [[ "$name" == "e2e-chat-scroll-follow.mjs" ]] && ((WEBKIT)); then extra=(--engine webkit); fi
  if [[ "$name" == "e2e-chat-message-quote.mjs" ]] && ((WEBKIT)); then extra=(--engine webkit); fi
  if [[ "$name" == "e2e-chat-keyboard.mjs" ]] && ((WEBKIT)); then extra=(--engine webkit); fi
  # Recent terminals default to both engines; ordinary mock runs need only Chromium.
  if [[ "$name" == "e2e-recent-terminals.mjs" ]] && ! ((WEBKIT)); then extra=(--engine chromium); fi
  if [[ "$name" == "e2e-session-favorites.mjs" ]]; then
    if ((WEBKIT)); then extra=(--engine both); else extra=(--engine chromium); fi
  fi
  # ⌘T from the focused terminal and 回到上一个终端 (UX-C04/C03): both engines in a --webkit run.
  if [[ "$name" == "e2e-term-nav.mjs" || "$name" == "e2e-floating-terminal.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # Agent recipes render context variables before launch: both engines.
  if [[ "$name" == "e2e-agent-recipes.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # feat/activity-timeline: the same filtered timeline and click-throughs on both engines.
  if [[ "$name" == "e2e-activity-timeline.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # The Agent-rail jump suite must prove both engines; it drives WebKit with
  # Playwright and Chromium the same way.
  if [[ "$name" == "e2e-agent-rail-real.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # The answer copy writes the clipboard inside the click; WebKit must prove it.
  if [[ "$name" == "e2e-agent-answer.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  if [[ "$name" == "e2e-skills-center.mjs" || "$name" == "e2e-readonly-consult.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  if [[ "$name" == "e2e-checkpoint-compare.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # The write-feedback and stale-ref logic runs in the Mac shell's engine: a
  # --webkit run proves it on WebKit and Chromium, otherwise Chromium only.
  if [[ "$name" == "e2e-browser-agent-engines.mjs" ]]; then
    if ((WEBKIT)); then extra=(--engine both); else extra=(--engine chromium); fi
  fi
  # Session Vault uses the requested engine; --webkit checks both.
  if [[ "$name" == "e2e-session-vault.mjs" ]] && ! ((WEBKIT)); then extra=(--engine chromium); fi
  # A hand-started CLI is an Agent target in the multi-send, quote, conflict and drop menus: both engines.
  if [[ "$name" == "e2e-manual-targets.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # The checkpoint image comparison runs Chromium by default; --webkit drives
  # the same real-daemon scenario on Playwright WebKit too.
  if [[ "$name" == "e2e-image-diff.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # Sidebar/tab pointer details: Chromium by default, both engines with --webkit.
  if [[ "$name" == "e2e-sidebar-tabs.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # Data viewer (FT41-02/03): Chromium by default, both engines with --webkit.
  if [[ "$name" == "e2e-data-viewer.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # OR-026: the next-attention jump is checked on both engines in a --webkit run.
  if [[ "$name" == "e2e-next-attention.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # ⌘P Quick Open and document previews: Chromium by default, both engines with --webkit.
  if [[ "$name" == "e2e-quick-open-docs.mjs" || "$name" == "e2e-port-forward.mjs" || "$name" == "e2e-overview-filters.mjs" || "$name" == "e2e-workspace-notes.mjs" || "$name" == "e2e-workspace-status.mjs" || "$name" == "e2e-workspace-lineage.mjs" || "$name" == "e2e-profile-switch.mjs" || "$name" == "e2e-scheduled-precheck.mjs" || "$name" == "e2e-cleanup-protection.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # Evidence pack: the same mock-platform flow must pass on Chromium and WebKit.
  if [[ "$name" == "e2e-evidence-pack.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # Markdown editing and file-conflict handling use the same two engines.
  if [[ "$name" == "e2e-rich-markdown.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  if [[ "$name" == "e2e-model-tiers.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # 「在 Mac 上打开」 menus and 设置 › 外部 App: Chromium by default, both
  # engines with --webkit (the Mac shell runs WebKit).
  if [[ "$name" == "e2e-open-in-app.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  # Resource termination and orphan cleanup run the same private-daemon scenario on both engines.
  if [[ "$name" == "e2e-resource-kill.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  if [[ "$name" == "e2e-repo-import.mjs" ]] && ((WEBKIT)); then extra=(--engine both); fi
  fi
  # This REAL entry uses native persistence; fault/race coverage is opt-in with --mode mock.
  if [[ "$name" == "e2e-session-favorites.mjs" ]]; then extra+=(--mode real); fi
  if [[ "$name" == e2e-soak.mjs ]]; then extra+=(--bin "$LOOMD" --out "$LOGDIR/soak"); fi
  # This path is recoverable by the live suite watcher before mkdir/copy.
  run_home="$ARGO_E2E_SUITE_ROOT/runs/$index"
  mkdir -p -m 700 "$run_home" || return
  script_loomd="$run_home/bin/argo"
  mkdir -p "$run_home/bin"
  # A private copy named `argo`: argo stop verifies the supervisor's exe name.
  cp "$LOOMD" "$script_loomd" || {
    printf '%s|FAIL|0.0|copy loomd failed\n' "$name" >"$ROWDIR/$index.row"
    rm -rf "$run_home"
    return
  }
  chmod 755 "$script_loomd"
  if [[ -n "$SUITE_HC_SEED" && -x "$SUITE_HC_SEED" ]]; then
    mkdir -p -m 700 "$run_home/seed"
    cp "$SUITE_HC_SEED" "$run_home/seed/herdr-core" || {
      printf '%s|FAIL|0.0|copy herdr-core seed failed\n' "$name" >"$ROWDIR/$index.row"
      rm -rf "$run_home"
      return
    }
    chmod 755 "$run_home/seed/herdr-core"
  fi
  if (( ${#run_home} + 8 <= 70 )); then
    script_hc_sock="$run_home/hc.sock"
  else
    script_hc_dir="$(mktemp -d /tmp/ahc-XXXXXX)" || {
      printf '%s|FAIL|0.0|allocate short herdr-core socket failed\n' "$name" >"$ROWDIR/$index.row"
      rm -rf "$run_home"
      return
    }
    chmod 700 "$script_hc_dir"
    script_hc_sock="$script_hc_dir/hc.sock"
  fi
  if [[ "$ENGINE" == webkit ]]; then
    # Direct CDP spawns and shared launchChrome() both use this private
    # executable. Its explicit environment survives scripts' scrubbed envs.
    # WPE needs the system MIME database even when a scenario scrubs XDG
    # directories. App/profile/config/cache data remain in the private HOME.
    printf '#!/usr/bin/env bash\nsource %q\nexport XDG_DATA_DIRS=/usr/local/share:/usr/share\nexport PLAYWRIGHT_BROWSERS_PATH=%q\nexport LOOM_PLAYWRIGHT=%q\nexec %q %q "$@"\n' \
      "$WK_ENV" "$PLAYWRIGHT_BROWSERS_PATH" "$LOOM_PLAYWRIGHT" "$NODE" "${E2E_WEBKIT_BRIDGE:-$HERE/webkit-cdp.mjs}" >"$run_home/bin/webkit-e2e"
    chmod 755 "$run_home/bin/webkit-e2e"
  fi
  log="$LOGDIR/${name%.mjs}-${index}.log"
  start=$(date +%s%N)
  (
    [[ "$ENGINE" == webkit ]] && export LOOM_CHROME="$run_home/bin/webkit-e2e"
    export HOME="$run_home"
    export XDG_CONFIG_HOME="$run_home/.config"
    export XDG_CACHE_HOME="$run_home/.cache"
    export XDG_STATE_HOME="$run_home/.local/state"
    export XDG_DATA_HOME="$run_home/.local/share"
    export XDG_RUNTIME_DIR="$run_home/run"
    export ARGO_HC_SOCKET="$script_hc_sock"
    export HC_LAUNCHD_DIRECT=1
    [[ -x "$run_home/seed/herdr-core" ]] && export ARGO_HERDR_CORE_SEED="$run_home/seed/herdr-core"
    # The marker reaches loomd/serve/ptyd/terminals/Chromium; the post-script
    # scan and a harness signal find them by it, independent of Setsid.
    export ARGO_E2E_RUN="$run_home"
    if ((SUITE_PORT_BASE > 0 && index * 8 + 8 <= 400)); then
      export ARGO_E2E_PORT_BASE=$((SUITE_PORT_BASE + index * 8))
      export ARGO_E2E_PORT_COUNT=8
    fi
    mkdir -p "$XDG_CONFIG_HOME" "$XDG_CACHE_HOME" "$XDG_STATE_HOME" "$XDG_DATA_HOME" "$XDG_RUNTIME_DIR"
    chmod 700 "$XDG_RUNTIME_DIR"
    cd "$REPO"
    mkdir -p "$LOGDIR/shots"
    # TERM first (the script's trackTestEnv reaps), KILL 5 s later.
    exec "$NODE" "$HERE/test-resources.mjs" --run "$TIMEOUT" "$NODE" "$script" --loomd "$script_loomd" --shots "$LOGDIR/shots/$name" "${extra[@]}"
  ) >"$log" 2>&1
  code=$?
  end=$(date +%s%N)
  dur=$(awk -v a="$start" -v b="$end" 'BEGIN { printf "%.1f", (b - a) / 1000000000 }')

  # The same helper rechecks exact marker + UID/start-token and waits for
  # exit. A residual is a failure even when this fallback cleans it.
  local residual=() leak_detail=""
  if ! "$NODE" "$HERE/test-resources.mjs" --assert-run "$run_home" "$script_hc_sock" >>"$log" 2>&1; then
    residual+=("resource cleanup failed")
    leak_detail="; resource cleanup failed (see log)"
  fi

  if [[ $code -eq 0 && ${#residual[@]} -eq 0 ]]; then
    printf '%s|PASS|%s|%s\n' "$name" "$dur" "$log" >"$ROWDIR/$index.row"
  else
    reason="exit $code"
    [[ $code -eq 124 || $code -eq 137 ]] && reason="timeout ${TIMEOUT}s"
    printf '%s|FAIL|%s|%s%s; %s\n' "$name" "$dur" "$reason" "$leak_detail" "$log" >"$ROWDIR/$index.row"
  fi
  [[ -z "$script_hc_dir" ]] || rm -rf "$script_hc_dir"
  rm -rf "$run_home"
}

if ((JOBS > ${#SCRIPTS[@]})); then JOBS=${#SCRIPTS[@]}; fi
host_has_headroom() {
  local idle total used
  idle="$(LC_ALL=C top -bn1 | sed -n '3p' | awk '{ for (i=1;i<=NF;i++) if ($i == "id," || $i == "id") { print $(i-1); exit } }')"
  read -r total used < <(LC_ALL=C free -b | awk '/^Mem:/ { print $2, $3 }')
  awk -v idle="$idle" -v total="$total" -v used="$used" 'BEGIN { exit !(idle ~ /^[0-9.]+$/ && total > 0 && idle >= 15 && used <= total / 2) }'
}
scenario_pids=()
for index in "${!SCRIPTS[@]}"; do
  script="${SCRIPTS[$index]}"
  [[ "$script" == /* ]] || script="$HERE/$script"
  # Read the parent shell's job table directly. A nested pipeline runs
  # the function in a subshell with an empty job table.
  while :; do
    active_scenarios=()
    for pid in $(jobs -rp); do
      [[ "$pid" == "$SUITE_WATCHER" ]] || active_scenarios+=("$pid")
    done
    (( ${#active_scenarios[@]} < JOBS )) && break
    wait -n "${active_scenarios[@]}" || true
  done
  # A script starts only while the worker's host has headroom. Existing tests
  # finish normally while the next admission waits.
  while ! host_has_headroom; do
    echo "waiting for CPU idle >= 15% and used memory <= 50%" >&2
    sleep 15
  done
  run_script "$index" "$script" "$(basename "$script")" &
  scenario_pids+=("$!")
done
for scenario_pid in "${scenario_pids[@]}"; do wait "$scenario_pid" || true; done

rows=()
failed=0
passed=0
skipped=0
unsupported_count=0
for index in "${!SCRIPTS[@]}"; do
  if [[ -f "$ROWDIR/$index.row" ]]; then
    row="$(cat "$ROWDIR/$index.row")"
  else
    row="$(basename "${SCRIPTS[$index]}")|FAIL|0.0|no result"
  fi
  rows+=("$row")
  case "$row" in
    *"|PASS|"*) passed=$((passed + 1)) ;;
    *"|SKIP|"*) skipped=$((skipped + 1)) ;;
    *"|UNSUPPORTED|"*) unsupported_count=$((unsupported_count + 1)) ;;
    *) failed=$((failed + 1)) ;;
  esac
done
printf 'PASS=%d FAIL=%d UNSUPPORTED=%d SKIP=%d\n' "$passed" "$failed" "$unsupported_count" "$skipped"

echo
printf '%-26s %-11s %8s  %s\n' "script" "result" "seconds" "log / reason"
printf '%-26s %-6s %8s  %s\n' "--------------------------" "------" "--------" "----------------------------------------"
for row in "${rows[@]}"; do
  IFS='|' read -r name result dur detail <<<"$row"
  printf '%-26s %-11s %8s  %s\n' "$name" "$result" "$dur" "$detail"
done

if ((failed)); then
  echo
  echo "FAILED — logs: $LOGDIR"
  exit 1
fi
if ((unsupported_count)); then
  echo
  echo "INCOMPLETE — unsupported native requirements; logs: $LOGDIR"
  exit 1
fi
echo
echo "PASS — logs: $LOGDIR"

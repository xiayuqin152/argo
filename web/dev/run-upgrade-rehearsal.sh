#!/usr/bin/env bash
# Rehearse live-seeded upgrades in private PID/network/mount namespaces.
# Usage: web/dev/run-upgrade-rehearsal.sh [clean|rollback-exit|rollback-noport|rollback-after-start|supervisor-handover|all]
# Tools default to web/dev; LOOM_REHEARSAL_SUPPORT can override their directory.
# Evidence and sandboxes use LOOM_REHEARSAL_EVIDENCE / LOOM_REHEARSAL_ROOT.
# An additional operator guard can be supplied with LOOM_REHEARSAL_LD_GUARD
# and LOOM_REHEARSAL_LD_BASELINE (both must be set).
set -euo pipefail
repo=$(cd "$(dirname "$0")/../.." && pwd -P)
support=${LOOM_REHEARSAL_SUPPORT:-$repo/web/dev}
evidence=${LOOM_REHEARSAL_EVIDENCE:-${TMPDIR:-/tmp}/loom-upgrade-evidence}
root=${LOOM_REHEARSAL_ROOT:-${TMPDIR:-/tmp}/loom-upgrade-rehearsal}
scenario=${1:-all}
ld_guard=${LOOM_REHEARSAL_LD_GUARD:-}
ld_baseline=${LOOM_REHEARSAL_LD_BASELINE:-}
if [[ -n $ld_guard && -z $ld_baseline || -z $ld_guard && -n $ld_baseline ]]; then
  echo 'Set both LOOM_REHEARSAL_LD_GUARD and LOOM_REHEARSAL_LD_BASELINE' >&2
  exit 2
fi
case "$scenario" in
  all)
    failed=0
    for s in clean rollback-exit rollback-noport rollback-after-start supervisor-handover; do
      rc=0
      "$0" "$s" || rc=$?
      ((rc == 90)) && exit 90
      ((rc != 0)) && failed=1
    done
    exit "$failed" ;;
  clean|rollback-exit|rollback-noport|rollback-after-start|supervisor-handover) ;;
  *) echo "usage: $0 [clean|rollback-exit|rollback-noport|rollback-after-start|supervisor-handover|all]" >&2; exit 2 ;;
esac
mkdir -p "$root" "$evidence"
sb=$(mktemp -d "$root/$scenario.XXXXXXXX")
out=$evidence/$(basename "$sb")
mkdir -p "$out" "$sb/new" "$sb/second"
guard() {
  "$support/live-guard.sh" check "$out/live-baseline.json" || return 90
  if [[ -n $ld_guard ]]; then "$ld_guard" check "$ld_baseline" || return 90; fi
}
finish() {
  result=$?
  trap - EXIT
  set +e
  guard > "$out/live-guard-after.txt" 2>&1
  guard_result=$?
  cat "$out/live-guard-after.txt"
  printf '%s\n' "$result" > "$out/exit-code.txt"
  if ((guard_result != 0)); then
    echo "Live fingerprint changed; stopping. Sandbox retained at $sb" >&2
    exit 90
  fi
  # Logs are copied after the namespace exits; no process can append.
  for log in loomd.log ptyd.log supervise/events.jsonl; do
    if [[ -f $sb/state/$log ]]; then cp "$sb/state/$log" "$out/$(basename "$log")"; fi
  done
  chmod -R u+rwx "$sb" && rm -r -- "$sb"
  echo "evidence: $out"
  exit "$result"
}
"$support/live-guard.sh" snapshot "$out/live-baseline.json"
guard > "$out/live-guard-before.txt" 2>&1 || { cat "$out/live-guard-before.txt"; exit 90; }
cat "$out/live-guard-before.txt"
trap finish EXIT
export PATH=/usr/local/go/bin:$HOME/.local/bin:$PATH GOFLAGS=-buildvcs=false
head=$(git -C "$repo" rev-parse HEAD)
# The live install being rehearsed has a build number; the gateway refuses a downgrade, so the
# candidates carry this checkout's commit count (as mac/build.sh does) and one more.
build=$(git -C "$repo" rev-list --count HEAD)
printf '%s\n' "$head" > "$out/source-head.txt"
git -C "$repo" diff --binary HEAD > "$out/source.diff"
go build -C "$repo" -ldflags "-X loom/internal/server.Version=0.1.0-rehearsal.1 -X loom/internal/server.Commit=$head -X loom/internal/server.buildText=$build" -o "$sb/new/argo" ./cmd/loomd
if [[ $scenario == clean ]]; then
  go build -C "$repo" -ldflags "-X loom/internal/server.Version=0.1.0-rehearsal.2 -X loom/internal/server.Commit=$head -X loom/internal/server.buildText=$((build + 1))" -o "$sb/second/argo" ./cmd/loomd
fi
export LOOM_REHEARSAL_HOST_PID_NS=$(readlink /proc/self/ns/pid)
"$support/sandbox.sh" "$sb" --seed-live -- bash -c '
  export PATH=/usr/local/go/bin:$HOME/.local/bin:$PATH GOFLAGS=-buildvcs=false
  exec node "$1/web/dev/upgrade-rehearsal.mjs" "$2" "$3" "$4"
' rehearsal "$repo" "$scenario" "$sb" "$out" > "$out/driver.log" 2>&1 &
runner=$!
printf '%s\n' "$runner" > "$out/host-runner.pid"
wait "$runner"

#!/usr/bin/env bash
# U161 release gate: does an upgrade keep the user's state?
#
#   web/dev/run-upgrade-keep.sh --old <sha> [--new <loomd>] [--new-src <dir>]
#
# --old      commit of the version users run now; its loomd (with embedded
#            page) and LoomKit are built from `git archive <sha>` (cached).
# --new      candidate argo binary; default: built from this worktree.
# --new-src  source tree whose mac/Sources/LoomKit is the candidate Mac shell
#            (default: this worktree).
#
# The comparison runs in a private PID/network/mount namespace (sandbox.sh)
# with a private HOME/XDG, so no live daemon, install or state is reachable.
# Exit 0: no difference; 1: differences (see diff.md); 2: run failed;
# 90: the live fingerprint changed (stop and report).
# Environment: LOOM_KEEP_EVIDENCE (evidence root), LOOM_KEEP_CACHE (old
# builds), LOOM_KEEP_SUPPORT (directory with sandbox.sh, default web/dev),
# LOOM_KEEP_SWIFT (swift binary), LOOM_KEEP_LD_GUARD + LOOM_KEEP_LD_BASELINE
# (an additional operator guard; both or neither).
set -euo pipefail
repo=$(cd "$(dirname "$0")/../.." && pwd -P)
old= new= new_src=$repo
while (($#)); do
  case $1 in
    --old) old=${2:?}; shift 2 ;;
    --new) new=$(realpath "${2:?}"); shift 2 ;;
    --new-src) new_src=$(cd "${2:?}" && pwd -P); shift 2 ;;
    *) echo "usage: $0 --old <sha> [--new <loomd>] [--new-src <dir>]" >&2; exit 2 ;;
  esac
done
[[ -n $old ]] || { echo "usage: $0 --old <sha> [--new <loomd>] [--new-src <dir>]" >&2; exit 2; }
old=$(git -C "$repo" rev-parse --verify "$old^{commit}")
support=${LOOM_KEEP_SUPPORT:-$repo/web/dev}
evidence=${LOOM_KEEP_EVIDENCE:-${TMPDIR:-/tmp}/loom-upgrade-keep-evidence}
cache=${LOOM_KEEP_CACHE:-${TMPDIR:-/tmp}/loom-upgrade-keep-cache}
swift=${LOOM_KEEP_SWIFT:-$HOME/.local/share/argo-build/swift-6.0.3-RELEASE-debian12/usr/bin/swift}
ld_guard=${LOOM_KEEP_LD_GUARD:-} ld_baseline=${LOOM_KEEP_LD_BASELINE:-}
if [[ -n $ld_guard && -z $ld_baseline || -z $ld_guard && -n $ld_baseline ]]; then
  echo 'Set both LOOM_KEEP_LD_GUARD and LOOM_KEEP_LD_BASELINE' >&2; exit 2
fi
export PATH=$HOME/.local/bin:$PATH GOFLAGS="${GOFLAGS:--buildvcs=false} -p=4" GOMAXPROCS=4
mkdir -p "$evidence" "$cache"
run=$(mktemp -d "$evidence/run.XXXXXXXX")
out=$run/evidence sb=$run/sandbox
mkdir -p "$out" "$sb"

guard() {
  "$repo/web/dev/live-guard.sh" check "$out/live-baseline.json" || return 90
  if [[ -n $ld_guard ]]; then "$ld_guard" check "$ld_baseline" || return 90; fi
}
finish() {
  local rc=$?
  trap - EXIT
  set +e
  guard > "$out/live-guard-after.txt" 2>&1
  local g=$?
  cat "$out/live-guard-after.txt"
  printf '%s\n' "$rc" > "$out/exit-code.txt"
  if ((g != 0)); then echo "Live fingerprint changed; stopping. Sandbox kept at $sb" >&2; exit 90; fi
  for version in old new; do
    [[ ! -f $run/mac-$version/build.log ]] || cp "$run/mac-$version/build.log" "$out/mac-$version-build.log"
  done
  chmod -R u+rwx "$sb" "$run/mac-new" "$run/mac-old" 2>/dev/null
  rm -rf -- "$sb" "$run/mac-new" "$run/mac-old"
  echo "evidence: $out"
  exit "$rc"
}
"$repo/web/dev/live-guard.sh" snapshot "$out/live-baseline.json"
guard > "$out/live-guard-before.txt" 2>&1 || { cat "$out/live-guard-before.txt"; exit 90; }
cat "$out/live-guard-before.txt"
trap finish EXIT

# A LoomKit tool package: the real LoomKit sources (symlinked, never copied
# or edited) plus web/dev/upgrade-keep-mac, with the notification-switch file
# that matches what that LoomKit has.
build_mac() {
  local src=$1 pkg=$2
  mkdir -p "$pkg/Sources/UpgradeKeepMac"
  ln -sfn "$src/mac/Sources/LoomKit" "$pkg/Sources/LoomKit"
  cp "$repo/web/dev/upgrade-keep-mac/main.swift" "$pkg/Sources/UpgradeKeepMac/"
  rm -f "$pkg/Sources/UpgradeKeepMac/notify-"*.swift
  if grep -qs 'struct AgentNotificationSettingsStore' "$src"/mac/Sources/LoomKit/*.swift; then
    cp "$repo/web/dev/upgrade-keep-mac/notify-store.swift" "$pkg/Sources/UpgradeKeepMac/"
  else
    cp "$repo/web/dev/upgrade-keep-mac/notify-none.swift" "$pkg/Sources/UpgradeKeepMac/"
  fi
  rm -f "$pkg/Sources/UpgradeKeepMac/bootstrap-"*.swift
  if grep -q 'hostLayouts: \[UUID: String\]' "$src/mac/Sources/LoomKit/HostLayoutStore.swift"; then
    cp "$repo/web/dev/upgrade-keep-mac/bootstrap-multi.swift" "$pkg/Sources/UpgradeKeepMac/"
  else
    cp "$repo/web/dev/upgrade-keep-mac/bootstrap-single.swift" "$pkg/Sources/UpgradeKeepMac/"
  fi
  cat > "$pkg/Package.swift" <<'EOF'
// swift-tools-version:5.9
import PackageDescription
let package = Package(name: "UpgradeKeepMac", targets: [
    .target(name: "LoomKit", path: "Sources/LoomKit"),
    .executableTarget(name: "UpgradeKeepMac", dependencies: ["LoomKit"], path: "Sources/UpgradeKeepMac"),
])
EOF
  nice -n 10 "$swift" build --jobs 4 --package-path "$pkg" --cache-path "$run/swift-cache" \
    --config-path "$run/swift-config" --security-path "$run/swift-security" > "$pkg/build.log" 2>&1 || { tail -40 "$pkg/build.log" >&2; return 1; }
  printf '%s\n' "$pkg/.build/debug/UpgradeKeepMac"
}

# Old version: source tree, loomd (named loomd: `stop` checks the exe name)
# and the LoomKit tool, cached per commit.
oc=$cache/$old
if [[ ! -x $oc/bin/loomd ]]; then
  rm -rf "$oc"; mkdir -p "$oc/src" "$oc/bin"
  git -C "$repo" archive "$old" | tar -x -C "$oc/src"
  (cd "$oc/src" && nice -n 10 go build -ldflags "-X loom/internal/server.Version=0.1.0-keep.old -X loom/internal/server.Commit=$old" -o "$oc/bin/loomd" ./cmd/loomd)
fi
mac_old=$(build_mac "$oc/src" "$run/mac-old")
if [[ -z $new ]]; then
  mkdir -p "$run/new"
  head=$(git -C "$repo" rev-parse HEAD)
  nice -n 10 go build -C "$repo" -ldflags "-X loom/internal/server.Version=0.1.0-keep.new -X loom/internal/server.Commit=$head" -o "$run/new/argo" ./cmd/loomd
  new=$run/new/argo
  git -C "$repo" diff --binary HEAD > "$out/new-source.diff"
fi
mac_new=$(build_mac "$new_src" "$run/mac-new")
{
  echo "old $old $("$oc/bin/loomd" version --json)"
  echo "new $new $("$new" version --json) sha256=$(sha256sum < "$new" | cut -c1-64)"
  echo "new-src $new_src $(git -C "$new_src" rev-parse HEAD 2>/dev/null || echo not-a-git-tree)"
} > "$out/versions.txt"
cat "$out/versions.txt"

export LOOM_KEEP_HOST_PID_NS=$(readlink /proc/self/ns/pid)
rc=0
"$support/sandbox.sh" "$sb/ns" -- node "$repo/web/dev/upgrade-keep.mjs" \
  --old "$oc/bin/loomd" --new "$new" --mac-old "$mac_old" --mac-new "$mac_new" --sb "$sb/world" --out "$out" \
  > "$out/driver.log" 2>&1 || rc=$?
[[ -f $out/diff.md ]] && cat "$out/diff.md"
((rc == 0)) || tail -30 "$out/driver.log"
exit "$rc"

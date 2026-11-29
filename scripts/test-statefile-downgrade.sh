#!/usr/bin/env bash
# New writer -> previous release's real storage code -> new reader.
# Builds native Go test binaries, with only the test drivers overlaid. No
# daemon, Mac connection or user state is involved. See the adjacent .md.
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
previous_ref=820407cea # Argo 1.0.11, the previous release for this change
previous_source=
previous_release=
only=
keep=false
while (($#)); do
  case "$1" in
    --previous-ref) previous_ref=${2:?missing previous ref}; shift 2 ;;
    --previous-source) previous_source=${2:?missing previous source}; shift 2 ;;
    --previous-release) previous_release=${2:?missing previous release}; shift 2 ;;
    --only) only=${2:?missing package}; shift 2 ;;
    --keep) keep=true; shift ;;
    -h|--help)
      echo "Usage: $0 [--previous-ref REF | --previous-source DIR] [--previous-release VERSION] [--only channel|workspace|quickcommands|store|browser|notify|server|providers] [--keep]"
      exit 0 ;;
    *) echo "Unknown argument: $1" >&2; exit 2 ;;
  esac
done
case "$only" in
  ''|channel|workspace|quickcommands|store|browser|notify|server|providers) ;;
  *) echo "Unknown --only package: $only" >&2; exit 2 ;;
esac

# What the previous release can read and write. The drivers assert these
# reviewed values instead of assuming 1.0.10: channels.json entry kinds
# (a release restores <kind>-v2 entries or keeps them foreign), the
# workspaces/quick-commands Current the release registers, and whether its
# run manifest/tab structs carry Budget/GrantedRuns. Add a row when a new
# release becomes the downgrade target.
if [[ -z "$previous_release" ]]; then
  if [[ -n "$previous_source" ]]; then
    echo "--previous-source needs --previous-release: the assertions depend on that release's storage format" >&2
    exit 2
  fi
  case "$previous_ref" in
    8807f082e) previous_release=1.0.10 ;;
    820407cea) previous_release=1.0.11 ;;
    3e2e7181b) previous_release=1.0.14 ;;
    *) echo "Unknown previous ref $previous_ref; pass --previous-release (1.0.10, 1.0.11, 1.0.14 or 1.0.15)" >&2; exit 2 ;;
  esac
fi
case "$previous_release" in
  1.0.10) prev_channel_v2=0; prev_workspaces_current=3; prev_quickcommands_current=2; prev_manifest_budget=0; prev_browser_grants=0 ;;
  1.0.11) prev_channel_v2=1; prev_workspaces_current=4; prev_quickcommands_current=3; prev_manifest_budget=1; prev_browser_grants=1 ;;
  1.0.14|1.0.15) prev_channel_v2=1; prev_workspaces_current=5; prev_quickcommands_current=3; prev_manifest_budget=1; prev_browser_grants=1 ;;
  *) echo "Unknown previous release: $previous_release" >&2; exit 2 ;;
esac
server_previous_driver=
case "$previous_release" in
  1.0.14) server_previous_driver=server_previous_test.go ;;
  1.0.15) server_previous_driver=server_previous_v2_test.go ;;
esac
if [[ $only == server && -z "$server_previous_driver" ]]; then
  echo "server origin writeback requires Argo 1.0.14 or 1.0.15 storage code" >&2
  exit 2
fi
export ARGO_DOWNGRADE_PREVIOUS_RELEASE="$previous_release"
export ARGO_DOWNGRADE_PREV_CHANNEL_V2="$prev_channel_v2"
export ARGO_DOWNGRADE_PREV_WORKSPACES_CURRENT="$prev_workspaces_current"
export ARGO_DOWNGRADE_PREV_QUICKCOMMANDS_CURRENT="$prev_quickcommands_current"
export ARGO_DOWNGRADE_PREV_MANIFEST_BUDGET="$prev_manifest_budget"
export ARGO_DOWNGRADE_PREV_BROWSER_GRANTS="$prev_browser_grants"

scratch=$(mktemp -d "${TMPDIR:-/tmp}/argo-statefile-downgrade.XXXXXX")
cleanup() {
  if $keep; then
    echo "Kept binaries and isolated fixtures: $scratch"
  else
    rm -rf "$scratch"
  fi
}
trap cleanup EXIT

if [[ -z "$previous_source" ]]; then
  previous_source="$scratch/previous"
  mkdir -p "$previous_source"
  git -C "$repo" archive "$previous_ref" | tar -x -C "$previous_source"
else
  previous_source=$(cd "$previous_source" && pwd)
fi

# Resolve the invoking user's Go caches before giving child processes their
# private HOME/XDG. Compilation uses those caches without fetching into HOME.
build_cache=$(go env GOCACHE)
module_cache=$(go env GOMODCACHE)
export GOCACHE="$build_cache" GOMODCACHE="$module_cache"
export ARGO_DOWNGRADE_ROOT="$scratch/fixtures"
mkdir -p "$ARGO_DOWNGRADE_ROOT" "$scratch/home" "$scratch/config" "$scratch/state" "$scratch/cache" "$scratch/data" "$scratch/run"

private_run() {
  env HOME="$scratch/home" XDG_CONFIG_HOME="$scratch/config" \
    XDG_STATE_HOME="$scratch/state" XDG_CACHE_HOME="$scratch/cache" \
    XDG_DATA_HOME="$scratch/data" XDG_RUNTIME_DIR="$scratch/run" "$@"
}

drivers="$repo/internal/statefile/testdata/downgrade"
for side in current previous; do
  source_root=$repo
  [[ $side == previous ]] && source_root=$previous_source
  for pkg in channel workspace quickcommands agent/store browser notify server agent/providers; do
    [[ $pkg == server && -z "$server_previous_driver" ]] && continue
    [[ -n "$only" && "$pkg" != "$only" && "$pkg" != "agent/$only" ]] && continue
    driver=${pkg##*/}
    driver_source="$drivers/${driver}_${side}_test.go"
    if [[ $pkg == server && $side == previous ]]; then
      driver_source="$drivers/$server_previous_driver"
    fi
    overlay="$scratch/$side-$driver-overlay.json"
    python3 - "$source_root/internal/$pkg/zz_statefile_downgrade_test.go" "$driver_source" "$overlay" <<'PY'
import json, sys
from pathlib import Path
Path(sys.argv[3]).write_text(json.dumps({'Replace': {sys.argv[1]: sys.argv[2]}}))
PY
    echo "Building $side $pkg storage test binary ($source_root)"
    (cd "$source_root" && private_run go test -mod=readonly -p 1 -c \
      -overlay "$overlay" -o "$scratch/$side-$driver.test" "./internal/$pkg")
  done
done

for pkg in channel workspace quickcommands store browser notify server providers; do
  [[ $pkg == server && -z "$server_previous_driver" ]] && continue
  [[ -n "$only" && "$pkg" != "$only" ]] && continue
  if [[ $pkg == server ]]; then
    echo 'Checking server boot with future terminal-wakes / agent-approvals: read-only, warnings, unchanged files'
    private_run "$scratch/current-$pkg.test" -test.run '^TestDeferredOriginNewerStateBoot$' -test.v
  fi
  echo "Checking $pkg: current write -> previous read/write -> current read"
  ARGO_DOWNGRADE_PHASE=write private_run "$scratch/current-$pkg.test" -test.run '^TestCurrentReleaseWriteback$' -test.v
  private_run "$scratch/previous-$pkg.test" -test.run '^TestPreviousReleaseWriteback$' -test.v
  ARGO_DOWNGRADE_PHASE=read private_run "$scratch/current-$pkg.test" -test.run '^TestCurrentReleaseWriteback$' -test.v
done
echo 'PASS: selected statefile writeback checks passed'

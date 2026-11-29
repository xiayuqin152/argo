#!/usr/bin/env bash
# Rehearse the loomd → argo rename on a private machine (see rehearse-argo-rename.mjs).
#
#   web/dev/run-rename-rehearsal.sh [--old <sha> | --old-bin <loomd>] [--variant plain|agent-hook|both]
#
# --old       commit of Argo 1.0.9 (default 25860e658); its loomd is built from
#             `git archive` and cached.
# --old-bin   a prebuilt loomd of Argo 1.0.9 instead.
# The new argo is built from this worktree. Evidence goes to
# $LOOM_RENAME_EVIDENCE (default /tmp/loom-rename-evidence/<time>).
# Exit 0: every check passed; 1: a check failed; 2: the run failed.
set -euo pipefail
repo=$(cd "$(dirname "$0")/../.." && pwd -P)
old=25860e658 old_bin= variant=both
while (($#)); do
  case $1 in
    --old) old=${2:?}; shift 2 ;;
    --old-bin) old_bin=$(realpath "${2:?}"); shift 2 ;;
    --variant) variant=${2:?}; shift 2 ;;
    *) echo "usage: $0 [--old <sha> | --old-bin <loomd>] [--variant plain|agent-hook|both]" >&2; exit 2 ;;
  esac
done
export PATH=/usr/local/go/bin:$PATH GOFLAGS=-buildvcs=false
evidence=${LOOM_RENAME_EVIDENCE:-${TMPDIR:-/tmp}/loom-rename-evidence/$(date +%Y%m%d-%H%M%S)}
work=$(mktemp -d "${TMPDIR:-/tmp}/loom-rename-work.XXXXXX")
trap 'rm -rf "$work"' EXIT
mkdir -p "$evidence" "$work/new"
if [[ -z $old_bin ]]; then
  cache=${TMPDIR:-/tmp}/loom-rename-old/$(git -C "$repo" rev-parse --verify "$old^{commit}")
  if [[ ! -x $cache/loomd ]]; then
    mkdir -p "$cache/src"
    git -C "$repo" archive "$old" | tar -x -C "$cache/src"
    (cd "$cache/src" && nice -n 10 go build -o "$cache/loomd" ./cmd/loomd)
  fi
  old_bin=$cache/loomd
fi
head=$(git -C "$repo" rev-parse HEAD)
nice -n 10 go build -C "$repo" -ldflags "-X loom/internal/server.Version=0.1.0-rename.1 -X loom/internal/server.Commit=$head" -o "$work/new/argo" ./cmd/loomd
echo "old: $old_bin $("$old_bin" version --json | head -c 80)"
echo "new: $work/new/argo $("$work/new/argo" version --json | head -c 80)"
variants=("$variant")
[[ $variant == both ]] && variants=(plain agent-hook)
rc=0
for v in "${variants[@]}"; do
  r=0
  node "$repo/web/dev/rehearse-argo-rename.mjs" --old "$old_bin" --new "$work/new/argo" --sb "$work/sb-$v" --out "$evidence/$v" --variant "$v" || r=$?
  ((r > rc)) && rc=$r
done
echo "evidence: $evidence"
exit "$rc"

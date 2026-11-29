#!/usr/bin/env bash
# Regenerates testdata/a2: the user-state files the A2 build (0cba2406)
# writes, produced by A2's own code. Each *.go here is dropped into the
# matching package of an A2 export as zz_a2gen_test.go and run with
# A2GEN_OUT; the packages' TestMain keeps HOME/XDG private.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=$(git -C "$here" rev-parse --show-toplevel)
work=$(mktemp -d)
trap 'chmod -R u+rwx "$work"; rm -rf "$work"' EXIT
git -C "$repo" archive "${A2_COMMIT:-0cba2406}" | tar -x -C "$work"
out="$work/out"
mkdir -p "$out"
declare -A pkg=(
	[workspace]=internal/workspace [browser]=internal/browser [phone]=internal/phone
	[notify]=internal/notify [schedule]=internal/schedule [digest]=internal/digest
	[automation]=internal/automation [channel]=internal/channel
	[store]=internal/agent/store [ledger]=internal/agent/ledger [race]=internal/agent/providers
	[checkpoints]=internal/checkpoints [review]=internal/review [quickcommands]=internal/quickcommands
	[worktreesetup]=internal/worktreesetup [gateway]=internal/gateway [configfile]=internal/configfile
	[server]=internal/server [ide]=internal/ide
)
for name in "${!pkg[@]}"; do
	cp "$here/$name.go" "$work/${pkg[$name]}/zz_a2gen_test.go"
done
(cd "$work" && for name in "${!pkg[@]}"; do
	A2GEN_OUT="$out" nice -n 10 go test -count=1 -run '^TestA2Gen$' "./${pkg[$name]}" >/dev/null || { echo "a2gen: ${pkg[$name]} failed" >&2; A2GEN_OUT="$out" go test -count=1 -run '^TestA2Gen$' -v "./${pkg[$name]}" | tail -20; exit 1; }
done)
mkdir -p "$out/state" "$out/config"
cp -r "$out/xdg-state/loom/." "$out/state/"
cp -r "$out/xdg-config/loom/." "$out/config/"
rm -rf "$out/xdg-state" "$out/xdg-config" "$out/fixture"
find "$out" -name '*.lock' -delete
dest="$here/../a2"
rm -rf "$dest"
cp -r "$out" "$dest"
find "$dest" -type f | sort | sed "s|$dest/||"

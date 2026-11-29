#!/usr/bin/env bash
# Opt-in only. Never install dependencies into the repository or ship them.
set -euo pipefail
dev=$(cd "$(dirname "$0")" && pwd -P)
repo=$(cd "$dev/../.." && pwd -P)
src="$repo/dev/browser-dogfood"
if [[ -z ${LOOM_DOGFOOD_DEPS:-} || ! -f $LOOM_DOGFOOD_DEPS/node_modules/esbuild/package.json ]]; then
  cat >&2 <<EOF
Missing real component-library dependencies. Install outside the repository:
  export LOOM_DOGFOOD_DEPS=/tmp/loom-dogfood-deps
  mkdir -p "\$LOOM_DOGFOOD_DEPS"
  cp "$src/"{package.json,package-lock.json} "\$LOOM_DOGFOOD_DEPS/"
  npm ci --prefix "\$LOOM_DOGFOOD_DEPS" --no-audit --no-fund
Then rerun with --output <evidence-directory> [--loomd </private/path/loomd>].
EOF
  exit 2
fi
deps=$(cd "$LOOM_DOGFOOD_DEPS" && pwd -P)
case "$deps/" in "$repo/"*) echo 'LOOM_DOGFOOD_DEPS must be outside the repository' >&2; exit 2;; esac
scratch=$(mktemp -d "${TMPDIR:-/tmp}/loom-browser-dogfood.XXXXXX")
cleanup() { chmod -R u+rwx "$scratch"; rm -rf -- "$scratch"; }
trap cleanup EXIT
export LOOM_DOGFOOD_DEPS="$deps" LOOM_DOGFOOD_PRIVATE="$scratch"
bash "$dev/sandbox.sh" "$scratch/sandbox" -- node "$src/run.mjs" "$@"

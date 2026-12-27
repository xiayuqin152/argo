#!/bin/bash
# A locked helper build; no installed tailcat/Homebrew dependency at runtime.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
out="${1:?usage: scripts/build-tailcat.sh OUT OS ARCH}"
[[ "$out" = /* ]] || out="$PWD/$out"
os="${2:?}"; arch="${3:?}"
go_bin="${TAILCAT_GO:-go}"
if [ -z "${TAILCAT_GO:-}" ] && [ -z "${GOTOOLCHAIN+x}" ]; then export GOTOOLCHAIN=go1.27.1; fi
case "$os/$arch" in linux/amd64|linux/arm64|darwin/amd64|darwin/arm64) ;; *) echo 'unsupported Tailcat target' >&2; exit 1;; esac
if [ -n "${TAILCAT_MODCACHE:-}" ]; then
  export GOMODCACHE="$TAILCAT_MODCACHE"
fi
if ! version="$("$go_bin" env GOVERSION)"; then
  echo 'Tailcat 需要 Go 1.27.1；请连接 Go 模块代理，或用 TAILCAT_GO 指向 Go 1.27.1。' >&2
  exit 1
fi
if [ "$version" != go1.27.1 ]; then echo 'Tailcat 需要 Go 1.27.1；请用 TAILCAT_GO 指向该版本。' >&2; exit 1; fi
if [ -z "${TAILCAT_MODCACHE:-}" ]; then
  modcache="$("$go_bin" env GOMODCACHE)"
  export GOMODCACHE="$modcache"
fi
mkdir -p -- "$(dirname -- "$out")"
tags="$(tr '\n' ',' < "$root/tools/tailcat-helper/build-tags.txt")"
(cd "$root/tools/tailcat-helper" && "$go_bin" mod verify >&2)
(cd "$root/tools/tailcat-helper" && CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" "$go_bin" build -mod=readonly -tags "$tags" -trimpath -ldflags '-s -w -buildid=' -o "$out" .)

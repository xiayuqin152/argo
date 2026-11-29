#!/bin/bash
# Embeds the matching helper in argo so atomic remote upgrades carry it too.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
out="${1:?usage: scripts/build-argo.sh OUTPUT [go build flags]}"; shift
work="$(mktemp -d "${TMPDIR:-/tmp}/argo-build.XXXXXXXX")"
trap 'rm -rf "$work"' EXIT
go_bin="${GO:-go}"
os="${GOOS:-linux}"; arch="${GOARCH:-$("$go_bin" env GOARCH)}"
TAILCAT_GO="${TAILCAT_GO:-$go_bin}" TAILCAT_MODCACHE="${TAILCAT_MODCACHE:-$("$go_bin" env GOMODCACHE)}" "$root/scripts/build-tailcat.sh" "$work/helper" "$os" "$arch"
"$root/scripts/stage-herdr-core.sh" "$work/herdr-core.tar.gz" "$os" "$arch"
# JSON paths are escaped by Python, never interpreted as shell code.
python3 - "$root" "$work" <<'PY'
import json,sys
from pathlib import Path
root,work=map(Path,sys.argv[1:])
(work/'overlay.json').write_text(json.dumps({'Replace':{
    str(root/'internal/tailtransport/helper.payload'):str(work/'helper'),
    str(root/'internal/herdrcore/seed.payload'):str(work/'herdr-core.tar.gz'),
}}))
PY
(cd "$root" && CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" "$go_bin" build -overlay "$work/overlay.json" -tags tailcatbundle,herdrcorebundle "$@" -o "$out" ./cmd/loomd)

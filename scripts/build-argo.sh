#!/bin/bash
# Embeds the matching helper in argo so atomic remote upgrades carry it too.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
out="${1:?usage: scripts/build-argo.sh OUTPUT [go build flags]}"; shift
[[ "$out" = /* ]] || out="$PWD/$out"
work="$(mktemp -d "${TMPDIR:-/tmp}/argo-build.XXXXXXXX")"
trap 'rm -rf "$work"' EXIT
go_bin="${GO:-go}"
os="${GOOS:-linux}"; arch="${GOARCH:-$("$go_bin" env GOARCH)}"
tailcat_modcache="${TAILCAT_MODCACHE:-$("$go_bin" env GOMODCACHE)}"
export TAILCAT_GO="${TAILCAT_GO:-$go_bin}" TAILCAT_MODCACHE="$tailcat_modcache"
"$root/scripts/build-tailcat.sh" "$work/helper" "$os" "$arch"
"$root/scripts/stage-herdr-core.sh" "$work/herdr-core.tar.gz" "$os" "$arch"
python3 "$root/scripts/tailcat-notices.py" "$work/notices"
# JSON paths are escaped by Python, never interpreted as shell code.
python3 - "$root" "$work" <<'PY'
import json,sys
from pathlib import Path
root,work=map(Path,sys.argv[1:])
# The self-updater downloads only the executable. Include the license text
# in that file, alongside the helper and its own notice.
notice = root/'web/docs/licenses/tailcat.txt'
licenses = work/'notices'
with (work/'tailcat.txt').open('wb') as f:
    f.write(notice.read_bytes())
    for module in json.loads((licenses/'modules.json').read_text()):
        for name in module['files']:
            f.write(f"\n\n--- {module['module']} {module['version']} / {Path(name).name} ---\n\n".encode())
            f.write((licenses/name).read_bytes())
(work/'overlay.json').write_text(json.dumps({'Replace':{
    str(notice):str(work/'tailcat.txt'),
    str(root/'internal/tailtransport/helper.payload'):str(work/'helper'),
    str(root/'internal/herdrcore/seed.payload'):str(work/'herdr-core.tar.gz'),
}}))
PY
mkdir -p -- "$(dirname -- "$out")"
(cd "$root" && CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" "$go_bin" build -overlay "$work/overlay.json" -tags tailcatbundle,herdrcorebundle "$@" -o "$out" ./cmd/loomd)

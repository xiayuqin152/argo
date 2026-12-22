#!/bin/bash
set -euo pipefail

if (( $# != 4 )) || [[ -z "$1" ]]; then
	echo "usage: $0 OUTPUT_DIR VERSION BUILD COMMIT" >&2
	exit 2
fi
out="$1"
version="$2"
build="$3"
commit="$4"

# The tag becomes the version directory prefix (internal/install.DirName).
if [[ ! "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ || ${#version} -gt 64 ]]; then
	echo 'VERSION must use vMAJOR.MINOR.PATCH and fit in 64 characters' >&2
	exit 2
fi
if [[ ! "$build" =~ ^0*([1-9][0-9]*)$ ]]; then
	echo 'BUILD must be a positive decimal integer' >&2
	exit 2
fi
build="${BASH_REMATCH[1]}"
# Both target architectures report Build as a signed 64-bit Go int.
if [[ ${#build} -gt 19 || ( ${#build} -eq 19 && "$build" > 9223372036854775807 ) ]]; then
	echo 'BUILD exceeds the maximum supported value (9223372036854775807)' >&2
	exit 2
fi
if [[ ! "$commit" =~ ^[0-9a-fA-F]{40}$ ]]; then
	echo 'COMMIT must be a 40-character Git hex ID' >&2
	exit 2
fi

scripts="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
template="$scripts/argo-install.sh.in"
if [[ ! -f "$template" ]]; then
	echo "missing installer template: $template" >&2
	exit 1
fi

# build-argo.sh changes into the repository before invoking Go.
[[ "$out" = /* ]] || out="$PWD/$out"
mkdir -p -- "$(dirname -- "$out")"
work="$(mktemp -d "$(dirname -- "$out")/.argo-linux-release.XXXXXXXX")"
trap 'rm -rf -- "$work"' EXIT

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum < "$1" | cut -d ' ' -f 1
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 < "$1" | cut -d ' ' -f 1
	else
		python3 - "$1" <<'PY'
import hashlib, sys
h = hashlib.sha256()
with open(sys.argv[1], "rb") as f:
    for chunk in iter(lambda: f.read(1 << 20), b""):
        h.update(chunk)
print(h.hexdigest())
PY
	fi
}

ldflags="-s -w -X loom/internal/server.Version=$version -X loom/internal/server.Commit=$commit -X loom/internal/server.buildText=$build"
for arch in amd64 arm64; do
	CGO_ENABLED=0 GOOS=linux GOARCH="$arch" "$scripts/build-argo.sh" \
		"$work/argo-linux-$arch" -trimpath -ldflags "$ldflags"
done

amd64_sha256="$(sha256_of "$work/argo-linux-amd64")"
arm64_sha256="$(sha256_of "$work/argo-linux-arm64")"
printf '{"version":"%s","build":%s,"commit":"%s","sha256":{"amd64":"%s","arm64":"%s"}}\n' \
	"$version" "$build" "$commit" "$amd64_sha256" "$arm64_sha256" > "$work/argo-linux.json"
sed -e "s/@VERSION@/$version/g" \
	-e "s/@AMD64_SHA256@/$amd64_sha256/g" \
	-e "s/@ARM64_SHA256@/$arm64_sha256/g" \
	"$template" > "$work/argo-install.sh"
chmod 755 "$work/argo-linux-amd64" "$work/argo-linux-arm64" "$work/argo-install.sh"
chmod 644 "$work/argo-linux.json"

# Publish the set with a single rename on the destination filesystem. A
# previous, nonempty release directory stays intact even if the build fails.
chmod 755 "$work"
python3 - "$work" "$out" <<'PY'
import os, sys
src = sys.argv[1]
dst = sys.argv[2].rstrip("/") or "/"
try:
    os.rename(src, dst)
except OSError as exc:
    sys.exit(f"failed to publish release directory {dst}: {exc}")
PY

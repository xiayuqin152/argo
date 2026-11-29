#!/bin/bash
# Regenerates the offline Dark Reader resources from one pinned upstream release.
#   mac/browser-dark-vendor.sh
# Optional local inputs, in this order: npm tarball, GitHub source tarball.
# After upgrading, update every version/hash below and run BrowserDarkWebKit.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
version=4.9.134
esbuild_version=0.25.11
npm_sha=e3da6d984ffa830229c31f531fc9f0666910549ff74655c022bb411c70d47745
source_sha=7b86881c95d3433d8f9cb37ee799832fd540107bc244460b170bef32b1c53d9d
out="$here/Resources/browser"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
sha256() {
	if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -c1-64; else shasum -a 256 "$1" | cut -c1-64; fi
}
npm_tgz="${1:-}"
if [ -z "$npm_tgz" ]; then
	(cd "$work" && npm pack "darkreader@$version" >/dev/null)
	npm_tgz="$work/darkreader-$version.tgz"
fi
source_tgz="${2:-}"
if [ -z "$source_tgz" ]; then
	source_tgz="$work/darkreader-$version-source.tar.gz"
	curl --fail --location --retry 3 --max-time 180 \
		-o "$source_tgz" "https://codeload.github.com/darkreader/darkreader/tar.gz/refs/tags/v$version"
fi
[ "$(sha256 "$npm_tgz")" = "$npm_sha" ] || { echo "Dark Reader npm 包 SHA256 不匹配" >&2; exit 1; }
[ "$(sha256 "$source_tgz")" = "$source_sha" ] || { echo "Dark Reader 源码包 SHA256 不匹配" >&2; exit 1; }
mkdir -p "$work/npm" "$work/source"
tar xzf "$npm_tgz" -C "$work/npm"
tar xzf "$source_tgz" -C "$work/source"
node -e "const p=require('$work/npm/package/package.json'); if(p.version!=='$version'||p.license!=='MIT')process.exit(1)"
cp "$work/npm/package/darkreader.js" "$out/darkreader.js"
cp "$work/npm/package/LICENSE" "$out/darkreader-LICENSE.txt"
(
	cd "$work/source/darkreader-$version"
	npx --yes "esbuild@$esbuild_version" src/inject/detector.ts \
		--bundle --format=iife --global-name=DarkReaderDetector \
		--define:__DEBUG__=false --define:__CHROMIUM_MV2__=false --define:__CHROMIUM_MV3__=false \
		--define:__FIREFOX_MV2__=false --define:__THUNDERBIRD__=false --define:__TEST__=false --define:__PLUS__=false \
		--outfile="$work/darkreader-detector.js" >/dev/null
)
cp "$work/darkreader-detector.js" "$out/darkreader-detector.js"
{
	echo "Dark Reader $version (MIT)"
	echo "dynamic theme: npm darkreader@$version, darkreader.js"
	echo "native-dark detector: github.com/darkreader/darkreader tag v$version, src/inject/detector.ts"
	echo "detector bundle: esbuild $esbuild_version"
} > "$out/DARKREADER_VERSION"

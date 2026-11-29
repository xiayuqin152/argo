#!/bin/bash
# Builds the local Darwin argo shipped in Argo.app/Contents/Resources/local.
# This is the ordinary build: local mode never starts Tailcat, so it must NOT
# use scripts/build-argo.sh (which embeds the Linux helper and sets the
# tailcatbundle tag). Remote Linux daemons still use that script via mac/remote.sh.
#
#   mac/local.sh <local-dir> <arch> <sign-identity>
#
# Output:
#   <local-dir>/darwin-<arch>/argo
#   <local-dir>/manifest.json   version/commit/ptyd/sha256/size, hashed after signing
#
# Environment: LOOM_VERSION (default 0.1.0), LOOM_BUILD (default 0; mac/build.sh
# passes the app's CFBundleVersion), GO (default go), LOOM_PTYD_PROTOCOL.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/.." && pwd)"
out="${1:?usage: mac/local.sh <local-dir> <arch> <sign-identity>}"
arch="${2:?usage: mac/local.sh <local-dir> <arch> <sign-identity>}"
identity="${3:?usage: mac/local.sh <local-dir> <arch> <sign-identity>}"
version="${LOOM_VERSION:-0.1.0}"
build="${LOOM_BUILD:-0}"
go_bin="${GO:-go}"
host_os="$(uname -s)"
signing="${LOOM_SIGNING:-local}"
sign_tool="${LOOM_SIGN_TOOL:-codesign}"
sign_keychain="${LOOM_SIGN_KEYCHAIN:-}"
rcodesign="${RCCODESIGN:-}"

case "$host_os" in
Darwin | Linux) ;;
*) echo "错误：mac/local.sh 不支持宿主 ${host_os}" >&2; exit 1 ;;
esac

case "$arch" in
arm64 | amd64) ;;
*) echo "错误：arch 只能是 arm64 或 amd64" >&2; exit 1 ;;
esac
case "$arch" in
arm64) swift_arch=arm64 ;;
amd64) swift_arch=x86_64 ;;
esac
for value in "$version"; do
	case "$value" in
	'' | *[!A-Za-z0-9._+-]*) echo "错误：版本号「${value}」只能包含字母、数字和 . _ + -" >&2; exit 1 ;;
	esac
done
case "$build" in
'' | *[!0-9]*) echo "错误：LOOM_BUILD「${build}」必须是十进制非负整数" >&2; exit 1 ;;
esac
commit="$(git -C "$root" rev-parse --short=12 HEAD 2>/dev/null || echo unknown)"
case "$commit" in
'' | *[!A-Za-z0-9._+-]*) echo "错误：commit「${commit}」只能包含字母、数字和 . _ + -" >&2; exit 1 ;;
esac

command -v "$go_bin" >/dev/null || { echo "缺少 go" >&2; exit 1; }
command -v file >/dev/null || { echo "缺少 file" >&2; exit 1; }
if [ "$sign_tool" = rcodesign ]; then
	[ -n "$rcodesign" ] && [ -x "$rcodesign" ] || { echo "缺少 rcodesign（或 RCCODESIGN 指向的二进制）" >&2; exit 1; }
else
	command -v codesign >/dev/null || { echo "缺少 codesign" >&2; exit 1; }
	command -v lipo >/dev/null || { echo "缺少 lipo" >&2; exit 1; }
fi

sign_macho() {
	file_path="$1"
	if [ "$sign_tool" = rcodesign ]; then
		if [ "$signing" = adhoc ] || [ -z "$identity" ] || [ "$identity" = "-" ]; then
			"$rcodesign" sign --timestamp-url none "$file_path"
		else
			"$rcodesign" sign --pem-file "$identity" --timestamp-url none "$file_path"
		fi
		if ! "$rcodesign" verify "$file_path"; then
			if [ "$signing" = adhoc ]; then
				"$rcodesign" print-signature-info "$file_path" | grep -q 'CodeSignatureFlags(ADHOC)' ||
					{ echo "错误：ad-hoc 签名缺失" >&2; exit 1; }
				echo "警告：rcodesign 0.29.0 verify 对 ad-hoc 有已知误报，已用 print-signature-info 确认 ADHOC" >&2
			else
				echo "错误：rcodesign verify 失败：${file_path}" >&2
				exit 1
			fi
		fi
	else
		codesign_args=(--force --sign "$identity" --timestamp=none)
		if [ -n "$sign_keychain" ]; then
			codesign_args+=(--keychain "$sign_keychain")
		fi
		codesign "${codesign_args[@]}" "$file_path"
		codesign --verify --strict "$file_path"
	fi
}

ptyd="${LOOM_PTYD_PROTOCOL:-}"
if [ -z "$ptyd" ] && [ -f "$root/internal/ptyd/protocol.go" ]; then
	ptyd="$(sed -n 's/^const Version = \([0-9][0-9]*\)$/\1/p' "$root/internal/ptyd/protocol.go" | head -n 1)"
fi
case "$ptyd" in
'' | *[!0-9]*) echo "错误：无法确定 ptyd 协议版本" >&2; exit 1 ;;
esac

sha256_of() {
	if command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | cut -c1-64
	else
		sha256sum "$1" | cut -c1-64
	fi
}

mkdir -p "$out"
out="$(cd "$out" && pwd)"
dir="$out/darwin-$arch"
bin="$dir/argo"
mkdir -p "$dir"
work="$(mktemp -d "$dir/.build.XXXXXXXX")"
trap 'rm -rf "$work"' EXIT

echo "==> stage herdr-core seed darwin/$arch"
"$root/scripts/stage-herdr-core.sh" "$work/herdr-core.tar.gz" darwin "$arch"
python3 - "$root" "$work" <<'PY'
import json, sys
from pathlib import Path
root, work = map(Path, sys.argv[1:])
(work / "overlay.json").write_text(json.dumps({"Replace": {
    str(root / "internal/herdrcore/seed.payload"): str(work / "herdr-core.tar.gz"),
}}))
PY

echo "==> go build local argo darwin/$arch"
(
	cd "$root"
	CGO_ENABLED=0 GOOS=darwin GOARCH="$arch" "$go_bin" build -buildvcs=false -trimpath \
		-overlay "$work/overlay.json" -tags herdrcorebundle \
		-ldflags "-s -w -X loom/internal/server.Version=$version -X loom/internal/server.Commit=$commit -X loom/internal/server.buildText=$build" \
		-o "$work/argo" ./cmd/loomd
)

# The local runtime must not carry the remote Linux Tailcat payload, and must embed herdr-core.
modinfo="$("$go_bin" version -m "$work/argo")"
case "$modinfo" in
*tailcatbundle*)
	echo "错误：本地 argo 带有 tailcatbundle；本地模式不使用 Tailcat，应仅启用 herdrcorebundle" >&2
	exit 1
	;;
esac
case "$modinfo" in
*herdrcorebundle*) ;;
*)
	echo "错误：本地 argo 缺少 herdrcorebundle 构建标签" >&2
	exit 1
	;;
esac
kind="$(file -b "$work/argo")"
case "$kind" in
*Mach-O*) ;;
*) echo "错误：本地 argo 不是 Mach-O" >&2; exit 1 ;;
esac
if [ "$sign_tool" = rcodesign ]; then
	case "$kind" in
	*"$swift_arch"*) ;;
	*) echo "错误：本地 argo 不是 ${swift_arch}（${kind}）" >&2; exit 1 ;;
	esac
else
	archs="$(lipo -archs "$work/argo")"
	case " $archs " in
	*" $swift_arch "*) ;;
	*) echo "错误：本地 argo 不是 ${swift_arch}（${archs}）" >&2; exit 1 ;;
	esac
fi

echo "==> sign local argo"
sign_macho "$work/argo"
chmod 755 "$work/argo"
mv "$work/argo" "$bin"

sha="$(sha256_of "$bin")"
size="$(wc -c <"$bin" | tr -d ' ')"
python3 - "$out/manifest.json" "$version" "$commit" "$ptyd" "$build" "darwin-$arch/argo" "$sha" "$size" <<'PY'
import json, sys
out, version, commit, ptyd, build, name, sha, size = sys.argv[1:]
doc = {
    "loomd": {"version": version, "commit": commit, "ptyd": int(ptyd), "build": int(build)},
    "files": {name: {"sha256": sha, "size": int(size)}},
}
with open(out, "w") as f:
    json.dump(doc, f, indent=2)
    f.write("\n")
PY
echo "==> $out/manifest.json"
cat "$out/manifest.json"

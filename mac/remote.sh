#!/bin/bash
# Stages the dev machine component that Argo.app pushes over the gateway
# (api.md v1.8, v1.14) into <out>, normally Argo.app/Contents/Resources/remote:
#   linux-{amd64,arm64}/argo   cross-compiled here when go is available,
#                               else taken from $LOOM_REMOTE_BINS/linux-*/argo
#   manifest.json               sha256 and size of every file, argo version
# ripgrep and openvscode-server are not bundled: argo downloads and checks
# them on the dev machine (argo rg install, argo vscode install).
# A missing argo is a warning: the app then asks for a manual deploy.
#
#   mac/remote.sh <out>
# Environment:
#   LOOM_VERSION        argo version (default 0.1.0)
#   LOOM_BUILD          monotonically increasing build number injected into
#                       both linux argos and the manifest (default 0; the
#                       Mac build passes the app's CFBundleVersion)
#   LOOM_REMOTE_BINS    directory with prebuilt linux-amd64/argo, linux-arm64/argo
#                       (e.g. make remote, then scp -r devbox:<repo>/bin/linux-* <dir>); used when go is missing
#   LOOM_PTYD_PROTOCOL  ptyd protocol version (default: read from internal/ptyd)
# Works with the bash 3.2 that ships with macOS.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/.." && pwd)"
out="${1:?usage: mac/remote.sh <out>}"
version="${LOOM_VERSION:-0.1.0}"
build="${LOOM_BUILD:-0}"
warn() { echo "警告：$*" >&2; }

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -c1-64
	else
		shasum -a 256 "$1" | cut -c1-64
	fi
}

size_of() { wc -c <"$1" | tr -d ' '; }

rm -rf "$out"
mkdir -p "$out/linux-amd64" "$out/linux-arm64"

commit="$(git -C "$root" rev-parse --short=12 HEAD 2>/dev/null || echo unknown)"
# Both go into ldflags and JSON unquoted-safe only when plain.
for value in "$version" "$commit"; do
	case "$value" in
	'' | *[!A-Za-z0-9._+-]*)
		echo "错误：版本号或 commit「$value」只能包含字母、数字和 . _ + -" >&2
		exit 1
		;;
	esac
done
case "$build" in
'' | *[!0-9]*)
	echo "错误：LOOM_BUILD「$build」必须是十进制非负整数" >&2
	exit 1
	;;
esac
ptyd="${LOOM_PTYD_PROTOCOL:-}"
if [ -z "$ptyd" ] && [ -f "$root/internal/ptyd/protocol.go" ]; then
	ptyd="$(sed -n 's/^const Version = \([0-9][0-9]*\)$/\1/p' "$root/internal/ptyd/protocol.go" | head -n 1)"
fi
case "$ptyd" in
'' | *[!0-9]*)
	warn "无法确定 ptyd 协议版本，升级时会对开发机上任何正在运行的 ptyd 提示确认"
	ptyd=null
	;;
esac

# argo
if command -v go >/dev/null 2>&1 && [ -f "$root/go.mod" ]; then
	for arch in amd64 arm64; do
		echo "==> go build argo linux/$arch"
		(cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" "$root/scripts/build-argo.sh" "$out/linux-$arch/argo" -trimpath \
			-ldflags "-s -w -X loom/internal/server.Version=$version -X loom/internal/server.Commit=$commit -X loom/internal/server.buildText=$build" \
			)
	done
elif [ -n "${LOOM_REMOTE_BINS:-}" ]; then
	warn "使用 LOOM_REMOTE_BINS 预编译 argo 时，manifest 的 build 取自 LOOM_BUILD=$build；请用同一个 LOOM_BUILD 执行 make remote，否则包内 build 与清单不一致"
	for arch in amd64 arm64; do
		if [ -f "$LOOM_REMOTE_BINS/linux-$arch/argo" ]; then
			cp "$LOOM_REMOTE_BINS/linux-$arch/argo" "$out/linux-$arch/argo"
		else
			warn "$LOOM_REMOTE_BINS/linux-$arch/argo 不存在，linux/$arch 的开发机需要手动部署 argo"
		fi
	done
else
	warn "没有 go，也没有设置 LOOM_REMOTE_BINS：不打包 argo，自动部署不可用（开发机上 make remote 后用 LOOM_REMOTE_BINS 指定）"
fi
for arch in amd64 arm64; do
	if [ -f "$out/linux-$arch/argo" ]; then chmod 755 "$out/linux-$arch/argo"; fi
done

# manifest.json
manifest="$out/manifest.json"
{
	printf '{\n  "loomd": {"version": "%s", "commit": "%s", "ptyd": %s, "build": %s},\n' "$version" "$commit" "$ptyd" "$build"
	printf '  "files": {'
	sep=""
	for file in linux-amd64/argo linux-arm64/argo; do
		if [ -f "$out/$file" ]; then
			printf '%s\n    "%s": {"sha256": "%s", "size": %s}' "$sep" "$file" "$(sha256_of "$out/$file")" "$(size_of "$out/$file")"
			sep=","
		fi
	done
	printf '\n  }\n}\n'
} >"$manifest"
echo "==> $manifest"
cat "$manifest"

#!/bin/bash
# Builds a thin Argo.app for one Mac architecture.
# Darwin: native swift build + codesign, outputs ZIP and DMG.
# Linux:  swiftc cross build with the stable Darwin toolchain/SDK + rcodesign,
#         outputs ZIP only (no DMG).
#   mac/build.sh                     # native architecture on Darwin
#   LOOM_ARCH=arm64 mac/build.sh     # Linux can cross-build arm64 and amd64
#   LOOM_SIGNING=adhoc mac/build.sh  # ad-hoc signing (no keychain/identity)
#
# Linux defaults:
#   Apple Silicon arm64, Swift 6.2.4, macOS SDK 26.2
#   rcodesign=$HOME/.local/share/argo-build/bin/rcodesign (pinned download)
# The app carries its own Darwin runtime. The remote Linux release is built
# separately. Local mode intentionally has no embedded VS Code (D39).
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/.." && pwd)"
version="${LOOM_VERSION:-}"
build_number="${LOOM_BUILD:-$(git -C "$root" rev-list --count HEAD 2>/dev/null || echo 1)}"
case "$build_number" in
'' | *[!0-9]*) echo "错误：build 号「$build_number」必须是十进制非负整数" >&2; exit 1 ;;
esac
out="$here/build"
dist="$root/dist"
app="$out/Argo.app"
# CFBundleExecutable of Resources/Info.plist: what Activity Monitor, crash reports and `ps` call the
# process. SwiftPM still builds it as Loom (the module name); only the copy in the bundle is renamed.
app_exe=Argo
signing="${LOOM_SIGNING:-local}"
host_os="$(uname -s)"

case "$host_os" in
Darwin | Linux) ;;
*) echo "mac/build.sh 不支持宿主 ${host_os}" >&2; exit 1 ;;
esac
if [ "${LOOM_UNIVERSAL:-0}" = "1" ]; then
	echo "错误：安装包已改为单架构；请分别构建 arm64 与 amd64，不再打 universal 包" >&2
	exit 1
fi
case "$signing" in
local | adhoc) ;;
*) echo "LOOM_SIGNING 只能是 local 或 adhoc" >&2; exit 1 ;;
esac

host="$(uname -m)"
case "$host" in
arm64 | aarch64) host_arch=arm64 ;;
x86_64 | amd64) host_arch=amd64 ;;
*) echo "不支持的宿主架构：${host}" >&2; exit 1 ;;
esac
default_arch="$host_arch"
if [ "$host_os" = Linux ]; then default_arch=arm64; fi
arch="${LOOM_ARCH:-$default_arch}"
case "$arch" in
aarch64) arch=arm64 ;;
x86_64) arch=amd64 ;;
esac
case "$arch" in
arm64 | amd64) ;;
*) echo "LOOM_ARCH 只能是 arm64 或 amd64" >&2; exit 1 ;;
esac
if [ "$host_os" = Darwin ] && [ "$arch" != "$host_arch" ]; then
	echo "错误：Darwin 单架构包必须在匹配的原生 Mac 上构建（host=${host_arch}, LOOM_ARCH=${arch}）" >&2
	exit 1
fi
case "$arch" in
arm64) swift_arch=arm64 ;;
amd64) swift_arch=x86_64 ;;
esac

# Common tools and a usable Go (Darwin CI puts it on PATH; Linux has /usr/local/go).
if [ -n "${GO:-}" ]; then
	go_bin="$GO"
else
	go_bin=""
	for cand in "$HOME"/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.27.1.*/bin/go; do
		if [ -x "$cand" ]; then go_bin="$cand"; break; fi
	done
	if [ -z "$go_bin" ] && command -v go >/dev/null 2>&1; then
		go_bin="$(command -v go)"
	fi
	if [ -z "$go_bin" ] && [ -x /usr/local/go/bin/go ]; then
		go_bin=/usr/local/go/bin/go
	fi
fi
if [ -z "$go_bin" ]; then
	echo "缺少 go（或 GO 指向的二进制）" >&2
	exit 1
fi
command -v "$go_bin" >/dev/null || { echo "go 不可执行：${go_bin}" >&2; exit 1; }
export GO="$go_bin"
export TAILCAT_GO="${TAILCAT_GO:-$go_bin}"
export PATH="$(cd "$(dirname "$go_bin")" && pwd):$PATH"
if [ -z "$version" ]; then
	version="$(cd "$root" && "$go_bin" run ./cmd/loomd app next-version --arch "$arch")"
fi
if [ -z "${LOOM_BUILD:-}" ]; then
	build_number="$(cd "$root" && "$go_bin" run ./cmd/loomd app next-build --arch "$arch" --minimum "$build_number")"
fi
for tool in python3 file tar curl sed git; do
	command -v "$tool" >/dev/null || { echo "缺少 ${tool}" >&2; exit 1; }
done

# ---------------------------------------------------------------------------
# Signing setup
# ---------------------------------------------------------------------------

darwin_identity_name="Loom Local Signing"
keychain="$HOME/Library/Keychains/login.keychain-db"
sign_keychain="${LOOM_SIGN_KEYCHAIN:-}"
ephemeral_keychain_dir=""
ephemeral_keychain=""
orig_keychains=()
dmg_stage=""
rcodesign_work=""

cleanup_build() {
	if [ -n "$dmg_stage" ]; then
		rm -rf "$dmg_stage"
	fi
	if [ -n "$rcodesign_work" ]; then
		rm -rf "$rcodesign_work"
	fi
	if [ -n "$ephemeral_keychain" ]; then
		if [ "${#orig_keychains[@]}" -gt 0 ]; then
			security list-keychains -d user -s "${orig_keychains[@]}" >/dev/null 2>&1 || true
		fi
		security delete-keychain "$ephemeral_keychain" >/dev/null 2>&1 || true
	fi
	if [ -n "$ephemeral_keychain_dir" ]; then
		rm -rf "$ephemeral_keychain_dir"
	fi
}
trap cleanup_build EXIT

validate_sign_pem() {
	local pem="$1"
	if [ ! -s "$pem" ]; then
		echo "错误：LOOM_SIGN_PEM 文件不存在或为空：${pem}" >&2
		exit 1
	fi
	grep -q 'BEGIN CERTIFICATE' "$pem" || { echo "错误：LOOM_SIGN_PEM 缺少证书：${pem}" >&2; exit 1; }
	grep -q 'BEGIN.*PRIVATE KEY' "$pem" || { echo "错误：LOOM_SIGN_PEM 缺少私钥：${pem}" >&2; exit 1; }
}

setup_darwin_pem_keychain() {
	local pem="$1"
	ephemeral_keychain_dir="$(mktemp -d "${TMPDIR:-/tmp}/argo-sign.XXXXXXXX")"
	chmod 700 "$ephemeral_keychain_dir"
	ephemeral_keychain="$ephemeral_keychain_dir/build.keychain-db"

	kc_pass="$(/usr/bin/openssl rand -hex 24)"
	p12_pass="$(/usr/bin/openssl rand -hex 24)"

	orig_keychains=()
	while IFS= read -r kc; do
		kc="$(printf '%s' "$kc" | sed -e 's/^[[:space:]]*"//' -e 's/"[[:space:]]*$//')"
		[ -n "$kc" ] && orig_keychains+=("$kc")
	done < <(security list-keychains -d user 2>/dev/null || true)

	security create-keychain -p "$kc_pass" "$ephemeral_keychain"
	security set-keychain-settings -lut 21600 "$ephemeral_keychain"
	security unlock-keychain -p "$kc_pass" "$ephemeral_keychain"
	if [ "${#orig_keychains[@]}" -gt 0 ]; then
		security list-keychains -d user -s "$ephemeral_keychain" "${orig_keychains[@]}"
	else
		security list-keychains -d user -s "$ephemeral_keychain"
	fi

	/usr/bin/openssl pkcs12 -export -inkey "$pem" -in "$pem" \
		-keypbe PBE-SHA1-3DES -certpbe PBE-SHA1-3DES -macalg sha1 \
		-passout "pass:$p12_pass" -out "$ephemeral_keychain_dir/identity.p12"
	security import "$ephemeral_keychain_dir/identity.p12" -k "$ephemeral_keychain" \
		-P "$p12_pass" -T /usr/bin/codesign -A >/dev/null
	rm -f "$ephemeral_keychain_dir/identity.p12"
	security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k "$kc_pass" "$ephemeral_keychain" >/dev/null

	/usr/bin/openssl x509 -in "$pem" -out "$ephemeral_keychain_dir/leaf.crt"
	if [ "${GITHUB_ACTIONS:-}" = "true" ] || [ "${LOOM_TRUST_SYSTEM_KEYCHAIN:-0}" = "1" ]; then
		if [ "$(id -u)" -eq 0 ]; then
			security add-trusted-cert -d -r trustRoot -p codeSign \
				-k /Library/Keychains/System.keychain "$ephemeral_keychain_dir/leaf.crt"
		else
			sudo security add-trusted-cert -d -r trustRoot -p codeSign \
				-k /Library/Keychains/System.keychain "$ephemeral_keychain_dir/leaf.crt"
		fi
	fi

	identity="$(/usr/bin/openssl x509 -in "$pem" -noout -fingerprint -sha1 | sed 's/^.*=//; s/://g' | tr 'a-f' 'A-F')"
	case "$identity" in
	[0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F][0-9A-F]) ;;
	*)
		echo "错误：无法从 LOOM_SIGN_PEM 提取有效的 40 位 SHA-1 指纹：${identity}" >&2
		exit 1
		;;
	esac
	sign_keychain="$ephemeral_keychain"
}

identity_hash() {
	security find-identity -v -p codesigning "$keychain" 2>/dev/null |
		awk -v name="\"$darwin_identity_name\"" '$0 ~ name { print $2; exit }'
}

ensure_darwin_identity() (
	if [ -n "$(identity_hash)" ]; then exit 0; fi
	echo "==> 首次构建：创建本地代码签名证书「${darwin_identity_name}」（只需一次）"
	work="$(mktemp -d)"
	trap 'rm -rf "$work"' EXIT
	chmod 700 "$work"
	cat >"$work/cert.cnf" <<CNF
[req]
distinguished_name = dn
x509_extensions = ext
prompt = no
[dn]
CN = $darwin_identity_name
[ext]
basicConstraints = critical, CA:false
keyUsage = critical, digitalSignature
extendedKeyUsage = critical, codeSigning
subjectKeyIdentifier = hash
CNF
	/usr/bin/openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -config "$work/cert.cnf" \
		-keyout "$work/key.pem" -out "$work/cert.pem" 2>/dev/null
	pass="$(/usr/bin/openssl rand -hex 16)"
	/usr/bin/openssl pkcs12 -export -inkey "$work/key.pem" -in "$work/cert.pem" \
		-name "$darwin_identity_name" -keypbe PBE-SHA1-3DES -certpbe PBE-SHA1-3DES \
		-macalg sha1 -passout "pass:$pass" -out "$work/loom.p12"
	security import "$work/loom.p12" -k "$keychain" -P "$pass" -T /usr/bin/codesign >/dev/null
	security add-trusted-cert -r trustRoot -p codeSign -k "$keychain" "$work/cert.pem"
	if [ -z "$(identity_hash)" ]; then
		echo "错误：证书已导入，但 security find-identity 仍找不到有效的「${darwin_identity_name}」。" >&2
		exit 1
	fi
)

argo_home="${ARGO_BUILD_HOME:-$HOME/.local/share/argo-build}"
darwin_toolchain="${ARGO_DARWIN_TOOLCHAIN:-$argo_home/swift-6.2.4-RELEASE-debian12}"
macos_sdk="${ARGO_MACOS_SDK:-$argo_home/MacOSX26.2.sdk}"
if [ "$host_os" = Darwin ] && [ -z "${ARGO_MACOS_SDK:-}" ]; then
	macos_sdk="$(xcrun --show-sdk-path)"
fi
[ -d "$macos_sdk" ] || { echo "错误：找不到 macOS SDK：${macos_sdk}" >&2; exit 1; }
# SDK 版本动态读取（15.2 / 26.2 等皆可），部署目标 minos 仍固定 14.0 以兼容旧系统。
sdk_version="$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["Version"])' "$macos_sdk/SDKSettings.json")"
[ -z "$sdk_version" ] && { echo "错误：无法从 $macos_sdk/SDKSettings.json 读取 Version" >&2; exit 1; }
case "$sdk_version" in
	*.*.*) sdk_triple="$sdk_version" ;;
	*.*) sdk_triple="$sdk_version.0" ;;
	*) sdk_triple="$sdk_version.0.0" ;;
esac
swift_resource="${ARGO_SWIFT_RESOURCE:-$argo_home/swift-resource-6.2.4}"
rcodesign="${RCCODESIGN:-$argo_home/bin/rcodesign}"
rcodesign_version="0.29.0"
rcodesign_sha256="dbe85cedd8ee4217b64e9a0e4c2aef92ab8bcaaa41f20bde99781ff02e600002"
rcodesign_url="https://github.com/indygreg/apple-platform-rs/releases/download/apple-codesign%2F${rcodesign_version}/apple-codesign-${rcodesign_version}-x86_64-unknown-linux-musl.tar.gz"

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -c1-64
	else
		shasum -a 256 "$1" | cut -c1-64
	fi
}

ensure_rcodesign() {
	if [ -x "$rcodesign" ] && "$rcodesign" --version 2>/dev/null | grep -q "apple-codesign ${rcodesign_version}"; then
		return
	fi
	mkdir -p "$(dirname "$rcodesign")" "$argo_home/downloads"
	tarball="$argo_home/downloads/apple-codesign-${rcodesign_version}-x86_64-unknown-linux-musl.tar.gz"
	if [ ! -f "$tarball" ] || [ "$(sha256_of "$tarball")" != "$rcodesign_sha256" ]; then
		rm -f "$tarball" "$tarball.part"
		echo "==> download rcodesign ${rcodesign_version}"
		curl --fail --location --retry 3 --retry-delay 2 --connect-timeout 30 --max-time 300 \
			-o "$tarball.part" "$rcodesign_url" || { rm -f "$tarball.part"; exit 1; }
		mv "$tarball.part" "$tarball"
	fi
	if [ "$(sha256_of "$tarball")" != "$rcodesign_sha256" ]; then
		echo "错误：rcodesign 校验失败：${tarball}" >&2
		rm -f "$tarball"
		exit 1
	fi
	rcodesign_work="$(mktemp -d "${TMPDIR:-/tmp}/argo-rcodesign.XXXXXXXX")"
	tar -xzf "$tarball" -C "$rcodesign_work"
	install -m 755 "$rcodesign_work/apple-codesign-${rcodesign_version}-x86_64-unknown-linux-musl/rcodesign" "$rcodesign"
	rm -rf "$rcodesign_work"
	rcodesign_work=""
	if ! "$rcodesign" --version | grep -q "apple-codesign ${rcodesign_version}"; then
		echo "错误：rcodesign 版本不匹配" >&2
		exit 1
	fi
}

linux_identity=""
ensure_linux_identity() {
	mkdir -p "$argo_home/signing"
	chmod 700 "$argo_home/signing"
	linux_identity="$argo_home/signing/loom-local-signing.pem"
	if [ ! -s "$linux_identity" ]; then
		echo "==> 首次构建：生成 rcodesign 自签代码签名身份"
		"$rcodesign" generate-self-signed-certificate --person-name "Loom Local Signing" \
			--pem-unified-file "$linux_identity" --validity-days 3650
	fi
	chmod 600 "$linux_identity"
	grep -q 'BEGIN CERTIFICATE' "$linux_identity" || { echo "签名身份缺少证书" >&2; exit 1; }
	grep -q 'BEGIN PRIVATE KEY' "$linux_identity" || { echo "签名身份缺少私钥" >&2; exit 1; }
}

if [ "$signing" = local ] && [ -n "${LOOM_SIGN_PEM:-}" ]; then
	validate_sign_pem "$LOOM_SIGN_PEM"
fi

if [ "$host_os" = Darwin ]; then
	LOOM_HOST=darwin
	tools=(swift codesign hdiutil ditto shasum file lipo plutil python3)
	case "$signing" in
	local) tools+=(security openssl) ;;
	adhoc) ;;
	esac
	for tool in "${tools[@]}"; do
		command -v "$tool" >/dev/null || { echo "缺少 ${tool}，请先安装 Xcode 命令行工具：xcode-select --install" >&2; exit 1; }
	done
	if [ "$signing" = adhoc ]; then
		identity="-"
		signing_label="ad-hoc"
		sign_tool=codesign
	elif [ -n "${LOOM_SIGN_PEM:-}" ]; then
		setup_darwin_pem_keychain "$LOOM_SIGN_PEM"
		signing_label="$darwin_identity_name (PEM)"
		sign_tool=codesign
	else
		ensure_darwin_identity
		identity="$(identity_hash)"
		signing_label="$darwin_identity_name"
		sign_tool=codesign
	fi
else
	LOOM_HOST=linux
	[ -x "$darwin_toolchain/usr/bin/swiftc" ] || {
		echo "错误：找不到 Darwin Swift 工具链：${darwin_toolchain}" >&2
		echo "请把 swift-6.2.4-RELEASE-debian12 放到 ARGO_DARWIN_TOOLCHAIN（默认 ~/.local/share/argo-build/）。" >&2
		exit 1
	}
	command -v convert >/dev/null 2>&1 || echo "警告：没有 ImageMagick convert，将不生成 AppIcon.icns" >&2
	ensure_rcodesign
	sign_tool=rcodesign
	if [ "$signing" = adhoc ]; then
		identity=""
		signing_label="ad-hoc"
	elif [ -n "${LOOM_SIGN_PEM:-}" ]; then
		identity="$LOOM_SIGN_PEM"
		signing_label="Loom Local Signing (PEM)"
	else
		ensure_linux_identity
		identity="$linux_identity"
		signing_label="Loom Local Signing"
	fi
fi

export LOOM_HOST
export LOOM_SIGN_TOOL="$sign_tool"
export LOOM_SIGNING="$signing"
export LOOM_SIGN_IDENTITY="$identity"
export LOOM_SIGN_KEYCHAIN="$sign_keychain"
export RCCODESIGN="$rcodesign"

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
					{ echo "错误：ad-hoc 签名缺失：${file_path}" >&2; exit 1; }
				echo "警告：rcodesign 0.29.0 verify 对 ad-hoc 有已知误报，已用 print-signature-info 确认 ADHOC" >&2
			else
				echo "错误：rcodesign verify 失败：${file_path}" >&2
				exit 1
			fi
		fi
	else
		codesign_args=(--force --sign "$identity" --timestamp=none)
		if [ -n "${LOOM_SIGN_KEYCHAIN:-}" ]; then
			codesign_args+=(--keychain "$LOOM_SIGN_KEYCHAIN")
		fi
		codesign "${codesign_args[@]}" "$file_path"
		codesign --verify --strict "$file_path"
	fi
}

# ---------------------------------------------------------------------------
# Swift build
# ---------------------------------------------------------------------------

if [ "$host_os" = Darwin ]; then
	echo "==> swift build (release, ${arch})"
	swift build --package-path "$here" -c release --arch "$swift_arch"
	bin_dir="$(swift build --package-path "$here" -c release --arch "$swift_arch" --show-bin-path)"
else
	echo "==> swiftc cross build (release, ${arch})"
	mkdir -p "$swift_resource"
	for d in apinotes clang migrator shims; do
		if [ ! -e "$swift_resource/$d" ]; then
			ln -s "$darwin_toolchain/usr/lib/swift/$d" "$swift_resource/$d"
		fi
	done
	swift_out="$out/swift-$arch"
	rm -rf "$swift_out"
	mkdir -p "$swift_out"
	swift_flags=(-target "${swift_arch}-apple-macosx14.0" -sdk "$macos_sdk" -resource-dir "$swift_resource"
		-module-cache-path "$swift_out/mcache" -swift-version 5 -O -whole-module-optimization
		-Xfrontend -disable-autolink-framework -Xfrontend SwiftUICore)
	swift_link=(-ld-path="${ARGO_LD64:-$argo_home/swift-6.0.3-RELEASE-debian12/usr/bin/ld64.lld}"
		-Xlinker -arch -Xlinker "$swift_arch"
		-Xlinker -platform_version -Xlinker macos -Xlinker 14.0 -Xlinker "$sdk_triple"
		-Xlinker -syslibroot -Xlinker "$macos_sdk")
	darwin_runtime="${ARGO_DARWIN_RUNTIME:-$argo_home/downloads/libclang_rt.osx.a}"
	"$darwin_toolchain/usr/bin/swiftc" -emit-module -emit-object "${swift_flags[@]}" \
		-module-name LoomKit -parse-as-library \
		-emit-module-path "$swift_out/LoomKit.swiftmodule" -o "$swift_out/LoomKit.o" \
		$(find "$here/Sources/LoomKit" -name '*.swift')
	"$darwin_toolchain/usr/bin/swiftc" -emit-object "${swift_flags[@]}" \
		-module-name Loom -parse-as-library -I "$swift_out" -o "$swift_out/Loom.o" \
		$(find "$here/Sources/Loom" -name '*.swift')
	"$darwin_toolchain/usr/bin/swiftc" "${swift_flags[@]}" "${swift_link[@]}" \
		-I "$swift_out" "$swift_out/LoomKit.o" "$swift_out/Loom.o" \
		"$darwin_runtime" \
		-module-name Loom -o "$swift_out/Loom"

	cp "$swift_out/Loom" "$swift_out/Loom.pre-bindfix"
	python3 - "$swift_out/Loom" "$swift_out/Loom.pre-bindfix" <<'PY'
import struct, sys

def u32(b, o):
    return struct.unpack_from("<I", b, o)[0]

def uleb(b, i):
    value = shift = 0
    while True:
        x = b[i]; i += 1
        value |= (x & 0x7f) << shift; shift += 7
        if x < 0x80:
            return value, i

def sleb(b, i):
    value = shift = 0
    while True:
        x = b[i]; i += 1
        value |= (x & 0x7f) << shift; shift += 7
        if x < 0x80:
            if x & 0x40:
                value |= -(1 << shift)
            return value, i

DYLIB_CMDS = (0xC, 0x80000018, 0x8000001F, 0x80000023, 0x20)

def loads(b):
    if len(b) < 32 or u32(b, 0) != 0xFEEDFACF:
        raise SystemExit("not a thin 64-bit Mach-O")
    ncmds = u32(b, 16)
    off = 32
    libs = []
    info = None
    chained = None
    for _ in range(ncmds):
        cmd, size = struct.unpack_from("<II", b, off)
        if size < 8 or off + size > len(b):
            raise SystemExit("invalid load command")
        if cmd in DYLIB_CMDS:
            nameoff = u32(b, off + 8)
            name = b[off + nameoff:off + size].split(b"\0")[0].decode("utf-8", "replace")
            libs.append((cmd, name, off))
        if cmd in (0x22, 0x80000022):
            info = struct.unpack_from("<10I", b, off + 8)
        if cmd == 0x80000034:
            chained = struct.unpack_from("<II", b, off + 8)
        off += size
    return libs, info, chained

def parse_stream(b, base, size, label):
    d = b[base:base + size]
    i = 0
    ordinal = 0
    ordinal_off = None
    symbol = ""
    flags = 0
    bind_type = 0
    out = []

    def add(count):
        out.append({
            "stream": label, "ordinal": ordinal,
            "ordinal_off": base + ordinal_off if ordinal_off is not None else None,
            "ordinal_op": d[ordinal_off] & 0xF0 if ordinal_off is not None else None,
            "symbol": symbol, "weak": bool(flags & 1), "type": bind_type,
            "count": count,
        })

    while i < len(d):
        start = i
        x = d[i]; i += 1
        op = x & 0xF0
        imm = x & 0x0F
        if op == 0x00:
            continue
        elif op == 0x10:
            ordinal = imm; ordinal_off = start
        elif op == 0x20:
            ordinal, i = uleb(d, i); ordinal_off = start
        elif op == 0x30:
            ordinal = (imm | 0xF0) - 256 if imm else 0; ordinal_off = start
        elif op == 0x40:
            end = d.index(b"\0", i)
            symbol = d[i:end].decode("utf-8", "replace"); i = end + 1
            flags = imm
        elif op == 0x50:
            bind_type = imm
        elif op == 0x60:
            _, i = sleb(d, i)
        elif op == 0x70:
            _, i = uleb(d, i)
        elif op == 0x80:
            _, i = uleb(d, i)
        elif op in (0x90, 0xA0, 0xB0):
            add(1)
            if op == 0xA0:
                _, i = uleb(d, i)
        elif op == 0xC0:
            count, i = uleb(d, i)
            _, i = uleb(d, i)
            add(count)
        elif op == 0xD0:
            raise SystemExit("threaded bind opcodes are not supported by this build check")
        else:
            raise SystemExit(f"unknown bind opcode {op:#x} at {base + start}")
    return out

def binds(b, info):
    out = []
    for label, off, size in (("bind", info[2], info[3]),
                             ("weak", info[4], info[5]),
                             ("lazy", info[6], info[7])):
        if size:
            out.extend(parse_stream(b, off, size, label))
    return out

def lib_for(libs, ordinal):
    if 0 < ordinal <= len(libs):
        return libs[ordinal - 1][1]
    return {0: "self", -1: "main", -2: "flat"}.get(ordinal)

def uleb_bytes(value):
    out = []
    while True:
        x = value & 0x7F
        value >>= 7
        if value:
            out.append(x | 0x80)
        else:
            out.append(x)
            return bytes(out)

target = "_$s7SwiftUI16_FixedSizeLayoutVAA12ViewModifierAAWP"
final_path, pre_path = sys.argv[1], sys.argv[2]
b = bytearray(open(final_path, "rb").read())
pre = open(pre_path, "rb").read()
libs, info, chained = loads(b)
plibs, pinfo, pchained = loads(pre)
if chained or pchained:
    raise SystemExit("chained fixups not supported by this build check")
if info is None or pinfo is None:
    raise SystemExit("missing dyld_info")
if [name for _, name, _ in libs] != [name for _, name, _ in plibs]:
    raise SystemExit("library order changed")

core = next((i for i, (cmd, name, _) in enumerate(libs, 1)
             if "SwiftUICore.framework" in name), None)
swiftui = next((i for i, (cmd, name, _) in enumerate(libs, 1)
                if "/SwiftUI.framework/" in name), None)
if core is None or swiftui is None:
    raise SystemExit("missing SwiftUI/SwiftUICore load command")
if libs[core - 1][0] != 0xC:
    raise SystemExit("pre-bindfix SwiftUICore is not a strong LC_LOAD_DYLIB")
struct.pack_into("<I", b, libs[core - 1][2], 0x80000018)
libs[core - 1] = (0x80000018, libs[core - 1][1], libs[core - 1][2])

before = binds(pre, pinfo)
after = binds(b, info)
target_before = [x for x in before if x["symbol"] == target]
if len(target_before) != 1:
    raise SystemExit(f"target bind count before patch: {len(target_before)}")
t = target_before[0]
if t["ordinal"] != core:
    raise SystemExit(f"target ordinal {t['ordinal']} != SwiftUICore ordinal {core}")
if t["ordinal_op"] == 0x10:
    if swiftui > 15:
        raise SystemExit("cannot encode SwiftUI ordinal in SET_DYLIB_ORDINAL_IMM")
    b[t["ordinal_off"]] = 0x10 | swiftui
elif t["ordinal_op"] == 0x20:
    old = uleb_bytes(t["ordinal"])
    new = uleb_bytes(swiftui)
    if len(old) != len(new):
        raise SystemExit(f"ordinal encoding length differs: {len(old)} -> {len(new)}")
    b[t["ordinal_off"] + 1:t["ordinal_off"] + 1 + len(new)] = new
else:
    raise SystemExit("unexpected target ordinal opcode")
open(final_path, "wb").write(b)

# Independent re-parse and verification of the patched file.
final = open(final_path, "rb").read()
nlibs, ninfo, nchained = loads(final)
if nchained:
    raise SystemExit("chained fixups appeared after patch")
if [name for _, name, _ in nlibs] != [name for _, name, _ in plibs]:
    raise SystemExit("library order changed after patch")
after = binds(final, ninfo)
target_after = [x for x in after if x["symbol"] == target]
if len(target_after) != 1 or target_after[0]["ordinal"] != swiftui:
    raise SystemExit("target bind was not moved to SwiftUI")
if target_after[0]["ordinal_op"] not in (0x10, 0x20):
    raise SystemExit("unexpected patched ordinal opcode")
valid = set(range(1, len(nlibs) + 1)) | {0, -1, -2}
bad = [x for x in after if x["ordinal"] not in valid]
if bad:
    raise SystemExit(f"out-of-range bind ordinal: {bad[0]['symbol']} -> {bad[0]['ordinal']}")
for x in after:
    if x["symbol"].lstrip("_").startswith("$s7SwiftUI"):
        lib = lib_for(nlibs, x["ordinal"]) or ""
        # SDK26 起部分 SwiftUI 符号（如 _TagTraitWritingModifier）合法下沉到 SwiftUICore，
        # 同属 SwiftUI 栈均视为正确；仍拦截绑到 AppKit/Foundation 等无关库的情况。
        if "/SwiftUI.framework/" not in lib and "/SwiftUICore.framework/" not in lib:
            raise SystemExit(f"SwiftUI symbol bound to non-SwUI stack {lib}: {x['symbol']}")

def signature(entries, libs):
    return sorted((x["stream"], x["symbol"], x["ordinal"], x["weak"],
                   lib_for(libs, x["ordinal"]))
                  for x in entries if x["symbol"] != target)
if signature(before, plibs) != signature(after, nlibs):
    raise SystemExit("non-target bindings changed")
print(f"bind fix OK: SwiftUI ordinal {swiftui}, SwiftUICore ordinal {core}, "
      f"target rebound to SwiftUI, {len(after)} binds checked")
PY
	python3 - "$swift_out/Loom" "$swift_arch" "$sdk_triple" <<'PY'
import struct, sys
p, want_arch, sdk_want = sys.argv[1], sys.argv[2], sys.argv[3]
b = open(p, "rb").read()
if len(b) < 32 or struct.unpack("<I", b[:4])[0] != 0xFEEDFACF:
    raise SystemExit("not a thin 64-bit Mach-O")
cputype = struct.unpack("<I", b[4:8])[0]
want_cpu = {"arm64": 0x0100000C, "x86_64": 0x01000007}[want_arch]
if cputype != want_cpu:
    raise SystemExit(f"wrong cputype {cputype:#x}, want {want_cpu:#x}")
ncmds, flags = struct.unpack("<I", b[16:20])[0], struct.unpack("<I", b[24:28])[0]
if not flags & 1:
    raise SystemExit("MH_NOUNDEFS is not set")
off = 32
dylibs = []
build = None
for _ in range(ncmds):
    cmd, size = struct.unpack("<II", b[off:off+8])
    if cmd == 0x32:
        platform, minos, sdk, ntools = struct.unpack("<IIII", b[off+8:off+24])
        def v(x):
            return f"{x >> 16}.{(x >> 8) & 0xff}.{x & 0xff}"
        build = (platform, v(minos), v(sdk))
    if cmd == 0xD:
        raise SystemExit("LC_ID_DYLIB (0xD) must never be used as a load command")
    if cmd in (0xC, 0x80000018):
        nameoff = struct.unpack("<I", b[off+8:off+12])[0]
        end = b.find(b"\0", off + nameoff)
        name = b[off+nameoff:end].decode("utf-8", "replace")
        if "/tmp/" in name or "/home/" in name:
            raise SystemExit("build-machine path in load command: " + name)
        dylibs.append(("weak" if cmd == 0x80000018 else "load", name))
    if cmd == 0x8000001C:
        nameoff = struct.unpack("<I", b[off+8:off+12])[0]
        end = b.find(b"\0", off + nameoff)
        rpath = b[off+nameoff:end].decode("utf-8", "replace")
        if rpath.startswith("/tmp/") or rpath.startswith("/home/"):
            raise SystemExit("build-machine path in rpath: " + rpath)
    off += size
if build is None or build[0] != 1 or build[1] != "14.0.0" or build[2] != sdk_want:
    raise SystemExit(f"unexpected LC_BUILD_VERSION: {build}")
strong = [n for k, n in dylibs if k == "load" and "SwiftUICore.framework" in n]
if strong:
    raise SystemExit("strong SwiftUICore load remains: " + strong[0])
if not any("SwiftUICore.framework" in n for _, n in dylibs):
    print("warning: SwiftUICore is not present at all")
print(f"Mach-O OK: {want_arch}, minos 14.0, sdk {sdk_want}, {len(dylibs)} dylibs")
for kind, name in dylibs:
    print(f"  {kind:4} {name}")
PY
	bin_dir="$swift_out"
fi

# ---------------------------------------------------------------------------
# App assembly and signing
# ---------------------------------------------------------------------------

echo "==> 组装 Argo.app"
rm -rf "$app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
cp "$bin_dir/Loom" "$app/Contents/MacOS/$app_exe"
sed -e "s/__VERSION__/$version/" -e "s/__BUILD__/$build_number/" "$here/Resources/Info.plist" > "$app/Contents/Info.plist"
if [ "$host_os" = Darwin ]; then
	plutil -lint "$app/Contents/Info.plist" >/dev/null
	[ "$(plutil -extract CFBundleExecutable raw "$app/Contents/Info.plist")" = "$app_exe" ] ||
		{ echo "错误：Info.plist 的 CFBundleExecutable 不是 $app_exe" >&2; exit 1; }
else
	python3 - "$app/Contents/Info.plist" "$app_exe" <<'PY'
import plistlib, sys
d = plistlib.load(open(sys.argv[1], "rb"))
assert d["CFBundleExecutable"] == sys.argv[2]
assert d["CFBundleIdentifier"] == "dev.loom.Loom"
assert d["LSMinimumSystemVersion"] == "14.0"
print("Info.plist OK:", d["CFBundleIdentifier"], d["CFBundleShortVersionString"], d["CFBundleVersion"])
PY
fi

echo "==> 内置 Mac Android platform-tools"
adb_archive="$argo_home/downloads/platform-tools_r37.0.1-darwin.zip"
adb_archive_sha="ee39ad5967e95c2a07f04dbcbde96b1a0c916ba376096db5d2f498b7727a5d1d"
mkdir -p "$argo_home/downloads"
if [ ! -f "$adb_archive" ] || [ "$(sha256_of "$adb_archive")" != "$adb_archive_sha" ]; then
    curl --fail --location --max-time 180 -o "$adb_archive.part" "https://dl.google.com/android/repository/platform-tools_r37.0.1-darwin.zip"
    mv "$adb_archive.part" "$adb_archive"
fi
if [ "$(sha256_of "$adb_archive")" != "$adb_archive_sha" ]; then echo "错误：Mac platform-tools SHA256 不匹配" >&2; exit 1; fi
python3 - "$adb_archive" "$app/Contents/Resources/device-tools" <<'PYADB'
import pathlib, sys, zipfile
root = pathlib.Path(sys.argv[2])
with zipfile.ZipFile(sys.argv[1]) as archive:
    for name in ['platform-tools/adb', 'platform-tools/lib64/libc++.dylib', 'platform-tools/NOTICE.txt', 'platform-tools/source.properties']:
        target = root / name
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(archive.read(name))
        target.chmod(0o755 if name.endswith(('adb', '.dylib')) else 0o644)
PYADB

cp "$here/Resources/cua-driver-LICENSE.txt" "$app/Contents/Resources/"

echo "==> browser automation resources"
if [ ! -d "$here/Resources/browser" ]; then
	echo "错误：缺少 mac/Resources/browser；需要 master 85acb31 的 browser resources" >&2
	exit 1
fi
mkdir -p "$app/Contents/Resources/browser"
mkdir -p "$app/Contents/Resources/simulator"
cp "$here/Resources/simulator/LICENSE" "$here/Resources/simulator/NOTICE" "$app/Contents/Resources/simulator/"
for required in darkreader.js darkreader-detector.js darkreader-LICENSE.txt DARKREADER_VERSION loom-dark.js; do
	[ -s "$here/Resources/browser/$required" ] || { echo "错误：缺少网页暗色资源 $required" >&2; exit 1; }
done
cp "$here"/Resources/browser/*.js "$here"/Resources/browser/playwright-*.txt \
	"$here"/Resources/browser/darkreader-*.txt \
	"$here/Resources/browser/PLAYWRIGHT_VERSION" "$here/Resources/browser/DARKREADER_VERSION" \
	"$app/Contents/Resources/browser/"

echo "==> Tailcat helper（本包 Darwin 架构，锁定官方 v0.7.0）"
helper="$app/Contents/Resources/tailcat/darwin-$arch/argo-tailcat"
"$root/scripts/build-tailcat.sh" "$helper" darwin "$arch"
sign_macho "$helper"
python3 "$root/scripts/tailcat-notices.py" "$app/Contents/Resources/tailcat/licenses"
python3 - "$app/Contents/Resources/tailcat" "$arch" <<'PYMANIFEST'
import hashlib, json, sys
from pathlib import Path
root = Path(sys.argv[1]); arch = sys.argv[2]
name = f"darwin-{arch}/argo-tailcat"
data = (root / name).read_bytes()
(root / "manifest.json").write_text(json.dumps({name: {"size": len(data), "sha256": hashlib.sha256(data).hexdigest()}}, indent=2) + "\n")
PYMANIFEST

echo "==> 本地 Darwin argo（无 Tailcat helper）"
local_identity="$identity"
[ -n "$local_identity" ] || local_identity="-"
LOOM_VERSION="$version" LOOM_BUILD="$build_number" "$here/local.sh" "$app/Contents/Resources/local" "$arch" "$local_identity" ||
	{ echo "错误：本地 argo 构建/签名失败" >&2; exit 1; }

icon_png="$here/Resources/AppIcon.png"
if [ "$host_os" = Darwin ]; then
	if [ -f "$icon_png" ] && command -v iconutil >/dev/null && command -v sips >/dev/null; then
		iconset="$out/AppIcon.iconset"
		rm -rf "$iconset"
		mkdir -p "$iconset"
		for size in 16 32 128 256 512; do
			sips -z "$size" "$size" "$icon_png" --out "$iconset/icon_${size}x${size}.png" >/dev/null
			double=$((size * 2))
			sips -z "$double" "$double" "$icon_png" --out "$iconset/icon_${size}x${size}@2x.png" >/dev/null
		done
		iconutil -c icns "$iconset" -o "$app/Contents/Resources/AppIcon.icns"
		rm -rf "$iconset"
	fi
else
	if [ -f "$icon_png" ] && command -v convert >/dev/null 2>&1; then
		icon_work="$(mktemp -d "${TMPDIR:-/tmp}/argo-icon.XXXXXXXX")"
		for pair in "16 icp4" "32 icp5" "64 icp6" "128 ic07" "256 ic08" "512 ic09" "1024 ic10"; do
			set -- $pair
			convert "$icon_png" -resize "${1}x${1}" "$icon_work/$2.png"
		done
		python3 - "$app/Contents/Resources/AppIcon.icns" "$icon_work" <<'PY'
import os, struct, sys
out, work = sys.argv[1], sys.argv[2]
chunks = []
for typ in ("icp4", "icp5", "icp6", "ic07", "ic08", "ic09", "ic10"):
    data = open(os.path.join(work, typ + ".png"), "rb").read()
    chunks.append(typ.encode() + struct.pack(">I", len(data) + 8) + data)
body = b"".join(chunks)
open(out, "wb").write(b"icns" + struct.pack(">I", len(body) + 8) + body)
PY
		rm -rf "$icon_work"
	fi
fi

echo "==> 用「${signing_label}」签名 App"
if [ "$host_os" = Darwin ]; then
	codesign_args=(--force --sign "$identity" --timestamp=none)
	if [ -n "${LOOM_SIGN_KEYCHAIN:-}" ]; then
		codesign_args+=(--keychain "$LOOM_SIGN_KEYCHAIN")
	fi
	codesign "${codesign_args[@]}" "$app"
	codesign --verify --strict "$app"
else
	if [ "$signing" = adhoc ]; then
		"$rcodesign" sign --timestamp-url none --exclude '**' "$app"
	else
		"$rcodesign" sign --pem-file "$identity" --timestamp-url none --exclude '**' "$app"
	fi
	if ! "$rcodesign" verify "$app/Contents/MacOS/$app_exe"; then
		if [ "$signing" = adhoc ]; then
			"$rcodesign" print-signature-info "$app/Contents/MacOS/$app_exe" | grep -q 'CodeSignatureFlags(ADHOC)' ||
				{ echo "错误：App 主程序 ad-hoc 签名缺失" >&2; exit 1; }
			echo "警告：rcodesign 0.29.0 verify 对 ad-hoc 有已知误报" >&2
		else
			echo "错误：App 主程序签名验证失败" >&2
			exit 1
		fi
	fi
	python3 - "$app" "$rcodesign" "$signing" "$app_exe" <<'PY'
import hashlib, os, plistlib, re, subprocess, sys
app, rcodesign, signing, app_exe = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4]
info = os.path.join(app, "Contents/Info.plist")
code_resources = os.path.join(app, "Contents/_CodeSignature/CodeResources")
if not os.path.isfile(code_resources):
    raise SystemExit("missing CodeResources")
out = subprocess.check_output([rcodesign, "print-signature-info", os.path.join(app, "Contents/MacOS", app_exe)], text=True)
def digest(slot):
    m = re.search(rf"'{slot} \([0-9]+\): ([0-9a-f]{{64}})'", out)
    return m.group(1) if m else None
if signing != "adhoc":
    if digest("Info") != hashlib.sha256(open(info, "rb").read()).hexdigest():
        raise SystemExit("Info.plist digest does not match the main signature")
    if digest("Resources") != hashlib.sha256(open(code_resources, "rb").read()).hexdigest():
        raise SystemExit("CodeResources digest does not match the main signature")
else:
    print("ad-hoc: skipping CodeDirectory Info/Resources digest equality (no CMS identity)")
cr = plistlib.load(open(code_resources, "rb"))
entries = dict(cr.get("files", {})); entries.update(cr.get("files2", {}))
checked = 0
for rel, entry in entries.items():
    path = os.path.join(app, "Contents", rel)
    if os.path.islink(path):
        target = os.readlink(path)
        if entry.get("symlink") not in (None, target):
            raise SystemExit("symlink digest mismatch: " + rel)
        checked += 1
        continue
    if not os.path.exists(path):
        if entry.get("optional"):
            continue
        raise SystemExit("required resource missing: " + rel)
    data = open(path, "rb").read()
    if "hash2" in entry and hashlib.sha256(data).digest() != entry["hash2"]:
        raise SystemExit("sha256 resource mismatch: " + rel)
    if "hash" in entry and hashlib.sha1(data).digest() != entry["hash"]:
        raise SystemExit("sha1 resource mismatch: " + rel)
    checked += 1
print(f"bundle seal OK: {checked} resources, Info/Resources digests match")
PY
fi

# ---------------------------------------------------------------------------
# Packaging
# ---------------------------------------------------------------------------

echo "==> 打包（macos-${arch}）"
mkdir -p "$dist"
zip="$dist/Argo-macos-$arch.zip"
dmg="$dist/Argo-macos-$arch.dmg"
rm -f "$zip" "$dmg"
if [ "$host_os" = Darwin ]; then
	ditto -c -k --norsrc --noextattr --noqtn --noacl --keepParent "$app" "$zip"
	dmg_stage="$(mktemp -d)"
	cp -R "$app" "$dmg_stage/"
	ln -s /Applications "$dmg_stage/Applications"
	dmg_ok=0
	for dmg_try in 1 2 3; do
		rm -f "$dmg"
		if hdiutil create -quiet -volname Argo -srcfolder "$dmg_stage" -ov -format UDZO "$dmg"; then
			dmg_ok=1
			break
		fi
		echo "warning: hdiutil create attempt ${dmg_try}/3 failed; retrying..." >&2
		sleep $((dmg_try * 2))
	done
	if [ "$dmg_ok" -ne 1 ]; then
		echo "error: hdiutil create failed after 3 attempts" >&2
		exit 1
	fi
	rm -rf "$dmg_stage"
	dmg_stage=""
else
	python3 - "$app" "$zip" <<'PY'
import os, stat, sys, zipfile
app, out = sys.argv[1], sys.argv[2]
root_parent = os.path.dirname(app)
root_name = os.path.basename(app)
with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED, compresslevel=6) as z:
    def add_dir(path, rel):
        st = os.lstat(path)
        zi = zipfile.ZipInfo(rel.rstrip("/") + "/")
        zi.create_system = 3
        zi.external_attr = ((stat.S_IFDIR | (stat.S_IMODE(st.st_mode) & 0o777)) << 16) | 0x10
        zi.compress_type = zipfile.ZIP_STORED
        z.writestr(zi, b"")
    add_dir(app, root_name)
    for dirpath, dirnames, filenames in os.walk(app):
        dirnames.sort()
        rel_dir = os.path.relpath(dirpath, root_parent)
        for name in sorted(dirnames):
            add_dir(os.path.join(dirpath, name), os.path.join(rel_dir, name))
        for name in sorted(filenames):
            path = os.path.join(dirpath, name)
            rel = os.path.join(rel_dir, name)
            st = os.lstat(path)
            if stat.S_ISLNK(st.st_mode):
                zi = zipfile.ZipInfo(rel)
                zi.create_system = 3
                zi.external_attr = ((stat.S_IFLNK | 0o777) << 16)
                zi.compress_type = zipfile.ZIP_STORED
                z.writestr(zi, os.readlink(path).encode())
            else:
                zi = zipfile.ZipInfo(rel)
                zi.create_system = 3
                zi.external_attr = (stat.S_IFREG | (stat.S_IMODE(st.st_mode) & 0o777)) << 16
                zi.compress_type = zipfile.ZIP_DEFLATED
                with open(path, "rb") as src:
                    z.writestr(zi, src.read())
print("wrote", out)
PY
fi

echo "完成："
echo "  $app"
echo "  $zip"
if [ "$host_os" = Darwin ]; then echo "  $dmg"; fi
echo "  arch: $arch"

# A successful signed build is immediately available to the Mac's update
# button. Packages and their version manifests stay in one private directory;
# the authenticated host tunnel serves that directory to paired Macs.
if [ "${LOOM_PUBLISH_UPDATE:-1}" = "1" ] && [ "$signing" = "local" ]; then
	echo "==> 归档 Argo build $build_number 并更新版本索引"
	update_args=(app publish "$zip" --arch "$arch")
	if [ -n "${LOOM_UPDATE_NOTES_FILE:-}" ]; then update_args+=(--notes "$LOOM_UPDATE_NOTES_FILE"); fi
	(cd "$root" && "$go_bin" run ./cmd/loomd "${update_args[@]}")
	(cd "$root" && "$go_bin" run ./cmd/loomd app dir)
fi

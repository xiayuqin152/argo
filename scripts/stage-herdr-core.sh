#!/bin/bash
# Verifies and stages the pinned herdr-core 0.1.22 release archive for Go
# -overlay + -tags herdrcorebundle builds.
set -euo pipefail

out="${1:?usage: scripts/stage-herdr-core.sh OUT OS ARCH}"
os="${2:?usage: scripts/stage-herdr-core.sh OUT OS ARCH}"
arch="${3:?usage: scripts/stage-herdr-core.sh OUT OS ARCH}"

version="0.1.22"
case "$os/$arch" in
linux/amd64)
	target="linux-x86_64"
	expected_sha="3054ec3992ce80c5715d721caa9dcefa6056721d15dc113f4750afce763ba5df"
	;;
linux/arm64)
	target="linux-aarch64"
	expected_sha="98757985245d45f8d73dd85e68b139b7f167c28488bb89edd9834c3f5a5cf4cf"
	;;
darwin/arm64)
	target="macos-aarch64"
	expected_sha="90798daadefa8d126b90ef0bcdbe9c7dda9c6cfbf011a247065ab5da348f350e"
	;;
darwin/amd64)
	target="macos-x86_64"
	expected_sha="35144041969e870ddb4edcd2fd08fd26dfe5cee7d18e6b48adb276f90a48aa19"
	;;
*)
	echo "unsupported herdr-core target: ${os}/${arch}" >&2
	exit 1
	;;
esac

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -c1-64
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | cut -c1-64
	else
		python3 -c 'import hashlib, sys; print(hashlib.sha256(open(sys.argv[1], "rb").read()).hexdigest())' "$1"
	fi
}

argo_home="${ARGO_BUILD_HOME:-$HOME/.local/share/argo-build}"
downloads="$argo_home/downloads"
filename="herdr-core-${version}-${target}.tar.gz"
tarball="$downloads/$filename"
releases_base="${HERDR_RELEASES_URL:-https://releases.herdr.dev}"
url="${releases_base%/}/core/${version}/herdr-core-${target}.tar.gz"

# If HOME was overridden in an isolated build wrapper without ARGO_BUILD_HOME,
# check the account's passwd homedir cache read-only before hitting the network.
if [ ! -f "$tarball" ] && [ -z "${ARGO_BUILD_HOME:-}" ] && command -v python3 >/dev/null 2>&1; then
	acct_home="$(python3 -c 'import os, pwd; print(pwd.getpwuid(os.getuid()).pw_dir)' 2>/dev/null || true)"
	if [ -n "$acct_home" ] && [ -f "$acct_home/.local/share/argo-build/downloads/$filename" ]; then
		if [ "$(sha256_of "$acct_home/.local/share/argo-build/downloads/$filename")" = "$expected_sha" ]; then
			mkdir -p "$downloads"
			cp "$acct_home/.local/share/argo-build/downloads/$filename" "$tarball.$$"
			mv -f "$tarball.$$" "$tarball"
		fi
	fi
fi

if [ ! -f "$tarball" ] || [ "$(sha256_of "$tarball")" != "$expected_sha" ]; then
	mkdir -p "$downloads"
	part="$tarball.part.$$"
	rm -f "$part"
	echo "==> download herdr-core ${version} (${target})" >&2
	curl --fail --location --retry 3 --retry-delay 2 --connect-timeout 30 --max-time 300 \
		-o "$part" "$url" || { rm -f "$part"; exit 1; }
	got_sha="$(sha256_of "$part")"
	if [ "$got_sha" != "$expected_sha" ]; then
		echo "herdr-core ${version} (${target}) SHA-256 mismatch: got ${got_sha}, want ${expected_sha}" >&2
		rm -f "$part"
		exit 1
	fi
	mv -f "$part" "$tarball"
fi

if [ "$(sha256_of "$tarball")" != "$expected_sha" ]; then
	echo "cached herdr-core archive SHA-256 mismatch: ${tarball}" >&2
	exit 1
fi

mkdir -p "$(dirname "$out")"
cp "$tarball" "$out"

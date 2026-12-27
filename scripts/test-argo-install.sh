#!/bin/sh
# Run the packaged installer with synthetic binaries, curl, PATH and HOME.
set -eu

scripts=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/argo-install-test.XXXXXXXX")
trap 'rm -rf -- "$work"' 0
download_dir="$work/download tmp"
mkdir -p "$work/bin" "$work/scripts" "$download_dir"
for tool in cat chmod cp ln mkdir mktemp rm sha256sum stat tr; do
    ln -s "$(command -v "$tool")" "$work/bin/$tool"
done

cat > "$work/bin/uname" <<'EOF'
#!/bin/sh
case "$1" in
    -s) printf '%s\n' "$OS" ;;
    -m) printf '%s\n' "$MACHINE" ;;
    *) exit 90 ;;
esac
EOF

cat > "$work/bin/curl" <<'EOF'
#!/bin/sh
set -eu
[ "$1" = --disable ]
printf '%s' "${https_proxy-}" > "$WORK/proxy"
while [ "$#" -gt 1 ]; do
    case "$1" in
        --output) output=$2; shift 2 ;;
        --proto) [ "$2" = '=https' ]; proto=yes; shift 2 ;;
        --proto-redir) [ "$2" = '=https' ]; redir=yes; shift 2 ;;
        --fail) fail=yes; shift ;;
        --location) follow=yes; shift ;;
        --disable|--silent|--show-error) shift ;;
        *) exit 91 ;;
    esac
done
[ "$proto/$redir/$fail/$follow" = yes/yes/yes/yes ]
printf '%s\n' "$1" > "$WORK/url"
[ "$(stat -c '%a' "${output%/*}")" = 700 ]
asset=${1##*/}
case "$DOWNLOAD" in
    interrupted) printf 'partial download\n' > "$output"; exit 18 ;;
    missing) printf 'HTTP 404\n' >&2; exit 22 ;;
    swapped) asset=argo-linux-arm64 ;;
    concurrent) ln -s "$WORK/installed" "$HOME/.local/bin/loomd" ;;
esac
cat "$WORK/release/$asset" > "$output"
if [ "$DOWNLOAD" = corrupt ]; then
    printf '# corrupt\n' >> "$output"
fi
EOF

cat > "$work/fixture" <<'EOF'
#!/bin/sh
set -eu
link=$HOME/.local/bin/argo
case "$1" in
    setup)
        [ -z "${https_proxy-}" ] || exit 97
        printf '%s\n' "$@" > "$WORK/install-args"
        [ "$(stat -c '%a' "$0")" = 700 ]
        [ "$INSTALL_STATUS" = 0 ] || exit "$INSTALL_STATUS"
        mkdir -p "$XDG_DATA_HOME/loom/bin/release" "$HOME/.local/bin"
        cp "$0" "$XDG_DATA_HOME/loom/bin/release/argo"
        ln -s "$XDG_DATA_HOME/loom/bin/release/argo" "$link"
        printf '<%s>\n' "$@" > "$WORK/setup-args"
        printf '%s\n' "$link" > "$WORK/service-exe"
        exit "$SETUP_STATUS"
        ;;
    version) printf 'fixture %s\n' '@ARCH@' ;;
    *) exit 93 ;;
esac
EOF
cat > "$work/scripts/build-argo.sh" <<'EOF'
#!/bin/sh
set -eu
sed "s/@ARCH@/$GOARCH/g" "$WORK/fixture" > "$1"
EOF
cat > "$work/installed" <<'EOF'
#!/bin/sh
printf 'invoked\n' > "$WORK/installed-run"
EOF
chmod +x "$work/bin/curl" "$work/bin/uname" "$work/scripts/build-argo.sh" "$work/installed"

# Exercise the actual release renderer. A swapped SHA or mismatched token must fail.
cp "$scripts/build-linux-release.sh" "$scripts/argo-install.sh.in" "$work/scripts/"
WORK="$work" "$work/scripts/build-linux-release.sh" "$work/release" v1.0.90 5247 0123456789abcdef0123456789abcdef01234567

fail() {
    printf '%s failed, %s\n' "$test_case" "$*" >&2
    cat "$work/stderr" >&2
    exit 1
}

run_installer() {
    test_case=$1
    expected_status=$2
    shift 2
    rm -f "$work/url" "$work/install-args" "$work/setup-args" "$work/installed-run" "$work/service-exe"
    status=0
    env -i PATH="$work/bin" HOME="$work/home" XDG_DATA_HOME="$work/data" TMPDIR="$download_dir" WORK="$work" \
        OS="$os" MACHINE="$machine" DOWNLOAD="$download" INSTALL_STATUS="$install_status" SETUP_STATUS="$setup_status" \
        "$work/release/argo-install.sh" "$@" > "$work/stdout" 2> "$work/stderr" || status=$?
    [ "$status" -eq "$expected_status" ] || fail "expected exit $expected_status, got $status"
    [ -z "$(ls -A "$download_dir")" ] || fail 'temporary directory was not cleaned'
    printf '%s (exit %s)\n' "$test_case" "$status"
}

assert_no_install() {
    [ ! -e "$work/install-args" ] || fail 'install ran'
    [ ! -e "$work/setup-args" ] || fail 'setup ran'
    [ ! -e "$work/installed-run" ] || fail 'installed binary ran'
}

assert_no_download() {
    assert_no_install
    [ ! -e "$work/url" ] || fail 'download was attempted'
}

assert_persistent() {
    [ "$(head -1 "$work/install-args")" = setup ] || fail 'unexpected install arguments'
    exe=$(cat "$work/service-exe")
    [ "$exe" = "$work/home/.local/bin/argo" ] || fail 'setup ran from the wrong path'
    [ "$(env -i HOME="$work/home" "$exe" version)" = "fixture $1" ] || fail 'service executable did not survive cleanup'
    run_installer 'repeat install' 1
    assert_no_download
    rm -f "$exe" "$work/data/loom/bin/release/argo"
}

os=Linux machine=x86_64 download=ok install_status=0 setup_status=0
run_installer 'offline help' 0 --help
grep -Fq -- '--binary' "$work/stdout" || fail 'missing installer help'
if grep -Fq -- '--vscode-tarball' "$work/stdout"; then
    fail 'help advertises the retired editor tarball'
fi
assert_no_download
run_installer 'retired editor tarball' 2 --vscode-tarball 'offline files/editor.tar.gz'
assert_no_download
run_installer 'missing proxy' 2 --host example --proxy
assert_no_download
run_installer 'proxy for download and service' 0 --host 'one machine' --proxy=https://proxy.example:3128
[ "$(cat "$work/proxy")" = https://proxy.example:3128 ] || fail 'proxy missing from initial download'
[ "$(cat "$work/setup-args")" = "$(printf '<%s>\n' setup --host 'one machine' --proxy https://proxy.example:3128)" ] || fail 'proxy not forwarded'
assert_persistent amd64
run_installer 'amd64 setup with arguments' 0 --rg-tarball 'offline files/rg.tar.gz' --host '' --confirm-terminals "$work/*"
url_base=https://github.com/xiayuqin152/argo/releases/download/v1.0.90
[ "$(cat "$work/url")" = "$url_base/argo-linux-amd64" ] || fail 'incorrect amd64 release URL'
printf '<%s>\n' setup --rg-tarball 'offline files/rg.tar.gz' --host '' --confirm-terminals "$work/*" > "$work/expected"
cmp -s "$work/expected" "$work/setup-args" || fail 'setup arguments changed'
assert_persistent amd64

cp "$work/release/argo-linux-amd64" "$work/offline binary"
run_installer 'offline binary' 0 --binary "$work/offline binary" --transport tailcat --host agent.local
[ ! -e "$work/url" ] || fail 'downloaded despite local asset'
[ "$(cat "$work/setup-args")" = "$(printf '<%s>\n' setup --transport tailcat --host agent.local)" ] || fail 'offline setup arguments changed'
assert_persistent amd64
run_installer 'offline binary after other options' 0 --transport tailcat --binary="$work/offline binary" --host '' --rg-tarball 'offline dir/*'
[ ! -e "$work/url" ] || fail 'downloaded despite reordered offline arguments'
[ "$(cat "$work/setup-args")" = "$(printf '<%s>\n' setup --transport tailcat --host '' --rg-tarball 'offline dir/*')" ] || fail 'lost reordered setup arguments'
assert_persistent amd64
run_installer 'duplicate offline binary' 2 --binary "$work/offline binary" --binary "$work/offline binary"
assert_no_download
run_installer 'missing offline binary' 2 --binary
assert_no_download
run_installer 'wrong offline architecture' 1 --binary "$work/release/argo-linux-arm64"
assert_no_download

machine=aarch64
run_installer 'arm64 setup' 0
[ "$(cat "$work/url")" = "$url_base/argo-linux-arm64" ] || fail 'incorrect arm64 release URL'
[ "$(cat "$work/setup-args")" = '<setup>' ] || fail 'unexpected setup arguments'
assert_persistent arm64

os=Darwin
run_installer 'unsupported OS' 1
grep -Fq 'Darwin' "$work/stderr" || fail 'missing OS diagnostic'
assert_no_download

os=Linux machine=riscv64
run_installer 'unsupported architecture' 1
grep -Fq 'riscv64' "$work/stderr" || fail 'missing architecture diagnostic'
assert_no_download

machine=amd64 download=interrupted
run_installer 'interrupted transfer' 18
assert_no_install

download=missing
run_installer 'HTTP failure' 22
grep -Fq 'HTTP 404' "$work/stderr" || fail 'lost curl diagnostic'
assert_no_install

for download in corrupt swapped; do
    run_installer "$download release" 1
    grep -Fq 'SHA256' "$work/stderr" || fail 'missing checksum diagnostic'
    assert_no_install
done

download=ok
for tool in sha256sum chmod; do
    mv "$work/bin/$tool" "$work/bin/$tool.real"
    printf '#!/bin/sh\nexit 43\n' > "$work/bin/$tool"
    chmod 755 "$work/bin/$tool"
    run_installer "$tool failure" 43
    assert_no_install
    mv "$work/bin/$tool.real" "$work/bin/$tool"
done

install_status=37
run_installer 'install failure' 37
[ "$(head -1 "$work/install-args")" = setup ] || fail 'install was not invoked'
[ ! -e "$work/setup-args" ] || fail 'setup ran after failed install'

# Keep support for uppercase checksums as well as the packager's lowercase ones.
arm64=$(sha256sum < "$work/release/argo-linux-arm64")
upper=$(printf '%s' "${arm64%% *}" | tr 'abcdef' 'ABCDEF')
sed -i "s/${arm64%% *}/$upper/g" "$work/release/argo-install.sh"
machine=arm64 install_status=0 setup_status=42
run_installer 'setup failure' 42
[ "$(cat "$work/setup-args")" = '<setup>' ] || fail 'setup was not invoked'
grep -Fq '~/.local/bin/argo setup' "$work/stderr" || fail 'missing setup retry guidance'
assert_persistent arm64
setup_status=0

ln -s "$work/installed" "$work/bin/argo"
run_installer 'installed help' 0 -h
assert_no_download
run_installer 'Argo on PATH' 1
grep -Fq 'argo update' "$work/stderr" || fail 'missing update guidance'
grep -Fq 'update --check --binary ./argo-linux-amd64' "$work/stderr" || fail 'missing migration preflight'
# On a stopped host, checking the default link can approve a downgrade of
# the custom install. Explain --link before the first preflight example.
sed '/update --check --binary/q' "$work/stderr" | grep -Fq -- '--link' ||
    fail 'missing --link guidance before migration preflight'
grep -Fq './argo-linux-amd64 install' "$work/stderr" || fail 'missing migration fallback'
assert_no_download
rm "$work/bin/argo"

ln -s "$work/installed" "$work/home/.local/bin/argo"
run_installer 'default Argo outside PATH' 1
grep -Fq 'argo update' "$work/stderr" || fail 'missing update guidance'
assert_no_download
rm "$work/home/.local/bin/argo"

# Losing the public link must not turn a versioned install into a fresh machine.
old="$work/data/loom/bin/v1.0.9-abcd1234"
mkdir -p "$old"
for name in argo loomd; do
    cp "$work/installed" "$old/$name"
    run_installer "unlinked $name in XDG_DATA_HOME" 1
    assert_no_download
    cmp -s "$work/installed" "$old/$name" || fail 'stored binary changed'
    rm "$old/$name"
done

ln -s "$work/missing" "$work/home/.local/bin/argo"
run_installer 'dangling Argo installation link' 1
assert_no_download
[ -L "$work/home/.local/bin/argo" ] || fail 'installation link was removed'
rm "$work/home/.local/bin/argo"

download=concurrent
run_installer 'legacy loomd installed during download' 1
assert_no_install
[ -L "$work/home/.local/bin/loomd" ] || fail 'lost concurrent installation'

download=ok
run_installer 'legacy loomd' 1
grep -Fq 'loomd' "$work/stderr" || fail 'missing legacy diagnostic'
grep -Fq './argo-linux-arm64 install' "$work/stderr" || fail 'missing migration guidance'
assert_no_download

printf 'Argo installer tests passed\n'

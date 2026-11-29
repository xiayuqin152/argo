#!/usr/bin/env bash
# sandbox.sh DIR [--seed-live] -- CMD [ARGS...]
#
# Runs CMD as the current user inside private user + PID + network + mount
# namespaces, so a test can neither see nor signal the user's live Argo
# processes, nor bind/dial their ports, nor write their install/state:
#
#   - PID namespace: host PIDs are invisible; kill(<live pid>) is ESRCH.
#     PID 1 is sandbox-init.py, which reaps orphans like a normal init.
#   - network namespace: only loopback; 3430/6779/... are free and private;
#     abstract unix sockets are private. No outside network.
#   - ~/.local/share/loom, ~/.local/state/loom, ~/.config/loom are replaced by
#     DIR/share, DIR/state, DIR/config (bind mounts). The live control.sock /
#     ptyd-v1.sock are therefore not reachable through these paths.
#   - ~/.local/bin, ~/.claude, ~/.codex, ~/.gemini are overlays: their content
#     stays readable (rg, transcripts, ...); any write (replacing the loomd
#     symlink, a resumed CLI appending to a session, hook settings) lands in
#     DIR/ovl/<name>/upper and never reaches the real directory.
#
# --seed-live copies the live tree once into DIR (regular files and
# directories only: no sockets, FIFOs or devices), for upgrade rehearsals
# against the user's real data. The live tree is only read.
#
# Everything else (/tmp, the repo, the Go cache) is shared as usual.
# Overlay work dirs end up mode 000; clean up with
#   chmod -R u+rwx DIR && rm -rf DIR
set -euo pipefail
script_dir=$(cd "$(dirname "$0")" && pwd -P)
dir=${1:?usage: sandbox.sh DIR [--seed-live] -- CMD...}
shift
seed=0
if [[ ${1:-} == --seed-live ]]; then seed=1; shift; fi
[[ ${1:-} == -- ]] && shift
(($#)) || { echo "sandbox.sh: missing command" >&2; exit 2; }
mkdir -p "$dir"
dir=$(cd "$dir" && pwd -P)
source_home=$HOME
mkdir -p "$dir/share" "$dir/state" "$dir/config"
mkdir -p -m 700 "$dir/run" "$dir/hc-run" "$dir/hc-state" "$dir/hc-share" "$dir/hc-config"

# Locate host herdr-core before scrubbing HC_*/HERDR_* and copy into $dir/seed/herdr-core.
hc_src=""
if [[ -n "${LOOM_TEST_HERDR_CORE:-}" && -x "${LOOM_TEST_HERDR_CORE}" ]]; then
  hc_src="${LOOM_TEST_HERDR_CORE}"
elif command -v herdr-core >/dev/null 2>&1; then
  hc_src="$(command -v herdr-core)"
elif [[ -x "$source_home/.local/bin/herdr-core" ]]; then
  hc_src="$source_home/.local/bin/herdr-core"
fi
if [[ -n "$hc_src" ]]; then
  mkdir -p -m 700 "$dir/seed"
  cp "$hc_src" "$dir/seed/herdr-core"
  chmod 755 "$dir/seed/herdr-core"
  export ARGO_HERDR_CORE_SEED="$dir/seed/herdr-core"
  export LOOM_TEST_HERDR_CORE="$dir/seed/herdr-core"
else
  case "$(uname -m)" in
    x86_64|amd64) hc_arch="x86_64" ;;
    aarch64|arm64) hc_arch="aarch64" ;;
    *) hc_arch="" ;;
  esac
  hc_tarball="${ARGO_BUILD_HOME:-$source_home/.local/share/argo-build}/downloads/herdr-core-0.1.22-linux-${hc_arch}.tar.gz"
  if [[ -n "$hc_arch" && -f "$hc_tarball" ]]; then
    mkdir -p -m 700 "$dir/seed"
    tar -xzf "$hc_tarball" -C "$dir/seed" herdr-core
    chmod 755 "$dir/seed/herdr-core"
    export ARGO_HERDR_CORE_SEED="$dir/seed/herdr-core"
    export LOOM_TEST_HERDR_CORE="$dir/seed/herdr-core"
  fi
fi

while IFS='=' read -r _k _; do
  case "$_k" in
    HC_*|HERDR_*|DBUS_SESSION_BUS_ADDRESS) unset "$_k" ;;
  esac
done < <(env)
export XDG_RUNTIME_DIR="$dir/run"
export HC_LAUNCHD_DIRECT=1
if (( ${#dir} + 8 <= 70 )); then
  export ARGO_HC_SOCKET="$dir/hc.sock"
else
  mkdir -p -m 700 "$dir/s"
  if (( ${#dir} + 10 <= 70 )); then
    export ARGO_HC_SOCKET="$dir/s/hc.sock"
  else
    hc_short_dir="$(mktemp -d /tmp/ahc-XXXXXX)"
    chmod 700 "$hc_short_dir"
    export ARGO_HC_SOCKET="$hc_short_dir/hc.sock"
  fi
fi
for n in bin claude codex gemini; do mkdir -p "$dir/ovl/$n/upper" "$dir/ovl/$n/work"; done
if ((seed)) && [[ ! -e $dir/.seeded ]]; then
  for pair in "share:$source_home/.local/share/loom" "state:$source_home/.local/state/loom" "config:$source_home/.config/loom"; do
    src=${pair#*:}
    [[ -d $src ]] || continue
    # Directories and regular files/symlinks only; sockets etc. are skipped.
    (cd "$src" && find . \( -type d -o -type f -o -type l \) -print0 |
      cpio -0 -pdm --quiet "$dir/${pair%%:*}")
  done
  touch "$dir/.seeded"
fi
uid=$(id -u) gid=$(id -g)
exec unshare -Urpfnm --mount-proc bash -c '
set -euo pipefail
sandbox_dir=$1 source_home=$2 uid=$3 gid=$4 sandbox_init=$5
shift 5
ip link set lo up
for pair in "share:$source_home/.local/share/loom" "state:$source_home/.local/state/loom" "config:$source_home/.config/loom"; do
  tgt=${pair#*:}
  [ -d "$tgt" ] || { echo "sandbox.sh: protected directory is missing: $tgt" >&2; exit 2; }
  mount --bind "$sandbox_dir/${pair%%:*}" "$tgt"
done
for pair in "hc-run:/run/user/$uid/herdr-core" "hc-state:$source_home/.local/state/herdr-core" "hc-share:$source_home/.local/share/herdr-core" "hc-config:$source_home/.config/herdr-core"; do
  tgt=${pair#*:}
  if [ -d "$tgt" ]; then
    mount --bind "$sandbox_dir/${pair%%:*}" "$tgt"
  fi
done
for pair in "bin:$source_home/.local/bin" "claude:$source_home/.claude" "codex:$source_home/.codex" "gemini:$source_home/.gemini"; do
  tgt=${pair#*:} n=${pair%%:*}
  [ -d "$tgt" ] || { echo "sandbox.sh: protected directory is missing: $tgt" >&2; exit 2; }
  mount -t overlay overlay -o "lowerdir=$tgt,upperdir=$sandbox_dir/ovl/$n/upper,workdir=$sandbox_dir/ovl/$n/work" "$tgt"
done
exec unshare -U --map-user="$uid" --map-group="$gid" python3 "$sandbox_init" "$@"
' sandbox-mount "$dir" "$source_home" "$uid" "$gid" "$script_dir/sandbox-init.py" "$@"

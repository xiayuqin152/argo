#!/usr/bin/env bash
# Snapshot/check the live version store, state/config layout, link and daemon
# identities. State/config contents are runtime data, so only their directory
# entries are compared; version binaries are hashed. No fixed PIDs or baseline.
# Usage: live-guard.sh snapshot FILE | live-guard.sh check FILE
set -euo pipefail
exec python3 - "$@" <<'PY'
import difflib
import hashlib
import json
import os
from pathlib import Path
import sys

def entries(directory):
    if not directory.exists():
        return None
    return [{"name": p.name, "kind": "link" if p.is_symlink() else "directory" if p.is_dir() else "file",
             **({"target": os.readlink(p)} if p.is_symlink() else {})}
            for p in sorted(directory.iterdir())]

def fingerprint():
    user_home = Path.home()
    data = Path(os.environ.get("XDG_DATA_HOME", user_home / ".local/share")) / "loom"
    state = Path(os.environ.get("XDG_STATE_HOME", user_home / ".local/state")) / "loom"
    config = Path(os.environ.get("XDG_CONFIG_HOME", user_home / ".config")) / "loom"
    # argo is the link and binary name now; loomd is what Argo 1.0.9 installed,
    # and a live machine still has it until its upgrade retires it.
    links = {name: user_home / ".local/bin" / name for name in ("argo", "loomd")}
    binaries = {}
    for p in sorted(list((data / "bin").glob("*/argo")) + list((data / "bin").glob("*/loomd"))):
        if p.is_file():
            with p.open("rb") as f:
                digest = hashlib.sha256()
                for block in iter(lambda: f.read(1 << 20), b""):
                    digest.update(block)
                binaries[str(p)] = digest.hexdigest()
    processes = {}
    for record in [state / "loomd.pid", state / "supervise/supervisor.pid", state / "ptyd-v1-terminals.json"]:
        if not record.exists():
            continue
        raw = record.read_text()
        pid = json.loads(raw).get("pid") if record.suffix == ".json" else int(raw.split()[0])
        proc = Path(f"/proc/{pid}")
        if pid and proc.exists():
            processes[str(pid)] = {"exe": os.readlink(proc / "exe"), "start": (proc / "stat").read_text().rsplit(") ", 1)[1].split()[19]}
    return {"home": str(user_home), "install": entries(data), "versions": entries(data / "bin"),
            "binaries": binaries, "state": entries(state), "config": entries(config),
            "links": {name: os.readlink(link) if link.is_symlink() else None for name, link in links.items()},
            "linkTargetExists": {name: link.exists() for name, link in links.items()}, "processes": processes}

if len(sys.argv) != 3 or sys.argv[1] not in ("snapshot", "check"):
    sys.exit("usage: live-guard.sh snapshot FILE | live-guard.sh check FILE")
target = Path(sys.argv[2])
actual = json.dumps(fingerprint(), indent=2, sort_keys=True) + "\n"
if sys.argv[1] == "snapshot":
    with target.open("w") as f:
        os.fchmod(f.fileno(), 0o600)
        f.write(actual)
    print(f"live-guard: snapshot saved to {target}")
else:
    expected = target.read_text()
    if expected != actual:
        sys.stdout.writelines(difflib.unified_diff(expected.splitlines(True), actual.splitlines(True), fromfile="snapshot", tofile="current"))
        sys.exit("live-guard: CHANGED")
    print("live-guard: unchanged")
PY

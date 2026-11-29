#!/usr/bin/python3
"""Interactive CLI fixture; run only in a test-owned tmux and HOME."""
import json
import os
from pathlib import Path
import select
import sys
import termios
import tty

engine, sid, transcript, control, rawlog, pidfile = sys.argv[1:]
pid_ready = Path(pidfile + ".ready")
pid_ready.write_text(str(os.getpid()))
os.replace(pid_ready, pidfile)
# Keep the native descriptor open: Codex binding must use actual process
# evidence rather than the fixture's directory or display title.
native = open(transcript, "a")
tty.setraw(sys.stdin.fileno())
draft = b""
incoming = b""
mode = ""


def draw(current):
    marker = "❯" if engine == "claude" else "›"
    if current == "dialog" or current == "dialog-after-paste" and draft:
        text = "\x1b[2J\x1b[HDo you want to allow this?\r\n❯ 1. Yes\r\n  2. No\r\nEnter to confirm · Esc to cancel\x1b[2;3H"
    elif current == "busy":
        text = f"\x1b[2J\x1b[Hesc to interrupt\r\n{marker} \x1b[2;3H"
    else:
        shown = {
            "draft": "已有草稿", "draft-home": "已有草稿",
            "multiline-home": "第一行草稿\n第二行草稿",
            "blank-first-home": "\n第二行草稿",
            "placeholder": "Ask Codex to do anything",
        }.get(current, draft.decode(errors="replace"))
        lines = shown.split("\n")
        text = "\x1b[2J\x1b[HPrivate CLI\r\n" + marker + " " + "\r\n  ".join(lines)
        if current.endswith("-home") or current == "placeholder":
            text += "\x1b[2;3H"
        if current == "unknown":
            text = "\x1b[2J\x1b[HUnknown input view"
    os.write(1, text.encode())


while True:
    current = Path(control).read_text().strip() if Path(control).exists() else "idle"
    if current != mode:
        mode = current
        if mode.startswith("run:"):
            import subprocess
            with open(control + ".result", "w") as result:
                subprocess.run(["/bin/bash", "-c", mode[4:]], stdout=result, stderr=result)
        draw(mode)
    if not select.select([sys.stdin], [], [], .02)[0]:
        continue
    data = os.read(0, 65536)
    if not data:
        break
    with open(rawlog, "ab", buffering=0) as log:
        log.write(data)
    incoming += data
    if incoming.startswith(b"\x1b[200~") and b"\x1b[201~" not in incoming:
        continue
    if incoming.startswith(b"\x1b[200~"):
        pasted, _, rest = incoming[6:].partition(b"\x1b[201~")
        draft += pasted
        incoming = rest
        if mode.startswith("registry-after-paste-"):
            registry = Path(os.environ["HOME"]) / ".claude" / "sessions" / (str(os.getpid()) + ".json")
            record = json.loads(registry.read_text())
            record["status"] = mode.removeprefix("registry-after-paste-")
            import time
            record["statusUpdatedAt"] = int(time.time() * 1000)
            registry.write_text(json.dumps(record))
    if b"\r" in incoming:
        draft = b""
        incoming = b""
    elif incoming == b"\x03":
        draft = b""
        incoming = b""
    elif incoming:
        draft += incoming
        incoming = b""
    draw(mode)

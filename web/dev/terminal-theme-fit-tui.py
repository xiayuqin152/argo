#!/usr/bin/env python3
"""OSC colour probe and full-height TUI for e2e-terminal-theme-fit.mjs."""
import json
import os
import re
import select
import signal
import sys
import time
import tty
import unicodedata
from pathlib import Path

BASE = Path(sys.argv[1])
BASE.mkdir(parents=True, exist_ok=True)
QUERY = b"\x1b]10;?\x1b\\\x1b]11;?\x1b\\\x1b]12;?\x1b\\\x1b]4;0;?\x1b\\\x1b]4;1;?\x1b\\"
REPLY = re.compile(rb"\x1b\](10|11|12|4);(.*?)(\x07|\x1b\\)", re.S)
pending = b""
commands = []
colors = {}
current_replies = None
query_started = None
resized = False


def append(name, record):
    with (BASE / name).open("a") as f:
        f.write(json.dumps(record, ensure_ascii=False) + "\n")


def size():
    s = os.get_terminal_size(1)
    return s.columns, s.lines


def record_size():
    cols, rows = size()
    append("sizes.jsonl", {"cols": cols, "rows": rows})


def rgb(value):
    try:
        kind, body = value.split(":", 1)
        if kind.lower() not in ("rgb", "rgba"):
            return None
        parts = body.split("/")
        if len(parts) not in (3, 4) or any(not 1 <= len(p) <= 4 for p in parts):
            return None
        channels = [int(p, 16) * 255 // ((1 << (4 * len(p))) - 1) for p in parts[:3]]
        return "#" + "".join(f"{c:02x}" for c in channels)
    except (ValueError, TypeError):
        return None


def take_reply(slot, body):
    global current_replies
    text = body.decode("ascii", "replace")
    index = None
    value = text
    if slot == "4":
        index, sep, value = text.partition(";")
        if not sep:
            return
    key = slot + (";" + index if index is not None else "")
    item = {"slot": slot, "index": index, "value": value, "hex": rgb(value),
            "at_ms": round((time.monotonic() - query_started) * 1000, 3) if query_started is not None else None}
    colors[key] = item
    append("replies.jsonl", item)
    if current_replies is not None:
        current_replies[key] = item


def pump(timeout):
    global pending
    ready, _, _ = select.select([0], [], [], timeout)
    if not ready:
        return
    data = os.read(0, 4096)
    if not data:
        commands.append("x")
        return
    with (BASE / "input.bin").open("ab") as f:
        f.write(data)
    pending += data
    while True:
        match = REPLY.search(pending)
        if not match:
            break
        commands.extend(pending[:match.start()].decode("ascii", "ignore"))
        take_reply(match.group(1).decode(), match.group(2))
        pending = pending[match.end():]
    # Keep only a possible incomplete OSC response. Other bytes are commands.
    start = pending.rfind(b"\x1b]")
    if start >= 0:
        commands.extend(pending[:start].decode("ascii", "ignore"))
        pending = pending[start:]
    else:
        commands.extend(pending.decode("ascii", "ignore"))
        pending = b""


def query():
    global current_replies, query_started
    current_replies = {}
    query_started = time.monotonic()
    os.write(1, QUERY)
    deadline = query_started + 0.5
    expected = {"10", "11", "12", "4;0", "4;1"}
    while time.monotonic() < deadline and not expected.issubset(current_replies):
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            break
        pump(min(0.02, remaining))
    record = {"seq": len(list(BASE.glob("query-*.json"))) + 1,
              "timed_out": not expected.issubset(current_replies),
              "duration_ms": round((time.monotonic() - query_started) * 1000, 3),
              "replies": current_replies,
              "composer_bg": composer_bg()}
    (BASE / f"query-{record['seq']:04d}.json").write_text(json.dumps(record, ensure_ascii=False, indent=2))
    append("queries.jsonl", record)
    current_replies = None


def composer_bg():
    item = colors.get("11")
    if not item or not item.get("hex"):
        return None
    bg = tuple(int(item["hex"][i:i + 2], 16) for i in (1, 3, 5))
    light = 0.299 * bg[0] + 0.587 * bg[1] + 0.114 * bg[2] > 128
    top, alpha = ((0, 0, 0), 0.04) if light else ((255, 255, 255), 0.12)
    # This is Codex's style.rs user_message_bg_rgb: integer truncation per channel.
    mixed = [int(top[i] * alpha + bg[i] * (1 - alpha)) for i in range(3)]
    return "#" + "".join(f"{c:02x}" for c in mixed)


def draw():
    cols, rows = size()
    out = ["\x1b[H\x1b[2J", "OSC THEME FIT · real PTY · " + time.strftime("%H:%M:%S")]
    bg = colors.get("11", {}).get("hex", "unavailable")
    fg = colors.get("10", {}).get("hex", "unavailable")
    out += [f"\x1b[3;1HBG {bg} · FG {fg} · composer {composer_bg()}"]
    # A real full-width ruler: the screenshot checks both the first and last
    # cell, so a short line cannot hide behind grid/padding measurements.
    out += [f"\x1b[4;1H\x1b[38;2;240;160;60m" + "─" * cols + "\x1b[0m"]
    # A second ruler made from coloured cells avoids glyph-fallback advances:
    # unlike box-drawing text, every space uses the terminal's measured mono font.
    out += [f"\x1b[5;1H\x1b[48;2;240;160;60m" + " " * cols + "\x1b[0m"]
    composer_row = max(2, rows - 3)
    status_row = max(2, rows - 2)
    if composer_bg():
        r, g, b = (int(composer_bg()[i:i + 2], 16) for i in (1, 3, 5))
        out += [f"\x1b[{composer_row};1H\x1b[48;2;{r};{g};{b};38;2;232;232;232m› Ask Codex to do anything" + " " * max(1, cols - 29) + "\x1b[0m"]
    out += [f"\x1b[{status_row};1HGPT fake · Context 11% used · ⚠ 1 warning · f2 to view"]
    label = " LAST ROW 完整可见 · gpy ⚠ f2 to view "
    label_width = sum(2 if unicodedata.east_asian_width(c) in ("W", "F") else 1 for c in label)
    out += [f"\x1b[{rows};1H\x1b[?7l\x1b[48;2;50;90;180;38;2;255;255;255m" + label + " " * max(1, cols - label_width) + "\x1b[0m\x1b[?7h"]
    os.write(1, "".join(out).encode())
    (BASE / "state.json").write_text(json.dumps({"cols": cols, "rows": rows, "colors": colors, "composer_bg": composer_bg()}, ensure_ascii=False, indent=2))


def winch(*_):
    global resized
    resized = True
    record_size()


signal.signal(signal.SIGWINCH, winch)
tty.setraw(0)
os.write(1, b"\x1b[?1049h\x1b[?25l")
record_size()
query()
draw()
(BASE / "ready").touch()
try:
    while True:
        pump(0.05)
        if resized:
            resized = False
            draw()
        while commands:
            command = commands.pop(0)
            if command == "q":
                query()
                draw()
            elif command == "r":
                draw()
            elif command == "x":
                raise SystemExit
finally:
    os.write(1, b"\x1b[0m\x1b[?25h\x1b[?1049l")

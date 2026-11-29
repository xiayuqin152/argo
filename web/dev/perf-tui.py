#!/usr/bin/env python3
"""Stand-in for the redraw pattern of Claude Code / Codex TUIs (Ink style).

Every frame erases the dynamic region with relative cursor moves, then
redraws it with truecolor / 256-colour SGR (spinner, box, token counters);
every few frames a block of streamed text scrolls above it. Defaults give
about 20 frames/s of 12 lines (~250 lines/s) plus scrolling text.

  PERF_TUI_FPS=20 PERF_TUI_REGION=12 PERF_TUI_STREAM_EVERY=4 PERF_TUI_STREAM_LINES=3 perf-tui.py
"""
import os, signal, sys, time

fps = float(os.environ.get('PERF_TUI_FPS', '20'))
region = int(os.environ.get('PERF_TUI_REGION', '12'))
every = int(os.environ.get('PERF_TUI_STREAM_EVERY', '4'))
lines = int(os.environ.get('PERF_TUI_STREAM_LINES', '3'))
out = sys.stdout.buffer
stop = False
signal.signal(signal.SIGTERM, lambda *_: globals().__setitem__('stop', True))
signal.signal(signal.SIGWINCH, lambda *_: None)

SPIN = '✻✽✶✳·'
WORDS = 'build review deploy latency retry cache config rollback timeout upstream parse index shard 修复 渲染 终端 性能'.split()

def width():
    try:
        return max(40, os.get_terminal_size(1).columns)
    except OSError:
        return 120

def frame(n, first):
    w = width()
    parts = []
    if not first:
        parts.append('\x1b[2K\r' + '\x1b[1A\x1b[2K' * (region - 1))
    if n % every == 0:
        for k in range(lines):
            txt = ' '.join(WORDS[(n * 7 + k * 3 + j) % len(WORDS)] for j in range(14))
            parts.append(f'\x1b[38;5;{40 + (n + k) % 180}m●\x1b[0m {txt[: w - 4]}\r\n')
    r, g, b = (n * 5) % 256, (n * 3 + 80) % 256, 200
    body = []
    body.append(f'\x1b[38;2;{r};{g};{b}m{SPIN[n % 5]} Pondering… ({n // int(fps) }s · ↑ {1.0 + n / 90:.1f}k tokens · esc to interrupt)\x1b[0m')
    body.append('\x1b[2m╭' + '─' * (w - 2) + '╮\x1b[0m')
    for k in range(region - 4):
        cell = f'\x1b[48;5;{236 + k % 3}m\x1b[38;5;{250 - k}m {WORDS[(n + k) % len(WORDS)]} {n * (k + 1) % 9973:>6} \x1b[0m'
        body.append('\x1b[2m│\x1b[0m' + cell + '\x1b[K')
    body.append('\x1b[2m╰' + '─' * (w - 2) + '╯\x1b[0m')
    body.append('\x1b[2m  ? for shortcuts\x1b[0m')
    parts.append('\r\n'.join(body))
    return ''.join(parts).encode()

n = 0
nxt = time.monotonic()
while not stop:
    out.write(frame(n, n == 0)); out.flush()
    n += 1
    nxt += 1.0 / fps
    d = nxt - time.monotonic()
    if d > 0:
        time.sleep(d)
    else:
        nxt = time.monotonic()

#!/usr/bin/env python3
"""Private SIGWINCH-aware fixture for the terminal geometry e2e.

It never talks to a model. On start and on every SIGWINCH it appends the size
the kernel reports to sizes.jsonl and draws a ruler exactly as wide as the
PTY, so the test can compare pane pixels, xterm.cols, PTY winsize and what the
process actually observed.
"""
import json
import os
import signal
import sys
import time
import tty

base = sys.argv[1]
os.makedirs(base, exist_ok=True)


def size(log='sizes.jsonl'):
    s = os.get_terminal_size(1)
    with open(os.path.join(base, log), 'a') as f:
        f.write(json.dumps({'cols': s.columns, 'rows': s.lines,
                            'pid': os.getpid(), 't': time.time()}) + '\n')
    return s


def draw(tag):
    s = size()
    line = tag + ' ' + ('#' * max(1, s.columns - len(tag) - 1))
    os.write(1, ('\r\n' + line + '\r\n').encode())


def winch(*_):
    draw('WINCH')


signal.signal(signal.SIGWINCH, winch)
tty.setraw(0)
draw('START')
open(os.path.join(base, 'ready'), 'w').close()
while True:
    b = os.read(0, 4096)
    if b:
        # The size recorded with the input is the grid in effect when the
        # bytes arrived. A resize sent after the key would show the old grid
        # here, which is exactly the ordering this fixture guards.
        s = os.get_terminal_size(1)
        with open(os.path.join(base, 'inputs.jsonl'), 'a') as f:
            f.write(json.dumps({'cols': s.columns, 'rows': s.lines,
                                'data': b.hex(), 't': time.time()}) + '\n')
        line = 'INPUT ' + ('#' * max(1, s.columns - 6))
        os.write(1, ('\r\n' + line + '\r\n').encode())

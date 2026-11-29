# Fixture TUI for e2e-terminal-audit.mjs: paints a grid once in the alternate
# screen, then only updates single cells (like vim/htop), and repaints the whole
# grid on SIGWINCH. Writes <dir>/done when the updates are out. No model calls.
import os, random, signal, sys, time

d = sys.argv[1]
w = sys.stdout.write
grid = {}

def paint():
    w('\x1b[2J')
    for r in range(1, 31):
        w('\x1b[%d;1H' % r + ('ROW%02d ' % r))
        w(''.join(grid.get((r, c), '#') for c in range(7, 67)))
    sys.stdout.flush()

signal.signal(signal.SIGWINCH, lambda *_: paint())
w('\x1b[?1049h')
paint()
while not os.path.exists(os.path.join(d, 'go')):
    time.sleep(0.05)
random.seed(1)
sent = 0
while sent < 1400000:
    r, c, ch = random.randint(1, 30), random.randint(8, 66), random.choice('abcdefghij')
    grid[(r, c)] = ch
    s = '\x1b[%d;%dH%s' % (r, c, ch)
    w(s)
    sent += len(s)
    if sent % 20000 < 20:
        sys.stdout.flush()
        time.sleep(0.002)
sys.stdout.flush()
open(os.path.join(d, 'done'), 'w').write('1')
while True:
    time.sleep(1)

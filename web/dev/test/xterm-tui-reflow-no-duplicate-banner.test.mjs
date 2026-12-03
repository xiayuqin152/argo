import test from 'node:test';
import assert from 'node:assert/strict';
import { Terminal } from '../../vendor/xterm/xterm.mjs';

const write = (term, data) => new Promise((resolve) => term.write(data, resolve));

// Simulates Claude Code v2.1.x (Ink) SIGWINCH full-viewport repaint:
// cursor home + erase every visible row + cursor home + header banner + active UI.
function tuiRepaintFrame(cols, rows, turnLabel) {
  let out = '\x1b[?2026h\x1b[H';
  for (let i = 0; i < rows; i++) out += '\x1b[2K' + (i + 1 < rows ? '\x1b[1B' : '');
  out += '\x1b[H';
  if (cols >= 80) {
    out += ' ▐▛███▛█   Claude Code v2.1.332\r\n';
    out += '▝▜██████▀  Example Agent Model with xhigh effort · API Usage Billing\r\n';
    out += ' ▝▝   ▝▝   /home/user/workspace\r\n';
  } else {
    out += '           Claude Code v2.1.332\r\n';
    out += ' ▐▛███▛█   Example Agent Model with xhigh effort\r\n';
    out += '▝▜██████▀  API Usage Billing\r\n';
    out += ' ▝▝   ▝▝   /home/user/workspace\r\n';
  }
  out += `\r\n● ${turnLabel}\r\n\r\n`;
  out += '─'.repeat(cols) + '\r\n';
  out += '❯ \r\n';
  out += '─'.repeat(cols) + '\r\n';
  out += '  CLI Example Agent Model | CTX 44%/558k\r\n';
  // Move cursor back up to prompt row (just like Claude Code leaves 30+ blank rows below)
  out += '\x1b[2A\x1b[?2026l';
  return out;
}

test('TUI narrow/widen resize cycles with populated scrollback keep viewport pinned and never stamp duplicate banners into scrollback', async () => {
  const rows = 48;
  const term = new Terminal({ cols: 54, rows, scrollback: 5000, allowProposedApi: true });
  try {
    // Seed 80 lines of earlier session scrollback before resize cycles begin.
    let seed = '';
    for (let i = 0; i < 80; i++) {
      seed += `History ${String(i).padStart(3, '0')}: Thought for 26s, called argo_browser (ctrl+o to expand)\r\n`;
    }
    await write(term, seed);

    // Exact width sequence observed in live session: 54 -> 102 -> 71 -> 94 -> 74 -> 110 -> 68.
    const sequence = [102, 71, 94, 74, 110, 68];
    for (let step = 0; step < sequence.length; step++) {
      const cols = sequence[step];
      term.resize(cols, rows);
      const b = term.buffer.active;
      assert.equal(b.length, b.baseY + rows, `buffer length invariant after resize to ${cols}`);
      await write(term, tuiRepaintFrame(cols, rows, `Thinking step ${step} (ctrl+o to expand)`));
    }

    const b = term.buffer.active;
    let banners = 0;
    const allLines = [];
    for (let y = 0; y < b.length; y++) {
      const text = b.getLine(y)?.translateToString(true) || '';
      allLines.push(text);
      if (text.includes('Claude Code v2.1.332')) banners++;
    }
    assert.equal(banners, 1, `expected exactly 1 Claude Code banner after 6 resizes, got ${banners}:\n${allLines.slice(Math.max(0, b.baseY - 12), b.baseY + 12).join('\n')}`);
    assert.ok(allLines[b.baseY].includes('Claude Code v2.1.332'), 'single banner sits cleanly at top of active viewport');
    // Verify scrollback line right above baseY was NOT corrupted by a stray banner or wiped on widen.
    assert.ok(!allLines[b.baseY - 1].includes('Claude Code'), 'scrollback above baseY contains no orphaned banner');
    assert.ok(!allLines[b.baseY - 1].includes('API Usage Billing'), 'scrollback above baseY contains no partial banner');
  } finally {
    term.dispose();
  }
});

test('xterm accepts compact lineHeight values down to 0.8 for macOS SF Mono density and rejects values below 0.8', () => {
  const term = new Terminal({ cols: 80, rows: 24, lineHeight: 0.9 });
  try {
    assert.equal(term.options.lineHeight, 0.9);
    term.options.lineHeight = 0.8;
    assert.equal(term.options.lineHeight, 0.8);
    assert.throws(() => { term.options.lineHeight = 0.7; }, /cannot be less than 0\.8/);
  } finally {
    term.dispose();
  }
});

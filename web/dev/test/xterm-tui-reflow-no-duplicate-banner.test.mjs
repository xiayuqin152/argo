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

test('_reflowSmaller preserves cursor-line skip guard and non-negative buffer.y when lines below cursor wrap and grow ybase', async () => {
  // Deferred long cursor line above a long footer line with no trailing blanks (ybase grows on narrow resize).
  {
    const term = new Terminal({ cols: 80, rows: 6, scrollback: 100, allowProposedApi: true });
    try {
      const seed = Array.from({ length: 12 }, (_, i) => `hist-${i}`).join('\r\n');
      await write(term, seed + '\r\n');
      // Viewport rows: row 0 = header, row 1 = long cursor line (deferred), rows 2..5 = long lines below cursor (no blanks).
      const cursorText = 'CURSOR_LINE_' + 'A'.repeat(58); // 70 chars > 30
      const footerText = 'FOOTER_LINE_' + 'B'.repeat(58); // 70 chars -> wraps into 3 rows (+2 growth)
      await write(term, '\x1b[HHEADER\r\n' + cursorText + '\r\n' + 'mid1\r\nmid2\r\nmid3\r\n' + footerText);
      // Position cursor on row 1 (0-indexed viewport y=1), col 70 (on the long deferred line).
      await write(term, '\x1b[2;71H');
      const b = term.buffer.active;
      const baseBefore = b.baseY;
      assert.ok(baseBefore > 0);
      assert.equal(b.cursorY, 1);

      // Resize narrower 80 -> 30: footer line wraps (+2 rows), pushing ybase up by 2 -> old cursor row scrolls into scrollback!
      term.resize(30, 6);
      assert.ok(b.cursorY >= 0 && b.cursorY < 6, `buffer.y must be clamped to [0, rows-1], got ${b.cursorY}`);
      assert.ok(b.cursorX >= 0 && b.cursorX < 30, `buffer.x must be clamped to [0, cols-1], got ${b.cursorX}`);
      assert.equal(b.length, b.baseY + 6, 'buffer length invariant');

      // Verify cursorText was NOT duplicated and its scrollback rows were flushed/repacked to 30 cols immediately.
      const lines = [];
      for (let y = 0; y < b.length; y++) {
        const line = b.getLine(y);
        assert.equal(line.length, 30, `row ${y} must be repacked to 30 cols after scrollback flush`);
        lines.push(line.translateToString(true));
      }
      const joined = lines.join('');
      const occurrences = joined.split('CURSOR_LINE_').length - 1;
      assert.equal(occurrences, 1, `cursor text must appear once without duplication, got ${occurrences}`);
    } finally {
      term.dispose();
    }
  }

  // Non-deferred short cursor line above a long footer line stays anchored when ybase grows by 1.
  {
    const term = new Terminal({ cols: 80, rows: 6, scrollback: 100, allowProposedApi: true });
    try {
      const seed = Array.from({ length: 10 }, (_, i) => `hist-${i}`).join('\r\n');
      await write(term, seed + '\r\n');
      const footer = 'F'.repeat(55); // wraps to 2 rows (+1) at 30 cols
      await write(term, '\x1b[Hrow0\r\nrow1\r\nPROMPT>\r\nrow3\r\nrow4\r\n' + footer);
      // Cursor on short line "PROMPT>" (row 2, col 7 -> NOT deferred by prepareResize).
      await write(term, '\x1b[3;8H');
      const b = term.buffer.active;
      assert.equal(b.cursorY, 2);
      assert.equal(b.getLine(b.baseY + b.cursorY).translateToString(true), 'PROMPT>');

      term.resize(30, 6);
      assert.ok(b.cursorY >= 0 && b.cursorY < 6, `buffer.y in range, got ${b.cursorY}`);
      assert.equal(b.getLine(b.baseY + b.cursorY).translateToString(true), 'PROMPT>',
        'non-deferred short cursor line stays anchored after footer growth raises ybase');
    } finally {
      term.dispose();
    }
  }

  // Deferred long cursor line stays in viewport when footer growth raises ybase by 1 (y=2 -> y=1) with no duplication.
  {
    const term = new Terminal({ cols: 80, rows: 6, scrollback: 100, allowProposedApi: true });
    try {
      const seed = Array.from({ length: 10 }, (_, i) => `hist-${i}`).join('\r\n');
      await write(term, seed + '\r\n');
      const cursorText = 'DEFERRED_PROMPT_' + 'X'.repeat(40); // 56 chars > 30
      const footer = 'Z'.repeat(55); // wraps to 2 rows (+1) at 30 cols
      await write(term, '\x1b[Hrow0\r\nrow1\r\n' + cursorText + '\r\nrow3\r\nrow4\r\n' + footer);
      await write(term, '\x1b[3;57H');
      const b = term.buffer.active;
      assert.equal(b.cursorY, 2);

      term.resize(30, 6);
      assert.equal(b.cursorY, 1, 'deferred cursor line shifts from y=2 to y=1 as ybase grows by 1');
      // Now flush deferred via LF and verify cursorText appears exactly once.
      await write(term, '\r\n');
      const all = [];
      for (let y = 0; y < b.length; y++) all.push(b.getLine(y).translateToString(true));
      const joined = all.join('');
      assert.equal(joined.split('DEFERRED_PROMPT_').length - 1, 1, 'deferred cursor text must never duplicate');
    } finally {
      term.dispose();
    }
  }
});

test('flushDeferred consumes trailing unwrapped no-bg blank rows when oldBase > 0, keeping TUI banners pinned and savedY clamped', async () => {
  const rows = 24;
  const term = new Terminal({ cols: 100, rows, scrollback: 500, allowProposedApi: true });
  try {
    // Seed scrollback so oldBase > 0.
    let seed = '';
    for (let i = 0; i < 40; i++) seed += `earlier line ${i}\r\n`;
    await write(term, seed);

    // Draw TUI viewport with banner on row 0, a LONG prompt on cursor row 4 (> new width 50), and 15+ blank rows below.
    const longPrompt = '❯ ' + 'word '.repeat(18); // 92 cols > 50
    await write(term,
      '\x1b[H' +
      Array.from({ length: rows }, (_, i) => '\x1b[2K' + (i + 1 < rows ? '\x1b[1B' : '')).join('') +
      '\x1b[H' +
      'BANNER_TOP Claude Code v2.1.332\r\n' +
      'BANNER_SUB Example Agent Model\r\n' +
      '\r\n' +
      '─'.repeat(100) + '\r\n' +
      longPrompt + '\r\n' +
      '─'.repeat(100) + '\r\n' +
      // Save cursor on the very bottom blank row (to also test savedY clamping after trailing blank pop), then move cursor back to longPrompt row.
      `\x1b[${rows};1H\x1b7\x1b[5;93H`,
    );

    const b = term.buffer.active;
    const baseBefore = b.baseY;
    assert.ok(baseBefore > 0, 'scrollback exists (oldBase > 0)');
    assert.equal(b.getLine(baseBefore).translateToString(true), 'BANNER_TOP Claude Code v2.1.332');

    // Narrow 100 -> 50: longPrompt is on cursor row so it is deferred in prepareResize.
    term.resize(50, rows);
    assert.equal(b.baseY, baseBefore, 'ybase stayed pinned during resize');

    // Printing a character flushes the deferred cursor row (grows from 1 row to 2 rows in viewport).
    // flushDeferred must consume 1 trailing blank row so ybase does NOT increment and push BANNER_TOP into scrollback!
    await write(term, '!');
    assert.equal(b.baseY, baseBefore, 'ybase must remain pinned after flushDeferred grows viewport cursor line');
    assert.equal(b.getLine(baseBefore).translateToString(true), 'BANNER_TOP Claude Code v2.1.332',
      'top banner remains inside active viewport instead of being pushed into scrollback');
    assert.equal(b.length, b.baseY + rows, 'buffer length invariant preserved');
    assert.ok(term._core.buffer.savedY >= 0 && term._core.buffer.savedY < b.length,
      `savedY must be clamped within [0, lines.length - 1], got ${term._core.buffer.savedY}`);

    // Now simulate SIGWINCH full-viewport repaint -> only 1 banner in entire buffer.
    await write(term, tuiRepaintFrame(50, rows, 'After deferred flush'));
    let banners = 0;
    for (let y = 0; y < b.length; y++) {
      if (b.getLine(y)?.translateToString(true).includes('Claude Code v2.1.332')) banners++;
    }
    assert.equal(banners, 1, `expected exactly 1 banner after deferred flush + repaint, got ${banners}`);
  } finally {
    term.dispose();
  }
});

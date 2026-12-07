// Real vendored xterm buffer/markers/decorations; no browser, server or user text.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { TermMask } from '../../js/termmask.js';
import { api } from '../../js/api.js';
import { loadDecorationXterm, decorationHarness } from './support/xterm-decoration-harness.mjs';

const shown = mask => Array.from(mask.decos, d => [d.marker.line, d.options.x, d.options.width])
  .sort((a, b) => a[0] - b[0]);
const flush = () => new Promise(setImmediate);

function fixture(t, options = {}) {
  const previousWindow = globalThis.window;
  globalThis.window = { loomNative: { presentation: true } };
  t.mock.timers.enable({ apis: ['setTimeout'] });
  // xterm omits the delay; MockTimers otherwise queues a NaN timestamp that
  // can sit behind mask's future timer. Match Node's default 1 ms explicitly.
  const setTimer = globalThis.setTimeout;
  const timer = t.mock.method(globalThis, 'setTimeout', (fn, ms = 1, ...args) => setTimer(fn, ms, ...args));
  const term = new Terminal({ cols: 40, rows: 4, scrollback: 8, allowProposedApi: true, ...options });
  const mask = new TermMask({ term });
  // Execute the production resize hook, including remote/sync resize handling.
  const pane = { term, mask, syncing: false, remoteResize: false, sent: 0,
    sendResize() { this.sent++; } };
  const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
  const start = source.indexOf('    this.term.onResize(');
  const end = source.indexOf('    this.term.registerLinkProvider(', start);
  assert.ok(start >= 0 && end > start);
  new Function(source.slice(start, end)).call(pane);
  // Same synchronous hooks as TerminalPane; a second parsed listener observes
  // the covers before delayed scan or a later render can run.
  const parsed = term.onWriteParsed(() => mask.output());
  const buffer = term.buffer.onBufferChange(() => mask.restart());
  t.after(() => {
    parsed.dispose(); buffer.dispose(); mask.dispose(); term.dispose();
    timer.mock.restore();
    if (previousWindow === undefined) delete globalThis.window;
    else globalThis.window = previousWindow;
  });
  const write = async text => {
    const complete = new Promise(resolve => term.write(text, resolve));
    t.mock.timers.tick(1); // xterm's omitted timeout delay defaults to 1 ms.
    await complete;
  };
  return { term, mask, write, pane };
}

test('real parsed write covers synchronously, preserves an answer and covers changed text immediately', async t => {
  const { term, mask, write } = fixture(t);
  const register = t.mock.method(term, 'registerDecoration');
  let answer, asks = 0;
  t.mock.method(api, 'redactSpans', lines => {
    asks++;
    return new Promise(resolve => { answer = () => resolve({ spans: lines.map(l => l.startsWith('TOKEN=') ? [[6, 14]] : []) }); });
  });
  const frames = [];
  const observation = term.onWriteParsed(() => frames.push({ covers: shown(mask), asks }));
  t.after(() => observation.dispose());
  await write('TOKEN=abcd1234');
  assert.deepEqual(frames, [{ covers: [[0, 0, 14]], asks: 0 }], 'covered within onWriteParsed before the scan timer');
  const rough = Array.from(mask.decos);
  for (let n = 0; n < 12; n++) mask.output();
  assert.equal(register.mock.callCount(), 1, 'unchanged output creates no decorations');
  assert.deepEqual(Array.from(mask.decos), rough);
  t.mock.timers.tick(120);
  assert.equal(asks, 1);
  answer();
  await flush();
  assert.deepEqual(shown(mask), [[0, 6, 8]], 'the server answer keeps its exact cell range');
  const precise = Array.from(mask.decos);
  for (let n = 0; n < 12; n++) mask.output();
  assert.equal(register.mock.callCount(), 2, 'unchanged precise covers also create nothing');
  assert.deepEqual(Array.from(mask.decos), precise);
  await write('\rTOKEN=zxyw9876');
  assert.deepEqual(frames.at(-1), { covers: [[0, 0, 14]], asks: 1 }, 'new sensitive text is covered in the same parsed callback');
  assert.ok(precise.every(d => d.marker.isDisposed));
  assert.equal(register.mock.callCount(), 3);
});

test('wrapped matching uses both marker boundaries and stops at the first matching cover', async t => {
  const { term, mask, write } = fixture(t, { cols: 10, rows: 5 });
  t.mock.method(api, 'redactSpans', () => assert.fail('scan timer has not run'));
  await write('ok\r\nTOKEN=abcd1234');
  const line = mask.touched(term, Infinity).lines.find(l => l.y === 1);
  assert.equal(line.at.at(-1).y, 2);
  mask.clear();
  mask.cover(term, line, [[10, 14]], 0); // A precise cover on the last wrapped row.
  const inside = Array.from(mask.decos)[0];
  mask.cover(term, line, [[0, 1]], -1); // Identical text, marker above the group.
  mask.cover(term, line, [[0, 1]], 2); // Identical text, marker below the group.
  assert.deepEqual(shown(mask), [[0, 0, 1], [2, 0, 4], [3, 0, 1]]);
  let visits = 0;
  const iterate = mask.covers.bind(mask);
  mask.covers = function* (...args) {
    for (const d of iterate(...args)) { visits++; yield d; }
  };
  try {
    mask.output();
    assert.equal(visits, 1, 'the covers after a match are neither copied nor visited');
  } finally {
    delete mask.covers;
  }
  assert.equal(mask.decos.size, 3);
  inside.dispose();
  mask.output();
  assert.deepEqual(shown(mask), [[0, 0, 1], [1, 0, 10], [2, 0, 4], [3, 0, 1]], 'outside markers cannot suppress a new whole-line cover');
});

test('real marker trim, alternate buffer, restart and disposal release covers and pending work', async t => {
  const { term, mask, write } = fixture(t);
  t.mock.method(api, 'redactSpans', () => new Promise(() => {}));
  await write('TOKEN=abcd1234');
  const first = Array.from(mask.decos)[0];
  const removed = t.mock.fn();
  first.onDispose(removed);
  await write('\r\n' + 'ok\r\n'.repeat(16));
  assert.equal(term.buffer.active.length, term.rows + term.options.scrollback);
  assert.equal(first.marker.isDisposed, true);
  assert.equal(removed.mock.callCount(), 1);
  assert.equal(mask.decos.size, 0, 'xterm trim removes the cover from the live Set');
  await write('TOKEN=abcd1234');
  assert.equal(mask.decos.size, 1, 'a trimmed match cannot hide a later credential');
  const normal = Array.from(mask.decos);
  await write('\x1b[?1049h\x1b[HTOKEN=abcd1234');
  assert.equal(term.buffer.active.type, 'alternate');
  assert.ok(normal.every(d => d.marker.isDisposed));
  assert.deepEqual(shown(mask), [[0, 0, 14]]);
  const alternate = Array.from(mask.decos);
  mask.restart();
  assert.ok(alternate.every(d => d.marker.isDisposed));
  assert.deepEqual(shown(mask), [[0, 0, 14]], 'restart restores synchronous coverage');
  const final = Array.from(mask.decos);
  mask.dispose();
  assert.ok(final.every(d => d.marker.isDisposed));
  assert.equal(mask.decos.size, 0);
  assert.equal(mask.timer, 0);
  assert.equal(mask.retry, 0);
  globalThis.window.loomNative.presentation = false;
  mask.output();
  assert.equal(mask.decos.size, 0);
  assert.equal(mask.timer, 0);
});

for (const stage of ['normal', 'alternate', 'renderer-after-alternate']) {
  test(`presentation covers render in ${stage} while ordinary marks keep their buffer`, async t => {
    const { term, mask, write } = fixture(t);
    t.mock.method(api, 'redactSpans', () => new Promise(() => {}));
    const marker = term.registerMarker(0);
    const ordinary = term.registerDecoration({ marker });
    t.after(() => { ordinary.dispose(); marker.dispose(); });
    const { DecorationRenderer } = await loadDecorationXterm();
    let render;
    if (stage !== 'renderer-after-alternate') render = decorationHarness(DecorationRenderer, term);
    await write((stage === 'normal' ? '' : '\x1b[?1049h\x1b[H') + 'TOKEN=abcd1234');
    render ||= decorationHarness(DecorationRenderer, term);
    t.after(() => render.dispose());
    render.flush(); render.refresh();
    const cover = [...mask.decos][0];
    assert.equal(cover.element.style.display, 'block');
    assert.equal(cover.element.textContent, '•'.repeat(14));
    assert.equal(ordinary.element.style.display, stage === 'normal' ? 'block' : 'none');
    render.renderService.dimensions.css.cell = { width: 12, height: 20 };
    render.renderService.onDimensionsChange.fire(); render.flush();
    assert.equal(cover.element.style.width, '168px');
    assert.equal(cover.element.style.height, '20px');
    assert.equal(cover.element.style.top, '0px');
    if (stage !== 'normal') {
      await write('\x1b[?1049l'); render.refresh();
      assert.equal(cover.marker.isDisposed, true, 'changing buffers releases the alternate cover');
      assert.equal(ordinary.element.style.display, 'block');
    }
  });
}

test('production resize rebuilds precise masks before drawing and drops pre-resize answers', async t => {
  const { term, mask, write, pane } = fixture(t);
  const { DecorationRenderer } = await loadDecorationXterm();
  const render = decorationHarness(DecorationRenderer, term);
  t.after(() => render.dispose());
  const requests = [];
  t.mock.method(api, 'redactSpans', lines => new Promise(resolve => requests.push(() => resolve({
    spans: lines.map(line => {
      const at = line.indexOf('TOKEN=abcd1234');
      return at < 0 ? [] : [[at + 6, at + 14]];
    }),
  }))));
  await write(' '.repeat(30) + 'TOKEN=abcd1234\r\nsafe');
  t.mock.timers.tick(120); requests.shift()(); await flush();
  assert.deepEqual(shown(mask), [[0, 36, 4], [1, 0, 4]]);
  // Leave a reply based on the old grid in flight.
  mask.done = 0;
  const staleScan = mask.scan();
  const stale = requests.shift();
  pane.remoteResize = true;
  term.resize(80, 4);
  render.flush(); render.refresh();
  assert.equal(pane.sent, 0, 'remote resize still refreshes covers without echoing PTY geometry');
  assert.equal(term.buffer.active.getLine(0).translateToString(true), ' '.repeat(30) + 'TOKEN=abcd1234');
  const covers = [...mask.decos];
  const covered = x => covers.some(d => d.element?.style.display === 'block' && d.marker.line === 0 &&
    x >= d.options.x && x < d.options.x + d.options.width);
  assert.ok(Array.from({ length: 8 }, (_, i) => 36 + i).every(covered), 'all secret cells covered synchronously after grow');
  assert.ok(covers.every(d => d.rough));
  stale(); await staleScan;
  assert.deepEqual([...mask.decos], covers, 'stale narrow-grid answer cannot replace current coverage');
  t.mock.timers.tick(1); requests.shift()(); await flush();
  assert.deepEqual(shown(mask), [[0, 36, 8]]);
  pane.remoteResize = false; pane.syncing = true;
  term.resize(40, 4);
  assert.equal(pane.sent, 0);
  assert.deepEqual(shown(mask), [[0, 0, 40], [1, 0, 4]]);
  t.mock.timers.tick(1); requests.shift()(); await flush();
  assert.deepEqual(shown(mask), [[0, 36, 4], [1, 0, 4]]);
});

test('multi-batch scan (>500 lines) tracks per-batch delta across mid-scan scrollback trims', async t => {
  const { term, mask, write } = fixture(t, { cols: 40, rows: 10, scrollback: 750 });
  const totalCap = 760; // rows + scrollback
  const requests = [];
  t.mock.method(api, 'redactSpans', lines => new Promise(resolve => {
    requests.push(() => resolve({
      spans: lines.map(line => {
        const at = line.indexOf('TOKEN=');
        return at < 0 ? [] : [[at + 6, at + 14]];
      }),
    }));
  }));
  // Fill scrollback to exact capacity with secrets in batch 1 (row 150) and batch 2 (row 650).
  const initialLines = Array.from({ length: totalCap }, (_, i) =>
    i === 150 ? 'TOKEN=aaaa1111' : i === 650 ? 'TOKEN=bbbb2222' : `line-${i}`);
  // Suppress synchronous auto-scan during initial fill so we control scan start precisely.
  globalThis.window.loomNative.presentation = false;
  await write(initialLines.join('\r\n'));
  assert.equal(term.buffer.active.length, totalCap);
  globalThis.window.loomNative.presentation = true;
  mask.done = 100; // anchor at row 100; 660 lines to scan -> 2 batches (500 + 160)
  const scanning = mask.scan();
  assert.equal(requests.length, 1, 'first batch of 500 lines sent');
  // Mid-batch-1 trim: push 15 new lines so scrollback trims 15 lines off the top (shift = -15).
  await write('\r\n' + Array.from({ length: 15 }, (_, i) => `trim1-${i}`).join('\r\n'));
  requests.shift()();
  await flush();
  assert.equal(requests.length, 1, 'batch 1 verified without rescan and batch 2 started');
  // Mid-batch-2 trim: push 10 more lines so scrollback trims 10 more lines (shift = -25, delta = -10).
  await write('\r\n' + Array.from({ length: 10 }, (_, i) => `trim2-${i}`).join('\r\n'));
  requests.shift()();
  await scanning;
  assert.equal(requests.length, 0, 'both batches completed without mismatch rescan');
  // Secret 1 moved from 150 -> 125; secret 2 moved from 650 -> 625.
  assert.deepEqual(shown(mask), [[125, 6, 8], [625, 6, 8]]);
  assert.equal(mask.done, totalCap - 25);
});

test('rough() caches clean lines and immediately invalidates on carriage-return secret overwrite', async t => {
  const { term, mask, write } = fixture(t);
  t.mock.method(api, 'redactSpans', () => new Promise(() => {}));
  await write('status: building...');
  const row0 = term.buffer.active.getLine(0);
  const key = row0._line ?? row0;
  assert.equal(mask.decos.size, 0, 'clean line is not covered');
  assert.equal(mask.cleanLine.get(key), row0.translateToString(false, 0, term.cols), 'clean line recorded in cleanLine cache');
  const readLinesSpy = t.mock.method(mask, 'readLines');
  for (let i = 0; i < 5; i++) mask.output();
  assert.equal(readLinesSpy.mock.callCount(), 0, 'cached clean line skips cell extraction');
  // Overwrite the same physical row in place with a secret via CR.
  await write('\rTOKEN=abcd1234     ');
  assert.deepEqual(shown(mask), [[0, 0, 14]], 'CR overwrite invalidates cleanLine cache and covers synchronously');
  mask.clear();
  assert.equal(mask.cleanLine.has(key), false, 'clear() resets cleanLine WeakMap');
});

test('standalone zero-width combining mark at column 0 keeps exact secret column alignment', async t => {
  const { term, mask, write } = fixture(t);
  const requests = [];
  t.mock.method(api, 'redactSpans', lines => new Promise(resolve => requests.push(() => resolve({
    spans: lines.map(line => {
      const at = line.indexOf('TOKEN=abcd1234');
      return at < 0 ? [] : [[at + 6, at + 14]];
    }),
  }))));
  await write('́TOKEN=abcd1234');
  t.mock.timers.tick(120);
  requests.shift()();
  await flush();
  // Column 0 holds standalone combining mark '́', 'TOKEN=' is columns 1..6, secret 'abcd1234' is columns 7..14.
  assert.deepEqual(shown(mask), [[0, 7, 8]]);
});

test('multi-batch scan commits done progressively and preserves unchanged prefix on spinner mismatch instead of resetting to 0', async t => {
  const { term, mask, write } = fixture(t, { cols: 40, rows: 10, scrollback: 750 });
  const totalCap = 760;
  const requests = [];
  t.mock.method(api, 'redactSpans', lines => new Promise(resolve => {
    requests.push({
      count: lines.length,
      answer() {
        resolve({
          spans: lines.map(line => {
            const at = line.indexOf('TOKEN=');
            return at < 0 ? [] : [[at + 6, at + 14]];
          }),
        });
      },
    });
  }));
  // Secrets in batch 1 (row 100) and batch 2 (row 650); spinner on final row (row 759).
  const initialLines = Array.from({ length: totalCap }, (_, i) =>
    i === 100 ? 'TOKEN=aaaa1111' : i === 650 ? 'TOKEN=bbbb2222' : i === totalCap - 1 ? 'spinner-1' : `line-${i}`);
  globalThis.window.loomNative.presentation = false;
  await write(initialLines.join('\r\n'));
  assert.equal(term.buffer.active.length, totalCap);
  globalThis.window.loomNative.presentation = true;

  mask.done = 0;
  const scanning = mask.scan();
  assert.equal(requests.length, 1);
  assert.equal(requests[0].count, 500, 'batch 1 covers rows 0..499');

  // Complete batch 1 -> done commits progressively to 500 and batch 2 starts.
  requests.shift().answer();
  await flush();
  assert.equal(mask.done, 500, 'batch 1 commits mask.done progressively to 500');
  assert.equal(requests.length, 1);
  assert.equal(requests[0].count, 260, 'batch 2 covers rows 500..759');

  // While batch 2 is in flight, the bottom spinner updates in place via CR.
  await write('\rspinner-2');
  requests.shift().answer();
  await scanning;

  // Unchanged prefix before firstChangedY (row 759) got its spans applied (both secrets covered!)
  // and mask.done advanced to 759 instead of resetting to 0.
  assert.deepEqual(shown(mask), [[100, 6, 8], [650, 6, 8]]);
  assert.equal(mask.done, totalCap - 1, 'mask.done advances to firstChangedY instead of resetting to 0');

  // The rescheduled scan only scans the small viewport window around row 759, NOT rows 0..759!
  t.mock.timers.tick(120);
  assert.equal(requests.length, 1);
  assert.ok(requests[0].count <= 10, `rescheduled scan reads only viewport tail, got ${requests[0].count} lines`);
  requests.shift().answer();
  await flush();
  assert.equal(mask.done, totalCap);
  assert.deepEqual(shown(mask), [[100, 6, 8], [650, 6, 8]]);
});

test('partial batch mismatch across scrollback trim shifts done by delta and applies unchanged prefix', async t => {
  const { term, mask, write } = fixture(t, { cols: 40, rows: 10, scrollback: 750 });
  const totalCap = 760;
  const requests = [];
  t.mock.method(api, 'redactSpans', lines => new Promise(resolve => {
    requests.push(() => resolve({
      spans: lines.map(line => {
        const at = line.indexOf('TOKEN=');
        return at < 0 ? [] : [[at + 6, at + 14]];
      }),
    }));
  }));
  const initialLines = Array.from({ length: totalCap }, (_, i) =>
    i === 650 ? 'TOKEN=cccc3333' : i === totalCap - 1 ? 'spin-a' : `row-${i}`);
  globalThis.window.loomNative.presentation = false;
  await write(initialLines.join('\r\n'));
  globalThis.window.loomNative.presentation = true;

  mask.done = 500;
  const scanning = mask.scan();
  assert.equal(requests.length, 1);

  // Overwrite row 759 AND append 5 lines (trimming 5 lines off top -> delta = -5).
  // Old row 650 moved to 645 (unchanged); old row 759 moved to 754 (changed!).
  await write('\rspin-b\r\n' + Array.from({ length: 5 }, (_, i) => `tail-${i}`).join('\r\n'));
  requests.shift()();
  await scanning;

  // Row 645 (shifted from 650) was applied despite mismatch at 754; done landed at firstChangedY = 754.
  assert.deepEqual(shown(mask), [[645, 6, 8]]);
  assert.equal(mask.done, 754);
});

test('full-scrollback restart() completes multi-batch scan under continuous 1-line trims without 0ms livelock', async t => {
  const { term, mask, write } = fixture(t, { cols: 40, rows: 10, scrollback: 750 });
  const totalCap = 760;
  const requests = [];
  t.mock.method(api, 'redactSpans', lines => new Promise(resolve => {
    requests.push(() => resolve({
      spans: lines.map(line => {
        const at = line.indexOf('TOKEN=');
        return at < 0 ? [] : [[at + 6, at + 14]];
      }),
    }));
  }));
  const initialLines = Array.from({ length: totalCap }, (_, i) =>
    i === 100 ? 'TOKEN=aaaa1111' : i === 755 ? 'TOKEN=bbbb2222' : `row-${i}`);
  globalThis.window.loomNative.presentation = false;
  await write(initialLines.join('\r\n'));
  assert.equal(term.buffer.active.length, totalCap);
  globalThis.window.loomNative.presentation = true;

  // restart() starts a full scan from row 0 across 2 batches (500 + 260).
  mask.restart();
  t.mock.timers.tick(1);
  assert.equal(requests.length, 1, 'batch 1 starts from row 0');

  // 1-line trim during batch 1 drops row 0, which previously disposed the row-0 anchor and livelocked.
  await write('\r\ntrim-1');
  requests.shift()();
  await flush();
  assert.equal(requests.length, 1, 'batch 2 starts immediately without resetting to row 0');

  // Another 1-line trim during batch 2.
  await write('\r\ntrim-2');
  requests.shift()();
  await flush();

  // Both secrets (100 -> 98, 755 -> 753) received authoritative precise covers!
  assert.deepEqual(shown(mask), [[98, 6, 8], [753, 6, 8]]);
  assert.ok([...mask.decos].every(d => !d.rough));
  assert.equal(mask.done, totalCap - 2);
});

test('CSI L and DECSTBM viewport splices do not disturb scrollback-bottom anchor', async t => {
  const { term, mask, write } = fixture(t, { cols: 40, rows: 6, scrollback: 20 });
  const requests = [];
  t.mock.method(api, 'redactSpans', lines => new Promise(resolve => {
    requests.push(() => resolve({
      spans: lines.map(line => {
        const at = line.indexOf('TOKEN=');
        return at < 0 ? [] : [[at + 6, at + 14]];
      }),
    }));
  }));
  globalThis.window.loomNative.presentation = false;
  await write(Array.from({ length: 16 }, (_, i) => i === 5 ? 'TOKEN=aaaa1111' : `line-${i}`).join('\r\n'));
  globalThis.window.loomNative.presentation = true;
  const register = t.mock.method(term, 'registerMarker');
  mask.done = 0;
  const scanning = mask.scan();
  const anchor = register.mock.calls[0].result;
  const beforeLine = anchor.line;
  assert.equal(beforeLine, term.buffer.active.baseY - 1, 'anchor sits strictly above the active viewport');

  // Set scrolling region (DECSTBM rows 2..5) and insert a line (CSI L) inside the viewport.
  await write('\x1b[2;5r\x1b[2;1H\x1b[Lviewport-splice');
  assert.equal(anchor.isDisposed, false);
  assert.equal(anchor.line, beforeLine, 'viewport CSI L/DECSTBM leaves scrollback anchor intact');

  requests.shift()();
  await scanning;
  // Scrollback row 5 matched and received precise cover even though viewport changed.
  assert.deepEqual(shown(mask), [[5, 6, 8]]);
  assert.ok(mask.done >= term.buffer.active.baseY, 'scrollback prefix committed cleanly');
});

test('partially trimmed wrapped row-0 line triggers clean done=0 rescan without offset skew', async t => {
  const { term, mask, write } = fixture(t, { cols: 10, rows: 4, scrollback: 8 });
  const requests = [];
  t.mock.method(api, 'redactSpans', lines => new Promise(resolve => {
    requests.push(() => resolve({
      spans: lines.map(line => {
        const at = line.indexOf('TOKEN=');
        return at < 0 ? [] : [[at + 6, at + 14]];
      }),
    }));
  }));
  globalThis.window.loomNative.presentation = false;
  // Row 0..1: 2-row wrapped line containing secret; rows 2..11 fill buffer to cap (12).
  await write('xxTOKEN=aaaa1111\r\n' + Array.from({ length: 10 }, (_, i) => `r${i}`).join('\r\n'));
  assert.equal(term.buffer.active.length, 12);
  assert.equal(term.buffer.active.getLine(1).isWrapped, true);
  globalThis.window.loomNative.presentation = true;

  mask.done = 0;
  const scanning = mask.scan();
  assert.equal(requests.length, 1);

  // Trim exactly 1 row off top so row 0 is now the orphaned wrapped tail of the old row 0..1 logical line.
  await write('\r\ntail');
  assert.equal(term.buffer.active.getLine(0).isWrapped, true);

  requests.shift()();
  await scanning;
  // Partially trimmed row-0 failed byY.get(-1) -> no skewed spans applied, done reset to 0, rescheduled with SCAN_DELAY.
  assert.equal(mask.done, 0);
  assert.equal(mask.decos.size, 0);
  t.mock.timers.tick(10);
  assert.equal(requests.length, 0, 'rescan uses SCAN_DELAY');
  t.mock.timers.tick(120);
  assert.equal(requests.length, 1, 'clean rescan starts after SCAN_DELAY');
  requests.shift()();
  await flush();
  assert.equal(mask.done, term.buffer.active.length);
});

test('burst exceeding scrollback disposes anchor, resets done=0 with SCAN_DELAY, and preserves fail-closed RETRY_MS on error', async t => {
  const { term, mask, write } = fixture(t, { cols: 40, rows: 4, scrollback: 6 });
  const requests = [];
  t.mock.method(api, 'redactSpans', lines => new Promise((resolve, reject) => {
    requests.push({
      answer: () => resolve({
        spans: lines.map(line => {
          const at = line.indexOf('TOKEN=');
          return at < 0 ? [] : [[at + 6, at + 14]];
        }),
      }),
      fail: () => reject(new Error('loomd down')),
    });
  }));
  globalThis.window.loomNative.presentation = false;
  await write(Array.from({ length: 10 }, (_, i) => `init-${i}`).join('\r\n'));
  globalThis.window.loomNative.presentation = true;

  mask.done = 4;
  const scan1 = mask.scan();
  assert.equal(requests.length, 1);
  // Burst 10 new lines (> scrollback 6), disposing the scrollback-bottom anchor.
  await write('\r\n' + Array.from({ length: 10 }, (_, i) => i === 8 ? 'TOKEN=dddd4444' : `burst-${i}`).join('\r\n'));
  const pending1 = requests.shift();
  pending1.answer();
  await scan1;
  assert.equal(mask.done, 0, 'disposed anchor resets done to 0');
  t.mock.timers.tick(10);
  assert.equal(requests.length, 0, 'disposed anchor uses SCAN_DELAY rather than 0ms');
  t.mock.timers.tick(120);
  assert.equal(requests.length, 1, 'rescan fires after SCAN_DELAY');

  // Now fail while another >scrollback burst disposes the anchor: fail-closed whole-line cover + RETRY_MS.
  await write('\r\n' + Array.from({ length: 10 }, (_, i) => `fail-${i}`).join('\r\n'));
  requests.shift().fail();
  await flush();
  assert.equal(mask.done, 0);
  assert.ok(mask.retry !== 0, 'BG238-01 RETRY_MS backoff is armed when anchor disposed on failure');
  assert.ok(mask.decos.size >= term.buffer.active.length, 'fail-closed whole-line covers applied to all current lines');
});

import test from 'node:test';
import assert from 'node:assert/strict';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { Unicode11Addon } from '../../vendor/xterm/addon-unicode11.mjs';
import { SearchAddon as OriginalAddon } from '../../vendor/xterm/addon-search.mjs';
import { SearchAddon } from '../../js/termsrch-addon.js';
import { SearchBufferReader, readSearchBuffer, observeSearchSource } from '../../js/termsrch-reader.js';
import { SearchCancelled } from '../../js/termsrch-client.js';
import { NodeSearchWorker } from '../termsrch-worker-node.mjs';
import { stubSelection } from '../termsrch-selection-stub.mjs';

const theme = { matchBackground: '#ff0', activeMatchBackground: '#f00' };
const options = { decorations: theme };
const write = (term, ...chunks) => new Promise(resolve => {
  const off = term.onWriteParsed(() => { off.dispose(); resolve(); });
  for (const text of chunks) term.write(text);
});
function terminal(settings = {}) {
  const term = new Terminal({ allowProposedApi: true, cols: 10, rows: 4, scrollback: 6, ...settings });
  term.loadAddon(new Unicode11Addon()); term.unicode.activeVersion = '11';
  stubSelection(term);
  return term;
}
async function fixture(t, output, settings = {}) {
  const term = terminal(settings), workers = [];
  const addon = new SearchAddon({ workerFactory: () => { const w = new NodeSearchWorker(); workers.push(w); return w; } });
  term.loadAddon(addon);
  t.after(async () => {
    term.dispose(); await Promise.all(workers.map(w => w.exited));
    assert.ok(workers.every(w => w.terminated && Number.isInteger(w.exitCode)));
  });
  if (output) await write(term, output);
  return { term, addon, workers };
}
const hits = addon => addon._resultTracker.searchResults.map(({ row, col, size, term }) => ({ row, col, size, term }));

test('rapid navigation consumes both steps in all four direction combinations', async t => {
  for (const directions of [[1, 1], [-1, -1], [1, -1], [-1, 1]]) await t.test(directions.join(','), async t => {
    const input = 'hit\r\nhit\r\nhit\r\nhit';
    const f = await fixture(t, input);
    const oracleTerm = terminal(), oracle = new OriginalAddon(); oracleTerm.loadAddon(oracle);
    t.after(() => oracleTerm.dispose()); await write(oracleTerm, input);
    oracle.findNext('hit', options); await f.addon.findNext('hit', options);
    for (const d of directions) oracle[d > 0 ? 'findNext' : 'findPrevious']('hit', options);
    const results = await Promise.allSettled(directions.map(d => f.addon[d > 0 ? 'findNext' : 'findPrevious']('hit', options)));
    assert.deepEqual(results.map(r => r.status), ['fulfilled', 'fulfilled']);
    assert.deepEqual(f.term.getSelectionPosition(), oracleTerm.getSelectionPosition());
    assert.equal(f.workers.length, 1);
    assert.deepEqual(f.workers[0].requests.slice(1).map(r => [r.fullRows, r.patchRows]), [[0, 0], [0, 0]]);
  });
});

test('resize replaces both background and active segments and releases their markers', async t => {
  const f = await fixture(t, 'abcdefghijkl\r\nsecond\r\n');
  await f.addon.findNext('abcdefghijkl', options);
  const manager = f.addon._decorationManager;
  const old = manager._highlightDecorations.map(i => i.decoration);
  const oldActive = f.addon._resultTracker.selectedDecoration.decorations;
  assert.deepEqual(old.map(d => d.options.width), [10, 2]);
  f.term.resize(6, 4); await f.addon.findNext('abcdefghijkl', options);
  for (const decorations of [manager._highlightDecorations.map(i => i.decoration), f.addon._resultTracker.selectedDecoration.decorations]) {
    assert.deepEqual(decorations.map(d => [d.marker.line, d.options.x, d.options.width]), [[0, 0, 6], [1, 0, 6]]);
  }
  assert.ok([...old, ...oldActive].every(d => d.isDisposed && d.marker.isDisposed));
  assert.equal(f.workers[0].requests.at(-1).fullRows, f.term.buffer.active.length);
});

test('a moved interior marker cannot reuse a group with the same match and cols', async t => {
  const f = await fixture(t, 'abcdefghijkl\r\nsecond\r\n');
  await f.addon.findNext('abcdefghijkl', options);
  const old = f.addon._decorationManager._highlightDecorations.map(i => i.decoration);
  await write(f.term, '\x1b[2;1H\x1b[L\x1b[1;1Habcdefghijkl');
  await f.addon.findNext('abcdefghijkl', options);
  assert.deepEqual(f.addon._decorationManager._highlightDecorations.map(i => [i.decoration.marker.line, i.decoration.options.width]), [[0, 10], [1, 2]]);
  assert.ok(old.every(d => d.isDisposed && d.marker.isDisposed));
});

test('query/options/source/close/dispose cancel every old step and late reply, then recover', async t => {
  for (const mutation of ['query', 'options', 'output', 'resize', 'clear', 'reset', 'alternate', 'close', 'empty', 'dispose']) await t.test(mutation, async t => {
    const term = terminal(), workers = [];
    await write(term, 'hit');
    const addon = new SearchAddon({ workerFactory: () => {
      const w = { postMessage(data) { this.request = data; this.posts = (this.posts || 0) + 1; }, terminate() { this.terminated = true; } };
      workers.push(w); return w;
    } });
    term.loadAddon(addon); t.after(() => term.dispose());
    const old = [addon.findNext('hit', options), addon.findNext('hit', options), addon.findPrevious('hit', options)];
    const rejected = old.map(p => assert.rejects(p, SearchCancelled));
    const first = workers[0]; let fresh;
    if (mutation === 'query') fresh = addon.findNext('h', options);
    if (mutation === 'options') fresh = addon.findNext('hit', { ...options, caseSensitive: true });
    if (mutation === 'output') await write(term, '!');
    if (mutation === 'resize') term.resize(8, 4);
    if (mutation === 'clear') term.clear();
    if (mutation === 'reset') { term.reset(); await write(term, 'hit'); }
    if (mutation === 'alternate') await write(term, '\x1b[?1049h\x1b[Hhit');
    if (mutation === 'close') addon.clearDecorations();
    if (mutation === 'empty') await addon.findNext('', options);
    if (mutation === 'dispose') term.dispose();
    first.onmessage({ data: { id: first.request.id, result: { selected: { term: 'stale', row: 0, col: 0, size: 5 }, matches: [] } } });
    await Promise.all(rejected);
    assert.equal(first.terminated, true); assert.equal(first.posts, 1, 'old queue never starts another worker request');
    assert.notEqual(term.getSelection(), 'stale');
    if (mutation === 'dispose') {
      await assert.rejects(addon.findNext('hit', options), SearchCancelled);
    } else {
      fresh ||= addon.findNext('hit', options);
      const w = workers.at(-1), match = { term: 'hit', row: 0, col: 0, size: 3 };
      w.onmessage({ data: { id: w.request.id, result: { selected: match, matches: [match] } } });
      assert.equal(await fresh, true); assert.equal(term.getSelection(), 'hit');
      addon.clearDecorations();
      assert.equal(addon.reader, null); assert.equal(addon.navigationTail, null); assert.equal(addon.client.timer, null);
    }
  });
});

test('a timed out query rejects its queue without retrying on later output', async t => {
  const f = await fixture(t, 'a'.repeat(32) + '!', { cols: 40 });
  await f.addon.findNext('a', options); f.addon.client.deadline = 100;
  const slow = [f.addon.findNext('^(a+)+$', { ...options, regex: true }), f.addon.findPrevious('^(a+)+$', { ...options, regex: true })];
  await Promise.all(slow.map(p => assert.rejects(p, /超时/)));
  await f.workers[0].exited;
  assert.equal(f.workers[0].requests.length, 2);
  await write(f.term, '\r\nnew');
  await new Promise(r => setTimeout(r, 250));
  assert.equal(f.workers.length, 1); assert.equal(f.addon.navigationTail, null); assert.equal(f.addon.refreshTimer, null);
  f.addon.client.deadline = 2000;
  assert.equal(await f.addon.findNext('!', options), true);
});

test('a completed reply cannot land after its source generation changed', async () => {
  const term = terminal(); await write(term, 'hit');
  const worker = { postMessage(data) { this.request = data; }, terminate() {} };
  const addon = new SearchAddon({ workerFactory: () => worker }); term.loadAddon(addon);
  const match = { row: 0, col: 0, size: 3, term: 'hit' };
  try {
    const old = addon.findNext('hit', options), rejected = assert.rejects(old, SearchCancelled);
    worker.onmessage({ data: { id: worker.request.id, result: { matches: [match], selected: match } } });
    term.resize(8, 4);
    await rejected; assert.deepEqual(hits(addon), []); assert.equal(term.hasSelection(), false);
    const fresh = addon.findNext('hit', options);
    worker.onmessage({ data: { id: worker.request.id, result: { matches: [match], selected: match } } });
    assert.equal(await fresh, true); assert.equal(term.getSelection(), 'hit');
  } finally { term.dispose(); }
});

// These actions are actual pinned-xterm operations, including the scrolled
// CSI2J+SGR counterexample whose final dirty tracker misses rows6..9.
function actions(term) {
  return [
    ['seed-history', () => write(term, Array.from({ length: 10 }, (_, i) => 'line' + i).join('\r\n'))],
    ['viewport-scroll-top', () => term.scrollToTop()],
    ['append-while-scrolled', () => write(term, 'tail')],
    ['cr-overwrite-erase', () => write(term, '\rX\x1b[K')],
    ['batched-erase2j-sgr-scrolled', () => write(term, '\x1b[2J', '\x1b[0m')],
    ['refill-screen', () => write(term, '\x1b[Hrow0\r\nrow1\r\nrow2\r\nrow3')],
    ['insert-line', () => write(term, '\x1b[2;1H\x1b[L')],
    ['delete-line', () => write(term, '\x1b[2;1H\x1b[M')],
    ['insert-chars', () => write(term, '\x1b[1;2H\x1b[2@')],
    ['delete-chars', () => write(term, '\x1b[1;2H\x1b[2P')],
    ['scroll-region-up', () => write(term, '\x1b[2;4r\x1b[S')],
    ['scroll-region-down', () => write(term, '\x1b[T\x1b[r')],
    ['scrollback-trim', () => write(term, '\x1b[4;1H' + 'next\r\n'.repeat(9))],
    ['erase3j', () => write(term, '\x1b[3J')],
    ['alt-enter', () => write(term, '\x1b[?1049h')],
    ['alt-write', () => write(term, 'alt\r\nview')],
    ['alt-leave', () => write(term, '\x1b[?1049l')],
    ['clear', () => term.clear()],
    ['reset', () => term.reset()],
    ['refill-resize', () => write(term, 'abcdefghijklmnop\r\nlast')],
    ['resize', () => term.resize(5, 3)],
  ];
}

test('conservative reader equals a fresh full read for 21 operations and six delayed flush groups', async t => {
  for (const flushEvery of [1, 4]) await t.test(`flush every ${flushEvery}`, async t => {
    const term = terminal({ cols: 8 }), originalClear = term.clear, originalReset = term.reset;
    const reader = new SearchBufferReader(term, () => {});
    t.after(() => { reader.dispose(); assert.equal(term.clear, originalClear); assert.equal(term.reset, originalReset); term.dispose(); });
    reader.read(true);
    const ops = actions(term); let groups = 0;
    for (let i = 0; i < ops.length; i++) {
      await ops[i][1]();
      if ((i + 1) % flushEvery === 0 || i === ops.length - 1) {
        assert.deepEqual(reader.read(true).snapshot, readSearchBuffer(term), ops.slice(i - i % flushEvery, i + 1).map(o => o[0]).join('+'));
        groups++;
      }
    }
    assert.equal(groups, flushEvery === 1 ? 21 : 6);
  });
});

test('worker patches equal fresh safe-addon highlighting across the 21 real operations', async t => {
  for (const flushEvery of [1, 4]) await t.test(`flush every ${flushEvery}`, async t => {
    const f = await fixture(t, '', { cols: 8 });
    const other = terminal({ cols: 8 }), oracle = new OriginalAddon(); other.loadAddon(oracle);
    t.after(() => other.dispose());
    const mine = actions(f.term), theirs = actions(other);
    const opts = { ...options, regex: true };
    await f.addon.findNext('line|row|next|alt|abc|last', opts);
    let groups = 0;
    for (let i = 0; i < mine.length; i++) {
      await mine[i][1](); await theirs[i][1]();
      if ((i + 1) % flushEvery === 0 || i === mine.length - 1) {
        oracle._lineCache.value._destroyLinesCache();
        oracle._highlightAllMatches('line|row|next|alt|abc|last', opts);
        await f.addon.findNext('line|row|next|alt|abc|last', opts);
        assert.deepEqual(hits(f.addon), hits(oracle), mine[i][0]);
        groups++;
      }
    }
    assert.equal(groups, flushEvery === 1 ? 21 : 6);
  });
});

test('Unicode11, soft wraps and wide filler patches equal fresh full reads and addon', async t => {
  const f = await fixture(t, '1234567中文😀e\u0301\r\nZ', { cols: 8 });
  const reader = new SearchBufferReader(f.term, () => {}); t.after(() => reader.dispose());
  const oracle = new OriginalAddon(); f.term.loadAddon(oracle);
  reader.read(true);
  for (const output of ['\r1234567中', '\r\x1b[K😀e\u0301中文', '\x1b[1;8H中', '\x1b[2;1H\x1b[L', '\x1b[M', '\r\n'.repeat(12) + '中文😀']) {
    await write(f.term, output);
    assert.deepEqual(reader.read(true).snapshot, readSearchBuffer(f.term));
    oracle._lineCache.value._destroyLinesCache(); oracle._highlightAllMatches('中文|中|😀|e\u0301', { ...options, regex: true });
    await f.addon.findNext('中文|中|😀|e\u0301', { ...options, regex: true });
    assert.deepEqual(hits(f.addon), hits(oracle));
  }
});

test('successive parsed bursts preserve unknown rows across trims before a read', async t => {
  const f = await fixture(t, 'start\r\n'.repeat(9), { cols: 8 });
  const reader = new SearchBufferReader(f.term, () => {}); t.after(() => reader.dispose());
  reader.read(true); await f.addon.findNext('start|row', { ...options, regex: true });
  for (let batch = 0; batch < 3; batch++) await write(f.term, ('row' + batch + '\r\n').repeat(20));
  assert.deepEqual(reader.read(true).snapshot, readSearchBuffer(f.term));
  await f.addon.findNext('row', options);
  const oracle = new OriginalAddon(); f.term.loadAddon(oracle); oracle._highlightAllMatches('row', options);
  assert.deepEqual(hits(f.addon), hits(oracle));
});

test('shared clear/reset interception rebinds new lines and restores only after the last observer', async () => {
  const term = terminal(), clear = term.clear, reset = term.reset, a = [], b = [];
  const first = observeSearchSource(term, e => a.push(e.kind));
  const second = observeSearchSource(term, e => b.push(e.kind));
  try {
    const wrapped = term.clear; first.dispose(); assert.equal(term.clear, wrapped);
    term.reset(); await write(term, 'x\r\n'.repeat(20));
    assert.ok(b.includes('trim')); assert.deepEqual(a, []);
    term.clear(); assert.equal(b.at(-1), 'full');
    second.dispose(); assert.equal(term.clear, clear); assert.equal(term.reset, reset);
    const third = observeSearchSource(term, () => {}); first.dispose();
    assert.notEqual(term.clear, clear); third.dispose(); assert.equal(term.clear, clear);
  } finally { first.dispose(); second.dispose(); term.dispose(); }
});

test('readSearchBuffer and SearchBufferReader allocate one reusable BufferCell per read with exact Unicode parity', async t => {
  const acute = String.fromCharCode(0x0301);
  const diaeresis = String.fromCharCode(0x0308);
  const tilde = String.fromCharCode(0x0303);
  const lines = [
    'plain ASCII line 123',
    '中文汉字宽字符abc',
    `e${acute}a${diaeresis}n${tilde} combining`,
    '😀👨‍👩‍👧‍👦👍',
    '012345678901234567890123',
    '',
  ];
  const term = terminal({ cols: 24, rows: 8, scrollback: 20 });
  const refTerm = terminal({ cols: 24, rows: 8, scrollback: 20 });
  t.after(() => { term.dispose(); refTerm.dispose(); });
  await write(term, lines.join('\r\n'));
  await write(refTerm, lines.join('\r\n'));

  const buffer = term.buffer.active;
  const origGetNullCell = buffer.getNullCell.bind(buffer);
  const origGetLine = buffer.getLine.bind(buffer);
  let nullCellCalls = 0;
  let lastAllocated = null;
  let passedCells = [];
  buffer.getNullCell = () => {
    nullCellCalls++;
    lastAllocated = origGetNullCell();
    return lastAllocated;
  };
  buffer.getLine = (y) => {
    const line = origGetLine(y);
    if (!line) return line;
    const origGetCell = line.getCell.bind(line);
    return new Proxy(line, {
      get(target, prop, receiver) {
        if (prop === 'getCell') {
          return (x, cell) => {
            passedCells.push(cell);
            return origGetCell(x, cell);
          };
        }
        const value = Reflect.get(target, prop, receiver);
        return typeof value === 'function' ? value.bind(target) : value;
      },
    });
  };

  // Build ground-truth snapshot without reusing any BufferCell (getNullCell disabled)
  refTerm.buffer.active.getNullCell = undefined;
  const refSnap = readSearchBuffer(refTerm);

  const snap = readSearchBuffer(term);
  assert.equal(nullCellCalls, 1, 'readSearchBuffer allocates getNullCell once');
  assert.ok(passedCells.length > 0, 'getCell was invoked');
  assert.ok(passedCells.every(c => c === lastAllocated), 'every getCell call reuses the single BufferCell');
  assert.deepEqual(snap, refSnap, 'reused BufferCell snapshot matches exact parity across ASCII/CJK/combining/ZWJ/trailing-null');
  assert.equal(snap.empty[0], 1, 'short ASCII line has trailing null cell');
  assert.equal(snap.empty[4], 0, 'full-width 24-col line has non-null trailing cell');
  assert.equal(snap.empty[5], 1, 'blank line has trailing null cell');

  // Verify SearchBufferReader.read() allocates once on full read, zero times when clean, once on incremental dirty read
  const reader = new SearchBufferReader(term, () => {});
  t.after(() => reader.dispose());

  nullCellCalls = 0;
  passedCells = [];
  const initial = reader.read(true);
  assert.equal(nullCellCalls, 1, 'SearchBufferReader initial full read allocates getNullCell once');
  assert.ok(passedCells.length > 0 && passedCells.every(c => c === lastAllocated));
  assert.deepEqual(initial.snapshot, refSnap);

  nullCellCalls = 0;
  passedCells = [];
  const clean = reader.read(false);
  assert.equal(nullCellCalls, 0, 'clean SearchBufferReader read allocates zero BufferCells');
  assert.equal(clean.patch.rows.length, 0);

  await write(term, `\r\n追加中文😀e${acute}`);
  await write(refTerm, `\r\n追加中文😀e${acute}`);
  nullCellCalls = 0;
  passedCells = [];
  const delta = reader.read(false);
  assert.equal(nullCellCalls, 1, 'dirty SearchBufferReader read allocates getNullCell once');
  assert.ok(passedCells.length > 0 && passedCells.every(c => c === lastAllocated));
  assert.ok(delta.patch.rows.length > 0);
  assert.deepEqual(reader.read(true).snapshot, readSearchBuffer(refTerm));

  // Synthetic buffer omitting getNullCell and zero-span line falls back cleanly
  const syntheticTerm = {
    cols: 4,
    rows: 1,
    buffer: {
      active: {
        type: 'alternate',
        baseY: 0,
        length: 1,
        getLine: () => ({
          isWrapped: false,
          translateToString: () => 'abcd',
          getCell: (x, cell) => (x < 0 ? undefined : { getChars: () => 'abcd'[x], getWidth: () => 1, getCode: () => 97 }),
        }),
      },
    },
  };
  const synthSnap = readSearchBuffer(syntheticTerm);
  assert.deepEqual(synthSnap.rows, ['abcd']);
  assert.equal(synthSnap.empty[0], 0);
});

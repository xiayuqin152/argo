// Production size request, geometry waiter, TermBatch and vendored xterm parser.
// DOM measurements and transport are controlled; no browser or real shell.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { harness } from './support/terminal-geometry-harness.mjs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { FitAddon } from '../../vendor/xterm/addon-fit.mjs';
import { extractText } from '../../js/termexport-model.js';

const bytes = s => new TextEncoder().encode(s);
const tick = () => new Promise(setImmediate);
const noop = () => {};
const source = process.env.TERMINAL_PANE_SOURCE ? fs.readFileSync(process.env.TERMINAL_PANE_SOURCE, 'utf8') : undefined;
const size = (p, cols, rows = p.term.rows) => { p.host.offsetWidth = cols * 10; p.host.offsetHeight = rows * 10; };
const resizes = h => h.wire.filter(e => e.kind === 'resize');
const parsed = p => new Promise(resolve => p.term.write('', resolve));
const serverResize = (p, cols, rows = p.term.rows) => p.sock.ws.message({ type: 'resize', cols, rows });
const capture = JSON.parse(fs.readFileSync(new URL('./fixtures/stdout-resize-capture.json', import.meta.url)));

function assertOutput(term, expected) {
  assert.equal(extractText(term.buffer.active, term.cols), expected);
  // Completed rows must also fit the columns available to the renderer.
  const rows = [], buffer = term.buffer.active;
  for (let y = 0; y < buffer.length; y++) {
    const line = buffer.getLine(y), text = line.translateToString(false, 0, term.cols);
    if (line.isWrapped && rows.length) rows[rows.length - 1] += text;
    else rows.push(text);
  }
  assert.equal(rows.map(row => row.trimEnd()).join('\n').trimEnd(), expected);
}

function realTerminal(p) {
  const term = new Terminal({ cols: 20, rows: 4, scrollback: 10000, allowProposedApi: true });
  const fit = new FitAddon(); term.loadAddon(fit);
  fit.proposeDimensions = () => ({ cols: p.host.offsetWidth / 10, rows: p.host.offsetHeight / 10 });
  const apply = fit.fit.bind(fit);
  // Only renderer methods needed synchronously by FitAddon; the actual
  // WriteBuffer, parser and buffers remain unchanged and unopened.
  fit.fit = () => {
    const previous = term._core._renderService;
    term._core._renderService = { clear: noop, refreshRows: noop };
    try { apply(); } finally { term._core._renderService = previous; }
  };
  return { term, fit };
}

for (const window of ['WriteBuffer', 'TermBatch']) {
  test(`captured stdout across ${window}, local fit and queued input keeps visible columns`, { timeout: 5000 }, async t => {
    const h = harness({ terminalFactory: realTerminal }), p = h.pane();
    t.after(() => { p.dispose(); h.close(); });
    size(p, 20, 4); h.ready(p, { cols: 20, rows: 4 }); await parsed(p); h.frame(); await parsed(p);
    h.wire.length = 0;
    if (window === 'TermBatch') size(p, 0);
    p.sock.ws.message(bytes(capture.stdout.raw.slice(0, 106)).buffer);
    size(p, 10);
    const key = p.sendNow(bytes('K'));
    assert.deepEqual(h.inputs(), []); assert.equal(p.term.cols, 20);
    await parsed(p); assert.equal(await key, true);
    assert.deepEqual(h.wire.map(e => e.kind), ['resize', 'ws-input']);
    assert.deepEqual(h.inputs()[0].grid, [10, 4]);
    assert.equal(p.term.cols, 20);
    serverResize(p, 10);
    p.sock.ws.message(bytes(capture.stdout.raw.slice(106)).buffer); await parsed(p);
    assertOutput(p.term, capture.stdout.expected);
    size(p, 20); p.refit(); h.frame(); await parsed(p);
    serverResize(p, 20); await parsed(p);
    assertOutput(p.term, capture.stdout.expected);
    assert.equal(h.batch.pending, 0);
  });
}

test('captured stdout snapshot replays its geometry before the final local fit', { timeout: 5000 }, async t => {
  const h = harness({ terminalFactory: realTerminal }), p = h.pane();
  t.after(() => { p.dispose(); h.close(); });
  size(p, 20, 4);
  h.ready(p, { cols: 20, rows: 4, end: bytes(capture.stdout.raw).length, sizes: capture.stdout.sizes });
  p.sock.ws.message(bytes(capture.stdout.raw).buffer);
  await parsed(p); h.frame(); await parsed(p);
  assertOutput(p.term, capture.stdout.expected);
  assert.equal(p.syncing, false); assert.equal(p.term.cols, 20);
});

for (const geometry of ['local', 'remote']) {
  test(`captured Bash redraw retains physical edit coordinates through ${geometry} parser fences`, { timeout: 5000 }, async t => {
    const h = harness({ terminalFactory: realTerminal }), p = h.pane();
    t.after(() => { p.dispose(); h.close(); });
    size(p, 20, 8); h.ready(p, { cols: 20, rows: 8 }); await parsed(p); h.frame(); await parsed(p);
    h.wire.length = 0;
    for (const event of capture.bashEvents) {
      if (event.write) p.sock.ws.message(bytes(event.write).buffer);
      else {
        size(p, event.resize);
        if (geometry === 'local') {
          p.applyMeasuredGrid(); await parsed(p);
          serverResize(p, event.resize);
        }
        else p.resizeScreen(event.resize, 8);
        await parsed(p);
      }
    }
    await parsed(p);
    assertOutput(p.term, 'p$ echo ABCDEFGHIJKLMNOPQRSTzUV!\nABCDEFGHIJKLMNOPQRSTzUV!\np$ #echo readline-ok\np$ exit\nexit');
    assert.deepEqual(resizes(h).map(e => e.cols), geometry === 'local' ? [10, 27, 13, 20] : []);
  });
}

test('parser-ordered fit preserves live/saved stdout and normal state across alternate output', { timeout: 5000 }, async t => {
  for (const saved of [false, true]) for (const alternate of [false, true]) {
    const h = harness({ terminalFactory: realTerminal }), p = h.pane();
    t.after(() => { p.dispose(); h.close(); });
    size(p, 20, 6); h.ready(p, { cols: 20, rows: 6 }); await parsed(p); h.frame(); await parsed(p);
    p.sock.ws.message(bytes('abcdefghijklmnopqr' + (saved ? '\x1b7' : '') + (alternate ? '\x1b[?1049hALT' : '')).buffer);
    size(p, 13); p.applyMeasuredGrid(); await parsed(p);
    serverResize(p, 13); await parsed(p);
    if (alternate) {
      assert.equal(p.term.buffer.active.type, 'alternate');
      assert.equal(p.term.buffer.active.length, p.term.rows);
    }
    p.sock.ws.message(bytes((alternate ? '\x1b[?1049l' : '') + (saved ? '\x1b8' : '') + '!\r\n').buffer);
    await parsed(p); assertOutput(p.term, 'abcdefghijklmnopqr!');
    size(p, 20); p.applyMeasuredGrid(); await parsed(p);
    serverResize(p, 20); await parsed(p);
    assertOutput(p.term, 'abcdefghijklmnopqr!');
  }
});

for (const window of ['WriteBuffer', 'TermBatch']) {
  for (const content of ['01234567890123456789', '界🙂界🙂界🙂界🙂界🙂']) {
    test(`vendored ${window}: parse old-grid CR/EL2 before fit (${content.startsWith('0') ? 'ASCII' : 'CJK/emoji'})`, { timeout: 3000 }, async t => {
      const h = harness({ terminalFactory: realTerminal, source }), p = h.pane();
      t.after(() => { p.dispose(); h.close(); });
      size(p, 20, 4); h.ready(p, { cols: 20, rows: 4 }); await parsed(p); h.frame(); await parsed(p);
      h.wire.length = 0;
      if (window === 'TermBatch') size(p, 0); // retain bytes in the actual batch
      p.sock.ws.message(bytes(content + '\r\x1b[2KOLD\r\n').buffer);
      assert.equal(h.batch.pending, window === 'TermBatch' ? 1 : 0);
      size(p, 10);
      p.refit(); h.frame();
      await parsed(p);
      assert.equal(p.term.cols, 20, 'a sent request does not change the parser grid');
      serverResize(p, 10); await parsed(p);
      assert.equal(extractText(p.term.buffer.normal, p.term.cols), 'OLD', 'old-grid CR/EL2 must not leave a digit/wide-character row');
      assert.deepEqual(resizes(h).map(e => [e.cols, e.rows]), [[10, 4]]);
      assert.equal(p.term.options.scrollback, 10000);
      p.sock.ws.message(bytes('NEXT\r\n').buffer); await parsed(p);
      assert.equal(extractText(p.term.buffer.normal, p.term.cols), 'OLD\nNEXT');
    });
  }
}

test('vendored parser callback wakes input only after output, local fit and resize send', { timeout: 3000 }, async t => {
  const h = harness({ terminalFactory: realTerminal }), p = h.pane();
  t.after(() => { p.dispose(); h.close(); });
  size(p, 20, 4); h.ready(p, { cols: 20, rows: 4 }); await parsed(p); h.frame(); await parsed(p);
  h.wire.length = 0;
  p.sock.ws.message(bytes('01234567890123456789\r\x1b[2KOLD\r\n').buffer);
  size(p, 10);
  const key = p.sendNow(bytes('K'));
  assert.deepEqual(h.inputs(), []);
  assert.equal(p.geometryInputReady(), false);
  await parsed(p);
  assert.equal(await key, true);
  assert.equal(extractText(p.term.buffer.normal, p.term.cols), 'OLD');
  assert.deepEqual(h.wire.map(e => e.kind), ['resize', 'ws-input']);
  assert.deepEqual(h.inputs()[0].grid, [10, 4]);
  assert.equal(p.term.cols, 20);
  serverResize(p, 10); await parsed(p);
  assert.equal(extractText(p.term.buffer.normal, p.term.cols), 'OLD');
});

test('vendored synchronous input parse drains a batched resize without reentrant fitting', { timeout: 3000 }, async t => {
  const h = harness({ terminalFactory: realTerminal }), p = h.pane();
  t.after(() => { p.dispose(); h.close(); });
  size(p, 20, 4); h.ready(p, { cols: 20, rows: 4 }); await parsed(p); h.frame(); await parsed(p);
  h.wire.length = 0;
  size(p, 0);
  p.resizeScreen(20, 4);
  p.write('01234567890123456789\r\x1b[2KOLD\r\n');
  // The vendor parses the first write synchronously after real onData. Its
  // core hook sets that flag without a browser or user terminal.
  p.term._core._writeBuffer.handleUserInput();
  size(p, 10);
  const key = p.sendNow(bytes('K'));
  await parsed(p); assert.equal(await key, true);
  assert.equal(extractText(p.term.buffer.normal, p.term.cols), 'OLD');
  assert.deepEqual(h.wire.map(e => e.kind), ['resize', 'ws-input']);
  assert.equal(h.batch.pending, 0);
  assert.equal(p.term.cols, 20);
  serverResize(p, 10); await parsed(p);
  assert.equal(extractText(p.term.buffer.normal, p.term.cols), 'OLD');
});

function fake(t) {
  const h = harness(), p = h.pane(); t.after(() => h.close()); h.ready(p); h.wire.length = 0;
  return { h, p };
}

test('refits at one output tail coalesce; intervening output moves the fit after those bytes', async t => {
  const { h, p } = fake(t);
  p.write('before'); size(p, 60); p.applyMeasuredGrid();
  const queued = h.parsers.length;
  size(p, 50); p.applyMeasuredGrid(); p.applyMeasuredGrid();
  assert.equal(h.parsers.length, queued);
  p.write('between'); size(p, 40); p.applyMeasuredGrid();
  const key = p.sendNow(bytes('K')); // promote the final fence to bypass drag delay
  h.parseOne(); h.parseOne(); // before, then obsolete fit
  assert.equal(p.term.cols, 80); assert.deepEqual(resizes(h), []);
  h.parseOne();
  assert.deepEqual(p.term.parsed, [{ text: 'before', grid: [80, 24] }, { text: 'between', grid: [80, 24] }]);
  assert.deepEqual(h.inputs(), []);
  h.parse(); assert.equal(await key, true);
  assert.deepEqual(resizes(h).map(e => e.cols), [40]);
  assert.deepEqual(h.inputs()[0].grid, [40, 24]);
  assert.equal(p.geometry.waiter, null);
});

test('writes after a size request keep the old grid until the server boundary without recursive fitting', t => {
  const { h, p } = fake(t);
  p.write('before'); size(p, 40); p.applyMeasuredGrid(); p.write('after');
  h.parse();
  assert.deepEqual(p.term.parsed, [{ text: 'before', grid: [80, 24] }, { text: 'after', grid: [80, 24] }]);
  serverResize(p, 40); p.write('new grid'); h.parse();
  assert.deepEqual(p.term.parsed.at(-1), { text: 'new grid', grid: [40, 24] });
  assert.equal(resizes(h).length, 1);
  assert.equal(h.parsers.length, 0);
});

for (const afterFit of [false, true]) {
  test(`remote resize ${afterFit ? 'after' : 'before'} queued local fit cannot release input at the wrong grid`, async t => {
    const { h, p } = fake(t);
    if (!afterFit) p.resizeScreen(60, 24);
    size(p, 40); p.applyMeasuredGrid();
    if (afterFit) p.resizeScreen(60, 24);
    p.write('remote output');
    const key = p.sendNow(bytes('K'));
    while (h.parsers.length > 1) { h.parseOne(); assert.deepEqual(h.inputs(), []); }
    h.parse(); assert.equal(await key, true);
    assert.deepEqual(p.term.parsed, [{ text: 'remote output', grid: [60, 24] }]);
    assert.deepEqual(h.inputs()[0].grid, [40, 24]);
    assert.equal(p.term.cols, 60);
    serverResize(p, 40); h.parse();
    assert.equal(p.term.cols, 40); assert.equal(p.geometryInputReady(), true);
    assert.equal(p.geometry.waiter, null);
  });
}

test('remote resize arriving after a fit wakes a waiting key through a new parser fence', async t => {
  const { h, p } = fake(t);
  size(p, 40); const key = p.sendNow(bytes('K'));
  p.resizeScreen(60, 24); p.write('remote output');
  h.parseOne(); // local fit completed; remote geometry still pending
  assert.equal(p.geometryInputReady(), false); assert.deepEqual(h.inputs(), []);
  h.parse(); assert.equal(await key, true);
  assert.deepEqual(p.term.parsed, [{ text: 'remote output', grid: [60, 24] }]);
  assert.deepEqual(h.inputs()[0].grid, [40, 24]);
});

test('several queued remote geometries hold the waiter until the final local fit', async t => {
  const { h, p } = fake(t);
  size(p, 40); const key = p.sendNow(bytes('K'));
  p.resizeScreen(60, 24); p.write('at60'); p.resizeScreen(50, 24); p.write('at50');
  h.parseOne(); h.parseOne(); // local fit, first remote
  assert.equal(p.geometryInputReady(), false); assert.deepEqual(h.inputs(), []);
  h.parse(); assert.equal(await key, true);
  assert.deepEqual(p.term.parsed, [{ text: 'at60', grid: [60, 24] }, { text: 'at50', grid: [50, 24] }]);
  assert.equal(p.term.cols, 50);
  serverResize(p, 40); h.parse();
  assert.equal(p.term.cols, 40); assert.equal(p.geometryInputReady(), true);
  assert.deepEqual(h.inputs()[0].grid, [40, 24]);
});

for (const stop of ['release', 'dispose', 'revive']) {
  test(`${stop} cancels pending fit and input without stale resize or late key`, async t => {
    const { h, p } = fake(t);
    const oldTerm = p.term;
    size(p, 40); const key = p.sendNow(bytes('K'));
    p[stop === 'revive' ? 'release' : stop]();
    assert.ok(!p.fit, 'a parked pane must drop the addon that owns the old xterm');
    assert.ok(!p.geometry?.term, 'the cancelled resize must not retain scrollback');
    if (stop === 'revive') { p.revive(); p.opened = true; }
    h.parse();
    assert.equal(await key, false);
    assert.equal(oldTerm.cols, 80);
    assert.deepEqual(resizes(h), []); assert.deepEqual(h.inputs(), []);
    if (stop === 'revive') {
      h.ready(p);
      assert.equal(p.term.cols, 80);
      serverResize(p, 40); h.parse();
      assert.equal(p.term.cols, 40);
      assert.equal(await p.sendNow(bytes('N')), true);
      assert.deepEqual(h.inputs().map(x => x.text), ['N']);
    }
  });
}

test('new screen invalidates the old fit; replay and fresh fit precede the waiting key', { timeout: 3000 }, async t => {
  const h = harness({ terminalFactory: realTerminal }), p = h.pane();
  t.after(() => { p.dispose(); h.close(); });
  h.ready(p); await parsed(p); h.frame(); await parsed(p);
  h.wire.length = 0;
  p.sock.ws.message(bytes('OLD').buffer);
  size(p, 40); const key = p.sendNow(bytes('K'));
  // Observe the old fit's parser fence before the new screen's reset.
  let oldFit;
  p.term.write('', () => { oldFit = { grid: [p.term.cols, p.term.rows], resizes: resizes(h).length, inputs: h.inputs().length }; });
  // CAN + RIS are parser controls, so inspect the actual screen at ready.
  const replayed = [], ready = p.flow.io.ready;
  p.flow.io.ready = () => {
    replayed.push({ text: extractText(p.term.buffer.active, p.term.cols), grid: [p.term.cols, p.term.rows] });
    ready();
    h.frame(); // Coalesce the reveal frame with the still-queued input fit.
  };
  p.syncing = true;
  p.sock.ws.message({ type: 'snapshot', outputEndSupported: true, cols: 60, rows: 24, offset: 9, end: 12, prefix: 0, resume: false });
  p.sock.ws.message(bytes('NEW').buffer);
  await parsed(p);
  assert.deepEqual(oldFit, { grid: [80, 24], resizes: 0, inputs: 0 });
  assert.equal(await key, true);
  assert.deepEqual(replayed, [{ text: 'NEW', grid: [60, 24] }]);
  assertOutput(p.term, 'NEW');
  assert.equal(p.flow.stats.resets, 1);
  assert.deepEqual(h.wire.map(e => e.kind), ['resize', 'ws-input']);
  assert.deepEqual(resizes(h).map(e => [e.cols, e.rows]), [[40, 24]]);
  assert.equal(h.inputs()[0].text, 'K');
  assert.deepEqual(h.inputs()[0].grid, [40, 24]);
});

test('closed connection invalidates a local fit; resumed stream retains queued remote geometry', async t => {
  const { h, p } = fake(t);
  p.resizeScreen(60, 24); p.write('old connection'); size(p, 40); p.applyMeasuredGrid();
  p.sock.ws.fail();
  h.parse();
  assert.equal(p.term.cols, 60);
  assert.deepEqual(p.term.parsed, [{ text: 'old connection', grid: [60, 24] }]);
  assert.deepEqual(resizes(h), []);
  const key = p.sendNow(bytes('K')); h.advance(1000); h.ready(p, { resume: true });
  assert.equal(await key, true);
  assert.deepEqual(h.inputs()[0].grid, [40, 24]);
});

for (const finish of ['gesture', 'input', 'release']) {
  test(`drag gate holds old PTY geometry until ${finish}`, async t => {
    const { h, p } = fake(t);
    h.setDragging(true); p.write('OLD'); size(p, 40); p.applyMeasuredGrid(); h.parse();
    assert.equal(p.term.cols, 80); assert.deepEqual(resizes(h), []);
    assert.deepEqual(p.term.parsed, [{ text: 'OLD', grid: [80, 24] }]);
    assert.equal(h.gate.held, 1);
    if (finish === 'input') {
      const key = p.sendNow(bytes('K')); h.parse(); assert.equal(await key, true);
      assert.deepEqual(h.inputs()[0].grid, [40, 24]);
    } else if (finish === 'gesture') {
      h.setDragging(false); h.gate.dragEnded(); h.frame(); h.parse();
    } else p.release();
    assert.equal(h.gate.held, 0);
    assert.deepEqual(resizes(h).map(e => e.cols), finish === 'release' ? [] : [40]);
    if (finish !== 'release') {
      assert.equal(p.term.cols, 80);
      serverResize(p, 40); h.parse();
      assert.equal(p.term.cols, 40);
    }
  });
}

test('input promotes a queued drag fit and remains behind its output', async t => {
  const { h, p } = fake(t); h.setDragging(true);
  p.write('OLD'); size(p, 40); p.applyMeasuredGrid();
  const key = p.sendNow(bytes('K'));
  assert.deepEqual(h.inputs(), []); assert.deepEqual(resizes(h), []);
  h.parse(); assert.equal(await key, true);
  assert.deepEqual(p.term.parsed, [{ text: 'OLD', grid: [80, 24] }]);
  assert.deepEqual(h.inputs()[0].grid, [40, 24]); assert.equal(h.gate.held, 0);
});

for (const unavailable of ['hidden', 'unfocused', 'unmeasurable']) {
  test(`${unavailable} cancels queued local fit until activity can claim a grid again`, async t => {
    const { h, p } = fake(t);
    size(p, 40); p.applyMeasuredGrid();
    if (unavailable === 'hidden') h.doc.visibilityState = 'hidden';
    if (unavailable === 'unfocused') h.doc.hasFocus = () => false;
    if (unavailable === 'unmeasurable') size(p, 0);
    h.parse(); assert.equal(p.term.cols, 80); assert.deepEqual(resizes(h), []);
    h.doc.visibilityState = 'visible'; h.doc.hasFocus = () => true; size(p, 40);
    const key = p.sendNow(bytes('K')); h.parse(); assert.equal(await key, true);
    assert.deepEqual(h.inputs()[0].grid, [40, 24]);
  });
}

test('settled fits add no idle callbacks and same-grid keys never enqueue another fit', async t => {
  const { h, p } = fake(t);
  size(p, 40); p.applyMeasuredGrid(); h.parse(); h.frame();
  const timerCount = h.timers.size, resizeCount = resizes(h).length;
  for (let i = 0; i < 10; i++) assert.equal(await p.sendNow(bytes('K')), true);
  await tick();
  assert.equal(h.parsers.length, 0); assert.equal(h.frames.size, 0);
  assert.equal(h.timers.size, timerCount); assert.equal(resizes(h).length, resizeCount);
  h.advance(60000); h.frame(); h.parse();
  assert.equal(h.frames.size, 0); assert.equal(h.timers.size, 0);
});

test('warm reveal keeps input independent of queued output at an already settled grid', async t => {
  const { h, p } = fake(t);
  const term = p.term, socket = p.sock, stats = { ...p.flow.stats };
  let fits = 0, fences = 0, aligned = 0;
  const fit = p.fit.fit, writeOp = p.writeOp;
  p.fit.fit = () => { fits++; fit(); };
  p.writeOp = (...args) => { fences++; return writeOp.apply(p, args); };
  p.alignComposerToGrid = () => { aligned++; };
  size(p, 0); p.write('hidden output');
  size(p, 80); p.ensureOpen(); p.refit(); h.frame();
  const key = p.sendNow(bytes('K'));
  const immediate = h.inputs().length;
  h.parse(); assert.equal(await key, true);
  assert.equal(immediate, 1, 'warm reveal must not hold K behind an unnecessary parser fence');
  assert.equal(fences, 0); assert.equal(fits, 0); assert.equal(aligned, 1);
  assert.deepEqual(p.term.parsed, [{ text: 'hidden output', grid: [80, 24] }]);
  assert.deepEqual(h.wire.map(e => e.kind), ['resize', 'ws-input'], 'reveal still claims the current grid');
  assert.equal(p.term, term); assert.equal(p.sock, socket); assert.equal(h.made.length, 1);
  assert.deepEqual(p.flow.stats, stats, 'warm reveal neither reconnects nor resets/replays');
});

test('warm reveal still orders a pending remote resize before input at the original grid', async t => {
  const { h, p } = fake(t);
  p.resizeScreen(60, 24); p.write('at remote width');
  p.ensureOpen(); p.refit(); h.frame();
  const key = p.sendNow(bytes('K'));
  assert.deepEqual(h.inputs(), [], 'matching current columns cannot bypass a pending remote resize');
  h.parse(); assert.equal(await key, true);
  assert.deepEqual(p.term.parsed, [{ text: 'at remote width', grid: [60, 24] }]);
  assert.deepEqual(h.inputs()[0].grid, [80, 24]);
});

test('warm reveal still orders a pending local fit when layout returns to the current grid', async t => {
  const { h, p } = fake(t);
  size(p, 60); p.applyMeasuredGrid(); p.write('queued after fit');
  size(p, 80); p.refit(); h.frame();
  const key = p.sendNow(bytes('K'));
  assert.deepEqual(h.inputs(), []);
  h.parse(); assert.equal(await key, true);
  assert.deepEqual(p.term.parsed, [{ text: 'queued after fit', grid: [80, 24] }]);
  assert.deepEqual(h.inputs()[0].grid, [80, 24]);
});

test('first reveal at the same grid still waits for snapshot replay and the initial claim', async t => {
  const h = harness(), p = h.pane(); t.after(() => h.close());
  p.sock.ws.open();
  p.sock.ws.message({ type: 'snapshot', cols: 80, rows: 24, offset: 0, end: 3, prefix: 0, resume: false });
  p.sock.ws.message(bytes('abc').buffer);
  p.ensureOpen(); p.refit(); h.frame();
  const key = p.sendNow(bytes('K'));
  assert.deepEqual(h.inputs(), []);
  h.parse(); h.frame(); h.parse(); assert.equal(await key, true);
  assert.equal(p.flow.stats.replays, 1);
  assert.deepEqual(p.term.parsed, [{ text: 'abc', grid: [80, 24] }]);
  assert.deepEqual(h.inputs()[0].grid, [80, 24]);
  assert.equal(h.wire.find(e => e.kind === 'resize').cols, 80);
});

test('warm reveal with the vendored parser sends input before draining retained output', { timeout: 5000 }, async t => {
  const h = harness({ terminalFactory: realTerminal }), p = h.pane();
  t.after(() => { p.dispose(); h.close(); });
  size(p, 20, 4); h.ready(p, { cols: 20, rows: 4 }); await parsed(p); h.frame(); await parsed(p);
  h.wire.length = 0;
  const term = p.term, socket = p.sock;
  const raw = 'retained output\r\n'.repeat(10000);
  size(p, 0); p.write(raw);
  size(p, 20); const start = performance.now();
  p.ensureOpen(); p.refit(); h.frame();
  const key = p.sendNow(bytes('K'));
  const immediate = h.inputs().length, dispatchMs = performance.now() - start;
  await parsed(p); assert.equal(await key, true);
  console.log(`WARM_REVEAL_OFFLINE bytes=${raw.length} immediateInputs=${immediate} dispatchMs=${dispatchMs.toFixed(3)} drainedMs=${(performance.now() - start).toFixed(3)} sockets=${h.made.length}`);
  assert.equal(immediate, 1, 'the real parser backlog must not gate a same-grid reveal');
  assert.equal(term, p.term); assert.equal(socket, p.sock);
  assert.equal(p.term.buffer.active.getLine(p.term.buffer.active.baseY + p.term.buffer.active.cursorY - 1).translateToString(true), 'retained output');
  assert.deepEqual(h.inputs()[0].grid, [20, 4]);
});

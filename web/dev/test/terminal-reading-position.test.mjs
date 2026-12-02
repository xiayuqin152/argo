// 真实 xterm 缓冲与生产 TerminalPane/TermFlow；不启动 DOM、PTY、服务或浏览器。
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { switchTimings } from '../../js/terminal-switch-timing.js';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { Unicode11Addon } from '../../vendor/xterm/addon-unicode11.mjs';
import { TermFlow } from '../../js/termflow.js';
import { TermBatch } from '../../js/termbatch.js';
import { createResizeGate } from '../../js/ptyresize.js';
import { extractText } from '../../js/termexport-model.js';

const noop = () => {};
const terminalSource = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const classSource = terminalSource.slice(terminalSource.indexOf('class TerminalPane {'), terminalSource.indexOf("registerPaneType('terminal'"));
class Addon { activate() {} dispose() {} fit() {} restart() {} output() {} scroll() {} }
const bytes = text => new TextEncoder().encode(text);
const lines = (count, start = 0, width = 20) => Array.from({ length: count }, (_, i) =>
  (`ROW-${String(start + i).padStart(6, '0')}-` + 'x'.repeat(width)).slice(0, width) + '\r\n').join('');
const drain = term => new Promise(resolve => term.write('', resolve));
const rowText = (term, index) => term.buffer.active.getLine(index)?.translateToString(true) || '';

function fixture(t, { scrollback = 100, cols = 20, rows = 6, batched = false } = {}) {
  const frames = new Map(), notices = [];
  let frameID = 0, connections = 0;
  const schedule = fn => { frames.set(++frameID, fn); return frameID; };
  const cancel = id => frames.delete(id);
  const batch = batched ? new TermBatch({ schedule, cancel, scheduleHidden: schedule, cancelHidden: cancel, isHidden: () => false }) : null;
  const context = vm.createContext({
    app: { settings: { termScrollback: scrollback, termLineHeight: 1 } },
    switchTimings, Terminal, Unicode11Addon, TermFlow, AbortController,
    WORD_SEPARATOR: '', HIGHLIGHT_LIMIT: 100, fontFamilyFor: () => 'monospace', termFontSize: () => 14,
    optionIsMeta: () => false, minContrast: () => 4.5, screenReader: () => false,
    OverlayScrollbarFitAddon: Addon, SearchAddon: Addon, TermMask: Addon,
    bindXtermTheme: () => noop, shortcutOf: () => '', bgPump: noop,
    requestAnimationFrame: schedule,
    cancelAnimationFrame: id => frames.delete(id), clearTimeout,
    document: { hidden: false }, termBatch: batch || { drop: noop, flushOwner: noop },
    resizeGate: createResizeGate({ isDragging: () => false }),
    termStat: () => ({ writes: 0, writeBytes: 0 }),
    closeTerminalSearch: noop, closeTermHints: noop,
    pool: { touch: noop }, poolKey: id => id, floating: null, isFloating: () => false,
  });
  vm.runInContext(classSource + '\nthis.TerminalPane = TerminalPane;', context);
  const p = Object.create(context.TerminalPane.prototype);
  Object.assign(p, {
    id: 'reading', key: 'terminal:reading', kind: 'terminal', hostID: 'host-A', info: {},
    host: { isConnected: true, offsetWidth: 800, offsetHeight: 240, append: noop, textContent: '' },
    el: { remove: noop, querySelector: () => null }, newOut: { hidden: true }, topNote: { hidden: true },
    inputHold: { drop: noop }, endPointerDrag: noop, dropWebgl: noop,
    cancelGeometryInput: noop, cancelCwdObservation: noop, reattachWebgl: noop,
    refit: noop, showResync: dropped => notices.push(dropped), opened: true,
  });
  const socket = () => ({ open: true, generation: 1, close() { this.open = false; }, sendJSON: () => true });
  p.sock = socket();
  p.connect = () => { connections++; p.sock = socket(); };
  p.blocks = { feed: (data, done) => batched ? p.write(data, done) : p.term.write(data, done), reset: noop };
  p.isOnScreen = () => false;
  // 连续回放用例保留生产 write / writeStream / writeOp 和真实 TermBatch。
  if (!batched) p.write = (data, done) => {
    if (typeof data === 'function') { data(); done?.(); }
    else p.term.write(data, done);
  };
  p.makeTerm();
  let proposed = { cols, rows };
  p.fit = { proposeDimensions: () => ({ ...proposed }), fit: () => p.term.resize(proposed.cols, proposed.rows) };
  p.canClaimGeometry = () => false; // 本用例只观察 xterm，不向 PTY 发送尺寸。
  t.after(() => {
    p.flow?.closed();
    batch?.drop(p);
    p.term?.dispose();
    assert.equal(batch?.pending || 0, 0);
    frames.clear();
  });

  function attachQueued(text, { resume = false } = {}) {
    const offset = resume ? p.flow.since() : 0;
    assert.ok(Number.isSafeInteger(offset));
    const data = bytes(text);
    p.syncing = true;
    p.flow.open();
    assert.equal(p.flow.snapshot({ outputEndSupported: true, offset, end: offset + data.length, cols, rows, sizes: [], resume, prefix: 0 }), true);
    if (data.length) p.flow.data(data);
  }
  async function flush() { batch?.flushAll(); await drain(p.term); }
  async function attach(text, options) { attachQueued(text, options); await flush(); }
  return {
    p, notices, attach, attachQueued, flush, batch,
    async output(text) { p.flow.data(bytes(text)); await flush(); },
    async localResize(nextCols, nextRows) {
      proposed = { cols: nextCols, rows: nextRows };
      p.canClaimGeometry = () => true;
      assert.equal(p.applyMeasuredGrid(), true);
      await flush();
      // A local request leaves the parser at the old grid until this ordered
      // server boundary. No real transport or PTY is used by the fixture.
      p.resizeScreen(nextCols, nextRows);
      await flush();
      assert.deepEqual([p.term.cols, p.term.rows], [nextCols, nextRows]);
      p.canClaimGeometry = () => false;
    },
    top: () => rowText(p.term, p.term.buffer.active.viewportY),
    position() {
      const b = p.term.buffer.active;
      return { viewportY: b.viewportY, baseY: b.baseY, length: b.length, top: this.top() };
    },
    flushFrames() { const pending = [...frames.values()]; frames.clear(); for (const fn of pending) fn(); },
    connections: () => connections,
  };
}

test('fresh replay resets after bytes already queued in the xterm parser', async t => {
  for (const visible of [false, true]) await t.test(visible ? 'visible' : 'hidden flush', async t => {
    const f = fixture(t, { batched: true }), { p } = f;
    p.isOnScreen = () => visible;
    await f.attach('BASE');
    p.flow.data(bytes('旧总态'));
    // A hidden pane can already have handed its batch to xterm when the
    // gap arrives. Neither path has yielded to xterm's asynchronous parser.
    f.batch.flushOwner(p);
    p.flow.gap();
    f.attachQueued('新思怀');
    await f.flush();
    assert.equal(rowText(p.term, 0), '新思怀', 'OLD_PARSER_BYTES_MUST_PRECEDE_RESET');
    assert.equal(p.flow.stats.resets, 1);
  });
});

test('resumed replay keeps queued split UTF-8 bytes without resetting the parser', async t => {
  const text = '总态思怀 e\u0301 𠀀😀', payload = bytes(text);
  for (let split = 1; split < payload.length; split++) await t.test(`split ${split}`, async t => {
    const f = fixture(t, { batched: true, cols: 80 }), { p } = f;
    await f.attach('BASE');
    p.flow.data(payload.subarray(0, split));
    f.batch.flushOwner(p);
    p.flow.closed();
    const offset = p.flow.since();
    p.flow.open();
    assert.equal(p.flow.snapshot({ offset, end: offset + payload.length - split, cols: 80, rows: 6,
      sizes: [], resume: true, prefix: 0 }), true);
    p.flow.data(payload.subarray(split));
    await f.flush();
    assert.equal(rowText(p.term, 0), 'BASE' + text);
    assert.equal(p.term.buffer.active.getLine(0).getCell(4).getWidth(), 2);
    assert.equal(p.term.buffer.active.getLine(0).getCell(5).getWidth(), 0);
    assert.equal(p.flow.stats.resets, 0);
  });
});

test('fresh replay cancels the old stream partial escape sequence', async t => {
  const cases = [
    ['CSI', bytes('\x1b[31;')], ['OSC', bytes('\x1b]0;old title')], ['DCS', bytes('\x1bP$q')],
    ['UTF-8', bytes('总').subarray(0, 2)],
  ];
  for (const [name, prefix] of cases) await t.test(name, async t => {
    const f = fixture(t, { batched: true }), { p } = f;
    await f.attach('BASE');
    p.flow.data(prefix);
    await f.flush();
    p.flow.gap();
    f.attachQueued('NEW总态');
    await f.flush();
    assert.equal(rowText(p.term, 0), 'NEW总态', 'OLD_ESCAPE_STATE_MUST_NOT_CONSUME_REPLAY');
  });
});

test('持续输出与隐藏返回保持同一阅读行，回到底部清除新输出提示', async t => {
  const f = fixture(t), { p } = f;
  await f.attach(lines(120));
  p.term.scrollToLine(40);
  const before = f.position(), term = p.term;
  await f.output(lines(10, 120));
  f.flushFrames();
  assert.equal(f.top(), before.top);
  assert.deepEqual(f.position(), { viewportY: 30, baseY: 100, length: 106, top: before.top });
  assert.equal(p.newOut.hidden, false);
  p.ensureOpen(); // 已打开的窗格从隐藏状态返回，不重建、不重放。
  p.refit();
  assert.equal(p.term, term);
  assert.equal(f.top(), before.top);
  p.term.scrollToBottom();
  f.flushFrames();
  assert.equal(p.newOut.hidden, true);
});

test('列宽 reflow 与行数 resize 保持正在阅读的逻辑行', async t => {
  const f = fixture(t, { scrollback: 300 }), { p } = f;
  await f.attach(lines(120));
  p.term.scrollToLine(40);
  const before = f.top();
  p.resizeScreen(10, 6); // 服务端尺寸事件的生产入口。
  assert.equal(f.top(), before.slice(0, 10));
  p.resizeScreen(20, 6);
  assert.equal(f.top(), before);
  await f.localResize(20, 10); // 本地尺寸请求与服务端有序边界的生产入口。
  assert.equal(f.top(), before);
  await f.localResize(20, 6);
  assert.equal(f.top(), before);
  p.resizeScreen(10, 6);
  p.term.scrollToLine(p.term.buffer.active.viewportY + 1); // 从同一逻辑行的续行开始阅读。
  assert.equal(f.top(), before.slice(10));
  p.resizeScreen(20, 6);
  assert.equal(f.top(), before);
  assert.ok(p.term.buffer.active.viewportY < p.term.buffer.active.baseY);
});

test('reflow 裁掉原阅读行时落到最近幸存内容的首行', async t => {
  const f = fixture(t), { p } = f;
  await f.attach(lines(120));
  p.term.scrollToLine(40);
  const before = f.position();
  p.resizeScreen(10, 6); // 106 行容量无法容纳折行后的 241 行，原第 40 行已被裁掉。
  const survivor = rowText(p.term, 0);
  t.diagnostic(JSON.stringify({ scenario: 'reflow-trims-anchor', before, after: f.position(), survivor }));
  assert.ok(survivor.length > 0);
  assert.equal(p.term.buffer.active.viewportY, 0);
  assert.equal(f.top(), survivor);
  assert.ok(p.term.buffer.active.viewportY < p.term.buffer.active.baseY);
});

test('手动调整 scrollback 保留最近的幸存阅读行且不跳到底部', async t => {
  const f = fixture(t), { p } = f;
  await f.attach(lines(120));
  p.term.scrollToLine(40);
  const before = f.top();
  p.term.options.scrollback = 120;
  assert.equal(f.top(), before);
  assert.equal(p.term.buffer.active.viewportY, 40);
  p.term.options.scrollback = 90;
  assert.equal(f.top(), before);
  assert.equal(p.term.buffer.active.viewportY, 30);
  const survivors = Array.from({ length: p.term.buffer.active.length }, (_, i) => rowText(p.term, i));
  p.term.options.scrollback = 20;
  assert.equal(p.term.buffer.active.viewportY, 0);
  assert.equal(f.top(), survivors[70]);
  assert.ok(p.term.buffer.active.viewportY < p.term.buffer.active.baseY);
  p.term.options.scrollback = 200;
  assert.equal(p.term.buffer.active.viewportY, 0);
});

test('续传 attach 保留原 xterm、视口与阅读行', async t => {
  const f = fixture(t), { p } = f;
  await f.attach(lines(120));
  p.term.scrollToLine(40);
  const before = f.position(), buffer = p.term.buffer.active;
  await f.attach('', { resume: true });
  assert.equal(p.flow.stats.resets, 0);
  assert.equal(p.term.buffer.active, buffer);
  assert.deepEqual(f.position(), before);
});

test('非续传 attach 重建后，回看用户落在回放首行而不是底部', async t => {
  const f = fixture(t, { scrollback: 5000 }), { p } = f;
  await f.attach(lines(5100));
  p.term.scrollToLine(100);
  const before = f.position();
  await f.attach(lines(5100, 10000));
  t.diagnostic(JSON.stringify({ scenario: 'non-resumed-attach', before, after: f.position(), resets: p.flow.stats.resets }));
  assert.equal(p.flow.stats.resets, 1);
  assert.equal(p.term.buffer.active.viewportY, 0);
  assert.ok(f.top().startsWith('ROW-010095-'));
  assert.deepEqual(f.notices, [], '普通非续传 attach 不冒充 gap 通知');
});

test('gap 回放保留既有首行恢复与重新同步通知', async t => {
  const f = fixture(t), { p } = f;
  await f.attach(lines(120));
  p.term.scrollToLine(40);
  p.resync = { dropped: 123 };
  p.flow.gap();
  await f.attach(lines(120, 1000));
  assert.equal(p.term.buffer.active.viewportY, 0);
  assert.deepEqual(f.notices, [123]);
  assert.equal(p.flow.stats.gaps, 1);
});

test('LRU 释放并恢复后，回看用户落在回放首行而不是底部', async t => {
  const f = fixture(t, { scrollback: 5000 }), { p } = f;
  await f.attach(lines(5100));
  p.term.scrollToLine(100);
  const before = f.position(), oldTerm = p.term;
  p.release();
  p.revive();
  assert.notEqual(p.term, oldTerm);
  assert.equal(f.connections(), 1);
  await f.attach(lines(5100, 20000));
  t.diagnostic(JSON.stringify({ scenario: 'released-and-revived', before, after: f.position() }));
  assert.equal(p.term.buffer.active.viewportY, 0);
  assert.ok(f.top().startsWith('ROW-020095-'));
  assert.deepEqual(f.notices, [], 'LRU 重建不显示 gap 通知');
});

test('底部用户在行数与列宽 resize 后继续跟随最新输出', async t => {
  const f = fixture(t, { scrollback: 300 }), { p } = f;
  await f.attach(lines(120));
  for (const [cols, rows] of [[10, 6], [20, 10], [20, 6]]) {
    p.resizeScreen(cols, rows);
    assert.equal(p.term.buffer.active.viewportY, p.term.buffer.active.baseY);
  }
  await f.output(lines(5, 120));
  assert.equal(p.term.buffer.active.viewportY, p.term.buffer.active.baseY);
  assert.ok(f.top().length > 0);
});

test('重建画面时，底部用户在新输出末尾保持跟随', async t => {
  for (const kind of ['non-resumed-attach', 'released-and-revived']) await t.test(kind, async t => {
    const f = fixture(t), { p } = f;
    await f.attach(lines(120));
    assert.equal(p.term.buffer.active.viewportY, p.term.buffer.active.baseY);
    if (kind === 'released-and-revived') { p.release(); p.revive(); }
    await f.attach(lines(120, 1000));
    assert.equal(p.term.buffer.active.viewportY, p.term.buffer.active.baseY);
    assert.ok(f.top().length > 0);
  });
});

// Export the actual vendored Viewport, keeping its methods and buffer events.
// Only element geometry and frame delivery are controlled by this fixture.
async function viewportFixture(t, { term: existing, ...options } = {}) {
  const file = new URL('../../vendor/xterm/xterm.mjs', import.meta.url);
  const source = fs.readFileSync(file, 'utf8').replace("from './deferred-reflow.mjs'",
    `from ${JSON.stringify(new URL('./deferred-reflow.mjs', file).href)}`);
  const { Viewport } = await import('data:text/javascript;base64,' + Buffer.from(source + '\nexport { zt as Viewport };').toString('base64'));
  const term = existing || new Terminal({ allowProposedApi: true, cols: 20, rows: 6, scrollback: 300, ...options });
  const service = term._core._bufferService, viewport = Object.create(Viewport.prototype);
  const frames = [], events = [], dimensions = { css: { cell: { height: 18 }, canvas: { height: 108 } } };
  let scrollTop = 0, scrollHeight = 108, height = 108;
  const setTop = next => {
    next = Math.max(0, Math.min(next, scrollHeight - height));
    if (next === scrollTop) return;
    scrollTop = next;
    viewport._handleScroll({ scrollTop });
  };
  Object.assign(viewport, {
    _bufferService: service,
    _renderService: { dimensions, addRefreshCallback: fn => frames.push(fn) },
    _scrollableElement: {
      getScrollPosition: () => ({ scrollTop }),
      setScrollPosition: x => setTop(x.scrollTop),
      setScrollDimensions: x => { ({ scrollHeight, height } = x); setTop(scrollTop); },
    },
    _onRequestScrollLines: { fire: delta => service.scrollLines(delta, false) },
    _isSyncing: false, _isHandlingScroll: false, _suppressOnScrollHandler: false,
  });
  const bindings = [
    service.onResize(() => { dimensions.css.canvas.height = term.rows * 18; viewport.queueSync(); }),
    service.onScroll(y => { events.push(y); viewport._sync(); }),
    service.buffers.onBufferActivate(() => { viewport._latestYDisp = undefined; viewport.queueSync(); }),
  ];
  term._core._viewport = viewport;
  t.after(() => {
    term._core._viewport = null;
    for (const binding of bindings) binding.dispose();
    if (!existing) term.dispose();
    frames.length = 0;
  });
  viewport._sync();
  return {
    term, events,
    flush() { for (const fn of frames.splice(0)) fn(); },
    position: () => ({ buffer: term.buffer.active.viewportY, scrollbar: scrollTop / 18, cached: viewport._latestYDisp }),
    aligned(y = term.buffer.active.viewportY) { assert.deepEqual(this.position(), { buffer: y, scrollbar: y, cached: y }); },
  };
}

test('resize 同步真实 Viewport，首次滚轮和一次到底使用恢复后的锚点', async t => {
  const f = await viewportFixture(t), { term } = f;
  term.write(lines(120)); await drain(term); f.flush();
  term.scrollToLine(40); f.flush(); f.aligned(40);
  term.resize(10, 6);
  f.aligned(80); // No frame refresh between resize and the first user action.
  assert.equal(f.events.at(-1), 80);
  term.scrollLines(1); f.aligned(81);
  term.scrollLines(-1); f.aligned(80);
  f.flush(); f.aligned(80); // A previously queued sync cannot restore the old cache.
  term.scrollToBottom(); f.aligned(235);
  f.flush(); f.aligned(235);
  term.resize(20, 10); f.aligned(term.buffer.active.baseY);
  term.write(lines(5, 120)); await drain(term); f.flush(); f.aligned(term.buffer.active.baseY);
});

test('scrollback 增大、缩小保留物理续行，裁切后同步最近幸存行', async t => {
  const f = await viewportFixture(t, { scrollback: 5000 }), { term } = f;
  const resizes = [];
  term.onResize(size => resizes.push(size));
  const wrapped = Array.from({ length: 40 }, (_, i) => ['A', 'B', 'C'].map(part => `${String(i).padStart(3, '0')}-${part}-`.padEnd(20, part)).join('') + '\r\n').join('');
  term.write(wrapped); await drain(term); f.flush();
  term.scrollToLine(31); f.flush();
  const before = rowText(term, 31);
  assert.ok(before.startsWith('010-B-'));
  assert.equal(term.buffer.active.getLine(31).isWrapped, true);
  term.options.scrollback = 10000;
  assert.equal(resizes.length, 0, '修改 scrollback 不产生 PTY resize 事件');
  assert.equal(term.options.scrollback, 10000); f.aligned(31);
  assert.equal(rowText(term, term.buffer.active.viewportY), before);
  term.resize(20, 10); f.aligned(31);
  assert.equal(resizes.length, 1);
  assert.equal(rowText(term, term.buffer.active.viewportY), before);
  const oldLength = term.buffer.active.length;
  term.options.scrollback = 100;
  assert.equal(resizes.length, 1);
  f.aligned(31 - (oldLength - term.buffer.active.length));
  assert.equal(rowText(term, term.buffer.active.viewportY), before);
  term.options.scrollback = 20; f.aligned(0);
  assert.equal(term.buffer.active.length, 20 + term.rows);
  assert.ok(rowText(term, 0).length > 0);
  assert.equal(term.markers.length, 0);
  term.scrollLines(1); f.aligned(1);
  term.scrollToBottom(); f.aligned(term.buffer.active.baseY);
  term.options.scrollback = 0; f.aligned(0);
  term.options.scrollback = 10000;
  term.write(lines(5)); await drain(term); f.flush(); f.aligned(term.buffer.active.baseY);
});

test('半行 stdout 的 saved cursor、阅读锚点及 Viewport 同步跨 fit 和 N 设置保留', { timeout: 5000 }, async t => {
  const f = fixture(t, { scrollback: 5000, batched: true }), { p } = f;
  await f.attach(lines(120) + 'abcdefghijklmnopqr\x1b7');
  const v = await viewportFixture(t, { term: p.term });
  p.term.scrollToLine(40); v.flush(); v.aligned(40);
  const before = f.top();
  await f.localResize(13, 6); v.aligned();
  assert.equal(f.top(), before.slice(0, 13));
  const marker = p.term.registerMarker(p.term.buffer.active.viewportY - p.term.buffer.active.baseY - p.term.buffer.active.cursorY);
  for (const n of [10000, 20000, 5000]) {
    p.term.options.scrollback = n;
    v.aligned(marker.line);
    assert.equal(p.term._core._bufferService.buffer.lines.maxLength, n + 6);
  }
  await f.output('\x1b8!\r\n'); v.aligned(marker.line);
  assert.ok(extractText(p.term.buffer.normal, p.term.cols).endsWith('abcdefghijklmnopqr!'));
  assert.equal(f.top(), before.slice(0, 13));
  await f.localResize(20, 8); v.aligned(marker.line);
  assert.equal(f.top(), before);
  p.term.scrollLines(1); v.aligned(marker.line + 1);
  p.scrollToBottom(); v.aligned(p.term.buffer.normal.baseY);
  await f.output('NEXT\r\n'); v.aligned(p.term.buffer.normal.baseY);
  marker.dispose();
});

test('回放半行跨 resize 与 settings 时不消费 readBack，只有有效 ready 恢复阅读', { timeout: 5000 }, async t => {
  const f = fixture(t, { scrollback: 5000, batched: true }), { p } = f;
  await f.attach(lines(120)); p.term.scrollToLine(40);
  const v = await viewportFixture(t, { term: p.term }), ready = [];
  p.blocks.feed = (data, done) => p.write(data, () => ready.push(done));
  f.attachQueued(lines(120, 1000) + 'abcdefghijklmnopqr\x1b7');
  await f.flush();
  assert.equal(p.readBack, true); assert.equal(p.syncing, true);
  p.resizeScreen(10, 6); await f.flush();
  p.term.options.scrollback = 20000;
  await f.output('\x1b8!\r\n'); v.aligned();
  assert.equal(p.readBack, true);
  assert.ok(extractText(p.term.buffer.normal, p.term.cols).endsWith('abcdefghijklmnopqr!'));
  for (const done of ready.splice(0)) done();
  assert.equal(p.readBack, false); assert.equal(p.syncing, false); v.aligned(0);
  p.scrollToBottom(); v.aligned(p.term.buffer.normal.baseY);
});

test('扩容 wrapped 前缀跨分批物理编辑、resize 与 LF 保留 readBack 和阅读 marker', { timeout: 5000 }, async t => {
  const f = fixture(t, { scrollback: 5000, batched: true }), { p } = f;
  await f.attach(lines(120)); p.term.scrollToLine(40);
  const v = await viewportFixture(t, { term: p.term }), ready = [];
  p.blocks.feed = (data, done) => p.write(data, () => ready.push(done));
  f.attachQueued(lines(120, 1000) + 'abcdefghijklmnopqrstuvwxy');
  await f.flush();
  assert.equal(p.readBack, true); assert.equal(p.syncing, true);
  p.resizeScreen(10, 6); await f.flush();
  p.resizeScreen(40, 6); await f.flush();
  const marker = p.term.registerMarker(p.term.buffer.active.viewportY - p.term.buffer.active.baseY - p.term.buffer.active.cursorY);
  const anchor = f.top();
  await f.output(`\x1b[${p.term.buffer.active.cursorY};30H!\x1b7`);
  await f.output('?');
  assert.ok(extractText(p.term.buffer.normal, p.term.cols).endsWith('abcdefghijklmnopqrst         !?uvwxy'));
  assert.equal(p.readBack, true); v.aligned(marker.line);
  p.resizeScreen(7, 6); await f.flush();
  p.resizeScreen(50, 6); await f.flush();
  await f.output('\x1b8X\r\n');
  assert.ok(extractText(p.term.buffer.normal, p.term.cols).endsWith('abcdefghijklmnopqrst         !X\nuvwxy'));
  assert.equal(p.readBack, true); assert.equal(p.syncing, true);
  assert.equal(rowText(p.term, marker.line), anchor); v.aligned(marker.line);
  for (const done of ready.splice(0)) done();
  assert.equal(p.readBack, false); assert.equal(p.syncing, false); v.aligned(0);
  marker.dispose();
});

for (const window of ['batch', 'parser']) {
  for (const kind of ['reset', 'lru']) test(`连续 ${kind} 跨 ${window} 窗口保留阅读意图，只由有效 ready 消费`, async t => {
    const f = fixture(t, { scrollback: 300, batched: true }), { p } = f;
    await f.attach(lines(120)); p.term.scrollToLine(40);
    let oldDone;
    const feed = p.blocks.feed;
    p.blocks.feed = (data, done) => { oldDone = done; feed(data, done); };
    if (kind === 'lru') { p.release(); p.revive(); }
    f.attachQueued(lines(120, 1000));
    const staleReady = oldDone;
    assert.equal(p.readBack, true);
    if (window === 'parser') f.batch.flushAll();
    if (kind === 'lru') { p.release(); p.revive(); }
    f.attachQueued(lines(120, 2000));
    assert.equal(p.readBack, true);
    staleReady(); // The previous TermFlow epoch must not consume this intent.
    assert.equal(p.readBack, true); assert.equal(p.syncing, true);
    await f.flush();
    assert.equal(p.term.buffer.active.viewportY, 0);
    assert.equal(p.readBack, false); assert.equal(p.syncing, false);
    assert.equal(f.batch.pending, 0);
    assert.deepEqual(f.notices, []);
    const first = f.top();
    await f.output(lines(5, 3000)); assert.equal(f.top(), first);
    p.scrollToBottom();
    await f.attach(lines(120, 4000));
    assert.equal(p.term.buffer.active.viewportY, p.term.buffer.active.baseY);
  });

  test(`用户主动到底覆盖 ${window} 中未完成回放的恢复意图`, async t => {
    const f = fixture(t, { scrollback: 300, batched: true }), { p } = f;
    await f.attach(lines(120)); p.term.scrollToLine(40);
    f.attachQueued(lines(120, 1000));
    assert.equal(p.readBack, true);
    if (window === 'parser') f.batch.flushAll();
    p.scrollToBottom(); // Also works while the replacement buffer is empty.
    assert.equal(p.readBack, false);
    f.attachQueued(lines(120, 2000));
    await f.flush();
    assert.equal(p.term.buffer.active.viewportY, p.term.buffer.active.baseY);
    assert.equal(p.readBack, false);
  });
}

test('真实 Viewport 用户滚到底部取消恢复，回放输出同步保留意图', async t => {
  const f = fixture(t, { scrollback: 300, batched: true }), { p } = f;
  await f.attach(lines(120));
  const v = await viewportFixture(t, { term: p.term });
  p.term.scrollToLine(40); v.flush();
  const ready = [];
  p.blocks.feed = (data, done) => p.write(data, () => ready.push(done));
  f.attachQueued(lines(120, 1000));
  await f.flush(); v.flush();
  assert.equal(p.syncing, true);
  assert.equal(p.readBack, true, '回放的输出滚动不改变用户意图');
  p.term.scrollLines(-1); v.aligned(p.term.buffer.active.baseY - 1);
  p.term.scrollLines(1); v.aligned(p.term.buffer.active.baseY);
  assert.equal(p.readBack, false);
  assert.equal(ready.length, 1);
  ready[0](); v.flush();
  assert.equal(p.syncing, false);
  v.aligned(p.term.buffer.active.baseY);
});

test('CSI 3 J 清除新输出与顶部截断提示，并在回放期间保留 readBack 意图', async t => {
  const f = fixture(t, { scrollback: 100, cols: 20, rows: 6 }), { p } = f;
  await f.attach(lines(120));
  p.term.scrollToTop();
  await f.output(lines(10, 120));
  f.flushFrames();
  assert.equal(p.term.buffer.active.viewportY, 0);
  assert.ok(p.term.buffer.active.baseY > 0);
  assert.equal(p.newOut.hidden, false, '回看时有新输出提示');
  assert.equal(p.topNote.hidden, false, '顶部满 scrollback 时显示更早输出提示');

  await f.output('\x1b[3J');
  f.flushFrames();
  assert.equal(p.term.buffer.active.baseY, 0);
  assert.equal(p.term.buffer.active.viewportY, 0);
  assert.equal(p.newOut.hidden, true, 'CSI 3 J 后清除新输出提示');
  assert.equal(p.topNote.hidden, true, 'CSI 3 J 后清除顶部截断提示');

  await f.output(lines(15, 200));
  f.flushFrames();
  assert.ok(p.term.buffer.active.baseY > 0);
  assert.equal(p.term.buffer.active.viewportY, p.term.buffer.active.baseY, 'CSI 3 J 后新输出恢复自动跟随');
  assert.equal(p.newOut.hidden, true);

  // 回放期间如果远端输出包含 CSI 3 J，不得误消费 pending readBack（_isHandlingScroll === false）。
  const f2 = fixture(t, { scrollback: 100, cols: 20, rows: 6, batched: true });
  await f2.attach(lines(120));
  const v2 = await viewportFixture(t, { term: f2.p.term });
  f2.p.term.scrollToLine(40); v2.flush();
  const ready = [];
  f2.p.blocks.feed = (data, done) => f2.p.write(data, () => ready.push(done));
  f2.attachQueued(lines(30, 500) + '\x1b[3J' + lines(30, 600));
  await f2.flush(); v2.flush();
  assert.equal(f2.p.readBack, true, 'CSI 3 J 属于输出驱动，不取消待恢复的 readBack');
  assert.equal(ready.length, 1);
  ready[0](); v2.flush();
  assert.equal(f2.p.readBack, false);
  v2.aligned(0);
});

import test from 'node:test';
import assert from 'node:assert/strict';
import { summarize, over, deltaOf, termDelta, perSecond, findings, buildReport, resultOf, terminalBufferSnapshot, TIMER_MS } from '../../js/perfdiag-model.js';
import { Terminal } from '../../vendor/xterm/xterm.mjs';

const pane = (term, extra = {}) => ({
  hostID: 'host-a', id: 'terminal-a', key: 'terminal:terminal-a', ws: 'workspace-a',
  visible: true, opened: true, released: false, term, ...extra,
});
const fixtureTerm = () => ({
  options: { scrollback: 10000 }, rows: 30,
  buffer: { normal: { baseY: 5000, length: 5030 }, active: { type: 'normal', baseY: 5000, length: 5030 } },
});

test('terminal buffer: normal history, screen height and total rows stay distinct from the setting', () => {
  const term = fixtureTerm();
  term.buffer.normal.getLine = () => assert.fail('must not read terminal content');
  term.buffer.active.getCell = () => assert.fail('must not read terminal content');
  const b = terminalBufferSnapshot(pane(term), 5000);
  assert.deepEqual(b, {
    hostID: 'host-a', id: 'terminal-a', key: 'terminal:terminal-a', ws: 'workspace-a',
    visible: true, opened: true, released: false,
    settingsScrollback: 5000, scrollback: 10000, normal: { baseY: 5000, length: 5030 },
    rows: 30, activeBuffer: 'normal', unavailableReason: null,
  });
  const numbers = resultOf({ terminalBuffers: [b] }).numbers;
  assert.match(numbers.at(-1)[1], /设置目标 5000 行；实例回看上限 10000 行/);
  assert.match(numbers.at(-1)[1], /历史区 baseY 5000 行；屏幕 rows 30 行；normal 总行数 length 5030 行/);
  assert.doesNotMatch(JSON.stringify(b), /getLine|getCell/);
});

test('terminal buffer: alternate screen keeps normal history; later resizes cannot change an earlier snapshot', () => {
  const term = fixtureTerm();
  term.buffer.active = { type: 'alternate', baseY: 0, length: 30 };
  const before = terminalBufferSnapshot(pane(term, { visible: false }), 5000);
  assert.equal(before.activeBuffer, 'alternate');
  assert.equal(before.normal.baseY, 5000);
  assert.equal(before.normal.length, 5030);
  term.rows = 48;
  term.buffer.normal.baseY = 4982;
  term.buffer.normal.length = 5030;
  const after = terminalBufferSnapshot(pane(term, { visible: false }), 5000);
  assert.equal(after.rows, 48);
  assert.equal(after.normal.baseY, 4982);
  assert.equal(before.rows, 30);
  assert.equal(before.normal.baseY, 5000);
  assert.match(resultOf({ terminalBuffers: [after] }).numbers.at(-1)[1], /隐藏缓存.*当前屏 alternate/);
});

test('terminal buffer: uninitialized, unopened and released instances retain reasons and unknown values', () => {
  const uninitialized = terminalBufferSnapshot(pane(null, { opened: false, visible: false }), 5000);
  assert.equal(uninitialized.unavailableReason, 'not-initialized');
  assert.equal(uninitialized.scrollback, null);
  assert.deepEqual(uninitialized.normal, { baseY: null, length: null });
  assert.equal(uninitialized.rows, null);
  assert.equal(uninitialized.activeBuffer, null);

  const unopened = terminalBufferSnapshot(pane({ options: { scrollback: 5000 } }, { opened: false }), 5000);
  assert.equal(unopened.unavailableReason, 'not-opened');
  assert.equal(unopened.scrollback, 5000);
  assert.equal(unopened.normal.baseY, null);
  assert.match(resultOf({ terminalBuffers: [unopened] }).numbers.at(-1)[1], /未打开.*历史区 baseY 不可用.*实例未打开/);

  const disposed = new Proxy({}, { get() { assert.fail('released instance must not be read'); } });
  const released = terminalBufferSnapshot(pane(disposed, { released: true, opened: false }), 5000);
  assert.equal(released.unavailableReason, 'released');
  assert.equal(released.rows, null);
  assert.equal(released.scrollback, null);
  assert.match(resultOf({ terminalBuffers: [released] }).numbers.at(-1)[1], /已释放.*实例已释放/);
});

test('terminal buffer: zero is a real value; missing, non-finite and invalid public values stay unavailable', () => {
  const term = { options: { scrollback: 0 }, rows: 24, buffer: { normal: { baseY: 0, length: 24 }, active: { type: 'normal' } } };
  const empty = terminalBufferSnapshot(pane(term), 0);
  assert.equal(empty.scrollback, 0);
  assert.equal(empty.normal.baseY, 0);
  assert.equal(empty.unavailableReason, null);
  assert.match(resultOf({ terminalBuffers: [empty] }).numbers.at(-1)[1], /设置目标 0 行；实例回看上限 0 行；normal 历史区 baseY 0 行/);
  term.options.scrollback = NaN;
  term.rows = undefined;
  term.buffer.normal = { baseY: -1, length: Infinity };
  term.buffer.active.type = 'unknown';
  const invalid = terminalBufferSnapshot(pane(term), undefined);
  assert.equal(invalid.settingsScrollback, null);
  assert.equal(invalid.scrollback, null);
  assert.equal(invalid.rows, null);
  assert.deepEqual(invalid.normal, { baseY: null, length: null });
  assert.equal(invalid.activeBuffer, null);
  assert.equal(invalid.unavailableReason, 'public-values-unavailable');
});

test('terminal buffer: bundled xterm reports wrapped physical rows, resize and alternate state without DOM or text reads', async (t) => {
  const term = new Terminal({ cols: 8, rows: 3, scrollback: 5, allowProposedApi: true });
  t.after(() => term.dispose());
  const write = (s) => new Promise((resolve) => term.write(s, resolve));
  // The instance has public buffers before open(); opening/rendering is never
  // needed for diagnostics of a hidden, parsing terminal.
  const p = pane(term, { opened: false, visible: false });
  await write('PRIVATE-FIXTURE-CONTENT\r\n'.repeat(2));
  const wrapped = terminalBufferSnapshot(p, 5000);
  // Two logical output lines wrap into six physical rows plus the current
  // blank row: four history rows and three screen rows.
  assert.equal(wrapped.normal.baseY, 4);
  assert.equal(wrapped.normal.length, 7);
  await write('PRIVATE-FIXTURE-CONTENT\r\n'.repeat(8));
  const normal = terminalBufferSnapshot(p, 5000);
  assert.equal(normal.scrollback, 5);
  assert.equal(normal.normal.baseY, 5);
  assert.equal(normal.rows, 3);
  assert.equal(normal.normal.length, 8);
  assert.equal(normal.opened, false);
  assert.equal(normal.unavailableReason, null);
  assert.doesNotMatch(JSON.stringify(normal), /PRIVATE-FIXTURE-CONTENT/);

  await write('\x1b[?1049h');
  const alternate = terminalBufferSnapshot(p, 5000);
  assert.equal(alternate.activeBuffer, 'alternate');
  assert.deepEqual(alternate.normal, normal.normal);
  term.resize(4, 5);
  const resized = terminalBufferSnapshot(p, 5000);
  assert.equal(resized.rows, 5);
  assert.equal(resized.normal.baseY, term.buffer.normal.baseY);
  assert.equal(resized.normal.length, term.buffer.normal.length);
  assert.equal(normal.rows, 3);
  await write('\x1b[?1049l');
  assert.equal(terminalBufferSnapshot(p, 5000).activeBuffer, 'normal');
});

test('summarize: nearest-rank percentiles, ignores non-finite values', () => {
  const s = summarize([...Array.from({ length: 100 }, (_, i) => i + 1), NaN, undefined]);
  assert.deepEqual(s, { n: 100, mean: 50.5, p50: 50, p95: 95, p99: 99, max: 100 });
  assert.deepEqual(summarize([]), { n: 0 });
  assert.equal(summarize([7]).p99, 7);
});

test('over: counts values above each limit', () => {
  assert.deepEqual(over([10, 60, 120, 700, 2000], [50, 100, 500, 1000]), { gt50: 4, gt100: 3, gt500: 2, gt1000: 1 });
});

test('deltaOf / termDelta: only what moved; a terminal opened in the window counts from zero', () => {
  assert.deepEqual(deltaOf({ a: 1, b: 5 }, { a: 4, b: 5, c: 2 }), { a: 3, c: 2 });
  assert.deepEqual(termDelta({ t1: { msgs: 2, bytes: 10 } }, { t1: { msgs: 5, bytes: 10 }, t2: { msgs: 1, bytes: 3 } }), { t1: { msgs: 3 }, t2: { msgs: 1, bytes: 3 } });
  assert.deepEqual(perSecond({ 'render.sidebar': 40 }, 20000), { 'render.sidebar': 2 });
});

test('findings: names a browser tab drawn at another scale than 100%, with why', () => {
  const view = (tab, pageZoom, magnification = 1, extra = {}) => ({ tab, pageZoom, magnification, w: 815, h: 912, shown: true, ...extra });
  // U148: a console page that needs 1250 px in a pane of 815 px is fitted to 67%.
  const fit = findings({ inner: null, native: { browserViews: [view('tab-a', 1), view('tab-b', 0.67, 1, { mode: 'adaptive', fitMin: 1250 })] }, mainThread: {} });
  assert.equal(fit.length, 1);
  assert.match(fit[0], /tab-b/); assert.match(fit[0], /67%/); assert.match(fit[0], /自适应窗格宽度，页面最小宽度约 1250 px/);
  assert.doesNotMatch(fit[0], /不是自适应/);
  // A level the user chose says so.
  const manual = findings({ inner: null, native: { browserViews: [view('t', 1.25, 1, { mode: 'manual' })] }, mainThread: {} });
  assert.match(manual[0], /125%.*用户为这个站点设的缩放/); assert.doesNotMatch(manual[0], /不是自适应/);
  // A pinch/smart zoom is the user's (A package): named as such, adaptive paused, not flagged.
  assert.match(findings({ inner: null, native: { browserViews: [view('t', 1, 1.35, { mode: 'adaptive' })] }, mainThread: {} })[0], /135%.*触控板捏合\/智能缩放/);
  assert.doesNotMatch(findings({ inner: null, native: { browserViews: [view('t', 1, 1.35, { mode: 'adaptive' })] }, mainThread: {} })[0], /不是自适应/);
  // An adaptive pageZoom outside 67–100% is what the fit cannot produce.
  assert.match(findings({ inner: null, native: { browserViews: [view('t', 0.5, 1, { mode: 'adaptive' })] }, mainThread: {} })[0], /50%.*不是自适应/);
  assert.match(findings({ inner: null, native: { browserViews: [view('t', 1.1, 1, { mode: 'adaptive' })] }, mainThread: {} })[0], /不是自适应/);
  // Two parts that cancel are still reported, with the magnification named as the user's.
  assert.match(findings({ inner: null, native: { browserViews: [view('t', 1.25, 0.8)] }, mainThread: {} })[0], /100%.*触控板捏合/);
  // Float noise and a shell that reports no views are not findings.
  assert.deepEqual(findings({ inner: null, native: { browserViews: [view('t', 1.0004, 0.9996)] }, mainThread: {} }), []);
  assert.deepEqual(findings({ inner: null, native: {}, mainThread: {} }), []);
  assert.deepEqual(findings({ inner: null, native: null, mainThread: {} }), []);
});

test('findings: names the size mismatch, silent shell and jank it measured', () => {
  assert.deepEqual(findings({ inner: { w: 1440, h: 872 }, native: { webView: { w: 1512, h: 872 } }, mainThread: {} }).length, 1);
  assert.deepEqual(findings({ inner: { w: 1512, h: 872 }, native: { webView: { w: 1512, h: 872 } }, mainThread: {} }), []);
  const f = findings({ inner: null, native: null, mainThread: { nativeRtt: { sent: 10, answered: 3 }, timers: { lateness: { n: 900, p95: 250, max: 4000 } } } });
  assert.equal(f.length, 2);
  assert.match(f[0], /10 次探测只回了 3 次/);
  assert.match(f[1], /p95 250 ms/);
});

test('findings: the shell\'s own diagnostics (a corrupt local preference) are kept', () => {
  // S-12: the decode failure is backed up in the shell; 性能诊断 must say it.
  const f = findings({
    inner: null, mainThread: {},
    native: { diagnostics: ['本地偏好 loom.browser.zoom.x 解码失败，原值已备份到 loom.browser.zoom.x.corrupt；本次按空值继续。', 42, ''] },
  });
  assert.equal(f.length, 1);
  assert.match(f[0], /loom\.browser\.zoom\.x\.corrupt/);
  assert.deepEqual(findings({ inner: null, native: { diagnostics: [] }, mainThread: {} }), []);
});

test('buildReport: shape of the stored document', () => {
  const r = buildReport({
    startedAt: Date.UTC(2026, 10, 3, 7, 0, 0), ms: 20003.4,
    page: { native: true }, layout: { inner: { w: 1, h: 1 } },
    timers: [1, 2, 3], frames: [16, 17], longtasks: { supported: false, n: 0, totalMs: 0, maxMs: 0 },
    nativeRtt: { sent: 2, answered: 2, rtt: [4, 6] }, native: { webView: { w: 1, h: 1 } },
    counters: { before: { 'bridge.layoutSave': 1 }, after: { 'bridge.layoutSave': 41, 'render.tabs': 20 } },
    terminals: { before: {}, after: { t1: { msgs: 5 } } },
    dom: { nodes: 10 }, heap: null, local: null, panes: [],
  });
  assert.equal(r.schema, 1);
  assert.equal(r.startedAt, '2026-11-03T07:00:00.000Z');
  assert.equal(r.durationMs, 20003);
  assert.equal(r.mainThread.timers.intervalMs, TIMER_MS);
  assert.equal(r.mainThread.timers.lateness.max, 3);
  assert.equal(r.mainThread.frames.count, 3);
  assert.equal(r.mainThread.nativeRtt.rtt.p50, 4);
  assert.deepEqual(r.counters.delta, { 'bridge.layoutSave': 40, 'render.tabs': 20 });
  assert.equal(r.counters.perSecond['bridge.layoutSave'], 2);
  assert.deepEqual(r.terminals, { t1: { msgs: 5 } });
  assert.equal(r.layout.native.webView.w, 1);
  assert.doesNotThrow(() => JSON.stringify(r));
});

test('resultOf: the dialog shows the findings and the key numbers, or says nothing stood out', () => {
  const report = {
    durationMs: 20012,
    findings: ['页面主线程抖动明显：定时器迟到 p95 180 ms，最大 1300 ms'],
    mainThread: { timers: { lateness: { n: 900, p95: 180, max: 1300 } }, longtasks: { supported: true, n: 7, maxMs: 412 } },
    panes: [{ kind: 'terminal' }, { kind: 'terminal' }, { kind: 'browser' }, { kind: 'phone' }], terminalBuffers: [],
  };
  assert.deepEqual(resultOf(report), {
    seconds: 20,
    findings: ['页面主线程抖动明显：定时器迟到 p95 180 ms，最大 1300 ms'],
    numbers: [['定时器迟到 p95 / 最大', '180 ms / 1300 ms'], ['长任务', '7 次，最长 412 ms'], ['普通终端池（不含任务过程窗格）', '0 个'], ['浏览器窗格', '1 个']],
  });
  // WebKit has no long task entries; an empty sample has no lateness numbers.
  const quiet = resultOf({ durationMs: 1200, findings: [], mainThread: { timers: { lateness: { n: 0 } }, longtasks: { supported: false } }, panes: [], terminalBuffers: [] });
  assert.deepEqual(quiet.findings, ['这 1 秒里没发现明显问题']);
  assert.equal(resultOf({}).numbers[2][1], '未采集', 'an absent pool snapshot is not a zero count');
  assert.deepEqual(quiet.numbers, [['定时器迟到 p95 / 最大', '—'], ['长任务', '这个浏览器不提供'], ['普通终端池（不含任务过程窗格）', '0 个'], ['浏览器窗格', '0 个']]);
});

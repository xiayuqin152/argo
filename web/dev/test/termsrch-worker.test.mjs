import test from 'node:test';
import assert from 'node:assert/strict';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { SearchAddon as OriginalAddon } from '../../vendor/xterm/addon-search.mjs';
import { SearchAddon } from '../../js/termsrch-addon.js';
import { SearchWorkerClient, SearchCancelled } from '../../js/termsrch-client.js';
import { readSearchBuffer } from '../../js/termsrch-reader.js';
import { NodeSearchWorker } from '../termsrch-worker-node.mjs';
import { stubSelection } from '../termsrch-selection-stub.mjs';
import { createTerminalSearchWorker } from '../../js/host-client.js';

const theme = { matchBackground: '#ff0', activeMatchBackground: '#f00' };
const options = { incremental: true, decorations: theme };
const write = (term, text) => new Promise((resolve) => term.write(text, resolve));
async function fixture(t, output = 'needle\r\nneedle\r\nneedle', extra = {}) {
  const { terminalOptions, ...searchOptions } = extra;
  const term = new Terminal({ allowProposedApi: true, cols: 12, rows: 3, scrollback: 20000, ...terminalOptions });
  stubSelection(term);
  const workers = [];
  const addon = new SearchAddon({ workerFactory: () => { const worker = new NodeSearchWorker(); workers.push(worker); return worker; }, ...searchOptions });
  term.loadAddon(addon);
  await write(term, output);
  t.after(async () => {
    term.dispose();
    await Promise.all(workers.map((worker) => worker.exited));
    assert.ok(workers.every((worker) => worker.terminated && Number.isInteger(worker.exitCode)), 'every started worker terminated and joined');
  });
  return { term, addon, workers };
}
const selected = (addon) => addon._resultTracker.selectedDecoration?.match || null;
const hits = (addon) => addon._resultTracker.searchResults.map(({ row, col, size, term }) => ({ row, col, size, term }));

test('worker search preserves the pinned addon navigation and highlighting', async (t) => {
  const cases = [
    ['literal overlaps', 'banana banana', 'ana', {}, 4],
    ['case sensitive', 'Needle needle\r\nneedle', 'needle', { caseSensitive: true }, 2],
    ['regex and reverse overlap', 'aaaa ab aa\r\naaaa', 'a+', { regex: true }, null],
    ['anchored regex', 'abc abc\r\nabc', '^abc', { regex: true }, null],
    ['zero-width regex', 'abc\r\nabc', '^', { regex: true }, 0],
    ['hard newline is not addon multiline', 'one\r\ntwo', 'one\\s+two', { regex: true }, 0],
    ['soft wrap and Unicode', '12345678901中文😀e\u0301 needle\r\n中文😀e\u0301 needle', '中文😀e\u0301', {}, 2],
    ['Unicode regex', '中文😀e\u0301 中文😀e\u0301\r\n中文', '(中文|😀|e\u0301)', { regex: true }, null],
    ['literal and regex whitespace', 'space\u3000\r\nspace ', 'space\u3000', {}, 1],
    // The pinned engine stops this logical line at its first non-whole-word
    // candidate; preserve that existing addon behavior during offloading.
    ['whole-word', 'a aa a\r\na', 'a', { wholeWord: true }, 2],
  ];
  for (const [name, output, query, opts, expected] of cases) await t.test(name, async (t) => {
    const f = await fixture(t, output);
    const originalTerm = new Terminal({ allowProposedApi: true, cols: f.term.cols, rows: f.term.rows, scrollback: 20000 });
    stubSelection(originalTerm);
    const original = new OriginalAddon(); originalTerm.loadAddon(original);
    t.after(() => originalTerm.dispose());
    await write(originalTerm, output);
    for (const direction of [1, 1, -1, -1, 1]) {
      const method = direction > 0 ? 'findNext' : 'findPrevious';
      const want = original[method](query, { ...options, ...opts });
      const got = await f.addon[method](query, { ...options, ...opts });
      assert.equal(got, want);
      assert.deepEqual(selected(f.addon), selected(original));
      assert.deepEqual(f.term.getSelectionPosition(), originalTerm.getSelectionPosition());
      assert.deepEqual(hits(f.addon), hits(original));
      if (expected != null) assert.equal(hits(f.addon).length, expected);
    }
  });
});

test('worker deadline leaves the reader responsive and the next query succeeds', async (t) => {
  const f = await fixture(t, 'a'.repeat(32) + '!', { deadline: 500 });
  await f.addon.findNext('a', options); // warm the actual worker and addon import
  const worker = f.workers[0];
  let ticks = 0;
  const timer = setInterval(() => ticks++, 10);
  t.after(() => clearInterval(timer));
  const start = performance.now();
  const slow = f.addon.findNext('^(a+)+$', { ...options, regex: true });
  const rejected = assert.rejects(slow, /超时/);
  await worker.waitForRequest();
  await rejected;
  clearInterval(timer);
  assert.ok(ticks >= 5, `reader responded ${ticks} times while regex was running`);
  assert.ok(performance.now() - start < 1500);
  assert.equal(worker.terminated, true);
  await worker.exited;
  assert.equal(await f.addon.findNext('!', options), true);
  assert.equal(f.term.getSelection(), '!');
});

test('changing a query terminates a running regex instead of queuing behind it', async (t) => {
  const f = await fixture(t, 'a'.repeat(32) + '!');
  await f.addon.findNext('a', options);
  const slow = f.addon.findNext('^(a+)+$', { ...options, regex: true });
  const rejected = assert.rejects(slow, SearchCancelled);
  await f.workers[0].waitForRequest();
  assert.equal(await f.addon.findNext('!', options), true);
  await rejected;
  assert.equal(f.workers[0].terminated, true);
  assert.equal(f.term.getSelection(), '!');
});

test('source changes, close and dispose retire pending results', async (t) => {
  for (const mutation of ['output', 'scrollback output', 'resize', 'clear', 'reset', 'alternate', 'close', 'dispose']) await t.test(mutation, async (t) => {
    const f = await fixture(t, 'a'.repeat(32) + '!');
    await f.addon.findNext('a', options);
    const slow = f.addon.findNext('^(a+)+$', { ...options, regex: true });
    const rejected = assert.rejects(slow, SearchCancelled);
    await f.workers[0].waitForRequest();
    if (mutation === 'output') await write(f.term, 'new');
    if (mutation === 'scrollback output') await write(f.term, '\r\n'.repeat(8) + 'new');
    if (mutation === 'resize') f.term.resize(16, 4);
    if (mutation === 'clear') f.term.clear();
    if (mutation === 'reset') f.term.reset();
    if (mutation === 'alternate') await write(f.term, '\x1b[?1049h');
    if (mutation === 'close') f.addon.clearDecorations();
    if (mutation === 'dispose') f.term.dispose();
    await rejected;
    assert.equal(f.workers[0].terminated, true);
    if (mutation === 'dispose') await assert.rejects(f.addon.findNext('!', options), SearchCancelled);
    else {
      if (mutation === 'reset' || mutation === 'alternate') await write(f.term, 'fresh!');
      assert.equal(await f.addon.findNext('!', options), true, 'a new query reads the changed source');
      assert.equal(f.term.getSelection(), '!');
    }
    f.addon.clearDecorations();
  });
});

test('client rejects late replies from a terminated worker and releases deadline timers', async () => {
  const workers = [];
  const client = new SearchWorkerClient({ workerFactory: () => {
    const worker = { postMessage(request) { this.request = request; }, terminate() { this.terminated = true; } };
    workers.push(worker); return worker;
  } });
  const old = client.run({ query: 'old' });
  const cancelled = assert.rejects(old, SearchCancelled);
  const fresh = client.run({ query: 'new' });
  workers[0].onmessage({ data: { id: workers[0].request.id, result: { wrong: true } } });
  assert.equal(client.pending.id, workers[1].request.id);
  workers[1].onmessage({ data: { id: workers[1].request.id, result: { ok: true } } });
  assert.deepEqual(await fresh, { ok: true });
  await cancelled;
  assert.equal(client.timer, null);
  client.dispose();
  assert.ok(workers.every((worker) => worker.terminated));
  await assert.rejects(client.run({}), SearchCancelled);
});

test('invalid regex, empty query and theme redraw preserve explicit semantics', async (t) => {
  const f = await fixture(t);
  await assert.rejects(f.addon.findNext('[', { ...options, regex: true }), /regular expression|正则/i);
  assert.equal(await f.addon.findNext('needle', options), true);
  await f.addon.findNext('needle', options);
  const before = { selection: f.term.getSelectionPosition(), match: selected(f.addon), view: f.term.buffer.active.viewportY, count: hits(f.addon).length };
  f.term.select(1, 0, 2);
  const user = f.term.getSelectionPosition();
  f.addon.refreshDecorations({ matchBackground: '#00f', activeMatchBackground: '#0f0' });
  assert.deepEqual(f.term.getSelectionPosition(), user);
  assert.equal(f.term.buffer.active.viewportY, before.view);
  assert.deepEqual(selected(f.addon), before.match);
  assert.equal(hits(f.addon).length, before.count);
  const refresh = new Promise((resolve) => {
    const off = f.addon.onDidChangeResults(() => { off.dispose(); resolve(); });
  });
  await write(f.term, '\r\nmore');
  await refresh;
  assert.ok(f.addon._decorationManager._highlightDecorations.every((item) => item.decoration.options.backgroundColor === '#00f'));
  assert.equal(await f.addon.findNext('', options), false);
  assert.equal(hits(f.addon).length, 0);
  assert.equal(f.term.hasSelection(), false);
});

test('navigation reuses a source snapshot and regex compilation until output changes', async (t) => {
  const f = await fixture(t);
  await f.addon.findNext('needle', { ...options, regex: true });
  const snapshot = f.addon.lastRead.snapshot;
  const compiled = f.workers[0].compiled;
  assert.equal(compiled, 1);
  await f.addon.findNext('needle', { ...options, regex: true });
  assert.equal(f.addon.lastRead.snapshot, snapshot);
  assert.equal(f.workers[0].compiled, compiled);
  await f.addon.findPrevious('needle', { ...options, regex: true });
  assert.equal(f.addon.lastRead.snapshot, snapshot);
  assert.equal(f.workers[0].compiled, compiled);
  await write(f.term, ' needle');
  await f.addon.findNext('needle', { ...options, regex: true });
  assert.notEqual(f.addon.lastRead.snapshot, snapshot);
  assert.equal(f.workers.length, 1);
  assert.equal(f.workers[0].compiled, compiled);
});

test('hidden panes coalesce output refreshes into one visible render without dropping history or workers', async (t) => {
  const rows = Array.from({ length: 5000 }, (_, i) => `${i}:` + 'x'.repeat(78));
  rows.push('needle');
  const f = await fixture(t, rows.join('\r\n'), { terminalOptions: { scrollback: 5000, cols: 80, rows: 24 } });
  await f.addon.findNext('needle', options);
  const worker = f.workers[0], requests = worker.requests.length, snapshot = f.addon.lastRead.snapshot;
  assert.equal(f.term.options.scrollback, 5000);

  Object.defineProperty(f.term, 'element', { configurable: true, value: { offsetParent: null } });
  await write(f.term, '\r\n' + 'y'.repeat(80));
  await new Promise(resolve => setTimeout(resolve, 250));
  assert.equal(worker.requests.length, requests, 'hidden output must not start another full search');
  assert.equal(f.addon.refreshTimer, null);
  assert.equal(f.addon.client.worker, worker, 'an idle hidden worker and its compiled cache stay alive');
  assert.equal(f.addon.lastRead.snapshot, snapshot, 'no hidden snapshot is thrown away or replaced');

  f.term.element.offsetParent = {};
  const refreshed = new Promise(resolve => {
    const off = f.addon.onDidChangeResults(() => { off.dispose(); resolve(); });
  });
  f.term._core._onRender.fire({ start: 0, end: f.term.rows - 1 });
  await refreshed;
  assert.equal(worker.requests.length, requests + 1, 'one visible render coalesces all hidden edits');
  assert.equal(f.addon.client.worker, worker);
  assert.notEqual(f.addon.lastRead.snapshot, snapshot);
  assert.equal(f.addon.refreshTimer, null);
});

test('output refresh reuses stable decorations and caps highlight count', async (t) => {
  const f = await fixture(t, Array.from({ length: 1050 }, () => 'needle').join('\r\n'));
  await f.addon.findNext('needle', options);
  assert.equal(hits(f.addon).length, 1000);
  const decorations = f.addon._decorationManager._highlightDecorations.map((item) => item.decoration);
  const refreshed = new Promise((resolve) => {
    const subscription = f.addon.onDidChangeResults((result) => { subscription.dispose(); resolve(result); });
  });
  await write(f.term, '\r\nmore');
  const result = await refreshed;
  assert.equal(result.resultCount, 1000);
  assert.deepEqual(f.addon._decorationManager._highlightDecorations.map((item) => item.decoration), decorations);
});

test('buffer worker returns one hinted target across hard lines and Unicode, and no zero-width target', async (t) => {
  const workers = [];
  const client = new SearchWorkerClient({ workerFactory: () => { const worker = new NodeSearchWorker(); workers.push(worker); return worker; } });
  t.after(async () => { client.dispose(); await Promise.all(workers.map((worker) => worker.exited)); });
  const run = (text, query, extra = {}) => client.run({ kind: 'buffer', text, query,
    lineStarts: [0, ...Array.from(text.matchAll(/\n/g), hit => hit.index + 1)],
    modelURL: new URL('../../js/termsrch-model.js', import.meta.url).href, ...extra });
  assert.deepEqual(await run('中文😀\none\ntwo', 'one\\s+two', { regex: true }), { range: [5, 12] });
  assert.deepEqual(await run('😀😀', '😀', { hint: { occurrence: 1 } }), { range: [2, 4] });
  assert.deepEqual(await run('abc', '^|$', { regex: true }), { range: null });
  assert.deepEqual(await run('abc', '', { regex: true }), { range: null });
});

test('reader retains the complete configured history and sparse Unicode cells', async (t) => {
  const f = await fixture(t, 'wide中文😀e\u0301\r\nASCII');
  const snapshot = readSearchBuffer(f.term);
  assert.equal(snapshot.rows.length, f.term.buffer.active.length);
  assert.ok(Object.keys(snapshot.cells).length);
  assert.ok(snapshot.rows.every((text, y) => /[^\x20-\x7e]/.test(text) || snapshot.cells[y] === undefined));
});

test('long wrapped input is searched in full and closed-bar navigation releases its worker', async (t) => {
  const f = await fixture(t, 'x'.repeat(1_000_000) + 'needle', { terminalOptions: { cols: 80, rows: 24 } });
  assert.equal(await f.addon.findNext('needle', { regex: true }), true);
  assert.equal(f.term.getSelection(), 'needle');
  assert.equal(f.addon.client.worker, null);
  assert.equal(f.workers[0].terminated, true);
  await f.workers[0].exited;
  assert.equal(await f.addon.findNext('needle', { regex: true }), true);
  assert.equal(f.term.getSelection(), 'needle');
  assert.equal(await f.addon.findPrevious('needle', { regex: true }), true);
  assert.equal(f.term.getSelection(), 'needle');
});

test('worker factory delegates its fixed page path to the supplied asset resolver', (t) => {
  const calls = [];
  const paths = [];
  const before = Object.getOwnPropertyDescriptor(globalThis, 'Worker');
  t.after(() => { if (before) Object.defineProperty(globalThis, 'Worker', before); else delete globalThis.Worker; });
  Object.defineProperty(globalThis, 'Worker', { configurable: true, value: class { constructor(...args) { calls.push(args); } } });
  createTerminalSearchWorker((path) => { paths.push(path); return '/js/termsrch-worker.js?v=content-hash'; });
  assert.deepEqual(paths, ['/js/termsrch-worker.js']);
  assert.deepEqual(calls, [['/js/termsrch-worker.js?v=content-hash', { type: 'module', name: 'terminal-search' }]]);
});

test('multi-hundred-row wrapped CJK line preserves exact parity and completes within deadline', { timeout: 10000 }, async (t) => {
  const acute = String.fromCharCode(0x0301);
  const output = `中文测试😀e${acute}ab`.repeat(1600) + '目标needle甲' + '汉字宽度测试'.repeat(600) + '目标needle乙' + '尾段测试'.repeat(300);
  const terminalOptions = { cols: 80, rows: 24, scrollback: 2000 };
  const f = await fixture(t, output, { terminalOptions, deadline: 2000 });
  const originalTerm = new Terminal({ allowProposedApi: true, ...terminalOptions });
  stubSelection(originalTerm);
  const original = new OriginalAddon();
  originalTerm.loadAddon(original);
  t.after(() => originalTerm.dispose());
  await write(originalTerm, output);
  assert.ok(f.term.buffer.active.length >= 300, `expected >= 300 wrapped rows, got ${f.term.buffer.active.length}`);

  const started = performance.now();
  for (const direction of [1, 1, -1, -1, 1]) {
    const method = direction > 0 ? 'findNext' : 'findPrevious';
    const want = original[method]('目标needle', options);
    const got = await f.addon[method]('目标needle', options);
    assert.equal(got, want);
    assert.deepEqual(selected(f.addon), selected(original));
    assert.deepEqual(f.term.getSelectionPosition(), originalTerm.getSelectionPosition());
    assert.deepEqual(hits(f.addon), hits(original));
    assert.equal(hits(f.addon).length, 2);
  }
  const elapsedMs = performance.now() - started;
  assert.ok(elapsedMs < 2000, `multi-hundred-row wrapped CJK search took ${elapsedMs.toFixed(1)}ms`);
});

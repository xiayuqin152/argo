// Bounded ordinary-output fixtures over the shipped reader/Worker/addon chain.
// Only the unopened terminal's DOM selection service is replaced.
import test from 'node:test';
import assert from 'node:assert/strict';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { SearchAddon } from '../../js/termsrch-addon.js';
import { SearchCancelled } from '../../js/termsrch-client.js';
import { NodeSearchWorker } from '../termsrch-worker-node.mjs';
import { stubSelection } from '../termsrch-selection-stub.mjs';

const options = { incremental: true, decorations: { matchBackground: '#ff0', activeMatchBackground: '#f00' } };
const write = (term, text) => new Promise(resolve => term.write(text, resolve));
const backgrounds = addon => addon._decorationManager._highlightDecorations.map(item => item.decoration);

async function fixture(t, output, settings = {}) {
  const term = new Terminal({ allowProposedApi: true, cols: 80, rows: 4, scrollback: 5000, ...settings });
  stubSelection(term);
  const clear = term.clear, reset = term.reset;
  const workers = [];
  const addon = new SearchAddon({ workerFactory: () => {
    const worker = new NodeSearchWorker();
    workers.push(worker);
    return worker;
  } });
  term.loadAddon(addon);
  t.after(async () => {
    term.dispose();
    await Promise.all(workers.map(worker => worker.exited));
    assert.ok(workers.every(worker => worker.terminated && Number.isInteger(worker.exitCode)), 'all Workers terminated and joined');
    assert.equal(addon.reader, null);
    assert.equal(addon.client.timer, null);
    assert.equal(addon.refreshTimer, null);
    assert.equal(term.clear, clear);
    assert.equal(term.reset, reset);
    console.log(JSON.stringify({ event: 'fixture-disposed', workers: workers.length, exitCodes: workers.map(worker => worker.exitCode) }));
  });
  await write(term, output);
  return { term, addon, workers };
}

async function refresh(addon, action) {
  let subscription, timer;
  const result = new Promise((resolve, reject) => {
    subscription = addon.onDidChangeResults(resolve);
    timer = setTimeout(() => reject(new Error('automatic refresh deadline')), 3000);
  });
  try {
    await action();
    return await result;
  } finally {
    clearTimeout(timer);
    subscription.dispose();
  }
}

test('automatic output refresh keeps the current match and next explicit navigation advances once', { timeout: 5000 }, async t => {
  const f = await fixture(t, 'needle first\r\nneedle second\r\nneedle third\r\nplain tail');
  await f.addon.findNext('needle', options);
  await f.addon.findNext('needle', options);
  const selection = f.term.getSelectionPosition();
  const decorations = backgrounds(f.addon);
  assert.equal(selection.start.y, 1);

  const started = performance.now();
  const result = await refresh(f.addon, () => write(f.term, '\r\nordinary appended output'));
  console.log(JSON.stringify({ event: 'append-refresh', selectedBefore: selection.start.y,
    selectedAfter: f.term.getSelectionPosition()?.start.y, result,
    elapsedMs: performance.now() - started, workers: f.workers.length,
    patchRows: f.workers[0].requests.at(-1).patchRows }));
  assert.deepEqual(f.term.getSelectionPosition(), selection, 'automatic output refresh must retain the current match');
  assert.deepEqual(result, { resultIndex: 1, resultCount: 3 });
  assert.deepEqual(backgrounds(f.addon), decorations);
  assert.equal(f.workers.length, 1, 'idle Worker stays hot');
  assert.equal(f.workers[0].requests.at(-1).fullRows, 0, 'ordinary append uses a patch');
  await f.addon.findNext('needle', options);
  assert.equal(f.term.getSelectionPosition().start.y, 2, 'explicit next advances once');
});

test('scrollback trim retains deferred-span highlight groups at their marker rows', { timeout: 5000 }, async t => {
  const output = Array.from({ length: 12 }, (_, i) => `plain ${i}`).join('\r\n') + '\r\n' + 'needle output '.repeat(18);
  const f = await fixture(t, output, { cols: 20, scrollback: 20 });
  f.term.resize(40, 4);
  await f.addon.findNext('needle', options);
  assert.ok(f.addon._resultTracker.searchResults.every(match => match.segments), 'fixture uses retained row spans');
  const decorations = backgrounds(f.addon);
  f.term.clearSelection();
  f.term.options.scrollback = 16;
  const survivors = decorations.filter(decoration => !decoration.isDisposed);
  assert.equal(survivors.length, decorations.length, 'only the plain prefix was trimmed');
  await f.addon.findNext('needle', options);
  const current = backgrounds(f.addon);
  console.log(JSON.stringify({ event: 'deferred-span-trim', retained: current.filter(decoration => survivors.includes(decoration)).length,
    survivors: survivors.length, matches: f.addon._resultTracker.searchResults.length }));
  assert.ok(current.length === survivors.length && current.every((decoration, i) => decoration === survivors[i]),
    'prefix trim must retain unchanged deferred-span decorations');
  assert.deepEqual(current.map(decoration => [decoration.marker.line, decoration.options.x, decoration.options.width]),
    f.addon._resultTracker.searchResults.flatMap(match => match.segments.map(segment => [segment.row, segment.col, segment.size])));
  assert.equal(f.addon._resultTracker.searchResults.length, 18);
});

test('5000-row history shrinks while hidden, grows and appends through the hot Worker', { timeout: 5000 }, async t => {
  const lines = Array.from({ length: 5004 }, (_, i) => `${i % 250 === 0 ? 'needle' : 'plain'} ${i}`);
  const f = await fixture(t, lines.join('\r\n'));
  const started = performance.now();
  await f.addon.findNext('needle', options);
  const coldMs = performance.now() - started;
  const worker = f.workers[0], initialSnapshot = f.addon.lastRead.snapshot;
  const warmStarted = performance.now();
  await f.addon.findNext('needle', options);
  const warmMs = performance.now() - warmStarted;
  assert.equal(f.addon.lastRead.snapshot, initialSnapshot);
  assert.equal(worker.requests.at(-1).fullRows, 0);
  assert.equal(worker.requests.at(-1).patchRows, 0);
  assert.equal(f.addon._resultTracker.searchResults.length, 21);
  assert.equal(f.term.buffer.normal.length, 5004);
  const decorations = backgrounds(f.addon);
  const requests = worker.requests.length;

  Object.defineProperty(f.term, 'element', { configurable: true, value: { offsetParent: null } });
  // The unopened-DOM selection stub does not track trims; this check covers
  // source rows, result counts and actual xterm markers, with no selection.
  f.term.clearSelection();
  f.term.options.scrollback = 1000;
  await write(f.term, '\r\nplain hidden append');
  assert.equal(worker.requests.length, requests, 'hidden edits defer search work');
  assert.equal(f.addon.refreshTimer, null);
  assert.equal(f.addon.client.worker, worker);
  assert.equal(f.addon.lastRead.snapshot, initialSnapshot);
  assert.equal(f.term.buffer.normal.length, 1004);
  assert.ok(decorations.slice(0, 17).every(decoration => decoration.isDisposed && decoration.marker.isDisposed));
  const survivors = decorations.filter(decoration => !decoration.isDisposed);
  assert.equal(survivors.length, 4);

  f.term.element.offsetParent = {};
  const shown = await refresh(f.addon, () => f.term._core._onRender.fire({ start: 0, end: 3 }));
  assert.equal(shown.resultCount, 4);
  assert.equal(worker.requests.length, requests + 1);
  assert.ok(backgrounds(f.addon).every((decoration, i) => decoration === survivors[i]));
  assert.equal(worker.requests.at(-1).fullRows, 0);
  assert.deepEqual(worker.requests.at(-1).ops.filter(op => op.kind === 'trim').map(op => op.amount), [4000, 1]);

  const snapshot = f.addon.lastRead.snapshot;
  f.term.options.scrollback = 5000;
  await f.addon.findNext('needle', options);
  assert.equal(f.addon.lastRead.snapshot, snapshot, 'capacity growth keeps unchanged text cached');
  assert.equal(f.term.buffer.normal.length, 1004, 'growth retains available history');
  const selected = f.term.getSelectionPosition();
  const appended = await refresh(f.addon, () => write(f.term, '\r\n' + Array.from({ length: 25 }, (_, i) => `plain appended ${i}`).join('\r\n')));
  assert.equal(appended.resultCount, 4);
  assert.deepEqual(f.term.getSelectionPosition(), selected);
  assert.equal(f.term.options.scrollback, 5000);
  assert.equal(f.term.buffer.normal.length, 1029);
  assert.equal(worker.requests.at(-1).fullRows, 0);
  assert.ok(worker.requests.at(-1).patchRows <= 29, 'append reads only the old screen and new rows');
  assert.equal(f.workers.length, 1);
  console.log(JSON.stringify({ event: '5000-row-lifecycle', coldMs, warmMs,
    trimPatchRows: worker.requests[requests].patchRows, appendPatchRows: worker.requests.at(-1).patchRows,
    workers: f.workers.length, retainedHighlights: survivors.length }));
});

test('source shrink, close and dispose cancel an ordinary pending reply and reject its late delivery', { timeout: 10000 }, async t => {
  for (const action of ['shrink', 'close', 'dispose']) await t.test(action, async t => {
    const f = await fixture(t, Array.from({ length: 12 }, (_, i) => `needle ${i}`).join('\r\n'), { scrollback: 8 });
    await f.addon.findNext('needle', options);
    const worker = f.workers[0], deliver = worker.onmessage;
    const decorations = backgrounds(f.addon);
    let late;
    const received = new Promise(resolve => {
      worker.onmessage = event => { late = () => deliver(event); resolve(); };
    });
    const cancelled = assert.rejects(f.addon.findNext('needle', options), SearchCancelled);
    await received; // The real Worker computed an ordinary query; hold only delivery.
    Object.defineProperty(f.term, 'element', { configurable: true, value: { offsetParent: null } });
    f.term.clearSelection();
    if (action === 'shrink') f.term.options.scrollback = 4;
    if (action === 'close') f.addon.clearDecorations();
    if (action === 'dispose') f.term.dispose();
    await cancelled;
    await worker.exited;
    const results = f.addon._resultTracker.searchResults;
    late();
    await Promise.resolve();
    assert.equal(f.addon._resultTracker.searchResults, results);
    assert.equal(f.term.hasSelection(), false);
    assert.equal(f.addon.client.worker, null);
    assert.equal(f.addon.client.timer, null);
    assert.equal(f.addon.navigationTail, null);
    assert.equal(f.addon.refreshTimer, null);
    if (action !== 'shrink') assert.ok(decorations.every(decoration => decoration.isDisposed && decoration.marker.isDisposed));
    if (action !== 'dispose') {
      assert.equal(await f.addon.findNext('needle', options), true, 'fresh navigation recovers');
      assert.equal(f.workers.length, 2);
      f.addon.clearDecorations();
    }
  });
});

test('closing a scheduled output refresh releases its reader, decorations and timer', { timeout: 5000 }, async t => {
  const f = await fixture(t, 'needle\r\nplain');
  await f.addon.findNext('needle', options);
  const decorations = backgrounds(f.addon);
  await write(f.term, '\r\nplain appended');
  assert.ok(f.addon.refreshTimer);
  f.addon.clearDecorations();
  f.term._core._onRender.fire({ start: 0, end: 3 });
  assert.equal(f.addon.refreshTimer, null);
  assert.equal(f.addon.reader, null);
  assert.equal(f.addon.client.worker, null);
  assert.equal(f.addon.desired, null);
  assert.ok(decorations.every(decoration => decoration.isDisposed && decoration.marker.isDisposed));
  assert.equal(f.workers.length, 1);
});

test('canRefresh short-circuits before reading offsetParent when inactive, clean, in-flight, cleared or undecorated', { timeout: 5000 }, async t => {
  const f = await fixture(t, 'needle first\r\nneedle second\r\nplain');
  let reads = 0;
  let visible = true;
  Object.defineProperty(f.term, 'element', {
    configurable: true,
    value: { get offsetParent() { reads++; return visible ? {} : null; } },
  });

  // Unopened search
  f.term._core._onRender.fire({ start: 0, end: 3 });
  assert.equal(reads, 0, 'unopened search must not read offsetParent on render');
  assert.strictEqual(f.addon.canRefresh(), false);
  assert.equal(reads, 0);

  // Clean active decorated search
  await f.addon.findNext('needle', options);
  reads = 0;
  f.term._core._onRender.fire({ start: 0, end: 3 });
  assert.equal(reads, 0, 'clean search must not read offsetParent on render');

  // In-flight navigationTail while dirty
  visible = false;
  await write(f.term, '\r\nin-flight output');
  visible = true;
  const pending = f.addon.findNext('needle', options);
  assert.ok(f.addon.navigationTail);
  assert.equal(f.addon.highlightsDirty, true);
  reads = 0;
  f.term._core._onRender.fire({ start: 0, end: 3 });
  assert.equal(reads, 0, 'in-flight navigationTail must not read offsetParent on render');
  await pending;

  // Dirty with an active decorated search: exactly 1 read on render
  visible = false;
  await write(f.term, '\r\ndirty hidden output');
  assert.equal(f.addon.refreshTimer, null);
  visible = true;
  reads = 0;
  f.term._core._onRender.fire({ start: 0, end: 3 });
  assert.equal(reads, 1, 'dirty active decorated search reads offsetParent once on render');
  assert.ok(f.addon.refreshTimer);

  // Cleared search
  f.addon.clearDecorations();
  reads = 0;
  f.term._core._onRender.fire({ start: 0, end: 3 });
  assert.equal(reads, 0, 'cleared search must not read offsetParent on render');

  // Closed-bar undecorated search
  await f.addon.findNext('needle', { incremental: true });
  reads = 0;
  await write(f.term, '\r\nundecorated output');
  f.term._core._onRender.fire({ start: 0, end: 3 });
  assert.equal(reads, 0, 'closed-bar undecorated search must not read offsetParent on render');
});

// Exercise the real reveal controller with controlled Worker completion.
// Sparse mapping is another writer's component; this fixture tests when the
// controller is allowed to call it, not that component's coordinate algorithm.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { SearchCancelled } from '../../js/termsrch-client.js';
import { observeSearchSource, sourceStamp, sameSource } from '../../js/termsrch-reader.js';
import { pickBufferMatch, scrollToRow } from '../../js/termsrch-model.js';
import { stubSelection } from '../termsrch-selection-stub.mjs';

const source = fs.readFileSync(new URL('../../js/termsrch.js', import.meta.url), 'utf8');
const start = source.indexOf('async function jumpToMatch(');
const end = source.indexOf('// FT10-02: a conversation match', start);
assert.ok(start >= 0 && end > start);
const write = (term, text) => new Promise((resolve) => term.write(text, resolve));

async function fixture(t, onReveal = () => {}) {
  const term = new Terminal({ allowProposedApi: true, cols: 20, rows: 3, scrollback: 5000 });
  stubSelection(term);
  t.after(() => term.dispose());
  await write(term, 'needle\r\nother');
  const pane = { key: 'pane', term, opened: true, syncing: false, focus() { this.focused = true; } };
  const pending = [];
  const waitTimers = new Set();
  t.after(() => { for (const timer of waitTimers) clearTimeout(timer); waiter = null; });
  let waiter;
  let client;
  let reveals = 0;
  let maps = 0;
  let requests = 0;
  let current = true;
  const ctl = new AbortController();
  class ControlledClient {
    constructor() { client = this; }
    run(request) {
      requests++;
      return new Promise((resolve, reject) => {
        const job = this.pending = { request, resolve: (value) => { this.pending = null; resolve(value); }, reject };
        if (waiter) { const deliver = waiter; waiter = null; deliver(job); } else pending.push(job);
      });
    }
    cancel() { this.pending?.reject(new SearchCancelled()); this.pending = null; }
    dispose() { this.cancel(); this.disposed = true; }
  }
  const context = vm.createContext({
    SearchWorkerClient: ControlledClient, SearchCancelled, sourceStamp, sameSource, observeSearchSource,
    asset: path => path + '?v=test-content-hash',
    snapshotBuffer: (owner) => ({ text: owner.buffer.active.getLine(0).translateToString(true), cols: owner.cols, lines: [{ start: 0 }] }),
    mapBufferMatches: (snapshot, ranges) => {
      maps++;
      assert.equal(snapshot.text, 'needle');
      assert.deepEqual(Array.from(ranges, range => Array.from(range)), [[0, 6]]);
      return [{ row: 0, x: 0, size: 6, lineText: 'needle' }];
    },
    pickBufferMatch, scrollToRow,
    env: { paneOf: () => pane, revealPane: () => { reveals++; onReveal(term); return true; } },
    stillFocused: () => true,
    requestAnimationFrame: (fn) => fn(),
    waitFor: async (fn) => fn(),
  });
  vm.runInContext(`${source.slice(start, end)}\nthis.jumpToMatch = jumpToMatch;`, context);
  const jump = () => context.jumpToMatch({ id: 'terminal' }, { text: 'needle', occurrence: 0 }, { query: 'needle' },
    { focus: { hostID: 'host', wsID: 'ws' }, intent: () => true, valid: () => current, signal: ctl.signal });
  return { term, pane, ctl, jump,
    nextRequest: async () => pending.length ? pending.shift() : new Promise((resolve, reject) => {
      const timer = setTimeout(() => { waitTimers.delete(timer); waiter = null; reject(new Error('reveal request deadline')); }, 3000);
      waitTimers.add(timer);
      waiter = job => { clearTimeout(timer); waitTimers.delete(timer); resolve(job); };
    }),
    invalidate() { current = false; ctl.abort(); },
    requestCount: () => requests,
    state: () => ({ reveals, maps, disposed: client?.disposed }),
  };
}

test('reveal reuses the first match without a second worker search when the terminal is unchanged', async (t) => {
  const f = await fixture(t);
  const result = f.jump();
  const first = await f.nextRequest();
  first.resolve({ range: [0, 6] });
  assert.equal((await result).ok, true);
  assert.equal(f.term.getSelection(), 'needle');
  assert.equal(f.pane.focused, true);
  assert.equal(f.requestCount(), 1);
  assert.deepEqual(f.state(), { reveals: 1, maps: 1, disposed: true });
});

test('reveal searches again after a refit and maps only the current snapshot', async (t) => {
  const f = await fixture(t, (term) => term.resize(30, 4));
  const result = f.jump();
  const before = await f.nextRequest();
  assert.equal(before.request.kind, 'buffer');
  assert.equal(before.request.modelURL, '/js/termsrch-model.js?v=test-content-hash');
  assert.deepEqual(Array.from(before.request.lineStarts), [0]);
  before.resolve({ range: [0, 6] });
  const after = await f.nextRequest();
  assert.equal(after.request.text, 'needle');
  assert.equal(f.term.cols, 30);
  after.resolve({ range: [0, 6] });
  assert.equal((await result).ok, true);
  assert.equal(f.term.getSelection(), 'needle');
  assert.equal(f.pane.focused, true);
  assert.deepEqual(f.state(), { reveals: 1, maps: 2, disposed: true });
});

test('query/output/resize/close/dispose invalidate reveal before mapping or navigation', async (t) => {
  for (const change of ['query', 'output', 'resize', 'close', 'dispose']) await t.test(change, async (t) => {
    const f = await fixture(t);
    const result = f.jump();
    const job = await f.nextRequest();
    if (change === 'query') f.invalidate();
    if (change === 'output') await write(f.term, ' changed');
    if (change === 'resize') f.term.resize(30, 4);
    if (change === 'close') f.ctl.abort();
    if (change === 'dispose') { f.pane.term = null; job.resolve({ range: [0, 6] }); }
    const value = await result;
    assert.equal(value.ok, false);
    assert.equal(value.reason, '已切到别处，没有定位');
    assert.deepEqual(f.state(), { reveals: 0, maps: 0, disposed: true });
    assert.equal(f.term.hasSelection(), false);
  });
});

// N5: hover prefetch of another workspace (web/js/wsprefetch-model.js).
// node --test web/dev/test/wsprefetch.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { WsPrefetch, visibleTerminals, DWELL_MS, TTL_MS, MAX_SOCKETS } from '../../js/wsprefetch-model.js';

// Manual clock, list reads the test answers, sockets that record their id and
// whether they were closed. Every socket opened must end closed or claimed.
function rig({ targets = () => ['t1'], blocked = () => false, openSocket } = {}) {
  let now = 0, nextId = 1;
  const timers = [];
  const reads = [];   // { ws, resolve, reject }
  const sockets = []; // { id, closed }
  const p = new WsPrefetch({
    fetchList: (ws) => new Promise((resolve, reject) => reads.push({ ws, resolve, reject })),
    targets: (t, list) => { assert.ok(Array.isArray(list), 'targets gets the list'); return targets(t, list); },
    openSocket: openSocket || ((id) => { assert.equal(typeof id, 'string'); const s = { id, closed: 0, close() { this.closed++; } }; sockets.push(s); return s; }),
    blocked,
    setTimer: (fn, ms) => { const id = nextId++; timers.push({ at: now + ms, fn, id }); return id; },
    clearTimer: (id) => { const i = timers.findIndex((t) => t.id === id); if (i >= 0) timers.splice(i, 1); },
  });
  const advance = (ms) => {
    const end = now + ms;
    for (;;) {
      timers.sort((a, b) => a.at - b.at);
      if (!timers.length || timers[0].at > end) break;
      const t = timers.shift(); now = t.at; t.fn();
    }
    now = end;
  };
  const flush = () => new Promise((r) => setImmediate(r));
  const open = () => sockets.filter((s) => !s.closed).map((s) => s.id);
  return { p, advance, flush, reads, sockets, open, timers };
}
const B = { key: 'ws:b', ws: 'b' };
const C = { key: 'ws:c', ws: 'c' };

test('dwell: nothing before 80 ms or after an early leave; then one read and the targets\' sockets', async () => {
  const r = rig({ targets: () => ['t1', 't2'] });
  r.p.hover(B);
  r.advance(DWELL_MS - 1);
  r.p.hover(B); // moving inside the same row does not restart the wait
  assert.equal(r.reads.length, 0);
  r.p.leave();
  r.advance(DWELL_MS);
  assert.equal(r.reads.length, 0, 'left before the threshold');
  r.p.hover(B);
  r.advance(DWELL_MS);
  assert.deepEqual(r.reads.map((x) => x.ws), ['b']);
  r.reads[0].resolve([{ id: 't1' }, { id: 't2' }]);
  await r.flush();
  assert.deepEqual(r.open(), ['t1', 't2']);
});

test('TTL: an unclaimed prefetch closes at 10 s; a resting pointer does not read again until it leaves', async () => {
  const r = rig();
  r.p.hover(B); r.advance(DWELL_MS);
  r.reads[0].resolve([{ id: 't1' }]); await r.flush();
  r.advance(TTL_MS - DWELL_MS - 1);
  assert.deepEqual(r.open(), ['t1']);
  r.advance(DWELL_MS + 1);
  assert.deepEqual(r.open(), [], 'closed at TTL');
  assert.equal(r.sockets[0].closed, 1);
  r.p.hover(B); r.advance(TTL_MS); // the row was rebuilt under a still pointer
  assert.equal(r.reads.length, 1);
  r.p.leave(); r.p.hover(B); r.advance(DWELL_MS);
  assert.equal(r.reads.length, 2, 'a real re-entry prefetches again');
  assert.equal(r.timers.length, 1, 'only the new TTL timer remains');
});

test('switching elsewhere while reading or after opening closes everything; a late answer opens nothing', async () => {
  const r = rig();
  r.p.hover(B); r.advance(DWELL_MS);
  assert.equal(r.p.claim('c'), null);
  r.reads[0].resolve([{ id: 't1' }]); await r.flush();
  assert.equal(r.sockets.length, 0, 'answer after the switch away');

  r.p.hover(C); r.advance(DWELL_MS);
  r.reads[1].resolve([{ id: 't1' }]); await r.flush();
  assert.deepEqual(r.open(), ['t1']);
  assert.equal(r.p.claim('b'), null);
  assert.deepEqual(r.open(), []);
  assert.equal(r.timers.length, 0);
});

test('a switch to the prefetched workspace takes the list; release closes what no pane took', async () => {
  const r = rig({ targets: () => ['t1', 't2'] });
  const list = [{ id: 't1' }, { id: 't2' }];
  r.p.hover(B); r.advance(DWELL_MS);
  r.reads[0].resolve(list); await r.flush();
  const got = r.p.claim('b');
  assert.equal(got.list, list);
  r.advance(TTL_MS * 2);
  assert.deepEqual(r.open(), ['t1', 't2'], 'a claimed prefetch does not expire');
  r.p.release();
  assert.deepEqual(r.sockets.map((s) => s.closed), [1, 1]);
  assert.deepEqual(r.p.state, { pending: null, active: null, sockets: 0, listed: false });

  // Still reading at the click: the switch's own read joins it (api.js dedupe).
  r.p.hover(C); r.advance(DWELL_MS);
  assert.equal(r.p.claim('c'), null);
  r.reads[1].resolve(list); await r.flush();
  assert.equal(r.sockets.length, 2, 'nothing opened for a read the switch joined');
});

test('sweeping the sidebar: fast passes read nothing; slow ones keep at most one read in flight', async () => {
  const r = rig();
  const rows = Array.from({ length: 10 }, (_, i) => ({ key: `ws:${i}`, ws: `w${i}` }));
  for (const row of rows) { r.p.hover(row); r.advance(30); }
  r.p.leave(); r.advance(DWELL_MS);
  assert.equal(r.reads.length, 0);
  for (const row of rows) { r.p.hover(row); r.advance(DWELL_MS + 20); }
  assert.equal(r.reads.length, 1, 'later rows wait for the first answer');
  r.reads[0].resolve([{ id: 't1' }]); await r.flush();
  assert.deepEqual(r.reads.map((x) => x.ws), ['w0', 'w9'], 'only the last waiting row reads next');
  assert.equal(r.sockets.length, 0, 'the superseded answer opens nothing');
  r.reads[1].resolve([{ id: 't1' }]); await r.flush();
  assert.deepEqual(r.open(), ['t1']);
  assert.equal(r.p.state.active, 'ws:9');
});

test('failures: a failed read opens nothing and is not retried while resting; a failing socket does not stop the others', async () => {
  const r = rig();
  r.p.hover(B); r.advance(DWELL_MS);
  r.reads[0].reject(new Error('offline')); await r.flush();
  assert.equal(r.p.state.active, null);
  r.p.hover(B); r.advance(DWELL_MS);
  assert.equal(r.reads.length, 1);
  r.p.leave(); r.p.hover(B); r.advance(DWELL_MS);
  assert.equal(r.reads.length, 2, 'retried after a re-entry');

  const made = [];
  const q = rig({
    targets: () => ['a', 'bad', 'c', 'd', 'e'],
    openSocket: (id) => { if (id === 'bad') throw new Error('refused'); const s = { id, closed: 0, close() { this.closed++; } }; made.push(s); return s; },
  });
  q.p.hover(B); q.advance(DWELL_MS);
  q.reads[0].resolve([]); await q.flush();
  assert.deepEqual(made.map((s) => s.id), ['a', 'c', 'd'], `at most ${MAX_SOCKETS} targets, the failing one skipped`);
  q.advance(TTL_MS);
  assert.deepEqual(made.map((s) => s.closed), [1, 1, 1]);

  const bad = rig();
  bad.p.hover(B); bad.advance(DWELL_MS);
  bad.reads[0].resolve({ error: 'not a list' }); await bad.flush();
  assert.equal(bad.sockets.length, 0);
  assert.equal(bad.p.state.active, null);
});

test('blocked targets (hidden page, current workspace, link down) prefetch nothing, also when it starts mid-dwell', () => {
  let hidden = true;
  const r = rig({ blocked: () => hidden });
  r.p.hover(B); r.advance(DWELL_MS);
  assert.equal(r.reads.length, 0);
  hidden = false;
  r.p.hover(B); r.advance(DWELL_MS - 1);
  hidden = true;
  r.advance(1);
  assert.equal(r.reads.length, 0);
});

test('visibleTerminals: what the switch shows first, from the saved layout and the list', () => {
  const split = { a: { k: 'terminal', id: 't1' }, b: { a: { t: 't2' }, b: { k: 'browser', id: 'x' } } };
  const ui = { contexts: {
    main: { active: 'tab-2', tabs: [{ id: 'tab-1', tree: { k: 'terminal', id: 't0' } }, { id: 'tab-2', tree: split }] },
    wt: { active: 'gone', tabs: [] },
  } };
  const list = [{ id: 't0', context: 'main' }, { id: 't1', context: 'main' }, { id: 't2', context: 'main' }, { id: 't3', context: 'wt' }];
  const cases = [
    ['agent row: its terminal first, then its tab', { terminal: 't2' }, 'main', ['t2', 't1']],
    ['agent row in a single tab', { terminal: 't0' }, 'main', ['t0']],
    ['agent row not listed', { terminal: 'zz' }, 'main', []],
    ['agent row without a saved tab', { terminal: 't3' }, 'main', ['t3']],
    ['workspace row: the active tab, old {t} leaves included', {}, 'main', ['t1', 't2']],
    ['workspace row: no saved tab, first listed in the context', {}, 'wt', ['t3']],
    ['workspace row: nothing in the context', {}, 'none', []],
  ];
  for (const [name, target, ctx, want] of cases) assert.deepEqual(visibleTerminals({ target, list, ui, ctx }), want, name);
  assert.deepEqual(visibleTerminals({ target: {}, list: [{ id: 't1', context: 'main' }], ui, ctx: 'main' }), ['t1'], 'saved ids that are gone are dropped');
  assert.deepEqual(visibleTerminals({ target: {}, list: [{ id: 't9', context: 'main' }], ui: null, ctx: 'main' }), ['t9'], 'no saved layout');
});

test('default timers: the page builds it without a clock, and calls them as a browser requires', async () => {
  // A browser's setTimeout called as a method of another object throws
  // 「Illegal invocation」; node's does not, so stand in for the browser's.
  const real = globalThis.setTimeout;
  globalThis.setTimeout = function (fn, ms) { if (this !== undefined && this !== globalThis) throw new TypeError('Illegal invocation'); return real(fn, ms); };
  try {
    const reads = [];
    const p = new WsPrefetch({ fetchList: async (ws) => { reads.push(ws); return []; }, targets: () => [], openSocket: () => null });
    p.hover(B);
    await new Promise((r) => real(r, DWELL_MS + 40));
    assert.deepEqual(reads, ['b']);
    p.cancel();
  } finally { globalThis.setTimeout = real; }
});

import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { TermBatch } from '../../js/termbatch.js';
import { TermFlow } from '../../js/termflow.js';
import { TermPool } from '../../js/termpool.js';
import { nextBackground } from '../../js/termconnect-model.js';

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
function section(start, end) {
  const a = source.indexOf(start), b = source.indexOf(end, a + start.length);
  assert.ok(a >= 0 && b > a, start);
  return source.slice(a, b).replace(/^export /gm, '');
}

// rAF freezes when the page is hidden; timers continue. Run the shipped page
// visibility handler and background connection pump with that browser contract.
function fixture() {
  let now = 0, serial = 0, backgroundChecks = 0;
  const frames = new Map(), timers = new Map(), panes = new Map();
  const doc = { hidden: false, addEventListener: (name, fn) => { assert.equal(name, 'visibilitychange'); doc.change = fn; } };
  const setTimer = (fn, ms = 0) => { const id = ++serial; timers.set(id, { fn, at: now + ms }); return id; };
  const batch = new TermBatch({
    schedule: fn => { const id = ++serial; frames.set(id, fn); return id; },
    cancel: id => frames.delete(id),
    scheduleHidden: setTimer, cancelHidden: id => timers.delete(id),
    isHidden: () => doc.hidden, now: () => now,
  });
  const context = vm.createContext({
    document: doc, termBatch: batch, panes, pool: { panes }, nextBackground,
    performance: { now: () => now }, setTimeout: setTimer, clearTimeout: id => timers.delete(id),
    T: () => ({ tabs: [] }), activeTab: () => null, tabPanes: () => [],
    floating: null, isFloating: () => false, activeHostID: () => 'host',
  });
  vm.runInContext(section("if (typeof document !== 'undefined') {\n  document.addEventListener('visibilitychange'", '// A title event'), context);
  vm.runInContext(section('const bg = { armed:', '// Diagnostics (perf bench / e2e)')
    + '\nthis.background = { bg, bgPump, backgroundConnections };', context);
  const { bg, bgPump, backgroundConnections } = context.background;
  function owner(id) {
    const p = {
      id, kind: 'terminal', hostID: 'host', writes: [], viewerReady: 0,
      isOnScreen: () => false,
      writeStream(bytes, cb) { p.writes.push(Buffer.from(bytes).toString()); cb?.(); },
      writeOp(fn, cb) { fn(); cb?.(); },
      sendViewerReady() { p.viewerReady++; },
      connect() {
        p.sock = { state: 'open' }; p.syncing = true;
        p.flow.snapshot({ offset: 0, end: 0, prefix: 0, cols: 80, rows: 24 });
      },
    };
    p.flow = new TermFlow({ write: (bytes, cb) => batch.push(p, bytes, cb), reset() {}, ack() {},
      ready() { p.syncing = false; bgPump(); } });
    panes.set(id, p);
    return p;
  }
  return {
    batch, frames, timers, owner, bg, bgPump, backgroundConnections,
    get backgroundChecks() { return backgroundChecks; },
    visibility(hidden) { doc.hidden = hidden; doc.change(); },
    advance(ms) {
      const end = now + ms;
      for (let steps = 0; ; steps++) {
        assert.ok(steps < 2000, 'fake scheduler must settle within its bounded callback budget');
        const entry = [...timers].sort((a, b) => a[1].at - b[1].at)[0];
        if (!entry || entry[1].at > end) break;
        timers.delete(entry[0]); now = entry[1].at;
        if (entry[1].fn.name === 'bgRun') backgroundChecks++;
        entry[1].fn();
      }
      now = end;
    },
    frame() { const work = [...frames.values()]; frames.clear(); for (const fn of work) fn(); },
  };
}

test('hiding a page with pending replay releases background slots and becomes idle without more output', () => {
  const h = fixture();
  for (const id of ['replaying-a', 'replaying-b']) {
    const p = h.owner(id); p.connect(); h.bg.started.add(p);
  }
  const waiting = h.owner('waiting');
  h.bgPump();
  assert.equal(h.frames.size, 1);
  assert.equal(h.batch.pending, 2, 'even empty snapshots have ordered ready callbacks');
  h.visibility(true);
  h.advance(60_000); // No animation frames, socket messages or terminal output.
  console.log(JSON.stringify({ scenario: 'hidden-replay-idle', simulatedMs: 60_000,
    backgroundChecks: h.backgroundChecks, pendingWrites: h.batch.pending,
    animationFrames: h.frames.size, timers: h.timers.size,
    ...h.backgroundConnections() }));
  assert.equal(h.batch.pending, 0, 'hidden transition must drain replay ready callbacks');
  assert.equal(waiting.sock?.state, 'open');
  assert.equal(waiting.syncing, false);
  assert.equal(h.bg.armed, false);
  assert.equal(h.frames.size, 0, 'no suspended frame retains the terminal queue');
  assert.equal(h.timers.size, 0, 'no connection recheck remains after the queue settles');
  const checks = h.backgroundChecks;
  h.advance(60_000);
  assert.equal(h.backgroundChecks, checks, 'a second silent minute performs no background work');
});

test('visibility transitions preserve stream order and leave only the current scheduler', () => {
  const h = fixture(), p = h.owner('stream');
  h.batch.push(p, 'before');
  h.visibility(true);
  h.batch.push(p, 'hidden');
  h.advance(1000);
  assert.equal(p.writes.join(''), 'beforehidden', 'new hidden output must not wait for a frozen frame');
  assert.equal(h.frames.size, 0);
  assert.equal(h.timers.size, 0);
  assert.equal(p.viewerReady, 0, 'hiding never claims startup viewer readiness');
  h.batch.push(p, 'reveal');
  h.visibility(false);
  assert.equal(p.writes.join(''), 'beforehiddenreveal');
  assert.equal(p.viewerReady, 1);
  assert.equal(h.frames.size + h.timers.size, 0, 'reveal cancels the obsolete hidden timer');
});

test('dropping the last queued pane cancels its frame or hidden timer', () => {
  for (const hidden of [false, true]) {
    const h = fixture(); h.visibility(hidden);
    const a = h.owner('a'), b = h.owner('b');
    h.batch.push(a, 'a'); h.batch.push(b, 'b');
    h.batch.drop(a);
    assert.equal(h.frames.size + h.timers.size, 1, 'the other pane still owns the shared callback');
    h.batch.drop(b);
    assert.equal(h.frames.size + h.timers.size, 0, 'released panes must not retain a scheduled callback');
    assert.equal(h.batch.size, 0);
    h.advance(60_000); h.frame();
    assert.deepEqual(a.writes, []); assert.deepEqual(b.writes, []);
  }
});

test('pool eviction drops a pending replay without writing into the released pane', () => {
  const h = fixture(), released = [];
  const pool = new TermPool({ max: 1, release(p) { p.flow.closed(); h.batch.drop(p); p.released = true; released.push(p.id); } });
  const a = h.owner('evicted');
  pool.add(a.id, a); a.connect();
  const b = h.owner('retained'); pool.add(b.id, b);
  assert.deepEqual(released, ['evicted']);
  assert.equal(h.batch.pending, 0);
  assert.equal(h.frames.size + h.timers.size, 0);
  h.visibility(true); h.advance(60_000); h.frame();
  assert.deepEqual(a.writes, []);
  assert.equal(a.syncing, true, 'the dropped ready callback never revives a released pane');
});

import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { TerminalSwitchTimings, switchTimings } from '../../js/terminal-switch-timing.js';
import { terminalDiagnostics } from '../../js/terminal-diagnostics.js';
import { harness } from './support/terminal-geometry-harness.mjs';

function clock(limit = 64) {
  let now = 100, next = 0;
  const frames = new Map();
  const timings = new TerminalSwitchTimings({ limit, now: () => now,
    frame: fn => { frames.set(++next, fn); return next; }, cancel: id => frames.delete(id) });
  return { timings, frames, at: t => { now = t; }, frame: () => { const work = [...frames.values()]; frames.clear(); work.forEach(fn => fn()); } };
}
const scope = { hostID: 'self', ws: 'w1', id: 't1' };

test('event marks keep missing phases unknown and distinguish next-rAF from parser/grid work', () => {
  const c = clock(), r = c.timings.begin(scope);
  assert.equal(c.frames.size, 0, 'no polling or sampling loop starts');
  c.at(105); c.timings.mark(r, 'revealMs');
  c.timings.afterGrid(r, () => true);
  assert.equal(c.frames.size, 0, 'missing flush/parser boundaries are not invented');
  c.at(110); c.timings.mark(r, 'outputFlushMs');
  c.at(140); c.timings.mark(r, 'outputParsedMs');
  c.at(145); c.timings.afterGrid(r, () => true);
  assert.equal(c.frames.size, 1);
  assert.equal(c.timings.read(scope).nextFrameMs, null);
  c.at(160); c.frame();
  const out = c.timings.read(scope);
  assert.deepEqual([out.revealMs, out.outputFlushMs, out.outputParsedMs, out.gridMs, out.nextFrameMs], [5, 10, 40, 45, 60]);
  assert.equal(out.status, 'complete');
  assert.equal(out.requestedAt, 100);
  assert.equal(Object.hasOwn(out, 'firstPaintMs'), false);
  assert.equal(Object.hasOwn(out, 'frame'), false);
  out.gridMs = 999;
  assert.equal(c.timings.read(scope).gridMs, 45, 'diagnostic reads return a copy');
  assert.equal(c.frames.size, 0);
});

function toGrid(c, scope) {
  const r = c.timings.begin(scope);
  for (const p of ['revealMs', 'outputFlushMs', 'outputParsedMs']) c.timings.mark(r, p);
  c.timings.afterGrid(r, () => true);
  return r;
}

test('bounded identities include host and workspace; eviction/replacement cancels late frames', () => {
  const c = clock(2), a = scope, b = { ...scope, hostID: 'other' }, d = { ...scope, ws: 'w2' };
  toGrid(c, a);
  const stale = [...c.frames.values()][0];
  toGrid(c, b);
  c.timings.begin(d);
  assert.equal(c.timings.records.size, 2);
  assert.equal(c.timings.read(a), null);
  assert.equal(c.frames.size, 1, 'eviction cancels only its own pending frame');
  stale();
  assert.equal(c.timings.read(d).status, 'pending');
  assert.equal(c.timings.read(b).hostID, 'other');
  const old = [...c.frames.values()][0];
  const next = c.timings.begin(b);
  old();
  assert.equal(c.timings.read(b).sequence, next.sequence);
  assert.equal(c.timings.read(b).nextFrameMs, null);
  c.timings.forget(b); c.timings.forget(d);
  assert.equal(c.frames.size, 0);
  assert.equal(c.timings.records.size, 0);
  const bounded = clock();
  for (let i = 0; i < 130; i++) bounded.timings.begin({ ...scope, id: `t${i}` });
  assert.equal(bounded.timings.records.size, 64);
  assert.equal(bounded.timings.read({ ...scope, id: 't0' }), null);
});

test('a page hidden before its frame returns a partial observation, without a paint timestamp', () => {
  const c = clock(), r = c.timings.begin(scope);
  for (const p of ['revealMs', 'outputFlushMs', 'outputParsedMs']) c.timings.mark(r, p);
  c.timings.afterGrid(r, () => false); c.frame();
  assert.equal(c.timings.read(scope).status, 'partial');
  assert.equal(c.timings.read(scope).reason, 'not-visible');
  assert.equal(c.timings.read(scope).nextFrameMs, null);
  assert.equal(c.frames.size, 0);
  toGrid(c, scope);
  const callback = [...c.frames.values()][0];
  c.timings.hidden(); c.at(60000); callback();
  assert.equal(c.timings.read(scope).status, 'partial');
  assert.equal(c.timings.read(scope).nextFrameMs, null, 'a resumed page never turns a hidden wait into a paint duration');
  assert.equal(c.frames.size, 0);
});

test('production activate starts before DOM reveal and does not restart on the follow-up focus click', () => {
  const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
  const section = name => {
    const body = source.match(new RegExp(`^function ${name}\\([\\s\\S]*?^}`, 'm'))?.[0];
    assert.ok(body, name); return body;
  };
  const c = clock(), tabs = [{ id: 'a', tree: { k: 'terminal', id: 't0' } }, { id: 'b', tree: { k: 'terminal', id: 't1' } }];
  const state = { active: 'a', tabs }, views = new Map([['a', { hidden: false }], ['b', { hidden: true }]]);
  Object.defineProperty(views.get('b'), 'hidden', { get() { return this.value ?? true; }, set(value) { this.value = value; if (!value) c.at(105); } });
  const environment = {
    switchTimings: c.timings, activeHostID: () => 'self', app: { wsId: 'w1' }, document: { visibilityState: 'visible' },
    leafKeys: tree => [`${tree.k}:${tree.id}`], T: () => state, cur: () => 'ctx',
    pendingNewTab: null, space: () => ({ tabEls: views }), saveUiNow() {}, renderTabs() {},
    bgPump() {}, requestAnimationFrame() {},
  };
  const activate = vm.runInNewContext(`${section('noteTabSwitch')}\n${section('refitRevealedTab')}\n${section('activate')}\nactivate`, environment);
  activate('b');
  const first = c.timings.read(scope);
  assert.equal(first.requestedAt, 100); assert.equal(first.revealMs, 5);
  c.at(110); activate('b');
  assert.equal(c.timings.read(scope).sequence, first.sequence);
  assert.equal(c.timings.read(scope).revealMs, 5);
  environment.pendingNewTab = { selected: true, ctx: 'other-context' };
  activate('b');
  assert.equal(c.timings.read(scope).sequence, first.sequence, 'an unrelated context placeholder is not a switch');
});

test('production context reveal retains its origin through the first tab render', () => {
  const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
  const section = name => {
    const body = source.match(new RegExp(`^(?:export )?function ${name}\\([\\s\\S]*?^}`, 'm'))?.[0];
    assert.ok(body, name); return body.replace(/^export /, '');
  };
  const c = clock(), tab = { id: 'b', tree: { k: 'terminal', id: 't1' }, focus: 'terminal:t1' };
  const state = { active: 'b', tabs: [tab] }, panel = { hidden: true, classList: { toggle() {} }, append() {} };
  const root = { value: true, get hidden() { return this.value; }, set hidden(v) { if (this.value && !v) c.at(105); this.value = v; } };
  const space = { el: root, tabEls: new Map([['b', panel]]) };
  const pane = { key: 'terminal:t1', el: { parentNode: panel, classList: { toggle() {} } } };
  const methods = vm.runInNewContext(`${section('noteTabSwitch')}\n${section('showContext')}\n${section('refitRevealedTab')}\n${section('renderTab')}\n({showContext, renderTab})`, {
    switchTimings: c.timings, activeHostID: () => 'self', app: { wsId: 'w1' }, document: { visibilityState: 'visible' },
    workspaceState: 'ready', ctxUi: () => state, cur: () => 'ctx', spaces: new Map([['ctx', space]]), space: () => space,
    tabsEl: null, emptyCtxEl: null, pendingNewTab: null, renderContext() {},
    leafKeys: tree => [`${tree.k}:${tree.id}`], paneKey: tree => `${tree.k}:${tree.id}`, buildNode: () => pane.el,
    panes: new Map([['terminal:t1', pane]]), pendingSplits: new Map(), isFloating: () => false,
    applyZoom() {}, renderTabHeaders() {}, dedupeHeads() {}, applyBroadcast() {}, syncPaneCloseButtons() {},
    bgPump() {}, requestAnimationFrame() {},
  });
  methods.showContext('ctx');
  const first = c.timings.read(scope);
  assert.equal(first.requestedAt, 100); assert.equal(first.revealMs, 5);
  c.at(120); methods.renderTab('ctx', tab);
  assert.equal(c.timings.read(scope).sequence, first.sequence);
  assert.equal(c.timings.read(scope).requestedAt, 100);
  assert.equal(c.timings.read(scope).revealMs, 5);
});

test('legacy TerminalPane observes its existing output/fit fence without additional parser writes', t => {
  const drive = recorded => {
    const h = harness(), p = h.pane();
    p.ws = 'ws'; p.el.offsetParent = {};
    t.after(() => { p.dispose(); h.close(); });
    h.ready(p, { outputEndSupported: false }); h.wire.length = 0;
    const r = recorded && h.switchTimings.begin(p);
    h.advance(3); if (r) h.switchTimings.mark(r, 'revealMs');
    p.host.offsetWidth = 0;
    p.write('PRIVATE-BUFFER-BYTES');
    assert.equal(h.batch.pending, 1);
    p.host.offsetWidth = 400; // A real grid change retains the observed fit fence.
    h.advance(5); p.ensureOpen(); p.applyMeasuredGrid();
    const queued = h.parsers.length;
    assert.equal(queued, 2, 'one real write and the already existing fit fence');
    if (r) assert.equal(h.switchTimings.read(p).outputParsedMs, null);
    h.advance(7); h.parse();
    if (r) {
      const pending = h.switchTimings.read(p);
      assert.equal(pending.outputParsedMs, 15);
      assert.equal(pending.gridMs, 15);
      assert.equal(pending.nextFrameMs, null);
    }
    h.advance(5); h.frame();
    if (r) {
      const out = h.switchTimings.read(p);
      assert.deepEqual([out.revealMs, out.outputFlushMs, out.outputParsedMs, out.gridMs, out.nextFrameMs], [3, 8, 15, 15, 20]);
      assert.equal(out.status, 'complete');
      assert.ok(!JSON.stringify(out).includes('PRIVATE-BUFFER-BYTES'));
      p.release(); assert.equal(h.switchTimings.read(p), null);
    }
    return { queued, parsed: p.term?.parsed?.length ?? 1, wire: h.wire.map(x => x.kind) };
  };
  assert.deepEqual(drive(true), drive(false));
});

test('an existing parser callback cannot attribute its phases to a replacement switch', t => {
  const h = harness(), p = h.pane();
  p.ws = 'ws'; p.el.offsetParent = {};
  t.after(() => { p.dispose(); h.close(); });
  h.ready(p, { outputEndSupported: false });
  const first = h.switchTimings.begin(p);
  h.switchTimings.mark(first, 'revealMs');
  p.host.offsetWidth = 400;
  p.ensureOpen(); p.applyMeasuredGrid();
  const replacement = h.switchTimings.begin(p);
  h.advance(10); h.switchTimings.mark(replacement, 'revealMs');
  p.ensureOpen();
  h.parse(); h.frame();
  const pending = h.switchTimings.read(p);
  assert.equal(pending.sequence, replacement.sequence);
  assert.equal(pending.outputFlushMs, 10);
  assert.equal(pending.outputParsedMs, null, 'the old fit belongs to the earlier request');
  assert.equal(pending.nextFrameMs, null);
  h.advance(5); p.host.offsetWidth = 600; p.applyMeasuredGrid(); h.parse();
  h.advance(5); h.frame();
  assert.equal(h.switchTimings.read(p).status, 'complete');
  assert.equal(h.switchTimings.read(p).outputParsedMs, 15);
  assert.equal(h.switchTimings.read(p).nextFrameMs, 20);
});

test('production diagnostics exports only the requested pane timing, with no pool traversal or activation', () => {
  const r = switchTimings.begin(scope);
  const pane = { ...scope, released: true, get term() { throw Error('must not inspect released/foreign xterm'); } };
  const args = { ...scope, pane, saved: { value: 5000, reason: '' }, settingsScrollback: 5000 };
  try {
    assert.equal(terminalDiagnostics(args).switchTiming.sequence, r.sequence);
    for (const foreign of [{ hostID: 'other' }, { ws: 'w2' }, { id: 't2' }]) {
      assert.equal(terminalDiagnostics({ ...args, pane: { ...scope, ...foreign, released: true,
        get term() { throw Error('foreign xterm must not be read'); } } }).switchTiming, null);
    }
    assert.equal(terminalDiagnostics({ ...args, pane: null }).switchTiming, null);
  } finally { switchTimings.forget(scope); }
});

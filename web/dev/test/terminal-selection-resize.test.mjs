// Selection lifetime regression. Reuse the existing reading fixture verbatim, with
// the shipped SelectionService rather than the search fixture's selection stub.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const root = new URL('../../../', import.meta.url);
const local = path => new URL(path, root);
const { createDOM } = await import(local('web/dev/test/support/overlay-dom.mjs'));
const { Unicode11Addon } = await import(local('web/vendor/xterm/addon-unicode11.mjs'));
const { TermFlow } = await import(local('web/js/termflow.js'));
const { TermBatch } = await import(local('web/js/termbatch.js'));
const { createResizeGate } = await import(local('web/js/ptyresize.js'));
const { HostScopedMap } = await import(local('web/js/host-client.js'));
const { switchTimings } = await import(local('web/js/terminal-switch-timing.js'));
const { TermPool } = await import(local('web/js/termpool.js'));
const { tidyAgentCopy } = await import(local('web/js/termselect.js'));
const bundle = local('web/vendor/xterm/xterm.mjs');
const xtermSource = fs.readFileSync(bundle, 'utf8').replace("from './deferred-reflow.mjs'",
  `from ${JSON.stringify(new URL('./deferred-reflow.mjs', bundle).href)}`);
// Same in-memory private-export technique as xterm-decoration-harness.mjs.
const { Terminal, SelectionService } = await import('data:text/javascript;base64,' +
  Buffer.from(xtermSource + '\nexport { ei as SelectionService };\n').toString('base64'));
const terminalSource = fs.readFileSync(local('web/js/terminals.js'), 'utf8');
const readingSource = fs.readFileSync(local('web/dev/test/terminal-reading-position.test.mjs'), 'utf8');
const classSource = terminalSource.slice(terminalSource.indexOf('class TerminalPane {'),
  terminalSource.indexOf("registerPaneType('terminal'"));
const fixtureSource = readingSource.slice(readingSource.indexOf('function fixture('), readingSource.indexOf('\ntest('));
const parkSource = terminalSource.slice(terminalSource.indexOf('function clearWorkspaceView() {'),
  terminalSource.indexOf('// The page is leaving a host'));
const noop = () => {};
const bytes = text => new TextEncoder().encode(text);
const drain = term => new Promise(resolve => term.write('', resolve));
const rowText = (term, index) => term.buffer.active.getLine(index)?.translateToString(true) || '';
const lines = (count, start = 0) => Array.from({ length: count }, (_, i) =>
  `ROW-${String(start + i).padStart(5, '0')}-abcdef\r\n`).join('');
class Addon { activate() {} dispose() {} fit() {} restart() {} output() {} scroll() {} }

function environment() {
  const env = { hostID: 'host-A', wsID: 'workspace-A', copies: [], toasts: [], pending: [] };
  env.panes = new HostScopedMap(() => env.hostID);
  env.spaces = new HostScopedMap(() => env.hostID);
  env.termCtx = new HostScopedMap(() => env.hostID);
  env.pool = new TermPool({ release: p => p.release() });
  return env;
}

function fixture(t, options = {}, env = environment()) {
  let context;
  const dependencies = { vm: {
    createContext(vars) {
      context = vm.createContext({ ...vars, panes: env.panes, spaces: env.spaces, termCtx: env.termCtx,
        pool: env.pool, poolKey: (id, host = env.hostID) => `${host}\0${id}`,
        activeHostID: () => env.hostID, pendingNewTabs: new Map(), pendingNewTab: null,
        fontGesture: null, bus: { emit: noop }, leaveImage: noop, leavePath: noop, forgetTerm: noop,
        copyOnSelectSaid: false, tidyAgentCopy,
        toast: (text, kind = '') => env.toasts.push({ text, kind, hostID: env.hostID }),
        navigator: { clipboard: { writeText(text) {
          env.copies.push(text);
          return env.pending.length ? env.pending.shift().promise : Promise.resolve();
        } } },
      });
      return context;
    }, runInContext: vm.runInContext,
  }, assert, noop, switchTimings, Terminal, Unicode11Addon, TermFlow, TermBatch, createResizeGate, AbortController, clearTimeout,
  terminalSource, classSource, Addon, bytes, drain, rowText };
  const outer = vm.createContext(dependencies);
  vm.runInContext(fixtureSource + '\nthis.makeFixture = fixture;', outer);
  const f = outer.makeFixture(t, options), p = f.p, dom = createDOM();
  p.hostID = env.hostID; p.ws = env.wsID;
  p.el = dom.document.createElement('div'); p.el.className = 'pane';
  p.host = dom.document.createElement('div');
  p.host.offsetWidth = 800; p.host.offsetHeight = 240;
  p.el.append(p.host); dom.document.body.append(p.el);
  const screen = dom.document.createElement('div'); screen.ownerDocument = dom.document;
  p.host.append(screen);
  const selection = new SelectionService(p.host, screen, {}, p.term._core._bufferService,
    p.term._core.coreService, {}, p.term._core.optionsService, {}, { window: {
      requestAnimationFrame: context.requestAnimationFrame,
      cancelAnimationFrame: context.cancelAnimationFrame, clearInterval: noop,
    } });
  p.term._core._selectionService = selection;
  p.term._core._register(selection);
  env.panes.set(p.key, p); env.pool.add(`${p.hostID}\0${p.id}`, p);
  vm.runInContext(parkSource + '\nthis.park = clearWorkspaceView;', context);
  return { ...f, env, dom, selection,
    park: () => context.park(),
    reveal() { env.panes.set(p.key, p); dom.document.body.append(p.el); p.ensureOpen(); },
    select(mode = 'public') {
      if (mode === 'public') p.term.select(0, 10, 10);
      else { selection._model.selectionStart = [0, 10]; selection._model.selectionEnd = [10, 10]; }
      return p.term.getSelection();
    },
  };
}

test('continued output and cached reveal preserve a retained selection in long logs', async t => {
  const f = fixture(t, { scrollback: 5000, cols: 20, rows: 6 });
  await f.attach(lines(6000));
  f.p.term.select(0, 1000, 10);
  const before = f.p.term.getSelection(), original = f.p.term;
  f.park();
  assert.equal(f.p.el.isConnected, false);
  await f.output(lines(100, 6000));
  f.reveal();
  assert.equal(f.p.term, original);
  assert.equal(f.p.term.getSelection(), before);
  f.p.copyOnSelect(); await Promise.resolve();
  assert.equal(f.env.copies.at(-1), before);
});

test('same terminal ID on another host keeps independent buffer and selection', async t => {
  const env = environment(), a = fixture(t, {}, env);
  await a.attach(lines(30)); const selectedA = a.select();
  a.park(); env.hostID = 'host-B'; env.wsID = 'workspace-B';
  const b = fixture(t, {}, env); await b.attach(lines(30, 200)); const selectedB = b.select();
  assert.notEqual(selectedA, selectedB);
  assert.equal(env.panes.get(b.p.key), b.p);
  assert.equal(a.p.term.getSelection(), selectedA);
  assert.equal(b.p.term.getSelection(), selectedB);
  assert.equal(env.pool.get(`host-A\0${a.p.id}`), a.p);
  assert.equal(env.pool.get(`host-B\0${b.p.id}`), b.p);
});

test('late clipboard completion after dispose keeps the new pane buffer and selection', async t => {
  const env = environment(), a = fixture(t, {}, env);
  await a.attach(lines(30)); const selectedA = a.select();
  let resolve; env.pending.push({ promise: new Promise(done => { resolve = done; }) });
  a.p.copyOnSelect();
  a.p.dispose();
  assert.equal(a.p.term, null);
  env.hostID = 'host-B'; env.wsID = 'workspace-B';
  const b = fixture(t, {}, env); await b.attach(lines(30, 200)); const selectedB = b.select();
  const row = rowText(b.p.term, 10);
  resolve(); await Promise.resolve();
  assert.deepEqual(env.copies, [selectedA]);
  assert.equal(b.p.term.getSelection(), selectedB);
  assert.equal(rowText(b.p.term, 10), row);
  // The existing callback appends its documented global toast in the new host.
  assert.equal(env.toasts.length, 1);
  assert.equal(env.toasts[0].hostID, 'host-B');
  t.diagnostic(JSON.stringify({ event: 'late-copy', copied: selectedA, currentSelection: selectedB,
    globalToastHost: env.toasts[0].hostID }));
});

test('a row-count resize keeps a surviving selection through the existing xterm handler', async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach(lines(30)); const before = f.select(); assert.ok(before);
  await f.localResize(20, 7);
  assert.equal(f.p.term.getSelection(), before);
  f.p.copyOnSelect(); await Promise.resolve();
  assert.deepEqual(f.env.copies, [before]);
});

async function reflowCounterexample(t, mode, cached) {
  const f = fixture(t, { cols: 20, rows: 6, scrollback: 100 });
  await f.attach(lines(30)); const before = f.select(mode);
  assert.equal(before, 'ROW-00010-');
  const original = f.p.term;
  if (cached) { f.park(); await f.output(lines(1, 30)); f.reveal(); }
  await f.localResize(10, 6); // Unmodified production applyMeasuredGrid/parser fence.
  assert.equal(f.p.term, original);
  const after = f.p.term.getSelection();
  f.p.copyOnSelect(); await Promise.resolve();
  assert.equal(f.p.term.hasSelection(), false, 'SELECTION_MUST_CLEAR_ON_REFLOW');
  assert.equal(after, '', 'SELECTION_TEXT_MUST_CLEAR_ON_REFLOW');
  assert.equal(f.p.term.getSelectionPosition(), undefined);
  assert.deepEqual(f.env.copies, [], 'CLEARED_SELECTION_MUST_NOT_COPY_A_DIFFERENT_LOG');
  t.diagnostic(JSON.stringify({ event: 'selection-reflow', mode, cached, before, after,
    copies: f.env.copies, position: f.p.term.getSelectionPosition() }));
}

test('public selection cannot silently retarget on a column-only local fit', async t => {
  await reflowCounterexample(t, 'public', false);
});

test('drag selection cannot silently retarget on a column-only local fit', async t => {
  await reflowCounterexample(t, 'drag', false);
});

test('cached pane selection cannot silently retarget after reveal at a narrower width', async t => {
  await reflowCounterexample(t, 'drag', true);
});

test('same-size local and remote resize preserve selection without a resize event', async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach(lines(30)); const before = f.select(), events = [];
  const binding = f.p.term._core._bufferService.onResize(event => events.push(event));
  t.after(() => binding.dispose());
  await f.localResize(20, 6);
  f.p.resizeScreen(20, 6); await f.flush();
  f.p.term.options.scrollback = 200;
  assert.deepEqual(events, []);
  assert.equal(f.p.term.getSelection(), before);
  f.p.copyOnSelect(); await Promise.resolve();
  assert.deepEqual(f.env.copies, [before]);
});

test('resize event distinguishes actual columns and rows changes', async t => {
  const f = fixture(t, { cols: 20, rows: 6 }), events = [];
  await f.attach(lines(30));
  const binding = f.p.term._core._bufferService.onResize(event => events.push({ ...event }));
  t.after(() => binding.dispose());
  await f.localResize(10, 6);
  f.p.resizeScreen(10, 7); await f.flush();
  assert.deepEqual(events, [
    { cols: 10, rows: 6, colsChanged: true, rowsChanged: false },
    { cols: 10, rows: 7, colsChanged: false, rowsChanged: true },
  ]);
});

for (const cols of [10, 30]) {
  test('remote resize to ' + cols + ' columns invalidates only reordered selections', async t => {
    const f = fixture(t, { cols: 20, rows: 6, batched: true });
    await f.attach(lines(30)); const before = f.select('drag');
    f.p.resizeScreen(cols, 6); await f.flush();
    if (cols === 10) {
      assert.equal(f.p.term.hasSelection(), false, 'REMOTE_SELECTION_MUST_CLEAR');
      assert.equal(f.p.term.getSelection(), '');
      assert.equal(f.p.term.getSelectionPosition(), undefined);
      f.p.copyOnSelect(); await Promise.resolve();
      assert.deepEqual(f.env.copies, []);
    } else {
      assert.equal(f.p.term.getSelection(), before, 'REMOTE_VALID_SELECTION_MUST_SURVIVE');
      f.p.copyOnSelect(); await Promise.resolve();
      assert.deepEqual(f.env.copies, [before]);
    }
    f.env.copies.length = 0;
    f.p.term.select(0, 10, 10);
    const current = f.p.term.getSelection();
    assert.ok(current);
    f.p.copyOnSelect(); await Promise.resolve();
    assert.deepEqual(f.env.copies, [current]);
    t.diagnostic(JSON.stringify({ route: 'remote', cols, before, newSelection: current }));
  });
}

test('pending copy retains its captured text across reflow and a newer selection', async t => {
  const f = fixture(t, { cols: 20, rows: 6 });
  await f.attach(lines(30)); const before = f.select();
  let resolve; f.env.pending.push({ promise: new Promise(done => { resolve = done; }) });
  f.p.copyOnSelect();
  await f.localResize(10, 6);
  assert.equal(f.p.term.getSelection(), '', 'PENDING_COPY_SELECTION_MUST_CLEAR');
  assert.deepEqual(f.env.copies, [before]);
  f.p.term.select(0, 10, 10);
  const current = f.p.term.getSelection();
  assert.ok(current); assert.notEqual(current, before);
  f.p.copyOnSelect(); await Promise.resolve();
  resolve(); await Promise.resolve();
  assert.deepEqual(f.env.copies, [before, current]);
  assert.equal(f.p.term.getSelection(), current);
});

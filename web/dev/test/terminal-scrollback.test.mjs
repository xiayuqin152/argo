// Real shipped xterm buffers and TerminalPane/TranscriptPane methods. No DOM
// renderer, PTY, server, browser or external CLI is started by this fixture.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { switchTimings } from '../../js/terminal-switch-timing.js';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { Unicode11Addon } from '../../vendor/xterm/addon-unicode11.mjs';
import { TermFlow } from '../../js/termflow.js';
import { TermPool } from '../../js/termpool.js';
import { createResizeGate } from '../../js/ptyresize.js';
import { HostScopedMap } from '../../js/host-client.js';
import * as T from '../../js/team-model.js';

const noop = () => {};
const records = new Map([['loom.settings', JSON.stringify({ termScrollback: 5000 })]]);
const listeners = new Map();
globalThis.localStorage = {
  getItem: key => records.get(key) ?? null,
  setItem: (key, value) => records.set(key, String(value)), removeItem: key => records.delete(key),
};
globalThis.window = { localStorage, addEventListener: (name, fn) => listeners.set(name, fn) };
globalThis.document = { addEventListener: noop, hidden: false, getElementById: () => null, querySelectorAll: () => [] };
const { app, saveSettings } = await import('../../js/state.js');
const { bus } = await import('../../js/util.js');
const terminalSource = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const teamSource = fs.readFileSync(new URL('../../js/team.js', import.meta.url), 'utf8');
function section(source, start, end) {
  const from = source.indexOf(start), to = source.indexOf(end, from);
  assert.ok(from >= 0 && to > from, start);
  return source.slice(from, to);
}
class Addon { activate() {} dispose() {} fit() {} restart() {} output() {} scroll() {} }

function fixture(t) {
  let hostID = 'host-A';
  const panes = new HostScopedMap(() => hostID), spaces = new HostScopedMap(() => hostID);
  const termCtx = new HostScopedMap(() => hostID), frames = new Map(), owned = new Set();
  const pool = new TermPool({ release: p => p.release() });
  let frameID = 0;
  const context = vm.createContext({
    switchTimings, app, bus, Terminal, Unicode11Addon, TermFlow, T, AbortController,
    WORD_SEPARATOR: '', HIGHLIGHT_LIMIT: 100, FONT: 'monospace', fontFamilyFor: () => 'monospace', termFontSize: () => 14,
    optionIsMeta: () => false, minContrast: () => 4.5, screenReader: () => false,
    OverlayScrollbarFitAddon: Addon, SearchAddon: Addon, TermMask: Addon,
    bindXtermTheme: () => noop, panes, spaces, termCtx, pool, floating: null, isFloating: () => false,
    poolKey: (id, host = hostID) => `${host}:${id}`, activeHostID: () => hostID, apiFor: () => ({}),
    pendingNewTabs: new Map(), pendingNewTab: null, document,
    requestAnimationFrame: fn => { frames.set(++frameID, fn); return frameID; }, cancelAnimationFrame: id => frames.delete(id),
    clearTimeout, fontGesture: null, closeTerminalSearch: noop, closeTermHints: noop,
    leaveImage: noop, leavePath: noop, forgetTerm: noop, termBatch: { drop: noop },
    resizeGate: createResizeGate({ isDragging: () => false }),
    PANE_CLOSE_SEL: '', paneCloseTitle: () => '',
    h: () => ({ addEventListener: noop, isConnected: false, offsetParent: null, remove: noop }), icon: noop,
    createPaneCloseButton: noop, closePane: noop,
    createVisiblePoller: () => ({ start: noop, stop: noop }), bindPageVisibility: () => noop,
    IntersectionObserver: class { observe() {} disconnect() {} },
  });
  vm.runInContext(section(terminalSource, 'class TerminalPane {', "registerPaneType('terminal'") +
    '\nthis.TerminalPane = TerminalPane;', context);
  vm.runInContext(section(teamSource, 'class TranscriptPane {', "registerPaneType('transcript'") +
    '\nthis.TranscriptPane = TranscriptPane;', context);
  vm.runInContext(section(terminalSource, 'const viewPanes =', '\nexport const floatingTerminalState') +
    section(terminalSource, 'function clearWorkspaceView() {', '// The page is leaving a host') +
    section(terminalSource, "bus.on('settings', (s) => {", '\nexport const termPool').replace("bus.on('settings',", "this.offSettings = bus.on('settings',"), context);
  t.after(() => {
    context.offSettings();
    for (const p of owned) {
      if (p.kind === 'transcript') p.dispose();
      else { p.flow?.closed(); p.term?.dispose(); }
    }
    frames.clear();
    pool.panes.clear();
  });
  const create = id => {
    const p = Object.create(context.TerminalPane.prototype);
    Object.assign(p, {
      id, key: `terminal:${id}`, kind: 'terminal', hostID, info: {},
      inputHold: { drop: noop }, endPointerDrag: noop, dropWebgl: noop, cancelCwdObservation: noop,
      host: { append: noop }, el: { remove: noop }, newOut: { hidden: true }, topNote: { hidden: true },
      sock: { close: noop, sendJSON: noop }, refit: noop,
      resizeScreen(cols, rows) { this.term.resize(cols, rows); },
    });
    p.blocks = { feed: (bytes, done) => p.term.write(bytes, done), reset: noop };
    p.makeTerm();
    owned.add(p);
    panes.set(p.key, p);
    pool.add(`${hostID}:${id}`, p);
    return p;
  };
  return { create, pool, panes,
    transcript(id) {
      const p = new context.TranscriptPane({ id }, 'context');
      p.term.options.allowProposedApi = true;
      owned.add(p); panes.set(p.key, p); return p;
    },
    park() { context.clearWorkspaceView(); },
    switchHost(id) { context.clearWorkspaceView(); hostID = id; },
    floating(p) { context.floating = { pane: p }; },
  };
}

const bytes = text => new TextEncoder().encode(text);
const lines = (count, start = 0, width = 24) => Array.from({ length: count }, (_, i) =>
  (`ROW-${String(start + i).padStart(6, '0')}-` + 'x'.repeat(width)).slice(0, width) + '\r\n').join('');
const drain = term => new Promise(resolve => term.write('', resolve));
const rowText = (term, index) => term.buffer.active.getLine(index)?.translateToString(true);
function count(term) {
  const b = term.buffer.active;
  return { scrollback: term.options.scrollback, rows: term.rows, length: b.length, baseY: b.baseY, viewportY: b.viewportY };
}
function capped(term, limit = app.settings.termScrollback) {
  assert.equal(term.options.scrollback, limit);
  assert.ok(term.buffer.active.baseY <= limit, JSON.stringify(count(term)));
  assert.ok(term.buffer.active.length <= limit + term.rows, JSON.stringify(count(term)));
}
async function replay(p, text, { resume = false, offset = 0, cols = 80, rows = 24, sizes = [] } = {}) {
  p.flow.open();
  const data = bytes(text);
  assert.equal(p.flow.snapshot({ offset, end: offset + data.length, cols, rows, sizes, resume, prefix: 0 }), true);
  if (data.length) p.flow.data(data);
  await drain(p.term);
}

test('first open reads persisted 5000; replay and continued output keep 5000 history rows plus viewport', async t => {
  assert.equal(app.settings.termScrollback, 5000);
  const f = fixture(t), p = f.create('first');
  await replay(p, lines(7000));
  assert.deepEqual(count(p.term), { scrollback: 5000, rows: 24, length: 5024, baseY: 5000, viewportY: 5000 });
  assert.ok(rowText(p.term, 0).startsWith('ROW-001977-'));
  for (let n = 0; n < 3; n++) { p.flow.data(bytes(lines(1000, 7000 + n * 1000))); await drain(p.term); capped(p.term); }
  assert.ok(rowText(p.term, 5022).startsWith('ROW-009999-'));
  t.diagnostic(JSON.stringify({ scenario: 'continued-output', ...count(p.term) }));
});

test('saved reduction reaches parked workspace, other host, hidden tab and floating buffers immediately', async t => {
  const f = fixture(t);
  app.settings.termScrollback = 20000; saveSettings();
  const workspace = f.create('workspace');
  await replay(workspace, lines(12000));
  f.park();
  const otherHost = f.create('other-host');
  await replay(otherHost, lines(12000));
  f.switchHost('host-B');
  const hidden = f.create('hidden'), visible = f.create('visible'), floating = f.create('floating');
  f.panes.delete(floating.key); f.floating(floating);
  for (const p of [hidden, visible, floating]) await replay(p, lines(12000));
  const terms = [workspace, otherHost, hidden, visible, floating];
  const original = terms.map(p => ({ term: p.term, sock: p.sock, tail: rowText(p.term, p.term.buffer.active.length - 2) }));
  const before = terms.map(p => ({ id: p.id, ...count(p.term) }));
  app.settings.termScrollback = 5000; saveSettings();
  assert.equal(JSON.parse(records.get('loom.settings')).termScrollback, 5000);
  t.diagnostic(JSON.stringify({ scenario: 'reduce-while-parked', before, after: terms.map(p => ({ id: p.id, ...count(p.term) })) }));
  for (const [i, p] of terms.entries()) {
    assert.equal(p.term.options.scrollback, 5000, `${p.id} uses saved limit`);
    capped(p.term); assert.equal(p.term.buffer.active.length, 5024);
    assert.equal(p.term, original[i].term); assert.equal(p.sock, original[i].sock);
    assert.equal(rowText(p.term, 5022), original[i].tail, 'latest output survives trimming');
  }
  // A returning tab reuses the pooled xterm, and a new/revived instance reads
  // the same setting. A released pane has no buffer to trim.
  assert.equal(f.pool.get('host-A:workspace'), workspace);
  hidden.release(); assert.equal(hidden.term, null);
  app.settings.termScrollback = 10000; saveSettings();
  for (const p of terms.filter(p => p.term)) capped(p.term, 10000);
  const fresh = f.create('fresh'); capped(fresh.term, 10000);
  hidden.makeTerm(); capped(hidden.term, 10000);
  app.settings.termScrollback = 5000; saveSettings();
});

test('task process opens at saved 5000 and trims live history when settings change', async t => {
  const f = fixture(t);
  app.settings.termScrollback = 5000; saveSettings();
  const p = f.transcript('task');
  assert.equal(p.term.options.scrollback, 5000, 'process pane uses saved limit on creation');
  p.accept({ generation: 0, next: 9000, text: lines(9000).replaceAll('\r\n', '\n'), status: 'running' });
  await drain(p.term); capped(p.term);
  app.settings.termScrollback = 20000; saveSettings();
  p.accept({ generation: 0, next: 18000, text: lines(9000, 9000).replaceAll('\r\n', '\n'), status: 'running' });
  await drain(p.term); assert.ok(p.term.buffer.active.length > 10000);
  app.settings.termScrollback = 5000; saveSettings();
  capped(p.term); assert.equal(p.term.buffer.active.length, 5024);
});

test('other-window storage event updates pooled instances before they are revisited', async t => {
  const f = fixture(t);
  app.settings.termScrollback = 20000; saveSettings();
  const p = f.create('parked'); await replay(p, lines(10000)); f.park();
  const next = JSON.stringify({ ...JSON.parse(records.get('loom.settings')), termScrollback: 5000 });
  records.set('loom.settings', next);
  listeners.get('storage')({ key: 'loom.settings', newValue: next });
  assert.equal(app.settings.termScrollback, 5000); capped(p.term); assert.equal(p.term.buffer.active.length, 5024);
});

test('clear, resumed reconnect and gap replay retain the configured cap without duplicating history', async t => {
  const f = fixture(t), p = f.create('reconnect');
  await replay(p, lines(7000));
  const before = count(p.term), first = rowText(p.term, 0), offset = p.flow.since();
  await replay(p, '', { resume: true, offset });
  assert.deepEqual(count(p.term), before); assert.equal(rowText(p.term, 0), first);
  assert.equal(p.flow.stats.resumes, 1); assert.equal(p.flow.stats.resets, 0);
  p.term.clear(); assert.equal(p.term.buffer.active.baseY, 0); capped(p.term);
  p.flow.data(bytes(lines(8000, 7000))); await drain(p.term); capped(p.term);
  p.flow.gap(); await replay(p, lines(9000, 15000), { offset: 1000000 });
  capped(p.term); assert.equal(p.flow.stats.resets, 1);
  assert.ok(rowText(p.term, p.term.buffer.active.length - 2).startsWith('ROW-023999-'));
  p.flow.data(bytes('\x1b[3J')); await drain(p.term);
  assert.equal(p.term.buffer.active.baseY, 0); capped(p.term);
  p.flow.data(bytes('\x1b[?1049h' + lines(6000))); await drain(p.term);
  assert.equal(p.term.buffer.active.type, 'alternate'); assert.equal(p.term.buffer.active.length, p.term.rows);
  p.flow.data(bytes('\x1b[?1049l')); await drain(p.term); capped(p.term);
  t.diagnostic(JSON.stringify({ scenario: 'reconnect', stats: p.flow.stats, ...count(p.term) }));
});

test('soft wrapping and resize count physical rows and keep the bound during geometry replay', async t => {
  const f = fixture(t), p = f.create('resize');
  await replay(p, lines(120, 0, 20), { cols: 20, rows: 4 });
  assert.equal(p.term.buffer.active.length, 121);
  p.term.resize(10, 4); assert.equal(p.term.buffer.active.length, 241);
  assert.equal(p.term.buffer.active.getLine(1).isWrapped, true);
  p.term.resize(5, 4); assert.equal(p.term.buffer.active.length, 481);
  p.term.resize(20, 4); assert.equal(p.term.buffer.active.length, 121);
  p.flow.data(bytes(lines(7000, 120, 20))); await drain(p.term); capped(p.term);
  p.term.resize(5, 4); capped(p.term); assert.equal(p.term.buffer.active.length, 5004);
  p.term.resize(80, 40); capped(p.term);
  const first = lines(4000), second = lines(4000, 4000), boundary = bytes(first).length;
  p.flow.gap();
  await replay(p, first + second, { cols: 80, rows: 24, sizes: [{ offset: boundary, cols: 40, rows: 30 }] });
  capped(p.term); assert.equal(p.term.rows, 30); assert.equal(p.term.buffer.active.length, 5030);
  t.diagnostic(JSON.stringify({ scenario: 'recorded-resize-replay', ...count(p.term) }));
});

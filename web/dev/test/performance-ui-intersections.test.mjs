// The bounded warm/diagnostics/UI package, using real parser and pane methods.
// DOM, transport and clocks are controlled; no PTY, browser or renderer opens.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { harness } from './support/terminal-geometry-harness.mjs';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { FitAddon } from '../../vendor/xterm/addon-fit.mjs';
import { extractText } from '../../js/termexport-model.js';
import { teamFixture } from '../team-workspace-fixture.mjs';

const bytes = text => new TextEncoder().encode(text);
const drain = p => new Promise(resolve => p.term.write('', resolve));
function realTerminal(p) {
  const term = new Terminal({ cols: 80, rows: 24, scrollback: 5000, allowProposedApi: true });
  const fit = new FitAddon(); term.loadAddon(fit);
  fit.proposeDimensions = () => ({ cols: p.host.offsetWidth / 10, rows: p.host.offsetHeight / 10 });
  const apply = fit.fit.bind(fit);
  fit.fit = () => {
    const previous = term._core._renderService;
    term._core._renderService = { clear() {}, refreshRows() {} };
    try { apply(); } finally { term._core._renderService = previous; }
  };
  return { term, fit };
}
function reveal(h, p) {
  const r = h.switchTimings.begin(p);
  h.advance(3); h.switchTimings.mark(r, 'revealMs');
  h.advance(5); p.ensureOpen(); p.applyMeasuredGrid();
  return r;
}
function assertUnobservedWarm(h, p) {
  const timing = h.switchTimings.read(p);
  assert.equal(timing.status, 'partial', 'a skipped fit fence cannot remain pending forever');
  assert.equal(timing.reason, 'same-grid-no-fence');
  assert.deepEqual([timing.revealMs, timing.outputFlushMs], [3, 8]);
  assert.deepEqual([timing.outputParsedMs, timing.gridMs, timing.nextFrameMs], [null, null, null]);
}

for (const mode of ['normal', 'alternate']) test(`warm ${mode}: long output and split ANSI/UTF-8 retain immediate input with honest timing`, { timeout: 5000 }, async t => {
  const h = harness({ terminalFactory: realTerminal }), p = h.pane();
  p.ws = 'ws'; p.el.offsetParent = {};
  t.after(() => { p.dispose(); h.close(); });
  h.ready(p); await drain(p); h.frame(); await drain(p);
  const term = p.term, socket = p.sock, epoch = p.flow.screenEpoch;
  if (mode === 'alternate') { socket.ws.message(bytes('\x1b[?1049h').buffer); await drain(p); }
  let fences = 0, fits = 0, resets = 0;
  const op = p.writeOp.bind(p), fit = p.fit.fit.bind(p.fit), reset = term.reset.bind(term);
  p.writeOp = (...args) => { fences++; return op(...args); };
  p.fit.fit = (...args) => { fits++; return fit(...args); };
  term.reset = (...args) => { resets++; return reset(...args); };
  h.wire.length = 0; p.host.offsetWidth = 0;
  const head = bytes(('retained output 界 0123456789\r\n').repeat(2500) + '\x1b[38;5;');
  socket.ws.message(head.buffer);
  p.host.offsetWidth = 800;
  reveal(h, p);
  const key = p.sendNow(bytes('K'));
  assert.equal(await key, true);
  assert.equal(h.inputs().length, 1);
  assert.deepEqual(h.inputs()[0].grid, [80, 24]);
  assert.equal(p.geometryInputReady(), true);
  assert.deepEqual([fences, fits, resets], [0, 0, 0]);
  // Resume both an incomplete CSI and a split multi-byte character.
  const tail = bytes('202m界🙂\x1b[0m\r\nEND');
  socket.ws.message(tail.slice(0, 5).buffer);
  socket.ws.message(tail.slice(5).buffer);
  await drain(p); h.frame(); await drain(p);
  assertUnobservedWarm(h, p);
  assert.equal(p.term, term); assert.equal(p.sock, socket);
  assert.equal(p.flow.screenEpoch, epoch);
  assert.equal(p.term.buffer.active.type, mode);
  const buffer = p.term.buffer.active;
  const line = buffer.getLine(buffer.baseY + buffer.cursorY - 1);
  assert.equal(line.translateToString(true), '界🙂');
  assert.equal(line.getCell(0).getFgColor(), 202);
  assert.match(extractText(buffer, term.cols), /界🙂\nEND$/);
  assert.equal(p.flow.offset, head.length + tail.length + (mode === 'alternate' ? bytes('\x1b[?1049h').length : 0));
  assert.equal(h.batch.pending, 0); assert.equal(h.made.length, 1);
  assert.deepEqual([fences, fits, resets], [0, 0, 0]);
});

test('two-pane DOM reveal keeps instances, independent timing and the old changed-grid input ordering', { timeout: 5000 }, async t => {
  const dom = await teamFixture({ members: [] }), h = harness();
  const a = h.pane('a'), b = h.pane('b');
  t.after(() => { a.dispose(); b.dispose(); h.close(); });
  const { h: node } = dom.util;
  for (const p of [a, b]) { p.ws = 'ws'; p.el = node('div.pane'); p.el.offsetParent = {}; h.ready(p, { outputEndSupported: false }); }
  const refs = [a.term, a.sock, b.term, b.sock];
  const panel = node('div.term-tabview'); panel.hidden = true;
  const root = node('div'); root.append(panel);
  const tab = { id: 'split', tree: { d: 'h', a: { k: 'terminal', id: 'a' }, b: { k: 'terminal', id: 'b' } }, focus: 'terminal:b' };
  const panes = new Map([[a.key, a], [b.key, b]]), state = { active: tab.id, tabs: [tab] }, frames = [];
  const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
  const section = name => {
    const body = source.match(new RegExp(`^function ${name}\\([\\s\\S]*?^}`, 'm'))?.[0];
    assert.ok(body, name); return body;
  };
  const renderTab = vm.runInNewContext(`${section('noteTabSwitch')}\n${section('renderTab')}\n${section('refitRevealedTab')}\nrenderTab`, {
    switchTimings: h.switchTimings, activeHostID: () => 'host-A', app: { wsId: 'ws' }, document: h.doc,
    cur: () => 'ctx', ctxUi: () => state, space: () => ({ el: root, tabEls: new Map([[tab.id, panel]]) }),
    pendingNewTab: null, panes, leafKeys: () => [a.key, b.key], paneKey: leaf => `${leaf.k}:${leaf.id}`,
    pendingSplits: new Map(), isFloating: () => false,
    // Keep the existing split layout seam: renderTab still rebuilds its wrapper.
    buildNode: () => node('div.split', a.el, b.el),
    applyZoom() {}, renderTabHeaders() {}, dedupeHeads() {}, applyBroadcast() {}, syncPaneCloseButtons() {}, bgPump() {},
    requestAnimationFrame: fn => frames.push(fn),
  });
  a.write('old-a'); b.write('old-b'); b.host.offsetWidth = 400;
  h.wire.length = 0;
  const saved = JSON.stringify(state);
  renderTab('ctx', tab);
  assert.equal(JSON.stringify(state), saved, 'a pending refit is not a layout edit');
  frames.splice(0).forEach(fn => fn()); h.frame();
  assert.equal(JSON.stringify(state), saved, 'a completed refit leaves the layout unchanged');
  const first = a.sendNow(bytes('A')), second = b.sendNow(bytes('B'));
  await first;
  assert.deepEqual(h.inputs().map(input => input.id), ['a']);
  assert.equal(b.term.cols, 80, 'local resize still waits for already queued output');
  h.parse(); await second;
  b.applyMeasuredGrid();
  assert.equal(h.switchTimings.read(b).status, 'pending', 'a same-grid follow-up preserves an observed fence awaiting rAF');
  h.frame();
  assert.equal(a.term.parsed.at(-1).grid[0], 80);
  assert.equal(b.term.parsed.at(-1).grid[0], 80);
  assert.equal(b.term.cols, 40);
  assert.deepEqual(h.inputs().map(input => [input.id, input.grid]), [['a', [80, 24]], ['b', [40, 24]]]);
  assert.equal(h.switchTimings.read(a).reason, 'same-grid-no-fence');
  assert.equal(h.switchTimings.read(b).status, 'complete');
  assert.notEqual(h.switchTimings.read(a).sequence, h.switchTimings.read(b).sequence);
  assert.deepEqual([a.term, a.sock, b.term, b.sock], refs);
  assert.equal(a.el.parentNode, b.el.parentNode); assert.equal(a.el.parentNode.parentNode, panel);
  assert.equal(panel.hidden, false); assert.equal(h.made.length, 2);
});

test('settled ended-pane warm reveal retains the same history buffer and geometry behavior', { timeout: 5000 }, async t => {
  const h = harness({ terminalFactory: realTerminal }), p = h.pane();
  p.ws = 'ws'; p.el.offsetParent = {};
  t.after(() => { p.dispose(); h.close(); });
  h.ready(p); await drain(p); h.frame(); await drain(p);
  p.sock.ws.message(bytes('ended output\r\nretained history').buffer); await drain(p);
  p.info.alive = false; p.info.exitCode = 17; // the existing ended metadata; no real process
  const term = p.term, socket = p.sock, buffer = term.buffer.normal, epoch = p.flow.screenEpoch;
  const text = extractText(buffer, term.cols);
  h.wire.length = 0;
  reveal(h, p); await drain(p); h.frame();
  assertUnobservedWarm(h, p);
  assert.equal(p.term, term); assert.equal(p.sock, socket); assert.equal(term.buffer.normal, buffer);
  assert.equal(extractText(buffer, term.cols), text); assert.equal(p.flow.screenEpoch, epoch);
  assert.equal(p.info.alive, false); assert.equal(p.info.exitCode, 17);
  assert.deepEqual(h.wire.map(message => message.kind), ['resize'], 'retain the source warm path size declaration');
});

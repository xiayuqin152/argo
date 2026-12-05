// Only the new split/focus/diagnostics/sync-output intersections. No browser,
// PTY, live transport or unrelated source matrix is started.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { setTimeout as turn } from 'node:timers/promises';
import { TerminalSwitchTimings } from '../../js/terminal-switch-timing.js';
import { createResizeGate } from '../../js/ptyresize.js';
import { orderedInput, INPUT_CHUNK, INPUT_HTTP_TIMEOUT_MS } from '../../js/inputbatch.js';
import { harness } from './support/terminal-geometry-harness.mjs';
import { viewportFixture, write } from './support/xterm-viewport-harness.mjs';

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const part = (start, end) => source.slice(source.indexOf(start), source.indexOf(end, source.indexOf(start) + start.length));
const fixtureURL = new URL('./terminal-navigation-input.test.mjs', import.meta.url);
const navigation = fs.readFileSync(fixtureURL, 'utf8').split("for (const origin of ['body', 'split'])")[0]
  .replace(/^import (.+) from '(\.[^']+)';$/gm, (_all, spec, path) => `import ${spec} from ${JSON.stringify(new URL(path, fixtureURL).href)};`)
  .replaceAll(', import.meta.url)', ', ' + JSON.stringify(fixtureURL.href) + ')');
const { fixture: navigationFixture } = await import('data:text/javascript;base64,'
  + Buffer.from(navigation + '\nexport { fixture };').toString('base64'));
const noop = () => {};
const bytes = text => new TextEncoder().encode(text);
const drain = p => write(p.term, '');

// The navigation fixture supplies real key ownership; replace its layout seam
// with production activate/renderTab/mountedNode/buildNode in the same VM.
function layout(context, dom, panes) {
  const keys = n => !n ? [] : n.k ? [`${n.k}:${n.id}`] : [...keys(n.a), ...keys(n.b)];
  const h = (spec, ...args) => {
    const [tag, ...classes] = spec.split('.'), node = dom.document.createElement(tag);
    node.className = classes.join(' ');
    for (const arg of args) {
      if (arg?.nodeType || typeof arg === 'string') node.append(arg);
      else if (arg) for (const [key, value] of Object.entries(arg)) {
        if (key === 'style' || key === 'dataset') Object.assign(node[key], value);
        else if (key.startsWith('on')) node.addEventListener(key.slice(2), value);
        else node.setAttribute(key, value);
      }
    }
    return node;
  };
  const leaf = p => ({ k: 'terminal', id: p.id });
  const tab = { id: 'cached-split', focus: panes.at(-1).key, tree: { d: 'h', r: .5, a: leaf(panes[0]), b: leaf(panes[1]) } };
  const model = { active: tab.id, tabs: [tab] }, space = { el: h('div.ctx-space'), tabEls: new Map() };
  dom.document.body.append(space.el);
  let appends = 0;
  const append = dom.Node.prototype.append;
  dom.Node.prototype.append = function(...items) {
    appends += items.filter(n => panes.some(p => p.el === n)).length;
    return append.apply(this, items);
  };
  Object.assign(context, {
    document: dom.document, h, panes: new Map(panes.map(p => [p.key, p])),
    T: () => model, ctxUi: () => model, cur: () => 'ctx', tabOf: () => tab, space: () => space,
    paneKey: n => `${n.k}:${n.id}`, leafKeys: keys, pendingSplits: new Map(), pendingNewTab: null,
    isFloating: () => false, applyZoom: noop, renderTabHeaders: noop, dedupeHeads: noop,
    applyBroadcast: noop, syncPaneCloseButtons: noop, bgPump: noop, renderTabs: noop, saveUiNow: noop,
    splitDivider: () => h('div.pane-divider'), bindSplitDivider: noop,
  });
  const api = vm.runInNewContext(part('function noteTabSwitch(', '// 「3 分钟前」')
    + part('function buildNode(tab,', 'function splitDivider(')
    + part('function activate(tabId)', '// ---------- deferred focus')
    + '\n({renderTab, activate})', context);
  return { ...api, tab, model, view: () => space.tabEls.get(tab.id), appends: () => appends,
    render: () => api.renderTab('ctx', tab), reset: () => { appends = 0; } };
}

for (const supported of [false, true]) test(`IME final combination capability=${supported}: late commit and warm first key retain their owners`, { timeout: 5000 }, async t => {
  const f = navigationFixture(t, { origin: 'split' }), { p, context, document } = f;
  document.visibilityState = 'visible'; document.hasFocus = () => true;
  const timings = new TerminalSwitchTimings({ now: () => 0, frame: context.requestAnimationFrame, cancel: context.cancelAnimationFrame });
  for (const input of [f.old, f.target]) {
    input.attachQueued('BASE'); await input.flush();
    const pane = input.p, offset = pane.flow.offset;
    pane.flow.open(); pane.flow.snapshot({ offset, end: offset, cols: pane.term.cols, rows: pane.term.rows,
      prefix: 0, sizes: [], resume: true, outputEndSupported: supported });
    await input.flush();
    Object.assign(input.context, { switchTimings: timings, count: noop, nativeWindowKey: false,
      orderedInput, INPUT_CHUNK, INPUT_HTTP_TIMEOUT_MS,
      resizeGate: createResizeGate({ isDragging: () => false }), document });
    pane.ws = 'workspace'; pane.alignComposerToGrid = noop;
    pane.fit.proposeDimensions = () => ({ cols: pane.term.cols, rows: pane.term.rows });
    pane.sock.sendJSON = () => true;
    pane.sock.sendInput = (data, user) => { input.wire.push({ text: new TextDecoder().decode(data), user }); return true; };
    pane.inputQueue = Object.getPrototypeOf(pane).inputQueue;
    pane.claimOnActivity = Object.getPrototypeOf(pane).claimOnActivity;
    assert.equal(pane.sendResize(), true);
  }
  p.refit = Object.getPrototypeOf(p).refit.bind(p);
  const l = layout(context, f.dom, [f.old.p, p]); l.render(); f.frame(); f.frame(); await drain(p);
  const root = l.view()._treeRoot, epoch = p.flow.screenEpoch, old = f.old.p.term.textarea;
  old.focus();
  f.dom.dispatch(old, 'compositionstart'); old.value = 'nihao';
  f.dom.dispatch(old, 'compositionupdate', { data: 'nihao' }); await turn(5);
  f.dom.dispatch(old, 'compositionend', { data: '你好' });
  l.model.active = 'away'; l.view().hidden = true; l.reset();
  let fences = 0, fits = 0, opens = 0;
  const op = p.writeOp.bind(p), open = p.ensureOpen.bind(p);
  p.writeOp = (...args) => { fences++; return op(...args); };
  p.ensureOpen = () => { opens++; return open(); };
  p.fit.fit = () => { fits++; };
  p.flow.data(bytes(('queued 界\r\n').repeat(1000) + '\x1b[38;5;'));
  assert.equal(context.termBatch.pending, 1);
  assert.equal(f.select(), true); f.key('Enter');
  assert.deepEqual(f.old.wire, [{ text: '你好', user: true }]);
  assert.deepEqual(f.target.wire, [{ text: '\r', user: true }]);
  assert.equal(document.activeElement, p.term.textarea);
  assert.deepEqual([opens, fences, fits, l.appends()], [0, 0, 0, 0]);
  assert.equal(context.termBatch.pending, 1); assert.equal(p.geometryInputReady(), true);
  old.value = '你好'; await turn(5); // Original timer sees the already-consumed old record.
  const target = p.term.textarea;
  f.dom.dispatch(target, 'compositionstart'); target.value = 'shijie';
  f.dom.dispatch(target, 'compositionupdate', { data: 'shijie' }); await turn(5);
  f.dom.dispatch(target, 'compositionend', { data: '世界🙂' });
  const owner = document.createElement('input'); document.body.append(owner); owner.focus();
  assert.deepEqual(f.target.wire, [{ text: '\r', user: true }, { text: '世界🙂', user: true }]);
  target.value = '世界🙂'; await turn(5); f.frame(); f.frame(); await drain(p);
  const tail = bytes('202m界🙂\x1b[0m'); p.flow.data(tail.slice(0, 5)); p.flow.data(tail.slice(5)); await f.target.flush();
  assert.deepEqual(f.old.wire, [{ text: '你好', user: true }]);
  assert.deepEqual(f.target.wire, [{ text: '\r', user: true }, { text: '世界🙂', user: true }]);
  assert.equal(document.activeElement, owner); assert.equal(p.flow.screenEpoch, epoch);
  assert.ok(l.view()._treeRoot === root); assert.deepEqual([opens, fences, fits, l.appends()], [1, 0, 0, 0]);
  assert.equal(context.termBatch.pending, 0);
  const line = p.term.buffer.active.getLine(p.term.buffer.active.baseY + p.term.buffer.active.cursorY);
  assert.equal(line.translateToString(true), '界🙂'); assert.equal(line.getCell(0).getFgColor(), 202);
  assert.equal(timings.read(p).reason, 'same-grid-no-fence');
  t.diagnostic(JSON.stringify({ supported, old: f.old.wire, target: f.target.wire, fences, fits, appends: l.appends() }));
});

for (const supported of [false, true]) for (const mode of ['normal', 'alternate']) test(`cached split ${mode} capability=${supported}: pre-frame LD key leaves backlog and no-fence diagnostics intact`, { timeout: 5000 }, async t => {
  const f = navigationFixture(t, { origin: mode === 'normal' ? 'body' : 'split' });
  const { p, context, document } = f;
  document.visibilityState = 'visible'; document.hasFocus = () => true;
  const timings = new TerminalSwitchTimings({ now: () => 0, frame: context.requestAnimationFrame, cancel: context.cancelAnimationFrame });
  for (const input of [f.old, f.target]) {
    input.attachQueued('BASE'); await input.flush();
    const pane = input.p;
    const offset = pane.flow.offset;
    pane.flow.open();
    pane.flow.snapshot({ offset, end: offset, cols: pane.term.cols, rows: pane.term.rows,
      prefix: 0, sizes: [], resume: true, outputEndSupported: supported });
    await input.flush();
    Object.assign(input.context, { switchTimings: timings, count: noop, nativeWindowKey: false,
      orderedInput, INPUT_CHUNK, INPUT_HTTP_TIMEOUT_MS,
      resizeGate: createResizeGate({ isDragging: () => false }), document });
    pane.ws = 'workspace'; pane.alignComposerToGrid = noop;
    pane.fit.proposeDimensions = () => ({ cols: pane.term.cols, rows: pane.term.rows });
    pane.sock.sendJSON = () => true;
    pane.sock.sendInput = (data, user) => { input.wire.push({ text: new TextDecoder().decode(data), user }); return true; };
    pane.inputQueue = Object.getPrototypeOf(pane).inputQueue;
    pane.claimOnActivity = Object.getPrototypeOf(pane).claimOnActivity;
    assert.equal(pane.sendResize(), true);
  }
  // Keep the real refit (the source input fixture normally omits layout).
  p.refit = Object.getPrototypeOf(p).refit.bind(p);
  const l = layout(context, f.dom, [f.old.p, p]);
  l.render(); f.frame(); f.frame(); await drain(p);
  if (mode === 'alternate') await write(p.term, '\x1b[?1049h');
  const term = p.term, socket = p.sock, epoch = p.flow.screenEpoch;
  const root = l.view()._treeRoot;
  if (mode === 'alternate') f.old.p.term.textarea.focus();
  else document.activeElement = document.body;
  l.model.active = 'away'; l.view().hidden = true; l.reset();
  let opens = 0, refits = 0, fences = 0, fits = 0;
  const open = p.ensureOpen.bind(p), refit = p.refit.bind(p), op = p.writeOp.bind(p);
  p.ensureOpen = () => { opens++; return open(); };
  p.refit = () => { refits++; return refit(); };
  p.writeOp = (...args) => { fences++; return op(...args); };
  p.fit.fit = () => { fits++; };
  p.write(bytes(('queued 界\r\n').repeat(1000) + '\x1b[38;5;'));
  assert.equal(context.termBatch.pending, 1);
  assert.equal(f.select(), true);
  assert.equal(document.activeElement, p.term.textarea);
  f.key('Enter');
  assert.deepEqual(f.target.wire, [{ text: '\r', user: true }]); assert.deepEqual(f.old.wire, []);
  assert.deepEqual([opens, refits, fences, fits], [0, 0, 0, 0]);
  assert.equal(context.termBatch.pending, 1);
  assert.equal(l.appends(), 0); assert.ok(l.view()._treeRoot === root);
  assert.equal(p.geometryInputReady(), true);
  const owner = document.createElement('input'); document.body.append(owner); owner.focus();
  f.frame(); f.frame(); await drain(p);
  const tail = bytes('202m界🙂\x1b[0m');
  p.write(tail.slice(0, 5)); p.write(tail.slice(5)); await f.target.flush();
  assert.equal(document.activeElement, owner);
  assert.deepEqual([opens, refits, fences, fits], [1, 1, 0, 0]);
  assert.equal(context.termBatch.pending, 0);
  assert.equal(p.term, term); assert.equal(p.sock, socket); assert.equal(p.flow.screenEpoch, epoch);
  assert.equal(term.buffer.active.type, mode);
  const line = term.buffer.active.getLine(term.buffer.active.baseY + term.buffer.active.cursorY);
  assert.equal(line.translateToString(true), '界🙂'); assert.equal(line.getCell(0).getFgColor(), 202);
  const timing = timings.read(p);
  assert.equal(timing.status, 'partial'); assert.equal(timing.reason, 'same-grid-no-fence');
  assert.deepEqual([timing.outputParsedMs, timing.gridMs, timing.nextFrameMs], [null, null, null]);
  t.diagnostic(JSON.stringify({ mode, supported, appends: l.appends(), opens, refits, fences, fits, timing: timing.reason }));
});

test('new-capability first key owns focus immediately while its changed grid follows ordered output', { timeout: 5000 }, async t => {
  const f = navigationFixture(t, { origin: 'split' }), { p, context, document } = f;
  document.visibilityState = 'visible'; document.hasFocus = () => true;
  f.target.attachQueued(''); await f.target.flush();
  p.flow.open(); p.flow.snapshot({ offset: 0, end: 0, cols: 20, rows: 6,
    prefix: 0, sizes: [], resume: true, outputEndSupported: true });
  await f.target.flush();
  Object.assign(context, { count: noop, nativeWindowKey: false, orderedInput, INPUT_CHUNK, INPUT_HTTP_TIMEOUT_MS,
    resizeGate: createResizeGate({ isDragging: () => false }), document });
  const sent = [];
  p.alignComposerToGrid = noop;
  p.sock.sendJSON = m => { sent.push(structuredClone(m)); return true; };
  p.sock.sendInput = (data, user) => { sent.push({ type: 'input', text: new TextDecoder().decode(data), user }); return true; };
  p.inputQueue = Object.getPrototypeOf(p).inputQueue;
  p.claimOnActivity = Object.getPrototypeOf(p).claimOnActivity;
  p.fit.proposeDimensions = () => ({ cols: 10, rows: 6 });
  p.flow.data(bytes('\x1b[0m')); // existing output makes the parser fence asynchronous
  assert.equal(f.select(), true); f.key('Enter');
  assert.equal(document.activeElement, p.term.textarea);
  assert.equal(p.term.cols, 20); assert.deepEqual(sent, [], 'first key waits for its existing output fence');
  // Automatic replies retain their independent path while user input waits.
  assert.equal(await p.sendNow(bytes('REPLY'), false), true);
  assert.deepEqual(sent, [{ type: 'input', text: 'REPLY', user: false }]);
  await f.target.flush();
  assert.deepEqual(sent.slice(1), [{ type: 'resize', cols: 10, rows: 6 }, { type: 'input', text: '\r', user: true }]);
  assert.deepEqual(f.old.wire, []); assert.equal(p.term.cols, 20);
  p.flow.data(bytes('01234567890123456789\r\x1b[2KSTATUS\r\n'));
  p.resizeScreen(10, 6); await f.target.flush();
  assert.equal(p.term.cols, 10);
  assert.equal(p.term.buffer.active.getLine(0).translateToString(true), 'STATUS');
  assert.deepEqual([p.term.buffer.active.cursorX, p.term.buffer.active.cursorY], [0, 1]);
  assert.equal(p.geometryInputReady(), true);
});

test('cached split reveal after paused END starts only the next DEC2026 deadline', { timeout: 5000 }, async t => {
  const f = viewportFixture(t, { visible: true });
  let now = 0, timerID = 0, fits = 0;
  const timers = new Map(), draws = [];
  f.dom.window.setTimeout = (fn, delay) => { const id = ++timerID; timers.set(id, { at: now + delay, fn }); return id; };
  f.dom.window.clearTimeout = id => timers.delete(id);
  const renderer = f.render._renderer.value, render = renderer.renderRows;
  renderer.renderRows = (start, end) => { render(start, end); draws.push({ at: now, start, end, text: f.term.buffer.active.getLine(0).translateToString(true) }); };
  const h = harness({ terminalFactory: () => ({ term: f.term, fit: { proposeDimensions: () => ({ cols: 80, rows: 24 }), fit: () => { fits++; f.term.resize(80, 24); } } }) });
  t.after(() => { h.close(); f.dispose(); assert.equal(timers.size, 0); });
  const p = h.pane('LD'); p.ws = 'ws'; p.el = f.host;
  h.ready(p); await drain(p); h.frame(); await drain(p); h.frame();
  assert.equal(p.geometryInputReady(), true);
  const other = { id: 'other', key: 'terminal:other', el: f.dom.document.createElement('div'), ensureOpen: noop, refit: noop };
  const context = { app: { wsId: 'ws' }, activeHostID: () => 'host-A', switchTimings: h.switchTimings,
    requestAnimationFrame: fn => { const id = Symbol(); h.frames.set(id, fn); return id; } };
  f.dom.document.visibilityState = 'visible';
  const l = layout(context, f.dom, [other, p]); l.render(); h.frame(); h.frame(); await drain(p); f.frame();
  const root = l.view()._treeRoot, term = p.term, epoch = p.flow.screenEpoch;
  fits = 0;
  const emit = async text => { p.sock.ws.message(bytes(text).buffer); h.batch.flushAll(); await drain(p); };
  const screen = text => '\x1b[H\x1b[2K' + text, BEGIN = '\x1b[?2026h', END = '\x1b[?2026l';
  await emit(screen('COMMITTED')); f.frame(); draws.length = 0;
  now = 20; await emit(BEGIN + screen('PARTIAL'));
  assert.deepEqual([...timers.values()].map(x => x.at), [1020]);
  now = 100; l.model.active = 'away'; l.view().hidden = true; f.visible(false);
  now = 300; await emit(END + BEGIN + screen('NEXT'));
  assert.equal(timers.size, 0, 'paused END retires the earlier block before BEGIN');
  assert.equal(f.term.modes.synchronizedOutputMode, true); assert.equal(draws.length, 0);
  now = 800; l.model.active = l.tab.id; l.reset(); l.render(); f.visible(true); h.frame(); h.frame(); await drain(p); f.frame();
  assert.equal(l.appends(), 0); assert.ok(l.view()._treeRoot === root);
  assert.deepEqual([...timers.values()].map(x => x.at), [1800]);
  now = 1020; f.frame(); assert.equal(draws.length, 0);
  now = 1799; f.frame(); assert.equal(f.term.modes.synchronizedOutputMode, true);
  now = 1800; for (const [id, timer] of [...timers]) if (timer.at <= now) { timers.delete(id); timer.fn(); } f.frame();
  assert.equal(f.term.modes.synchronizedOutputMode, false);
  assert.deepEqual(draws, [{ at: 1800, start: 0, end: 23, text: 'NEXT' }]);
  assert.equal(timers.size, 0); assert.equal(p.term, term); assert.equal(p.flow.screenEpoch, epoch);
  assert.equal(fits, 0, 'warm reveal does not repeat the initial geometry fence');
  assert.equal(h.switchTimings.read(p).reason, 'same-grid-no-fence');
  t.diagnostic(JSON.stringify({ appends: l.appends(), deadline: 1800, draws }));
});

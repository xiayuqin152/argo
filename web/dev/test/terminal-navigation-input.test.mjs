// Browser-free regression of the scout's body/retained-split counterexamples.
// Production navigation, TerminalPane, xterm keys/composition and input queues;
// only DOM, frame scheduling, layout and transport are controlled locally.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { setTimeout as turn } from 'node:timers/promises';
import { createDOM } from './support/overlay-dom.mjs';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { sameLogicalFocusTarget } from '../../js/focus.js';
import { beginNavigation } from '../../js/navigation.js';

const read = path => fs.readFileSync(new URL(path, import.meta.url), 'utf8');
const source = process.env.LOOM_TERMINAL_FOCUS_SOURCE
  ? fs.readFileSync(process.env.LOOM_TERMINAL_FOCUS_SOURCE, 'utf8') : read('../../js/terminals.js');
const part = (text, start, end) => {
  const a = text.indexOf(start), b = text.indexOf(end, a + start.length);
  assert.ok(a >= 0 && b > a, start);
  return text.slice(a, b).replace(/^export /gm, '');
};
const moduleURL = text => 'data:text/javascript;base64,' + Buffer.from(text).toString('base64');
// Reuse the scout's real input fixture without registering its unrelated matrix.
const fixtureURL = new URL('./terminal-reading-input.test.mjs', import.meta.url);
let fixtureSource = fs.readFileSync(fixtureURL, 'utf8');
fixtureSource = fixtureSource.slice(0, fixtureSource.indexOf("for (const stage of ['empty', 'parsed'])"))
  .replace(/from '(\.[^']+)'/g, (_all, path) => `from ${JSON.stringify(new URL(path, fixtureURL).href)}`)
  .replaceAll('import.meta.url', JSON.stringify(fixtureURL.href))
  .replace('p, state, wire, fanout, warnings, dialogs, attachQueued, flush,',
    'context, frames, p, state, wire, fanout, warnings, dialogs, attachQueued, flush,');
const { fixture: inputFixture } = await import(moduleURL(fixtureSource + '\nexport { fixture };'));
const bundle = new URL('../../vendor/xterm/xterm.mjs', import.meta.url);
const xtermSource = fs.readFileSync(bundle, 'utf8').replace("from './deferred-reflow.mjs'",
  `from ${JSON.stringify(new URL('./deferred-reflow.mjs', bundle).href)}`);
const { CompositionHelper } = await import(moduleURL(xtermSource + '\nexport { $t as CompositionHelper };'));
const noop = () => {};

function fixture(t, { origin = 'body', cold = false, released = false, chat = false } = {}) {
  const dom = createDOM(), { document } = dom;
  dom.Node.prototype.removeChild = function(child) { child.remove(); return child; };
  const focus = dom.Node.prototype.focus;
  dom.Node.prototype.focus = function(...args) {
    const old = document.activeElement;
    focus.apply(this, args);
    if (old !== document.activeElement) {
      dom.dispatch(old, 'blur', { relatedTarget: document.activeElement });
      dom.dispatch(document.activeElement, 'focus', { relatedTarget: old });
    }
  };
  const attach = (f, id) => {
    const { context, p } = f;
    p.id = id; p.key = `terminal:${id}`;
    const el = document.createElement('div'), host = document.createElement('div');
    el.dataset.pane = p.key; el.append(host); document.body.append(el);
    host.offsetWidth = 800; host.offsetHeight = 240;
    Object.assign(p, { el, host, onKey: () => false });
    Object.assign(context, { document, window: dom.window, WebglAddon: null, isMac: false, isShiftEnter: () => false,
      createImeGuard: () => createImeGuard({ schedule: fn => context.requestAnimationFrame(fn) }), bindImeGuard,
      onFocus: noop });
    vm.runInContext(part(source, 'const termImeBound = ', '// TM-04:'), context);
    p.connect = () => { p.sock = { open: true, generation: 1, close: noop, sendJSON: noop }; };
    // Real xterm open() needs a renderer. Supply only its DOM wiring, as in
    // the scout; keys, composition, onData and TerminalPane.focus stay real.
    p.openTerm = () => {
      const core = p.term._core;
      const xterm = document.createElement('div'), ta = document.createElement('textarea');
      const view = document.createElement('div');
      xterm.append(ta, view); host.append(xterm);
      core.textarea = ta; core.element = xterm;
      core._compositionHelper = new CompositionHelper(ta, view, core._bufferService,
        core.optionsService, core.coreService, { dimensions: { css: { cell: { width: 10, height: 18 } } } });
      core.updateCursorStyle = noop; core._showCursor = noop;
      ta.addEventListener('blur', () => core._handleTextAreaBlur());
      ta.addEventListener('focus', () => context.onFocus(p.key));
      core._bindKeys();
      context.bindTerminalIme(p.term, () => null, e => p.onKey(e));
    };
    p.openTerm();
    return f;
  };
  const old = attach(inputFixture(t), 'old'), target = attach(inputFixture(t), 'LD');
  const { p, context, frames } = target;
  const composer = document.createElement('textarea'); p.el.append(composer);
  if (chat) p.chat = { active: true, focus: () => composer.focus(), cancelRead: noop };
  if (released) p.release();
  else if (cold) { p.host.textContent = ''; p.term._core.textarea = null; p.term._core.element = null; p.opened = false; }
  const tab = { id: 'tab-LD', focus: old.p.key, tree: { k: 'terminal', id: 'LD' } };
  let currentContext = 'ctx', activeTab = 'tab-old', refits = 0;
  const refit = p.refit;
  p.refit = () => { refits++; refit.call(p); };
  const layout = () => context.requestAnimationFrame(() => { p.ensureOpen(); p.refit(); });
  Object.assign(context, {
    beginNavigation, sameLogicalFocusTarget, termKey: id => `terminal:${id}`,
    panes: new Map([[p.key, p], [old.p.key, old.p]]),
    tabOf: () => tab, cur: () => currentContext, T: () => ({ active: activeTab }),
    activate: id => { activeTab = id; layout(); }, renderTab: layout,
    bus: { emit(name, ctx) { if (name === 'want-context') currentContext = ctx; } },
  });
  vm.runInContext(part(source, 'let pendingFocusFrames = []', '// API/CLI session launches'), context);
  vm.runInContext('let userMoved = false;\n' + part(read('../../js/main.js'),
    "for (const ev of ['pointerdown', 'keydown'])", '// Capabilities and home directory'), context);
  const frame = () => { const pending = [...frames.values()]; frames.clear(); for (const fn of pending) fn(); };
  if (origin === 'split') old.p.term.textarea.focus();
  const key = (name, extra = {}) => {
    const event = dom.dispatch(document.activeElement, 'keydown', {
      key: name, code: name, keyCode: name === 'Enter' ? 13 : name.toUpperCase().charCodeAt(0), isTrusted: true, ...extra,
    });
    if (name.length === 1 && !event.defaultPrevented) dom.dispatch(document.activeElement, 'keypress', {
      key: name, charCode: name.charCodeAt(0), keyCode: name.charCodeAt(0), isTrusted: true,
    });
    return event;
  };
  return { dom, document, old, target, p, context, composer, tab, frame, key,
    select: options => context.focusTerminal('LD', options), refits: () => refits,
    pending: () => vm.runInContext('terminalFocusPending()', context),
    changeContext: value => { currentContext = value; } };
}

for (const origin of ['body', 'split']) {
  for (const input of ['ASCII', 'Enter', 'composition']) {
    test(`${origin}: pre-frame ${input} belongs to the selected LD`, async t => {
      const f = fixture(t, { origin });
      assert.equal(f.select(), true);
      const ta = f.p.term.textarea;
      console.log('HANDOFF', JSON.stringify({ origin, input, active: f.document.activeElement === ta ? 'LD'
        : f.document.activeElement === f.old.p.term.textarea ? 'old' : 'body' }));
      // Assert input before running any navigation/layout frame. Dispatch at
      // the actual active element, never directly at the intended recipient.
      if (input === 'composition') {
        f.key('Process', { code: 'KeyN', keyCode: 229, isComposing: true });
        f.dom.dispatch(f.document.activeElement, 'compositionstart');
        f.document.activeElement.value = 'nihao';
        f.dom.dispatch(f.document.activeElement, 'compositionupdate', { data: 'nihao' });
        assert.equal(f.p.term._core._compositionHelper.isComposing, true, 'composition must start in LD before the frame');
        assert.equal(f.old.p.term._core._compositionHelper.isComposing, false);
        await turn(5);
        f.document.activeElement.value = '你好';
        f.dom.dispatch(f.document.activeElement, 'compositionend', { data: '你好' });
        await turn(5);
      } else {
        f.key(input === 'ASCII' ? 'a' : 'Enter');
        console.log('FIRST-KEY', JSON.stringify({ origin, input, LD: f.target.wire, old: f.old.wire,
          oldCodes: f.old.wire.flatMap(({ text }) => [...text].map(c => c.codePointAt(0))) }));
      }
      assert.deepEqual(f.target.wire, [{ text: input === 'ASCII' ? 'a' : input === 'Enter' ? '\r' : '你好', user: true }]);
      assert.deepEqual(f.old.wire, [], 'the still-visible old split cannot receive the first key');
      assert.equal(f.document.activeElement, ta);
      assert.equal(f.refits(), 0, 'a warm handoff leaves refit on its existing frame');
      f.frame();
      assert.equal(f.document.activeElement, ta);
      assert.equal(f.pending(), false);
      assert.equal(f.refits(), 2, 'activate/render refits still run when a real key cancels the old intent');
    });
  }
}

test('a warm handoff without input retains the original layout/focus frame work', t => {
  const f = fixture(t, { origin: 'split' });
  f.select();
  assert.ok(f.document.activeElement === f.p.term.textarea, 'warm target is focused before the frame');
  assert.equal(f.refits(), 0);
  assert.equal(f.pending(), true);
  f.frame();
  assert.equal(f.document.activeElement, f.p.term.textarea);
  assert.equal(f.refits(), 3);
  assert.equal(f.pending(), false);
});

for (const surface of ['modal', 'palette', 'composer']) {
  for (const interaction of ['focus', 'pointerdown']) {
    test(`a later ${surface} ${interaction} keeps ownership after all navigation frames`, t => {
      const f = fixture(t);
      f.select();
      const owner = surface === 'composer' ? f.composer : f.document.createElement('input');
      if (surface !== 'composer') { const box = f.document.createElement('div'); box.className = surface; box.append(owner); f.document.body.append(box); }
      if (interaction === 'pointerdown') f.dom.dispatch(owner, 'pointerdown', { isTrusted: true });
      owner.focus(); f.frame(); f.frame();
      assert.equal(f.document.activeElement, owner);
      assert.deepEqual(f.target.wire, []); assert.deepEqual(f.old.wire, []);
    });
  }
}

for (const state of ['cold', 'released']) {
  test(`${state}: the newly opened xterm owns the first pre-frame key`, t => {
    const f = fixture(t, { origin: 'split', [state]: true });
    f.select(); f.key('Enter');
    assert.ok(f.document.activeElement === f.p.term?.textarea, 'the opened target owns input before the frame');
    assert.equal(f.p.released, false);
    assert.equal(f.p.opened, true);
    assert.deepEqual(f.target.wire, [{ text: '\r', user: true }]);
    assert.deepEqual(f.old.wire, []);
    f.frame();
    assert.equal(f.document.activeElement, f.p.term.textarea);
  });
}

test('an active target chat composer receives focus without focusing its hidden xterm', t => {
  const f = fixture(t, { chat: true, origin: 'split' });
  f.select();
  assert.ok(f.document.activeElement === f.composer, 'the selected chat composer owns input before the frame');
  f.frame();
  assert.equal(f.document.activeElement, f.composer);
  assert.deepEqual(f.target.wire, []); assert.deepEqual(f.old.wire, []);
});

test('stale intent and invalid async scope never select or focus the target', t => {
  const f = fixture(t, { origin: 'split' }), intent = beginNavigation();
  beginNavigation();
  assert.equal(f.select({ intent }), false);
  assert.equal(f.select({ valid: () => false }), false);
  assert.equal(f.tab.focus, f.old.p.key);
  assert.equal(f.document.activeElement, f.old.p.term.textarea);
  assert.equal(f.pending(), false);
});

test('a new owner established while rendering survives the handoff and its frames', t => {
  const f = fixture(t), owner = f.document.createElement('input'); f.document.body.append(owner);
  f.context.renderTab = () => owner.focus();
  f.select(); f.frame();
  assert.ok(f.document.activeElement === owner, 'the new render owner keeps input');
});

test('context navigation completes before the synchronous handoff', t => {
  const f = fixture(t, { origin: 'split' }); f.changeContext('other');
  f.select(); f.key('a');
  assert.deepEqual(f.target.wire, [{ text: 'a', user: true }]);
  assert.deepEqual(f.old.wire, []);
});

test('navigation invalidated during rendering cannot take the keyboard', t => {
  const f = fixture(t, { origin: 'split' });
  f.context.renderTab = () => beginNavigation();
  f.select(); f.frame();
  assert.equal(f.document.activeElement, f.old.p.term.textarea);
  assert.equal(f.pending(), false);
});

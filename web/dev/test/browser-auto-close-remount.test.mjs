import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/browser-model.js';
import { removeEven } from '../../js/split-model.js';
import { sameLogicalFocusTarget } from '../../js/focus.js';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const section = (source, start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, start);
  return source.slice(a, b);
};
const fixtureSource = fs.readFileSync(new URL('./browser-auto-container.test.mjs', import.meta.url), 'utf8');
const outer = vm.createContext({ assert, vm, M, removeEven, console, read });
vm.runInContext(section(fixtureSource, 'const section =', "\ntest('"), outer);
const terminals = read('terminals.js');
const focusSource = section(terminals, 'let pendingFocusFrames =', '// Focus a terminal anywhere').replaceAll('export ', '');
const renderSource = section(terminals, 'function renderTab(ctx,', '// 「3 分钟前」')
  + section(terminals, 'function buildNode(tab,', 'function splitDivider(')
  + section(terminals, 'function renderContext(ctx,', '\nfunction activate(');
const noop = () => {};

// Offline DOM semantics: removing a focused descendant blurs it to body;
// reattaching that same node does not restore focus. Layout and close decisions
// execute production code, including renderContext/renderTab/buildNode.
function dom(document) {
  class Element {
    constructor(name, pane) {
      this.name = name; this.parentNode = null; this.children = []; this.hidden = false;
      this.dataset = pane ? { pane } : {}; this.style = {};
      this.classList = { toggle: noop, add: noop, remove: noop, contains: () => false };
    }
    get isConnected() {
      for (let n = this; n; n = n.parentNode) if (n === document.body) return true;
      return false;
    }
    getClientRects() {
      if (!this.isConnected) return [];
      for (let n = this; n; n = n.parentNode) if (n.hidden) return [];
      return [{}];
    }
    contains(target) {
      for (let n = target; n; n = n.parentNode) if (n === this) return true;
      return false;
    }
    closest(selector) {
      assert.equal(selector, '[data-pane]');
      for (let n = this; n; n = n.parentNode) if (n.dataset.pane) return n;
      return null;
    }
    remove() {
      if (this.contains(document.activeElement)) document.activeElement = document.body;
      if (this.parentNode) this.parentNode.children = this.parentNode.children.filter(n => n !== this);
      this.parentNode = null;
    }
    append(...nodes) {
      for (const n of nodes) { if (n.parentNode) n.remove(); n.parentNode = this; this.children.push(n); }
    }
    set textContent(value) { assert.equal(value, ''); for (const n of [...this.children]) n.remove(); }
    focus(options) { assert.ok(this.isConnected, this.name); this.focusOptions = options; document.activeElement = this; }
    addEventListener() {}
    querySelector() { return null; }
  }
  document.body = new Element('body'); document.documentElement = new Element('html');
  return (name, parent, pane) => { const e = new Element(name, pane); parent?.append(e); return e; };
}

function fixture({ split = true } = {}) {
  const f = outer.fixture({ split }), pane = f.open(), document = f.env.document, element = dom(document);
  f.terminal.el = element('terminal-pane', document.body, f.terminal.key);
  const input = element('chat-composer', f.terminal.el);
  f.terminal.focus = () => input.focus();
  f.terminal.ensureOpen = noop; f.terminal.refit = noop;
  pane.el = element('browser-pane', document.body, pane.key);
  const remove = pane.el.remove.bind(pane.el);
  pane.el.remove = () => { pane.elementRemoved = true; remove(); };
  pane.ensureOpen = noop; pane.refit = noop;
  const view = element('browser-view', pane.el);
  const callbacks = new Map(), cancelled = [];
  let nextFrame = 0;
  const space = { order: [...f.panes.keys()], el: element('context', document.body), tabEls: new Map() };
  f.env.spaces.set('ctx', space);
  Object.assign(f.env, {
    T: () => f.layout, sameLogicalFocusTarget,
    requestAnimationFrame: callback => { callbacks.set(++nextFrame, callback); return nextFrame; },
    cancelAnimationFrame: id => { cancelled.push(id); callbacks.delete(id); },
    space: () => space, paneKey: n => `${n.k}:${n.id}`, isFloating: () => false,
    pendingSplits: new Map(), pendingNewTabs: new Map(), pendingNewTab: null,
    applyZoom: noop, renderTabHeaders: noop, dedupeHeads: noop, applyBroadcast: noop,
    syncPaneCloseButtons: noop, renderEmpty: noop, renderTabs: noop, bgPump: noop, noteTabSwitch: noop,
    splitDivider: () => element('divider'), bindSplitDivider: noop,
    h(name, ...args) {
      const el = element(name);
      for (const arg of args) if (arg?.children) el.append(arg);
      return el;
    },
  });
  vm.runInContext(focusSource + renderSource, f.env);
  const flush = () => {
    for (let step = 0; callbacks.size && step < 8; step++) {
      for (const [id, callback] of [...callbacks]) if (callbacks.delete(id)) callback();
    }
    assert.equal(callbacks.size, 0, 'all RAF callbacks drained');
  };
  f.env.renderContext('ctx'); flush();
  return Object.assign(f, {
    pane, document, element, input, view, space, callbacks, cancelled, flush,
    retire() {
      assert.equal(f.directory([], [f.group]), true);
      assert.equal(pane.disposed, true); assert.equal(pane.observerDisconnected, true);
      assert.equal(pane.elementRemoved, true); assert.equal(pane.el.isConnected, false);
      assert.equal(f.panes.has(pane.key), false); assert.equal(f.bpanes.has(pane.id), false);
      assert.equal(f.env.app.ui.browser[pane.id], undefined);
      assert.equal(f.frames.length, 1); assert.equal(f.frames[0].visible, false);
      assert.equal(f.requests.length, 0); assert.equal(f.dismissals.length, 0);
    },
    selectBrowser() { f.layout.tabs[0].focus = pane.key; view.focus(); },
  });
}

for (const name of ['chat-composer', 'terminal-search-input']) {
  test(`real render split retirement restores the same surviving ${name}`, () => {
    const f = fixture(), owner = name === 'chat-composer' ? f.input : f.element(name, f.terminal.el);
    owner.focus();
    assert.notEqual(f.terminal.el.parentNode, f.space.tabEls.get('user-tab'));
    f.retire(); f.flush();
    assert.equal(owner.isConnected, true);
    assert.equal(f.terminal.el.parentNode, f.space.tabEls.get('user-tab'));
    console.log(`REMOUNT_OWNER before=${name} after=${f.document.activeElement.name} connected=${owner.isConnected}`);
    assert.ok(f.document.activeElement === owner, 'the exact surviving input must retain the keyboard after remount');
  });
}

test('real render top-level retirement preserves the mounted composer without refocusing it', () => {
  const f = fixture({ split: false });
  f.input.focus(); f.retire(); f.flush();
  assert.equal(f.document.activeElement, f.input);
  assert.equal(f.input.focusOptions, undefined);
});

test('real render split retirement preserves an external modal without refocusing it', () => {
  const f = fixture(), owner = f.element('modal-input', f.document.body);
  owner.focus(); f.retire(); f.flush();
  assert.equal(f.document.activeElement, owner);
  assert.equal(owner.focusOptions, undefined);
});

for (const phase of ['dispose', 'render', 'RAF']) {
  test(`real render retirement preserves a new owner during ${phase}`, () => {
    const f = fixture(), owner = f.element('new-owner', phase === 'dispose' ? f.terminal.el : f.document.body);
    f.input.focus();
    if (phase === 'dispose') f.pane.findUI.close = restore => { assert.equal(restore, false); owner.focus(); };
    if (phase === 'render') f.env.renderTabHeaders = () => owner.focus();
    f.retire();
    if (phase === 'RAF') f.env.requestAnimationFrame(() => owner.focus());
    f.flush();
    assert.equal(f.document.activeElement, owner);
  });
}

test('real render remount preserves the original deferred request and lets its target win', () => {
  const f = fixture(), target = f.element('deferred-target', f.document.body);
  f.input.focus();
  f.env.deferredTarget = target;
  vm.runInContext('focusNextFrame(() => deferredTarget.focus())', f.env);
  const ids = [...f.callbacks.keys()];
  f.retire();
  assert.ok(ids.every(id => f.callbacks.has(id)), 'the original request remains scheduled');
  assert.equal(f.cancelled.length, 0);
  assert.equal(f.document.activeElement, f.input);
  assert.equal(f.input.focusOptions.preventScroll, true);
  f.flush();
  assert.equal(f.document.activeElement, target);
});

test('real render retirement preserves a deferred request whose disposed target must not run', () => {
  const f = fixture(), owner = f.element('modal-input', f.document.body);
  f.selectBrowser(); owner.focus();
  f.pane.focus = () => assert.fail('disposed pane must not receive focus');
  vm.runInContext('focusCurrent()', f.env);
  const ids = [...f.callbacks.keys()];
  f.retire();
  assert.ok(ids.every(id => f.callbacks.has(id)));
  assert.equal(f.cancelled.length, 0);
  f.flush();
  assert.equal(f.document.activeElement, owner);
  assert.equal(vm.runInContext('terminalFocusPending()', f.env), false);
});

for (const unavailable of ['disconnected', 'hidden']) {
  test(`real render retirement does not restore the ${unavailable} original owner`, () => {
    const f = fixture();
    f.input.focus();
    f.env.renderTabHeaders = () => {
      if (unavailable === 'disconnected') f.input.remove();
      else f.input.hidden = true;
    };
    f.input.focus = () => assert.fail('unavailable owner must not be restored');
    f.retire(); f.flush();
    assert.equal(f.document.activeElement, f.document.body);
  });
}

test('real render retirement still hands off the removed browser owner to the surviving pane', () => {
  const f = fixture();
  f.selectBrowser(); f.retire(); f.flush();
  assert.equal(f.document.activeElement, f.input);
});

for (const late of [false, true]) {
  test(`real render explicit close retains its normal handoff with late owner=${late}`, async () => {
    const f = fixture(), search = f.element('terminal-search-input', f.terminal.el), owner = f.element('late-modal', f.document.body);
    search.focus(); f.pane.beforeClose = async () => true;
    await f.env.closePane(f.pane.key, { ask: false });
    if (late) owner.focus();
    f.flush();
    assert.equal(f.document.activeElement, late ? owner : f.input);
    assert.equal(f.dismissals.length, 1);
  });
}

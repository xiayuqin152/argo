import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/browser-model.js';
import { removeEven } from '../../js/split-model.js';
import { sameLogicalFocusTarget } from '../../js/focus.js';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const source = fs.readFileSync(new URL('./browser-auto-container.test.mjs', import.meta.url), 'utf8');
const outer = vm.createContext({ assert, vm, M, removeEven, console, read });
// Reuse its production onTabs/autoOpen/closePane/dropClosedPane/dispose wiring
// without running the unchanged container/connection test matrix.
vm.runInContext(source.slice(source.indexOf('const section ='), source.indexOf("\ntest('")), outer);
const terminals = read('terminals.js');
const focusSource = terminals.slice(terminals.indexOf('let pendingFocusFrames ='), terminals.indexOf('// Focus a terminal anywhere')).replaceAll('export ', '');

function element(name, parent = null, pane = null) {
  return {
    name, parent, isConnected: true, dataset: pane ? { pane } : {},
    contains(target) {
      for (let node = target; node; node = node.parent) if (node === this) return true;
      return false;
    },
    closest(selector) {
      assert.equal(selector, '[data-pane]');
      for (let node = this; node; node = node.parent) if (node.dataset.pane) return node;
      return null;
    },
  };
}

function fixture({ split = false } = {}) {
  const f = outer.fixture({ split }), pane = f.open(), document = f.env.document;
  document.body = element('body'); document.documentElement = element('html');
  f.terminal.el = element('terminal-pane', document.body, f.terminal.key);
  const input = element('terminal-input', f.terminal.el);
  f.terminal.focus = () => { document.activeElement = input; };
  const oldRemove = pane.el.remove;
  pane.el = element('browser-pane', document.body, pane.key);
  pane.el.remove = () => {
    if (pane.el.contains(document.activeElement)) {
      document.activeElement.isConnected = false;
      document.activeElement = document.body;
    }
    pane.el.isConnected = false;
    oldRemove();
  };
  const view = element('browser-view', pane.el), empty = element('new-terminal-button', document.body);
  empty.focus = () => { document.activeElement = empty; };
  f.env.spaces.set('ctx', { order: [...f.panes.keys()], el: { querySelector: () => empty } });
  const callbacks = new Map();
  let nextFrame = 0;
  Object.assign(f.env, {
    pendingNewTab: null,
    T: () => f.layout, sameLogicalFocusTarget,
    requestAnimationFrame: callback => { callbacks.set(++nextFrame, callback); return nextFrame; },
    cancelAnimationFrame: id => callbacks.delete(id),
  });
  vm.runInContext(focusSource, f.env);
  return Object.assign(f, {
    pane, document, input, view, empty, callbacks,
    selectBrowser() {
      const tab = f.layout.tabs.find(tab => tab.focus === pane.key) || f.layout.tabs[0];
      f.layout.active = tab.id; tab.focus = pane.key;
      document.activeElement = view;
    },
    retire() { f.directory([], [f.group]); assert.equal(pane.disposed, true); },
    flush() {
      for (const [id, callback] of [...callbacks]) { callbacks.delete(id); callback(); }
    },
  });
}

for (const split of [false, true]) {
  for (const name of ['chat-model-dialog-input', 'terminal-search-input', 'chat-composer']) {
    test(`automatic ${split ? 'split' : 'top-level'} retirement preserves ${name}`, () => {
      const f = fixture({ split }), owner = element(name, name === 'chat-composer' ? f.terminal.el : f.document.body);
      f.document.activeElement = owner;
      f.retire(); f.flush();
      assert.equal(f.document.activeElement, owner);
      assert.equal(f.layout.active, 'user-tab');
      assert.equal(f.layout.tabs[0].focus, f.terminal.key);
      assert.equal(f.callbacks.size, 0);
      assert.deepEqual([...f.requests], []);
    });
  }

  test(`automatic ${split ? 'split' : 'top-level'} retirement restores the removed pane's focus`, () => {
    const f = fixture({ split });
    f.selectBrowser(); f.retire();
    assert.equal(f.callbacks.size, 1);
    f.flush();
    assert.equal(f.document.activeElement, f.input);
    assert.equal(f.layout.tabs[0].focus, f.terminal.key);
  });

  test(`explicit ${split ? 'split' : 'top-level'} close retains normal focus restoration`, async () => {
    const f = fixture({ split });
    f.document.activeElement = element('close-action', f.document.body);
    // The remote close acknowledgement is outside this keyboard-only slice.
    f.pane.beforeClose = async () => true;
    await f.env.closePane(f.pane.key, { ask: false });
    assert.equal(f.pane.disposed, true);
    assert.equal(f.callbacks.size, 1);
    f.flush();
    assert.equal(f.document.activeElement, f.input);
    assert.equal(f.dismissals.length, 1, 'explicit close still records user dismissal');
  });
}

for (const loose of ['null', 'body', 'documentElement']) {
  test(`automatic retirement restores unclaimed ${loose} focus`, () => {
    const f = fixture();
    f.document.activeElement = loose === 'null' ? null : f.document[loose];
    f.retire(); f.flush();
    assert.equal(f.document.activeElement, f.input);
  });
}

for (const last of [false, true]) {
  test(`automatic ${last ? 'last-pane' : 'surviving-pane'} retirement respects a new owner before RAF`, () => {
    const f = fixture();
    if (last) { f.layout.tabs.shift(); f.panes.delete(f.terminal.key); }
    f.selectBrowser(); f.retire();
    assert.equal(f.callbacks.size, 1);
    const owner = element('new-composer-owner', f.terminal.el);
    f.document.activeElement = owner;
    f.flush();
    assert.equal(f.document.activeElement, owner);
  });
}

test('automatic last-pane retirement restores the empty-state button', () => {
  const f = fixture();
  f.layout.tabs.shift(); f.panes.delete(f.terminal.key);
  f.selectBrowser(); f.retire(); f.flush();
  assert.equal(f.layout.tabs.length, 0);
  assert.equal(f.document.activeElement, f.empty);
});

test('an owner established synchronously during rendering survives automatic retirement', () => {
  const f = fixture(), owner = element('rendered-modal-input', f.document.body);
  f.selectBrowser();
  f.env.renderContext = () => { f.document.activeElement = owner; };
  f.retire();
  assert.equal(f.callbacks.size, 0);
  f.flush();
  assert.equal(f.document.activeElement, owner);
});

test('automatic background retirement preserves an existing deferred focus request', () => {
  const f = fixture(), owner = element('composer', f.terminal.el);
  f.document.activeElement = owner;
  vm.runInContext('focusCurrent()', f.env);
  const request = [...f.callbacks.keys()];
  f.retire();
  assert.deepEqual([...f.callbacks.keys()], request);
  f.flush();
  assert.equal(f.document.activeElement, f.input);
});

test('explicit close also preserves an owner that arrives before RAF', async () => {
  const f = fixture();
  f.selectBrowser(); f.pane.beforeClose = async () => true;
  await f.env.closePane(f.pane.key, { ask: false });
  const owner = element('new-search-input', f.document.body);
  f.document.activeElement = owner;
  f.flush();
  assert.equal(f.document.activeElement, owner);
});

test('an existing foreground owner keeps its own deferred restoration after a layout rerender', () => {
  const f = fixture(), owner = element('modal-input', f.document.body), replacement = element('rebuilt-modal-input', f.document.body);
  f.document.activeElement = owner;
  f.env.renderContext = () => {
    owner.isConnected = false;
    f.document.activeElement = f.document.body;
    f.env.requestAnimationFrame(() => { f.document.activeElement = replacement; });
  };
  f.retire();
  assert.equal(f.callbacks.size, 1, 'only the foreground renderer should schedule focus');
  f.flush();
  assert.equal(f.document.activeElement, replacement);
});

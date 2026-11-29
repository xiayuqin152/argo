// Real settings-search + shortcut conflict lifecycle, without a browser.
import test from 'node:test';
import assert from 'node:assert/strict';
import { register as registerLoader } from 'node:module';
import { createDOM } from './support/overlay-dom.mjs';
import { createSettingsSearch } from '../../js/settings-search.js';

function installSearchDOM(dom) {
  const { Node, document } = dom;
  Object.defineProperties(Node.prototype, {
    parentElement: { get() { return this.parentNode?.nodeType === 1 ? this.parentNode : null; } },
    firstElementChild: { get() { return this.children[0] || null; } },
    data: {
      get() { return this.nodeType === 3 ? this._text : undefined; },
      set(value) { if (this.nodeType === 3) this._text = String(value); },
    },
  });
  Node.prototype.replaceWith = function (...items) {
    const parent = this.parentNode;
    if (!parent) return;
    const at = parent.childNodes.indexOf(this), nodes = [];
    for (let item of items) {
      if (!(item instanceof Node)) item = document.createTextNode(String(item));
      if (item.nodeType === 11) {
        nodes.push(...item.childNodes);
        item.childNodes = [];
      } else nodes.push(item);
    }
    parent.childNodes.splice(at, 1, ...nodes);
    this.parentNode = null;
    for (const node of nodes) { node.parentNode?.removeChild?.(node); node.parentNode = parent; }
  };
  Node.prototype.normalize = function () {
    for (const child of this.childNodes) child.normalize?.();
    for (let i = 0; i + 1 < this.childNodes.length;) {
      const a = this.childNodes[i], b = this.childNodes[i + 1];
      if (a.nodeType !== 3 || b.nodeType !== 3) { i++; continue; }
      a._text += b._text;
      this.childNodes.splice(i + 1, 1);
      b.parentNode = null;
    }
  };
  Node.prototype.getClientRects = function () {
    if (!this.isConnected) return [];
    for (let p = this; p?.nodeType === 1; p = p.parentNode) {
      if (p.hidden || p.style.display === 'none' || p.classList.contains('set-miss') || p.classList.contains('set-nohit')) return [];
    }
    return [{}];
  };
}

test('设置搜索隐藏冲突行或面板后释放 Escape', async (t) => {
  registerLoader(new URL('./support/shortcut-capture-loader.mjs', import.meta.url));
  const dom = createDOM();
  installSearchDOM(dom);
  const { document, window } = dom;
  const observers = new Set();
  globalThis.document = document;
  globalThis.window = window;
  globalThis.MutationObserver = class {
    constructor(callback) { this.callback = callback; }
    observe(target, options) { this.target = target; this.options = options; observers.add(this); }
    disconnect() { observers.delete(this); }
    takeRecords() { return []; }
  };
  const flatten = items => items.flat(Infinity).filter(x => x !== null && x !== undefined && x !== false);
  const h = (selector, attrs, ...kids) => {
    if (!attrs || typeof attrs !== 'object' || attrs.nodeType || Array.isArray(attrs)) { kids.unshift(attrs); attrs = {}; }
    const [tag, ...classes] = selector.split('.');
    const node = document.createElement(tag);
    node.className = classes.join(' ');
    for (const [key, value] of Object.entries(attrs || {})) {
      if (key === 'dataset') Object.assign(node.dataset, value);
      else if (key.startsWith('on') && typeof value === 'function') node[key] = value;
      else if (key === 'hidden' || key === 'disabled') node[key] = value;
      else node.setAttribute(key, value);
    }
    node.append(...flatten(kids));
    return node;
  };
  const busListeners = new Map();
  const bus = {
    on(type, fn) { const list = busListeners.get(type) || []; list.push(fn); busListeners.set(type, list); },
    emit(type, ...args) { for (const fn of [...(busListeners.get(type) || [])]) fn(...args); },
  };
  const fixture = { h, bus, app: { settings: {} }, categories: [], toasts: [], saveSettings() {} };
  globalThis.__shortcutCaptureFixture = fixture;
  t.after(() => {
    bus.emit('settings-visibility', false);
    delete globalThis.__shortcutCaptureFixture;
    delete globalThis.document;
    delete globalThis.window;
    delete globalThis.MutationObserver;
  });

  const commands = await import('../../js/commands.js');
  await import('../../js/custom-shortcuts.js');
  commands.register('search-alpha', { title: 'Alpha', key: 'Mod+Shift+B', run() {} });
  commands.register('search-beta', { title: 'Beta', key: 'Mod+Shift+P', run() {} });
  commands.installKeys();
  const content = h('div.settings-content', {}), box = h('div.settings-panel', {}), tab = h('button.settings-tab', {}), status = h('div', {});
  document.body.append(content, tab, status);
  content.append(box);
  fixture.categories.find(category => category.id === 'shortcuts').render(box);
  const search = createSettingsSearch({ content, cats: () => [{ id: 'shortcuts', label: '键盘快捷键', box, tab }], show() {}, active: () => 'shortcuts' }, status);
  const row = id => box.querySelector(`[data-cmd-row="${id}"]`);
  const button = (root, text) => [...root.querySelectorAll('button')].find(node => node.textContent === text);
  const press = (code, mods = {}) => dom.dispatch(window, 'keydown', {
    key: code === 'Escape' ? 'Escape' : code.replace(/^Key/, ''), code,
    metaKey: false, ctrlKey: false, altKey: false, shiftKey: false, repeat: false, ...mods,
  });
  const openConflict = () => {
    button(row('search-alpha'), '改键').onclick({ currentTarget: button(row('search-alpha'), '改键') });
    press('KeyP', { metaKey: true, shiftKey: true });
    dom.dispatch(window, 'keyup', { key: 'P', code: 'KeyP' });
    const pop = row('search-alpha').querySelector('.sc-conflict-pop');
    assert.ok(pop, '真实冲突确认弹层已打开');
    return pop;
  };
  const deliverAttributeMutations = () => {
    for (const observer of [...observers]) if (observer.options?.attributes) observer.callback([], observer);
  };

  for (const [query, hidden] of [['Beta', 'set-miss'], ['没有这样的设置', 'set-nohit']]) {
    await t.test(`${query}: ${hidden}`, () => {
      search.set('');
      const pop = openConflict();
      search.set(query);
      assert.equal(pop.isConnected, true, 'CSS 隐藏不会移除弹层');
      if (hidden === 'set-miss') assert.ok(row('search-alpha').classList.contains('set-miss'));
      else assert.ok(content.classList.contains('set-nohit'));
      deliverAttributeMutations();
      const escape = press('Escape');
      assert.equal(escape.defaultPrevented, false, '隐藏弹层不能吞掉搜索框的第一次 Escape');
      assert.equal(escape.stopped, false, 'Escape 可以继续交给搜索框');
      assert.equal(pop.isConnected, false, '隐藏时同步退役弹层');
    });
  }
});

// Settings pages: every category renders visible text without the literal
// "null"/"undefined" that Element.append turns a conditional child into.
// OR-022 was exactly that: box.append(..., error ? node : null).
//
// The page modules expect a browser, so this file installs a tiny fake DOM
// (the same approach as cmdblocks.test.mjs) and resolves the absolute
// /vendor/xterm imports through support/vendor-stub-loader.mjs.
import test from 'node:test';
import assert from 'node:assert/strict';
import { register } from 'node:module';

register(new URL('./support/vendor-stub-loader.mjs', import.meta.url));

class Text {
  constructor(text) { this.nodeType = 3; this.textContent = String(text); }
  contains(node) { return node === this; }
  get nodeValue() { return this.textContent; }
  set nodeValue(value) { this.textContent = String(value); }
}
// Deliver child-list mutations at a microtask checkpoint, as the browser does.
// The capture lifecycle tests remove real nodes from this fixture tree.
const mutationObservers = new Set();
function changedChildren(target) {
  for (const observer of mutationObservers) {
    let within = observer.target === target;
    if (observer.options.subtree) {
      for (let parent = target.parentNode; parent && !within; parent = parent.parentNode) within = parent === observer.target;
      if (observer.target === globalThis.document) within = target.isConnected;
    }
    if (!within) continue;
    observer.records.push({ type: 'childList', target });
    if (observer.pending) continue;
    observer.pending = true;
    queueMicrotask(() => {
      observer.pending = false;
      const records = observer.takeRecords();
      if (records.length) observer.callback(records, observer);
    });
  }
}
class El {
  constructor(tag = 'div') { this.nodeType = 1; this.tagName = String(tag).toUpperCase(); this.childNodes = []; this.dataset = {}; this.style = {}; this.attrs = {}; this.listeners = {}; }
  _nodes(kids) {
    return [...kids].map((k) => {
      if (k !== null && k !== undefined && k.nodeType) return k;
      // Element.append() stringifies null/undefined instead of dropping them.
      return new Text(String(k));
    });
  }
  append(...kids) { for (const k of this._nodes(kids)) this.appendChild(k); }
  prepend(...kids) { for (const k of this._nodes(kids).reverse()) this.insertBefore(k, this.firstChild); }
  replaceChildren(...kids) { for (const k of [...this.childNodes]) this.removeChild(k); this.append(...kids); }
  appendChild(k) { return this.insertBefore(k, null); }
  insertBefore(k, before) {
    k.parentNode?.removeChild(k);
    k.parentNode = this;
    const i = before ? this.childNodes.indexOf(before) : this.childNodes.length;
    this.childNodes.splice(i, 0, k);
    changedChildren(this);
    return k;
  }
  removeChild(k) { this.childNodes = this.childNodes.filter((x) => x !== k); k.parentNode = null; changedChildren(this); return k; }
  remove() { this.parentNode?.removeChild(this); }
  get parentElement() { return this.parentNode?.nodeType === 1 ? this.parentNode : null; }
  get isConnected() { return this === document.body || this === document.head || !!this.parentElement?.isConnected; }
  get firstChild() { return this.childNodes[0] || null; }
  get lastChild() { return this.childNodes[this.childNodes.length - 1] || null; }
  get children() { return this.childNodes.filter((n) => n.nodeType === 1); }
  get textContent() { return this.childNodes.map((n) => n.textContent).join(''); }
  set textContent(v) { this.replaceChildren(...(v === '' || v === null || v === undefined ? [] : [new Text(v)])); }
  get innerText() { return this.textContent; }
  get innerHTML() { return this._html || ''; }
  set innerHTML(v) { this._html = String(v); }
  get className() { return this._className || ''; }
  set className(v) { this._className = String(v); }
  get classList() {
    const self = this;
    return {
      add(...cs) { self._className = [...new Set((self._className ? self._className.split(/\s+/) : []).concat(cs))].join(' '); },
      remove(...cs) { self._className = (self._className || '').split(/\s+/).filter((c) => c && !cs.includes(c)).join(' '); },
      toggle(c, on) { const has = self.classList.contains(c); const want = on === undefined ? !has : !!on; if (want && !has) self.classList.add(c); if (!want && has) self.classList.remove(c); },
      contains(c) { return (self._className || '').split(/\s+/).includes(c); },
    };
  }
  setAttribute(k, v) { this.attrs[k] = String(v); if (k === 'class') this.className = String(v); }
  getAttribute(k) { return this.attrs[k] ?? null; }
  removeAttribute(k) { delete this.attrs[k]; }
  hasAttribute(k) { return Object.prototype.hasOwnProperty.call(this.attrs, k); }
  get attributes() { return Object.entries(this.attrs).map(([name, value]) => ({ name, localName: name, value, namespaceURI: null })); }
  getAttributeNS(_ns, name) { return this.getAttribute(name); }
  hasAttributeNS(_ns, name) { return this.hasAttribute(name); }
  setAttributeNS(_ns, name, value) { this.setAttribute(name, value); }
  removeAttributeNS(_ns, name) { this.removeAttribute(name); }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  removeEventListener(type, fn) { this.listeners[type] = (this.listeners[type] || []).filter((x) => x !== fn); }
  dispatchEvent(event) { event.currentTarget = this; for (const fn of [...(this.listeners[event.type] || [])]) fn(event); return !event.defaultPrevented; }
  focus() { globalThis.document.activeElement = this; }
  blur() {}
  click() { this.dispatchEvent({ type: 'click', target: this }); }
  scrollIntoView() {}
  setSelectionRange() {}
  getBoundingClientRect() { return { x: 0, y: 0, left: 0, top: 0, width: 0, height: 0 }; }
  querySelector() { return null; }
  querySelectorAll() { return []; }
  closest() { return null; }
  contains(n) { return this === n || this.childNodes.some((c) => c.nodeType === 1 && c.contains(n)); }
  matches() { return false; }
}

const fakeDoc = {
  createElement: (t) => new El(t),
  createElementNS: (_ns, t) => new El(t),
  createTextNode: (t) => new Text(t),
  createDocumentFragment: () => new El('#fragment'),
  querySelector: () => null,
  querySelectorAll: () => [],
  getElementById: () => null,
  addEventListener() {},
  removeEventListener() {},
  hidden: false,
  visibilityState: 'visible',
  activeElement: null,
  title: '',
};
fakeDoc.head = new El('head');
fakeDoc.body = new El('body');
fakeDoc.documentElement = new El('html');

globalThis.Node = El;
globalThis.HTMLElement = El;
globalThis.document = fakeDoc;
globalThis.window = globalThis;
globalThis.addEventListener = () => {};
globalThis.removeEventListener = () => {};
try {
  Object.defineProperty(globalThis, 'navigator', { value: { platform: 'MacIntel', userAgent: 'node', language: 'zh-CN' }, configurable: true });
} catch { /* Node already defines navigator; it is only read. */ }
globalThis.location = { search: '', origin: 'http://localhost', href: 'http://localhost/', protocol: 'http:' };
globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.sessionStorage = { getItem: () => null, setItem() {}, removeItem() {} };
globalThis.matchMedia = () => ({ matches: false, addEventListener() {}, removeEventListener() {} });
globalThis.requestAnimationFrame = (f) => setTimeout(f, 0);
globalThis.cancelAnimationFrame = (id) => clearTimeout(id);
globalThis.CSS = { escape: (s) => String(s) };
globalThis.fetch = async () => ({ ok: true, status: 200, headers: new Map(), json: async () => ({}), text: async () => '{}' });
globalThis.Notification = class { static permission = 'default'; static requestPermission = async () => 'default'; };
globalThis.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
globalThis.IntersectionObserver = class { observe() {} unobserve() {} disconnect() {} };
globalThis.MutationObserver = class {
  constructor(callback) { this.callback = callback; this.records = []; }
  observe(target, options) { this.target = target; this.options = options; mutationObservers.add(this); }
  disconnect() { this.target = null; this.records = []; mutationObservers.delete(this); }
  takeRecords() { const records = this.records; this.records = []; return records; }
};
globalThis.getComputedStyle = () => ({ getPropertyValue: () => '' });
globalThis.Event = class { constructor(type, init = {}) { this.type = type; Object.assign(this, init); } };
globalThis.CustomEvent = globalThis.Event;
// Feature modules open their notice sockets on import: they open at once
// and never send, so no reconnect timer keeps the run alive.
globalThis.WebSocket = class { static OPEN = 1; constructor() { this.readyState = 1; setTimeout(() => this.onopen?.(), 0); } close() {} send() {} };

const settings = await import('../../js/settings.js');

function panels(host) {
  const out = [];
  const walk = (n) => {
    if (!n || n.nodeType !== 1) return;
    if (n.classList?.contains('settings-panel')) out.push(n);
    for (const c of n.children) walk(c);
  };
  walk(host);
  return out;
}

test('a late host settings response preserves an open feature form and its draft', async () => {
  // Finish reads from the preceding open before starting this controlled one.
  await new Promise((resolve) => setImmediate(resolve));
  const { apiFor } = await import('../../js/api.js');
  const api = apiFor('self');
  const previous = api.gitSettings;
  let release;
  api.gitSettings = () => new Promise((resolve) => { release = resolve; });
  const category = { id: 'draft-fixture', label: 'Draft', render: (box) => box.append(new El('input')) };
  settings.settingsCategories.push(category);
  const host = new El('section');
  settings.initSettings(host);
  settings.openSettings(category.id);
  try {
    const panel = panels(host).find((p) => p.getAttribute('id') === 'settings-panel-' + category.id);
    let input;
    walkAll(panel, (node) => { if (node.tagName === 'INPUT') input = node; });
    assert.ok(input && release, 'feature form and pending host read are present');
    input.value = 'unsaved scheduled task';
    release({ fastForwardLocalMain: true });
    await new Promise((resolve) => setImmediate(resolve));
    assert.ok(panel.contains(input), 'the form survives the host sync');
    assert.equal(input.value, 'unsaved scheduled task');
  } finally {
    release?.({ fastForwardLocalMain: true });
    settings.closeSettings({ focus: false });
    settings.settingsCategories.splice(settings.settingsCategories.indexOf(category), 1);
    api.gitSettings = previous;
  }
});

test('every settings category renders text without a literal null or undefined', () => {
  const host = new El('section');
  assert.equal(settings.initSettings(host), true);
  assert.equal(settings.openSettings(), true);
  try {
    const list = panels(host);
    assert.ok(list.length >= 7, `expected the built-in categories, got ${list.length}`);
    for (const panel of list) {
      const text = panel.textContent;
      assert.doesNotMatch(text, /\bnull\b/, `settings panel ${panel.getAttribute('id') || ''} shows literal null: ${text.slice(0, 200)}`);
      assert.doesNotMatch(text, /\bundefined\b/, `settings panel ${panel.getAttribute('id') || ''} shows literal undefined: ${text.slice(0, 200)}`);
    }
    // The conditional checkpoint-error row is still rendered when present.
    const agent = list.find((p) => (p.getAttribute('id') || '').includes('settings-panel-agent'));
    assert.ok(agent, 'agent settings panel exists');
    assert.match(agent.textContent, /Agent 改文件的确认由 Claude 自己的权限模式决定/);
    // The TPS gateway row sits with the status-bar Token switch (IA-03).
    const terminal = list.find((p) => (p.getAttribute('id') || '').includes('settings-panel-terminal'));
    assert.match(terminal.textContent, /Token 速度：网关校准/);
  } finally {
    settings.closeSettings({ focus: false });
  }
});

// IA-01/IA-03: the categories in user order, and every setting the command
// palette offers is really in the category it jumps to.
function walkAll(n, fn) {
  if (!n || n.nodeType !== 1) return;
  fn(n);
  for (const c of n.children) walkAll(c, fn);
}
test('settings categories follow the user-facing order', () => {
  const host = new El('section');
  settings.initSettings(host);
  settings.openSettings();
  try {
    const ids = panels(host).map((p) => p.getAttribute('id').replace('settings-panel-', ''));
    // schedule needs its capability; the integrations tab is always built and
    // hidden while it is empty.
    assert.deepEqual(ids, ['appearance', 'terminal', 'quick', 'agent', 'workspace', 'resume', 'automation', 'notify', 'browser', 'network', 'integrations', 'privacy', 'about']);
  } finally {
    settings.closeSettings({ focus: false });
  }
});

test('a failed about component read can be retried in place', async () => {
  // The category survives tab switches; its own error view must offer recovery.
  await new Promise((resolve) => setImmediate(resolve));
  const { apiFor } = await import('../../js/api.js');
  const api = apiFor('self');
  const previous = api.components;
  let calls = 0;
  api.components = async () => {
    calls += 1;
    if (calls === 1) throw new Error('temporary offline');
    return { components: [{ name: 'serve', label: 'Argo 服务', pids: [1], build: '1.0.0', current: true }] };
  };
  const host = new El('section');
  settings.initSettings(host);
  settings.openSettings('about');
  try {
    await new Promise((resolve) => setImmediate(resolve));
    const panel = panels(host).find((p) => p.getAttribute('id') === 'settings-panel-about');
    assert.ok(panel, 'about panel exists');
    assert.match(panel.textContent, /读取组件版本失败：temporary offline/);
    let retry;
    walkAll(panel, (node) => { if (node.tagName === 'BUTTON' && node.textContent === '重试') retry = node; });
    assert.ok(retry, 'failed component read exposes a native retry button');
    retry.focus();
    retry.click();
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(calls, 2, 'retry reads the components again');
    assert.match(panel.textContent, /所有组件都在运行当前版本/);
    assert.doesNotMatch(panel.textContent, /temporary offline/);
  } finally {
    settings.closeSettings({ focus: false });
    api.components = previous;
  }
});

test('every palette setting points at a control in its own category', async () => {
  const fs = await import('node:fs');
  const path = await import('node:path');
  const web = path.resolve(path.dirname(new URL(import.meta.url).pathname), '../../js');
  const sources = [];
  const walkDir = (d) => { for (const e of fs.readdirSync(d, { withFileTypes: true })) { const p = path.join(d, e.name); if (e.isDirectory()) walkDir(p); else if (p.endsWith('.js')) sources.push(fs.readFileSync(p, 'utf8')); } };
  walkDir(web);
  const all = sources.join('\n');
  const host = new El('section');
  settings.initSettings(host);
  settings.openSettings();
  try {
    const byCat = new Map(panels(host).map((p) => [p.getAttribute('id').replace('settings-panel-', ''), p]));
    const cats = new Set([...byCat.keys(), 'schedule']);
    assert.ok(settings.SETTINGS_INDEX.length >= 25, 'palette settings index is filled');
    const labels = new Set();
    for (const e of settings.SETTINGS_INDEX) {
      assert.ok(cats.has(e.cat), `${e.label}: unknown category ${e.cat}`);
      assert.ok(!labels.has(e.label), `duplicate palette setting ${e.label}`);
      labels.add(e.label);
      assert.ok(typeof e.k === 'string' && e.k.length, `${e.label}: keywords`);
      const key = e.sel.match(/^\[data-key="([\w-]+)"\]$/)?.[1];
      if (key && byCat.has(e.cat) && !['browserHistory', 'browserCookies', 'browserLockAccess', 'keepAwake', 'crossReview', 'failureFeedback', 'notifyNeedsYou', 'notifyDone'].includes(key)) {
        // Rendered synchronously: the control must be in this very panel.
        let found = false;
        walkAll(byCat.get(e.cat), (n) => { if (n.dataset?.key === key) found = true; });
        assert.ok(found, `${e.label}: [data-key="${key}"] is not in settings-panel-${e.cat}`);
      } else {
        // Shell-, capability- or loomd-dependent groups: the selector's class,
        // id or data-key must exist in the module that renders them.
        for (const tok of e.sel.match(/[.#][\w-]+|data-key="[\w-]+"/g) || []) {
          // data-key values are often object keys ({ crossReview: … }) or literals.
          const name = tok.startsWith('data-key') ? tok.slice(10, -1) : tok.slice(1);
          const re = tok.startsWith('data-key') ? new RegExp(`['"]${name}['"]|\\b${name}:`) : new RegExp(`[.#'"]${name}\\b`);
          assert.ok(re.test(all), `${e.label}: ${tok} is not rendered by any module`);
        }
      }
    }
  } finally {
    settings.closeSettings({ focus: false });
  }
});

// IA-03 renamed and merged categories; a module written against an old id
// (phone, more, editor, heal…) would open 终端与显示 instead. Every literal
// openSettings('<id>') and agent-kit's TOOL_SETTINGS must name a category
// this page builds, or a feature category (schedule).
test('every openSettings target is a category of the page', async () => {
  const fs = await import('node:fs');
  const path = await import('node:path');
  const dir = path.join(path.dirname(new URL(import.meta.url).pathname), '../../js');
  const host = new El('section');
  settings.initSettings(host);
  settings.openSettings();
  let ids;
  try { ids = new Set(panels(host).map((p) => p.getAttribute('id').replace('settings-panel-', ''))); } finally { settings.closeSettings({ focus: false }); }
  const targets = [];
  for (const f of fs.readdirSync(dir).filter((n) => n.endsWith('.js'))) {
    const src = fs.readFileSync(path.join(dir, f), 'utf8');
    for (const m of src.matchAll(/openSettings\('([\w-]+)'/g)) targets.push([f, m[1]]);
    for (const m of src.matchAll(/settingsCategories\.push\(\{ id: '([\w-]+)'/g)) ids.add(m[1]);
  }
  const { TOOL_SETTINGS } = await import('../../js/agent-kit-model.js');
  for (const [tool, cat] of Object.entries(TOOL_SETTINGS)) targets.push(['agent-kit-model.js ' + tool, cat]);
  assert.ok(targets.length >= 8, `扫描到的 openSettings 目标太少（${targets.length}）`);
  assert.deepEqual(targets.filter(([, id]) => !ids.has(id)), []);
});

// Feature modules register into IA-03 categories (addSettingsSection /
// settingsCategories.after); a merge that brings back an old registry or id
// must not drop them silently. One row per module entry point.
test('feature groups and rows land in their IA-03 categories', async () => {
  await import('../../js/automation.js');
  await import('../../js/lead-prompt.js');
  await import('../../js/scheduled.js');
  const host = new El('section');
  settings.initSettings(host);
  settings.openSettings();
  try {
    const list = panels(host);
    const ids = list.map((p) => p.getAttribute('id').replace('settings-panel-', ''));
    assert.equal(ids[ids.indexOf('automation') + 1], 'schedule', '定时任务紧跟在自动化后面');
    const panel = (id) => list.find((p) => p.getAttribute('id') === 'settings-panel-' + id);
    const hasKey = (id, key) => { let found = false; walkAll(panel(id), (n) => { if (n.dataset?.key === key) found = true; }); return found; };
    for (const [cat, text] of [['agent', '主 Agent 提示词'], ['automation', '交叉审阅']]) {
      assert.match(panel(cat).textContent, new RegExp(text), `${cat} 里有「${text}」`);
    }
    for (const key of ['uiAgentTools', 'webSearchHint']) assert.ok(hasKey('agent', key), `Agent 里有 ${key} 开关`);
    assert.ok(hasKey('terminal', 'pasteGuard'), '终端与显示里有「多行粘贴前确认」（FT59-01）');
  } finally {
    settings.closeSettings({ focus: false });
  }
});

test('production settings show and view removal release shortcut capture', async (t) => {
  const listeners = new Map();
  globalThis.addEventListener = (type, fn) => {
    if (!listeners.has(type)) listeners.set(type, []);
    listeners.get(type).push(fn);
  };
  globalThis.removeEventListener = (type, fn) => {
    listeners.set(type, (listeners.get(type) || []).filter((x) => x !== fn));
  };
  const commands = await import('../../js/commands.js');
  const { app } = await import('../../js/state.js');
  await import('../../js/custom-shortcuts.js');
  const runs = [];
  commands.register('capture-alpha', { title: 'Alpha', key: 'Mod+Shift+B', run: () => runs.push('capture-alpha') });
  commands.register('capture-beta', { title: 'Beta', key: 'Mod+Shift+P', run: () => runs.push('capture-beta') });
  // Match production order: the dispatcher is installed before capture starts.
  commands.installKeys();
  const host = new El('section');
  fakeDoc.body.append(host);
  settings.initSettings(host);
  const find = (root, predicate) => {
    let found = null;
    walkAll(root, (node) => { if (!found && predicate(node)) found = node; });
    return found;
  };
  const previousQuery = fakeDoc.querySelector;
  fakeDoc.querySelector = (selector) => {
    const id = selector.match(/^\[data-cmd-row="([^"]+)"\]$/)?.[1];
    return id ? find(host, (node) => node.dataset.cmdRow === id) : previousQuery(selector);
  };
  const button = (root, label) => find(root, (node) => node.tagName === 'BUTTON' && node.textContent === label);
  const shortcutPanel = () => panels(host).find((panel) => panel.getAttribute('id') === 'settings-panel-shortcuts');
  const start = () => {
    const row = find(shortcutPanel(), (node) => node.dataset.cmdRow === 'capture-alpha');
    assert.ok(row, 'production settings rendered the shortcut row');
    button(row, '改键').click();
  };
  const chord = { metaKey: true, shiftKey: true };
  const dispatch = (type, code = '', extra = {}) => {
    const event = {
      type, code, key: code === 'Escape' ? 'Escape' : code.replace(/^Key/, ''),
      metaKey: false, ctrlKey: false, altKey: false, shiftKey: false, repeat: false,
      target: { closest: () => null }, defaultPrevented: false,
      preventDefault() { this.defaultPrevented = true; }, stopPropagation() {}, ...extra,
    };
    for (const fn of [...(listeners.get(type) || [])]) fn(event);
    return event;
  };
  const press = (code, extra = {}) => dispatch('keydown', code, { ...chord, ...extra });
  const resources = () => ({
    keys: (listeners.get('keydown') || []).length,
    keyups: (listeners.get('keyup') || []).length,
    pointers: (listeners.get('pointerdown') || []).length,
    blurs: (listeners.get('blur') || []).length,
    observers: mutationObservers.size,
  });
  let idleResources;
  const reset = async () => {
    settings.closeSettings({ focus: false });
    app.settings.customShortcuts = {};
    commands.setOverrides(new Map(commands.all().filter((c) => !c.id.startsWith('capture-')).map((c) => [c.id, null])));
    runs.length = 0;
    if (!host.isConnected) fakeDoc.body.append(host);
    settings.openSettings('shortcuts');
    await new Promise((resolve) => setImmediate(resolve));
    idleResources = resources();
  };
  t.after(() => {
    settings.closeSettings({ focus: false });
    host.remove();
    fakeDoc.querySelector = previousQuery;
    globalThis.addEventListener = () => {};
    globalThis.removeEventListener = () => {};
  });
  const assertReleased = () => {
    assert.deepEqual(resources(), idleResources, 'capture listeners and its view observer must be released');
    const event = press('KeyY');
    assert.equal(app.settings.customShortcuts['capture-alpha'], undefined, 'hidden/unmounted capture must not persist Cmd+Shift+Y');
    assert.equal(event.defaultPrevented, false, 'the unbound chord must pass through');
    press('KeyP');
    assert.deepEqual(runs, ['capture-beta'], 'the real dispatcher must resume');
  };

  await t.test('openSettings switches categories while settings stays open', async () => {
    await reset();
    start();
    settings.openSettings('terminal');
    assert.equal(settings.settingsOpen(), true);
    assert.equal(shortcutPanel().hidden, true, 'production show hid the keyboard panel');
    assertReleased();
  });
  await t.test('removing the shortcut panel alone without a replacement', async () => {
    await reset();
    start();
    shortcutPanel().remove();
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(settings.settingsOpen(), true, 'no close or replacement occurred');
    assertReleased();
  });
  await t.test('removing an ancestor host without a replacement', async () => {
    await reset();
    start();
    host.remove();
    await new Promise((resolve) => setImmediate(resolve));
    assertReleased();
  });
  await t.test('closeSettings releases capture through the real visibility event', async () => {
    await reset();
    start();
    settings.closeSettings({ focus: false });
    assertReleased();
  });
  await t.test('tab navigation cancels capture and returning allows a fresh recording', async () => {
    await reset();
    start();
    find(host, (node) => node.dataset.cat === 'terminal').click();
    assertReleased();
    settings.openSettings('shortcuts');
    runs.length = 0;
    assert.equal(press('KeyY').defaultPrevented, false, 'returning must not revive the old capture');
    start();
    settings.openSettings('shortcuts');
    press('KeyY');
    assert.equal(app.settings.customShortcuts['capture-alpha'], 'Mod+Shift+Y', 'showing the same category preserves its active capture');
    assert.deepEqual(runs, []);
    dispatch('keyup', 'KeyY');
    assert.deepEqual(resources(), idleResources, 'keyup releases the completed recording');
  });
  await t.test('replacing the owning shortcut view releases capture before the next key', async () => {
    await reset();
    start();
    const oldView = find(shortcutPanel(), (node) => node.classList.contains('settings-own'));
    const replacement = new El('div');
    oldView.parentNode.replaceChildren(replacement);
    settings.settingsCategories.find((category) => category.id === 'shortcuts').render(replacement);
    assertReleased();
    runs.length = 0;
    start();
    press('KeyY');
    assert.equal(app.settings.customShortcuts['capture-alpha'], 'Mod+Shift+Y');
    dispatch('keyup', 'KeyY');
  });
  for (const [label, leave] of [
    ['category switch', () => settings.openSettings('terminal')],
    ['close', () => settings.closeSettings({ focus: false })],
    ['unmount', () => shortcutPanel().remove()],
  ]) {
    await t.test(`a completed recording releases its repeat guard on ${label}`, async () => {
      await reset();
      start();
      press('KeyB');
      assert.equal(press('KeyB', { repeat: true }).defaultPrevented, true);
      assert.deepEqual(runs, [], 'the recording gesture still owns its own repeat');
      leave();
      await new Promise((resolve) => setImmediate(resolve));
      assert.deepEqual(resources(), idleResources, 'leaving also releases the repeat listeners and view observer');
      press('KeyB', { repeat: true });
      assert.deepEqual(runs, ['capture-alpha'], 'ordinary repeat dispatch resumes');
    });
  }
  await t.test('keyup, blur, other repeats, Escape, IME and conflicts retain their behavior', async () => {
    await reset();
    start();
    const ime = press('KeyB', { isComposing: true, keyCode: 229 });
    assert.equal(ime.defaultPrevented, false);
    assert.deepEqual(runs, []);
    assert.equal(app.settings.customShortcuts['capture-alpha'], undefined);
    dispatch('keydown', 'Escape');
    assert.deepEqual(resources(), idleResources, 'Escape cancels active capture');

    start();
    press('KeyB');
    press('KeyB', { repeat: true });
    assert.deepEqual(runs, []);
    press('KeyP', { repeat: true });
    assert.deepEqual(runs, ['capture-beta'], 'another command keeps ordinary repeat behavior');
    runs.length = 0;
    dispatch('keyup', 'KeyB');
    press('KeyB', { repeat: true });
    assert.deepEqual(runs, ['capture-alpha'], 'keyup ends the recording gesture');
    assert.deepEqual(resources(), idleResources);

    runs.length = 0;
    start();
    press('KeyB');
    dispatch('blur');
    press('KeyB', { repeat: true });
    assert.deepEqual(runs, ['capture-alpha'], 'blur ends a completed gesture');
    assert.deepEqual(resources(), idleResources);
    start();
    dispatch('blur');
    assert.deepEqual(resources(), idleResources, 'blur also cancels active capture');

    await reset();
    start();
    press('KeyP');
    assert.equal(press('KeyP', { repeat: true }).defaultPrevented, true);
    assert.deepEqual(runs, [], 'conflict recording and its repeat do not run the owner');
    assert.equal(app.settings.customShortcuts['capture-beta'], undefined);
    const pop = find(shortcutPanel(), (node) => node.classList.contains('sc-conflict-pop'));
    assert.ok(pop, 'the real shortcut view displays the conflict choice');
    dispatch('keyup', 'KeyP');
    dispatch('keydown', 'Escape');
    assert.equal(pop.isConnected, false, 'Escape dismisses the conflict without changing bindings');
    press('KeyP');
    assert.deepEqual(runs, ['capture-beta']);
    assert.deepEqual(resources(), idleResources);
  });
});

test('Settings › 浏览器 renders 锁屏或熄屏时仍允许 Agent 使用浏览器 from shell state and posts toggle', () => {
  const posts = [];
  const prevNative = globalThis.window.loomNative;
  const prevWebkit = globalThis.window.webkit;
  globalThis.window.loomNative = { shell: true, hostID: 'self', browserLockAccess: { allowWhenLocked: true } };
  globalThis.window.webkit = { messageHandlers: { loom: { postMessage: (msg) => posts.push(msg) } } };
  const host = new El('section');
  settings.initSettings(host);
  settings.openSettings('browser');
  try {
    const browserPanel = panels(host).find((p) => p.getAttribute('id') === 'settings-panel-browser');
    assert.ok(browserPanel, 'browser panel exists');
    assert.match(browserPanel.textContent, /锁屏或熄屏时仍允许 Agent 使用浏览器/);
    let sw = null;
    walkAll(browserPanel, (n) => { if (n.dataset?.key === 'browserLockAccess') sw = n; });
    assert.ok(sw, 'browserLockAccess switch rendered');
    assert.equal(sw.getAttribute('aria-checked'), 'true');
    sw.click();
    assert.deepEqual(posts.filter((p) => p.type === 'browserLockAccess'),
      [{ hostID: 'self', type: 'browserLockAccess', allowWhenLocked: false }]);
  } finally {
    settings.closeSettings({ focus: false });
    globalThis.window.loomNative = prevNative;
    globalThis.window.webkit = prevWebkit;
  }
});

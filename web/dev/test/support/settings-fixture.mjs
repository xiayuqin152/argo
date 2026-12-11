// Minimal DOM fixture reused from the settings controls regression.
import assert from 'node:assert/strict';
import { register } from 'node:module';
register(new URL('./vendor-stub-loader.mjs', import.meta.url));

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
const windowListeners = new Map();
globalThis.addEventListener = (type, fn) => { const list = windowListeners.get(type) || []; list.push(fn); windowListeners.set(type, list); };
globalThis.removeEventListener = () => {};
try {
  Object.defineProperty(globalThis, 'navigator', { value: { platform: 'MacIntel', userAgent: 'node', language: 'zh-CN' }, configurable: true });
} catch { /* Node already defines navigator; it is only read. */ }
globalThis.location = { search: '', origin: 'http://localhost', href: 'http://localhost/', protocol: 'http:' };
const records = new Map([['loom.settings', JSON.stringify({uiAppearance: 'dark', termThemeDark: 'argo-dark', termThemeLight: 'argo-light', chatThemeDark: 'clean-neutral', chatThemeLight: 'clean-neutral-light', browserAgentTabLimit: 3})]]);
let refuseStorage = false;
globalThis.localStorage = { getItem: (key) => records.get(key) ?? null, setItem: (key, value) => { if (refuseStorage) throw new Error('QuotaExceededError'); records.set(key, String(value)); }, removeItem: (key) => records.delete(key) };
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

const settings = await import('../../../js/settings.js');
const { app, saveSettings } = await import('../../../js/state.js');
const { bus } = await import('../../../js/util.js');
const { initAppearance } = await import('../../../js/appearance.js');
const { themesFor } = await import('../../../js/terminal-themes.js');
const { setHostDirectory, setActiveHost, activeHostID } = await import('../../../js/host-client.js');
initAppearance();

const settle = async () => { for (let i = 0; i < 5; i++) await new Promise((r) => setTimeout(r, 0)); };
const saved = () => JSON.parse(records.get('loom.settings'));
const all = (node) => [node, ...node.children.flatMap(all)];
function control(host, key) {
  const node = all(host).find((el) => el.dataset.key === key);
  assert.ok(node, 'production control exists: ' + key);
  return node;
}
function emit(node, type, attrs = {}) {
  const event = { type, target: node, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; }, stopPropagation() {}, ...attrs };
  node.dispatchEvent(event);
  return event;
}
function checked(host, key) { return all(control(host, key)).find((node) => node.getAttribute('aria-checked') === 'true')?.dataset.key; }
function number(host, key, value) {
  const node = control(host, key);
  node.value = String(value); node.valueAsNumber = value;
  emit(node, 'change');
}
const sw = (host, key) => control(host, key).click();
const defaults = { plan: false, planLimit: 3, errors: true, auto: false, keep: 30, agentTools: true, agentTabLimit: 3 };
let disk, writes, reads, heldReads;
function response(data, status = 200) {
  return { ok: status === 200, status, headers: new Map(), text: async () => JSON.stringify(data), json: async () => data };
}
function route(url) {
  const u = new URL(url, 'http://fixture.invalid'), m = u.pathname.match(/^\/api\/hosts\/([^/]+)(\/.*)$/);
  const hostID = m ? m[1] : 'self', path = m ? '/api' + m[2] : u.pathname;
  const group = path === '/api/agents/continue/settings' ? 'continue' : path === '/api/checkpoints/settings' ? 'checkpoint' : path === '/api/browser/settings' ? 'browser' : null;
  return { hostID, path, group };
}
function answer(group, id) {
  const s = disk[id];
  if (group === 'continue') return { plan: s.plan, planLimit: s.planLimit, errors: s.errors, defaults: { plan: false, planLimit: 3, errors: true } };
  if (group === 'checkpoint') return { auto: s.auto, keep: s.keep, hintAnswered: s.auto, autoError: s.autoError, defaults: { auto: false, keep: 30 } };
  return { agentTools: s.agentTools, agentTabLimit: s.agentTabLimit, defaults: { agentTools: true, agentTabLimit: 3 } };
}
function processWrite(index) {
  const w = writes[index];
  assert.ok(w, 'request dispatched: ' + index);
  assert.equal(w.processed, false);
  // browser/settings.go reads, merges and rewrites the whole browser file.
  if (w.group === 'browser') Object.assign(disk[w.hostID], { agentTools: w.snapshot.agentTools, agentTabLimit: w.snapshot.agentTabLimit });
  Object.assign(disk[w.hostID], w.body);
  w.processed = true;
  w.answer = answer(w.group, w.hostID);
}
async function finish(index, status = 200) {
  const w = writes[index];
  assert.ok(w, 'request dispatched: ' + index);
  assert.equal(w.delivered, false);
  if (status === 200 && !w.processed) processWrite(index);
  w.delivered = true;
  w.resolve(response(status === 200 ? w.answer : { error: 'controlled refusal' }, status));
  await settle();
}
function holdNextRead(group, hostID = 'self') {
  const hold = { group, hostID, used: false, release: null };
  heldReads.push(hold);
  return hold;
}
async function openPage(category = 'appearance', overrides = {}) {
  refuseStorage = false;
  disk = { self: { ...defaults, ...overrides }, other: { ...defaults, plan: true, planLimit: 7, keep: 80, agentTabLimit: 8 } };
  writes = []; reads = []; heldReads = [];
  setHostDirectory([{ id: 'self', name: 'A', kind: 'local', state: 'online' }, { id: 'other', name: 'B', kind: 'remote', state: 'online' }]);
  setActiveHost('self'); bus.emit('host', 'self');
  Object.assign(app.settings, { uiAppearance: 'dark', termThemeDark: 'argo-dark', termThemeLight: 'argo-light', chatThemeDark: 'clean-neutral', chatThemeLight: 'clean-neutral-light', browserAgentTabLimit: 3 });
  saveSettings();
  globalThis.fetch = async (url, init = {}) => {
    const r = route(url);
    if (init.method === 'PUT' && r.group) return new Promise((resolve) => writes.push({ ...r, body: JSON.parse(init.body), snapshot: { ...disk[r.hostID] }, resolve, processed: false, delivered: false }));
    if (init.method === 'GET' && r.group) {
      reads.push(r);
      const v = answer(r.group, r.hostID), hold = heldReads.find((h) => !h.used && h.group === r.group && h.hostID === r.hostID);
      if (hold) { hold.used = true; return new Promise((resolve) => { hold.release = (status = 200) => resolve(response(status === 200 ? v : { error: 'controlled read refusal' }, status)); }); }
      return response(v);
    }
    assert.ok(!init.method || init.method === 'GET', 'no unexpected network writes: ' + url);
    if (r.path === '/api/phone/settings' || r.path === '/api/ui/settings') return response({ agentTools: true, defaults: { agentTools: true } });
    if (r.path === '/api/git/settings') return response({ fastForwardLocalMain: false, defaults: { fastForwardLocalMain: false } });
    if (r.path === '/api/agents/auto-manage/settings') return response({ enabled: true, defaults: { enabled: true } });
    if (r.path === '/api/channels') return response([]);
    return response({});
  };
  const host = new El('section'); document.body.append(host);
  settings.initSettings(host); settings.openSettings(category);
  await settle();
  return host;
}
async function closePage(host) {
  refuseStorage = false;
  for (const hold of heldReads) hold.release?.();
  for (let round = 0; round < 20; round++) {
    for (const [i, w] of writes.entries()) if (!w.delivered) await finish(i);
    await settle();
    if (writes.every((w) => w.delivered)) break;
  }
  settings.closeSettings({ focus: false }); host.remove();
  setActiveHost('self'); bus.emit('host', 'self');
}
async function switchHost(host, id, reopen = true) {
  // main's relevant order: immutable active identity, close settings, host event.
  setActiveHost(id); settings.closeSettings({ focus: false }); bus.emit('host', id);
  app.wsId = null;
  if (reopen) settings.openSettings('resume');
  await settle();
}
const setRefuseStorage = (value) => { refuseStorage = value; };
const toastCount = () => all(document.body).filter((el) => el.classList.contains('toast')).length;
export { El, records, windowListeners, settings, app, saveSettings, bus, themesFor, all, control, emit, checked, number, sw, saved, settle, openPage, closePage, disk, writes, reads, processWrite, finish, holdNextRead, switchHost, setRefuseStorage, activeHostID, toastCount };

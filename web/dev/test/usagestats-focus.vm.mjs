// Execute the production panel, live view and focus helpers together. The
// small DOM boundary follows native disabled-focus and closed-details rules;
// API, chart drawing and preferences stay in memory, with no browser or timer.
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import vm from 'node:vm';

const sourceRoot = new URL('../../js/', import.meta.url);
const flush = () => new Promise((resolve) => setImmediate(resolve));
const history = {
  start: '2026-11-16T00:00:00Z', now: '2026-11-16T00:01:15Z', step: 60,
  total: [0, 1], usage: { input: [0, 10], output: [0, 20], requests: [0, 1] },
};

async function harness(cached) {
  let focusable;
  const attempts = [], listeners = new Map(), timers = new Map();
  const document = {
    hidden: true, visibilityState: 'hidden',
    addEventListener(name, fn) {
      if (!listeners.has(name)) listeners.set(name, new Set());
      listeners.get(name).add(fn);
    },
    removeEventListener(name, fn) { listeners.get(name)?.delete(fn); },
    getElementById(id) { return id === 'overlays' ? overlays : null; },
  };
  // Adapted from the independent focus regression probe. Selection and
  // keyboard handling below are always the unmodified production functions.
  class Element {
    constructor(tag, classes = []) {
      this.tag = tag; this.children = []; this.parent = null; this.attributes = {};
      this.dataset = {}; this.hidden = false; this.disabled = false; this.value = '';
      this.open = false; this.style = {};
      const names = new Set(classes);
      this.classList = { add: (...xs) => xs.forEach((x) => names.add(x)),
        toggle: (name, on) => on ? names.add(name) : names.delete(name), contains: (name) => names.has(name) };
    }
    append(...xs) {
      for (const x of xs.flat(Infinity)) if (x != null && x !== false) {
        this.children.push(x); if (x instanceof Element) x.parent = this;
      }
    }
    replaceChildren(...xs) {
      for (const x of this.children) if (x instanceof Element) x.parent = null;
      this.children = []; this.append(...xs);
    }
    set textContent(value) { this.replaceChildren(value); }
    get textContent() { return this.children.map((x) => x instanceof Element ? x.textContent : String(x)).join(''); }
    setAttribute(key, value) { this.attributes[key] = String(value); }
    getAttribute(key) { return this.attributes[key] ?? null; }
    get isConnected() { return this === document.body || !!this.parent?.isConnected; }
    get offsetParent() {
      if (!this.isConnected) return null;
      for (let p = this; p; p = p.parent) {
        if (p.hidden) return null;
        if (p.parent?.tag === 'details' && !p.parent.open && p !== p.parent.children[0]) return null;
      }
      return this.parent;
    }
    matches(selector) {
      if (selector === ':disabled') return this.disabled;
      if (selector === focusable) return (['button', 'input'].includes(this.tag) && !this.disabled) ||
        ['select', 'textarea'].includes(this.tag) || 'href' in this.attributes ||
        ('tabindex' in this.attributes && this.attributes.tabindex !== '-1');
      if (selector.startsWith('.')) return this.classList.contains(selector.slice(1));
      const keyed = /^(\w+)?\[([\w-]+)\]$/.exec(selector);
      if (keyed) return (!keyed[1] || this.tag === keyed[1]) && (keyed[2].startsWith('data-')
        ? keyed[2].slice(5) in this.dataset : keyed[2] in this.attributes);
      return this.tag === selector;
    }
    closest(selector) {
      for (let p = this; p; p = p.parent) if (p.matches(selector)) return p;
      return null;
    }
    querySelectorAll(selector) {
      return this.children.filter((x) => x instanceof Element).flatMap((child) =>
        [...(child.matches(selector) ? [child] : []), ...child.querySelectorAll(selector)]);
    }
    querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
    contains(target) { return target === this || this.children.some((x) => x instanceof Element && x.contains(target)); }
    focus() {
      attempts.push(this);
      if (!this.disabled && this.offsetParent && !['hidden', 'collapse'].includes(this.style.visibility)) document.activeElement = this;
    }
    remove() {
      if (this.parent) this.parent.children = this.parent.children.filter((x) => x !== this);
      this.parent = null;
      if (this.contains(document.activeElement)) document.activeElement = document.body;
    }
  }
  function h(selector, attrs, ...children) {
    const parts = selector.split('.'), el = new Element(parts[0], parts.slice(1));
    if (!attrs || typeof attrs !== 'object' || Array.isArray(attrs) || attrs instanceof Element) {
      children.unshift(attrs); attrs = {};
    }
    for (const [key, value] of Object.entries(attrs)) {
      if (key.startsWith('on') || ['dataset', 'value', 'disabled', 'hidden', 'open', 'style'].includes(key)) el[key] = value;
      else el.setAttribute(key, value);
    }
    el.append(...children); return el;
  }
  const overlays = h('div'), opener = h('button');
  document.body = h('body', opener, overlays); document.activeElement = opener;
  const context = vm.createContext({ document, console, Date, Intl,
    getComputedStyle: (el) => ({ visibility: el.style.visibility || 'visible' }),
    setTimeout(fn, ms) { const id = {}; timers.set(id, { fn, ms }); return id; },
    clearTimeout(id) { timers.delete(id); }, setInterval() { return 1; },
  });
  const boundaries = {
    'util.js': { h, put: (el, ...children) => el.replaceChildren(...children),
      morph: (el, next) => el.replaceChildren(...(Array.isArray(next) ? next : [next])),
      icon: () => null,
      store: { get: (_key, fallback) => fallback, set() { throw Error('unexpected preference write'); } },
      bus: { on() {}, emit() {} } },
    'state.js': { app: { settings: { usageIndicator: false } }, hostFocused: () => true },
    'api.js': { apiFor: () => ({
      usageSummary: () => Promise.resolve({ days: 7 }),
      upstreamStatus: () => Promise.resolve(null),
      tpsHistory: () => Promise.resolve(history),
    }), api: {} },
    'host-client.js': { activeHostID: () => 'fixture' },
    'commands.js': { register() {} },
    'ui.js': { toast() {}, toastError() {}, registerDialog: () => ({ isTop: () => true, remove() {} }), menuOpen: () => false },
    'chart.js': { createChart: () => ({ el: h('div.chart'), update() {}, destroy() {} }) },
    'sidebar-model.js': { taggedName: String },
  };
  const cache = new Map();
  async function load(name) {
    if (cache.has(name)) return cache.get(name);
    const values = boundaries[name];
    const module = values ? new vm.SyntheticModule(Object.keys(values), function () {
      for (const [key, value] of Object.entries(values)) this.setExport(key, value);
    }, { context, identifier: name }) : new vm.SourceTextModule(await fs.readFile(new URL(name, sourceRoot), 'utf8'), { context, identifier: name });
    cache.set(name, module); return module;
  }
  const module = await load('usagestats.js');
  await module.link((specifier) => load(specifier.slice(2)));
  await module.evaluate();
  const focus = cache.get('focus.js').namespace;
  focusable = focus.FOCUSABLE;
  const live = cache.get('tps-live.js').namespace;
  if (cached) {
    const view = live.createLiveView(); view.update(cached, ''); view.destroy();
  }
  document.hidden = false; document.visibilityState = 'visible';
  function key(key, shiftKey = false) {
    const event = { key, shiftKey, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } };
    for (const fn of [...(listeners.get('keydown') || [])]) fn(event);
    return event;
  }
  return { module: module.namespace, document, overlays, opener, focus, attempts, key,
    async finish() {
      document.hidden = true; document.visibilityState = 'hidden';
      for (const fn of listeners.get('visibilitychange') || []) fn();
      await flush();
      assert.equal(listeners.get('keydown')?.size, 0, 'closing removes the panel key listener');
      assert.equal(overlays.children.length, 0, 'closing removes the panel');
      assert.equal(timers.size, 0, 'no polling timer survives the check');
    } };
}

for (const [name, cached, disabled] of [
  ['first open without cache', null, true],
  ['no model samples', { ...history, byModel: [] }, true],
  ['older host without model fields', history, true],
  ['available native model', { ...history, byModel: [{ model: 'provider/model-a', usage: history.usage }] }, false],
]) {
  const env = await harness(cached);
  assert.equal(env.module.openUsagePanel(), true);
  const root = env.overlays.children[0], box = root.querySelector('.usage-panel');
  const body = root.querySelector('.usage-body'), select = body.querySelector('select');
  assert.equal(select.disabled, disabled, name + ': availability remains correct');
  assert.ok(root.contains(env.document.activeElement), name + ': first focus enters the panel');
  assert.equal(env.document.activeElement, disabled ? (cached ? body.querySelector('button') : box) : select,
    name + ': first available body control or dialog receives focus');
  assert.equal(env.focus.focusableElements(root).includes(select), !disabled, name + ': Tab availability agrees');
  const items = env.focus.focusableElements(root);
  items[0].focus();
  assert.equal(env.key('Tab', true).defaultPrevented, true, name + ': reverse boundary is trapped');
  assert.equal(env.document.activeElement, items.at(-1), name + ': reverse wrap skips disabled controls');
  assert.equal(env.key('Tab').defaultPrevented, true, name + ': forward boundary is trapped');
  assert.equal(env.document.activeElement, items[0]);
  assert.equal(env.attempts.some((el) => el.disabled), false, name + ': no disabled focus attempt');
  assert.equal(env.key('Escape').defaultPrevented, true);
  assert.equal(env.document.activeElement, env.opener, name + ': closing restores the opener');
  await env.finish();
  console.log('PASS: ' + name + ' — initial focus, both Tab boundaries, Escape/restore, cleanup');
}

// A higher modal keeps its keyboard ownership; the usage panel's existing
// outside-focus guard remains intentional after initial focus is repaired.
const env = await harness(null);
env.module.openUsagePanel();
env.opener.focus();
assert.equal(env.key('Tab').defaultPrevented, false);
env.module.openUsagePanel();
assert.equal(env.document.activeElement, env.opener);
await env.finish();
console.log('PASS: external focus is left to a higher overlay; toggle-close restores the opener');

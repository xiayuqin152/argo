// Execute the real context palette and directory-picker handlers with an
// in-memory DOM/storage. This is a logic contract, not a browser E2E.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as contexts from '../../js/contexts.js';
import * as paletteModel from '../../js/palette-model.js';
import { storageSlot } from '../../js/host-storage.js';

const A = '00000000-0000-0000-0000-00000000000a';
const B = '00000000-0000-0000-0000-00000000000b';
const noop = () => {};

function fixture() {
  const listeners = new Map(), picked = [], data = new Map();
  const hosts = new Map([A, B].map(id => [id, { id, state: 'online' }]));
  let host = A, modal;
  const document = { activeElement: null,
    addEventListener: (name, fn) => { const fns = listeners.get(name) || new Set(); fns.add(fn); listeners.set(name, fns); },
    removeEventListener: (name, fn) => listeners.get(name)?.delete(fn),
  };
  class Element {
    constructor(tag, props = {}, kids = []) {
      this.tag = tag; this.attrs = {}; this.dataset = {}; this.value = ''; this.children = []; this.listeners = new Map();
      for (const [key, value] of Object.entries(props)) {
        if (key.startsWith('aria-') || key === 'role' || key === 'id') this.setAttribute(key, value);
        else this[key] = value;
      }
      this.append(...kids);
    }
    append(...kids) { for (const child of kids.flat(Infinity)) if (child != null && child !== false) { if (child instanceof Element) child.parentElement = this; this.children.push(child); } }
    replaceChildren(...kids) { this.children = []; this.append(...kids); }
    get textContent() { return this.children.map(child => child.textContent ?? String(child)).join(''); }
    set textContent(value) { this.replaceChildren(value); }
    setAttribute(name, value) { this.attrs[name] = String(value); }
    getAttribute(name) { return this.attrs[name] ?? null; }
    removeAttribute(name) { delete this.attrs[name]; }
    matches(selector) {
      if (selector.startsWith('.')) return this.tag.split('.').includes(selector.slice(1));
      if (selector === 'li[role=option]') return this.tag === 'li' && this.attrs.role === 'option';
      return this.tag.split('.')[0] === selector;
    }
    querySelectorAll(selector) { return this.children.filter(child => child instanceof Element).flatMap(child => [...(child.matches(selector) ? [child] : []), ...child.querySelectorAll(selector)]); }
    querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
    contains(node) { return node === this || this.children.some(child => child instanceof Element && child.contains(node)); }
    closest(selector) { return this.matches(selector) ? this : this.parentElement?.closest(selector) || null; }
    addEventListener(type, fn) { this.listeners.set(type, fn); }
    remove() { if (this.parentElement) this.parentElement.children = this.parentElement.children.filter(child => child !== this); }
    focus() { document.activeElement = this; }
    click() { return this.onclick?.({ currentTarget: this }); }
    scrollIntoView() {}
  }
  const h = (tag, props, ...kids) => props && typeof props === 'object' && !(props instanceof Element) && !Array.isArray(props)
    ? new Element(tag, props, kids) : new Element(tag, {}, [props, ...kids]);
  const overlays = h('div');
  document.getElementById = id => id === 'overlays' ? overlays : null;
  const ws = (id, name = '默认', projectId = 'api') => {
    const root = '/repos/demo/worktrees/fix-one';
    return { id, name, projectId, focus: [root], roots: [{ path: root, name: 'demo · fix-one', repo: 'demo', kind: 'worktree', worktree: 'fix-one', git: { branch: 'fix-one' } }], tasks: [{ name: 'fix-one', roots: [root] }] };
  };
  const app = { wsId: 'same-workspace', ui: { ctx: 'root:/elsewhere' }, workspaces: [ws('same-workspace')], projects: [{ id: 'api', name: 'API 项目' }, { id: 'web', name: 'Web 项目' }, { id: 'ops', name: '运维项目' }] };
  const store = { get: (key, fallback) => data.get(String(key)) ?? fallback, set: (key, value) => data.set(String(key), value) };
  const bus = { on: () => noop };
  const common = {
    ...contexts, ...paletteModel, app, document, h, store, bus,
    hostClient: { hostDirectory: () => hosts },
    activeHostID: () => host, activeSlot: prefix => storageSlot(prefix, host),
    icon: () => '', highlight: text => text,
    currentTree: workspace => contexts.buildTree(workspace, { focus: new Set(workspace.focus) }),
    floatingTerminalState: () => null, recentTerminals: () => [], recentTerminalRows: () => [],
    matchEntry: () => false, deferRender: () => false,
    createImeGuard: () => ({ ownsKeyDown: () => false }), bindImeGuard: noop,
    captureFocusTarget: noop, restoreFocus: noop,
    registerDialog: () => ({ isTop: () => true, remove: noop }),
  };
  const source = fs.readFileSync(new URL('../../js/palette.js', import.meta.url), 'utf8').replace(/^import .*$/gm, '').replace(/^export /gm, '');
  const palette = vm.runInNewContext(`(function(){${source}\nreturn {openPalette,closePalette,setPicker,touchMru};})()`, common);
  palette.setPicker((workspace, ctx) => picked.push({ workspace, ctx }));
  const sidebar = fs.readFileSync(new URL('../../js/sidebar.js', import.meta.url), 'utf8');
  const directorySource = sidebar.slice(sidebar.indexOf('export async function openDirectories('), sidebar.indexOf('// Persist one workspace', sidebar.indexOf('export async function openDirectories('))).replace(/^export /gm, '');
  const directory = vm.runInNewContext(`let navSeq=0; ${directorySource}; openDirectories`, {
    ...common, hooks: { pick: (workspace, ctx) => picked.push({ workspace, ctx }) },
    $$: (selector, node) => node.querySelectorAll(selector),
    contextsWithTerminals: () => new Set(), ext: { badge: [], done: [] },
    modal: options => { modal = options; options.init({ close: noop }); return Promise.resolve(null); },
  });
  const event = key => ({ key, target: document.activeElement, preventDefault: noop, stopPropagation: noop });
  return {
    app, data, picked, ws, palette, hosts,
    text: () => overlays.textContent,
    setHost: value => { palette.closePalette(); host = value; },
    key: key => { for (const fn of listeners.get('keydown') || []) fn(event(key)); },
    options: () => overlays.querySelectorAll('li[role=option]'),
    directory: async () => { await directory(app.workspaces[0]); return modal.body.querySelector('.directory-option'); },
  };
}

for (const host of [A, B]) {
  for (const recent of ['root', 'task']) {
    test(`${host.slice(-1)}: palette and directories open the latest ${recent} context of a merged task`, async () => {
      const f = fixture();
      const task = 'task:fix-one', root = 'root:/repos/demo/worktrees/fix-one';
      const chosen = recent === 'root' ? root : task, other = recent === 'root' ? task : root;
      f.setHost(host);
      f.data.set(storageSlot(contexts.CTX_MRU_KEY, host === A ? B : A), [`same-workspace|${other}`]);
      f.data.set(contexts.CTX_MRU_KEY, [`same-workspace|${other}`]);
      f.palette.touchMru('same-workspace', other);
      f.palette.touchMru('same-workspace', chosen);
      f.palette.openPalette('contexts', 'fix-one');
      f.key('Enter');
      assert.equal(f.picked.at(-1).ctx, chosen);
      assert.equal(f.picked.at(-1).workspace, 'same-workspace');
      (await f.directory()).click();
      assert.equal(f.picked.at(-1).ctx, chosen);
    });
  }
}

test('duplicate workspace names add their project to both visible and accessible text', () => {
  const f = fixture();
  f.app.workspaces = [f.ws('api-default'), f.ws('web-default', '默认', 'web'), f.ws('ops-unique', '值班', 'ops')];
  f.app.wsId = 'unlisted';
  f.palette.openPalette('contexts', 'fix-one');
  const rows = f.options();
  assert.equal(rows.length, 3);
  assert.match(rows[0].querySelector('.dir').textContent, /默认 · API 项目/);
  assert.match(rows[1].querySelector('.dir').textContent, /默认 · Web 项目/);
  for (const row of rows) assert.ok(row.getAttribute('aria-label').includes(row.querySelector('.dir').textContent));
  assert.match(rows[2].querySelector('.dir').textContent, /值班$/);
  assert.ok(!rows[2].getAttribute('aria-label').includes('运维项目'), 'unique workspace name stays compact');
  f.key('ArrowDown');
  assert.equal(rows[1].getAttribute('aria-selected'), 'true');
  f.key('Enter');
  assert.deepEqual(f.picked, [{ workspace: 'web-default', ctx: 'task:fix-one' }]);
});

for (const state of ['offline', 'missing']) test(`${state} host disables its context and explains both keyboard and click refusal`, () => {
  for (const afterPaint of [false, true]) {
    const f = fixture();
    const makeUnavailable = () => { if (state === 'missing') f.hosts.delete(A); else f.hosts.get(A).state = 'offline'; };
    if (!afterPaint) makeUnavailable();
    f.palette.openPalette('contexts', 'fix-one');
    const [row] = f.options();
    assert.ok(row, 'the context remains visible');
    if (afterPaint) makeUnavailable();
    else assert.equal(row.getAttribute('aria-disabled'), 'true');
    f.key('Enter');
    row.click();
    assert.deepEqual(f.picked, [], 'unavailable hosts must never receive a context selection');
    assert.equal(f.options()[0].getAttribute('aria-disabled'), 'true');
    assert.equal(f.options()[0].getAttribute('aria-describedby'), 'pal-why');
    assert.match(f.text(), state === 'offline' ? /主机离线，连接后再试/ : /主机已不可用，请先连接/);
  }
});

import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import vm, { SourceTextModule, SyntheticModule } from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';

const JS_DIR = fileURLToPath(new URL('../../js', import.meta.url));
const read = (file) => fs.readFileSync(path.join(JS_DIR, file), 'utf8');
const noop = () => {};

async function loadInVm(entryFile, { stubs = {}, globals = {} } = {}) {
  const context = vm.createContext({
    Set, Map, Promise, Object, Array, String, Boolean, Number, Date, Math, Error, JSON, URLSearchParams,
    setTimeout: () => 1, clearTimeout: noop, setInterval: () => 1, clearInterval: noop,
    ...globals,
  });
  const cache = new Map();
  function link(specifier, owner) {
    if (Object.hasOwn(stubs, specifier)) {
      if (!cache.has(specifier)) {
        const vals = stubs[specifier];
        cache.set(specifier, new SyntheticModule(Object.keys(vals), function () {
          for (const [k, v] of Object.entries(vals)) this.setExport(k, v);
        }, { context, identifier: specifier }));
      }
      return cache.get(specifier);
    }
    const file = path.resolve(path.dirname(owner.identifier), specifier);
    if (!cache.has(file)) {
      cache.set(file, new SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file }));
    }
    return cache.get(file);
  }
  const abs = path.join(JS_DIR, entryFile);
  const mod = new SourceTextModule(fs.readFileSync(abs, 'utf8'), { context, identifier: abs });
  await mod.link(link);
  await mod.evaluate();
  return { mod, cache };
}

function makeH(document) {
  return function h(spec, ...args) {
    const [tag, ...classes] = spec.split('.');
    const el = document.createElement(tag);
    if (classes.length) el.className = classes.join(' ');
    for (const arg of args) {
      if (arg === null || arg === undefined || arg === false) continue;
      if (typeof arg === 'string') el.append(arg);
      else if (Array.isArray(arg)) { for (const child of arg) if (child) el.append(child); }
      else if (arg?.nodeType) el.append(arg);
      else if (typeof arg === 'object') {
        for (const [k, v] of Object.entries(arg)) {
          if (v === undefined || v === null) continue;
          if (k === 'hidden') el.hidden = !!v;
          else if (k === 'disabled') el.disabled = !!v;
          else if (k === 'style') Object.assign(el.style, v);
          else if (k === 'dataset') Object.assign(el.dataset, v);
          else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
          else el.setAttribute(k, String(v));
        }
      }
    }
    return el;
  };
}

function makeBus() {
  const listeners = new Map();
  return {
    on(name, fn) {
      let set = listeners.get(name);
      if (!set) listeners.set(name, set = new Set());
      set.add(fn);
      return () => set.delete(fn);
    },
    emit(name, ...args) {
      for (const fn of [...(listeners.get(name) || [])]) fn(...args);
    },
  };
}

test('delegates-panel routes cross-host/cross-workspace show-delegates via open-in-workspace', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  const bus = makeBus();
  const openedInWs = [];
  let rightPanelName = '';
  const openedTerminals = [];

  const app = { hostId: 'host-a', wsId: 'ws-a' };
  bus.on('open-in-workspace', (req) => {
    openedInWs.push(req);
    app.hostId = req.hostID;
    app.wsId = req.ws;
    void req.then?.();
  });

  let currentFocused = { id: 't-other', hostID: 'host-a', ws: 'ws-a' };
  const stubMap = {
    './util.js': { h, bus, icon: () => h('svg') },
    './state.js': { app },
    './api.js': { apiFor: () => ({}) },
    './caps.js': { CAP: {}, hasCap: () => true },
    './file-explorer.js': { rightPanel: () => rightPanelName, setRightPanel: (p) => { rightPanelName = p; } },
    './terminals.js': {
      allPanes: () => [],
      focusedPane: () => currentFocused,
      openTerminal: async (id, opts) => { openedTerminals.push([id, opts]); return true; },
    },
    './bgtasks.js': { bgTasks: () => [], bgTasksMore: () => false },
  };
  const { mod, cache } = await loadInVm('delegates-panel.js', { stubs: stubMap, globals: { document: dom.document } });

  const panel = h('div');
  mod.namespace.initDelegatesPanel(panel);
  bus.emit('show-delegates', { hostID: 'host-b', ws: 'ws-b', ctx: 'root:/b', terminal: 't-float-b' });
  await new Promise((r) => setImmediate(r));

  assert.equal(openedInWs.length, 1);
  assert.equal(openedInWs[0].hostID, 'host-b');
  assert.equal(openedInWs[0].ws, 'ws-b');
  assert.equal(openedTerminals.length, 1);
  assert.equal(openedTerminals[0][0], 't-float-b');
  assert.equal(rightPanelName, 'delegates');

  // Same terminal ID on another host (e.g. hc-<addr>) while floating pane from host-a is focused must still call openTerminal on host-b!
  openedTerminals.length = 0;
  currentFocused = { id: 'hc-same', hostID: 'host-a', ws: 'ws-a' };
  bus.emit('show-delegates', { hostID: 'host-b', ws: 'ws-b', terminal: 'hc-same' });
  await new Promise((r) => setImmediate(r));
  assert.equal(openedTerminals.length, 1, 'same terminal id on another host must not skip openTerminal');
  assert.ok(cache.size > 0);
});

test('agent-chat-delegation routes cross-workspace floating pane buttons through open-in-workspace', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  const bus = makeBus();
  const inWs = [];
  const bgOpened = [];
  const app = { wsId: 'ws-2' };
  let curHost = 'host-1';
  bus.on('open-in-workspace', (req) => {
    inWs.push(req);
    curHost = req.hostID;
    app.wsId = req.ws;
    req.then?.();
  });

  const stubMap = {
    './util.js': { h, bus, icon: () => h('svg') },
    './api.js': { apiFor: () => ({}) },
    './state.js': { app },
    './host-client.js': { activeHostID: () => curHost },
    './bgtasks.js': { bgTasks: () => [], openBgTask: (t) => bgOpened.push(t) },
    './agent-chat-tools-model.js': { chatElapsed: () => '1s' },
    './session-markdown.js': { renderMarkdown: (t) => [h('p', t)] },
  };
  const { cache } = await loadInVm('agent-chat-delegation.js', { stubs: stubMap, globals: { document: dom.document } });
  assert.ok(cache.size > 0);

  const src = read('agent-chat-delegation.js');
  assert.match(src, /openDelegateSide\(e,\s*this\.chat\?\.p/);
});

test('team.js taskDependencyItem captures navigationIntent on click and binds modal navigationIntent', () => {
  const src = read('team.js');
  const start = src.indexOf('function taskDependencyItem(');
  const end = src.indexOf('function taskMoreMenu(', start);
  const block = src.slice(start, end);
  const clickIdx = block.indexOf('onClick:');
  assert.ok(clickIdx > 0);
  assert.ok(!block.slice(0, clickIdx).includes('navigationIntent()'), 'must not capture navigationIntent before menu click');
  assert.match(block.slice(clickIdx), /const intent = navigationIntent\(\)/);
  assert.match(block.slice(clickIdx), /modal\(\{\s*title:\s*'前置任务',\s*body,\s*navigationIntent:\s*intent/);
});

test('overview.js resets viewMode to agents on targeted opens and re-renders when already open in board mode', () => {
  const src = read('overview.js');
  const start = src.indexOf('export function openOverview(');
  const block = src.slice(start, start + 900);
  assert.match(block, /if \(allProjects \|\| o \|\| filter \|\| focus\) viewMode = 'agents'/);
  assert.match(block, /viewMode !== prevMode/);
});

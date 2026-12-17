// BUG-3: workspace-wide terminal search must trigger on WebKit CJK IME
// compositionend (where the final input event had isComposing === true) and
// toggling Aa/.*/scope before debounce must check live input.value.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { createDOM } from './support/overlay-dom.mjs';

const jsDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../js');

async function loadWorkspaceSearchHarness() {
  const dom = createDOM();
  const overlays = dom.document.getElementById('overlays');
  const dialogStack = [];
  let currentHost = 'self';
  let currentWs = 'w1';
  let menuIsOpen = false;
  const busListeners = new Map();
  const bus = {
    on(ev, fn) {
      if (!busListeners.has(ev)) busListeners.set(ev, new Set());
      busListeners.get(ev).add(fn);
      return () => busListeners.get(ev)?.delete(fn);
    },
    emit(ev, payload) {
      for (const fn of [...(busListeners.get(ev) || [])]) fn(payload);
    },
  };
  const appState = { wsId: 'w1', ws: { id: 'w1', name: 'W1', roots: [] }, workspaces: [{ id: 'w1', name: 'W1' }, { id: 'w2', name: 'W2' }], agents: new Map(), terms: new Map(), ui: { ctx: 'root:/r' } };
  const searches = [];
  const timers = new Map();
  let nextTimer = 1;
  const hostApi = {
    searchTerminals: async (ws, query, opts) => {
      searches.push({ ws, query, regex: !!opts.regex, caseSensitive: !!opts.caseSensitive, scope: opts.scope });
      return { terminals: [], truncated: false };
    },
    searchSessionBodies: async () => ({ sessions: [] }),
  };
  const context = vm.createContext({
    window: dom.window,
    document: dom.document,
    Node: dom.Node,
    HTMLElement: dom.Element,
    Event: class Event { constructor(type) { this.type = type; } },
    AbortController,
    CSS: { escape: (s) => s },
    setTimeout(fn, ms) { const id = nextTimer++; timers.set(id, { fn, ms }); return id; },
    clearTimeout(id) { timers.delete(id); },
    requestAnimationFrame(fn) { return setTimeout(fn, 0); },
    cancelAnimationFrame(id) { clearTimeout(id); },
    console,
  });
  const modCache = new Map();
  const realFiles = new Set(['termsrch.js', 'termsrch-model.js', 'dependency-error.js', 'ime.js', 'deferred-reflow.mjs']);
  const link = async (spec, referrer) => {
    const abs = path.resolve(path.dirname(referrer.identifier), spec);
    if (modCache.has(abs)) return modCache.get(abs);
    const base = path.basename(abs);
    let m;
    if (realFiles.has(base)) {
      const src = fs.readFileSync(abs, 'utf8');
      m = new vm.SourceTextModule(src, { context, identifier: abs });
      modCache.set(abs, m);
      await m.link(link);
      return m;
    }
    const stubExports = {
      'util.js': {
        h: (sel, attrs, ...kids) => {
          const mSel = sel.match(/^([a-z0-9-]+)?((?:[.#][\w-]+)*)$/i);
          const el = dom.document.createElement(mSel?.[1] || 'div');
          const rest = mSel?.[2] || '';
          for (const part of rest.match(/[.#][\w-]+/g) || []) {
            if (part[0] === '.') el.classList.add(part.slice(1));
            else el.id = part.slice(1);
          }
          if (attrs && (typeof attrs !== 'object' || attrs instanceof dom.Node || Array.isArray(attrs))) { kids.unshift(attrs); attrs = null; }
          if (attrs) {
            for (const [k, v] of Object.entries(attrs)) {
              if (v === undefined || v === null || v === false) continue;
              if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2).toLowerCase(), v);
              else if (k === 'dataset') Object.assign(el.dataset, v);
              else el.setAttribute(k, v === true ? '' : String(v));
            }
          }
          const append = (list) => {
            for (const k of list) {
              if (k === null || k === undefined || k === false) continue;
              if (Array.isArray(k)) append(k);
              else el.append(k instanceof dom.Node ? k : dom.document.createTextNode(String(k)));
            }
          };
          append(kids);
          return el;
        },
        icon: () => dom.document.createElement('svg'),
        cliLabel: (s) => s || '',
        bus,
        asset: (p) => p,
      },
      'api.js': { apiFor: () => hostApi },
      'state.js': {
        app: appState,
        focusRef: () => ({ hostID: currentHost, wsID: currentWs }),
        stillFocused: (ref) => !!ref && ref.hostID === currentHost && ref.wsID === currentWs,
      },
      'navigation.js': { beginNavigation: () => () => true },
      'ui.js': {
        toast() {},
        contextMenu() {},
        menuOpen: () => menuIsOpen,
        registerDialog: (d) => {
          dialogStack.push(d);
          return {
            isTop: () => dialogStack[dialogStack.length - 1] === d,
            remove: () => { const idx = dialogStack.indexOf(d); if (idx >= 0) dialogStack.splice(idx, 1); },
          };
        },
      },
      'focus.js': {
        focusableElements: (box) => [...box.querySelectorAll('input, button')].filter((el) => !el.disabled && !el.hidden),
      },
      'clipboard.js': { copyText: async () => true },
      'multisend-model.js': { candidates: () => ({ sameTask: [], others: [] }) },
      'agentstate.js': { stateLabel: () => '' },
      'agent-name.js': { displayName: () => '' },
      'sessions-model.js': { snippetParts: () => [], matchRoleLabel: () => '' },
      'term-scheme.js': { currentScheme: () => ({ mode: 'dark' }) },
      'terminal-themes.js': { searchDecorations: () => ({}) },
      'termsrch-client.js': { SearchWorkerClient: class {}, SearchCancelled: class extends Error {} },
      'termsrch-reader.js': { observeSearchSource: () => ({ dispose() {} }), sourceStamp: () => 0, sameSource: () => true },
    }[base];
    assert.ok(stubExports, 'unexpected import ' + base);
    m = new vm.SyntheticModule(Object.keys(stubExports), function () {
      for (const [k, v] of Object.entries(stubExports)) this.setExport(k, v);
    }, { context });
    modCache.set(abs, m);
    return m;
  };
  const entry = new vm.SourceTextModule(fs.readFileSync(path.join(jsDir, 'termsrch.js'), 'utf8'), {
    context, identifier: path.join(jsDir, 'termsrch.js'),
  });
  modCache.set(path.join(jsDir, 'termsrch.js'), entry);
  await entry.link(link);
  await entry.evaluate();
  const flushTimers = async () => {
    for (const [id, t] of [...timers]) { timers.delete(id); await t.fn(); }
  };
  return {
    dom, overlays, searches, timers, flushTimers, dialogStack, bus, busListeners,
    setFocus: (host, ws) => { currentHost = host; currentWs = ws; appState.wsId = ws; },
    setMenuOpen: (v) => { menuIsOpen = v; },
    openWorkspaceSearch: entry.namespace.openWorkspaceSearch,
  };
}

test('BUG-3: openWorkspaceSearch triggers search after WebKit CJK IME compositionend and toggles options pre-debounce', async () => {
  const h = await loadWorkspaceSearchHarness();
  assert.equal(h.openWorkspaceSearch(), true);
  const input = h.overlays.querySelector('.ts-input');
  assert.ok(input);

  // Track listeners added & removed on input so cleanup is verified too.
  let removedInput = 0, removedCompEnd = 0;
  const origRemove = input.removeEventListener.bind(input);
  input.removeEventListener = (type, fn, opts) => {
    if (type === 'input') removedInput++;
    if (type === 'compositionend') removedCompEnd++;
    return origRemove(type, fn, opts);
  };

  // Simulate WebKit CJK IME commit: compositionstart -> input(isComposing: true) -> compositionend (no second input).
  h.dom.dispatch(input, 'compositionstart');
  input.value = '终端搜索';
  h.dom.dispatch(input, 'input', { isComposing: true });
  assert.equal(h.timers.size, 0, 'composing input must not trigger premature search');

  h.dom.dispatch(input, 'compositionend', { isComposing: false });
  assert.equal(h.timers.size, 1, 'compositionend must schedule debounced workspace search');
  await h.flushTimers();
  assert.equal(h.searches.length, 1);
  assert.equal(h.searches[0].query, '终端搜索');

  // Typing a new query and clicking Aa + scope BEFORE debounce runs must use live input.value.
  input.value = '错误信息';
  h.dom.dispatch(input, 'compositionstart');
  h.dom.dispatch(input, 'input', { isComposing: true });
  const caseBtn = h.overlays.querySelectorAll('.ts-opt')[0];
  const allScopeBtn = h.overlays.querySelector('.ts-scope-opt[data-scope="all"]');
  h.dom.dispatch(input, 'compositionend', { isComposing: false });
  h.timers.clear(); // simulate pre-debounce toggle before run() updates state.query
  h.dom.dispatch(caseBtn, 'click');
  assert.equal(h.timers.size, 1, 'toggling Aa before debounce must schedule search using input.value');
  h.timers.clear();
  h.dom.dispatch(allScopeBtn, 'click');
  assert.equal(h.timers.size, 1, 'switching scope before debounce must schedule search using input.value');
  await h.flushTimers();
  assert.equal(h.searches.at(-1).query, '错误信息');
  assert.equal(h.searches.at(-1).caseSensitive, true);
  assert.equal(h.searches.at(-1).scope, 'all');

  // Closing the overlay removes both input and compositionend listeners cleanly.
  const closeBtn = h.overlays.querySelector('.ts-close');
  h.dom.dispatch(closeBtn, 'click');
  assert.ok(removedInput >= 1, 'input listener removed on close');
  assert.ok(removedCompEnd >= 1, 'compositionend listener removed on close');
  assert.equal(h.dialogStack.length, 0, 'dialog registration removed on close');
});

test('openWorkspaceSearch registers on dialog stack, handles closeTab, yields Escape to top modal/menu, and cleans up on host/workspace switches', async () => {
  const h = await loadWorkspaceSearchHarness();
  assert.equal(h.openWorkspaceSearch(), true);
  assert.equal(h.dialogStack.length, 1);

  // Another dialog stacked on top: Escape must NOT close workspace search underneath.
  const topModal = { close() {} };
  h.dialogStack.push(topModal);
  h.dom.dispatch(h.dom.document, 'keydown', { key: 'Escape' });
  assert.ok(h.overlays.querySelector('.ts-global'), 'underlying workspace search stays open when another dialog is top');
  h.dialogStack.pop();

  // Context menu open: Escape must NOT close workspace search.
  h.setMenuOpen(true);
  h.dom.dispatch(h.dom.document, 'keydown', { key: 'Escape' });
  assert.ok(h.overlays.querySelector('.ts-global'), 'workspace search stays open when menuOpen() is true');
  h.setMenuOpen(false);

  // closeTab shortcut closes the search overlay without killing the underlying terminal tab.
  h.dialogStack[0].onShortcut('closeTab');
  assert.equal(h.overlays.querySelector('.ts-global'), null);
  assert.equal(h.dialogStack.length, 0);

  // Host switch closes overlay and removes bus listeners.
  assert.equal(h.openWorkspaceSearch(), true);
  h.setFocus('remote-b', 'w1');
  h.bus.emit('host');
  assert.equal(h.overlays.querySelector('.ts-global'), null);
  assert.equal(h.dialogStack.length, 0);
  assert.equal(h.busListeners.get('host')?.size || 0, 0);
  assert.equal(h.busListeners.get('workspace')?.size || 0, 0);

  // Unrelated workspace switch closes overlay cleanly.
  h.setFocus('self', 'w1');
  assert.equal(h.openWorkspaceSearch(), true);
  h.setFocus('self', 'w2');
  h.bus.emit('workspace');
  assert.equal(h.overlays.querySelector('.ts-global'), null);
  assert.equal(h.dialogStack.length, 0);
});

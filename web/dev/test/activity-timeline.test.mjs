// PERF-04 regression tests for activity-timeline.js: incremental append,
// single-pass memoized filtering, memoized select sync, post-close
// abort/debounce suppression, and host-scoped cached showSources().
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import * as model from '../../js/activity-timeline-model.js';

const source = fs.readFileSync(new URL('../../js/activity-timeline.js', import.meta.url), 'utf8');

function deferred() {
  let resolve, reject;
  const promise = new Promise((r, j) => { resolve = r; reject = j; });
  return { promise, resolve, reject };
}

const flush = async () => { for (let i = 0; i < 20; i++) await Promise.resolve(); };

function makeEvents(n, { ws = 'ws-a', run = 'run-1', agent = 'Agent 1', baseMs = Date.UTC(2026, 10, 6, 10, 0) } = {}) {
  return Array.from({ length: n }, (_, i) => ({
    id: `ev-${ws}-${run}-${i}`,
    at: new Date(baseMs + i * 1000).toISOString(),
    type: 'prompt',
    ws,
    run,
    agent,
    terminal: `term-${run}`,
    text: `event ${i}`,
  }));
}

function createHarness() {
  const dom = createDOM();
  const { document, window, Node, dispatch } = dom;
  let hostID = 'host-a';
  let now = 0, timerSeq = 0;
  const timers = new Map();
  const requests = [], modals = [], toasts = [];
  let filterCalls = 0;

  function h(selector, ...parts) {
    const props = parts[0] && typeof parts[0] === 'object' && !(parts[0] instanceof Node) && !Array.isArray(parts[0]) ? parts.shift() : {};
    const node = document.createElement(selector.split(/[.#]/)[0] || 'div');
    for (const m of selector.matchAll(/([.#])([\w-]+)/g)) {
      if (m[1] === '#') node.id = m[2]; else node.classList.add(m[2]);
    }
    for (const [k, v] of Object.entries(props)) {
      if (v === undefined || v === null || v === false) continue;
      if (k.startsWith('on') && typeof v === 'function') node.addEventListener(k.slice(2).toLowerCase(), v);
      else if (k === 'dataset') Object.assign(node.dataset, v);
      else if (k === 'hidden') node.hidden = !!v;
      else if (k === 'disabled') node.disabled = !!v;
      else node.setAttribute(k, v === true ? '' : v);
    }
    const add = (x) => {
      if (x === null || x === undefined || x === false) return;
      if (Array.isArray(x)) x.forEach(add);
      else node.append(x);
    };
    parts.forEach(add);
    return node;
  }

  const debounce = (fn, ms) => {
    let t;
    const call = (...a) => {
      if (t !== undefined) timers.delete(t);
      const id = ++timerSeq;
      t = id;
      timers.set(id, { at: now + ms, fn: () => { t = undefined; fn(...a); } });
    };
    call.cancel = () => { if (t !== undefined) { timers.delete(t); t = undefined; } };
    return call;
  };

  const app = {
    wsId: 'ws-a',
    workspaces: [{ id: 'ws-a', roots: [{ path: '/repo-a' }] }, { id: 'ws-b', roots: [{ path: '/repo-b' }] }],
  };

  const apiFor = (id) => ({
    activity: (query, opts = {}) => {
      const d = deferred();
      const req = { hostID: id, query, signal: opts.signal, ...d };
      requests.push(req);
      return d.promise;
    },
  });

  const stripped = source
    .replace(/^import[\s\S]*?;\n/gm, '')
    .replace(/^export /gm, '');

  const busHandlers = new Map();
  const bus = {
    on(ev, fn) { if (!busHandlers.has(ev)) busHandlers.set(ev, new Set()); busHandlers.get(ev).add(fn); return () => busHandlers.get(ev).delete(fn); },
    emit(ev, d) { for (const fn of [...(busHandlers.get(ev) || [])]) fn(d); },
  };
  const dialogStack = [];
  let isMenuOpen = false;
  let restoredCalls = [];
  let navSeq = 0;

  const context = {
    document, window, Node, AbortController, Date, Set, Map, Promise,
    getComputedStyle: dom.getComputedStyle,
    h,
    icon: (name) => h('span.i', name),
    bus,
    timeTag: (at) => h('time', String(at)),
    debounce,
    asset: (p) => p,
    ensureStylesheet: () => {},
    apiFor,
    activeHostID: () => hostID,
    app,
    contextOf: () => null,
    beginNavigation: () => { const n = ++navSeq; return () => n === navSeq; },
    modal: async (opts) => { modals.push(opts); return true; },
    toast: (...a) => toasts.push(a),
    registerDialog: (spec) => {
      const entry = { ...spec, isTop: () => dialogStack.at(-1) === entry, remove: () => { const i = dialogStack.indexOf(entry); if (i >= 0) dialogStack.splice(i, 1); } };
      dialogStack.push(entry);
      return entry;
    },
    menuOpen: () => isMenuOpen,
    isImeOwned: (e) => !!(e && (e.isComposing || e.keyCode === 229)),
    createImeGuard,
    bindImeGuard,
    focusableElements: (root) => [...(root?.querySelectorAll?.('a[href], button, input, select, textarea, [tabindex]') || [])]
      .filter((el) => !el.disabled && !el.hidden && (el.offsetParent === undefined || el.offsetParent !== null) && (el.getAttribute('tabindex') === null || el.tabIndex >= 0)),
    captureFocusTarget: (el) => (el ? { tag: el.tagName } : null),
    restoreFocus: (el, target) => { restoredCalls.push([el, target]); el?.focus?.(); },
    openFileView: (arg) => ({ arg }),
    EVENT_TYPES: model.EVENT_TYPES,
    TYPE_LABEL: model.TYPE_LABEL,
    timeWindow: model.timeWindow,
    mergeEvents: model.mergeEvents,
    filterEvents: (...args) => { filterCalls++; return model.filterEvents(...args); },
    pageOf: model.pageOf,
    buildQuery: model.buildQuery,
    resolveTarget: model.resolveTarget,
    agentOptions: model.agentOptions,
    workspaceOptions: model.workspaceOptions,
  };

  const api = vm.runInNewContext(
    `(() => { ${stripped}; return { initTimeline, openTimeline, closeTimeline, timelineOpen, toggleTimeline, showSources }; })()`,
    context,
    { filename: 'activity-timeline.js' },
  );

  const tick = (ms) => {
    now += ms;
    for (const [id, t] of [...timers]) {
      if (t.at <= now) { timers.delete(id); t.fn(); }
    }
  };

  return {
    api, document, dispatch, app, requests, modals, toasts, timers, tick, bus, dialogStack,
    setMenuOpen: (v) => { isMenuOpen = v; },
    restoredCalls,
    setHost: (id) => { hostID = id; },
    getFilterCalls: () => filterCalls,
    resetFilterCalls: () => { filterCalls = 0; },
  };
}

test('PERF-04: incremental append preserves existing rows and runs filterEvents once per dataset', async () => {
  const f = createHarness();
  f.api.openTimeline();
  assert.equal(f.requests.length, 1);

  const all = makeEvents(450);
  f.requests[0].resolve({ items: all, nextCursor: 'cur-1', sources: { prompt: 'session jsonl', missing: [] } });
  await flush();

  const overlay = f.document.querySelector('#activity-timeline');
  const listEl = overlay.querySelector('.at-body');
  const moreLocal = overlay.querySelector('.at-more-local');
  const moreRemote = overlay.querySelector('.at-more-remote');
  const wsSel = overlay.querySelectorAll('select.at-select')[1];
  const runSel = overlay.querySelectorAll('select.at-select')[2];

  assert.equal(listEl.children.length, 200);
  assert.equal(moreLocal.hidden, false);
  assert.equal(moreRemote.hidden, false);
  assert.equal(f.getFilterCalls(), 1, 'initial render filters events in a single pass');

  const firstPageNodes = [...listEl.children];
  let listReplaces = 0, wsReplaces = 0, runReplaces = 0;
  const origListReplace = listEl.replaceChildren.bind(listEl);
  listEl.replaceChildren = (...a) => { listReplaces++; return origListReplace(...a); };
  const origWsReplace = wsSel.replaceChildren.bind(wsSel);
  wsSel.replaceChildren = (...a) => { wsReplaces++; return origWsReplace(...a); };
  const origRunReplace = runSel.replaceChildren.bind(runSel);
  runSel.replaceChildren = (...a) => { runReplaces++; return origRunReplace(...a); };

  // Click 显示更多: appends next 200 rows without replacing existing DOM nodes or re-filtering.
  moreLocal.click();
  assert.equal(listEl.children.length, 400);
  assert.equal(listReplaces, 0, '显示更多 appends incrementally instead of replacing list children');
  assert.equal(wsReplaces, 0, 'memoized syncSelects skips unchanged workspace options');
  assert.equal(runReplaces, 0, 'memoized syncSelects skips unchanged agent options');
  assert.equal(f.getFilterCalls(), 1, '显示更多 reuses cached filtered events');
  for (let i = 0; i < 200; i++) {
    assert.equal(listEl.children[i], firstPageNodes[i], `existing row ${i} preserved in place`);
  }

  // Click 显示更多 again: appends remaining 50 rows.
  moreLocal.click();
  assert.equal(listEl.children.length, 450);
  assert.equal(moreLocal.hidden, true);
  assert.equal(listReplaces, 0);
  assert.equal(f.getFilterCalls(), 1);
});

test('PERF-04: closing panel aborts in-flight load, suppresses debounced reload, and releases caches', async () => {
  const f = createHarness();
  f.api.openTimeline();
  assert.equal(f.requests.length, 1);

  const searchInput = f.document.querySelector('.at-search');
  searchInput.value = 'needle';
  f.dispatch(searchInput, 'input');
  // Advance past input debounce (200ms) so scheduleReload (120ms) is queued.
  f.tick(200);
  assert.equal(f.timers.size, 1, 'scheduleReload timer is pending');

  // Close before scheduleReload fires and while initial request is still in-flight.
  assert.equal(f.api.closeTimeline(), true);
  assert.equal(f.requests[0].signal.aborted, true, 'in-flight request is aborted on close');

  // Pending scheduleReload fires after close: must not issue any HTTP request.
  f.tick(200);
  await flush();
  assert.equal(f.requests.length, 1, 'debounced reload after close is suppressed');

  // Resolving stale aborted request after close must not render rows into closed list.
  f.requests[0].resolve({ items: makeEvents(5), sources: { prompt: 'stale' } });
  await flush();
  const listEl = f.document.querySelector('.at-body');
  assert.equal(listEl.children.length, 0, 'late response after close leaves list empty');

  // Reopen works cleanly (loading was reset and caches cleared).
  f.api.openTimeline();
  assert.equal(f.requests.length, 2);
});

test('PERF-04: showSources reuses host-scoped cached sources and invalidates on host switch or close', async () => {
  const f = createHarness();
  f.api.openTimeline();
  f.requests[0].resolve({
    items: makeEvents(3),
    sources: { prompt: 'host-a sessions', missing: ['none'] },
  });
  await flush();
  assert.equal(f.requests.length, 1);

  // Same host: uses cached sources with zero additional HTTP requests.
  await f.api.showSources();
  assert.equal(f.requests.length, 1, 'showSources reuses cached sources for active host');
  assert.equal(f.modals.length, 1);
  assert.match(f.modals[0].body.textContent, /host-a sessions/);

  // Switch host: cache misses and fetches from the new host.
  f.setHost('host-b');
  const p = f.api.showSources();
  assert.equal(f.requests.length, 2);
  assert.equal(f.requests[1].hostID, 'host-b');
  assert.equal(f.requests[1].query.limit, '1');
  f.requests[1].resolve({ items: [], sources: { prompt: 'host-b sessions', missing: [] } });
  await p;
  assert.equal(f.modals.length, 2);
  assert.match(f.modals[1].body.textContent, /host-b sessions/);

  // Closing timeline clears cached sources so a subsequent showSources fetches fresh data.
  f.api.closeTimeline();
  const p2 = f.api.showSources();
  assert.equal(f.requests.length, 3, 'closeTimeline releases lastSources cache');
  f.requests[2].resolve({ items: [], sources: { prompt: 'fresh sessions', missing: [] } });
  await p2;
  assert.match(f.modals[2].body.textContent, /fresh sessions/);
});

test('BUG-21: filter chips toggle aria-pressed/selection dynamically, clear button resets all chips, and custom datetime-local inputs toggle and query RFC3339', async () => {
  const f = createHarness();
  f.api.openTimeline();
  f.requests[0].resolve({ items: makeEvents(2), sources: {} });
  await flush();

  const overlay = f.document.querySelector('#activity-timeline');
  const chips = overlay.querySelectorAll('.at-chip');
  const clearBtn = overlay.querySelector('.at-clear');
  const presetSel = overlay.querySelectorAll('select.at-select')[0];
  const customWrap = overlay.querySelector('.at-custom');
  const [fromInput, toInput] = overlay.querySelectorAll('input.at-datetime');

  assert.ok(chips.length >= 2);
  assert.equal(clearBtn.hidden, true);
  assert.equal(chips[0].getAttribute('aria-pressed'), 'false');
  assert.ok(customWrap, 'custom datetime-local wrapper is persistently mounted');
  assert.equal(customWrap.hidden, true, 'hidden while preset !== custom');
  assert.ok(fromInput && toInput);

  // Select chip 0 -> aria-pressed="true", clearBtn visible, reloads with type=message.
  chips[0].click();
  assert.equal(chips[0].getAttribute('aria-pressed'), 'true');
  assert.equal(clearBtn.hidden, false);
  f.tick(120);
  assert.equal(f.requests.length, 2);
  assert.equal(f.requests[1].query.type, 'message');
  f.requests[1].resolve({ items: [], sources: {} });
  await flush();

  // Click chip 0 again -> deselects dynamically, aria-pressed="false", clearBtn hidden, query omits type.
  chips[0].click();
  assert.equal(chips[0].getAttribute('aria-pressed'), 'false');
  assert.equal(clearBtn.hidden, true);
  f.tick(120);
  assert.equal(f.requests.length, 3);
  assert.equal(f.requests[2].query.type, undefined);
  f.requests[2].resolve({ items: [], sources: {} });
  await flush();

  // Select two chips then click 清除类型 -> clears both chips and hides clearBtn.
  chips[0].click();
  chips[1].click();
  assert.equal(chips[0].getAttribute('aria-pressed'), 'true');
  assert.equal(chips[1].getAttribute('aria-pressed'), 'true');
  assert.equal(clearBtn.hidden, false);
  clearBtn.click();
  assert.equal(chips[0].getAttribute('aria-pressed'), 'false');
  assert.equal(chips[1].getAttribute('aria-pressed'), 'false');
  assert.equal(clearBtn.hidden, true);
  f.tick(120);
  assert.equal(f.requests.length, 4);
  assert.equal(f.requests[3].query.type, undefined);
  f.requests[3].resolve({ items: [], sources: {} });
  await flush();

  // Switch preset to custom -> custom inputs become visible; empty customFrom skips API request.
  presetSel.value = 'custom';
  f.dispatch(presetSel, 'change');
  assert.equal(customWrap.hidden, false);
  f.tick(120);
  assert.equal(f.requests.length, 4, 'empty customFrom does not issue an invalid query');

  // Set datetime-local values -> reloads with RFC3339 ISO timestamps.
  fromInput.value = '2026-11-10T09:30';
  f.dispatch(fromInput, 'change');
  toInput.value = '2026-11-10T11:45';
  f.dispatch(toInput, 'change');
  f.tick(120);
  assert.equal(f.requests.length, 5);
  assert.equal(f.requests[4].query.from, new Date('2026-11-10T09:30').toISOString());
  assert.equal(f.requests[4].query.to, new Date('2026-11-10T11:45').toISOString());
  f.requests[4].resolve({ items: [], sources: {} });
  await flush();

  // Switch back to 2h -> hides persistent custom wrapper without removing inputs.
  presetSel.value = '2h';
  f.dispatch(presetSel, 'change');
  assert.equal(customWrap.hidden, true);
  assert.equal(overlay.querySelectorAll('input.at-datetime').length, 2);
});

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
    contextExists: (ws, key) => (ws?.roots || []).some((r) => `root:${r.path}` === key),
    rootKey: (p) => 'root:' + p,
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
    localDateString: model.localDateString,
    dayStep: model.dayStep,
    historyAllowed: model.historyAllowed,
    historyStatus: model.historyStatus,
    historyNoticeText: model.historyNoticeText,
    historyOpenSpec: model.historyOpenSpec,
    collapseNoise: model.collapseNoise,
    noiseSummary: model.noiseSummary,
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

test('历史会话开关：显式请求 history=1，说明实时窗口范围与部分/旧版状态，类型受限时禁用', async () => {
  const f = createHarness();
  f.api.openTimeline();
  const overlay = f.document.querySelector('#activity-timeline');
  const scope = overlay.querySelector('.at-scope');
  const toggle = overlay.querySelector('.at-history-input');

  assert.ok(toggle, '含历史会话控件存在');
  assert.ok(scope && scope.getAttribute('role') === 'status', '查询范围/状态区域可被读屏播报');
  assert.equal(f.requests[0].query.history, undefined);
  f.requests[0].resolve({ items: makeEvents(3), sources: {} });
  await flush();
  assert.match(scope.textContent, /实时仅显示每个在列会话最近 100 条提问/);
  assert.match(scope.textContent, /未读取历史会话/);
  assert.equal(toggle.disabled, false);
  assert.equal(toggle.checked, false);

  // 显式勾选 -> 下次请求带 history=1，并展示服务端部分可读原因。
  toggle.checked = true;
  f.dispatch(toggle, 'change');
  f.tick(120);
  assert.equal(f.requests.length, 2);
  assert.equal(f.requests[1].query.history, '1');
  f.requests[1].resolve({ items: makeEvents(3), sources: {}, history: { partial: true, reason: '有 2 个目录不可读' } });
  await flush();
  assert.match(scope.textContent, /实时仅显示每个在列会话最近 100 条提问/);
  assert.match(scope.textContent, /历史会话部分可读 · 有 2 个目录不可读/);

  // 只选「工具调用」不允许读取历史：控件禁用且请求不带 history。
  const chipByLabel = (label) => [...overlay.querySelectorAll('.at-chip')].find((b) => b.textContent === label);
  chipByLabel('工具调用').click();
  assert.equal(toggle.disabled, true);
  assert.equal(toggle.checked, false);
  f.tick(120);
  assert.equal(f.requests.length, 3);
  assert.equal(f.requests[2].query.type, 'tool');
  assert.equal(f.requests[2].query.history, undefined);
  f.requests[2].resolve({ items: makeEvents(3), sources: {} });
  await flush();
  assert.match(scope.textContent, /当前类型不含「用户消息」/);

  // 加入「用户消息」后恢复可用，保留用户的开启选择并重新带 history=1。
  chipByLabel('用户消息').click();
  assert.equal(toggle.disabled, false);
  assert.equal(toggle.checked, true);
  f.tick(120);
  assert.equal(f.requests.length, 4);
  assert.equal(f.requests[3].query.history, '1');
  // 旧版服务端不认识 history 参数、响应无 history 对象时明确提示，不假装已含历史。
  f.requests[3].resolve({ items: makeEvents(3), sources: {} });
  await flush();
  assert.match(scope.textContent, /可能不支持「含历史会话」/);
});

test('按天翻看：本地日期输入、前一天/后一天和本地自然日 RFC3339 区间', async () => {
  const f = createHarness();
  f.api.openTimeline();
  f.requests[0].resolve({ items: [], sources: {} });
  await flush();
  const overlay = f.document.querySelector('#activity-timeline');
  const preset = overlay.querySelectorAll('select.at-select')[0];
  const dayWrap = overlay.querySelector('.at-day');
  assert.equal(dayWrap.hidden, true);

  preset.value = 'day';
  f.dispatch(preset, 'change');
  assert.equal(dayWrap.hidden, false);
  f.tick(120);
  assert.equal(f.requests.length, 2);
  const from0 = new Date(f.requests[1].query.from);
  const to0 = new Date(f.requests[1].query.to);
  assert.equal(from0.getHours(), 0);
  assert.equal(from0.getMinutes(), 0);
  assert.match(f.requests[1].query.to, /\.999999999Z$/);
  assert.equal(to0.getTime() + 1, new Date(from0.getFullYear(), from0.getMonth(), from0.getDate() + 1).getTime());
  f.requests[1].resolve({ items: [], sources: {} });
  await flush();

  const dateInput = overlay.querySelector('.at-date');
  dateInput.value = '2026-12-20';
  f.dispatch(dateInput, 'change');
  f.tick(120);
  assert.equal(f.requests.length, 3);
  assert.equal(f.requests[2].query.from, new Date(2026, 11, 20, 0, 0, 0, 0).toISOString());
  assert.equal(f.requests[2].query.to, new Date(2026, 11, 21, 0, 0, 0, -1).toISOString().replace('Z', '999999Z'));
  f.requests[2].resolve({ items: [], sources: {} });
  await flush();

  const [prevBtn, nextBtn] = overlay.querySelectorAll('.at-day-nav');
  nextBtn.click();
  assert.equal(dateInput.value, '2026-12-21');
  f.tick(120);
  assert.equal(f.requests.length, 4);
  assert.equal(f.requests[3].query.from, new Date(2026, 11, 21, 0, 0, 0, 0).toISOString());
  f.requests[3].resolve({ items: [], sources: {} });
  await flush();

  prevBtn.click();
  assert.equal(dateInput.value, '2026-12-20');
  f.tick(120);
  assert.equal(f.requests.length, 5);
  assert.equal(f.requests[4].query.from, new Date(2026, 11, 20, 0, 0, 0, 0).toISOString());
});

test('浏览器连接生命周期噪声默认折叠、可展开看原始记录，真实授权和其它操作保持可见', async () => {
  const f = createHarness();
  f.api.openTimeline();
  const base = Date.UTC(2026, 10, 6, 10, 0);
  const mkNoise = (i, kind) => ({
    id: `browser/noise-${i}`, at: new Date(base + i * 1000).toISOString(), type: 'browser',
    ws: '*', run: '', tab: '', kind, agent: '浏览器用户', text: `${kind} 连接生命周期 ${i}`,
    target: { kind: 'session', ws: '*', run: '', terminal: '' },
  });
  const mk = (id, i, extra) => ({
    id, at: new Date(base + i * 1000).toISOString(), type: 'browser', ws: 'ws-a', run: 'r1',
    terminal: 't1', agent: 'Agent 1', text: id, target: { kind: 'session', ws: 'ws-a', run: 'r1', terminal: 't1' },
    ...extra,
  });
  const items = [
    mkNoise(0, 'grant'), mkNoise(1, 'revoke'), mkNoise(2, 'grant'), mkNoise(3, 'revoke'),
    mk('real-tab-grant', 4, { kind: 'grant', tab: 't1', ws: '*', text: '授权 t1' }),
    mk('real-open', 5, { kind: 'open', tab: 't2', text: '打开 t2' }),
    mkNoise(6, 'revoke'),
    mk('real-run-revoke', 7, { kind: 'revoke', run: 'r9', terminal: 't9', text: '撤销 r9' }),
  ];
  f.requests[0].resolve({ items, sources: {} });
  await flush();
  const overlay = f.document.querySelector('#activity-timeline');
  const listEl = overlay.querySelector('.at-body');

  // 默认折叠：可见行只有真实授权/打开/指定 run 撤销 + 2 个折叠组，原始噪声行不在 DOM。
  assert.equal(listEl.querySelectorAll('.at-row').length, 3);
  assert.equal(listEl.querySelectorAll('.at-noise-toggle').length, 2);
  assert.equal(listEl.querySelector('[data-id="browser/noise-0"]'), null);
  assert.ok(listEl.querySelector('[data-id="real-tab-grant"]'), '指定标签的真实授权可见');
  assert.ok(listEl.querySelector('[data-id="real-open"]'), '其它浏览器操作可见');
  assert.ok(listEl.querySelector('[data-id="real-run-revoke"]'), '指定会话的真实撤销可见');
  const firstToggle = listEl.querySelector('.at-noise-toggle');
  assert.equal(firstToggle.getAttribute('aria-expanded'), 'false');
  assert.match(firstToggle.textContent, /浏览器连接 · 4 条（授权 2、撤销 2）/);

  // 展开 -> 原始记录出现，aria-expanded 更新，按钮保持焦点。
  firstToggle.click();
  const expandedToggle = listEl.querySelector('.at-noise-toggle');
  assert.equal(expandedToggle.getAttribute('aria-expanded'), 'true');
  assert.match(expandedToggle.textContent, /4 条.*收起/);
  assert.equal(listEl.querySelectorAll('.at-row').length, 7);
  assert.ok(listEl.querySelector('[data-id="browser/noise-0"]'));
  assert.ok(listEl.querySelector('[data-id="browser/noise-3"]'));
  assert.equal(f.document.activeElement, expandedToggle);

  // 收起 -> 恢复折叠且原始记录再次隐藏。
  listEl.querySelector('.at-noise-toggle').click();
  assert.equal(listEl.querySelector('.at-noise-toggle').getAttribute('aria-expanded'), 'false');
  assert.equal(listEl.querySelectorAll('.at-row').length, 3);
  assert.equal(listEl.querySelector('[data-id="browser/noise-0"]'), null);
});

test('折叠噪声不阻止本地分页与服务端更早分页，展开状态在显示更多时保留', async () => {
  const f = createHarness();
  f.api.openTimeline();
  const base = Date.UTC(2026, 10, 6, 9, 0);
  const items = [];
  for (let i = 0; i < 150; i++) {
    items.push({
      id: `noise-${i}`, at: new Date(base + i * 1000).toISOString(), type: 'browser', ws: '*',
      run: '', tab: '', kind: i % 2 ? 'revoke' : 'grant', agent: '浏览器用户', text: `生命周期 ${i}`,
      target: { kind: 'session', ws: '*', run: '', terminal: '' },
    });
  }
  for (let i = 0; i < 300; i++) {
    items.push({
      id: `tool-${i}`, at: new Date(base + (150 + i) * 1000).toISOString(), type: 'tool', ws: 'ws-a',
      run: 'r1', terminal: 't1', agent: 'Agent 1', text: `工具 ${i}`,
      target: { kind: 'session', ws: 'ws-a', run: 'r1', terminal: 't1' },
    });
  }
  f.requests[0].resolve({ items, nextCursor: 'cur-1', sources: {} });
  await flush();
  const overlay = f.document.querySelector('#activity-timeline');
  const listEl = overlay.querySelector('.at-body');
  const moreLocal = overlay.querySelector('.at-more-local');
  const moreRemote = overlay.querySelector('.at-more-remote');

  assert.equal(listEl.querySelectorAll('.at-noise-toggle').length, 1);
  assert.equal(listEl.querySelectorAll('.at-row').length, 50);
  assert.equal(moreLocal.hidden, false);
  assert.equal(moreRemote.hidden, false);

  // 展开折叠组后点「显示更多」：原始记录保留，新增行追加，不重新折叠。
  listEl.querySelector('.at-noise-toggle').click();
  assert.equal(listEl.querySelectorAll('.at-row').length, 200);
  moreLocal.click();
  assert.equal(listEl.querySelectorAll('.at-noise-toggle').length, 1);
  assert.equal(listEl.querySelector('.at-noise-toggle').getAttribute('aria-expanded'), 'true');
  assert.equal(listEl.querySelectorAll('.at-row').length, 150 + 250);
  moreLocal.click();
  assert.equal(moreLocal.hidden, true);
  assert.equal(listEl.querySelectorAll('.at-row').length, 150 + 300);

  // 服务端更早分页仍可加载，并保留当前 history 参数状态。
  moreRemote.click();
  assert.equal(f.requests.length, 2);
  assert.equal(f.requests[1].query.cursor, 'cur-1');
  assert.equal(f.requests[1].query.history, undefined);
  f.requests[1].resolve({ items: [{ id: 'tool-old', at: new Date(base - 5000).toISOString(), type: 'tool', ws: 'ws-a', run: 'r1', terminal: 't1', agent: 'Agent 1', text: '更早工具', target: { kind: 'session', ws: 'ws-a', run: 'r1', terminal: 't1' } }], sources: {} });
  await flush();
  assert.ok(listEl.querySelector('[data-id="tool-old"]'));
  assert.equal(listEl.querySelectorAll('.at-noise-toggle').length, 1);
});

test('history 目标只读打开并定位 offset，缺 source/主机切换/工作区消失均不触发打开', async () => {
  const f = createHarness();
  const opened = [];
  f.bus.on('session-open', (payload) => {
    assert.equal(f.api.timelineOpen(), false, '主界面接管导航前应先关闭弹层');
    opened.push(payload);
  });
  f.api.openTimeline();
  const histAt = new Date(Date.UTC(2026, 10, 6, 10, 0)).toISOString();
  const hist = {
    id: 'history-1', at: histAt, type: 'message', ws: 'ws-b', run: '', agent: '历史会话',
    text: '旧会话里的消息',
    target: { kind: 'history', ws: 'ws-b', engine: 'claude', session: 'sess-1', source: 'opaque-src', offset: 64 },
  };
  f.requests[0].resolve({ items: [hist], sources: {}, history: { partial: false } });
  await flush();
  const overlay = f.document.querySelector('#activity-timeline');
  const row = overlay.querySelector('.at-row[data-id="history-1"]');
  assert.ok(row);
  assert.equal(row.disabled, false, '没有 run/terminal 的 history 目标也可点击');
  assert.match(row.getAttribute('title'), /只读打开历史会话 sess-1/);

  // 主机在请求之后切换：过期结果不可触发打开。
  f.setHost('host-b');
  row.click();
  await flush();
  assert.equal(opened.length, 0, 'host 已切换时不触发打开');
  assert.equal(f.api.timelineOpen(), true);

  // 回到原主机点击：复用 session-open 只读路径并携带 offset 定位。
  f.setHost('host-a');
  row.click();
  await flush();
  assert.equal(opened.length, 1);
  assert.deepEqual(JSON.parse(JSON.stringify(opened[0])), {
    hostID: 'host-a', ws: 'ws-b', ctx: 'root:/repo-b', query: '',
    match: { offset: 64, at: histAt },
    session: { engine: 'claude', id: 'sess-1', source: 'opaque-src', ws: 'ws-b', context: 'root:/repo-b' },
  });
  assert.equal(f.api.timelineOpen(), false, '打开历史会话后关闭时间线');

  // 缺 source（旧版服务端数据）：明确提示，不发出 session-open。
  f.api.openTimeline();
  const noSource = {
    ...hist, id: 'history-no-source',
    target: { kind: 'history', ws: 'ws-b', engine: 'claude', session: 'sess-2' },
  };
  f.requests[1].resolve({ items: [noSource, hist], sources: {} });
  await flush();
  overlay.querySelector('.at-row[data-id="history-no-source"]').click();
  await flush();
  assert.equal(opened.length, 1);
  assert.equal(f.api.timelineOpen(), true);
  assert.match(f.toasts.at(-1)[0], /缺少会话来源/);

  // 工作区已不存在：明确提示，不发出 session-open。
  f.app.workspaces = f.app.workspaces.filter((w) => w.id !== 'ws-b');
  overlay.querySelector('.at-row[data-id="history-1"]').click();
  await flush();
  assert.equal(opened.length, 1);
  assert.equal(f.api.timelineOpen(), true);
  assert.match(f.toasts.at(-1)[0], /工作区已经不存在/);
});

// Regression tests for Round 6 s10:
// - web-settings-render-and-search (batched syncHost render, hoisted controls,
//   cmdCache indexing/invalidation, debounced search, unmark normalize dedupe)
// - web-hidden-tab-lazy-fetches (lazy scheduled/notifyout/digest fetches,
//   post-close visibilitychange silence, openDigest timezone caching)
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import {
  El, all, settings, app, bus, control, emit, sw, number, settle,
  openPage, closePage, writes, finish,
} from './support/settings-fixture.mjs';
import { createDOM } from './support/overlay-dom.mjs';
import { hostState } from '../../js/host-settings.js';
import { apiFor } from '../../js/api.js';
import { createSettingsSearch } from '../../js/settings-search.js';

function installSelectors() {
  const query = El.prototype.querySelector;
  const queries = El.prototype.querySelectorAll;
  const closest = El.prototype.closest;
  const matches = El.prototype.matches;
  const normalize = El.prototype.normalize;
  const replaceWith = El.prototype.replaceWith;
  const setAttr = El.prototype.setAttribute;
  const TextProto = Object.getPrototypeOf(document.createTextNode(''));
  const textData = Object.getOwnPropertyDescriptor(TextProto, 'data');
  const textReplaceWith = TextProto.replaceWith;
  const docQuery = document.querySelector;
  const docListeners = new Map();
  const addDoc = document.addEventListener;
  const rmDoc = document.removeEventListener;

  document.addEventListener = (type, fn) => {
    if (!docListeners.has(type)) docListeners.set(type, new Set());
    docListeners.get(type).add(fn);
  };
  document.removeEventListener = (type, fn) => docListeners.get(type)?.delete(fn);
  El.prototype.setAttribute = function (k, v) {
    setAttr.call(this, k, v);
    if (k === 'value') this.value = String(v);
  };

  const doReplaceWith = function (...nodes) {
    const p = this.parentNode;
    if (!p) return;
    const idx = p.childNodes.indexOf(this);
    if (idx < 0) return;
    p.childNodes.splice(idx, 1);
    this.parentNode = null;
    const flat = [];
    for (const raw of nodes) {
      const n = typeof raw === 'string' ? document.createTextNode(raw) : raw;
      if (n.tagName === '#FRAGMENT') flat.push(...n.childNodes);
      else flat.push(n);
    }
    for (let i = 0; i < flat.length; i++) {
      flat[i].parentNode = p;
      p.childNodes.splice(idx + i, 0, flat[i]);
    }
  };
  if (!textData) {
    Object.defineProperty(TextProto, 'data', {
      get() { return this.textContent; },
      set(v) { this.textContent = String(v); },
      configurable: true,
    });
  }
  TextProto.replaceWith = doReplaceWith;
  El.prototype.replaceWith = doReplaceWith;
  El.prototype.normalize = function () {
    const out = [];
    for (const c of this.childNodes) {
      if (c.nodeType === 3 && out.length && out[out.length - 1].nodeType === 3) {
        out[out.length - 1].textContent += c.textContent;
      } else out.push(c);
    }
    this.childNodes = out;
  };

  const matchSimple = (el, sel) => {
    if (!el || el.nodeType !== 1) return false;
    let s = sel.trim();
    if (!s) return false;
    if (s === '[data-key]') return !!el.dataset.key;
    if (s === '[data-key]:not(.set-reset)') return !!el.dataset.key && !el.classList.contains('set-reset');
    if (s === '[role="switch"][data-key]') return el.getAttribute('role') === 'switch' && !!el.dataset.key;
    if (s === '.settings-panel:not([hidden])') return el.classList.contains('settings-panel') && !el.hidden;
    if (s === '[role="radiogroup"][aria-label]') return el.getAttribute('role') === 'radiogroup' && el.hasAttribute('aria-label');
    if (s === '[role="group"][aria-label]') return el.getAttribute('role') === 'group' && el.hasAttribute('aria-label');
    if (s === 'mark.set-hit') return el.tagName === 'MARK' && el.classList.contains('set-hit');
    if (s.startsWith('#')) return (el.id || el.getAttribute('id')) === s.slice(1);
    if (s.startsWith('.')) return s.slice(1).split('.').every((c) => el.classList.contains(c));
    if (s.startsWith('[data-key="') && s.endsWith('"]')) return el.dataset.key === s.slice(11, -2);
    if (s === '[tabindex="0"]') return el.getAttribute('tabindex') === '0';
    return el.tagName.toLowerCase() === s.toLowerCase();
  };
  const matchOne = (el, selector) => {
    for (const group of selector.split(',')) {
      const parts = group.trim().split(/\s+/);
      if (!matchSimple(el, parts[parts.length - 1])) continue;
      let cur = el.parentElement;
      let ok = true;
      for (let i = parts.length - 2; i >= 0; i--) {
        while (cur && !matchSimple(cur, parts[i])) cur = cur.parentElement;
        if (!cur) { ok = false; break; }
        cur = cur.parentElement;
      }
      if (ok) return true;
    }
    return false;
  };

  El.prototype.matches = function (selector) { return matchOne(this, selector); };
  El.prototype.closest = function (selector) {
    for (let p = this; p; p = p.parentElement) if (matchOne(p, selector)) return p;
    return null;
  };
  El.prototype.querySelectorAll = function (selector) {
    return all(this).filter((n) => n !== this && matchOne(n, selector));
  };
  El.prototype.querySelector = function (selector) {
    return this.querySelectorAll(selector)[0] || null;
  };
  document.querySelector = (selector) => document.body.querySelector(selector);

  return {
    fireDoc(type) { for (const fn of [...(docListeners.get(type) || [])]) fn({ type }); },
    restore() {
      El.prototype.querySelector = query;
      El.prototype.querySelectorAll = queries;
      El.prototype.closest = closest;
      El.prototype.matches = matches;
      El.prototype.normalize = normalize;
      El.prototype.replaceWith = replaceWith;
      El.prototype.setAttribute = setAttr;
      if (!textData) delete TextProto.data;
      TextProto.replaceWith = textReplaceWith;
      document.querySelector = docQuery;
      document.addEventListener = addDoc;
      document.removeEventListener = rmDoc;
    },
  };
}

test('openSettings coalesces syncHost reads into one batched render, hoists tool-drift/channels, and refreshes drift on tool toggle', async () => {
  const dom = installSelectors();
  let renderCount = 0;
  const probe = () => { renderCount++; return null; };
  settings.extendSettings(probe);

  const apiCounts = new Map();
  const host = new El('section');
  host.hidden = true;
  document.body.append(host);

  const hostReads = [];
  const origFetch = globalThis.fetch;
  globalThis.fetch = async (url, init = {}) => {
    const path = new URL(url, 'http://fixture.invalid').pathname;
    apiCounts.set(path, (apiCounts.get(path) || 0) + 1);
    const json = (data) => ({ ok: true, status: 200, headers: new Map(), json: async () => data, text: async () => JSON.stringify(data) });
    if (init.method === 'PUT' && path === '/api/browser/settings') {
      return json({ agentTools: false, agentTabLimit: 3, defaults: { agentTools: true, agentTabLimit: 3 } });
    }
    if (path === '/api/checkpoints/settings' || path === '/api/browser/settings' || path === '/api/phone/settings' ||
        path === '/api/ui/settings' || path === '/api/agents/continue/settings' || path === '/api/git/settings' ||
        path === '/api/agents/auto-manage/settings') {
      const data = path === '/api/checkpoints/settings' ? { auto: false, keep: 30, defaults: { auto: false, keep: 30 } }
        : path === '/api/browser/settings' ? { agentTools: true, agentTabLimit: 3, defaults: { agentTools: true, agentTabLimit: 3 } }
          : path === '/api/agents/continue/settings' ? { plan: false, planLimit: 3, errors: true, defaults: { plan: false, planLimit: 3, errors: true } }
            : path === '/api/git/settings' ? { fastForwardLocalMain: false, defaults: { fastForwardLocalMain: false } }
              : path === '/api/agents/auto-manage/settings' ? { enabled: true, defaults: { enabled: true } }
                : { agentTools: true, defaults: { agentTools: true } };
      return new Promise((resolve) => hostReads.push(() => resolve(json(data))));
    }
    if (path === '/api/agents/tool-drift') return json({ agents: [] });
    if (path === '/api/channels') return json({ channels: [] });
    return json({});
  };

  try {
    settings.initSettings(host);
    settings.openSettings('terminal');
    assert.equal(renderCount, 1, 'initial openSettings performs exactly 1 render');
    assert.equal(hostReads.length, 7, 'syncHost dispatches all 7 host setting reads');
    assert.equal(apiCounts.get('/api/agents/tool-drift') || 0, 1, 'toolDriftRow fetches once for both browser and phone rows');
    assert.equal(apiCounts.get('/api/channels') || 0, 1, 'phoneChannelRow fetches once on buildPage');
    assert.equal(apiCounts.get('/api/notify/targets') || 0, 0, 'hidden notify tab does not fetch notifyTargets');
    assert.equal(apiCounts.get('/api/notify/status') || 0, 0, 'hidden notify tab does not fetch notifyStatus');
    assert.equal(apiCounts.get('/api/digest/settings') || 0, 0, 'hidden notify tab does not fetch digestSettings');

    // Release all 7 host reads in the same tick: they must coalesce into ONE rAF render.
    for (const release of hostReads) release();
    await settle();
    assert.equal(renderCount, 2, '7 batched syncHost responses coalesce into 1 rAF render');
    assert.equal(apiCounts.get('/api/agents/tool-drift'), 1, 'hoisted toolDriftRow does not re-fetch on re-render');
    assert.equal(apiCounts.get('/api/channels'), 1, 'hoisted phoneChannelRow does not re-fetch on re-render');

    // Unbatched host-settings event still renders synchronously.
    bus.emit('host-settings');
    assert.equal(renderCount, 3, 'direct bus.emit(host-settings) renders synchronously');

    // Toggling browserAgentTools refreshes tool-drift on success while open.
    const beforeDrift = apiCounts.get('/api/agents/tool-drift');
    sw(host, 'browserAgentTools');
    await settle();
    assert.equal(apiCounts.get('/api/agents/tool-drift'), beforeDrift + 1, 'hostWrite refreshes tool-drift for browserAgentTools');
  } finally {
    globalThis.fetch = origFetch;
    settings.closeSettings({ focus: false });
    host.remove();
    dom.restore();
  }
});

test('closed settings skips host-settings renders, lazily decorates on settingCommands, caches DOM index, and invalidates on decorateRow/caps/indexLen', async () => {
  const dom = installSelectors();
  let host;
  try {
    host = await openPage('terminal');
    // Close settings and ensure host.hidden is true.
    settings.closeSettings({ focus: false });
    assert.equal(host.hidden, true);

    // Emit host-settings while closed: must not throw or render; sets hostDirty.
    const paletteWrap = new El('div');
    paletteWrap.className = 'palette';
    const paletteInput = new El('input');
    paletteInput.value = '>设置';
    let relistEvents = 0;
    paletteInput.addEventListener('input', () => { relistEvents++; });
    paletteWrap.append(paletteInput);
    document.body.append(paletteWrap);

    bus.emit('host-settings', { batch: true });
    bus.emit('host-settings', { batch: true });
    await settle();
    assert.equal(relistEvents, 1, 'multiple closed host-settings events schedule at most one palette relist');
    paletteWrap.remove();

    // First settingCommands populates cmdCache.
    const first = settings.settingCommands();
    assert.ok(first.length > 10, 'settingCommands returns indexed settings');

    // Second settingCommands hits cmdCache (zero querySelectorAll on page.content).
    const content = host.querySelector('.settings-content');
    let qsaCalls = 0;
    const origQsa = content.querySelectorAll;
    content.querySelectorAll = function (...args) { qsaCalls++; return origQsa.apply(this, args); };
    try {
      app.settings.autoResume = false;
      const second = settings.settingCommands();
      assert.equal(qsaCalls, 0, 'second settingCommands reuses cmdCache without DOM queries');
      const autoResumeCmd = second.find((c) => c.title.includes('出错后自动续跑'));
      assert.match(autoResumeCmd.title, /· 关$/, 'cached command reflects live app.settings value');

      app.settings.autoResume = true;
      const third = settings.settingCommands();
      assert.equal(qsaCalls, 0, 'still hits cache after state toggle');
      assert.match(third.find((c) => c.title.includes('出错后自动续跑')).title, /· 开$/);

      // hostState().errors is read dynamically on cache hit.
      hostState().errors.autoResume = 'offline';
      const fourth = settings.settingCommands();
      assert.equal(qsaCalls, 0);
      assert.match(fourth.find((c) => c.title.includes('出错后自动续跑')).title, /· 未能读取$/);
      delete hostState().errors.autoResume;

      // SETTINGS_INDEX length change invalidates cache.
      let dynHidden = false;
      const dynEntry = {
        cat: 'terminal', sel: '[data-key="nonexistent-key"]', label: '动态测试项', k: 'dyntest',
        hidden: () => dynHidden,
        why: () => '暂时不可用原因',
      };
      settings.SETTINGS_INDEX.push(dynEntry);
      try {
        const fifth = settings.settingCommands();
        assert.ok(qsaCalls > 0, 'SETTINGS_INDEX length change rebuilds cmdCache');
        assert.ok(fifth.some((c) => c.id === 'setting-off:动态测试项' && c.why === '暂时不可用原因'));
        qsaCalls = 0;
        dynHidden = true;
        const sixth = settings.settingCommands();
        assert.equal(qsaCalls, 0, 'dynamic hidden() evaluated without rebuilding cache');
        assert.ok(!sixth.some((c) => c.id === 'setting-off:动态测试项'));
      } finally {
        settings.SETTINGS_INDEX.pop();
      }
    } finally {
      content.querySelectorAll = origQsa;
    }

    // Reopen and verify single-row decorateRow invalidates cmdCache so 已改 keyword appears.
    settings.openSettings('terminal');
    await settle();
    const fontBefore = settings.settingCommands().find((c) => c.title.includes('终端字号'));
    assert.ok(fontBefore && !fontBefore.keywords.includes('已改'));
    number(host, 'termFont', 18);
    const fontAfter = settings.settingCommands().find((c) => c.title.includes('终端字号'));
    assert.ok(fontAfter.keywords.includes('已改'), 'decorateRow invalidates cmdCache so 已改 keyword is immediately visible');
    number(host, 'termFont', 14);

    // bus.on('caps') while open invalidates cmdCache.
    const openContent = host.querySelector('.settings-content');
    let openQsa = 0;
    const origOpenQsa = openContent.querySelectorAll;
    openContent.querySelectorAll = function (...args) { openQsa++; return origOpenQsa.apply(this, args); };
    try {
      settings.settingCommands();
      openQsa = 0;
      bus.emit('caps');
      settings.settingCommands();
      assert.ok(openQsa > 0, 'caps event while open invalidates cmdCache');
    } finally {
      openContent.querySelectorAll = origOpenQsa;
    }

    // Quiet build from settingCommands does not fetch tool-drift.
    settings.closeSettings({ focus: false });
    bus.emit('caps'); // marks stale = true while closed
    let driftFetches = 0;
    const prevFetch = globalThis.fetch;
    globalThis.fetch = async (url, init) => {
      if (String(url).includes('/api/agents/tool-drift')) driftFetches++;
      return prevFetch(url, init);
    };
    try {
      settings.settingCommands();
      await settle();
      assert.equal(driftFetches, 0, 'quiet buildPage does not fetch tool-drift');
    } finally {
      globalThis.fetch = prevFetch;
    }
  } finally {
    if (host) await closePage(host);
    dom.restore();
  }
});

test('settings search debounces input, clears immediately on empty, flushes on Enter, and cancels on Escape', async () => {
  const dom = installSelectors();
  let host;
  try {
    host = await openPage('terminal');
    const query = host.querySelector('.settings-search');
    const content = host.querySelector('.settings-content');
    assert.ok(query && content);

    // Mock getClientRects so firstControl() can find visible controls.
    const origRects = El.prototype.getClientRects;
    El.prototype.getClientRects = function () { return this.classList.contains('set-miss') ? [] : [{ width: 10, height: 10 }]; };
    try {
      // Non-empty input is debounced (not synchronous).
      query.value = '字号';
      emit(query, 'input', { isComposing: false });
      assert.equal(content.classList.contains('set-searching'), false, 'non-empty search is debounced');

      // Enter flushes synchronously before firstControl().
      emit(query, 'keydown', { key: 'Enter' });
      assert.equal(content.classList.contains('set-searching'), true, 'Enter flushes debounced search synchronously');

      // Empty input clears immediately and cancels any pending debounce.
      query.value = '行距';
      emit(query, 'input', { isComposing: false });
      query.value = '';
      emit(query, 'input', { isComposing: false });
      assert.equal(content.classList.contains('set-searching'), false, 'empty query clears immediately');
      await new Promise((r) => setTimeout(r, 90));
      assert.equal(content.classList.contains('set-searching'), false, 'cancelled debounce does not re-apply');

      // Escape cancels pending debounce and clears query.
      query.value = '字号';
      emit(query, 'input', { isComposing: false });
      emit(query, 'keydown', { key: 'Escape' });
      assert.equal(query.value, '');
      await new Promise((r) => setTimeout(r, 90));
      assert.equal(content.classList.contains('set-searching'), false, 'Escape cancels pending debounced search');
    } finally {
      El.prototype.getClientRects = origRects;
    }
  } finally {
    if (host) await closePage(host);
    dom.restore();
  }
});

test('settings-search unmark deduplicates parent.normalize() calls', () => {
  const dom = createDOM();
  const prevDoc = globalThis.document;
  const prevMO = globalThis.MutationObserver;
  globalThis.document = dom.document;
  globalThis.MutationObserver = class { observe() {} disconnect() {} takeRecords() { return []; } };
  try {
    const content = dom.document.createElement('div');
    const box = dom.document.createElement('div');
    const row = dom.document.createElement('div');
    row.className = 'set-row';
    const lbl = dom.document.createElement('div');
    lbl.className = 'lbl';
    lbl.append(dom.document.createTextNode('自动续跑和续跑次数'));
    row.append(lbl);
    box.append(row);
    content.append(box);
    const tab = dom.document.createElement('button');
    const status = dom.document.createElement('p');

    let normalizeCalls = 0;
    lbl.normalize = () => { normalizeCalls++; };
    // Provide replaceWith on nodes in overlay-dom if not already present.
    const origReplaceWith = dom.Node.prototype.replaceWith;
    if (!origReplaceWith) {
      dom.Node.prototype.replaceWith = function (...nodes) {
        const p = this.parentNode;
        if (!p) return;
        const idx = p.childNodes.indexOf(this);
        p.childNodes.splice(idx, 1);
        this.parentNode = null;
        for (let i = 0; i < nodes.length; i++) {
          const n = typeof nodes[i] === 'string' ? dom.document.createTextNode(nodes[i]) : nodes[i];
          if (n.tagName === '#FRAGMENT') {
            for (const c of [...n.childNodes]) {
              c.parentNode = p;
              p.childNodes.splice(idx + i, 0, c);
            }
          } else {
            n.parentNode = p;
            p.childNodes.splice(idx + i, 0, n);
          }
        }
      };
    }
    const origData = Object.getOwnPropertyDescriptor(dom.Node.prototype, 'data');
    if (!origData) {
      Object.defineProperty(dom.Node.prototype, 'data', {
        get() { return this._text ?? ''; },
        configurable: true,
      });
    }

    const search = createSettingsSearch({
      content,
      cats: () => [{ id: 'resume', label: '续跑', box, tab }],
      show: () => {},
      active: () => 'resume',
    }, status);

    search.set('续跑');
    assert.equal(lbl.querySelectorAll('mark.set-hit').length, 2, 'two <mark> hits created in the same parent');
    normalizeCalls = 0;
    search.set('');
    assert.equal(normalizeCalls, 1, 'unmark calls parent.normalize() once per unique parent');
  } finally {
    globalThis.document = prevDoc;
    globalThis.MutationObserver = prevMO;
  }
});

test('notifyout and digest defer fetches while hidden, avoid duplicate initial digest-refresh, and stay silent on visibilitychange after close', async () => {
  const dom = installSelectors();
  const host = new El('section');
  host.hidden = true;
  document.body.append(host);

  const counts = { targets: 0, status: 0, digestSettings: 0, timezone: 0 };
  const origFetch = globalThis.fetch;
  globalThis.fetch = async (url) => {
    const path = new URL(url, 'http://fixture.invalid').pathname;
    const json = (data) => ({ ok: true, status: 200, headers: new Map(), json: async () => data, text: async () => JSON.stringify(data) });
    if (path === '/api/notify/targets') { counts.targets++; return json({ publicUrl: '', targets: [] }); }
    if (path === '/api/notify/status') { counts.status++; return json({ targets: [] }); }
    if (path === '/api/digest/settings') { counts.digestSettings++; return json({ enabled: false, time: '19:00', targets: [] }); }
    if (path === '/api/timezone') { counts.timezone++; return json({ timezone: 'Asia/Shanghai', source: 'page' }); }
    if (path === '/api/checkpoints/settings') return json({ auto: false, keep: 30, defaults: { auto: false, keep: 30 } });
    if (path === '/api/browser/settings') return json({ agentTools: true, agentTabLimit: 3, defaults: { agentTools: true, agentTabLimit: 3 } });
    if (path === '/api/phone/settings' || path === '/api/ui/settings') return json({ agentTools: true, defaults: { agentTools: true } });
    if (path === '/api/agents/continue/settings') return json({ plan: false, planLimit: 3, errors: true, defaults: { plan: false, planLimit: 3, errors: true } });
    if (path === '/api/git/settings') return json({ fastForwardLocalMain: false, defaults: { fastForwardLocalMain: false } });
    if (path === '/api/agents/auto-manage/settings') return json({ enabled: true, defaults: { enabled: true } });
    return json({});
  };

  try {
    settings.initSettings(host);
    settings.openSettings('terminal');
    await settle();
    assert.deepEqual(counts, { targets: 0, status: 0, digestSettings: 0, timezone: 0 }, 'hidden notify tab performs 0 fetches');

    // Switch to notify tab: notifyout loads once (no duplicate digest-refresh), digest loads once.
    const notifyTab = host.querySelector('#settings-tab-notify');
    assert.ok(notifyTab);
    notifyTab.click();
    await settle();
    assert.equal(counts.targets, 2, '1 notifyTargets from notifyout + 1 from digestSettings (no duplicate digest-refresh)');
    assert.equal(counts.status, 1);
    assert.equal(counts.digestSettings, 1);
    assert.equal(counts.timezone, 1);

    // Switch back to terminal, dispatch digest-refresh while hidden -> defers until visible again.
    host.querySelector('#settings-tab-terminal').click();
    await settle();
    const dg = host.querySelector('.dg-settings');
    assert.ok(dg);
    dg.dispatchEvent(new Event('digest-refresh'));
    await settle();
    assert.equal(counts.digestSettings, 1, 'hidden digest-refresh marks dirty without fetching');

    notifyTab.click();
    await settle();
    assert.equal(counts.digestSettings, 2, 'returning to notify tab flushes dirty digest reload');

    // Close settings and fire visibilitychange -> ZERO network calls!
    settings.closeSettings({ focus: false });
    const beforeClose = { ...counts };
    document.visibilityState = 'visible';
    dom.fireDoc('visibilitychange');
    await settle();
    assert.deepEqual(counts, beforeClose, 'visibilitychange after closeSettings triggers 0 fetches');
  } finally {
    globalThis.fetch = origFetch;
    settings.closeSettings({ focus: false });
    host.remove();
    dom.restore();
  }
});

test('scheduledSection defers fetch until visible, consumes pendingDraft, and normalizes workspaceId before single replaceChildren', async () => {
  const dom = installSelectors();
  const { scheduledSection, scheduleDemoReplay } = await import('../../js/scheduled.js');
  const api = apiFor('self');
  const orig = {
    scheduledTasks: api.scheduledTasks,
    projects: api.projects,
    workspaces: api.workspaces,
    roles: api.roles,
    profiles: api.profiles,
    previewSchedule: api.previewSchedule,
  };
  let schedCalls = 0;
  api.scheduledTasks = async () => { schedCalls++; return { items: [], timezone: 'Asia/Shanghai' }; };
  api.projects = async () => [{ id: 'p1', name: 'P1', path: '/p1' }, { id: 'p2', name: 'P2', path: '/p2' }];
  api.workspaces = async () => [{ id: 'w1', projectId: 'p1', name: 'W1', path: '/p1/w1' }, { id: 'w2', projectId: 'p2', name: 'W2', path: '/p2/w2' }];
  api.roles = async () => ({ roles: [] });
  api.profiles = async () => [];
  api.previewSchedule = async () => ({ next: [] });

  const panel = new El('section');
  panel.hidden = true;
  const box = new El('div');
  panel.append(box);
  document.body.append(panel);

  try {
    scheduledSection(box);
    await settle();
    assert.equal(schedCalls, 0, 'hidden scheduled panel does not fetch');

    // Unhide and emit settings-category -> loads once.
    panel.hidden = false;
    bus.emit('settings-category', 'schedule');
    await settle();
    assert.equal(schedCalls, 1, 'visible scheduled panel fetches once');

    // Open editor via liveDraft (scheduleDemoReplay) while visible.
    const ok = scheduleDemoReplay('w1', { id: 'd12345678', name: 'Demo', steps: 2 });
    assert.equal(ok, true);
    const editor = box.querySelector('.sched-editor');
    assert.equal(editor.hidden, false, 'liveDraft opens editor when visible');

    // Switching project calls targetWs.replaceChildren once, not twice.
    const selects = all(editor).filter((el) => el.tagName === 'SELECT');
    const targetProject = selects.find((s) => s.getAttribute('aria-label') === '项目');
    const targetWs = selects.find((s) => s.getAttribute('aria-label') === '工作区');
    assert.ok(targetProject && targetWs);
    let replaceCount = 0;
    const origReplace = targetWs.replaceChildren;
    targetWs.replaceChildren = function (...args) { replaceCount++; return origReplace.apply(this, args); };
    targetProject.value = 'p2';
    emit(targetProject, 'change');
    assert.equal(replaceCount, 1, 'paintTargets normalizes workspaceId before a single targetWs.replaceChildren');
    await settle();
  } finally {
    Object.assign(api, orig);
    panel.remove();
    dom.restore();
  }
});

test('openDigest skips timezone for custom range, caches timezone across range switches, and retries after timezone failure', async () => {
  const tick = () => new Promise(setImmediate);
  async function loadDigestModule(tzImpl) {
    const dom = createDOM();
    const tzCalls = [];
    const digestCalls = [];
    let dialog;
    const context = vm.createContext({
      ...dom, console, Blob,
      URL: { createObjectURL: () => 'blob:0', revokeObjectURL: () => {} },
      navigator: { platform: 'Linux', clipboard: { writeText: async () => {} } },
      localStorage: dom.storage, setTimeout(fn) { fn(); return 0; }, clearTimeout() {},
    });
    const noop = () => {};
    const api = {
      timezone: async () => { tzCalls.push(1); return tzImpl(tzCalls.length); },
      digest: async (from, to) => {
        digestCalls.push({ from, to });
        return { from: `${from}T00:00:00+08:00`, to: `${to}T23:00:00+08:00`, timezone: 'Asia/Shanghai', markdown: '# ok', workspaces: [], merged: [], todos: [] };
      },
    };
    const stubs = {
      'api.js': { api, apiFor: () => api },
      'host-client.js': { activeHostID: () => 'self' },
      'host-storage.js': { storageSlot: (prefix, hostID) => `${prefix}.${hostID}` },
      'caps.js': { hasCap: () => false, CAP: {} },
      'commands.js': { register: noop },
      'ui.js': {
        modal(options) { dialog = options; dom.document.body.append(options.body); options.init?.({ box: options.body, close: noop }); },
        toast: noop, toastError: noop, promptDialog: noop,
      },
      'error-detail.js': { showError: (el, err, prefix) => { el.textContent = prefix + err.message; } },
      'state.js': { app: { workspaces: [] } },
      'sidebar-model.js': { taggedName: (row) => row.title || '' },
      'agent-answer.js': { answerable: () => false, openAnswer: noop },
      'clis.js': { cliIcon: () => null },
      'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
      'perf.js': { count: noop },
      'page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    };
    const modules = new Map();
    const load = (name) => {
      if (modules.has(name)) return modules.get(name);
      const values = stubs[name];
      const mod = values
        ? new vm.SyntheticModule(Object.keys(values), function () { for (const [k, v] of Object.entries(values)) this.setExport(k, v); }, { context, identifier: name })
        : new vm.SourceTextModule(fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8'), { context, identifier: name });
      modules.set(name, mod);
      return mod;
    };
    const entry = load('digest.js');
    await entry.link((name) => load(name.replace(/^\.\//, '')));
    await entry.evaluate();
    return {
      openDigest: entry.namespace.openDigest,
      tzCalls,
      digestCalls,
      getDialog: () => dialog,
      button: (label) => [...dialog.body.querySelectorAll('button')].find((el) => el.textContent === label),
    };
  }

  // Case 1: custom range skips timezone; switching ranges fetches timezone once and caches it.
  const m1 = await loadDigestModule(async () => ({ timezone: 'Asia/Shanghai' }));
  m1.openDigest({ range: 'custom', custom: { from: '2026-11-15', to: '2026-11-16', label: '昨天' } });
  await tick();
  assert.equal(m1.tzCalls.length, 0, 'custom range skips hostApi.timezone()');
  assert.deepEqual(m1.digestCalls[0], { from: '2026-11-15', to: '2026-11-16' });

  m1.button('今天').click();
  await tick();
  assert.equal(m1.tzCalls.length, 1, 'first non-custom range fetches timezone once');

  m1.button('昨天').click();
  await tick();
  m1.button('最近 7 天').click();
  await tick();
  assert.equal(m1.tzCalls.length, 1, 'subsequent range switches reuse cachedZone');
  assert.equal(m1.digestCalls.length, 4);

  // Case 2: timezone failure leaves cachedZone empty so retry fetches timezone again.
  const m2 = await loadDigestModule(async (attempt) => {
    if (attempt === 1) throw new Error('tz down');
    return { timezone: 'Asia/Shanghai' };
  });
  m2.openDigest({ range: 'today' });
  await tick();
  assert.equal(m2.tzCalls.length, 1);
  assert.equal(m2.digestCalls.length, 0);
  m2.button('重试').click();
  await tick();
  assert.equal(m2.tzCalls.length, 2, 'retry after timezone error calls timezone() again');
  assert.equal(m2.digestCalls.length, 1);
});

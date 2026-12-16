// ⌘P Quick Open: pick a file of the current context and open it in an Argo
// file tab, at a path:line when one is typed. Orca's QuickOpen shape: fuzzy
// over the bounded file list loomd reports, recently opened files first.
// The list is fetched once per root and cached; typing never goes to the
// network. Ranking rules live in quick-open-model.js.
import { h, icon, highlight, bus } from './util.js';
import { app } from './state.js';
import { activeHostID } from './host-client.js';
import { apiFor } from './api.js';
import { contextRoots } from './contexts.js';
import { openFileView } from './file-view.js';
import { modal, toast } from './ui.js';
import { fuzzy } from './fuzzy.js';
import { rankFiles, readRecent, normalizeRoots, entryOfSorted, parseQuery, QUICK_LIMIT } from './quick-open-model.js';
import { fileApiErrorMessage } from './file-api-error.js';
import { DEFAULT_PERFORMANCE_MODE, performanceProfile } from './performance-model.js';

export const LIST_TTL = performanceProfile(DEFAULT_PERFORMANCE_MODE).quickOpen.listTtlMs;
export const CACHE_MAX = performanceProfile(DEFAULT_PERFORMANCE_MODE).quickOpen.cacheMax;
export const quickOpenLimits = (mode = app.settings?.performanceMode) => performanceProfile(mode).quickOpen;
const cache = new Map(); // `${host}|${ws}|${root}` → {at, items, truncated}
const inflight = new Map(); // key → {promise, signal}; an aborted walk is never reused
let current = null;

export const quickOpenAvailable = () => !!app.ws && !!app.ui.ctx && (contextRoots(app.ws, app.ui.ctx) || []).length > 0;

const cacheKey = (host, ws, root) => `${host}|${ws}|${root}`;

function evictOldest(limit) {
  while (cache.size > limit) {
    let oldestKey = '', oldest = Infinity;
    for (const [k, v] of cache) if (v.at < oldest) { oldest = v.at; oldestKey = k; }
    if (!oldestKey) break;
    cache.delete(oldestKey);
  }
}

export function pruneQuickOpenCache(now = Date.now()) {
  const { listTtlMs, cacheMax } = quickOpenLimits();
  for (const [k, v] of cache) {
    if (now - v.at >= listTtlMs) cache.delete(k);
  }
  evictOldest(cacheMax);
}
bus.on('performance-mode', () => pruneQuickOpenCache());
bus.on('settings', () => pruneQuickOpenCache());

function remember(key, entry) {
  const { cacheMax } = quickOpenLimits();
  if (!cache.has(key) && cache.size >= cacheMax) {
    evictOldest(Math.max(0, cacheMax - 1));
  }
  cache.set(key, entry);
}

function fetchRoot(host, ws, root, { refresh = false, signal } = {}) {
  const key = cacheKey(host, ws, root);
  const hit = cache.get(key);
  const { listTtlMs } = quickOpenLimits();
  if (!refresh && hit && Date.now() - hit.at < listTtlMs) return Promise.resolve(hit);
  const pending = inflight.get(key);
  if (pending && !pending.signal?.aborted) return pending.promise;
  const read = { signal, promise: null };
  read.promise = apiFor(host).fileQuickList(ws, root, { refresh, signal })
    .then((v) => {
      const entry = { at: Date.now(), items: Array.isArray(v?.items) ? v.items : [], truncated: !!v?.truncated };
      // A retired answer neither populates the cache nor retires its successor.
      if (!signal?.aborted && inflight.get(key) === read) remember(key, entry);
      return entry;
    })
    .finally(() => { if (inflight.get(key) === read) inflight.delete(key); });
  inflight.set(key, read);
  return read.promise;
}

function entriesForRoot(hit, sortedRoots, sortedPrefixes, rootsKey) {
  if (hit.compiled && hit.compiled.rootsKey === rootsKey) return hit.compiled.list;
  const list = [];
  for (const it of hit.items) {
    if (!it?.path) continue;
    const e = entryOfSorted(it.path, sortedRoots, sortedPrefixes);
    if (e.root) list.push(e);
  }
  hit.compiled = { rootsKey, list };
  return list;
}

export function openQuickOpen() {
  if (!quickOpenAvailable()) { toast('先打开一个有文件夹的工作区', 'warn'); return false; }
  if (current) { current.refresh(); return true; }
  const host = activeHostID(), ws = app.wsId, ctx = app.ui.ctx, roots = contextRoots(app.ws, ctx) || [];
  const sortedRoots = normalizeRoots(roots);
  const sortedPrefixes = sortedRoots.map((r) => r + '/');
  const rootsKey = sortedRoots.join('\0');
  const recent = readRecent(host, ws);
  const abort = new AbortController();
  let sel = 0, rows = [], loading = 0, errors = [];
  let rowEls = [], markedSel = -1, renderScheduled = false, renderDirty = false;
  let ctl = null, closed = false;

  const input = h('input', { type: 'text', role: 'combobox', 'aria-expanded': 'true', 'aria-controls': 'qo-list',
    'aria-autocomplete': 'list', 'aria-label': '快速打开文件', spellcheck: 'false', placeholder: '输入文件名或路径，可加 :行号:列号' });
  const list = h('ul.qo-list', { id: 'qo-list', role: 'listbox', 'aria-label': '文件' });
  const foot = h('div.qo-foot', { role: 'status' });
  const body = h('div.qo', h('div.qo-search', icon('search'), input), list, foot);

  // entries is the union of the cached root lists plus the recent paths of
  // this context; a path in two roots keeps its deepest root (entryOfSorted).
  // It is rebuilt only when a list arrives, not on every keystroke.
  let entryCache = null;
  function entries() {
    if (entryCache) return entryCache;
    const complete = roots.every((r) => {
      const hit = cache.get(cacheKey(host, ws, r));
      return !!hit && !hit.truncated;
    });
    if (roots.length === 1 && complete) {
      const hit = cache.get(cacheKey(host, ws, roots[0]));
      entryCache = entriesForRoot(hit, sortedRoots, sortedPrefixes, rootsKey);
      return entryCache;
    }
    const map = new Map();
    for (const root of roots) {
      const hit = cache.get(cacheKey(host, ws, root));
      if (!hit) continue;
      for (const e of entriesForRoot(hit, sortedRoots, sortedPrefixes, rootsKey)) map.set(e.path, e);
    }
    // Recent files show before every root is completely listed (including when
    // a root hit the file cap and was truncated); once every root is listed in
    // full, one that is gone (an Agent deleted it) is dropped.
    if (!complete) {
      for (const path of recent) {
        if (map.has(path)) continue;
        const e = entryOfSorted(path, sortedRoots, sortedPrefixes);
        if (e.root) map.set(path, e);
      }
    }
    entryCache = [...map.values()];
    return entryCache;
  }

  function scheduleRender() {
    renderDirty = true;
    if (renderScheduled || closed) return;
    renderScheduled = true;
    Promise.resolve().then(() => {
      renderScheduled = false;
      if (!closed && renderDirty) render();
    });
  }

  function hint(res) {
    if (loading) {
      foot.replaceChildren(h('span.qo-count', '正在读取文件…'), h('span.qo-keys', '↑↓ 选择 · ↵ 打开 · Esc 关闭'));
      return;
    }
    const more = res.total > res.items.length ? ` · 显示前 ${res.items.length} 个，继续输入缩小范围` : '';
    const trunc = roots.some((r) => cache.get(cacheKey(host, ws, r))?.truncated) ? ' · 文件太多，只列出了前 2 万个' : '';
    const line = res.line ? ` · ↵ 在第 ${res.line} 行${res.column ? `第 ${res.column} 列` : ''}打开` : '';
    const err = errors.length ? ` · ${errors[0]}` : '';
    foot.replaceChildren(h('span.qo-count', `${res.total} 个文件${more}${trunc}${line}${err}`),
      h('span.qo-keys', '↑↓ 选择 · ↵ 打开 · Esc 关闭'));
  }

  function mark() {
    if (markedSel !== sel && markedSel >= 0 && rowEls[markedSel]) {
      rowEls[markedSel].setAttribute('aria-selected', 'false');
    }
    const el = rowEls[sel];
    if (el) {
      if (markedSel !== sel) el.setAttribute('aria-selected', 'true');
      markedSel = sel;
      input.setAttribute('aria-activedescendant', el.id);
      el.scrollIntoView({ block: 'nearest' });
    } else {
      markedSel = -1;
    }
  }

  function render() {
    renderDirty = false;
    if (closed) return;
    const res = rankFiles(input.value, entries(), { recent, limit: QUICK_LIMIT });
    rows = res.items;
    if (sel >= rows.length) sel = Math.max(0, rows.length - 1);
    if (!rows.length) {
      list.replaceChildren(h('li.qo-none', { role: 'presentation' }, loading ? '正在读取文件…' : input.value.trim() ? '没有匹配的文件' : '还没有文件'));
      rowEls = [];
      markedSel = -1;
      input.removeAttribute('aria-activedescendant');
    } else {
      const nodes = [];
      const nextRowEls = [];
      let group = null;
      for (let i = 0; i < rows.length; i++) {
        const it = rows[i];
        const g = it.recent ? '最近打开' : (res.q ? null : '文件');
        if (g && g !== group) nodes.push(h('li.qo-group', { role: 'presentation' }, g));
        group = g || null;
        const dir = it.rel.slice(0, Math.max(0, it.rel.length - it.name.length)).replace(/\/$/, '');
        const namePos = res.q ? (fuzzy(res.q, it.name)?.pos || []) : [];
        const rowEl = h('li.qo-row', { role: 'option', id: 'qo-' + i, 'aria-selected': String(i === sel), 'aria-label': it.rel,
          title: it.path, onmousemove: () => { if (sel !== i) { sel = i; mark(); } }, onclick: () => choose(it) },
        icon('file'), h('span.qo-name', highlight(it.name, namePos)), dir ? h('span.qo-dir', dir) : null,
        it.recent ? h('span.qo-badge', '最近') : null);
        nodes.push(rowEl);
        nextRowEls.push(rowEl);
      }
      list.replaceChildren(...nodes);
      rowEls = nextRowEls;
      markedSel = sel;
    }
    hint(res);
    mark();
  }

  function choose(it) {
    const { line, column } = parseQuery(input.value);
    const file = { ws, ctx, path: it.path, line, column, hostID: host, terminal: '' };
    ctl?.close(null);
    openFileView(file);
  }

  function ensure({ refresh = false } = {}) {
    const now = Date.now();
    const { listTtlMs } = quickOpenLimits();
    for (const root of roots) {
      const hit = cache.get(cacheKey(host, ws, root));
      if (!refresh && hit && now - hit.at < listTtlMs) continue;
      loading++;
      fetchRoot(host, ws, root, { refresh, signal: abort.signal })
        .catch((e) => { if (e?.name !== 'AbortError') errors.push(`部分文件夹读取失败：${fileApiErrorMessage(e, host)}`); })
        .finally(() => { loading--; entryCache = null; scheduleRender(); });
    }
    render();
  }

  const picker = { refresh() { ensure({ refresh: true }); } };
  current = picker;
  input.addEventListener('input', () => { sel = 0; render(); });
  input.addEventListener('keydown', (e) => {
    if (e.defaultPrevented || e.isComposing || e.keyCode === 229) return;
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault();
      const d = e.key === 'ArrowDown' ? 1 : -1;
      if (rows.length) { sel = (sel + d + rows.length) % rows.length; mark(); }
    } else if (e.key === 'PageDown' || e.key === 'PageUp') {
      e.preventDefault();
      const d = e.key === 'PageDown' ? 10 : -10;
      if (rows.length) { sel = Math.max(0, Math.min(rows.length - 1, sel + d)); mark(); }
    } else if (e.key === 'Enter') {
      if (rows[sel]) { e.preventDefault(); choose(rows[sel]); }
    }
  });
  // Forced redraws can repeat the current context; only a real scope move
  // retires the picker and the host/workspace/ctx captured by its rows.
  const scopeChanged = () => {
    if (host !== activeHostID() || ws !== app.wsId || ctx !== app.ui.ctx) ctl?.close(null, { restoreFocus: !!ctl?.box.contains(document.activeElement) });
  };
  const offScope = ['host', 'workspace', 'context'].map((event) => bus.on(event, scopeChanged));
  modal({ title: '快速打开文件', body, init: (c) => {
    ctl = c;
    c.box.classList.add('quick-open-dialog');
    input.focus();
  } }).then(() => {
    closed = true;
    for (const off of offScope) off();
    abort.abort();
    if (current === picker) current = null;
  });
  ensure();
  return true;
}

// Quick Open ranks bounded file lists locally, including optional line and
// column targets. Typing never sends a request.
import { h, icon, highlight, bus, fileRootLabels } from './util.js';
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
const cache = new Map(); // `${host}|${ws}|${root}` → {at, items, etag, truncated, compiled}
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

function fetchRoot(host, ws, root, hit, refresh, signal) {
  return apiFor(host).fileQuickList(ws, root, { refresh, signal, conditional: { etag: hit?.etag } })
    .then(({ data, etag, notModified }) => {
      if (signal.aborted) return;
      // Retain the compiled search index as well as the list across a 304.
      const entry = notModified ? hit : { items: data.items, truncated: !!data.truncated, etag };
      entry.at = Date.now();
      remember(cacheKey(host, ws, root), entry);
      return entry;
    });
}
bus.on('hosts-removed', (ids) => {
  for (const id of ids || []) {
    const p = id + '|';
    for (const k of cache.keys()) if (k.startsWith(p)) cache.delete(k);
  }
});
bus.on('workspace-deleted', ({ hostID, wsID } = {}) => {
  if (!wsID) return;
  const p = `${hostID || activeHostID()}|${wsID}|`;
  for (const k of cache.keys()) if (k.startsWith(p)) cache.delete(k);
});
if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
  window.addEventListener('loom:native', (e) => {
    if (e.detail?.type !== 'memoryPressure') return;
    const level = e.detail.level;
    if (level === 'warning' || level === 'critical') {
      pruneQuickOpenCache();
      if (level === 'critical') for (const v of cache.values()) delete v.compiled;
    }
  });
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
  const host = activeHostID(), ws = app.wsId, ctx = app.ui.ctx;
  const roots = [...new Set(contextRoots(app.ws, ctx))];
  const labels = roots.length > 1 ? fileRootLabels(roots, app.ws.roots) : null;
  const sortedRoots = normalizeRoots(roots);
  const sortedPrefixes = sortedRoots.map((r) => r + '/');
  const rootsKey = sortedRoots.join('\0');
  const recent = readRecent(host, ws);
  pruneQuickOpenCache();
  // A picker may span more roots than the global cache can retain.
  const lists = new Map(roots.map(root => [root, cache.get(cacheKey(host, ws, root))]));
  let abort, forcing = false;
  let sel = 0, rows = [], loading = 0, errors = [];
  let rowEls = [], markedSel = -1, renderScheduled = false, renderDirty = false;
  let ctl = null, closed = false;

  const input = h('input', { type: 'text', role: 'combobox', 'aria-expanded': 'true', 'aria-controls': 'qo-list',
    'aria-autocomplete': 'list', 'aria-label': '快速打开文件', spellcheck: 'false', placeholder: '输入文件名或路径，可加 :行号:列号' });
  const list = h('ul.qo-list', { id: 'qo-list', role: 'listbox', 'aria-label': '文件' });
  const count = h('span.qo-count', { role: 'status' });
  const reload = h('button.qo-reload', {
    type: 'button', title: '重新扫描当前工作区的文件', onclick: () => { ensure(true); input.focus(); },
  }, '刷新');
  const foot = h('div.qo-foot', count, h('span.qo-keys', '↑↓ 选择 · ↵ 打开 · Esc 关闭'), reload);
  const body = h('div.qo', h('div.qo-search', icon('search'), input), list, foot);

  // entries is the union of the cached root lists plus the recent paths of
  // this context; a path in two roots keeps its deepest root (entryOfSorted).
  // It is rebuilt only when a list arrives, not on every keystroke.
  let entryCache = null;
  function entries() {
    if (entryCache) return entryCache;
    const complete = roots.every((r) => {
      const hit = lists.get(r);
      return !!hit && !hit.truncated;
    });
    if (roots.length === 1 && complete) {
      const hit = lists.get(roots[0]);
      entryCache = entriesForRoot(hit, sortedRoots, sortedPrefixes, rootsKey);
      return entryCache;
    }
    const map = new Map();
    for (const root of roots) {
      const hit = lists.get(root);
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
    reload.disabled = forcing && loading > 0;
    if (loading) {
      count.textContent = forcing ? '正在刷新文件…' : '正在读取文件…';
      return;
    }
    const more = res.total > res.items.length ? ` · 显示前 ${res.items.length} 个，继续输入缩小范围` : '';
    const trunc = roots.some((r) => lists.get(r)?.truncated) ? ' · 文件太多，只列出了前 2 万个' : '';
    const line = res.line ? ` · ↵ 在第 ${res.line} 行${res.column ? `第 ${res.column} 列` : ''}打开` : '';
    const err = errors.length ? ` · ${errors[0]}` : '';
    count.textContent = `${res.total} 个文件${more}${trunc}${line}${err}`;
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

  let lastResult;
  function render() {
    renderDirty = false;
    if (closed) return;
    // A conditional refresh need not rerank thousands of paths or replace a
    // keyboard-selected row while only the footer changes.
    if (entryCache && rows.length && lastResult.query === input.value) {
      hint(lastResult);
      return;
    }
    const previousPath = lastResult?.query === input.value && rows[sel]?.path;
    const res = rankFiles(input.value, entries(), { recent, limit: QUICK_LIMIT });
    lastResult = { query: input.value, ...res };
    rows = res.items;
    if (previousPath) {
      const index = rows.findIndex(row => row.path === previousPath);
      if (index >= 0) sel = index;
    }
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
        const path = labels ? labels.get(it.root) + '/' + it.rel : it.rel;
        const dir = path.slice(0, Math.max(0, path.length - it.name.length)).replace(/\/$/, '');
        const namePos = res.q ? (fuzzy(res.q, it.name)?.pos || []) : [];
        const rowEl = h('li.qo-row', { role: 'option', id: 'qo-' + i, 'aria-selected': String(i === sel), 'aria-label': path,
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

  function ensure(refresh = false) {
    // Only one picker is active. One signal owns all its reads, including
    // completion and error handling when a refresh overtakes the first open.
    if (loading && forcing) return;
    abort?.abort();
    abort = new AbortController();
    const { signal } = abort;
    forcing = refresh;
    loading = 0;
    errors = [];
    const now = Date.now();
    const { listTtlMs } = quickOpenLimits();
    for (const root of roots) {
      const hit = lists.get(root);
      if (!refresh && hit && now - hit.at < listTtlMs) continue;
      loading++;
      fetchRoot(host, ws, root, hit, refresh, signal)
        .then(entry => {
          if (!signal.aborted && entry !== hit) {
            lists.set(root, entry);
            entryCache = null;
          }
        })
        .catch(e => { if (!signal.aborted) errors.push(`部分文件夹读取失败：${fileApiErrorMessage(e, host)}`); })
        .finally(() => { if (!signal.aborted) { loading--; scheduleRender(); } });
    }
    render();
  }

  const picker = { refresh() { ensure(true); } };
  current = picker;
  input.addEventListener('input', () => { if (lastResult?.query !== input.value) sel = 0; render(); });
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
    if (host !== activeHostID() || ws !== app.wsId || ctx !== app.ui.ctx
      || normalizeRoots(contextRoots(app.ws, ctx)).join('\0') !== rootsKey) {
      ctl?.close(null, { restoreFocus: !!ctl?.box.contains(document.activeElement) });
    }
  };
  const offScope = ['host', 'workspace', 'context', 'workspace-updated'].map((event) => bus.on(event, scopeChanged));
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

import { h, icon, bus, fileRootLabels, debounce, morph, memoChildren } from './util.js';
import { app, ctxUi, saveSettings, saveUi } from './state.js';
import { activeHostID } from './host-client.js';
import { apiFor } from './api.js';
import { containingRoot, contextRoots, launchRoot } from './contexts.js';
import { openFileView } from './file-view.js';
import { openPathMenu } from './path-menu.js';
import { fileApiErrorMessage } from './file-api-error.js';
import { createImeGuard, bindImeGuard } from './ime.js';

// A drawer in a small window is transient. Resizing or dismissing it must
// not change the panel chosen for a full workspace.
let drawer;
export const rightPanel = () => drawer ?? (app.settings.rightPanel === 'editor' ? 'files'
  : app.settings.rightPanel || (app.settings.workspaceMode === 'session' ? 'none' : 'files'));
export function usePanelDrawer(compact) {
  drawer = compact ? 'none' : undefined;
  bus.emit('right-panel', rightPanel());
}
export function setRightPanel(mode) {
  if (drawer !== undefined) drawer = mode;
  else { app.settings.rightPanel = mode; saveSettings(); }
  bus.emit('right-panel', mode);
}

let el, rootSelect, search, list, hint, nameBtn, contentBtn;
let root = '', scope = '', mode = 'name', selected = '', generation = 0, directoryEpoch = 0, paintSeq = 0, lastRootsKey = null, ctl = null, refreshNeeded = false, rootRefreshNeeded = false;
const directories = new Map(), expanded = new Set(), loading = new Map();
function chooseRoot(path) {
  root = path;
  rootSelect.value = root;
  rootSelect.title = root;
  // File navigation must not change where the next terminal starts.
  if (contextRoots(app.ws, app.ui.ctx).length > 1) {
    const context = ctxUi(app.ui.ctx);
    if (context.filesRoot !== path) { context.filesRoot = path; saveUi(); }
  }
  reset();
}
const file = (entry) => ({ ...entry, ws: app.wsId, ctx: app.ui.ctx, hostID: activeHostID() });

export function initFileExplorer(node) {
  el = node;
  lastRootsKey = null;
  const searchIme = createImeGuard();
  const searchLater = debounce((seq) => { if (seq === generation) refreshFiles(); }, 200);
  rootSelect = h('select.files-root', { 'aria-label': '文件搜索范围', onchange: () => { chooseRoot(rootSelect.value); refreshFiles(); } });
  search = h('input.text.files-search', { type: 'search', placeholder: '查找文件…', 'aria-label': '查找工作区文件', spellcheck: 'false', oninput: () => {
    // Retire the old intent at input time; only launching its replacement waits.
    const seq = ++generation; ctl?.abort(); ctl = null; refreshNeeded = true; hint.textContent = '';
    list.replaceChildren();
    if (!search.value.trim()) refreshFiles();
    else { list.append(h('div.files-message', '搜索中…')); searchLater(seq); }
  },
    onkeydown: (e) => {
      if (searchIme.ownsKeyDown(e)) { if (e.key === 'Escape') e.stopPropagation?.(); return; }
      if (e.key === 'Escape' && search.value) { e.stopPropagation?.(); search.value = ''; refreshFiles(); }
      if (e.key === 'ArrowDown') { e.preventDefault(); list.querySelector('[role=treeitem],.files-hit')?.focus(); }
    } });
  bindImeGuard(search, searchIme);
  nameBtn = h('button', { type: 'button', 'aria-pressed': 'true', onclick: () => chooseMode('name') }, '名称');
  contentBtn = h('button', { type: 'button', 'aria-pressed': 'false', onclick: () => chooseMode('content') }, '内容');
  hint = h('div.files-hint', { role: 'status' });
  list = h('div.files-list', { role: 'tree', 'aria-label': '工作区文件' });
  list.addEventListener('keydown', (e) => {
    const row = e.target.closest('[role=treeitem],.files-hit'); if (!row) return;
    const rows = [...list.querySelectorAll('[role=treeitem],.files-hit')], i = rows.indexOf(row);
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') { e.preventDefault(); rows[Math.min(rows.length - 1, Math.max(0, i + (e.key === 'ArrowDown' ? 1 : -1)))]?.focus(); }
    if ((e.key === 'ArrowRight' && row.getAttribute('aria-expanded') === 'false') || (e.key === 'ArrowLeft' && row.getAttribute('aria-expanded') === 'true')) { e.preventDefault(); row.click(); }
  });
  el.append(
    h('div.files-root-row', rootSelect,
      h('button.icon-btn', { type: 'button', title: '折叠全部文件夹', 'aria-label': '折叠全部文件夹', onclick: () => { expanded.clear(); paintTree(); } }, icon('collapse')),
      h('button.icon-btn', { type: 'button', title: '刷新文件列表', 'aria-label': '刷新文件列表', onclick: () => { const tree = !search.value.trim(); reset(tree); refreshFiles(tree); } }, icon('refresh'))),
    h('div.files-search-row', search), h('div.files-mode.seg', { role: 'group', 'aria-label': '文件搜索方式' }, nameBtn, contentBtn), hint, list);
  // Layout/resize changes only place the panel. Data reads follow explicit
  // navigation or panel changes, after the terminal list's critical read.
  bus.on('right-panel', renderFiles); bus.on('settings-external', renderFiles);
  bus.on('host', () => { root = ''; reset(); });
  bus.on('workspace', renderFiles); bus.on('context', renderFiles); bus.on('workspace-updated', renderFiles);
  bus.on('file-selected', (f) => {
    if (f.ws !== app.wsId || f.hostID && f.hostID !== activeHostID() || f.ctx && f.ctx !== app.ui.ctx || selected === f.path) return;
    const repository = containingRoot(contextRoots(app.ws, app.ui.ctx), f.path);
    if (repository && repository !== root && !search.value.trim()) {
      chooseRoot(repository);
      if (rightPanel() === 'files') refreshFiles();
    }
    selected = f.path;
    // A selection changes no directory entry. Keep the pressed row and its
    // scroll position: rebuilding the tree between two clicks could move a
    // different file under the second click, especially in WebKit.
    for (const row of list.querySelectorAll('.files-row[aria-selected="true"]')) row.setAttribute('aria-selected', 'false');
    list.querySelector(`.files-row[data-path="${CSS.escape(selected)}"]`)?.setAttribute('aria-selected', 'true');
  });
  bus.on('files-reveal', async (file = {}) => {
    const { path } = file;
    // A menu may outlive its source scope. Never route its captured path to
    // the replacement host/workspace/context; callers without identity keep
    // the original current-scope behavior.
    if (path && ((file.hostID && file.hostID !== activeHostID()) || (file.ws && file.ws !== app.wsId) || (file.ctx && file.ctx !== app.ui.ctx))) return;
    if (rightPanel() !== 'files') setRightPanel('files');
    if (!path) return;
    const targetRoot = containingRoot(contextRoots(app.ws, app.ui.ctx), path);
    if (!targetRoot) { hint.textContent = '请先切换到这个文件夹所在的仓库'; return; }
    search.value = ''; chooseRoot(targetRoot);
    selected = path;
    const focus = file.focus && document.activeElement;
    const epoch = directoryEpoch;
    await readDirectory(root, scope, false, false);
    const parts = path.slice(root.length).split('/').filter(Boolean);
    let current = root;
    for (const part of parts) {
      if (epoch !== directoryEpoch) return;
      if (selected !== path) break;
      const child = current.replace(/\/$/, '') + '/' + part;
      if (child === path && !directories.get(current)?.items.some(entry => entry.path === child && entry.dir)) break;
      current = child;
      expanded.add(current);
      await readDirectory(current, scope, false, false);
    }
    if (epoch !== directoryEpoch || rightPanel() !== 'files' || search.value.trim()) return;
    refreshNeeded = false;
    paintTree();
    if (selected !== path) return;
    const row = list.querySelector(`[data-path="${CSS.escape(path)}"]`);
    row?.scrollIntoView({ block: 'nearest' });
    if (focus && document.activeElement === focus) (row || search).focus({ preventScroll: true });
  });
}

function abortDirectoryReads() {
  for (const c of loading.values()) c.abort();
  loading.clear();
}
function reset(preserveRoot = false) {
  const cached = preserveRoot ? directories.get(root) : null;
  generation++; directoryEpoch++; rootRefreshNeeded = false; ctl?.abort(); ctl = null; abortDirectoryReads(); directories.clear(); expanded.clear();
  if (cached && !cached.error) directories.set(root, cached);
  refreshNeeded = true;
  const nextScope = `${activeHostID()}|${app.wsId}|${app.ui.ctx}|${root}`;
  if (nextScope !== scope) selected = '';
  scope = nextScope;
  list.replaceChildren(); hint.textContent = '';
}
function chooseMode(next) { mode = next; nameBtn.setAttribute('aria-pressed', String(mode === 'name')); contentBtn.setAttribute('aria-pressed', String(mode === 'content')); search.placeholder = mode === 'name' ? '查找文件…' : '搜索文件内容…'; refreshFiles(); }
export function focusTree() {
  setRightPanel('files');
  const active = list?.querySelector('.files-row[aria-selected="true"]');
  if (!active && selected && containingRoot(contextRoots(app.ws, app.ui.ctx), selected)) {
    bus.emit('files-reveal', { path: selected, focus: true });
    return;
  }
  if (search.value.trim()) { search.value = ''; refreshFiles(); }
  (active || list.querySelector('[role=treeitem]') || search).focus();
}
export function focusFileSearch(next = 'name') {
  setRightPanel('files');
  if (mode !== next) chooseMode(next);
  search?.focus();
  search?.select();
}
export function renderFiles() {
  if (!el) return;
  const roots = contextRoots(app.ws, app.ui.ctx) || [];
  const context = app.ui.contexts?.[app.ui.ctx];
  root = roots.length > 1 ? launchRoot(app.ws, app.ui.ctx, context?.filesRoot || context?.lastRoot) : roots[0] || '';
  const nextScope = `${activeHostID()}|${app.wsId}|${app.ui.ctx}|${root}`;
  // Navigation retires the previous scope even while another panel is shown.
  if (nextScope !== scope) reset();
  if (rightPanel() !== 'files') {
    // Retire unfinished reads; completed rows and directory caches stay.
    if (ctl) { generation++; ctl.abort(); ctl = null; refreshNeeded = true; }
    if (loading.size) { directoryEpoch++; abortDirectoryReads(); if (!search.value.trim()) refreshNeeded = true; }
    return;
  }
  const rootsKey = roots.join('\0');
  if (rootsKey !== lastRootsKey) {
    lastRootsKey = rootsKey;
    const names = fileRootLabels(roots, app.ws?.roots);
    rootSelect.replaceChildren(...roots.map(path => h('option', { value: path, title: path }, names.get(path))));
  }
  if (rootSelect.value !== root) rootSelect.value = root;
  if (rootSelect.title !== root) rootSelect.title = root;
  if (refreshNeeded) refreshFiles();
}
async function readDirectory(path, scopeAt = scope, reload = false, paint = true) {
  if (rightPanel() !== 'files' || loading.has(path) || !reload && directories.has(path)) return;
  const epoch = directoryEpoch, c = new AbortController();
  loading.set(path, c);
  try {
    const v = await apiFor(activeHostID()).fileTree(app.wsId, path, c.signal);
    if (scopeAt !== scope || epoch !== directoryEpoch) return;
    directories.set(path, v); if (v.truncated && !search.value.trim()) hint.textContent = '文件较多，当前文件夹仅列出前 2000 项；可按名称查找。';
  } catch (e) {
    if (scopeAt === scope && epoch === directoryEpoch) {
      if (reload && directories.has(path)) {
        if (!search.value.trim()) hint.textContent = '刷新失败：' + fileApiErrorMessage(e, activeHostID());
      } else directories.set(path, { error: fileApiErrorMessage(e, activeHostID()), items: [] });
    }
  }
  finally {
    if (scopeAt === scope && epoch === directoryEpoch) {
      loading.delete(path);
      if (path === root) rootRefreshNeeded = false;
      if (paint && !search.value.trim()) paintTree();
    }
  }
}
function paintTree() {
  if (!el || rightPanel() !== 'files' || search.value.trim()) return;
  const active = list.contains(document.activeElement) ? document.activeElement : null;
  const focusPath = active?.closest('.files-row')?.dataset.path || '';
  const focusRetry = active?.closest('.files-retry')?.dataset.retry || '';
  const canMorph = typeof list.insertBefore === 'function' && 'attributes' in list;
  const wasTree = list.getAttribute('role') === 'tree';
  list.setAttribute('role', 'tree');
  if (!root) { list.replaceChildren(); hint.textContent = '选择工作目录后浏览文件'; return; }
  const useMorph = canMorph && wasTree && list.childNodes.length > 0;
  let existing = null;
  if (useMorph) {
    existing = new Map();
    for (const child of list.childNodes) if (child._key !== undefined) existing.set(child._key, child);
  }
  const seq = ++paintSeq, epoch = directoryEpoch, scopeAt = scope;
  const rows = [];
  const appendError = (path, error, level) => {
    const retry = h('button.files-row.files-retry', { key: `retry:${seq}:${path}`, type: 'button', role: 'treeitem', 'aria-level': String(level + 1), 'aria-label': '重试读取文件夹 ' + path,
      style: { paddingLeft: (10 + level * 16) + 'px' }, dataset: { retry: path },
      onclick: () => {
        if (scopeAt !== scope || epoch !== directoryEpoch || rightPanel() !== 'files' || search.value.trim() || !list.contains(retry) || retry.offsetParent === null || loading.has(path) || !directories.get(path)?.error || path !== root && !expanded.has(path)) return;
        // Retire only this failure. Existing visible-read recovery handles a
        // retry canceled by hiding the panel, without retaining stale errors.
        (list.querySelector(`.files-row[data-path="${CSS.escape(path)}"]`) || search).focus({ preventScroll: true });
        directories.delete(path); readDirectory(path, scopeAt); paintTree();
      } }, icon('refresh'), '重试');
    rows.push(h('div.files-message.error-text', { key: 'err:' + path, style: { paddingLeft: (10 + level * 16) + 'px' } }, error), retry);
  };
  const append = (entry, level) => {
    const open = expanded.has(entry.path), target = file(entry);
    const rowKey = 'row:' + entry.path;
    const childSig = `${entry.dir ? (open ? 'd1' : 'd0') : 'f'}\0${entry.name}`;
    const row = h('button.files-row', { key: rowKey, draggable: true, type: 'button', role: 'treeitem', 'aria-level': String(level + 1), 'aria-selected': String(selected === entry.path), 'aria-expanded': entry.dir ? String(open) : undefined,
      style: { paddingLeft: (10 + level * 16) + 'px' }, dataset: { path: entry.path }, title: entry.path,
      onclick: e => { if (epoch !== directoryEpoch || search.value.trim()) return; if (entry.dir) { open ? expanded.delete(entry.path) : expanded.add(entry.path); paintTree(); } else openFileView(target, { pin: e.detail >= 2 }); },
      oncontextmenu: (e) => { e.preventDefault(); if (epoch === directoryEpoch && !search.value.trim()) openPathMenu(target, e, entry.dir ? 'dir' : 'code'); } });
    memoChildren(row, existing?.get(rowKey), childSig, () => [
      entry.dir ? icon(open ? 'chevronDown' : 'chevron') : h('span.files-indent'),
      icon(entry.dir ? 'folder' : 'file'),
      h('span.files-name', entry.name),
    ]);
    rows.push(row);
    if (!entry.dir || !open) return;
    const children = directories.get(entry.path);
    if (!children) { readDirectory(entry.path); rows.push(h('div.files-message', { key: 'load:' + entry.path, style: { paddingLeft: (26 + level * 16) + 'px' } }, '读取中…')); return; }
    if (children.error) { appendError(entry.path, children.error, level + 1); return; }
    for (const child of children.items) append(child, level + 1);
    if (!children.items.length) rows.push(h('div.files-message', { key: 'empty:' + entry.path, style: { paddingLeft: (26 + level * 16) + 'px' } }, '空文件夹'));
  };
  const loaded = directories.get(root);
  if (!loaded) rows.push(h('div.files-message', { key: 'load:' + root }, '读取中…'));
  else if (loaded.error) appendError(root, loaded.error, 0);
  else for (const entry of loaded.items) append(entry, 0);
  if (useMorph) {
    morph(list, rows, { hold: 'none' });
  } else if (canMorph) {
    const frag = document.createDocumentFragment();
    for (const r of rows) frag.append(r);
    list.replaceChildren(frag);
  } else {
    list.replaceChildren(...rows);
  }
  if (focusPath && (!list.contains(document.activeElement) || document.activeElement.closest('.files-row')?.dataset.path !== focusPath)) {
    list.querySelector(`.files-row[data-path="${CSS.escape(focusPath)}"]`)?.focus({ preventScroll: true });
  }
  if (focusRetry && (!list.contains(document.activeElement) || document.activeElement.closest('.files-retry')?.dataset.retry !== focusRetry)) {
    list.querySelector(`.files-retry[data-retry="${CSS.escape(focusRetry)}"]`)?.focus({ preventScroll: true });
  }
}
function snippet({ text, matchFrom = 0, column }, query) {
  if (!text) return null;
  // The server's offset is relative to its bounded snippet, in UTF-16.
  if (!column) return h('span.files-snippet', text.trim());
  const end = matchFrom + query.length;
  return h('span.files-snippet', { title: text.trim() },
    h('span.files-before', text.slice(0, matchFrom).trimStart()),
    h('mark', text.slice(matchFrom, end)),
    h('span.files-after', text.slice(end).trimEnd()));
}

async function refreshFiles(reload = false) {
  refreshNeeded = true;
  if (rightPanel() !== 'files') return;
  refreshNeeded = false;
  if (!root) { list.replaceChildren(); hint.textContent = '选择工作目录后浏览文件'; return; }
  const query = search.value.trim(), seq = ++generation, scopeAt = scope;
  ctl?.abort(); ctl = null;
  hint.textContent = '';
  if (!query) {
    // A canceled explicit refresh still needs a read, even with cached rows.
    rootRefreshNeeded ||= reload;
    paintTree(); await readDirectory(root, scopeAt, rootRefreshNeeded);
    return;
  }
  if (mode === 'content' && [...query].length < 2) { hint.textContent = '输入至少 2 个字符搜索内容'; list.replaceChildren(); return; }
  const c = ctl = new AbortController();
  list.setAttribute('role', 'list'); list.replaceChildren(h('div.files-message', '搜索中…'));
  try {
    const v = await apiFor(activeHostID()).fileSearch(app.wsId, root, query, mode, c.signal);
    if (seq !== generation || scopeAt !== scope) return;
    hint.textContent = `${v.items.length} 处结果${v.truncated ? ' · 结果未全部显示，请缩小范围' : ''}${mode === 'content' ? ' · 文本文件 ≤2 MiB' : ''}`;
    list.replaceChildren(...v.items.map((entry) => {
      const target = file(entry);
      const dir = entry.path.slice(root.length, -entry.name.length).replace(/^\/|\/$/g, '');
      const at = entry.line && (entry.column ? `${entry.line}:${entry.column}` : entry.line);
      return h('button.files-hit', { draggable: true, type: 'button', role: 'listitem', title: entry.path, dataset: { path: entry.path },
        onclick: e => { if (seq === generation && scopeAt === scope) openFileView(target, { pin: e.detail >= 2 }); },
        oncontextmenu: (e) => { e.preventDefault(); if (seq === generation && scopeAt === scope) openPathMenu(target, e, 'code'); } },
        h('span.files-hit-name', icon('file'), h('bdi', entry.name), at ? h('span.hint', at) : null),
        dir ? h('span.files-hit-path', dir) : null, snippet(entry, query));
    }));
    if (!v.items.length) list.append(h('div.files-message', '没有匹配的文件'));
  } catch (e) { if (e.name !== 'AbortError' && seq === generation && scopeAt === scope) { hint.textContent = '搜索失败：' + fileApiErrorMessage(e, activeHostID()); list.replaceChildren(); } }
  finally { if (ctl === c) ctl = null; }
}

// All locations keep the originating host, workspace and 1-based UTF-16 column.
import { app } from './state.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { containingRoot, contextRoots, contextOf } from './contexts.js';
import { h, bus, basename, icon } from './util.js';
import { modal, toast, toastError } from './ui.js';
import { identifierAt } from './code-source-model.js';
import { openFileView } from './file-view.js';
import { focusedPane } from './terminals.js';
import { openQuickOpen } from './quick-open.js';

const past = [], future = [];
let request;
const same = (a, b) => a?.path === b.path && a.line === b.line && a.column === b.column;
const inWorkspace = file => file.ws === app.wsId && file.hostID === activeHostID();
function abort() {
  request?.abort();
  request = null;
}
for (const event of ['host', 'workspace']) bus.on(event, () => {
  abort();
  past.length = future.length = 0;
});
function remember(stack, location) {
  if (!location || same(stack.at(-1), location)) return;
  stack.push(location);
  if (stack.length > 80) stack.shift();
}
export function refreshNavigation(view) {
  view.back.disabled = !past.length;
  view.forward.disabled = !future.length;
}
function reveal(view, target, travel) {
  if (!inWorkspace(target)) return;
  const from = view?.location();
  const pane = openFileView(target);
  if (!pane || same(from, target)) return;
  if (travel) {
    const back = travel === 'back';
    (back ? past : future).pop();
    remember(back ? future : past, from);
  } else {
    remember(past, from);
    future.length = 0;
  }
  if (pane.code) refreshNavigation(pane.code);
}

const labels = { outline: '文件大纲', symbols: '仓库符号', references: '查找引用', definition: '转到定义' };
const kindName = { function: '函数', method: '方法', class: '类', type: '类型', interface: '接口', variable: '变量',
  constant: '常量', enum: '枚举', field: '字段', struct: '结构体', module: '模块', property: '属性' };

function snippet(hit, symbol) {
  const offset = hit.matchFrom || 0;
  if (!symbol || !hit.text?.startsWith(symbol, offset)) return hit.text?.trim() || hit.name || basename(hit.path);
  return [hit.text.slice(0, offset).trimStart(), h('mark', symbol), hit.text.slice(offset + symbol.length).trimEnd()];
}

function picker(action, file, onPick, symbol) {
  const list = h('ul.qo-list', { id: 'symbols-list', role: 'listbox', 'aria-label': labels[action] });
  const status = h('div.qo-foot', { role: 'status' });
  const input = h('input', { type: 'text', role: 'combobox', 'aria-expanded': 'true', 'aria-controls': 'symbols-list',
    'aria-label': labels[action], autocomplete: 'off', spellcheck: 'false',
    placeholder: action === 'symbols' ? '按名称搜索仓库中的符号' : action === 'references' ? '筛选文件名或匹配行' : '输入名称筛选' });
  const body = h('div.qo.source-picker', h('div.qo-search', icon('search'), input), list, status);
  let rows = [], index = 0, ctl, timer, read, items, help;
  function select(i) {
    list.children[index]?.setAttribute('aria-selected', 'false');
    index = i;
    const selected = list.children[i];
    if (!selected) { input.removeAttribute('aria-activedescendant'); return; }
    selected.setAttribute('aria-selected', 'true');
    input.setAttribute('aria-activedescendant', selected.id);
    selected.scrollIntoView({ block: 'nearest' });
  }
  function choose(item) {
    if (!item || !inWorkspace(file)) return;
    ctl.close(null, { restoreFocus: false });
    onPick(item);
  }
  function populate() {
    const needle = action === 'symbols' ? '' : input.value.toLowerCase().trim();
    const hits = needle ? items.filter(m => [m.name, m.container, m.path, m.text].some(v => v?.toLowerCase().includes(needle))) : items;
    rows = hits.slice(0, 200);
    list.replaceChildren(...rows.map((m, i) => {
      const scope = m.root && m.path.startsWith(m.root + '/') ? basename(m.root) + m.path.slice(m.root.length) : m.path;
      const detail = action === 'outline' ? m.container : scope;
      const kind = m.kind ? (kindName[m.kind] || m.kind) : '';
      return h('li.qo-row', { role: 'option', 'aria-selected': 'false', id: 'source-hit-' + i, title: m.path + ':' + m.line,
        onclick: () => choose(m), onmousemove: () => { if (index !== i) select(i); } },
      kind ? h('span.source-kind', kind) : null, h('span.qo-name', snippet(m, symbol)),
      h('span.qo-dir', detail || ''), h('span.source-line', action === 'references' ? `${m.line}:${m.column}` : String(m.line)));
    }));
    select(0);
    const hint = hits.length > rows.length ? '仅显示前 200 项，继续输入以缩小范围' : help;
    status.textContent = [rows.length ? hits.length + ' 项' : '没有匹配项', hint].filter(Boolean).join(' · ');
  }
  function results(data) {
    items = data.matches;
    help = [data.building && `索引构建中 ${data.building.percent}%`, data.truncated && '结果已截断',
      data.errors?.[0]?.error, action === 'references' && '按完整标识符匹配，包含声明和注释'].filter(Boolean).join(' · ');
    populate();
  }
  input.oninput = () => {
    if (action !== 'symbols') { if (items) populate(); return; }
    clearTimeout(timer); read?.abort();
    rows = []; list.replaceChildren(); select(0);
    const q = input.value.trim();
    status.textContent = q ? '查找中…' : '输入符号名称';
    if (!q) return;
    const ctrl = read = new AbortController();
    timer = setTimeout(async () => {
      try {
        const data = await apiFor(file.hostID).indexSymbols(file.ws, contextRoots(app.ws, file.ctx), q, ctrl.signal);
        if (!ctrl.signal.aborted && inWorkspace(file)) results(data);
      } catch (err) {
        if (!ctrl.signal.aborted) status.textContent = err.message;
      }
    }, 120);
  };
  input.onkeydown = e => {
    if (e.isComposing || !['ArrowUp', 'ArrowDown', 'Enter'].includes(e.key)) return;
    e.preventDefault(); e.stopPropagation();
    if (e.key === 'Enter') choose(rows[index]);
    else if (rows.length) select((index + (e.key === 'ArrowUp' ? -1 : 1) + rows.length) % rows.length);
  };
  const off = ['host', 'workspace', 'context'].map(ev => bus.on(ev, () => {
    if (!inWorkspace(file) || app.ui.ctx !== file.ctx) ctl?.close(null);
  }));
  modal({ title: labels[action], body, init(c) {
    ctl = c;
    c.box.classList.add('quick-open-dialog');
    if (action === 'references') body.classList.add('source-references');
    input.focus();
  } }).finally(() => { clearTimeout(timer); read?.abort(); off.forEach(fn => fn()); });
  status.textContent = '输入符号名称';
  return results;
}

async function references(api, file, roots, name, signal) {
  const root = containingRoot(roots, file.path);
  if (!root) throw new Error('文件不在当前仓库内');
  const { items, truncated } = await api.fileSearch(file.ws, root, name, 'references', signal);
  return { matches: items.map(m => ({ ...m, root })), truncated };
}

export async function navigateSource(action, pane, at) {
  abort();
  if (action === 'files') return openQuickOpen();
  const view = pane?.code;
  if (action === 'back' || action === 'forward') {
    const target = (action === 'back' ? past : future).at(-1);
    if (target) reveal(view, target, action);
    return;
  }
  if (!view && action !== 'symbols') { toast('先打开一个代码文件'); return; }
  const file = view?.location(at) || { ws: app.wsId, hostID: activeHostID(), ctx: app.ui.ctx };
  const roots = contextRoots(app.ws, file.ctx);
  if (!roots.length || !inWorkspace(file)) return;
  const pick = match => {
    const ctx = containingRoot(roots, match.path) ? file.ctx : contextOf(app.ws, match.path);
    reveal(view, { ws: file.ws, ctx, hostID: file.hostID, path: match.path, line: match.line, column: match.column });
  };
  if (action === 'symbols') { picker(action, file, pick); return; }
  const ctrl = request = new AbortController();
  const api = apiFor(file.hostID);
  const text = pane.edit.draft;
  const current = () => !ctrl.signal.aborted && pane.code === view && inWorkspace(file) && pane.edit.draft === text && focusedPane() === pane;
  const pending = setTimeout(() => { if (current()) pane.flash('正在查找…'); }, 350);
  try {
    const name = identifierAt(view.view.state.doc, at ?? view.view.state.selection.main.head);
    if (action !== 'outline' && !name) { toast('请把光标放在标识符上'); return; }
    const data = action === 'references' ? await references(api, file, roots, name, ctrl.signal)
      : await api.indexDocument(action, file, roots, text, ctrl.signal);
    if (!current()) return;
    if (action === 'definition' && data.matches.length === 1) pick(data.matches[0]);
    else if (!data.matches.length) toast(data.errors?.[0]?.error || (data.building ? `正在构建索引 · ${data.building.percent}%` : `${labels[action]} · 没有匹配项`));
    else picker(action, file, pick, action === 'references' ? name : '')(data);
  } catch (err) {
    if (current()) toastError(labels[action] + '失败：', err);
  } finally {
    clearTimeout(pending);
    if (request === ctrl) {
      if (pane.note === '正在查找…') pane.flash('');
      request = null;
    }
  }
}

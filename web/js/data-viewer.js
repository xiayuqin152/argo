// Read-only data viewer (FT41-02/03): a JSON tree and a text/log view, in a
// wide dialog or embedded elsewhere. Rules in data-viewer-model.js.
//
// Interface (shared with FT3-04's file preview):
//   jsonTree(root, {copy}) → {el, focus()}       root from parseJSON/extractJSON/parseRecords
//   textView(text, {firstLine, partial, copy}) → {el, focus()}
//     firstLine numbers a tail; 「JSON 记录」 shows its lines as records
//     (partial: a tail, jq paths count from the end)
//   openViewer({title, sub, view}) → Promise      the dialog around a view
//   viewJSON(text, {title, copy}) / viewText(text, {title, sub})
//     the terminal entries: parse or split, report a problem as a toast, open.
// `copy(text, message)` defaults to the clipboard plus a toast.
//
// Everything shown comes from terminal output or a file: textContent only.
// Containers render their children when opened, CHUNK at a time, so a 2 MB
// document costs only what is on screen.
import { h, icon, debounce, asset, ensureStylesheet } from './util.js';
import { modal, toast, contextMenu } from './ui.js';
import { copyText } from './clipboard.js';
import { timeNodes } from './time-hints.js';
import {
  MAX_PARSE_BYTES, extractJSON, pathText, childCount, childAt, keyAt, valueText, findKeys,
  looksJSON, innerJSON, parseRecords, logLevel, splitLines, filterLines, filterNote,
} from './data-viewer-model.js';

const CHUNK = 500;      // children rendered per 「再显示」
const OPEN_ROWS = 200;  // rows opened up front (root, then breadth-first)
const STRING_ROWS = 50; // rows opened when a string's JSON is first opened
const SHOW_CHARS = 2000; // a longer string is cut on screen, copied whole
// FT145-03: zoned times get the hover hint in text views up to this many
// lines (a longer one is left plain: the scan would run on every line).
export const TIME_HINT_LINES = 2000;

function clipboardCopy(text, msg) {
  if (typeof copyText === 'function') { void copyText(text, msg); return; }
  navigator.clipboard.writeText(text).then(() => toast(msg), () => toast('复制失败：浏览器不允许访问剪贴板', 'err'));
}

const MB = (MAX_PARSE_BYTES / 1024 / 1024) + ' MB';
const sizeText = (n) => (n < 1024 ? `${n} B` : n < 1024 * 1024 ? `${(n / 1024).toFixed(1)} KB` : `${(n / 1024 / 1024).toFixed(1)} MB`);

// ---------- JSON tree ----------

function scalarText(n) {
  if (n.type === 'bad') return n.raw.length > SHOW_CHARS ? `${n.raw.slice(0, SHOW_CHARS)}…（共 ${n.raw.length} 字符）` : n.raw;
  if (n.type === 'string') {
    const s = JSON.stringify(n.value.length > SHOW_CHARS ? n.value.slice(0, SHOW_CHARS) : n.value);
    return n.value.length > SHOW_CHARS ? `${s.slice(0, -1)}…（共 ${n.value.length} 字符）` : s;
  }
  return n.type === 'number' ? n.raw : n.type === 'null' ? 'null' : String(n.value);
}
const countText = (n) => (n.type === 'object' ? `${n.entries.length} 个字段` : n.records ? `${n.items.length} 条记录` : `${n.items.length} 项`);
const JOINED_TIP = '这段字符串在终端里跨行显示，已拼回一行；折行处有没有空格是按行宽推断的';

export function jsonTree(root, { copy = clipboardCopy } = {}) {
  ensureStylesheet('data-viewer', asset('/css/data-viewer.css'));
  const tree = h('div.dv-tree', { role: 'tree', 'aria-label': 'JSON' });
  const input = h('input.text.dv-find', { type: 'search', placeholder: '搜索字段名，或输入 .data.ads[0] 这样的路径', 'aria-label': '搜索字段名或路径', spellcheck: 'false', dataset: { localEnter: '1' } });
  const count = h('span.dv-count', { role: 'status' });
  const step = (d, label, ic) => h('button.icon-btn', { type: 'button', title: label, 'aria-label': label, onclick: () => go(d) }, icon(ic));
  const el = h('div.dv-json', h('div.dv-bar', input, count, step(-1, '上一个 (⇧Enter)', 'collapse'), step(1, '下一个 (Enter)', 'chevronDown')), tree);

  // item: {node, route, depth, row, keyEl, group, kids: item[], shown}
  const top = { node: root, route: [], depth: 0, kids: [], shown: 0 };
  let focused = null, query = '', hits = [], cur = -1;

  // key: an object key (searchable) or an array index; records show 「第 N 条」.
  function makeRow(item, key, recordOf) {
    const n = item.node, box = n.type === 'object' || n.type === 'array', str = looksJSON(n);
    item.keyEl = key === undefined ? null : typeof key === 'number' ? h('span.dv-i', recordOf ? `第 ${key + 1} 条` : String(key)) : h('span.dv-k', key);
    // FT114-01: a string holding JSON opens like an object; it is parsed then.
    item.jsonTag = str ? h('span.dv-tag.dv-json-tag', { title: '这个字符串的内容是 JSON，展开时才解析' }, 'JSON') : null;
    const row = h('div.dv-row' + (n.type === 'bad' ? '.dv-bad-row' : ''), { role: 'treeitem', tabindex: '-1', 'aria-level': String(item.depth + 1), style: { '--d': item.depth } },
      h('span.dv-tw', (box && childCount(n)) || str ? icon('chevron') : null),
      item.keyEl, item.keyEl && h('span.dv-p', ': '),
      box ? [h('span.dv-p', n.type === 'object' ? '{}' : '[]'), h('span.dv-n', countText(n))] : [h('span.dv-v.dv-' + n.type, ...(n.type === 'string' ? timeNodes(scalarText(n)) : [scalarText(n)])),
        n.joined && h('span.dv-tag', { title: JOINED_TIP }, '由折行拼接'), item.jsonTag, n.type === 'bad' && (n.incomplete ? h('span.dv-tag', { title: '终端里这条记录被截断或折行，拼不回完整的 JSON；序号仍按原文' }, '不完整') : h('span.dv-tag', '无法解析'))],
      h('button.icon-btn.dv-more', { type: 'button', tabindex: '-1', title: '复制值或路径', 'aria-label': '复制值或路径', onclick: (e) => { e.stopPropagation(); menuAt(item, e.currentTarget); } }, icon('more')));
    if ((box && childCount(n)) || str) row.setAttribute('aria-expanded', 'false');
    row._item = item;
    item.row = row;
    if (item.keyEl) markHit(item);
    return row;
  }
  function markHit(item) {
    const k = item.keyEl;
    if (k?.classList.contains('dv-k')) k.classList.toggle('dv-hit', !!query && query[0] !== '.' && k.textContent.toLowerCase().includes(query.toLowerCase()));
  }

  function renderMore(item) {
    const n = item.node, total = childCount(n), end = Math.min(total, item.shown + CHUNK);
    item.moreEl?.remove(); item.moreEl = null;
    const frag = document.createDocumentFragment();
    for (let i = item.shown; i < end; i++) {
      const kid = { node: childAt(n, i), route: [...item.route, i], depth: item.depth + 1, kids: [], shown: 0, parent: item };
      item.kids[i] = kid;
      frag.append(makeRow(kid, keyAt(n, i), !!n.records));
    }
    item.shown = end;
    if (end < total) {
      item.moreEl = h('button.btn.sm.dv-rest', { type: 'button', style: { '--d': item.depth + 1 }, onclick: () => { renderMore(item); item.kids[end]?.row && setFocus(item.kids[end].row); } },
        `再显示 ${Math.min(CHUNK, total - end)} 项（还剩 ${total - end} 项）`);
      frag.append(item.moreEl);
    }
    item.group.append(frag);
  }
  function expand(item, open = true) {
    const first = open && item.jsonTag && !item.stringOpened;
    if (first) { item.stringOpened = true; openString(item); }
    if (!childCount(item.node) || !item.row) return;
    if (open && !item.group) {
      item.group = h('div', { role: 'group' });
      item.row.after(item.group);
      renderMore(item);
    }
    if (item.group) item.group.hidden = !open;
    item.row.setAttribute('aria-expanded', String(open));
    if (first) openWide(item, STRING_ROWS);
  }
  const isOpen = (item) => item.row?.getAttribute('aria-expanded') === 'true';
  // Parse the string the user opened; a failure (or an empty {}) leaves a plain row.
  function openString(item) {
    const inner = innerJSON(item.node);
    item.jsonTag.textContent = inner ? '字符串内的 JSON' : '不是完整的 JSON';
    item.jsonTag.title = inner ? `${countText(inner)}；复制路径会写成 … | fromjson | …` : '内容看起来像 JSON，但解析失败';
    if (!childCount(item.node)) { item.row.removeAttribute('aria-expanded'); item.row.querySelector('.dv-tw').replaceChildren(); }
  }

  // Breadth-first opening below `start` until about `budget` rows show (the
  // root on open, a string's JSON when it is first opened). Strings inside
  // stay closed: they are parsed only when the user opens them.
  function openWide(start, budget) {
    let rows = 1;
    for (const queue = [start]; queue.length && rows < budget;) {
      const item = queue.shift();
      if (!childCount(item.node)) continue;
      if (item !== start && rows + Math.min(CHUNK, childCount(item.node)) > budget) continue;
      if (!isOpen(item)) expand(item);
      rows += item.shown;
      for (const k of item.kids) if (k && childCount(k.node)) queue.push(k);
    }
  }
  top.row = makeRow(top);
  tree.append(top.row);
  openWide(top, OPEN_ROWS);
  setFocus(top.row, false);

  function setFocus(row, move = true) {
    if (focused) focused.tabIndex = -1;
    focused = row;
    row.tabIndex = 0;
    if (move) { row.focus({ preventScroll: true }); row.scrollIntoView({ block: 'nearest' }); }
  }
  // The next/previous visible row in document order.
  function nextRow(row, dir) {
    const all = [...tree.querySelectorAll('.dv-row')];
    for (let i = all.indexOf(row) + dir; i >= 0 && i < all.length; i += dir) if (!all[i].closest('[hidden]')) return all[i];
    return null;
  }
  // Open every container on the route and return the row at its end.
  function reveal(route) {
    let item = top;
    for (const i of route) {
      expand(item);
      while (item.shown <= i) renderMore(item);
      item = item.kids[i];
    }
    return item.row;
  }

  function menu(item, x, y) {
    const path = pathText(root, item.route);
    contextMenu(x, y, [
      { label: '复制值', icon: 'copy', onClick: () => copy(valueText(item.node), '已复制值') },
      { label: '复制路径', icon: 'copy', sub: path.show, title: path.copy, onClick: () => copy(path.copy, `已复制路径 ${path.copy}`) },
    ], { label: 'JSON 节点' });
  }

  const menuAt = (item, anchor) => { const r = anchor.getBoundingClientRect(); menu(item, r.left, r.bottom + 2); };

  tree.addEventListener('click', (e) => {
    const row = e.target.closest('.dv-row');
    if (!row || e.target.closest('.dv-more')) return;
    setFocus(row);
    // A drag that selected text is a selection, not a toggle.
    if (row.hasAttribute('aria-expanded') && document.getSelection()?.isCollapsed !== false) expand(row._item, !isOpen(row._item));
  });
  tree.addEventListener('contextmenu', (e) => {
    const row = e.target.closest('.dv-row');
    if (!row) return;
    e.preventDefault();
    setFocus(row);
    menu(row._item, e.clientX, e.clientY);
  });
  tree.addEventListener('keydown', (e) => {
    const row = e.target.closest?.('.dv-row');
    if (!row || e.altKey || e.ctrlKey || e.metaKey) return;
    const item = row._item;
    let to = null;
    if (e.key === 'ArrowDown') to = nextRow(row, 1);
    else if (e.key === 'ArrowUp') to = nextRow(row, -1);
    else if (e.key === 'Home') to = tree.querySelector('.dv-row');
    else if (e.key === 'End') { const all = [...tree.querySelectorAll('.dv-row')].filter((r) => !r.closest('[hidden]')); to = all[all.length - 1]; }
    else if (e.key === 'ArrowRight' && row.hasAttribute('aria-expanded')) { if (isOpen(item)) to = item.kids[0]?.row; else expand(item); }
    else if (e.key === 'ArrowLeft') { if (isOpen(item)) expand(item, false); else to = item.parent?.row; }
    else if ((e.key === 'Enter' || e.key === ' ') && row.hasAttribute('aria-expanded') && !e.shiftKey) expand(item, !isOpen(item));
    else if (e.key === 'Enter' || e.key === 'ContextMenu' || (e.key === 'F10' && e.shiftKey)) menuAt(item, row.querySelector('.dv-more'));
    else return;
    e.preventDefault();
    if (to) setFocus(to);
  });

  // ---------- search ----------
  function go(d) {
    if (!hits.length) return;
    cur = (cur + d + hits.length) % hits.length;
    tree.querySelector('.dv-cur')?.classList.remove('dv-cur');
    const row = reveal(hits[cur]);
    row.classList.add('dv-cur');
    setFocus(row, false);
    row.scrollIntoView({ block: 'center' });
    count.textContent = `${cur + 1}/${hits.length}${more ? '+' : ''}`;
  }
  let more = false;
  const search = debounce(() => {
    query = input.value.trim();
    const r = findKeys(root, query);
    hits = r.routes; more = r.more; cur = -1;
    tree.querySelector('.dv-cur')?.classList.remove('dv-cur');
    for (const k of tree.querySelectorAll('.dv-k')) markHit(k.closest('.dv-row')._item);
    if (!query) { count.textContent = ''; return; }
    if (!hits.length) { count.textContent = r.path ? '没有这个路径' : '无匹配'; return; }
    go(1);
  }, 120);
  input.addEventListener('input', search);
  input.addEventListener('keydown', (e) => {
    if (e.key !== 'Enter' || e.isComposing) return;
    e.preventDefault();
    go(e.shiftKey ? -1 : 1);
  });

  return { el, focus: () => input.focus() };
}

// ---------- text / log ----------

// copy(text, message); send(text, filterNote) adds 「发给 Agent」 (FT145-02).
// The view's setText(text, {partial}) swaps the content (a re-read file)
// and keeps the filter, the level switches and the records switch.
export function textView(text, { firstLine = 1, partial = false, copy = clipboardCopy, send } = {}) {
  ensureStylesheet('data-viewer', asset('/css/data-viewer.css'));
  let lines = [], levels = [], rows = [], show = [];
  const input = h('input.text.dv-find', { type: 'search', placeholder: '过滤（包含这段文字的行）', 'aria-label': '过滤行', spellcheck: 'false', dataset: { localEnter: '1' } });
  const toggle = (label, cls) => h('button.btn.sm.dv-lv.' + cls, { type: 'button', 'aria-pressed': 'false', title: `只看含 ${label} 的行`,
    onclick: (e) => { const b = e.currentTarget; b.setAttribute('aria-pressed', String(b.getAttribute('aria-pressed') !== 'true')); apply(); } }, label);
  const errBtn = toggle('ERROR', 'lv-error'), warnBtn = toggle('WARN', 'lv-warn');
  const count = h('span.dv-count', { role: 'status' });
  const filters = () => ({ query: input.value, error: errBtn.getAttribute('aria-pressed') === 'true', warn: warnBtn.getAttribute('aria-pressed') === 'true' });
  // FT145-02: the shown lines as they are (no line numbers), copied or sent.
  const shownText = () => show.map((i) => lines[i]).join('\n');
  const copyBtn = h('button.btn.sm.dv-copy-shown', { type: 'button', title: '复制过滤后显示的行（原文，不带行号）', onclick: () => copy(shownText(), `已复制 ${show.length} 行`) }, '复制显示的行');
  const sendBtn = send ? h('button.btn.sm.dv-send-shown', { type: 'button', title: '把命令、退出码和过滤后显示的行发给 Agent（不回车）', onclick: () => send(shownText(), filterNote(lines.length, show.length, filters())) }, '发给 Agent') : null;
  const body = h('div.dv-lines');
  const scroller = h('div.dv-scroll', { tabindex: '0', role: 'region', 'aria-label': '输出（不折行，可横向滚动）' }, body);
  // FT114-02: lines that look like JSON can be read as records instead.
  const asRecords = h('button.btn.sm.dv-records', { type: 'button', 'aria-pressed': 'false', title: '把每一行当作一条 JSON 记录查看', onclick: () => showRecords(asRecords.getAttribute('aria-pressed') !== 'true') }, 'JSON 记录');
  const textBar = [input, errBtn, warnBtn, count, copyBtn, sendBtn].filter(Boolean);
  const el = h('div.dv-text', h('div.dv-bar', ...textBar, asRecords), scroller);
  let tree = null;
  const hasJSONLines = () => lines.slice(0, 200).some((l) => /^\s*[{[]/.test(l));
  function showRecords(on) {
    if (on && !tree) {
      if (text.length > MAX_PARSE_BYTES) {
        toast(`内容超过 ${MB}，不按 JSON 记录解析`, 'warn');
        if (asRecords.getAttribute('aria-pressed') === 'true') showRecords(false);
        return;
      }
      const r = parseRecords(lines, { partial });
      if (r.bad === r.root.items.length) {
        toast('没有能解析成 JSON 的行', 'warn');
        if (asRecords.getAttribute('aria-pressed') === 'true') showRecords(false);
        return;
      }
      tree = jsonTree(r.root, { copy });
      tree.el.classList.add('dv-records-tree');
      if (r.bad) tree.el.querySelector('.dv-bar').append(h('span.dv-count.dv-bad', `${r.bad} 行无法解析`));
      el.append(tree.el);
    }
    asRecords.setAttribute('aria-pressed', String(on));
    asRecords.textContent = on ? '看原文' : 'JSON 记录';
    if (!on) asRecords.hidden = !hasJSONLines();
    for (const x of [...textBar, scroller]) x.hidden = on;
    if (tree) tree.el.hidden = !on;
    (on ? tree : { focus: () => input.focus() }).focus();
  }

  let lowerLines = null, hidden = new Uint8Array(0), anyHidden = false, marked = new Set(), lastQuery = '', hinted = true;
  function load(next) {
    text = next;
    lines = splitLines(text);
    levels = lines.map(logLevel);
    lowerLines = null;
    hidden = new Uint8Array(lines.length);
    anyHidden = false;
    marked = new Set();
    lastQuery = '';
    const num = (i) => firstLine + i;
    const width = String(num(lines.length - 1)).length;
    hinted = lines.length <= TIME_HINT_LINES;
    rows = lines.map((line, i) => {
      const tx = h('span.dv-tx', ...lineNodes(line));
      const row = h('div.dv-line' + (levels[i] ? '.lv-' + levels[i] : ''), h('span.dv-ln', { 'aria-hidden': 'true', style: { width: width + 'ch' } }, String(num(i))), tx);
      row._tx = tx;
      return row;
    });
    body.replaceChildren(...rows);
    // Shown when some line looks like JSON, or while the records view is on (it is 「看原文」 then).
    asRecords.hidden = asRecords.getAttribute('aria-pressed') !== 'true' && !hasJSONLines();
  }
  const lineNodes = (line) => (hinted ? timeNodes(line) : [line]);
  function apply() {
    const f = filters();
    const lq = f.query ? f.query.toLowerCase() : '';
    if (lq && !lowerLines) lowerLines = lines.map((l) => l.toLowerCase());
    const unfiltered = !lq && !f.error && !f.warn;
    if (unfiltered) {
      show = new Array(lines.length);
      for (let i = 0; i < lines.length; i++) show[i] = i;
      if (anyHidden) {
        for (let i = 0; i < rows.length; i++) if (hidden[i]) { hidden[i] = 0; rows[i].hidden = false; }
        anyHidden = false;
      }
    } else {
      show = filterLines(lines, levels, { ...f, lower: lowerLines });
      let s = 0;
      const sn = show.length;
      for (let i = 0; i < rows.length; i++) {
        const keep = s < sn && show[s] === i;
        if (keep) s++;
        const nextHidden = keep ? 0 : 1;
        if (hidden[i] !== nextHidden) {
          hidden[i] = nextHidden;
          rows[i].hidden = !!nextHidden;
        }
      }
      anyHidden = sn < rows.length;
    }
    // Highlight the match in shown rows; restore rows marked last time.
    if (!lq) {
      for (const i of marked) rows[i]._tx.replaceChildren(...lineNodes(lines[i]));
      marked.clear();
      lastQuery = '';
    } else if (lq === lastQuery) {
      for (const i of marked) if (hidden[i]) { rows[i]._tx.replaceChildren(...lineNodes(lines[i])); marked.delete(i); }
      for (const i of show) if (!marked.has(i)) { markText(rows[i]._tx, lines[i], lq, lowerLines[i]); marked.add(i); }
    } else {
      for (const i of marked) if (hidden[i]) rows[i]._tx.replaceChildren(...lineNodes(lines[i]));
      marked = new Set();
      for (const i of show) { markText(rows[i]._tx, lines[i], lq, lowerLines[i]); marked.add(i); }
      lastQuery = lq;
    }
    count.textContent = show.length === lines.length ? `${lines.length} 行` : `${show.length} / ${lines.length} 行`;
    copyBtn.disabled = !show.length;
    if (sendBtn) sendBtn.disabled = !show.length;
  }
  input.addEventListener('input', debounce(apply, 80));
  load(text);
  apply();
  return {
    el, focus: () => input.focus(),
    setText(next, opts = {}) {
      if (opts.partial !== undefined) partial = opts.partial;
      load(next);
      apply();
      // The records view, if open, is rebuilt from the new lines.
      if (tree) { const open = !tree.el.hidden; tree.el.remove(); tree = null; if (open) showRecords(true); }
      scroller.scrollTop = scroller.scrollHeight;
    },
  };
}

function markText(el, line, lq, low = line.toLowerCase()) {
  const parts = [];
  let at = 0;
  for (let i = low.indexOf(lq); i >= 0; i = low.indexOf(lq, i + lq.length)) {
    if (i > at) parts.push(line.slice(at, i));
    parts.push(h('mark', line.slice(i, i + lq.length)));
    at = i + lq.length;
  }
  parts.push(line.slice(at));
  el.replaceChildren(...parts);
}

// ---------- dialog and terminal entries ----------

// actions (FT145-01): [{label, icon, title, onClick(ctl)}] on the title row,
// e.g. a file preview's 在 VS Code 中打开 / 下载 / 复制路径 / 重新读取.
// sub: text or a node the caller keeps updating.
export function openViewer({ title, sub = '', view, actions = [], onDispose }) {
  ensureStylesheet('data-viewer', asset('/css/data-viewer.css'));
  return modal({
    title,
    body: h('div.dv', sub ? h('div.dv-sub', sub) : null, view.el),
    init: (ctl) => { ctl.box.classList.add('dv-dialog'); headerActions(ctl, actions); setTimeout(() => view.focus(), 0); },
    onDispose,
  });
}

// Buttons on a dialog's title row, before its close button.
export function headerActions(ctl, actions) {
  if (!actions.length) return;
  const head = ctl.box.querySelector('header');
  head.insertBefore(h('div.dv-actions', ...actions.map((a) => h('button.btn.sm', { type: 'button', title: a.title || a.label,
    onclick: (e) => a.onClick(ctl, e.currentTarget) }, a.icon ? icon(a.icon) : null, a.label))), head.lastElementChild);
}

// A terminal selection as JSON. → false when it is not JSON (after a toast).
export function viewJSON(text, { title = '作为 JSON 查看', copy } = {}) {
  const r = extractJSON(text);
  if (!r.ok) {
    toast(r.reason === 'too-big' ? `选中内容超过 ${MB}，不在页面里解析；请保存为文件后在编辑器里打开` : '选中的不是完整的 JSON', 'warn');
    return false;
  }
  const sub = [r.root.records ? `${r.root.items.length} 条 JSON 记录` : `JSON · ${r.nodes} 个节点`,
    r.incomplete?.length && `${r.incomplete.map((n) => `第 ${n} 条`).join('、')}不完整（被折行或截断）`, r.trimmed && '已略过首尾的非 JSON 文字', r.joined && `${r.joined} 个字符串由折行拼接`].filter(Boolean).join(' · ');
  openViewer({ title, sub, view: jsonTree(r.root, { copy }) });
  return true;
}

// A parsed value (a log line's JSON, FT143-01) in the tree dialog.
export function viewValue(root, { title = '作为 JSON 查看', sub = '', copy } = {}) {
  openViewer({ title, sub, view: jsonTree(root, { copy }) });
  return true;
}

export function viewText(text, { title = '输出', sub = '', send, copy } = {}) {
  openViewer({ title, sub: [sub, sizeText(new Blob([text]).size)].filter(Boolean).join(' · '), view: textView(text, { send, copy }) });
  return true;
}

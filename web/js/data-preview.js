// Lightweight preview of an Agent's csv/tsv/json/log/txt file (FT3-04): a
// csv or tsv opens as a table of its first rows (the shared table view:
// sticky header, number columns, sort, TSV copy), a JSON file as the data
// viewer's tree, a .jsonl/.ndjson file as the records of its last lines
// (FT114-02), a log or text file as its last lines in the data viewer's
// text view (filter, ERROR/WARN). Read-only, one bounded range read through
// /api/download; nothing is parsed beyond what is shown. FT145-01: the title
// row carries the file's own actions (VS Code, download, copy path) and, for
// a log or text file, 「重新读取」 (the tail again; no follow, no polling).
import { h, bus, basename } from './util.js';
import { modal, toast, toastError } from './ui.js';
import { inNativeShell } from './bridge.js';
import { copyText } from './clipboard.js';
import { downloadFile } from './path-menu.js';
import { startClock } from './name-tags.js';
import { readRange, lines } from './file-read.js';
import { parseCSV } from './table-model.js';
import { tableView } from './table-view.js';
import { MAX_PARSE_BYTES, parseJSON, parseRecords } from './data-viewer-model.js';
import { jsonTree, textView, openViewer, headerActions } from './data-viewer.js';

export const TABLE_ROWS = 500;
export const LOG_LINES = 2000;
// A 4 MiB head holds 500 rows of up to ~8 KB each; a 1 MiB tail holds 2000
// log lines of up to ~500 bytes (fewer, longer lines are shown as they are).
const TABLE_BYTES = 4 << 20;
const LOG_BYTES = 1 << 20;

// The file's own actions, after any the preview kind adds (重新读取).
function fileActions(file, first = []) {
  return [
    ...first,
    { label: '在文件标签中打开', icon: 'code', onClick: (ctl) => { ctl.close(null); bus.emit('open-path', file); } },
    { label: inNativeShell() ? '下载到 Mac' : '下载', icon: 'file', title: inNativeShell() ? '存进 Mac 的「下载」并在 Finder 里选中' : '用浏览器下载这个文件', onClick: () => downloadFile(file) },
    { label: '复制路径', icon: 'copy', title: file.path, onClick: () => copyText(file.path, '已复制路径') },
  ].filter(Boolean);
}

const size = (n) => (n < 1024 ? `${n} B` : n < 1 << 20 ? `${(n / 1024).toFixed(1)} KB` : `${(n / (1 << 20)).toFixed(1)} MB`);

export async function openDataPreview(file) {
  if (/\.ipynb$/i.test(file.path)) { bus.emit('open-path', file); return; }
  if (/\.json$/i.test(file.path)) return openJSON(file);
  if (/\.(jsonl|ndjson)$/i.test(file.path)) return openRecords(file);
  const table = /\.(csv|tsv)$/i.test(file.path);
  const r = await readRange(file, table ? TABLE_BYTES : -LOG_BYTES);
  if (r.binary) throw new Error('这个文件不是文本');
  if (table) {
    const t = parseCSV(r.text, { sep: /\.tsv$/i.test(file.path) ? '\t' : ',', complete: r.complete, maxRows: TABLE_ROWS });
    const sub = t.more ? `前 ${t.rows.length} 行 · 文件 ${size(r.total)}` : `${t.rows.length} 行`;
    const body = t.head.length ? tableView(t, (c) => [document.createTextNode(c[0]?.text ?? '')]) : h('p', '空文件');
    await modal({ title: basename(file.path), body: h('div.data-preview', h('div.data-sub', sub), body), init: (c) => { c.box.classList.add('data-dialog'); headerActions(c, fileActions(file)); } });
    return;
  }
  let tail = logTail(r);
  const subEl = h('span', tail.sub);
  const view = textView(tail.text, { partial: tail.partial });
  let reading = false;
  let closed = false;
  let ac = null;
  const reread = { label: '重新读取', icon: 'refresh', title: '再读一次文件末尾（过滤条件不变，滚到最后）', onClick: async (_ctl, btn) => {
    if (reading || closed) return;
    const req = ac = new AbortController();
    reading = true; btn.disabled = true;
    try {
      const again = await readRange(file, -LOG_BYTES, { signal: req.signal });
      if (closed || req.signal.aborted) return;
      if (again.binary) throw new Error('这个文件不是文本');
      tail = logTail(again);
      view.setText(tail.text, { partial: tail.partial });
      subEl.textContent = `${tail.sub} · 读取于 ${startClock(new Date().toISOString())}`;
    } catch (e) {
      if (!closed && !req.signal.aborted) toastError('重新读取失败：', e);
    }
    finally {
      if (ac === req) ac = null;
      reading = false; btn.disabled = false;
    }
  } };
  await openViewer({
    title: basename(file.path),
    sub: subEl,
    view,
    actions: fileActions(file, [reread]),
    onDispose: () => { closed = true; ac?.abort(); },
  });
}

// The last LOG_LINES whole lines of a tail read, and how to describe them.
function logTail(r) {
  const all = lines(r);
  const shown = all.slice(-LOG_LINES);
  const whole = r.complete && shown.length === all.length;
  // A tail's line numbers count from its own first line: the file's are unknown.
  return { text: shown.join('\n'), partial: !whole, sub: whole ? `${shown.length} 行` : `末尾 ${shown.length} 行（行号从这一段算起） · 文件 ${size(r.total)}` };
}

// JSON Lines: the tail's records; a line that does not parse is listed as it
// is (red), not a reason to give up on the file.
async function openRecords(file) {
  const r = await readRange(file, -LOG_BYTES);
  if (r.binary) throw new Error('这个文件不是文本');
  const p = parseRecords(lines(r), { partial: !r.complete });
  const n = p.root.items.length;
  const sub = [r.complete ? `${n} 条记录` : `末尾 ${n} 条记录（序号从这一段算起） · 文件 ${size(r.total)}`, p.bad && `${p.bad} 行无法解析`].filter(Boolean).join(' · ');
  await openViewer({ title: basename(file.path), sub, view: jsonTree(p.root), actions: fileActions(file) });
}

// A JSON file is parsed whole, up to the data viewer's 2 MB bound.
async function openJSON(file) {
  const r = await readRange(file, MAX_PARSE_BYTES + 1);
  if (r.binary) throw new Error('这个文件不是文本');
  if (!r.complete) throw new Error(`JSON 文件超过 ${MAX_PARSE_BYTES / (1 << 20)} MB，不在页面里解析；请在编辑器里打开`);
  const p = parseJSON(r.text);
  if (!p.ok) throw new Error(p.reason === 'too-big' ? `JSON 超过 ${MAX_PARSE_BYTES / (1 << 20)} MB，不在页面里解析` : '文件不是完整的 JSON');
  await openViewer({ title: basename(file.path), sub: `JSON · ${p.nodes} 个节点 · ${size(r.total)}`, view: jsonTree(p.root), actions: fileActions(file) });
}

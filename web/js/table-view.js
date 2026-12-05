// Read-only table view (FT41-01 answer tables, FT3-04 csv/tsv previews):
// the header stays on top while it scrolls, number columns are right-
// aligned, a header click sorts (in this view only), and the copies take the
// order shown. Rules in table-model.js; cells are rendered by the caller's
// cell(nodes) (text nodes only, never HTML from the content).
import { h, icon } from './util.js';
import { tableTSV, numericColumns, sortRows } from './table-model.js';
import { copyText } from './clipboard.js';

// t: {head, rows, source?}. source adds 「复制 Markdown」.
export function tableView(t, cell) {
  const numeric = numericColumns(t);
  let col = -1, dir = 1, rows = t.rows;
  const tbody = h('tbody');
  const rowTrs = new Map();
  for (let rIdx = 0; rIdx < t.rows.length; rIdx++) {
    const r = t.rows[rIdx];
    const tr = h('tr', ...t.head.map((_, i) => h('td', { class: numeric[i] ? 'num' : undefined }, ...cell(r[i] || []))));
    let list = rowTrs.get(r);
    if (!list) { list = []; rowTrs.set(r, list); }
    list.push(tr);
  }
  const ths = t.head.map((c, i) => h('th', { scope: 'col', class: numeric[i] ? 'num' : undefined },
    h('button.md-sort', { type: 'button', title: '按这一列排序', onclick: () => { dir = col === i ? -dir : 1; col = i; rows = sortRows(t, i, dir); paint(); } }, ...cell(c))));
  function paint() {
    const frag = document.createDocumentFragment();
    const cursors = rowTrs.size < rows.length ? new Map() : null;
    for (let i = 0; i < rows.length; i++) {
      const r = rows[i];
      const list = rowTrs.get(r);
      let tr;
      if (list) {
        if (list.length === 1) tr = list[0];
        else {
          const used = cursors?.get(r) || 0;
          tr = list[used];
          cursors?.set(r, used + 1);
        }
      }
      if (!tr) tr = h('tr', ...t.head.map((_, j) => h('td', { class: numeric[j] ? 'num' : undefined }, ...cell(r[j] || []))));
      frag.appendChild(tr);
    }
    tbody.replaceChildren(frag);
    ths.forEach((th, i) => th.setAttribute('aria-sort', i === col ? (dir > 0 ? 'ascending' : 'descending') : 'none'));
  }
  paint();
  return h('div.md-table-box',
    h('div.md-table-tools',
      h('button.btn.sm', { type: 'button', title: '制表符分隔，可直接粘进在线表格或 Excel', onclick: () => copyText(tableTSV(t, rows), '已复制表格（TSV）') }, icon('copy'), '复制为表格（TSV）'),
      t.source ? h('button.btn.sm', { type: 'button', onclick: () => copyText(t.source, '已复制表格 Markdown') }, '复制 Markdown') : null),
    h('div.md-table', h('table', h('thead', h('tr', ...ths)), tbody)));
}

// FT30-01: the warn badge 「rebase 中 3/7 · 2 个冲突」 of the sidebar
// workspace row, the pane head and the status bar. Its menu (conflict files,
// 让 Agent 解决 / 在终端里继续 / 中止) lives in git-op-menu.js.
import { h, bus } from './util.js';
import { app } from './state.js';
import { opsOf, opText } from './git-op-model.js';

// The badge: a warn-coloured button that opens the menu below itself. null
// when none of roots is in an operation.
export function gitOpBadge(roots, { run = null, cls = '', compact = false } = {}) {
  const list = opsOf(app.git, roots);
  if (!list.length) return null;
  const text = list.length === 1 ? opText(list[0].op, { compact }) : `${list.length} 个仓库 rebase / 合并中`;
  const b = h('button.git-op-badge' + (cls ? '.' + cls : ''), {
    type: 'button', 'aria-haspopup': 'menu', 'aria-expanded': 'false',
    title: list.map(({ root, op }) => `${root}：${opText(op)}`).join('\n') + '\n点击查看冲突文件和操作',
    onclick: (e) => { e.stopPropagation(); const r = b.getBoundingClientRect(); bus.emit('git-op-menu', { x: r.left, y: r.bottom, roots, anchor: b, run }); },
  }, text);
  return b;
}

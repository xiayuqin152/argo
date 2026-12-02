// FT50-03: Argo confirms Claude Code's native directory-trust screen for its
// own launches. When the trusted directory brings project-level hooks, MCP
// servers, plugins or command settings, loomd puts trustNotice on the Agent's
// card (once per directory) and this module shows it in the pane head until
// the user opens it. 「查看」 lists each file with its entries and the command
// text, with 「打开文件」.
import { h, icon, bus } from './util.js';
import { api } from './api.js';
import { app } from './state.js';
import { modal, toast, toastError } from './ui.js';
import { paneChips, allPanes } from './terminals.js';
import { contextOfRun } from './agents.js';
import { trustNoticeText, groupByFile, effectText, ITEM_KIND } from './trust-notice-model.js';

const chips = new WeakMap(); // pane -> button

function paint(pane) {
  const b = chips.get(pane);
  if (!b) return;
  if (!pane.agent) { b.hidden = true; b.title = '目录信任提示'; b.setAttribute('aria-label', '目录信任提示'); return; }
  const t = trustNoticeText(pane.card?.()?.trustNotice);
  b.hidden = !t;
  if (!t) return;
  b.title = t.full;
  b.setAttribute('aria-label', t.full);
  b.lastChild.textContent = t.chip;
}

paneChips.push((pane) => {
  if (!pane.agent) return null;
  // Named before the first notice too: a pane without one keeps it hidden.
  const btn = h('button.pane-link.pane-trust', { type: 'button', hidden: true, title: '目录信任提示', 'aria-label': '目录信任提示', onclick: () => openTrustNotice(pane.agent?.run) },
    icon('warn'), h('span'));
  chips.set(pane, btn);
  pane.onHeadUpdate?.(() => paint(pane));
  paint(pane);
  return btn;
});
bus.on('agents', (d) => { for (const p of allPanes()) if (chips.has(p) && (!d?.wsID || p.ws === d.wsID)) paint(p); });
bus.on('terminals-changed', () => { for (const p of allPanes()) if (chips.has(p)) paint(p); });

async function openTrustNotice(run) {
  if (!run) return;
  let n;
  try { n = await api.trustNotice(run); } catch (e) { toastError('读取目录信任提示失败：', e); return; }
  // Opened is seen: the pane head stops showing it (loomd pushes the card).
  api.trustNoticeSeen(run).catch((e) => toastError('没能记下「已查看」，提示会保留：', e));
  const ctx = contextOfRun(run) || app.ui.ctx;
  let ctl = null;
  const open = (file) => { ctl?.close(null); bus.emit('open-path', { ctx, path: file }); };
  const where = n.path === n.cwd
    ? `Claude Code 启动时询问是否信任 ${n.path}，Argo 替你确认了，以后在这里启动不再询问。`
    : `Claude Code 启动时询问是否信任 ${n.cwd}，Argo 替你确认了。信任记录在 ${n.path}，这个仓库下的其他目录和工作树以后也不再询问。`;
  const hasAsk = (n.items || []).some((it) => it.kind === 'mcp' && !it.auto);
  const body = h('div.tn-body',
    h('p.hint', where),
    h('p.hint', `下面这些项目级配置随信任生效${effectText(n.items)}。` + (hasAsk ? '未标「无需确认」的 MCP 服务，Claude 启用前还会单独询问。' : '')),
    ...groupByFile(n.items).map((g) => h('section.tn-file',
      h('div.tn-file-head', h('code.tn-path', { title: g.file }, g.file),
        h('button.btn.sm', { type: 'button', onclick: () => open(g.file) }, '打开文件')),
      h('ul.tn-items', ...g.items.map((it) => h('li',
        h('div.tn-item-head', h('span.tn-kind', ITEM_KIND[it.kind] || it.kind), h('span.tn-name', it.name || ''),
          it.auto ? h('span.tn-auto', '无需确认即启用') : null),
        it.command ? h('pre.tn-cmd', it.command) : null))))));
  await modal({ title: 'Argo 已代你信任这个目录', body, buttons: [{ label: '知道了', primary: true, value: true }], init: (c) => { ctl = c; } });
}

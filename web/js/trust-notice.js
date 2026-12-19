// FT50-03: Argo confirms Claude Code's native directory-trust screen for its
// own launches. When the trusted directory brings project-level hooks, MCP
// servers, plugins or command settings, loomd puts trustNotice on the Agent's
// card (once per directory) and this module shows it in the pane head until
// the user opens it. 「查看」 lists each file with its entries and the command
// text, with 「打开文件」.
import { h, icon, bus } from './util.js';
import { apiFor } from './api.js';
import { app, focusRef } from './state.js';
import { modal, toast, toastError } from './ui.js';
import { paneChips, allPanes } from './terminals.js';
import { contextOfRun } from './agents.js';
import { trustNoticeText, groupByFile, effectText, ITEM_KIND } from './trust-notice-model.js';

const chips = new WeakMap(); // pane -> button
const currentHostID = () => focusRef()?.hostID || 'self';
const sameHost = (a, b) => (a || 'self') === (b || 'self');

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
  const btn = h('button.pane-link.pane-trust', { type: 'button', hidden: true, title: '目录信任提示', 'aria-label': '目录信任提示', onclick: () => openTrustNotice(pane) },
    icon('warn'), h('span'));
  chips.set(pane, btn);
  pane.onHeadUpdate?.(() => paint(pane));
  paint(pane);
  return btn;
});
bus.on('agents', (d) => {
  const host = d?.hostID || currentHostID();
  for (const p of allPanes()) {
    if (chips.has(p) && sameHost(p.hostID || currentHostID(), host) && (!d?.wsID || p.ws === d.wsID)) paint(p);
  }
});
bus.on('terminals-changed', () => { for (const p of allPanes()) if (chips.has(p)) paint(p); });

const inFlightTrust = new WeakMap();
const isTrustOccluded = () => typeof document !== 'undefined' && (
  !!document.getElementById?.('main')?.classList?.contains?.('settings-active')
  || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden)
);

async function openTrustNotice(pane) {
  const run = pane?.agent?.run;
  if (!run || inFlightTrust.has(pane)) return;
  inFlightTrust.set(pane, true);
  try {
    const origin = focusRef();
    const startCtx = app.ui?.ctx;
    const hostID = pane.hostID || currentHostID();
    const targetWs = pane.ws || (sameHost(hostID, currentHostID()) ? app.wsId : '');
    const paneCtx = pane.ctx || null;
    const stillVisible = () => !pane.released
      && pane.agent?.run === run
      && (!pane.el || (pane.el.isConnected !== false && !pane.el.closest?.('[hidden]')))
      && sameHost(currentHostID(), origin?.hostID)
      && (pane.floating ? true : (app.wsId === origin?.wsID && app.ui?.ctx === startCtx && !isTrustOccluded()));
    const hostApi = apiFor(hostID);
    let n;
    try { n = await hostApi.trustNotice(run); } catch (e) { if (stillVisible()) toastError('读取目录信任提示失败：', e); return; }
    if (!stillVisible()) return;
    // Opened is seen: hide immediately for cross-host floating panes too.
    hostApi.trustNoticeSeen(run).then(
      () => { const card = pane.card?.(); if (card?.trustNotice) delete card.trustNotice; paint(pane); },
      (e) => { if (!pane.released && sameHost(currentHostID(), origin?.hostID)) toastError('没能记下「已查看」，提示会保留：', e); },
    );
    let ctl = null;
    const openHere = (file) => {
      const ctx = (sameHost(hostID, currentHostID()) && contextOfRun(run)) || paneCtx || app.ui?.ctx;
      bus.emit('open-path', { ctx, path: file });
    };
    const open = (file) => {
      ctl?.close(null);
      const current = focusRef();
      if (!sameHost(hostID, current.hostID) || (targetWs && targetWs !== current.wsID)) {
        if (!targetWs) { toast('无法定位该目录所属的工作区', 'warn'); return; }
        bus.emit('open-in-workspace', {
          hostID, ws: targetWs, ctx: paneCtx,
          then: () => { if (sameHost(hostID, currentHostID()) && targetWs === app.wsId) openHere(file); },
        });
        return;
      }
      openHere(file);
    };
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
  } finally {
    inFlightTrust.delete(pane);
  }
}

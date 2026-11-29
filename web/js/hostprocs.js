// 「资源」 tab of the monitor (U166): this host's Loom processes by workspace,
// expandable to terminals, Agents, background tasks and the shared VS Code /
// ptyd / loomd, largest first; a space summary of worktrees and checkpoints at
// the bottom with 「清理工作区」 opening the worktree manager on 「陈旧可删」.
// Processes are read only while the tab is open (5 s); the space summary is
// one scan when the tab opens on this window's host and on 「刷新」.
// FT65-05: under the Mac (in the shell) or for this page (in a browser), a
// line counts Argo's own parts (editors, web tabs, live terminals) and 「释放后台的」 runs the registered releases.
import { h, put, icon } from './util.js';
import { app } from './state.js';
import { apiFor } from './api.js';
import { activeHostID, pageHostID } from './host-client.js';
import { createChart } from './chart.js';
import { subscribeHostProcesses } from './hostmetrics.js';
import { hostResources } from './hostres.js';
import { procsFeed, procRows, spaceSummary, endConfirmation } from './hostprocs-model.js';
import { clockText } from './chart-model.js';
import { openWorktrees } from './worktrees.js';
import { inNativeShell } from './bridge.js';
import { frameCount, source as editorSource } from './vscode.js';
import { tabCount } from './browser.js';
import { liveTerminals } from './terminals.js';
import { argoParts } from './hostprocs-model.js';
import { releaseKinds, releaseBackground, releaseText } from './release-background.js';
import { toast, toastError, modal } from './ui.js';

export function mountResources(container, initialHost, { close } = {}) {
  let host = initialHost;
  let off = null;
  const expanded = new Set();
  const sparks = new Map(); // row id -> mini chart
  const rows = new Map();
  const status = h('div.hm-status', { role: 'status' });
  const totalCPU = h('b'), totalRSS = h('b'), totalCount = h('span');
  const totalEl = h('div.rs-total', h('span', '合计 CPU ', totalCPU), h('span', 'Σ RSS ', totalRSS), totalCount);
  const notesEl = h('div.rs-notes');
  const list = h('div.rs-list', { role: 'list', 'aria-label': '按工作区的资源占用' });
  const orphanEl = h('div.rs-orphans');
  const spaceEl = h('div.rs-space');
  const argoEl = h('div.rs-argo');
  container.append(status, totalEl, orphanEl, list, argoEl, notesEl, spaceEl);
  let last = null;
  const ending = new Set();
  let endingAll = false, orphanSig = '';

  const actionKey = (it) => `${it.kindKey}:${it.id}`;
  const busy = (it) => ending.has(actionKey(it)) || endingAll && it.orphan;

  function endButton(it) {
    if (!it.canEnd) return h('span.rs-end-none', { 'aria-hidden': 'true' });
    return h('button.btn.sm.rs-end', {
      type: 'button', disabled: busy(it), 'aria-label': `结束${it.kind}「${it.name}」`,
      title: it.orphan ? '结束这个没有被工作区或窗口引用的终端' : `结束${it.kind}，执行前再次核对身份`,
      onclick: () => endItems([it]),
    }, busy(it) ? '结束中…' : '结束');
  }

  function renderOrphans(orphans) {
    const sig = JSON.stringify([orphans, [...ending], endingAll]);
    if (sig === orphanSig) return;
    orphanSig = sig;
    if (!orphans.length) { orphanEl.replaceChildren(); return; }
    const all = h('button.btn.sm.danger', {
      type: 'button', disabled: endingAll || orphans.some((it) => !it.canEnd || busy(it)),
      onclick: () => endItems(orphans, { all: true }),
    }, endingAll ? '结束中…' : '全部结束');
    orphanEl.replaceChildren(h('section.rs-orphan-box', { 'aria-label': '孤儿终端' },
      h('div.rs-orphan-head', h('div', h('b', `孤儿终端 ${orphans.length} 个`), h('div.rs-orphan-note', 'ptyd 中仍在运行，但工作区已失效且没有窗口连接；有效工作区的终端不会列在这里'), all)),
      h('div.rs-orphan-list', orphans.map((it) => h('div.rs-item.rs-orphan-item', { dataset: { id: it.id } },
        h('span.rs-kind', it.kind), h('span.rs-name', it.name, h('span.rs-project', it.workspace)),
        h('span.rs-spark'), h('span.rs-num', it.cpu), h('span.rs-num', it.rss), endButton(it))))));
  }

  async function endItems(items, { all = false } = {}) {
    if (!items.length || items.some((it) => ending.has(actionKey(it)))) return;
    // Capture the host before the confirmation: switching the page while the
    // dialog is open must still send the action to the host that listed it.
    const hostApi = apiFor(host.id || pageHostID());
    const q = endConfirmation(items);
    const go = await modal({
      title: q.title, center: true,
      body: h('div', h('ul.rs-end-targets', q.targets.map((text) => h('li', text))), h('p', q.warning)),
      buttons: [{ label: '取消', value: false }, { label: q.ok, value: true, danger: true }],
    });
    if (go !== true) return;
    for (const it of items) ending.add(actionKey(it));
    endingAll = all;
    render(last);
    let done = 0;
    const failures = [];
    try {
      for (const it of items) {
        try {
          if (it.kindKey === 'task') await hostApi.stopTask(it.id, it);
          else await hostApi.deleteTerminal(it.id, it);
          done++;
        } catch (e) { failures.push(`「${it.name}」：${e.message}`); }
      }
      if (!failures.length) {
        const message = all ? `已清理 ${done} 个孤儿终端` : items[0].kindKey === 'task' ? `已停止「${items[0].name}」` : `已关闭「${items[0].name}」`;
        toast(message);
      } else toast(`已处理 ${done}/${items.length} 个；失败：${failures.join('；')}`, 'err', 12000);
    } catch (e) {
      toastError('结束失败：', e);
    } finally {
      for (const it of items) ending.delete(actionKey(it));
      endingAll = false;
      render(last);
    }
  }

  function macArgo() {
    const hr = hostResources();
    const local = hr && Object.prototype.hasOwnProperty.call(hr, 'local') ? hr.local : undefined;
    return host.kind === 'local' ? local?.argo || null : null;
  }

  function render(state) {
    last = state;
    const view = procRows(state.data, state.sparks, { argo: macArgo(), inShell: inNativeShell() });
    status.textContent = state.loading ? '读取中…'
      : state.error ? `读取失败：${state.error}`
        : view?.first ? '已读到内存；CPU 在 5 秒后的下一次读取时出现（CPU 按单核 = 100% 计）'
          : '每 5 秒更新 · CPU 按单核 = 100% 计 · 只在这个标签打开时读取';
    status.classList.toggle('err', !!state.error);
    if (!view) {
      totalCPU.textContent = '—'; totalRSS.textContent = '—'; totalCount.textContent = '— 个进程';
      notesEl.replaceChildren(); delete notesEl.dataset.sig;
      renderOrphans([]);
      renderArgo();
      return;
    }
    totalCPU.textContent = view.total.cpu;
    totalRSS.textContent = view.total.rss;
    totalCount.textContent = `${view.total.processes} 个进程`;
    const keep = new Set(view.rows.map((r) => r.id));
    for (const [id, c] of sparks) if (!keep.has(id)) { c.destroy(); sparks.delete(id); }
    for (const [id, row] of rows) if (!keep.has(id)) { row.el.remove(); rows.delete(id); }
    list.querySelector('.rs-none')?.remove();
    let previous = null;
    for (const r of view.rows) {
      let spark = sparks.get(r.id);
      if (!spark) { spark = createChart({ mini: true }); sparks.set(r.id, spark); }
      if (r.spark) spark.update(r.spark);
      else spark.update({ x: [], unit: 'percent', series: [] });
      const open = expanded.has(r.id);
      let row = rows.get(r.id);
      if (!row) {
        const caret = h('span.rs-caret', { 'aria-hidden': 'true' });
        const name = h('span.rs-name'), cpu = h('span.rs-num'), rss = h('span.rs-num');
        const toggle = h('button.rs-toggle', { type: 'button', onclick: () => {
          if (expanded.has(r.id)) expanded.delete(r.id); else expanded.add(r.id);
          render(last);
        } }, caret, name, h('span.rs-spark', { 'aria-hidden': 'true' }, spark.el), cpu, rss);
        const items = h('div.rs-items');
        row = { el: h('div.rs-row', { role: 'listitem', dataset: { id: r.id } }, toggle, items), toggle, caret, name, cpu, rss, items };
        rows.set(r.id, row);
      }
      row.toggle.setAttribute('aria-expanded', String(open));
      row.toggle.setAttribute('aria-label', `${r.name}${r.project ? `（${r.project}）` : ''}：CPU ${r.cpu}，内存 ${r.rss}，${r.processes} 个进程。${open ? '收起' : '展开'}明细`);
      row.caret.textContent = open ? '▾' : '▸';
      const nameSig = JSON.stringify([r.name, r.project]);
      if (row.nameSig !== nameSig) {
        row.name.replaceChildren(r.name, ...(r.project ? [h('span.rs-project', r.project)] : []));
        row.nameSig = nameSig;
      }
      row.cpu.textContent = r.cpu;
      row.rss.textContent = r.rss;
      row.items.hidden = !open;
      const itemSig = JSON.stringify([r.items, [...ending], endingAll]);
      if (open && row.itemSig !== itemSig) {
        row.items.replaceChildren(...r.items.map((it) => h('div.rs-item', { dataset: { id: it.id, kind: it.kindKey } },
          h('span.rs-kind', it.kind), h('span.rs-name', it.name, it.processes > 1 ? h('span.rs-project', `${it.processes} 个进程`) : null),
          h('span.rs-spark'), h('span.rs-num', it.cpu), h('span.rs-num', it.rss), endButton(it))));
        row.itemSig = itemSig;
      }
      // Keep the same node (and keyboard focus); only move rows whose order changed.
      if (row.el !== (previous ? previous.nextElementSibling : list.firstElementChild)) list.insertBefore(row.el, previous ? previous.nextElementSibling : list.firstElementChild);
      previous = row.el;
    }
    if (!view.rows.length) list.append(h('div.hm-empty.rs-none', '这台主机上没有 Argo 启动的进程'));
    renderOrphans(view.orphans);
    const noteSig = JSON.stringify(view.notes);
    if (notesEl.dataset.sig !== noteSig) { notesEl.replaceChildren(...view.notes.map((n) => h('div', n))); notesEl.dataset.sig = noteSig; }
    renderArgo();
  }

  // ---------- FT65-05: Argo's own parts (this window only) ----------
  let releasing = false;
  let argoSig = '';
  function renderArgo() {
    // The parts render on the machine showing this page: in the Mac shell
    // that is the Mac (shown with its Argo row), in a browser this page.
    if (inNativeShell() ? host.kind !== 'local' : host.source.kind !== 'api') { argoEl.replaceChildren(); argoSig = ''; return; }
    const t = liveTerminals();
    const p = argoParts({ editors: frameCount(), editorShown: !!editorSource(), tabs: tabCount(), terminals: t.live, terminalMax: t.max, inShell: inNativeShell() });
    const can = releaseKinds().length > 0;
    const sig = JSON.stringify([p, can, releasing]);
    if (sig === argoSig) return;
    argoSig = sig;
    put(argoEl,
      h('div.rs-argo-line', { title: p.title },
        h('span.rs-kind', inNativeShell() ? 'Argo 本窗口' : '本页面'), h('span.rs-argo-parts', p.text)),
      can ? h('button.btn.sm', {
        type: 'button', disabled: releasing,
        title: '只释放看不见、没有未保存改动、没在使用的；再打开时重新加载',
        onclick: release,
      }, releasing ? '释放中…' : '释放后台的') : null);
  }
  async function release() {
    if (releasing) return;
    releasing = true; renderArgo();
    try { toast(releaseText(await releaseBackground())); }
    finally { releasing = false; renderArgo(); }
  }

  // ---------- space summary (this window's host only) ----------
  let scanSeq = 0;
  async function scanSpace() {
    const my = ++scanSeq;
    const refresh = h('button.btn.sm', { type: 'button', onclick: scanSpace }, '刷新');
    const clean = h('button.btn.sm', {
      type: 'button', title: '打开工作树管理的「陈旧可删」筛选；删除前仍逐项确认',
      onclick: () => { close?.(); openWorktrees({ filter: 'stale' }); },
    }, icon('worktree'), '清理工作区');
    if (host.id ? host.id !== activeHostID() : host.source.kind !== 'api') {
      spaceEl.replaceChildren(h('div.rs-space-line', '空间统计只统计本窗口的主机；到那台主机的窗口里查看'));
      return;
    }
    const hostApi = apiFor(host.id || pageHostID());
    spaceEl.replaceChildren(h('div.rs-space-line', '空间：扫描中…'), h('div.rs-space-actions', clean));
    const [listRes, ...usages] = await Promise.all([
      hostApi.worktrees('all').catch(() => null),
      ...app.workspaces.map((w) => hostApi.checkpointUsage(w.id).catch(() => null)),
    ]);
    if (my !== scanSeq) return;
    const s = spaceSummary(listRes, usages, Date.now());
    spaceEl.replaceChildren(
      h('div.rs-space-line',
        listRes ? `worktree ${s.worktrees} 个（linked ${s.linked}）· 共 ${s.size}${s.unmeasured ? `（${s.unmeasured} 个未计算）` : ''}` : 'worktree：读取失败',
        ` · 检查点 ${s.checkpoints}（${s.refs} 个）${s.failed ? `，${s.failed} 个工作区读取失败` : ''}`,
        ` · 陈旧可删 ${s.stale} 个 · 扫描于 ${clockText(s.at)}`),
      h('div.rs-space-actions', refresh, clean));
  }

  function subscribe() {
    off?.();
    for (const c of sparks.values()) c.destroy();
    sparks.clear();
    rows.clear();
    list.replaceChildren();
    off = subscribeHostProcesses(host.source, procsFeed, render);
    scanSpace();
  }
  subscribe();
  return {
    setHost(next) { host = next; expanded.clear(); subscribe(); },
    destroy() { off?.(); off = null; scanSeq++; for (const c of sparks.values()) c.destroy(); sparks.clear(); },
  };
}

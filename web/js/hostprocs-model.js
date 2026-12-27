// 「资源」 tab (U166) without DOM: rows from GET /api/host/processes, each
// row's short CPU history for its sparkline, the space summary from the
// worktree listing and checkpoint usage, and what the platform cannot show.
import { formatValue } from './chart-model.js';

export const SPARK_POINTS = 60; // 5 minutes at the 5 s poll

const bytes = (v) => formatValue(v, 'bytes');
// Process CPU is per core like top: 100% is one busy core.
export const cpuText = (v) => (Number.isFinite(v) ? `${v >= 100 ? Math.round(v) : v.toFixed(1)}%` : '—');

// groupsOf names every group of an answer. Another host's answer comes
// through the Mac shell as numbers only (BG46-01): no ids, no names, so a
// workspace is 「工作区 N」 by its position and 共用 / 其他 by their place in
// the answer. `named` says whether any real name arrived.
function groupsOf(data) {
  const ws = (data.workspaces || []).map((g, i) => ({ ...g, id: g.id ?? `ws#${i}`, name: g.name ?? `工作区 ${i + 1}` }));
  const fixed = (g, id, name) => (g ? { ...g, id: g.id ?? id, name: g.name ?? name } : null);
  return { ws, shared: fixed(data.shared, 'shared', '共用'), other: fixed(data.other, 'other', '其他'),
    named: (data.workspaces || []).some((g) => g.name) || !!data.shared?.name };
}

// The feed's reducer: keep the last SPARK_POINTS CPU readings per row id.
// Rows that left the answer drop their history, so a tab left open for a day
// holds at most rows × SPARK_POINTS numbers.
export const procsFeed = {
  initial: { sparks: {} },
  reduce(state, data) {
    const at = Date.parse(data.at) || 0;
    const sparks = {};
    const { ws, shared, other } = groupsOf(data);
    for (const g of [...ws, shared, other].filter(Boolean)) {
      const prev = state.sparks?.[g.id] || [];
      const next = Number.isFinite(g.cpu) ? [...prev, [at, g.cpu]] : prev;
      sparks[g.id] = next.length > SPARK_POINTS ? next.slice(next.length - SPARK_POINTS) : next;
    }
    return { sparks };
  },
};

const KIND = { terminal: '终端', agent: 'Agent', task: '后台任务', vscode: 'VS Code', ptyd: 'ptyd', loomd: 'Argo 服务', argo: 'Argo' };

function row(g, sparks) {
  const pts = sparks?.[g.id] || [];
  return {
    id: g.id, name: g.name, project: g.project || '',
    cpu: cpuText(g.cpu), rss: bytes(g.rss), processes: g.processes || 0,
    spark: pts.length > 1 ? { x: pts.map((p) => p[0]), unit: 'percent', series: [{ key: g.id, label: g.name, color: 'var(--data-1)', area: true, values: pts.map((p) => p[1]) }] } : null,
    items: (g.items || []).map((it) => {
      const kindKey = it.kind;
      const orphan = kindKey === 'terminal' && it.orphan === true;
      const canEnd = ['terminal', 'agent', 'task'].includes(kindKey) && !!it.id && Number.isInteger(it.pid) && it.pid > 0 && !!it.start && (kindKey !== 'agent' || !!it.run);
      return {
        kind: KIND[kindKey] || kindKey, kindKey, id: it.id, run: it.run || '', pid: it.pid || 0, start: it.start || '',
        name: it.name || KIND[kindKey] || kindKey, workspace: orphan ? `原工作区 ${it.ws || '未知'}（已失效）` : g.name,
        orphan, canEnd,
        cpu: cpuText(it.cpu), rss: bytes(it.rss), processes: it.processes || 0,
      };
    }),
  };
}

// procRows is the tab: the total line, workspace rows (heaviest first, as the
// server sorted them), then 共用 and 其他 when they have anything. `argo` is
// the Mac shell's own process (the local sample) when the host shown is this
// Mac: it joins 共用 as a display row and is not part of the server's total.
export function procRows(data, sparks, { argo = null, inShell = false } = {}) {
  if (!data) return null;
  const named = groupsOf(data);
  const shared = { ...named.shared, items: [...(named.shared?.items || [])] };
  if (argo) {
    shared.items.push({ kind: 'argo', name: 'Argo（Mac 壳主进程，不含网页进程）', cpu: argo.cpuPercent, rss: argo.rssBytes, processes: 1 });
  }
  const groups = [...named.ws, shared, named.other].filter((g) => g?.items?.length);
  const t = data.total || {};
  const rows = groups.map((g) => row(g, sparks));
  // Orphans have their own actionable section instead of hiding among the
  // deleted-workspace rows. Their CPU/RSS still belong to the total above.
  const orphans = rows.flatMap((r) => r.items.filter((it) => it.orphan));
  for (const r of rows) r.items = r.items.filter((it) => !it.orphan);
  return {
    total: { cpu: cpuText(t.cpu), rss: bytes(t.rss), processes: t.processes || 0, cpus: data.cpus || 0 },
    rows, orphans,
    notes: [...notes(data.unsupported || [], inShell), ...(named.named || !groups.length ? [] : ['另一台主机只经 Mac 壳转来数字，不显示工作区、任务和 Agent 的名字；要看名字请到那台主机的窗口'])],
    first: !(data.spanSec > 0),
    anonymous: !named.named && groups.length > 0,
  };
}

// endConfirmation names every object and its workspace before an irreversible
// resource action. Agent termination explicitly calls out the live turn: the
// saved conversation can be continued, but the current turn's context cannot.
export function endConfirmation(items) {
  const batch = items.length > 1;
  const first = items[0];
  const title = batch ? `结束全部 ${items.length} 个孤儿终端？` : `结束${first?.kind || '会话'}？`;
  const targets = items.map((it) => `${it.kind}「${it.name}」 · 所属工作区：${it.workspace}`);
  const warning = items.some((it) => it.kindKey === 'agent')
    ? '运行中的 Agent 会丢失当前回合上下文；已经保存在会话库的对话可以续接。'
    : batch ? '这些终端中的进程都会结束，未保存的终端状态无法恢复。'
      : first?.kindKey === 'task' ? '将复用后台任务的停止流程；正在执行的命令会结束。'
        : '终端中的进程会结束，未保存的终端状态无法恢复。';
  return { title, targets, warning, ok: batch ? '全部结束' : '结束' };
}

// notes says what is not counted and why, instead of a silent zero.
export function notes(unsupported, inShell) {
  const out = [];
  if (unsupported.includes('processCPU')) out.push('这台主机（macOS）不提供进程 CPU，只显示内存');
  if (unsupported.includes('browser')) {
    out.push(inShell
      ? '浏览器标签页在 Mac 壳的 WebKit 网页进程里渲染：macOS 不公开这些进程，未统计'
      : '浏览器标签页由你的浏览器渲染，不在这台主机上，未统计');
  }
  return out;
}

// spaceSummary adds up the worktree listing (GET /api/worktrees?project=all)
// and the checkpoint usage of every workspace. Sizes the listing could not
// measure are counted, not guessed.
export function spaceSummary(list, usages, at) {
  const entries = list?.worktrees || [];
  let size = 0, unmeasured = 0;
  for (const e of entries) {
    if (Number.isFinite(e.sizeBytes)) size += e.sizeBytes;
    else unmeasured++;
  }
  let ckpt = 0, refs = 0, failed = 0;
  for (const u of usages) {
    if (!u) { failed++; continue; }
    ckpt += u.bytes || 0;
    refs += u.refs || 0;
  }
  return {
    worktrees: entries.length,
    linked: entries.filter((e) => !e.main).length,
    stale: entries.filter((e) => e.safe && e.stale).length,
    size: bytes(size), unmeasured,
    checkpoints: bytes(ckpt), refs, failed,
    at,
  };
}

// FT65-05: Argo's own parts, counted by the page (no private API): live
// editor iframes (all but the shown one are hidden), the shell's web tabs of
// this workspace, live terminal xterms. They all render in the page's
// WebContent processes, which the public API cannot measure one by one.
export function argoParts({ editors, editorShown, tabs, terminals, terminalMax, inShell }) {
  const hasEditors = editors !== undefined && editors !== null;
  const hidden = hasEditors ? Math.max(0, editors - (editorShown ? 1 : 0)) : 0;
  const text = [
    hasEditors ? `编辑器 ${editors} 个${hidden ? `（隐藏 ${hidden} 个）` : ''}` : '',
    inShell ? `网页标签 ${tabs} 个` : '',
    `实时终端 ${terminals} 个`,
  ].filter(Boolean).join(' · ');
  const where = hasEditors
    ? (inShell ? '编辑器、网页标签和终端都在 Mac 壳的 WebKit 网页进程里渲染' : '编辑器和终端都在你浏览器的这个标签页里渲染')
    : (inShell ? '网页标签和终端都在 Mac 壳的 WebKit 网页进程里渲染' : '终端都在你浏览器的这个标签页里渲染');
  return {
    text, hidden,
    title: `${where}；公开 API 拿不到这些网页进程各自的内存，这里只数个数。实时终端最多 ${terminalMax} 个，超出的最久未用的先释放`,
  };
}

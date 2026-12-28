// Review board (UT-07): every task family of a team on one line — rounds,
// state, commits, +/− lines and the latest report — with its report, changes
// and transcript one click away, and 「依次打开改动」 for the selected rows.
// No permanent panel: a 「审阅台」 button next to the team title opens a
// dialog; the queue continues from the command palette (「审阅台：打开下一个改动」).
import { h, icon, asset, ensureStylesheet, store, morph } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app, hostFocused, stillFocused } from './state.js';
import { storageSlot } from './host-storage.js';
import { register, shortcutOf } from './commands.js';
import { modal, toast, toastError } from './ui.js';
import { errorLine } from './error-model.js';
import { fullText } from './time-text.js';
import { teamHeaderExtras, contextOfRun } from './agents.js';
import { openTranscript } from './team.js';
import { deferRender } from './press.js';
import { previewArtifact } from './images.js';
import * as B from './board-model.js';
import { createVisiblePoller, bindPageVisibility } from './polling.js';

// ---------- 依次打开改动 ----------
let queue = null; // {hostID, wsID, ctx, q: reviewQueue}

function inWorkspace(repo) { return !!app.ws?.roots?.some((r) => r.path === repo); }

async function openTarget(ctx, t, scope = null) {
  if (scope && !stillFocused(scope)) { toast('已切换到其他主机或工作区，未打开改动', 'warn'); return false; }
  if (!inWorkspace(t.repo)) { toast(`「${t.name}」的仓库不在当前工作区，先在左侧把它加入项目`, 'warn'); return false; }
  try {
    const { openReview } = await import('./review.js');
    if (scope && !stillFocused(scope)) return false;
    return await openReview(ctx, { mode: 'refs', repo: t.repo, base: t.base, head: t.head });
  } catch (err) { toastError('打开改动失败：', err); return false; }
}

async function openNext() {
  if (queue && !stillFocused(queue)) {
    toast('待打开的改动属于另一台主机或工作区，请先切回对应工作区', 'warn');
    return;
  }
  const activeQueue = queue;
  const step = activeQueue?.q.next();
  if (!step) { queue = null; toast('审阅台：选中的改动都已打开'); return; }
  const { ctx, hostID, wsID } = activeQueue;
  if (!activeQueue.q.left) queue = null;
  if (await openTarget(ctx, step.item, { hostID, wsID })) {
    toast(step.n < step.total ? `改动 ${step.n}/${step.total}：${step.item.name}。下一个：${shortcutOf('commandPalette')}「审阅台：打开下一个改动」` : `改动 ${step.n}/${step.total}：${step.item.name}（最后一个）`);
  }
}

register('taskBoardNext', {
  title: '审阅台：打开下一个改动', run: () => openNext(), icon: 'diff', category: 'Agent',
  enabled: () => !!queue?.q.left && stillFocused(queue),
  why: () => (queue?.q.left && !stillFocused(queue) ? '待打开的改动属于另一台主机或工作区' : '没有待打开的改动：先在审阅台里点「依次打开改动」'),
});

// ---------- merge into an integration checkout (UT-10) ----------
const MERGE_INTO = 'loom.board.mergeInto'; // last target per repository
function mergeDialog(row, hostID = activeHostID(), hostApi = apiFor(hostID)) {
  const w = row.worktree;
  const slot = storageSlot(MERGE_INTO, hostID);
  const last = store.get(slot, {});
  const into = h('input.text', { id: 'board-merge-into', type: 'text', spellcheck: 'false', value: last[w.repo] || '', placeholder: '集成工作树路径，例如 …/worktrees/integrate-next', 'aria-label': '合并到哪个检出' });
  const err = h('div.error-text', { role: 'alert' });
  let busy = false;
  return modal({
    title: `合并「${row.name}」`, center: true,
    body: h('div.race-pick',
      h('p', `把分支 ${w.branch} 用 git merge --no-ff 合并到下面这个检出当前所在的分支。`),
      h('div.form-row', h('label', { for: 'board-merge-into' }, '目标检出'), into),
      h('p.hint', '目标必须是同一个仓库的检出、干净、在分支上、没有未结束的写入任务；任务工作树也必须都已提交。冲突会自动中止，目标恢复原样。成功后审查状态记为「已合入」。'),
      err),
    buttons: [{ label: '取消', value: null }, { label: '合并', primary: true, onClick: async () => {
      if (busy) return false;
      const path = into.value.trim();
      if (!path) { err.textContent = '请填写目标检出的路径'; into.focus(); return false; }
      busy = true; err.textContent = '正在合并…';
      try {
        const res = await hostApi.mergeTask(row.latest, path);
        store.set(slot, { ...store.get(slot, {}), [w.repo]: path });
        return res;
      } catch (e) { busy = false; err.textContent = errorLine(e); return false; }
    } }],
    init: (ctl) => { ctl.box.classList.add('race-pick-dialog'); setTimeout(() => into.focus(), 0); },
  });
}

// ---------- dialog ----------
function boardRow(row, { selected, onSelect, actions, merge }) {
  const can = B.reviewable(row);
  const box = h('input', {
    type: 'checkbox', checked: can && selected.has(row.family), disabled: !can || undefined,
    'aria-label': `把 ${row.name} 加入依次打开`, title: can ? '加入「依次打开改动」' : '这个任务没有可对比的工作树',
    onchange: (e) => onSelect(row.family, e.target.checked),
  });
  const w = row.worktree;
  const summary = B.summaryText(row);
  const lvl = B.boardLevelBadge ? B.boardLevelBadge(row) : '';
  const depth = Number.isInteger(row.treeDepth) && row.treeDepth > 0 ? row.treeDepth : 0;
  return h('tr', { key: row.family, dataset: { family: row.family } },
    h('td', box),
    h('td.nm', {
      style: depth > 0 ? { paddingLeft: `${8 + depth * 16}px` } : undefined,
      title: `${row.name} · ${row.cli}${lvl ? ' · ' + lvl : ''}\n任务族 ${row.family}，最新 ${row.latest}${w ? `\n分支 ${w.branch}（base ${w.base}）${w.adopted ? '，接管的已有工作树' : ''}` : ''}`,
    },
      depth > 0 ? h('span.board-tree-branch', { 'aria-hidden': 'true' }, '└ ') : null,
      lvl ? h('span.level-badge.level-' + row.level, lvl) : null,
      h('b', row.name), h('span.rc', row.cli)),
    h('td.num', { title: `共 ${row.rounds} 轮` }, String(row.rounds)),
    h('td', h('span.tc-badge.' + B.stateTone(row), B.stateText(row))),
    h('td.num', B.durationText(row.durationSec)),
    h('td.num' + (w ? '' : '.dim'), w && !row.statsError ? String(w.commits) : '—'),
    h('td.num' + (w ? '' : '.dim'), w && !row.statsError ? String(w.total.files) : '—'),
    h('td.num' + (w ? '' : '.dim'), { title: '相对 base 的全部改动（含未提交）' }, B.changesText(row)),
    h('td.num' + (w?.uncommitted?.files ? '' : '.dim'), B.uncommittedText(row)),
    h('td.sum', { title: summary }, summary),
    h('td.board-review',
      (({ text, tone, title }) => h('span.tc-badge.' + tone, { title }, text))(B.reviewCell(row)),
      row.review && !row.reviewError ? [
        row.review.head ? h('div.board-review-meta', h('code', { title: '记录 head：' + row.review.head }, 'head ' + row.review.head.slice(0, 8))) : null,
        row.review.at ? h('div.board-review-meta', h('time', { datetime: row.review.at, title: row.review.at }, fullText(row.review.at))) : null,
      ] : null),
    merge ? h('td', { key: 'merge' }, h('span.tc-badge.' + merge.tone, { title: merge.title }, merge.text)) : null,
    h('td', { key: 'acts' }, h('div.acts', actions(row))));
}

export function openBoard(p) {
  ensureStylesheet('race', asset('/css/race.css'));
  const run = p.run;
  const hostID = p.hostID || p.agent?.hostID || activeHostID();
  const wsID = p.ws || p.agent?.ws || app.wsId;
  const hostApi = apiFor(hostID);
  const scope = { hostID, wsID };
  const ctx = contextOfRun(run);
  let rows = null, unreadable = [], error = '', closed = false, ctl = null;
  let selected = null; // families; filled with every reviewable row on the first read
  let preflight = null, checking = false, preflightError = '';
  let reviewFilter = 'all';
  let visibleReviewable = [];
  let lastPairsKey = '';
  let lastPollSig = '';
  const visibleRows = () => B.reviewRows(rows, reviewFilter);
  const filter = h('select', { 'aria-label': 'LD 审查记录筛选',
    onchange: (e) => { reviewFilter = e.target.value; draw(); },
  }, B.REVIEW_FILTERS.map(([value, text]) => h('option', { value, selected: value === reviewFilter }, text)));
  const filterCount = h('span.hint', { role: 'status', 'aria-live': 'polite' });
  const filterBar = h('div.board-foot.board-filter', { key: 'filter' }, h('label', 'LD 审查记录 ', filter), filterCount);
  const note = h('p.team-note', { key: 'note' }, '记录按任务族保存；适用版本见记录 head，最新轮次与当前分支的审查范围请查看原报告。');
  const allBox = h('input', {
    type: 'checkbox', 'aria-label': '全选可对比的任务',
    onchange: (e) => {
      for (const r of visibleReviewable) {
        if (e.target.checked) selected.add(r.family);
        else selected.delete(r.family);
      }
      draw();
    },
  });
  const th = (t, title) => h('th', { scope: 'col', title }, t);
  const mergeTh = th('合并', '合并预检：与目标分支、与其他任务分支（只看已提交）');
  const viewTh = th('查看');
  const theadRow = h('tr',
    h('th', { scope: 'col' }, allBox),
    th('任务'), th('轮次'), th('状态'), th('用时', '所有轮次的运行时间'),
    th('提交'), th('文件'), th('+/−'), th('未提交'),
    th('汇报', '最新一轮的 worker 汇报'),
    th('LD 审查记录', '任务族的记录；适用版本见记录 head，审查范围见原报告'),
    viewTh);
  const tbody = h('tbody');
  const scrollWrap = h('div.race-scroll', { key: 'scroll' },
    h('table.race-table.board-table',
      h('caption.sr-only', '审阅台：每个任务一行'),
      h('thead', theadRow),
      tbody));
  const emptyFilterMsg = h('p.team-msg', { key: 'empty-filter', role: 'status' }, '没有匹配的 LD 审查记录。');
  const statusMsg = h('div.team-msg', { key: 'msg' }, '正在读取…');
  const body = h('div.race-body', { dataset: { draft: 'off' } }, statusMsg);
  const actions = (row) => [
    h('button.btn.sm', { key: 'report', type: 'button', title: '在团队里打开最新一轮的状态与汇报', 'aria-label': `${row.name} 的汇报`,
      onclick: () => { ctl?.close(null); p.openMember('task:' + row.latest); } }, '汇报'),
    B.reviewable(row) ? h('button.btn.sm', { key: 'diff', type: 'button', title: '查看任务分支相对基线的改动', 'aria-label': `查看 ${row.name} 的改动`,
      onclick: () => { ctl?.close(null); openTarget(ctx, B.reviewTarget(row), scope); } }, icon('diff'), '改动') : null,
    B.mergeable(row) ? h('button.btn.sm', { key: 'merge', type: 'button', title: '把这个任务的分支合并到一个集成工作树', 'aria-label': `合并 ${row.name}`,
      onclick: async () => { const res = await mergeDialog(row, hostID, hostApi); if (res?.commit) { toast(`已把 ${res.branch} 合并到 ${res.target}（${res.commit.slice(0, 8)}）`); if (!closed) load(); } } }, '合并到…') : null,
    row.reportFile ? h('button.btn.sm', { key: 'artifact', type: 'button', title: row.reportFile + '\nworker 写的长报告', 'aria-label': `${row.name} 的报告文件`,
      onclick: () => { ctl?.close(null); previewArtifact({ hostID, ws: wsID, ctx, path: row.reportFile, terminal: p.agent?.terminal }).catch((err) => toastError('', err)); } }, '报告') : null,
    h('button.btn.sm', { key: 'transcript', type: 'button', title: '在 Lead 终端旁用只读窗格滚动最新一轮的过程', 'aria-label': `${row.name} 的过程`,
      onclick: () => { ctl?.close(null); if (p.agent) openTranscript(row.latest, p.agent); } }, '过程'),
  ];
  const queueLabel = document.createTextNode('依次打开改动（0）');
  const queueButton = h('button.btn.sm.primary', { type: 'button', onclick: () => {
    const items = B.queueOf(visibleRows(), selected);
    if (!items.length) return;
    queue = { hostID, wsID, ctx, q: B.reviewQueue(items) };
    ctl?.close(null);
    openNext();
  } }, icon('diff'), queueLabel);
  const queueFoot = h('div.board-foot', { key: 'queue-foot' }, queueButton,
    h('span.hint', `依次查看所选任务的分支改动。用 ${shortcutOf('commandPalette')}「审阅台：打开下一个改动」继续。`));
  // FT30-02: on demand only — a preflight runs one git merge-tree per
  // branch and per pair of branches.
  const into = h('input.text.board-into', { type: 'text', spellcheck: 'false', placeholder: '目标分支（默认各自的 base）', 'aria-label': '合并预检的目标分支' });
  const preflightLabel = document.createTextNode('合并预检');
  const preflightButton = h('button.btn.sm', { type: 'button', title: '用 git merge-tree 预算每个已结束任务的分支与目标分支、以及分支之间是否冲突；只读，不动任何检出',
    onclick: async () => {
      if (checking) return;
      checking = true; preflightError = ''; draw();
      try {
        preflight = await hostApi.taskPreflight(run, into.value.trim() || undefined);
        B.rememberPreflight(preflight, rows, hostID);
        if (!closed && hostFocused(hostID)) p.render?.();
      } catch (e) { preflightError = '合并预检失败：' + errorLine(e); }
      checking = false; draw();
    } }, icon('branch'), preflightLabel);
  const preflightFoot = h('div.board-foot', { key: 'preflight-foot' }, preflightButton, into);
  const unsupportedMsg = h('div.team-msg', { key: 'unsupported', role: 'status' });
  const pairsList = h('ul.race-plan');
  const pairsBox = h('div.board-pairs', { key: 'pairs' }, h('div.team-msg', '任务分支之间互相冲突：'), pairsList);
  const preflightErrEl = h('div.error-text', { key: 'pf-err', role: 'alert' });
  const unreadableEl = h('div.team-msg.err', { key: 'unreadable' });
  const errorEl = h('div.error-text', { key: 'error', role: 'alert' });
  const onRowSelect = (fam, on) => { if (on) selected.add(fam); else selected.delete(fam); draw(); };
  const draw = () => {
    if (closed) return;
    if (deferRender(draw)) return;
    if (!rows) {
      statusMsg.classList.toggle('err', !!error);
      statusMsg.textContent = error || '正在读取…';
      morph(body, [statusMsg], { hold: 'none' });
      return;
    }
    if (!rows.length) {
      statusMsg.classList.toggle('err', false);
      statusMsg.textContent = '这个团队还没有后台任务。';
      morph(body, [statusMsg], { hold: 'none' });
      return;
    }
    const filterFocused = document.activeElement === filter;
    const visible = visibleRows();
    visibleReviewable = [];
    const reviewableSet = new Set();
    let selectedCount = 0;
    for (let i = 0; i < visible.length; i++) {
      const r = visible[i];
      if (B.reviewable(r)) {
        visibleReviewable.push(r);
        reviewableSet.add(r.family);
        if (selected.has(r.family)) selectedCount++;
      }
    }
    filterCount.textContent = `显示 ${visible.length}/${rows.length} 个任务族 · 已选 ${selectedCount} 个可对比任务`;
    queueButton.disabled = !selectedCount;
    queueLabel.nodeValue = `依次打开改动（${selectedCount}）`;
    const allDisabled = !visibleReviewable.length;
    allBox.checked = visibleReviewable.length > 0 && selectedCount === visibleReviewable.length;
    allBox.indeterminate = selectedCount > 0 && selectedCount < visibleReviewable.length;
    allBox.disabled = allDisabled;
    if (allDisabled) allBox.setAttribute('disabled', '');
    else allBox.removeAttribute('disabled');
    if (preflight) {
      if (mergeTh.parentNode !== theadRow) theadRow.insertBefore(mergeTh, viewTh);
    } else if (mergeTh.parentNode === theadRow) {
      mergeTh.remove();
    }
    const names = new Map();
    for (let i = 0; i < rows.length; i++) names.set(rows[i].family, rows[i].name);
    const orderedVisible = B.boardTreeRows ? B.boardTreeRows(visible) : visible;
    morph(tbody, orderedVisible.map((row) => boardRow(row, {
      selected, actions, merge: B.preflightCell(row.family, preflight, names), onSelect: onRowSelect,
    })), { freeze: 'all' });
    for (const tr of tbody.childNodes) {
      if (tr.getAttribute?.('aria-hidden') === 'true') continue;
      const fam = tr.dataset?.family;
      if (!fam) continue;
      const box = tr.childNodes?.[0]?.childNodes?.[0];
      if (!box) continue;
      const can = reviewableSet.has(fam);
      box.checked = can && selected.has(fam);
      box.disabled = !can;
    }
    preflightButton.disabled = checking;
    preflightLabel.nodeValue = checking ? '预检中…' : '合并预检';
    const rawPairs = preflight?.pairs || [];
    let pairsKey = '';
    if (rawPairs.length) {
      for (let i = 0; i < rawPairs.length; i++) {
        const x = rawPairs[i];
        pairsKey += `${names.get(x.a) || x.a}\0${names.get(x.b) || x.b}\0${x.error || ''}\0${(x.files || []).join('、')}\n`;
      }
      if (pairsKey !== lastPairsKey) {
        lastPairsKey = pairsKey;
        pairsList.replaceChildren(...rawPairs.map((x) =>
          h('li', `「${names.get(x.a) || x.a}」×「${names.get(x.b) || x.b}」：${x.error ? '无法预检：' + x.error : x.files.join('、')}`)));
      }
    } else if (lastPairsKey) {
      lastPairsKey = '';
      pairsList.replaceChildren();
    }
    const kids = [filterBar, note, scrollWrap];
    if (!visible.length) kids.push(emptyFilterMsg);
    kids.push(queueFoot, preflightFoot);
    if (preflight && !preflight.supported) {
      unsupportedMsg.textContent = `这台主机的 git 太旧（需要 2.38+，现在 ${preflight.git || '未知'}），无法预检`;
      kids.push(unsupportedMsg);
    }
    if (rawPairs.length) kids.push(pairsBox);
    if (preflightError) { preflightErrEl.textContent = preflightError; kids.push(preflightErrEl); }
    if (unreadable.length) {
      unreadableEl.title = unreadable.join('\n');
      unreadableEl.textContent = `跳过 ${unreadable.length} 条损坏的任务记录`;
      kids.push(unreadableEl);
    }
    if (error) { errorEl.textContent = error; kids.push(errorEl); }
    morph(body, kids, { hold: 'none' });
    if (filterFocused) filter.focus({ preventScroll: true });
  };
  const poller = createVisiblePoller({
    load: () => hostApi.taskBoard(run),
    onData: (r) => {
      const nextRows = r.rows || [];
      const nextUnreadable = r.unreadable || [];
      const nextSig = JSON.stringify([nextRows, nextUnreadable]);
      const unchanged = rows !== null && !error && nextSig === lastPollSig;
      lastPollSig = nextSig;
      rows = nextRows;
      unreadable = nextUnreadable;
      error = '';
      if (!selected) selected = new Set(rows.filter(B.reviewable).map((x) => x.family));
      if (!unchanged) draw();
      return B.boardSettled(rows) ? null : 5000;
    },
    onError: (e) => { error = '读取失败：' + errorLine(e); draw(); return 5000; },
  });
  const load = () => poller.refresh();
  const unbindVisibility = bindPageVisibility(poller);
  const cleanup = () => { if (closed) return; closed = true; unbindVisibility(); };
  modal({
    title: '审阅台', center: true, body,
    buttons: [{ label: '关闭', value: null }],
    init: (c) => { ctl = c; c.box.classList.add('race-dialog', 'board-dialog'); },
    onDispose: cleanup,
  }).then(cleanup);
  return poller.start();
}

// The team title's 「审阅台」 button, once the team has background tasks.
teamHeaderExtras.push((p, d) => {
  if (!d?.members?.some((m) => m.task)) return null;
  return h('button.ledger-pill', { type: 'button', title: '每个后台任务一行：轮次、状态、提交、改动行数、汇报；可依次打开改动', 'aria-label': '打开审阅台',
    onclick: (e) => { e.stopPropagation(); openBoard(p); } }, '审阅台');
});

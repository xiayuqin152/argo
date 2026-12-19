// Workspace checkpoints (docs/api.md v1.31): every Git repository a workspace
// watches is snapshotted together, without touching HEAD, the branch, the real
// index, the stash or the working tree. A restore writes the working tree,
// and the index only when the user ticks 「同时重置暂存区」; it never moves
// HEAD or the branch, and the confirmation says so when they moved since. The
// UI is on-demand: two palette commands, entries in the existing workspace
// menu, and popup dialogs. There is no permanent panel or sidebar.
import { h, icon, asset, ensureStylesheet, bus } from './util.js';
import { apiFor, api } from './api.js';
import { activeHostID, clientFor, HostScopedMap } from './host-client.js';
import { fileURL } from './images-model.js';
import { mediaURL } from './page-key.js';
import { isImagePath } from './image-diff-core.js';
import { createImageDiff } from './image-diff-view.js';
import { app, focusRef, isFocusedWs, stillFocused } from './state.js';
import { noRepoToast } from './repo-hint.js';
import { syncCheckpointSettings, updateCheckpointSettings } from './checkpoint-settings.js';
import { hostState } from './host-settings.js';
export { syncCheckpointSettings } from './checkpoint-settings.js';
import { paneOf } from './terminals.js';
import { register } from './commands.js';
import { modal, toast, promptDialog, toastError } from './ui.js';
import { showError, errorView } from './error-detail.js';
import { errorLine } from './error-model.js';
import { rootKey, contextRoots } from './contexts.js';
import { openReview } from './review.js';
import { openCheckpointComparison, snapshotPicker } from './checkpoint-compare.js';
import { originText, sizeText, driftLines, agentMessage, stagedRefs, pruneSummary, timeText, deltaText, restoreLabel, userNote, costText, groupByDir, restorePaths, skippedDirsText, autoHintRun, untrackedText, confirmedFiles, unconfirmedReason } from './checkpoints-model.js';
import { isDeliveryUnknown, queuedMessage, nativeLabel } from './delivery-model.js';

const TRIGGER = { manual: '手动', auto: '自动', restore: '恢复前' };
const triggerText = (t) => TRIGGER[t] || t;
// Every request of a checkpoint dialog goes to the host of the workspace it was
// opened for, even when the page shows another host by the time it is sent.
const wsApi = (ws) => apiFor(ws?.hostID || activeHostID());
const IGNORED = '不包含 .gitignore 忽略的文件（如 .env、node_modules、构建产物）：检查点不记录它们，恢复也不改动它们。';
const repoLabel = (cp) => (cp.repos || []).map((r) => r.name).join('、') || '（无仓库）';
const fileCount = (cp) => cp.repos.reduce((n, r) => n + (r.files || 0), 0);
const filesText = (n) => (n ? `${n} 个未提交改动` : '无未提交改动');
const AUTO_OFF = '自动检查点没有开启，Agent 改文件前不会自动存档。';

// D73: the one-time 「开启自动检查点？」 prompt is answered once — by either
// of its buttons or by turning the switch on anywhere (loomd records it, so
// it holds per host, not per page origin).
const dropAutoHint = () => document.querySelectorAll('.pane-ck-hint').forEach((e) => e.remove());
export async function answerAutoHint(hostID = activeHostID()) {
  const host = hostState(hostID), version = host.readVersion;
  await updateCheckpointSettings({ hintAnswered: true }, hostID);
  if (hostID === activeHostID() && host.readVersion === version) dropAutoHint();
}

export async function enableAutoCheckpoints(hostID = activeHostID()) {
  const host = hostState(hostID), version = host.readVersion;
  const v = await updateCheckpointSettings({ auto: true }, hostID);
  if (hostID === activeHostID() && host.readVersion === version) dropAutoHint();
  return v;
}

// E2E/debug evidence: the exact review request the page would hand to VS Code.
let lastCompare = null;
export const lastComparison = () => lastCompare;

export async function createCheckpoint(ws = app.ws, { silent = false, note = '' } = {}) {
  if (!ws) { toast('先选择一个工作区', 'warn'); return null; }
  const hostID = ws.hostID || activeHostID();
  const counts = checkpointCounts.bound(hostID);
  try {
    const res = await apiFor(hostID).createCheckpoint(ws.id, note ? { note } : {});
    const cp = res?.checkpoint;
    if (res?.unchanged) {
      if (!silent) toast('内容没有变化，未新建检查点');
    } else if (cp) {
      if (counts.has(ws.id)) counts.set(ws.id, (counts.get(ws.id) || 0) + 1);
      const skipped = (cp.skipped || []).length;
      const extra = skipped ? `，${skipped} 个仓库被跳过` : '';
      if (!silent) toast(`已创建检查点：${cp.repos.length} 个仓库，${cp.files} 个文件${extra}`);
    }
    return res;
  } catch (e) {
    if (!silent && e?.status === 400 && /没有可检查的 Git 仓库/.test(e.message)) noRepoToast('创建检查点失败：' + errorLine(e));
    else if (!silent) toastError('创建检查点失败：', e);
    throw e;
  }
}

export async function createManualCheckpoint(ws = app.ws) {
  try { return await createCheckpoint(ws); } catch { return null; }
}

const openingCheckpoints = new Set();

export async function openCheckpoints(ws = app.ws) {
  ensureStylesheet('checkpoints', asset('/css/checkpoints.css'));
  const hostID = ws?.hostID || activeHostID(), hostApi = apiFor(hostID);
  if (!ws) { toast('先选择一个工作区', 'warn'); return; }
  const focus = focusRef();
  const openKey = `${hostID}\0${ws.id}`;
  if (openingCheckpoints.has(openKey)) return;
  openingCheckpoints.add(openKey);
  let closed = false;
  let pruning = false;
  let removing = false;
  const removeGuard = {
    isOpen: () => !closed && stillFocused(focus),
    canStart: () => !removing && !closed && stillFocused(focus),
    setBusy: (on) => { removing = on; },
  };
  const list = h('div.ck-list');
  const err = h('div.error-text', { role: 'alert' });
  const hint = h('p.hint', '按这个工作区关注的所有仓库整体创建。创建不改动 HEAD、分支、暂存区或 stash；恢复只改工作树文件（可选同时重置暂存区），不移动 HEAD、不切换分支、不撤销提交。' + IGNORED);
  const autoLine = h('div.ck-auto-error', { role: 'status' });
  const offLine = h('div.ck-auto-off', { hidden: true });
  const usage = h('div.ck-usage.hint', { role: 'status' });
  let ctl;
  const picker = snapshotPicker((a, b) => {
    ctl.close(null);
    openCheckpointComparison(ws, a, b);
  });
  // The list and the automatic switch (its state and last failure) load
  // together, so the first paint already says whether auto is off.
  const paint = async () => {
    if (closed) return;
    err.textContent = '';
    let checkpoints, settings = null;
    try {
      [checkpoints, settings] = await Promise.all([wsApi(ws).checkpoints(ws.id), syncCheckpointSettings(ws.id, hostID).catch(() => null)]);
    } catch (e) { if (!closed) { list.replaceChildren(); showError(err, e, '读取检查点失败：'); } return; }
    if (closed) return;
    if (!Array.isArray(checkpoints)) { list.replaceChildren(); err.textContent = '检查点列表格式异常'; return; }
    picker.set(checkpoints);
    const autoErr = settings?.autoError?.message;
    // FT32-03: a list with entries still says when nothing is automatic.
    const off = settings && !settings.auto && checkpoints.length > 0;
    offLine.hidden = !off;
    offLine.replaceChildren(...(off ? [AUTO_OFF, enableButton()] : []));
    autoLine.hidden = !autoErr;
    autoLine.textContent = autoErr ? `上次自动创建检查点失败（${timeText(settings.autoError.at)}）：${autoErr}` : '';
    if (!closed && stillFocused(focus)) paintUsage();
    if (!checkpoints.length) {
      list.replaceChildren(emptyState(settings));
      return;
    }
    list.replaceChildren(...checkpoints.map((cp) => row(cp, checkpoints)));
  };
  const enableButton = () => {
    const on = h('button.btn.sm', { type: 'button', dataset: { autoOn: '1' }, onclick: async () => {
      on.disabled = true;
      try { await enableAutoCheckpoints(hostID); toast('已开启自动检查点（对所有工作区生效）'); }
      catch (e) { on.disabled = false; toastError('开启自动检查点失败：', e); return; }
      if (!closed) await paint();
    } }, '开启自动检查点');
    return on;
  };
  // FT32-03: say whether anything will be saved automatically, and offer to
  // save one now.
  const emptyState = (settings) => {
    const now = h('button.btn.sm', { type: 'button', dataset: { createNow: '1' }, onclick: async () => {
      now.disabled = true;
      await createManualCheckpoint(ws);
      if (!closed) await paint();
    } }, '现在创建一个');
    const auto = !!settings?.auto;
    return h('div.ck-empty',
      h('div', '还没有检查点。'),
      h('div.ck-empty-auto', settings ? (auto ? 'Agent 还没有改过文件；自动检查点已开启，它第一次改之前会自动创建。' : AUTO_OFF) : ''),
      h('div.ck-empty-acts', now, settings && !auto ? enableButton() : null),
      settings && !auto ? h('div.hint', '开启后，Agent 每次开始工作（新一轮，或回答问题后继续）前都会为工作区关注的仓库自动创建一个；对所有工作区生效。') : null);
  };
  // Disk usage is measured after the list shows (a git walk per repository).
  let usageGen = 0;
  const paintUsage = async () => {
    if (closed) return;
    const gen = ++usageGen;
    // A repaint (pin, note, cleanup) keeps the last figures and their
    // 清理 button until the new ones arrive: no flash, no button that
    // vanishes under the pointer.
    if (!usage.childElementCount) usage.replaceChildren('正在统计占用…');
    let u;
    try { u = await wsApi(ws).checkpointUsage(ws.id); }
    catch (e) { if (gen === usageGen && !closed) usage.replaceChildren(errorView(e, '统计占用失败：')); return; }
    if (gen !== usageGen || closed) return;
    const failed = (u.repos || []).filter((r) => r.error);
    usage.replaceChildren(...[
      h('span', u.refs ? `约占用 ${sizeText(u.bytes)}（${u.refs} 个引用）` : '没有检查点引用'),
      failed.length ? h('span.ck-skipped', `，${failed.map((r) => r.name).join('、')} 统计失败`) : null,
      u.refs ? h('button.btn.sm', { type: 'button', onclick: () => cleanup(), title: '删除旧检查点和它们的引用' }, '清理旧检查点…') : null,
      h('div', '检查点提交在仓库的 refs/argo/checkpoints/ 下：git log --all、gitk 等会显示它们，git push --mirror 会推送它们（可用 git log --exclude=\'refs/argo/*\' --all 排除）。删除后的空间在仓库下一次 git gc 时回收。'),
    ].filter(Boolean));
  };
  const cleanup = async () => {
    if (pruning || closed || !stillFocused(focus)) return;
    pruning = true;
    try {
      const v = await promptDialog('清理旧检查点', {
        value: '5', label: '每类保留最近几个（0 = 全部删除）',
        validate: (x) => (/^\d+$/.test(x) && Number(x) <= 200 ? '' : '请输入 0–200 的整数'),
      });
      if (v === null || closed || !stillFocused(focus)) return;
      const keep = Number(v);
      let plan;
      try { plan = await wsApi(ws).pruneCheckpoints(ws.id, { keep, preview: true }); }
      catch (e) { if (!closed && stillFocused(focus)) toastError('读取清理计划失败：', e); return; }
      if (closed || !stillFocused(focus)) return;
      if (!plan.remove?.length && !plan.otherRefs) { toast('没有可清理的检查点'); return; }
      const shown = plan.remove.slice(0, 8);
      const ok = await modal({
        title: '确认清理旧检查点',
        body: h('div.ck-dialog.ck-prune', { dataset: { remove: String(plan.remove.length) } },
          ...pruneSummary(plan).map((l) => h('p', l)),
          shown.length ? h('ul.ck-prune-list', shown.map((c) => h('li', `${timeText(c.created)} · ${triggerText(c.trigger)}${c.note ? ` · ${c.note}` : ''}${c.agent ? ` · ${c.agent}` : ''}`))) : null,
          plan.remove.length > shown.length ? h('p.hint', `…另有 ${plan.remove.length - shown.length} 个`) : null),
        buttons: [{ label: '取消', value: null }, { label: plan.remove.length ? `删除 ${plan.remove.length} 个` : '删除引用', value: 'ok', primary: true }],
        init: (c) => c.box.classList.add('ck-narrow'),
      });
      if (ok !== 'ok' || closed || !stillFocused(focus)) return;
      if (keep === 0) {
        const all = await modal({
          title: '全部删除？',
          body: h('div.ck-dialog', h('p', `保留数为 0：这个工作区的 ${plan.remove.length} 个手动和自动检查点会全部删除，删除后无法再恢复到它们。`)),
          buttons: [{ label: '取消', value: null }, { label: '全部删除', value: 'all', primary: true }],
          init: (c) => c.box.classList.add('ck-narrow'),
        });
        if (all !== 'all' || closed || !stillFocused(focus)) return;
      }
      try { await hostApi.pruneCheckpoints(ws.id, { keep, ids: plan.remove.map((c) => c.id), all: keep === 0 }); toast('已清理旧检查点'); }
      catch (e) { toastError('清理失败：', e); }
      if (!closed) await paint();
    } finally {
      pruning = false;
    }
  };
  const row = (cp, all) => {
    const skipped = cp.skipped || [];
    const skippedFiles = (cp.repos || []).flatMap((r) => (r.skippedFiles || []).map((p) => `${r.name}/${p}`));
    const delta = deltaText(cp);
    const cost = costText(cp.repos);
    const undoes = restoreLabel(cp, all);
    const note = userNote(cp);
    const dirs = skippedDirsText(cp);
    const secrets = (cp.repos || []).flatMap((r) => (r.skippedSecrets || []).map((p) => `${r.name}/${p}`));
    const untracked = (cp.repos || []).filter((r) => r.untrackedCount);
    return h('div.ck-row', { dataset: cp.pinned ? { checkpoint: cp.id, pinned: '1' } : { checkpoint: cp.id } },
      h('div.ck-main',
        h('div.ck-time', timeText(cp.created), h('span.ck-trigger', { dataset: { trigger: cp.trigger } }, triggerText(cp.trigger)),
          cp.pinned ? h('span.ck-trigger.ck-pinned', { title: '固定的检查点不会被自动清理或「清理旧检查点」删除' }, '已固定') : null,
          delta ? h('span.ck-delta', { title: '与上一个检查点相比：新增、修改、删除的文件数' }, delta) : null),
        h('div.ck-meta', { title: cost.title }, `${cp.repos.length} 个仓库 · ${filesText(fileCount(cp))}`, h('span.ck-repos', repoLabel(cp)), cost.text ? h('span.ck-cost', cost.text) : null),
        undoes ? h('div.ck-note.ck-origin.ck-undoes', undoes) : null,
        originText(cp) ? h('div.ck-note.ck-origin', { title: cp.run }, originText(cp)) : null,
        note ? h('div.ck-note.ck-user-note', note) : null,
        skipped.length ? h('div.ck-skipped', `跳过：${skipped.map((s) => `${s.name || s.root}（${s.reason}）`).join('；')}`) : null,
        skippedFiles.length ? h('div.ck-skipped', `跳过大文件：${skippedFiles.slice(0, 3).join('、')}${skippedFiles.length > 3 ? ` 等 ${skippedFiles.length} 个` : ''}`) : null,
        dirs ? h('div.ck-skipped', dirs) : null,
        secrets.length ? h('div.ck-skipped.ck-secrets', `未收录：疑似密钥文件 ${secrets.slice(0, 3).join('、')}${secrets.length > 3 ? ` 等 ${secrets.length} 个` : ''}（未跟踪的这类文件检查点不记录）`) : null,
        untracked.length ? untrackedEl(hostApi, untracked, paint, removeGuard) : null),
      h('div.ck-actions',
        h('button.btn.sm', { type: 'button', dataset: { pin: cp.pinned ? '1' : '0' }, title: cp.pinned ? '取消固定后按保留数量参与清理' : '固定后不会被自动清理或「清理旧检查点」删除', onclick: async () => {
          try { await hostApi.pinCheckpoint(ws.id, cp.id, !cp.pinned); if (!closed) await paint(); }
          catch (e) { toast((cp.pinned ? '取消固定' : '固定') + '失败：' + e.message, 'err'); }
        } }, icon('pin'), cp.pinned ? '取消固定' : '固定'),
        h('button.btn.sm', { type: 'button', onclick: async () => {
          const note = await promptDialog('检查点备注', { value: userNote(cp), label: '备注（可不填）', placeholder: '例如：改造前', maxLength: 200 });
          if (note === null || closed || !stillFocused(focus)) return;
          try { await wsApi(ws).updateCheckpointNote(ws.id, cp.id, note); if (!closed) await paint(); }
          catch (e) { toastError('保存备注失败：', e); }
        } }, '备注'),
        h('button.btn.sm', { type: 'button', onclick: () => compare(ws, cp), title: '比较检查点快照与当前工作区' }, icon('diff'), '与当前对比'),
        h('button.btn.sm', { type: 'button', onclick: () => openPlan(ws, cp), title: '先查看将改写和删除的文件，确认后恢复' }, icon('restore'), '恢复…')));
  };
  const body = h('div.ck-dialog', picker.el, hint, autoLine, offLine, err, list, usage);
  try {
    await paint();
  } finally {
    openingCheckpoints.delete(openKey);
  }
  if (!stillFocused(focus)) { closed = true; return null; }
  await modal({
    title: `检查点 · ${ws.name}`,
    body,
    buttons: [
      { label: '创建检查点', onClick: async () => {
        await createManualCheckpoint(ws);
        if (!closed) await paint();
        return false;
      } },
      { label: '关闭', value: null, primary: true },
    ],
    init: (c) => { ctl = c; c.box.classList.add('ck-wide'); },
    onDispose: () => { closed = true; usageGen++; },
  });
  return ctl;
}

// FT14-03 ②③: the untracked files a checkpoint recorded, each removable
// from every checkpoint (a secret that should never have been saved).
function untrackedEl(hostApi, repos, repaint, guard = null) {
  const box = h('div.ck-untracked', { hidden: true });
  const toggle = h('button.ck-untracked-toggle', { type: 'button', 'aria-expanded': 'false', onclick: () => {
    box.hidden = !box.hidden;
    toggle.setAttribute('aria-expanded', String(!box.hidden));
    if (!box.hidden && !box.childElementCount) {
      box.append(...repos.map((r) => h('div.ck-files',
        r.untracked?.map((rel) => {
          const btn = h('button.btn.sm', { type: 'button', title: '从这台主机上全部检查点中移除这个文件', onclick: async () => {
            if (guard && !guard.canStart()) return;
            btn.disabled = true;
            try {
              const done = await removeFromAll(hostApi, r.path, rel, guard);
              if (done && (!guard || guard.isOpen())) await repaint();
            } finally {
              btn.disabled = false;
            }
          } }, '移除…');
          return h('div.ck-file', { dataset: { untracked: rel } },
            h('span.ck-file-path', repos.length > 1 ? `${r.name}/${rel}` : rel), btn);
        }) || [],
        r.untrackedCount > (r.untracked?.length || 0) ? h('div.hint', `…另有 ${r.untrackedCount - (r.untracked?.length || 0)} 个未列出`) : null)));
    }
  } }, repos.map(untrackedText).join('；'));
  return h('div.ck-note', toggle, box);
}

async function removeFromAll(hostApi, repo, rel, guard = null) {
  const isOpen = () => !guard || guard.isOpen();
  if (guard && !guard.canStart()) return false;
  guard?.setBusy(true);
  try {
    let preview;
    try { preview = await hostApi.removeCheckpointPath({ repo, path: rel, preview: true }); }
    catch (e) { if (isOpen()) toastError('读取失败：', e); return false; }
    if (!isOpen()) return false;
    const ok = await modal({
      title: '从全部检查点中移除',
      body: h('div.ck-dialog',
        h('p', `将改写 ${preview.checkpoints} 个检查点（${preview.workspaces} 个工作区），去掉 ${rel}。工作树里的文件不受影响。`),
        h('p.hint', '这份内容如果没有别的分支、标签、stash 或暂存区再引用，会同时从仓库的对象库里删除，无法撤销。')),
      buttons: [{ label: '取消', value: null }, { label: '移除', value: 'ok', primary: true }],
      init: (c) => c.box.classList.add('ck-narrow'),
    });
    if (ok !== 'ok' || !isOpen()) return false;
    let res;
    try { res = await hostApi.removeCheckpointPath({ repo, path: rel, confirm: true }); }
    catch (e) { toastError('移除失败：', e); return true; }
    if (!isOpen()) {
      toast(`已从 ${res.checkpoints} 个检查点中移除 ${rel}`);
      return true;
    }
    const lines = [`已从 ${res.checkpoints} 个检查点中移除 ${rel}。`];
    if (res.objectDeleted) lines.push('它的内容已从仓库对象库删除。');
    if (res.stillReachable) lines.push('仓库里的分支、标签、stash、reflog 或暂存区仍然引用这份内容，所以对象保留。');
    if (res.unknown) lines.push('没能及时确认这份内容是否还被引用，对象保留。');
    await modal({
      title: '已移除',
      body: h('div.ck-dialog', ...lines.map((l) => h('p', l)),
        res.packed ? h('p.hint', '这份内容在仓库的打包文件里，只有 git gc --prune=now 才能彻底删除；它会同时删除仓库里其他所有不再被引用的对象（例如已经 drop 的 stash），执行期间不要在这个仓库里运行 git 或 Agent。') : null),
      buttons: res.packed
        ? [{ label: '以后再说', value: null }, { label: '执行 git gc --prune=now', primary: true, onClick: async (c) => {
            if (!isOpen()) { c.close(null); return false; }
            try { await hostApi.gcRepo({ repo, confirm: true }); toast('已执行 git gc --prune=now'); c.close(null); }
            catch (e) { if (!isOpen()) c.close(null); toastError('git gc 失败：', e); }
            return false;
          } }]
        : [{ label: '关闭', value: null, primary: true }],
      init: (c) => c.box.classList.add('ck-narrow'),
    });
    return true;
  } finally {
    guard?.setBusy(false);
  }
}

// D73/FT16-04: one prompt in the pane head of the first Agent that changed a
// file while the automatic switch is off and the workspace has no
// checkpoint. Either answer (or turning auto on anywhere) ends it for good.
const checkpointCounts = new HostScopedMap(); // host -> (ws -> count), read once per session
async function maybeAutoHint() {
  const hostID = activeHostID(), hostApi = apiFor(hostID), host = hostState(hostID), version = host.readVersion;
  const ws = app.wsId;
  if (!ws || !app.checkpointSynced || app.checkpointHintAnswered || app.settings.checkpointAuto || document.querySelector('.pane-ck-hint')) return;
  const agents = app.agentsByWs.get(ws) || [];
  if (!agents.some((a) => a.edited)) return;
  const counts = checkpointCounts.bound(hostID);
  if (!counts.has(ws)) {
    counts.set(ws, null);
    try { counts.set(ws, (await hostApi.checkpoints(ws)).length); } catch { counts.delete(ws); return; }
  }
  if (hostID !== activeHostID() || host.readVersion !== version || ws !== app.wsId) return;
  const run = autoHintRun({ synced: !!app.checkpointSynced, auto: app.settings.checkpointAuto, answered: !!app.checkpointHintAnswered, checkpoints: counts.get(ws), agents });
  const a = run && agents.find((x) => x.run === run);
  const pane = a && paneOf(a.terminal);
  if (!pane?.head || hostID !== activeHostID() || host.readVersion !== version || ws !== app.wsId || document.querySelector('.pane-ck-hint')) return;
  ensureStylesheet('checkpoints', asset('/css/checkpoints.css'));
  const yes = h('button.pane-link', { type: 'button', onclick: async () => {
    yes.disabled = true;
    try { await enableAutoCheckpoints(hostID); toast('已开启自动检查点（对所有工作区生效）'); }
    catch (e) { yes.disabled = false; toastError('开启自动检查点失败：', e); }
  } }, '开启');
  const no = h('button.pane-link', { type: 'button', onclick: () => answerAutoHint(hostID).catch((e) => toastError('没有保存：', e)) }, '不用');
  const el = h('span.pane-ck-hint', { role: 'status', dataset: { run } },
    h('span.pane-ck-hint-text', { title: 'Agent 改了文件，但自动检查点没有开启：改坏了也没有可以退回的存档。开启后每次 Agent 开始工作前自动创建，对所有工作区生效。' }, '改了文件，要开启自动检查点吗？'), yes, no);
  pane.head.querySelector('.acts')?.before(el);
}
bus.on('agents', (d) => { if (!d?.wsID || d.wsID === app.wsId) void maybeAutoHint(); });

async function pickRepo(cp, title) {
  if (cp.repos.length === 1) return cp.repos[0];
  const sel = h('select.text', { 'aria-label': '仓库' },
    cp.repos.map((r, i) => h('option', { value: String(i) }, r.name)));
  const picked = await modal({
    title,
    body: h('div.ck-dialog', h('p.hint', '这个检查点包含多个仓库。请选择要操作的仓库。'), h('div.form-row', h('label', '仓库'), sel)),
    buttons: [{ label: '取消', value: null }, { label: '确定', value: 'ok', primary: true }],
    init: (c) => c.box.classList.add('ck-narrow'),
  });
  if (picked !== 'ok') return null;
  return cp.repos[Number(sel.value)] || null;
}

async function compare(ws, cp) {
  if (!isFocusedWs(ws)) { toast('先切换到这个工作区，再打开对比', 'warn'); return false; }
  const origin = { hostID: ws.hostID || activeHostID(), wsID: ws.id };
  let repo = null;
  if (cp.repos.length > 1) {
    repo = await pickRepo(cp, '与当前对比：选择仓库');
    if (!repo || !stillFocused(origin)) return false;
  } else {
    repo = cp.repos[0];
  }
  try {
    const cmp = await apiFor(origin.hostID).compareCheckpoint(ws.id, cp.id, { repo: repo.root });
    const reviewFields = { mode: 'refs', base: cmp.spec.base, head: cmp.spec.head, repo: cmp.repo };
    if (!stillFocused(origin)) {
      toast('对比结果已就绪', '', {
        action: {
          label: '切回查看',
          run: () => bus.emit('open-in-workspace', { hostID: origin.hostID, ws: origin.wsID, ctx: rootKey(cmp.repo), then: () => openReview(rootKey(cmp.repo), reviewFields) }),
        },
      });
      return false;
    }
    const ctx = app.ui.ctx && contextRoots(app.ws, app.ui.ctx).includes(cmp.repo) ? app.ui.ctx : rootKey(cmp.repo);
    lastCompare = {
      checkpoint: cp.id,
      message: { type: 'review', context: ctx, ...reviewFields },
      response: cmp,
    };
    if (!await openReview(ctx, reviewFields)) return false;
    return true;
  } catch (e) {
    toastError('打开对比失败：', e);
    return false;
  }
}

function warningsEl(warnings) {
  if (!warnings?.length) return null;
  const self = warnings.filter((w) => w.self);
  const others = warnings.filter((w) => !w.self);
  const name = (w) => `Agent${w.title ? `「${w.title}」` : ''}`;
  return h('div.ck-warning', { role: 'alert', dataset: { warnings: String(warnings.length) } },
    self.length ? [h('strong', '注意：本工作区有 Agent 正在工作'),
      h('ul', self.map((w) => h('li', { dataset: { self: '1' } }, `${name(w)}正在工作${w.repo ? `（仓库 ${w.repo}）` : ''}。恢复会改写它正在编辑的文件，它不会自动知道；建议先停下它，恢复后用「告诉 Agent」通知它。`)))] : null,
    others.length ? [h('strong', '注意：其他工作区的 Agent 正在工作'),
      h('ul', others.map((w) => h('li', `工作区「${w.workspaceName}」的${name(w)}正在工作，也涉及仓库 ${w.repo}。恢复会改写它正在使用的工作树文件。`)))] : null);
}

function driftEl(plan) {
  const drift = driftLines(plan);
  if (!drift.length) return null;
  return h('div.ck-warning.ck-drift', { role: 'alert', dataset: { drift: String(drift.length) } },
    h('strong', '注意：暂存区或 HEAD 自检查点后有变化'),
    h('ul', drift.flatMap((d) => d.lines.map((l) => h('li', drift.length > 1 || plan.repos.length > 1 ? `${d.repo}：${l}` : l)))));
}

// The confirmation's file rows: a checkbox per file (and per directory with
// several files) chooses what is restored; the name opens that file's diff
// right below it (checkpoint version → current file).
const DIFF_LINES = 400;

function imageDiffEl(d, { ws, cpId, repo, path, imgScope }) {
  ensureStylesheet('image-diff', asset('/css/image-diff.css'));
  const hostID = ws.hostID || activeHostID();
  const client = clientFor(hostID);
  // The checkpoint side comes from its own commit; the working side reuses
  // /api/image, exactly as the file viewer does.
  const beforeURL = d.before
    ? mediaURL(client.path(`/api/checkpoints/${encodeURIComponent(cpId)}/image?${new URLSearchParams({ ws: ws.id, repo, path, side: 'before' })}`))
    : null;
  const afterURL = d.after ? mediaURL(fileURL({ ws: ws.id, path, hostID })) : null;
  const view = createImageDiff({
    before: beforeURL ? { url: beforeURL, label: '检查点版本' } : null,
    after: afterURL ? { url: afterURL, label: '当前文件' } : null,
    missingBefore: '检查点里没有这个文件',
    missingAfter: '当前工作区已删除这个文件',
    // A sandboxed SVG response cannot be read back from a canvas; the same
    // bytes as a same-origin blob can. Only reached when a canvas read fails.
    fetchBlob: async (url) => {
      const res = await client.fetchRouted(url, { credentials: 'same-origin' });
      if (!res.ok) throw new Error(`读取图片失败（HTTP ${res.status}）`);
      return res.blob();
    },
  });
  const el = h('div.ck-diff.ck-imgdiff', view.el);
  el._imgdiff = view;
  imgScope.views.add(view);
  return el;
}

function diffEl(d, ctx) {
  if (d.image && !d.tooLarge) return imageDiffEl(d, ctx);
  if (d.tooLarge) return h('div.ck-diff.hint', isImagePath(d.rel) ? '图片超过 20 MiB，不在这里显示对比。' : '文件超过 512 KB，不在这里显示差异。');
  if (d.binary) return h('div.ck-diff.hint', '二进制文件，不显示差异。');
  if (!d.diff) return h('div.ck-diff.hint', d.before || d.after ? '内容相同（可能只是文件权限不同）。' : '检查点和当前都没有这个文件。');
  const lines = d.diff.replace(/\n$/, '').split('\n');
  const shown = lines.slice(0, DIFF_LINES);
  return h('div.ck-diff',
    h('pre', shown.map((l) => h('span', { class: l.startsWith('@@') ? 'ck-dl-hunk' : l.startsWith('+') ? 'ck-dl-add' : l.startsWith('-') ? 'ck-dl-del' : '' }, l + '\n'))),
    lines.length > DIFF_LINES ? h('div.hint', `只显示前 ${DIFF_LINES} 行，共 ${lines.length} 行。`) : null);
}

function fileRows(ws, cp, repo, items, kind, sel, imgScope) {
  const hostApi = apiFor(ws.hostID || activeHostID());
  const row = (f, label) => {
    const box = h('input', { type: 'checkbox', checked: 'checked', 'aria-label': `恢复 ${f.rel}`, dataset: { path: f.path } });
    sel.boxes.set(f.path, box);
    box.onchange = () => { if (box.checked) sel.selected.add(f.path); else sel.selected.delete(f.path); sel.changed(); };
    let open = null;
    const name = h('button.ck-file-name', { type: 'button', title: '查看这个文件相对检查点的差异', 'aria-expanded': 'false' }, h('span.ck-file-path', label));
    const wrap = h('div.ck-file-wrap');
    name.onclick = async () => {
      if (open) {
        if (open._imgdiff) {
          open._imgdiff.destroy();
          imgScope.views.delete(open._imgdiff);
        }
        open.remove();
        open = null;
        name.setAttribute('aria-expanded', 'false');
        return;
      }
      if (imgScope.closed) return;
      open = h('div.ck-diff.hint', '正在读取差异…');
      wrap.append(open);
      name.setAttribute('aria-expanded', 'true');
      const slot = open;
      let diff;
      try { diff = await hostApi.checkpointDiff(ws.id, cp.id, { repo, path: f.path }); }
      catch (e) {
        if (open !== slot || imgScope.closed) return;
        const el = h('div.ck-diff.error-text', '读取差异失败：' + e.message);
        slot.replaceWith(el);
        open = el;
        return;
      }
      if (open !== slot || imgScope.closed) return;
      let el;
      try { el = diffEl(diff, { ws, cpId: cp.id, repo, path: f.path, imgScope }); }
      catch (e) { el = h('div.ck-diff.error-text', '读取差异失败：' + e.message); }
      slot.replaceWith(el);
      open = el;
    };
    wrap.prepend(h('div.ck-file', { dataset: { kind, rel: f.rel } }, box, name));
    return wrap;
  };
  return h('div.ck-files', groupByDir(items).flatMap(({ dir, files }) => {
    // Root files need no extra box: the repository's box covers them.
    if (files.length < 2 || !dir) return files.map((f) => row(f, f.rel));
    const dirBox = h('input', { type: 'checkbox', checked: 'checked', 'aria-label': `恢复目录 ${dir || '仓库根目录'} 下的 ${files.length} 个文件`, dataset: { dir: dir || '.' } });
    dirBox.onchange = () => { for (const f of files) sel.set(f.path, dirBox.checked); sel.changed(); };
    sel.dirs.push({ box: dirBox, files });
    return [h('div.ck-file.ck-dir', { dataset: { kind, dir: dir || '.' } }, dirBox, h('span.ck-file-path', `${dir ? dir + '/' : '（仓库根目录）'}（${files.length}）`)),
      h('div.ck-dir-files', files.map((f) => row(f, dir ? f.rel.slice(dir.length + 1) : f.rel)))];
  }));
}

function skippedList(items) {
  return h('div.ck-files', items.map((s) => h('div.ck-file.ck-file-skip', { title: s.reason },
    h('span.ck-file-path', s.Repo || s.repo ? `${s.Repo || s.repo}/${s.rel}` : s.rel),
    h('span.ck-skip-reason', s.reason))));
}

// note {text, warn} is an extra line from the caller (「撤回这一轮的改动」
// says which turn the checkpoint is from).
export async function openPlan(ws, cp, { repo = '', paths = null, resetIndex = false, note = null } = {}) {
  ensureStylesheet('checkpoints', asset('/css/checkpoints.css'));
  ensureStylesheet('image-diff', asset('/css/image-diff.css'));
  const focus = focusRef();
  const hostID = ws?.hostID || activeHostID();
  const hostApi = apiFor(hostID);
  const pinnedWs = ws?.hostID ? ws : { ...ws, hostID };
  let plan;
  try {
    plan = await hostApi.checkpointPlan(ws.id, cp.id, { ...(repo ? { repo } : {}), ...(paths ? { paths } : {}) });
  } catch (e) {
    if (stillFocused(focus)) toastError('读取恢复计划失败：', e);
    return false;
  }
  if (!stillFocused(focus)) return false;
  const total = plan.files || 0;
  const skippedTotal = plan.skipped || 0;
  const staged = plan.staged || 0;
  const resetBox = staged ? h('input', { type: 'checkbox', checked: resetIndex ? 'checked' : undefined, dataset: { resetIndex: '1' } }) : null;
  const listed = plan.repos.flatMap((r) => [...r.rewrite, ...r.delete]);
  const imgScope = { views: new Set(), closed: false }; // inline image comparisons live as long as this dialog
  const disposeImgScope = () => {
    if (imgScope.closed) return;
    imgScope.closed = true;
    for (const v of imgScope.views) v.destroy();
    imgScope.views.clear();
  };
  // Selection state shared by the file, directory and repository boxes.
  const summaryText = h('span');
  const scopeEl = h('strong');
  const sel = {
    selected: new Set(listed.map((f) => f.path)), boxes: new Map(), dirs: [], repos: [],
    set(path, on) { if (on) this.selected.add(path); else this.selected.delete(path); const b = this.boxes.get(path); if (b) b.checked = on; },
    changed() {
      const mark = (box, files) => {
        const n = files.filter((f) => this.selected.has(f.path)).length;
        box.checked = n === files.length;
        box.indeterminate = n > 0 && n < files.length;
      };
      for (const d of this.dirs) mark(d.box, d.files);
      for (const r of this.repos) mark(r.box, r.files);
      const rw = plan.repos.reduce((n, r) => n + r.rewrite.filter((f) => this.selected.has(f.path)).length, 0);
      const del = plan.repos.reduce((n, r) => n + r.delete.filter((f) => this.selected.has(f.path)).length, 0);
      scopeEl.textContent = this.selected.size < listed.length ? '只恢复勾选的文件' : scopeText;
      summaryText.textContent = `：将改写 ${rw} 个文件，删除 ${del} 个文件${skippedTotal ? `，跳过 ${skippedTotal} 个` : ''}${this.selected.size < listed.length ? `（已选 ${this.selected.size} / ${listed.length}）` : ''}。`;
    },
  };
  const scopeText = paths ? (paths.length === 1 ? `只恢复：${listed.length === 1 ? listed[0].rel : paths[0]}` : `只恢复选中的 ${paths.length} 项`) : repo ? '只恢复一个仓库' : '恢复整个检查点';
  const summary = total
    ? h('p.ck-summary', scopeEl, summaryText)
    : h('p', staged ? '工作树与检查点一致，只有暂存区不同。' : skippedTotal ? '没有可恢复的文件；以下项目被跳过。' : '没有需要恢复的文件。');
  const resetRow = resetBox ? h('label.ck-check', resetBox,
    h('span', `同时把暂存区重置为检查点时的内容（${staged} 个文件；只改暂存区，不动 HEAD 和分支）`)) : null;
  const body = h('div.ck-dialog',
    h('p.hint', `${timeText(plan.checkpoint?.created)} · ${triggerText(plan.checkpoint?.trigger)} · ${repoLabel(plan.checkpoint)}`),
    note ? h('p.ck-plan-note' + (note.warn ? '.warn' : ''), note.text) : null,
    warningsEl(plan.warnings),
    driftEl(plan),
    summary,
    resetRow,
    ...plan.repos.map((r) => {
      const files = [...r.rewrite, ...r.delete];
      const repoBox = files.length ? h('input', { type: 'checkbox', checked: 'checked', 'aria-label': `恢复仓库 ${r.name} 的全部 ${files.length} 个文件`, dataset: { repoBox: r.root } }) : null;
      if (repoBox) {
        repoBox.onchange = () => { for (const f of files) sel.set(f.path, repoBox.checked); sel.changed(); };
        sel.repos.push({ box: repoBox, files });
      }
      const section = h('section.ck-repo', { dataset: { repo: r.root } },
        h('label.ck-repo-head', repoBox, h('strong', r.name), files.length ? null : h('span.hint', r.skipped?.length ? '无法恢复' : '无变化')));
      if (r.rewrite.length) section.append(h('div.ck-group-label', `将改写（${r.rewrite.length}）`), fileRows(ws, cp, r.root, r.rewrite, 'rewrite', sel, imgScope));
      if (r.delete.length) section.append(h('div.ck-group-label', `将删除（${r.delete.length}）`), fileRows(ws, cp, r.root, r.delete, 'delete', sel, imgScope));
      if (r.skipped?.length) section.append(h('div.ck-group-label', `跳过（${r.skipped.length}）`), skippedList(r.skipped));
      return section;
    }),
    h('p.hint', `勾选要恢复的文件或目录，点文件名查看它相对检查点的差异。执行前会自动创建一个「恢复前」检查点（含当时的暂存区），之后可以用它撤销这次恢复。恢复改写工作树文件；暂存区只在勾选上面的选项时改动；HEAD、分支和已有提交始终不变。${IGNORED}`));
  sel.changed();
  await modal({
    title: total || staged ? '确认恢复' : '恢复计划',
    body,
    buttons: total || staged
      ? [
          { label: '取消', value: null },
          { label: '恢复', primary: true, onClick: async (ctl) => {
            const reset = !!resetBox?.checked;
            if (!total && !reset) { toast('工作树已与检查点一致；要重置暂存区请勾选上面的选项', 'warn'); return false; }
            // Only what was confirmed: a narrowed selection becomes paths,
            // inside the scope this plan was opened with.
            const chosen = restorePaths(plan, sel.selected, reset);
            const send = chosen || paths;
            if (send && !send.length) { toast('没有选择要恢复的文件', 'warn'); return false; }
            ctl.close(null);
            let res;
            try { res = await hostApi.restoreCheckpoint(ws.id, cp.id, { ...(repo ? { repo } : {}), ...(send ? { paths: send } : {}), confirm: true, resetIndex: reset, files: confirmedFiles(plan, sel.selected), ...(reset ? { staged: stagedRefs(plan, send) } : {}) }); }
            catch (e) {
              // The index changed after this dialog listed it: show the new
              // plan for the same selection and let the user confirm again.
              if (e.status === 409 && e.body?.code === 'plan_changed') {
                if (!stillFocused(focus)) {
                  toast('恢复计划已变化，请切回原工作区重新确认恢复', 'warn');
                  return false;
                }
                toastError('', e, { kind: 'warn', suffix: '。已重新读取恢复计划' });
                openPlan(pinnedWs, cp, { repo, paths: send, resetIndex: reset, note });
                return false;
              }
              if (stillFocused(focus)) toastError('恢复失败：', e);
              else toast(`检查点恢复失败：${e?.message || e}`, 'err');
              return false;
            }
            if (!stillFocused(focus)) {
              const failedCount = res?.failed?.length || 0;
              const suffix = pinnedWs?.name ? `（${pinnedWs.name}）` : '';
              if (failedCount) toast(`检查点恢复完成，但有 ${failedCount} 个文件失败${suffix}`, 'warn');
              else if (res?.empty) toast(`没有需要恢复的文件${suffix}`);
              else toast(`检查点已恢复${suffix}`);
              return false;
            }
            await showResult(res, cp, pinnedWs, hostID, focus);
            return false;
          } },
        ]
      : [{ label: '关闭', value: null, primary: true }],
    init: (c) => { c.box.classList.add('ck-wide'); },
    onDispose: disposeImgScope,
  });
  disposeImgScope();
  return true;
}

// tellAgent sends the restore summary through the one Agent delivery path
// (queued by loomd while the Agent works, docs/api.md v1.22 #6).
async function tellAgent(a, res, cp, btn, hostID = activeHostID()) {
  btn.disabled = true;
  try {
    const out = await apiFor(a.hostID || hostID || activeHostID()).enqueue(a.run, { text: agentMessage(res, cpLabel(cp)), submit: true, source: 'checkpoint', when: 'auto' });
    toast(out.delivered ? `已告诉 Agent「${a.title || 'Agent'}」` : queuedMessage(out, a.title || 'Agent'));
    btn.textContent = out.item?.native ? nativeLabel(out.item) : isDeliveryUnknown(out) ? '接收结果未知' : out.delivered ? '已告诉' : '已排队';
  } catch (e) {
    if (isDeliveryUnknown(e)) { btn.textContent = '接收结果未知'; toast(queuedMessage(e, a.title || 'Agent'), 'warn'); return; }
    btn.disabled = false;
    toastError('发给 Agent 失败：', e);
  }
}

const cpLabel = (cp) => [timeText(cp.created), cp.note].filter(Boolean).join(' · ');

// BG157-01: what entered the plan after the confirmation was left alone.
function unconfirmedEl(list) {
  if (!list?.length) return null;
  return [h('div.ck-group-label', { dataset: { unconfirmed: String(list.length) } }, `未处理：确认后新出现的文件（${list.length}）`),
    h('div.ck-files', list.map((u) => h('div.ck-file.ck-file-skip', { title: u.path, dataset: { unconfirmedRel: u.rel } },
      h('span.ck-file-path', u.rel), h('span.ck-skip-reason', unconfirmedReason(u))))),
    h('p.hint', '这些文件在确认之后才出现或才有改动，恢复没有动它们；需要的话重新打开恢复确认。')];
}

async function showResult(res, cp, ws, hostID = ws?.hostID || activeHostID(), focus = focusRef()) {
  if (!stillFocused(focus)) return;
  const failed = res?.failed || [];
  const skipped = res?.skipped || [];
  const unconfirmed = unconfirmedEl(res?.unconfirmed);
  if (res?.empty) {
    await modal({
      title: skipped.length || unconfirmed ? '没有可恢复的文件' : '没有需要恢复的文件',
      body: h('div.ck-dialog',
        h('p', skipped.length || unconfirmed ? '以下项目没有改动。' : '工作区和这个检查点一致。'),
        unconfirmed,
        skipped.length ? h('div.ck-group-label', `跳过（${skipped.length}）`) : null,
        skipped.length ? skippedList(skipped) : null),
      buttons: [{ label: '关闭', value: null, primary: true }],
      init: (c) => c.box.classList.add('ck-wide'),
    });
    return;
  }
  const byWs = typeof app.agentsByWs?.bound === 'function' ? app.agentsByWs.bound(hostID) : app.agentsByWs;
  const agents = ws ? (byWs?.get(ws.id) || []).filter((a) => a.run && a.terminal) : [];
  const changed = (res.rewritten?.length || 0) + (res.deleted?.length || 0) + (res.unstaged?.length || 0);
  const tell = changed && agents.length
    ? h('div.ck-tell', h('span.hint', '本工作区的 Agent 不会自动知道文件被恢复：'),
        agents.map((a) => {
          const btn = h('button.btn.sm', { type: 'button', dataset: { tell: a.run }, title: '把改写、删除的文件清单发给它，请它重新读取' }, icon('send'), `告诉 Agent${a.title ? `「${a.title}」` : ''}`);
          btn.onclick = () => tellAgent(a, res, cp, btn, hostID);
          return btn;
        }))
    : null;
  const body = h('div.ck-dialog',
    h('p', `已改写 ${res.rewritten?.length || 0} 个文件，删除 ${res.deleted?.length || 0} 个文件${res.unstaged?.length ? `，重置 ${res.unstaged.length} 个暂存项` : ''}${skipped.length ? `，跳过 ${skipped.length} 个` : ''}。`),
    res.preCheckpoint
      ? h('p.hint', `恢复前的状态已保存为检查点「${timeText(res.preCheckpoint.created)}」${res.preUnchanged ? '（内容与上一个检查点相同）' : ''}，「撤销这次恢复」会用它把这些文件改回去（先确认）。`)
      : null,
    unconfirmed,
    skipped.length ? h('div.ck-group-label', `跳过（${skipped.length}）`) : null,
    skipped.length ? skippedList(skipped) : null,
    failed.length ? h('div.ck-warning', { role: 'alert' }, h('strong', `${failed.length} 个文件恢复失败`), h('ul', failed.map((f) => h('li', h('code', f.rel), f.index ? '（暂存区）' : '', `：${f.error}`)))) : null,
    tell);
  // Undo is the pre-restore checkpoint, narrowed to exactly the paths this
  // restore changed, through the same confirmation as any restore.
  const undoPaths = [...new Set([...(res.rewritten || []), ...(res.deleted || []), ...(res.unstaged || [])].map((f) => f.path))];
  const pinnedWs = ws?.hostID ? ws : (ws ? { ...ws, hostID } : ws);
  const undo = res.preCheckpoint && undoPaths.length
    ? { label: '撤销这次恢复', primary: true, onClick: (ctl) => {
        ctl.close(null);
        openPlan(pinnedWs, res.preCheckpoint, { paths: undoPaths, resetIndex: !!res.unstaged?.length });
        return false;
      } }
    : null;
  await modal({
    title: failed.length ? '恢复完成，但有失败' : '恢复完成',
    body,
    buttons: undo ? [{ label: '关闭', value: null }, undo] : [{ label: '关闭', value: null, primary: true }],
    init: (c) => c.box.classList.add('ck-wide'),
  });
}

register('checkpointCreate', {
  title: '创建检查点', icon: 'restore', category: '工作区',
  enabled: () => !!app.ws,
  run: () => createManualCheckpoint(app.ws),
});
register('checkpointList', {
  title: '检查点…', icon: 'diff', category: '工作区',
  enabled: () => !!app.ws,
  run: () => openCheckpoints(app.ws),
});

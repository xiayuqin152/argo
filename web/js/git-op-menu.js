// FT30-01: the menu behind a 「rebase 中 3/7 · 2 个冲突」 badge (git-op.js).
// It lists the conflict files and the three ways on: 让 Agent 解决, 在终端里
// 继续 (typed, not run), 中止 (after a confirm, POST /api/git/abort). Reads
// app.git when opened, so a badge never acts on the state it was drawn with.
import { app, focusRef, stillFocused } from './state.js';
import { apiFor } from './api.js';
import { h, bus, cliLabel } from './util.js';
import { contextMenu, toast, modal, toastError } from './ui.js';
import { opsOf, opText, continueCommand, abortConfirm, backupText, agentText, agentsInRoot } from './git-op-model.js';
import { contextOf, rootKey } from './contexts.js';
import { effectiveCwd } from './agents.js';
import { queuedMessage } from './delivery-model.js';
import { newTerminal, writeTo } from './terminals.js';
import { deliver } from './delivery.js';
import { deliverableAgents } from './manual-agents.js';
import { afterPrompt } from './edit-input.js';

const FILES_SHOWN = 10;
const base = (p) => p.split('/').filter(Boolean).pop() || p;
const nameOf = (a) => a.title || cliLabel(a.profile) || 'Agent';

// The current workspace's Agents working in root (the deepest root holding
// their cwd), hand-started CLIs included; `first` (the pane's own Agent, by
// targetKey) leads.
const repoAgents = (root, first) => agentsInRoot(deliverableAgents(app.terms, app.agents.values(), app.wsId), rootKey(root), (a) => contextOf(app.ws, effectiveCwd(a) || ''), first);

function scopedModal(focus, opts) {
  let dlgCtl = null;
  const check = () => { if (!stillFocused(focus)) dlgCtl?.close?.(null); };
  const offHost = bus.on('host', check);
  const offWs = bus.on('workspace', check);
  return modal({
    ...opts,
    init: (ctl) => {
      dlgCtl = ctl;
      opts.init?.(ctl);
    },
    onDispose: (v) => {
      offHost();
      offWs();
      opts.onDispose?.(v);
    },
  });
}

async function tellAgent(a, root) {
  const focus = focusRef(), hostApi = apiFor(focus.hostID);
  const op = app.git.get(root)?.op;
  if (!op) { toast('这个仓库已经不在 rebase / 合并中', 'warn'); return; }
  // A hand-started CLI has no run and no queue: deliver()'s terminal branch.
  if (!a.run) {
    const r = await deliver({ terminal: a.terminal, hostID: focus.hostID, valid: () => stillFocused(focus), text: agentText(op, root), submit: true, source: 'git-op', focus: false });
    if (r.ok && stillFocused(focus)) toast(`已发给 Agent「${nameOf(a)}」`);
    return;
  }
  try {
    const out = await hostApi.enqueue(a.run, { text: agentText(op, root), submit: true, source: 'git-op', when: 'auto' });
    if (stillFocused(focus)) toast(out.delivered ? `已发给 Agent「${nameOf(a)}」` : queuedMessage(out, nameOf(a)));
  } catch (e) { if (stillFocused(focus)) toastError('发给 Agent 失败：', e); }
}

async function continueInTerminal(root) {
  const focus = focusRef();
  const op = app.git.get(root)?.op;
  if (!op) return;
  const info = await newTerminal(root);
  if (!info || !stillFocused(focus)) return;
  await afterPrompt(info.id);
  if (!stillFocused(focus)) return;
  await writeTo(info.id, continueCommand(op.kind), focus.hostID, () => stillFocused(focus));
}

const changed = (e, code) => e.status === 409 && e.body?.code === code;
const fileList = (paths) => h('ul.git-op-files', paths.map((p) => h('li', h('code', p))));

// 中止: read what the abort discards besides the operation's own work, say
// so, back the user's own changes up and abort; then offer them back
// (BG35-01). A plan that changed under the dialog asks again.
async function abort(root) {
  const focus = focusRef(), hostApi = apiFor(focus.hostID);
  const ws = app.ws, op = app.git.get(root)?.op;
  if (!ws || !op) return;
  let plan;
  try { plan = await hostApi.abortPlan(ws.id, root, op.kind); }
  catch (e) {
    if (!stillFocused(focus)) return;
    toast(changed(e, 'operation_changed') ? '仓库状态已变化，没有执行中止' : '读取中止计划失败：' + e.message, 'warn');
    bus.emit('git-refresh', [root]);
    return;
  }
  if (!stillFocused(focus)) return;
  const c = abortConfirm(op, root, plan);
  const go = await scopedModal(focus, { title: c.title, center: true,
    body: h('div.git-op-abort', h('p', c.body), c.backup ? h('p', c.backup) : null, c.backup ? fileList(plan.backup) : null),
    buttons: [{ label: '取消', value: false }, { label: c.ok, value: true, danger: true }] });
  if (go !== true || !stillFocused(focus)) return;
  try {
    const res = await hostApi.abortGit(ws.id, root, op.kind, plan.backup);
    if (!stillFocused(focus)) return;
    bus.emit('git-refresh', [root]);
    if (res.backup) await offerRestore(focus, hostApi, ws, root, op, res.backup, `已${c.ok}`);
    else toast(`已${c.ok}`);
    return;
  } catch (e) {
    if (!stillFocused(focus)) return;
    bus.emit('git-refresh', [root]);
    if (changed(e, 'plan_changed')) { toast('要备份的改动已变化，请重新确认', 'warn'); return abort(root); }
    toast(changed(e, 'operation_changed') ? '仓库状态已变化，没有执行中止' : e.message, 'warn');
  }
}

async function offerRestore(focus, hostApi, ws, root, op, backup, title) {
  const t = backupText(op, backup);
  await scopedModal(focus, { title, center: true,
    body: h('div.git-op-abort', h('p', t.body), fileList(backup.paths), h('p.hint', t.later)),
    buttons: [{ label: '关闭', value: null }, { label: '恢复这些改动', primary: true, onClick: async (ctl) => {
      if (!stillFocused(focus)) { ctl.close(null); return false; }
      try {
        const out = await hostApi.restoreAbortBackup(ws.id, root, backup.ref);
        ctl.close(null);
        if (stillFocused(focus)) {
          toast(`已恢复 ${out.restored.length} 个文件（未暂存）`);
          bus.emit('git-refresh', [root]);
        }
      } catch (e) {
        if (stillFocused(focus)) {
          toast(changed(e, 'restore_conflict') ? `这些文件在中止之后又有改动，没有恢复：${e.body.paths.join('、')}` : '恢复失败：' + e.message, 'warn');
          bus.emit('git-refresh', [root]);
        }
      }
      return false;
    } }] });
}

// roots: the candidate roots (one for a pane, the workspace's for the
// sidebar); run: the pane's own Agent (a run, or a hand-started CLI's targetKey).
function openGitOpMenu({ x, y, roots, anchor = null, run = null }) {
  const list = opsOf(app.git, roots);
  if (!list.length) return;
  const items = [];
  for (const { root, op } of list) {
    if (items.length) items.push('-');
    items.push({ header: list.length > 1 ? `${base(root)} · ${opText(op)}` : opText(op), title: root });
    for (const f of op.files.slice(0, FILES_SHOWN)) {
      items.push({ label: f.slice(root.length + 1) || f, icon: 'file', title: `在编辑器里打开 ${f}`, onClick: () => bus.emit('open-path', { ctx: app.ui.ctx, path: f }) });
    }
    if (op.files.length > FILES_SHOWN) items.push({ label: `另有 ${op.files.length - FILES_SHOWN} 个冲突文件`, disabled: true });
    const agents = repoAgents(root, run);
    if (!agents.length) items.push({ label: '让 Agent 解决', icon: 'agents', disabled: true, title: '这个仓库里没有 Agent' });
    for (const a of agents) items.push({ label: '让 Agent 解决', sub: nameOf(a), icon: 'agents', title: '把操作和冲突文件发给这个 Agent', onClick: () => tellAgent(a, root) });
    items.push({ label: '在终端里继续', sub: continueCommand(op.kind), icon: 'terminal', title: '新开一个这个仓库的终端并输入命令，不回车', onClick: () => continueInTerminal(root) });
    items.push({ label: abortConfirm(op, root, { backup: [] }).ok + '…', icon: 'x', danger: true, onClick: () => abort(root) });
  }
  contextMenu(x, y, items, { anchor, wide: true, label: 'Git 操作' });
}

bus.on('git-op-menu', openGitOpMenu);

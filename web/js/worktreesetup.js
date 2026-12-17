// Per-repository worktree initialisation and ten-port segments (docs/api.md
// v1.43). Entry points stay on demand: the Project directory menu, the command
// palette, the pane banner and the pending-launch placeholder (launches.js).
// No new sidebar or permanent panel.
import { h, basename, asset, ensureStylesheet } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app } from './state.js';
import { register } from './commands.js';
import { modal, toast, toastError } from './ui.js';
import { showError } from './error-detail.js';
import { contextRoots } from './contexts.js';
import { setupHintText, setupPrefill, copyModesFor, sharedCopyPaths, samePathSet } from './worktreesetup-model.js';
import { parseDirs, dirsError } from './sparse-model.js';

export function statusLabel(st) {
  switch (st?.state) {
    case 'pending':
    case 'running': return '初始化中';
    case 'failed': return '初始化失败';
    case 'succeeded': return '初始化完成';
    case 'unknown': return '初始化状态未知';
    default: return '没有 Argo 工作树初始化记录';
  }
}

function sleepWithSignal(ms, signal) {
  if (signal?.aborted) return Promise.resolve();
  return new Promise((resolve) => {
    const onAbort = () => { clearTimeout(timer); resolve(); };
    const timer = setTimeout(() => { signal?.removeEventListener('abort', onAbort); resolve(); }, ms);
    signal?.addEventListener('abort', onAbort, { once: true });
  });
}

// Poll a worktree's initialisation until it reaches a terminal state. Stops
// when the caller's signal aborts or the page disappears.
// `hostApi` is the host the worktree lives on; a wait of minutes must keep
// asking that host even when the page shows another one meanwhile (S9).
export async function waitForSetup(path, { signal, onUpdate, interval = 700, hostApi = apiFor(activeHostID()) } = {}) {
  for (;;) {
    if (signal?.aborted) return null;
    let st;
    try { st = await hostApi.worktreeSetupStatus(path); }
    catch (e) { if (signal?.aborted) return null; throw e; }
    if (signal?.aborted) return null;
    onUpdate?.(st);
    if (!st || st.state === 'none' || st.state === 'succeeded' || st.state === 'failed' || st.state === 'unknown') return st;
    await sleepWithSignal(interval, signal);
  }
}

// ---------- settings dialog ----------
function currentWorktree(repo) {
  const roots = contextRoots(app.ws, app.ui.ctx);
  return roots.find((p) => p !== repo) || null;
}

function parseCopy(text) {
  return text.split(/\r?\n|,/).map((s) => s.trim()).filter(Boolean);
}

function timeoutValue(secs) {
  if (!secs) return 10;
  return Math.max(1, Math.round(secs / 60));
}

export async function openWorktreeSetup(repoPath, { worktree, hint } = {}) {
  if (!repoPath) { toast('先选择一个仓库', 'warn'); return false; }
  let view;
  const hostID = activeHostID(), hostApi = apiFor(hostID);
  try { view = await hostApi.worktreeSetup(repoPath); }
  catch (e) { toastError('读取工作树初始化配置失败：', e); return false; }
  if (hostID !== activeHostID()) return false;
  if (view.supported === false) { toast(view.message || '这个目录不是 Git 仓库，无需工作树初始化设置。'); return false; }
  ensureStylesheet('worktrees', asset('/css/worktrees.css'));
  const cfg = view.config || {};
  // FT128-03: settings saved since the hint was shown win over its suggestion.
  const pre = setupPrefill(cfg, hint);
  // A textarea's value comes from its text; h() would set an ignored attribute.
  const trial = worktree || currentWorktree(view.repo);
  const copy = h('textarea.text.code', { rows: '4', spellcheck: 'false', 'aria-label': '复制文件列表',
    placeholder: '.env\nconfig/*.local.yaml', text: (pre?.copy || cfg.copy || []).join('\n') });
  let selectedModes = { ...(cfg.copyModes || {}) };
  let sharedAcknowledged = [...(cfg.sharedConfirmed || [])];
  const modeList = h('div.wt-copy-mode-list');
  const sharedConfirm = h('input', { type: 'checkbox', 'aria-label': '确认共享写入主检出' });
  const sharedConfirmText = h('span');
  const sharedConfirmRow = h('div.wt-shared-confirm', { hidden: true },
    h('label', sharedConfirm, sharedConfirmText),
    h('div.hint', '共享使用软链：多个工作树共享写入主检出的同一目录，新增、修改和删除会互相影响。删除工作树时只删除软链，不删除主检出目标目录。'));
  function refreshCopyModes() {
    const paths = parseCopy(copy.value);
    selectedModes = copyModesFor(paths, selectedModes);
    modeList.replaceChildren(...paths.map((path) => {
      const select = h('select.text.wt-copy-mode', { 'aria-label': `复制方式：${path}` },
        h('option', { value: 'copy' }, '普通复制（默认）'),
        h('option', { value: 'clone' }, '克隆复制（reflink，失败退回普通复制）'),
        h('option', { value: 'shared' }, '共享（软链到主检出）'));
      select.value = selectedModes[path] || 'copy';
      select.addEventListener('change', () => {
        selectedModes[path] = select.value;
        refreshCopyModes();
      });
      return h('div.wt-copy-mode-row', h('span.code', path), select);
    }));
    const shared = sharedCopyPaths(paths, selectedModes);
    const acknowledged = shared.length > 0 && samePathSet(shared, sharedAcknowledged);
    sharedConfirm.checked = acknowledged;
    if (!acknowledged) sharedAcknowledged = [];
    sharedConfirmRow.hidden = shared.length === 0;
    sharedConfirmText.textContent = `我确认共享写入：${shared.join('、')}`;
  }
  sharedConfirm.addEventListener('change', () => {
    sharedAcknowledged = sharedConfirm.checked ? sharedCopyPaths(parseCopy(copy.value), selectedModes) : [];
  });
  copy.addEventListener('input', refreshCopyModes);
  refreshCopyModes();
  const init = h('textarea.text.code', { rows: '3', spellcheck: 'false', 'aria-label': '初始化命令',
    placeholder: 'pnpm install', text: pre?.init || cfg.init || '' });
  const archive = h('textarea.text.code', { rows: '2', spellcheck: 'false', 'aria-label': '归档命令',
    placeholder: '可选：删除工作树前运行', text: cfg.archive || '' });
  const check = h('input.text.code', { type: 'text', spellcheck: 'false', 'aria-label': 'Argo 复核命令',
    placeholder: '可选，如 go test ./...', value: cfg.check || '' });
  const timeout = h('input.text', { type: 'number', min: '1', max: '1440', value: String(timeoutValue(cfg.timeoutSeconds)), 'aria-label': '命令超时（分钟）' });
  const portBase = h('input.text', { type: 'number', min: '1', max: '65526', step: '10', value: String(view.portBase || 20000), 'aria-label': '端口起点' });
  // 稀疏检出预设（2026-11）：named directory sets the create dialogs offer.
  // Local validation mirrors the daemon's rules for an early message; the
  // daemon validates again and is authoritative.
  const presetList = h('div.wt-presets', { role: 'group', 'aria-label': '稀疏检出预设' });
  const presetRow = (p) => {
    const name = h('input.text.code', { type: 'text', 'aria-label': '预设名称', placeholder: '例如 后端', value: p.name || '', spellcheck: 'false' });
    const paths = h('textarea.text.code', { rows: '2', spellcheck: 'false', 'aria-label': `预设 ${p.name || ''} 的目录`, placeholder: 'src\ninternal/worktreesetup', text: (p.paths || []).join('\n') });
    const row = { el: null, name, paths };
    row.el = h('div.wt-preset-row', name, paths,
      h('button.btn.sm', { type: 'button', 'aria-label': `删除预设 ${p.name || ''}`.trim(), onclick: () => row.el.remove() }, '删除'));
    return row;
  };
  for (const p of Array.isArray(cfg.sparsePresets) ? cfg.sparsePresets : []) presetList.append(presetRow(p).el);
  const addPreset = () => { const r = presetRow({}); presetList.append(r.el); r.name.focus(); };
  // collectPresets reads the editor; a row with neither name nor directories
  // is an unused slot, anything else must be complete and valid.
  function collectPresets() {
    const out = [];
    for (const el of presetList.querySelectorAll('.wt-preset-row')) {
      const name = el.querySelector('input').value.trim();
      const paths = parseDirs(el.querySelector('textarea').value);
      if (!name && !paths.length) continue;
      if (!name) return { error: '预设需要名称' };
      if (name.includes(',')) return { error: `预设名「${name}」不能含逗号` };
      if (!paths.length) return { error: `预设「${name}」至少需要一个目录` };
      if (out.some((p) => p.name === name)) return { error: `预设名「${name}」重复` };
      const bad = dirsError(paths);
      if (bad) return { error: `预设「${name}」：${bad}` };
      out.push({ name, paths });
    }
    return { presets: out };
  }
  const err = h('div.error-text', { role: 'alert' });
  const log = h('pre.wt-log', { hidden: true, role: 'log' });
  const trialCtl = new AbortController();
  const trialBtn = h('button.btn.sm', { type: 'button', disabled: !trial || undefined,
    title: trial ? `在 ${trial} 里运行并等待结果` : '先打开这个仓库的工作树，再试运行',
    onclick: async () => {
      err.textContent = '';
      const saved = await save();
      if (!saved || trialCtl.signal.aborted) return;
      trialBtn.disabled = true;
      log.hidden = false;
      log.textContent = '正在初始化…';
      try {
        await hostApi.runWorktreeSetup(trial);
        if (trialCtl.signal.aborted) return;
        const st = await waitForSetup(trial, { hostApi, signal: trialCtl.signal, onUpdate: (s) => { log.textContent = s.logTail || statusLabel(s); } });
        if (!st || trialCtl.signal.aborted) return;
        log.textContent = (st.logTail || '') + `\n\n${statusLabel(st)}${st.error ? '：' + st.error : ''}`;
        if (hostID === activeHostID()) {
          toast(st.state === 'succeeded' ? '初始化完成' : st.state === 'unknown' ? st.error || statusLabel(st) : '初始化失败：' + (st.error || '见日志'), st.state === 'succeeded' ? '' : 'err');
        }
      } catch (e) {
        if (!trialCtl.signal.aborted) { showError(log, e); if (hostID === activeHostID()) toastError('试运行失败：', e); }
      }
      finally { trialBtn.disabled = false; }
    } }, '用当前 worktree 试运行');
  const body = h('div.wt-setup',
    h('p.hint', `配置保存在 Argo 状态目录，不写入仓库。当前仓库：${view.repo}`),
    pre ? h('p.hint.wt-prefill', '已按主检出预填复制文件和初始化命令，保存后才生效；依赖目录不复制。') : null,
    h('div.form-row', h('label', '复制文件'), copy,
      h('div.hint', '每行一个相对仓库根的路径或 glob（支持 **）。普通复制保持独立；克隆复制优先 reflink，不支持时记录原因并退回普通复制；共享必须选择单个目录并逐路径确认。只处理主 checkout 里存在且未被 git 跟踪的内容，目标已存在不覆盖。'),
      modeList, sharedConfirmRow),
    h('div.form-row', h('label', '初始化命令'), init,
      h('div.hint', '在新建 worktree 里用登录 shell 执行；Agent 会等它成功后再启动。')),
    h('div.form-row', h('label', '归档命令'), archive,
      h('div.hint', 'Argo 删除这个工作树之前执行；失败时不会删除。')),
    h('div.form-row', h('label', 'Argo 复核命令'), check,
      h('div.hint', '后台任务汇报完成后，Argo 在任务目录里自己跑一次（最长 10 分钟），结果显示在任务卡片上，不改变任务结论。派发时的 --check 优先，其次是这里，再其次是角色的复核命令。')),
    h('div.form-row', h('div.lbl', '稀疏检出预设'), presetList,
      h('button.btn.sm', { type: 'button', onclick: addPreset }, '添加预设'),
      h('div.hint', '按仓库保存的目录集；新建任务时可选「预设：名字」，只检出这些目录（Git cone 模式，仓库根和上级目录的文件仍会检出），其余文件不落盘、也不算改动。')),
    h('div.form-row.wt-inline', h('label', '超时（分钟）'), timeout, h('label', '端口起点'), portBase),
    h('div.wt-trial', trialBtn, h('span.hint', trial ? `工作树：${trial}` : '当前上下文不是这个仓库的工作树，无法试运行')),
    log, err);

  async function save() {
    const minutes = Number(timeout.value);
    if (!Number.isFinite(minutes) || minutes < 1 || minutes > 1440) { err.textContent = '超时需在 1–1440 分钟之间'; return false; }
    const base = Number(portBase.value);
    if (!Number.isInteger(base) || base < 1 || base > 65526) { err.textContent = '端口起点需在 1–65526 之间'; return false; }
    const paths = parseCopy(copy.value);
    const modes = copyModesFor(paths, selectedModes);
    const shared = sharedCopyPaths(paths, modes);
    if (shared.length && !sharedConfirm.checked) {
      err.textContent = '请先逐路径确认：多个工作树会共享写入主检出的同一目录';
      return false;
    }
    const presets = collectPresets();
    if (presets.error) { err.textContent = presets.error; return false; }
    try {
      await hostApi.saveWorktreeSetup({
        repo: view.repo, copy: paths, copyModes: modes, sharedConfirmed: sharedConfirm.checked ? shared : [],
        init: init.value, archive: archive.value, check: check.value,
        timeoutSeconds: Math.round(minutes * 60), portBase: base,
        sparsePresets: presets.presets,
      });
      toast('工作树初始化设置已保存');
      return true;
    } catch (e) { showError(err, e); return false; }
  }

  return modal({
    title: '工作树初始化…', draftKey: 'worktree-setup:' + repoPath,
    body,
    onDispose: () => trialCtl.abort(),
    buttons: [
      { label: '取消', value: null },
      { label: '保存', primary: true, onClick: async () => save() },
    ],
  }).finally(() => trialCtl.abort());
}

// ---------- hint after a worktree is created (FT128-03) ----------
export const HINT_MS = 30000;

// hintWorktreeSetup asks, once per created worktree, what it lacks while its
// repository has no settings, and offers 「设置」 (pre-filled dialog) or
// 「不再提示」. Either answer turns the hint off for that repository; closing
// or letting it time out does not. A failed read shows nothing.
export async function hintWorktreeSetup(created, hostID = activeHostID()) {
  if (hostID !== activeHostID()) return;
  const hostApi = apiFor(hostID);
  await Promise.all((created || []).filter((x) => x?.path).map(async (x) => {
    let hint;
    try { hint = await hostApi.worktreeSetupHint(x.path); } catch { return; }
    if (hostID !== activeHostID()) return;
    const text = setupHintText(hint, x.name || basename(hint?.repo || x.path));
    if (!text) return;
    const off = () => hostApi.worktreeSetupHintOff(x.path).catch((e) => toastError('记住「不再提示」失败：', e));
    toast(text, '', { ms: HINT_MS, action: [
      { label: '设置', run: () => { if (hostID !== activeHostID()) return; off(); openWorktreeSetup(hint.repo, { worktree: x.path, hint }); } },
      { label: '不再提示', run: off },
    ] });
  }));
}

// ---------- entries ----------
function repoOfCurrentContext() {
  const roots = contextRoots(app.ws, app.ui.ctx);
  return roots[0] || null;
}

export function setupMenuItems(ws, it) {
  if (!it || it.kind === 'folder') return [];
  const path = it.path || it.roots?.[0];
  if (!path) return [];
  return [{ label: '工作树初始化…', icon: 'terminal', onClick: () => openWorktreeSetup(path) }];
}

register('worktreeSetup', {
  title: '工作树初始化…', icon: 'terminal', category: '工作树',
  enabled: () => !!repoOfCurrentContext(),
  run: () => openWorktreeSetup(repoOfCurrentContext()),
});

// The command palette entry is enough for the Project tree; the directory
// context menu appends setupMenuItems through sidebar.js.

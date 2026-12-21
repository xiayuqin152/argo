import { onCapsReady } from './caps.js';
// Scheduled tasks (docs/api.md 「定时任务」): settings-page list and inline
// editor, command palette entry, and the same notice surface as automation.
// There is deliberately no permanent panel: everything lives in 设置 → 定时任务.
import { h, bus, store, icon, timeTag, asset, ensureStylesheet } from './util.js';
import { apiFor, LiveSocket } from './api.js';
import { activeClient, activeHostID } from './host-client.js';
import { storageSlot } from './host-storage.js';
import { hasCap, CAP } from './caps.js';
import { settingsCategories, openSettings, closeSettings } from './settings.js';
import { toast, pickFolder, modal, confirmDialog, keyboardFocusIn, toastError, contextMenu } from './ui.js';
import { app, hostFocused, stillFocused } from './state.js';
import { notify as nativeNotify } from './bridge.js';
import { register } from './commands.js';
import { AUTONOMY, AUTONOMY_FIELD, LAST_AUTONOMY_KEY, autonomyLabel, initialAutonomy, rememberAutonomy } from './autonomy.js';
import { showError, errorView } from './error-detail.js';
import { levelBlocked } from './clis.js';
import { beginNavigation } from './navigation.js';
import {
  CONTINUE_LABEL, CRON_PRESETS, MODE_OPTIONS, NOTIFY_OPTIONS, ScheduledNotices,
  continueOffer, cronLabel, demoReplayItem, formProblem, hostPrecheckFailure, itemTags, precheckSummary, readOnlyText, modeLabel, nextRunText, runLabel, runTarget, runText, runTone, targetLabel, scheduleProfile,
} from './scheduled-model.js';

// ---------- settings section ----------

const PRECHECK_STATUS = {
  passed: { glyph: '✓', label: '通过' },
  failed: { glyph: '✗', label: '需修复' },
  warning: { glyph: '!', label: '提示' },
  skipped: { glyph: '—', label: '未检查' },
};

// Full results stay in the inline editor; run/list checks reuse the anchored
// menu mechanism rather than opening a modal in the middle of the screen.
function precheckPanel(result) {
  const failed = (result.checks || []).filter((c) => c.status === 'failed');
  return h('div.sched-precheck-result', { dataset: { ok: String(result.ok) }, role: result.ok ? 'status' : 'alert' },
    h('div.sched-precheck-title', result.ok ? '预检通过，无阻断项；不会自动保存或运行' : `预检未通过，已阻止操作：${failed.map((c) => c.label).join('、')}`),
    h('ul.sched-precheck-checks', (result.checks || []).map((c) => {
      const status = PRECHECK_STATUS[c.status] || PRECHECK_STATUS.skipped;
      return h('li', { dataset: { check: c.id, status: c.status } },
        h('span.sched-precheck-mark', { 'aria-hidden': 'true' }, status.glyph),
        h('div.sched-precheck-check-main',
          h('div.sched-precheck-check-label', `${c.label} · ${status.label}`),
          c.detail ? h('div.sched-precheck-detail', c.detail) : null,
          (c.status === 'failed' || c.status === 'warning') && c.fix
            ? h('div.sched-precheck-fix', (c.status === 'warning' ? '可选：' : '修复：') + c.fix) : null));
    })));
}

function showPrecheckMenu(anchor, result, { retry = null, recheck = null } = {}) {
  if (!panelVisible(anchor)) return;
  const items = [];
  if (recheck) items.push({ id: 'recheck', label: '重新预检', onClick: recheck });
  if (retry) items.push({ id: 'retry', label: '修复后重新运行', onClick: retry });
  items.push({ id: 'close', label: '关闭' });
  const r = anchor.getBoundingClientRect();
  const menu = contextMenu(r.left, r.bottom + 4, items, { wide: true, anchor, label: '定时任务环境预检' });
  // Keep the menu's anchor, focus, outside-click and Esc behavior, but render
  // full actionable text rather than ellipsizing it into menu-row subtitles.
  menu.classList.add('sched-precheck-menu');
  menu.prepend(precheckPanel(result));
  const box = menu.getBoundingClientRect();
  menu.style.left = Math.max(4, Math.min(r.left, innerWidth - box.width - 6)) + 'px';
  menu.style.top = Math.max(4, Math.min(r.bottom + 4, innerHeight - box.height - 6)) + 'px';
}

// FT127-03: a demo to schedule, opened in the editor once the section has
// loaded its targets. liveDraft opens it right away when the section is up.
let pendingDraft = null;
let liveDraft = null;
let activeScheduledSync = null;
let scheduledVisBound = false;
const syncScheduledOnShow = () => { activeScheduledSync?.(); };
function panelVisible(el) {
  if (!el?.isConnected) return false;
  for (let p = el; p; p = p.parentElement) if (p.hidden) return false;
  return true;
}

export function scheduledSection(box) {
  liveDraft = null;
  ensureStylesheet('scheduled', asset('/css/scheduled.css'));
  // The section reads and edits the host it was opened for, even when a
  // request is still on its way after the page moved to another host (L1).
  const hostID = activeHostID();
  const hostApi = apiFor(hostID);
  const err = h('p.error-text', { role: 'alert', hidden: true });
  const paused = h('p.sched-paused', { role: 'status', hidden: true });
  const list = h('div.sched-list', h('div.sched-empty', '正在读取…'));
  const editor = h('div.sched-editor', { hidden: true });
  const create = h('button.btn.sm.primary', { type: 'button', disabled: true, onclick: () => openEditor(null) }, icon('plus'), '新建定时任务');
  const head = h('div.sched-head',
    h('p.settings-desc', '按本地时区运行 cron 表达式。新建后默认停用；上一轮还在运行时跳过本轮。'),
    h('div.sched-head-actions',
      hostApi.listDemos ? h('button.btn.sm', { type: 'button', title: '把演示库里的一段演示挂成定时冒烟检查', onclick: () => pickDemo() }, icon('clock'), '定时回放演示…') : null,
      create));
  box.append(h('h2.settings-h', '定时任务'), head, err, paused, list, editor);

  let data = { items: [], timezone: '' };
  let projects = [], workspaces = [], roles = [], profiles = [];
  let loaded = false, loading = false, loadSeq = 0;

  const showLoadError = (e) => { err.hidden = !e; err.textContent = e ? '读取或保存失败：' + e : ''; };

  async function load() {
    const seq = ++loadSeq;
    loading = true;
    try {
      const [snap, projs, wss, r, p] = await Promise.all([
        hostApi.scheduledTasks(), hostApi.projects(), hostApi.workspaces(), hostApi.roles().catch(() => ({ roles: [] })), hostApi.profiles().catch(() => []),
      ]);
      if (seq !== loadSeq || !box.isConnected) return;
      data = snap || { items: [] };
      projects = projs || [];
      workspaces = wss || [];
      roles = (r?.roles || []).filter((x) => x.available !== false);
      profiles = (p || []).filter((x) => (x.engine === 'claude' || x.engine === 'codex') && x.available !== false);
      loaded = true;
      create.disabled = false;
      showLoadError('');
      paused.textContent = readOnlyText(data);
      paused.hidden = !paused.textContent;
      renderList();
      liveDraft = (draft) => { if (!panelVisible(box)) return false; openEditor(null, draft); return true; };
      if (pendingDraft && panelVisible(box)) { const d = pendingDraft; pendingDraft = null; openEditor(null, d); }
    } catch (e) {
      if (seq !== loadSeq || !box.isConnected) return;
      showLoadError(e.message || String(e));
    } finally {
      if (seq === loadSeq) loading = false;
    }
  }

  function itemRow(item) {
    const on = item.enabled && !item.invalid;
    const toggle = h('button.switch', {
      type: 'button', role: 'switch', 'aria-label': `启用定时任务 ${item.name}`, 'aria-checked': String(on),
      onclick: async () => {
        if (item.invalid && !item.enabled) {
          toast(`这条定时任务无效，先编辑修正：${item.invalidReason || '原因未知'}`, 'warn');
          return;
        }
        toggle.disabled = true;
        try {
          await hostApi.updateScheduledTask(item.id, { enabled: !on });
          toast(on ? `已停用「${item.name}」` : `已启用「${item.name}」`);
          await load();
        } catch (e) {
          toastError('保存失败：', e);
          toggle.disabled = false;
        }
      },
    }, h('span.knob'));
    const last = item.lastRun ? h('div.sched-last' + (item.lastRun.status === 'failed' ? '.bad' : ''), runText(item.lastRun)) : null;
    // An item stored by an older daemon can be invalid here (for example an
    // enabled cron that never fires). It is not running; show the daemon's
    // reason so the user can fix or delete it. Editing and deleting stay
    // available below.
    const invalid = item.invalid
      ? h('div.sched-last.bad', { role: 'alert' }, `无效，不会运行：${item.invalidReason || '原因未知'}`)
      : null;
    const environment = precheckSummary(item, roles, profiles);
    const precheck = environment ? h('div.sched-precheck-line.' + environment.tone, { role: environment.tone === 'bad' ? 'alert' : 'status' }, environment.text) : null;
    return h('div.sched-item' + (item.enabled && !item.invalid ? '.on' : ''), { dataset: { scheduleId: item.id } },
      h('div.sched-main',
        h('div.sched-title', h('span.nm', item.name), h('span.sched-mode', modeLabel(item.mode)),
          item.mode === 'agent' ? h('span.sched-mode', autonomyLabel(item.autonomy, 'readonly')) : null,
          itemTags(item).map((t) => h('span.sched-mode', t))),
        h('div.sched-meta', h('code', item.cron), cronLabel(item.cron) ? `（${cronLabel(item.cron)}）` : '', ' · ', data.readOnly && item.enabled ? '已暂停' : nextRunText(item)),
        h('div.sched-target', targetLabel(item, projects, workspaces)),
        invalid,
        precheck,
        last),
      h('div.sched-actions',
        h('button.btn.sm', { type: 'button', title: '只读检查目录、CLI、主机和凭据', onclick: (e) => checkNow(item, e.currentTarget) }, icon('check'), '预检'),
        h('button.btn.sm', { type: 'button', title: '预检通过后立即运行一次', onclick: (e) => runNow(item, e.currentTarget) }, icon('bolt'), '运行'),
        h('button.btn.sm', { type: 'button', title: '编辑', onclick: () => openEditor(item) }, icon('edit'), '编辑'),
        h('button.btn.sm', { type: 'button', title: '最近运行', onclick: () => openRuns(item) }, icon('clock'), '记录'),
        h('button.btn.sm', { type: 'button', title: '删除', onclick: (e) => remove(item, e.currentTarget) }, icon('trash')),
        toggle));
  }

  function renderList() {
    list.textContent = '';
    if (!data.items.length) {
      list.append(h('div.sched-empty', '还没有定时任务。新建后默认停用，点「启用」才开始调度。'));
      return;
    }
    for (const item of data.items) list.append(itemRow(item));
  }

  function actionButton(itemID, title) {
    return [...list.querySelectorAll('.sched-item')].find((row) => row.dataset.scheduleId === itemID)
      ?.querySelector(`button[title="${title}"]`) || null;
  }

  async function checkNow(item, button) {
    button.disabled = true;
    let result;
    try {
      result = await hostApi.precheckScheduledTask(item.id);
    } catch (e) {
      result = hostPrecheckFailure(e);
      if (!result) { if (hostFocused(hostID)) toastError('预检失败：', e); button.disabled = false; return null; }
    }
    item.precheck = result;
    if (!box.isConnected) return result;
    renderList();
    if (!panelVisible(box)) return result;
    const anchor = actionButton(item.id, '只读检查目录、CLI、主机和凭据');
    showPrecheckMenu(anchor, result, { recheck: () => checkNow(item, anchor) });
    return result;
  }

  async function runNow(item, button) {
    button.disabled = true;
    try {
      // loomd checks and dispatches atomically with respect to edits: a failed
      // check returns the full result and never appends a running round.
      const run = await hostApi.runScheduledTask(item.id);
      if (hostFocused(hostID)) toast(`预检通过，已开始运行「${item.name}」`);
      await load();
      return run;
    } catch (e) {
      const result = e.body?.precheck || hostPrecheckFailure(e);
      await load();
      if (result) {
        const current = data.items.find((x) => x.id === item.id) || item;
        current.precheck = result;
        if (box.isConnected) renderList();
        const anchor = panelVisible(box) ? actionButton(item.id, '预检通过后立即运行一次') : null;
        if (anchor) showPrecheckMenu(anchor, result, { retry: () => runNow(current, anchor) });
        else if (hostFocused(hostID)) toastError('预检未通过：', e);
      } else if (hostFocused(hostID)) {
        toastError('运行失败：', e);
      }
      return null;
    } finally {
      button.disabled = false;
    }
  }

  // FT46-05: delete at once, undo from the toast. loomd keeps the item and
  // its runs for a minute (schedule.UndoWindow) and restores them as they
  // were; a started task or terminal is never stopped either way.
  async function remove(item, button) {
    try {
      await hostApi.deleteScheduledTask(item.id);
    } catch (e) { toastError('删除失败：', e); return; }
    if (editor._item?.id === item.id) editor.hidden = true;
    const focus = keyboardFocusIn(button);
    data.items = data.items.filter((x) => x.id !== item.id);
    renderList();
    toast(`已删除「${item.name}」`, '', { action: { label: '撤销', run: () => restore(item) }, focus });
  }

  async function restore(item) {
    try {
      await hostApi.restoreScheduledTask(item.id);
      toast(`已恢复「${item.name}」`);
    } catch (e) { toastError('撤销失败：', e); }
    await load();
  }

  // ---------- editor ----------
  // draft prefills a new item (FT127-03); item edits a saved one.
  function openEditor(item, draft = null) {
    editor._item = item;
    editor.hidden = false;
    renderEditor(item, draft);
    editor.scrollIntoView({ block: 'nearest' });
    editor.querySelector('input')?.focus();
  }

  function renderEditor(item, draft) {
    const isNew = !item;
    const src = item || draft || {};
    // FT43-03: a new item starts at the level saved last time (said next to
    // the select); a saved item or a prefilled draft with a level shows its own.
    const start = !item && !src.autonomy ? initialAutonomy(store.get(LAST_AUTONOMY_KEY, {}), 'scheduled', 'readonly') : { id: src.autonomy || 'readonly', remembered: false };
    const f = {
      name: src.name || '',
      cron: src.cron || '0 9 * * *',
      projectId: src.projectId || workspaces.find((w) => w.id === src.workspaceId)?.projectId || projects[0]?.id || '',
      workspaceId: src.workspaceId || '',
      dir: src.dir || '',
      mode: src.mode || 'agent',
      role: src.role || '',
      cli: src.cli || '',
      autonomy: start.id,
      prompt: src.prompt || '',
      command: src.command || '',
      enabled: !!src.enabled,
      notify: item ? item.notify : (src.notify || 'failure'),
      catchUp: !!src.catchUp,
    };
    const err = h('p.error-text', { role: 'alert', hidden: true });
    const preview = h('div.sched-preview', { 'aria-live': 'polite' });
    const agentBlock = h('div.sched-block');
    const shellBlock = h('div.sched-block');
    const targetProject = h('select', { 'aria-label': '项目' });
    const targetWs = h('select', { 'aria-label': '工作区' });
    const dir = h('input.text.code', { value: f.dir, placeholder: '项目内的绝对路径', spellcheck: 'false', 'aria-label': '目录' });

    const projectOptions = () => projects.map((p) => h('option', { value: p.id, selected: p.id === f.projectId }, p.name));
    const wsOptions = () => workspaces.filter((w) => w.projectId === f.projectId)
      .map((w) => h('option', { value: w.id, selected: w.id === f.workspaceId }, w.name));
    const defaultDir = () => {
      const p = projects.find((x) => x.id === f.projectId);
      const ws = workspaces.find((x) => x.id === f.workspaceId);
      return ws?.path || p?.path || '';
    };
    const paintTargets = (reset = false) => {
      targetProject.replaceChildren(...projectOptions());
      if (reset || !workspaces.some((w) => w.id === f.workspaceId && w.projectId === f.projectId)) {
        f.workspaceId = workspaces.find((w) => w.projectId === f.projectId)?.id || '';
      }
      targetWs.replaceChildren(...wsOptions());
      if (!f.dir) f.dir = defaultDir();
      dir.value = f.dir;
    };
    targetProject.addEventListener('change', () => { f.projectId = targetProject.value; f.dir = ''; paintTargets(true); });
    targetWs.addEventListener('change', () => {
      f.workspaceId = targetWs.value;
      const ws = workspaces.find((x) => x.id === f.workspaceId);
      f.dir = ws?.path || '';
      dir.value = f.dir;
    });
    dir.addEventListener('input', () => { f.dir = dir.value; });
    paintTargets();

    const name = h('input.text', { value: f.name, placeholder: '例如：每天检查 MR 的 CI', 'aria-label': '名称' });
    name.addEventListener('input', () => { f.name = name.value; });
    const cron = h('input.text.code', { value: f.cron, placeholder: '* * * * *', spellcheck: 'false', 'aria-label': 'cron 表达式' });
    let previewTimer = 0;
    const previewCron = async () => {
      f.cron = cron.value.trim();
      if (!f.cron) { preview.textContent = ''; return; }
      try {
        const r = await hostApi.previewSchedule(f.cron);
        preview.className = 'sched-preview';
        const label = cronLabel(f.cron);
        preview.replaceChildren(label ? h('span.sched-cron-name', label + ' · ') : '', h('span', '下次运行：'), h('span.sched-times', (r.next || []).slice(0, 3).map((t) => timeTag(t))));
      } catch (e) {
        preview.className = 'sched-preview bad';
        showError(preview, e);
      }
    };
    const presets = h('div.sched-presets', { role: 'group', 'aria-label': '常用时间' }, CRON_PRESETS.map((p) =>
      h('button.sched-preset', { type: 'button', title: p.cron, dataset: { cron: p.cron }, onclick: () => {
        cron.value = p.cron;
        clearTimeout(previewTimer);
        paintPresets();
        previewCron();
      } }, p.label)));
    const paintPresets = () => {
      const label = cronLabel(cron.value);
      for (const b of presets.querySelectorAll('button')) b.setAttribute('aria-pressed', String(b.textContent === label));
    };
    cron.addEventListener('input', () => { f.cron = cron.value; paintPresets(); clearTimeout(previewTimer); previewTimer = setTimeout(previewCron, 250); });
    paintPresets();
    previewCron();

    const modeSeg = h('div.seg', { role: 'group', 'aria-label': '执行方式' }, MODE_OPTIONS.map((m) =>
      h('button', { type: 'button', 'aria-pressed': f.mode === m.id ? 'true' : 'false', title: m.hint, onclick: () => { f.mode = m.id; paintMode(); } }, m.label)));
    const paintMode = () => {
      for (const b of modeSeg.querySelectorAll('button')) b.setAttribute('aria-pressed', String(b.textContent === modeLabel(f.mode)));
      agentBlock.hidden = f.mode !== 'agent';
      shellBlock.hidden = f.mode !== 'shell';
    };

    // agent mode
    let dispatchMode = f.role ? 'role' : f.cli ? 'cli' : (roles.length ? 'role' : 'cli');
    const roleOrCli = h('div.seg', { role: 'group', 'aria-label': '派发方式' },
      [['role', '角色'], ['cli', 'CLI']].map(([v, label]) => h('button', {
        type: 'button', 'aria-pressed': dispatchMode === v ? 'true' : 'false',
        onclick: () => { dispatchMode = v; if (v === 'role') { f.cli = ''; } else { f.role = ''; } paintAgent(); },
      }, label)));
    const roleSelect = h('select', { 'aria-label': '角色' });
    const cliSelect = h('select', { 'aria-label': 'CLI' });
    const fixedPermission = h('span.fixed-permission', { hidden: true }, '权限固定');
    const permissionProblem = h('div.permission-problem', { role: 'alert', hidden: true });
    const agentTargetLabel = h('div.lbl.sched-agent-target', '角色');
    const autonomy = h('select', { 'aria-label': AUTONOMY_FIELD }, AUTONOMY.map((a) => h('option', { value: a.id, selected: a.id === f.autonomy, title: a.hint }, a.label)));
    const lastNote = h('div.hint.autonomy-last', { hidden: !start.remembered }, '上次选的');
    autonomy.addEventListener('change', () => { f.autonomy = autonomy.value; lastNote.hidden = !start.remembered || f.autonomy !== start.id; paintWarning(); });
    const warning = h('p.sched-warning', { role: 'alert', hidden: true });
    const paintWarning = () => {
      const p = scheduleProfile(f, roles, profiles);
      fixedPermission.hidden = !p?.fixedPermission;
      fixedPermission.title = p?.fixedPermission || '';
      const blocked = p && levelBlocked(p, f.autonomy);
      permissionProblem.hidden = !blocked;
      permissionProblem.textContent = blocked ? `需处理：${blocked}` : '';
      const write = f.autonomy !== 'readonly';
      warning.hidden = !write;
      const can = f.autonomy === 'workspace' ? '可以修改文件' : '可以修改文件和执行命令';
      warning.textContent = write ? `写权限：定时任务会以「${autonomyLabel(f.autonomy)}」运行 Agent，${can}。请确认目录与提示词。` : '';
    };
    const prompt = h('textarea.text', { rows: '4', placeholder: '例如：检查这几个 MR 的 CI，汇总失败项和最近日志', 'aria-label': '提示词' }, f.prompt);
    prompt.addEventListener('input', () => { f.prompt = prompt.value; });
    function paintAgent() {
      const useRole = dispatchMode === 'role';
      for (const b of roleOrCli.querySelectorAll('button')) b.setAttribute('aria-pressed', String((b.textContent === '角色') === useRole));
      roleSelect.hidden = !useRole;
      cliSelect.hidden = useRole;
      agentTargetLabel.textContent = useRole ? '角色' : 'CLI';
      if (useRole && !f.role) f.role = roles[0]?.name || '';
      if (!useRole && !f.cli) f.cli = profiles[0]?.name || '';
      roleSelect.replaceChildren(...(f.role && !roles.some((r) => r.name === f.role) ? [h('option', { value: f.role, selected: true }, `${f.role}（已不在角色表）`)] : []),
        ...roles.map((r) => h('option', { value: r.name, selected: r.name === f.role }, `${r.name}（${r.cli}）`)));
      cliSelect.replaceChildren(...(f.cli && !profiles.some((p) => p.name === f.cli) ? [h('option', { value: f.cli, selected: true }, `${f.cli}（不可用）`)] : []),
        ...profiles.map((p) => h('option', { value: p.name, selected: p.name === f.cli }, p.name)));
      roleSelect.onchange = () => { f.role = roleSelect.value; f.cli = ''; paintWarning(); };
      cliSelect.onchange = () => { f.cli = cliSelect.value; f.role = ''; paintWarning(); };
      paintWarning();
    }
    if (!f.role && !f.cli && roles.length) f.role = roles[0].name;
    paintAgent();

    agentBlock.append(
      h('div.sched-row', h('div.lbl', '派发方式'), h('div.sched-ctrl', roleOrCli)),
      h('div.sched-row', agentTargetLabel, h('div.sched-ctrl', roleSelect, cliSelect, fixedPermission, permissionProblem)),
      h('div.sched-row', h('div.lbl', AUTONOMY_FIELD), h('div.sched-ctrl', autonomy, lastNote,
        h('div.hint', '默认只读；写权限需要在这里显式选择'), warning)),
      h('div.sched-row', h('div.lbl', '提示词'), h('div.sched-ctrl', prompt)));

    // FT55-02 notify level and FT55-01 catch-up; loomd applies both.
    const notifySeg = h('div.seg', { role: 'group', 'aria-label': '通知' }, NOTIFY_OPTIONS.map((o) =>
      h('button', { type: 'button', 'aria-pressed': String(f.notify === o.id), title: o.hint, dataset: { notify: o.id }, onclick: () => {
        f.notify = o.id;
        for (const b of notifySeg.querySelectorAll('button')) b.setAttribute('aria-pressed', String(b.dataset.notify === f.notify));
        notifyHint.textContent = o.hint;
      } }, o.label)));
    const notifyHint = h('div.hint', NOTIFY_OPTIONS.find((o) => o.id === f.notify)?.hint || '');
    const catchUp = h('input', { type: 'checkbox', checked: f.catchUp || undefined, onchange: () => { f.catchUp = catchUp.checked; } });

    // shell mode
    const command = h('textarea.text.code', { rows: '3', placeholder: '例如：./scripts/health-check.sh', 'aria-label': '命令', spellcheck: 'false' }, f.command);
    command.addEventListener('input', () => { f.command = command.value; });
    shellBlock.append(h('div.sched-row', h('div.lbl', '命令'), h('div.sched-ctrl', command,
      h('div.hint', '在新的后台终端里运行，不注入 Agent；退出码非 0 记为失败'))));

    const precheckBox = h('div.sched-precheck', { hidden: true });
    const bodyFromForm = () => ({
      name: f.name.trim(), cron: f.cron.trim(), projectId: f.projectId, workspaceId: f.workspaceId, dir: f.dir.trim(), mode: f.mode,
      role: f.mode === 'agent' ? f.role : '', cli: f.mode === 'agent' ? f.cli : '',
      autonomy: f.mode === 'agent' ? f.autonomy : '', prompt: f.mode === 'agent' ? f.prompt : '',
      command: f.mode === 'shell' ? f.command : '',
      notify: f.notify, catchUp: f.catchUp,
    });
    const paintPrecheck = (result) => {
      err.hidden = true;
      precheckBox.hidden = false;
      precheckBox.replaceChildren(precheckPanel(result));
      precheckBox.scrollIntoView({ block: 'nearest' });
    };
    let busy = false;
    const setBusy = (value, action = '') => {
      busy = value;
      saveButton.disabled = value;
      checkButton.disabled = value;
      saveButton.textContent = value && action === 'save' ? '预检并保存…' : (isNew ? '保存（停用）' : '保存');
      checkButton.textContent = value && action === 'check' ? '预检中…' : '检查环境';
    };
    const validBody = () => {
      const bad = formProblem(f);
      if (bad) { err.hidden = false; err.textContent = bad; precheckBox.hidden = true; return null; }
      err.hidden = true;
      precheckBox.hidden = true;
      return bodyFromForm();
    };
    const save = async () => {
      if (busy) return;
      const body = validBody();
      if (!body) return;
      setBusy(true, 'save');
      try {
        // The daemon performs the same precheck before its write. A refusal
        // carries every failed check; nothing is created or updated first.
        if (isNew) {
          await hostApi.createScheduledTask(body);
          toast('预检通过，已保存，默认停用。点「启用」开始调度');
        } else {
          await hostApi.updateScheduledTask(item.id, body);
          toast(`预检通过，已保存「${body.name}」`);
        }
        // Only a level picked here counts: renaming an item keeps the last pick.
        if (body.mode === 'agent' && (isNew || body.autonomy !== (item.autonomy || 'readonly'))) store.set(LAST_AUTONOMY_KEY, rememberAutonomy(store.get(LAST_AUTONOMY_KEY, {}), 'scheduled', body.autonomy));
        editor.hidden = true;
        await load();
      } catch (e) {
        const result = e.body?.precheck || hostPrecheckFailure(e);
        if (result) paintPrecheck(result);
        else { err.hidden = false; showError(err, e); }
      } finally {
        setBusy(false);
      }
    };
    const checkDraft = async () => {
      if (busy) return;
      const body = validBody();
      if (!body) return;
      setBusy(true, 'check');
      try {
        paintPrecheck(await hostApi.precheckSchedule(body));
      } catch (e) {
        const result = hostPrecheckFailure(e);
        if (result) paintPrecheck(result);
        else { err.hidden = false; showError(err, e); }
      } finally {
        setBusy(false);
      }
    };
    const checkButton = h('button.btn.sm', { type: 'button', onclick: checkDraft }, '检查环境');
    const saveButton = h('button.btn.sm.primary', { type: 'button', onclick: save }, isNew ? '保存（停用）' : '保存');

    const form = h('div.sched-form',
      h('div.sched-form-head', h('h3', isNew ? '新建定时任务' : `编辑「${item.name}」`),
        h('button.icon-btn', { type: 'button', title: '关闭', 'aria-label': '关闭编辑表单', onclick: () => { editor.hidden = true; } }, icon('x'))),
      h('div.sched-row', h('div.lbl', '名称'), h('div.sched-ctrl', name)),
      h('div.sched-row', h('div.lbl', '时间表'), h('div.sched-ctrl', cron, presets, preview,
        h('div.hint', '5 段 cron：分 时 日 月 周，按 Argo 服务端本地时区运行。'))),
      h('div.sched-row', h('div.lbl', '项目'), h('div.sched-ctrl', targetProject)),
      h('div.sched-row', h('div.lbl', '工作区'), h('div.sched-ctrl', targetWs)),
      h('div.sched-row', h('div.lbl', '目录'), h('div.sched-ctrl', h('div.sched-dir', dir,
        h('button.btn.sm', { type: 'button', onclick: async () => {
          const picked = await pickFolder({ title: '选择定时任务的运行目录', start: f.dir || defaultDir() });
          if (typeof picked === 'string' && picked) { f.dir = picked; dir.value = picked; }
        } }, '选择…')))),
      h('div.sched-row', h('div.lbl', '执行方式'), h('div.sched-ctrl', modeSeg)),
      agentBlock, shellBlock,
      h('div.sched-row', h('div.lbl', '通知'), h('div.sched-ctrl', notifySeg, notifyHint)),
      h('div.sched-row', h('div.lbl', '错过时'), h('div.sched-ctrl', h('label.sched-check', catchUp, '错过后补跑一次'),
        h('div.hint', 'Argo 没在运行时错过的轮次，恢复后立刻补跑最近一轮，只补一次'))),
      h('div.sched-row', h('div'), h('div.sched-ctrl', err)),
      h('div.sched-row', h('div'), h('div.sched-ctrl', precheckBox)),
      h('div.sched-row', h('div'), h('div.sched-form-actions',
        h('button.btn.sm', { type: 'button', onclick: () => { editor.hidden = true; } }, '取消'),
        checkButton,
        saveButton)));
    editor.replaceChildren(form);
    paintMode();
  }

  // ---------- recent runs ----------
  async function openRuns(item) {
    let runs = [];
    try { runs = (await hostApi.scheduledRuns(item.id, 50)).runs || []; }
    catch (e) { if (hostFocused(hostID)) toastError('读取运行记录失败：', e); return; }
    if (!panelVisible(box)) return;
    const rows = runs.length ? runs.map((r) => h('button.sched-run', {
      type: 'button', dataset: { tone: runTone(r.status) },
      title: runTarget(r) ? '点击打开对应的任务或终端' : undefined,
      onclick: () => { close(); openRun(r, item); },
    }, h('span.sched-run-state', runLabel(r)),
    h('span.sched-run-main', timeTag(r.plan) || h('span'), h('span.sched-run-sum', r.summary || r.error || '')),
    runTarget(r) ? h('span.sched-run-open', runTarget(r).kind === 'task' ? '打开任务' : '打开终端') : null)) :
      [h('div.sched-empty', '还没有运行记录')];
    let close = () => {};
    const done = modal({
      title: `「${item.name}」最近运行`,
      body: h('div.sched-runs', h('div.sched-runs-head', `本地时区 · 最近 ${runs.length} 次`), rows),
      buttons: [{ label: '关闭', value: null }],
      init: (ctl) => { close = () => ctl.close(null); },
    });
    await done;
  }

  async function openRun(run, item) {
    const target = runTarget(run);
    if (!target) { toast('这条记录没有可打开的任务或终端', 'warn'); return; }
    if (target.kind === 'terminal') return openTerminal(run, item);
    try {
      const t = await hostApi.taskTranscript(target.id, 0, 0);
      if (!panelVisible(box) || !hostFocused(hostID)) return;
      const offer = continueOffer(t);
      const picked = await modal({
        title: `任务 ${target.id}`,
        body: h('div.sched-task',
          h('div.sched-task-head',
            h('span.sched-run-state', { dataset: { tone: runTone(run.status) } }, runLabel(run)),
            h('span', t.status || ''), run.summary ? h('span.sched-run-sum', run.summary) : null),
          run.error ? h('p.error-text', errorView({ message: run.error, detail: run.errorDetail })) : null,
          h('pre.sched-log', t.text || '（还没有过程输出）'),
          offer.hint ? h('p.hint', offer.hint) : null),
        buttons: taskButtons(offer),
      });
      if (picked === 'continue' && hostFocused(hostID)) await continueTask(target.id, run.ws || item?.workspaceId, hostID);
    } catch (e) {
      if (hostFocused(hostID)) toastError('读取任务失败：', e);
    }
  }

  async function openTerminal(run, item) {
    return focusScheduledTerminal(run.terminalId, run.ws || item?.workspaceId, hostID);
  }

  // ---------- demo replay (FT127-03) ----------
  async function pickDemo() {
    const current = hostFocused(hostID) ? (app.wsId || '') : '';
    const initialWs = workspaces.some((w) => w.id === current) ? current : (workspaces[0]?.id || '');
    const wsSel = h('select', { 'aria-label': '工作区' }, workspaces.map((w) => h('option', { value: w.id, selected: w.id === initialWs }, w.name)));
    if (initialWs) wsSel.value = initialWs;
    const rows = h('div.sched-runs');
    const note = h('p.sched-warning', { role: 'alert', hidden: true });
    let close = () => {};
    let fillSeq = 0;
    const fill = async () => {
      const seq = ++fillSeq;
      const ws = wsSel.value;
      note.hidden = true;
      if (!ws) {
        rows.replaceChildren(h('div.sched-empty', '还没有工作区。'));
        return;
      }
      rows.replaceChildren(h('div.sched-empty', '正在读取…'));
      let demos = [];
      try { demos = (await hostApi.listDemos(ws)).demos || []; }
      catch (e) {
        if (seq !== fillSeq) return;
        rows.replaceChildren(h('div.sched-empty', '读取演示库失败：' + e.message));
        return;
      }
      if (seq !== fillSeq) return;
      rows.replaceChildren(...(demos.length ? demos.map((d) => h('button.sched-run', {
        type: 'button', onclick: () => {
          if (!panelVisible(box) || !hostFocused(hostID)) { close(); return; }
          if (scheduleDemoReplay(ws, d, (msg) => { note.textContent = msg; note.hidden = false; })) close();
        },
      }, h('span.sched-run-main', h('span', d.name || d.id), h('span.sched-run-sum',
        `${d.steps ?? '?'} 步` + (d.vars?.length ? ` · 需要变量 ${d.vars.join('、')}` : '')))))
        : [h('div.sched-empty', '这个工作区的演示库是空的。在浏览器里录一段演示并交出后，它会出现在这里。')]));
    };
    wsSel.addEventListener('change', fill);
    await fill();
    if (!panelVisible(box) || !hostFocused(hostID)) return;
    await modal({
      title: '定时回放演示',
      body: h('div.sched-demo-pick', { dataset: { draft: 'off' } }, h('div.sched-row', h('div.lbl', '工作区'), h('div.sched-ctrl', wsSel)), note, rows,
        h('p.hint', '用 Shell 方式在后台终端里运行 argo browser replay，任一步失败即退出码非 0；默认「只在失败时」通知。')),
      buttons: [{ label: '取消', value: null }],
      init: (ctl) => { close = () => ctl.close(null); },
      onDispose: () => { fillSeq++; },
    });
  }

  function sync() {
    if (!panelVisible(box)) return;
    if (!loaded && !loading) { load(); return; }
    if (loaded && pendingDraft) { const d = pendingDraft; pendingDraft = null; openEditor(null, d); }
  }
  activeScheduledSync = sync;
  if (!scheduledVisBound) {
    scheduledVisBound = true;
    bus.on('settings-visibility', syncScheduledOnShow);
    bus.on('settings-category', syncScheduledOnShow);
  }
  sync();
  return box;
}

// scheduleDemoReplay opens the editor with a library demo as a new shell
// round (FT127-03); the demo library's menu can call it as well. refuse gets
// the reason a demo cannot be scheduled (it needs variables).
export function scheduleDemoReplay(ws, demo, refuse = (msg) => toast(msg, 'warn')) {
  const r = demoReplayItem(demo, ws);
  if (r.error) { refuse(r.error); return false; }
  if (liveDraft?.(r.draft)) return true;
  pendingDraft = r.draft;
  return openSettings('schedule');
}

settingsCategories.push({ id: 'schedule', label: '定时任务', after: 'automation', render: scheduledSection });

// ---------- command palette ----------
register('scheduledTasks', {
  title: '定时任务…', category: '自动化', icon: 'clock',
  run: () => openSettings('schedule'),
});

// ---------- completion / failure notices ----------
// The message is a button (A-07); the last notice stays reachable from the
// palette after its toast is gone.
let lastNotice = null;
function clickableToast(n, hostID = activeHostID()) {
  const notice = n?.hostID ? n : { ...n, hostID };
  lastNotice = notice;
  const t = toast(notice.title + '：' + notice.body, '', { ms: 7000, open: () => openNotice(notice) });
  if (t) t.title = '点击打开对应的任务或终端';
}
register('openLastNotice', {
  title: '打开最近一条定时任务通知', category: '自动化', icon: 'clock',
  enabled: () => !!lastNotice,
  run: () => { openNotice(lastNotice); return true; },
});

async function focusScheduledTerminal(terminalId, ws, hostID = activeHostID()) {
  if (ws) {
    bus.emit('open-in-workspace', {
      hostID,
      ws,
      then: async () => {
        try {
          const term = await import('./terminals.js');
          if (!stillFocused({ hostID, wsID: ws })) return;
          closeSettings({ focus: false });
          if (!term.focusTerminal(terminalId)) toast('该次运行的终端已清理', 'warn');
        } catch (e) { toastError('打开终端失败：', e); }
      },
    });
    return;
  }
  try {
    if (hostID && hostID !== activeHostID()) {
      const main = await import('./main.js');
      await main._debug.focusHost(hostID);
      if (!hostFocused(hostID)) return;
    }
    const term = await import('./terminals.js');
    if (!hostFocused(hostID)) return;
    closeSettings({ focus: false });
    if (!term.focusTerminal(terminalId)) toast('该次运行的终端已清理', 'warn');
  } catch (e) {
    toastError('打开终端失败：', e);
  }
}

let noticeOpenSeq = 0;
const removedHostEpoch = new Map();
const inFlightNotices = new Map();

async function openNotice(n) {
  if (!n) return;
  const hostID = n?.hostID || activeHostID();
  const originHost = activeHostID();
  const epoch = removedHostEpoch.get(hostID) || 0;
  const hostApi = apiFor(hostID);
  if (n.taskId) {
    const dedupeKey = `${hostID}\0${n.runId || ''}\0${n.taskId}`;
    const existing = inFlightNotices.get(dedupeKey);
    if (existing && existing()) return;
    const seq = ++noticeOpenSeq;
    const intent = typeof beginNavigation === 'function' ? beginNavigation() : () => true;
    const stillValid = () => seq === noticeOpenSeq && intent()
      && (typeof hostFocused !== 'function' || hostFocused(originHost))
      && (removedHostEpoch.get(hostID) || 0) === epoch;
    inFlightNotices.set(dedupeKey, stillValid);
    ensureStylesheet('scheduled', asset('/css/scheduled.css'));
    try {
      const run = n.runId ? await hostApi.scheduledRun(n.runId) : null;
      if (!stillValid()) return;
      return await openRunFromNotice(run || { taskId: n.taskId, status: 'done' }, n, hostID, { intent, stillValid });
    } catch (e) {
      if (stillValid()) toastError('读取任务失败：', e);
      return;
    } finally {
      if (inFlightNotices.get(dedupeKey) === stillValid) inFlightNotices.delete(dedupeKey);
    }
  }
  if (n.terminalId) {
    return focusScheduledTerminal(n.terminalId, n.ws, hostID);
  }
  const intent = typeof beginNavigation === 'function' ? beginNavigation() : () => true;
  if (hostID !== activeHostID()) {
    try {
      const main = await import('./main.js');
      await main._debug.focusHost(hostID, { intent });
      if (!intent() || !hostFocused(hostID) || (removedHostEpoch.get(hostID) || 0) !== epoch) return;
    } catch (e) {
      if (intent() && (removedHostEpoch.get(hostID) || 0) === epoch) toastError('切换主机失败：', e);
      return;
    }
  } else if (!intent() || (removedHostEpoch.get(hostID) || 0) !== epoch) {
    return;
  }
  openSettings('schedule');
}

async function openRunFromNotice(run, n, hostID = n?.hostID || activeHostID(), guard = null) {
  ensureStylesheet('scheduled', asset('/css/scheduled.css'));
  const originHost = activeHostID();
  const epoch = removedHostEpoch.get(hostID) || 0;
  const intent = guard?.intent || (typeof beginNavigation === 'function' ? beginNavigation() : () => true);
  const stillValid = guard?.stillValid || (() => intent()
    && (typeof hostFocused !== 'function' || hostFocused(originHost))
    && (removedHostEpoch.get(hostID) || 0) === epoch);
  const hostApi = apiFor(hostID);
  try {
    const t = await hostApi.taskTranscript(n.taskId, 0, 0);
    if (!stillValid()) return;
    const offer = continueOffer(t);
    const picked = await modal({
      title: n.title,
      navigationIntent: intent,
      body: h('div.sched-task',
        h('div.sched-task-head', h('span.sched-run-state', { dataset: { tone: runTone(run.status) } }, runLabel(run)),
          h('span', t.status || ''), h('span.sched-run-sum', n.body)),
        h('pre.sched-log', t.text || '（还没有过程输出）'),
        offer.hint ? h('p.hint', offer.hint) : null),
      buttons: taskButtons(offer),
    });
    if (picked === 'continue' && stillValid()) await continueTask(n.taskId, n.ws || run?.ws, hostID);
  } catch (e) {
    if (stillValid()) toastError('读取任务失败：', e);
  }
}

const taskButtons = (offer) => [
  ...(offer.button ? [{ label: CONTINUE_LABEL, value: 'continue', primary: true }] : []),
  { label: '关闭', value: null },
];

// FT55-03: an interactive Agent forked from the round's session, in the
// round's workspace; loomd takes the directory, CLI and permission level
// from the task record. The new terminal gets the focus, its input empty.
async function continueTask(taskId, ws, hostID = activeHostID()) {
  const hostApi = apiFor(hostID);
  const runInCurrent = async () => {
    const here = app.wsId;
    const focus = { hostID, wsID: here };
    if (!stillFocused(focus)) return;
    const info = await hostApi.continueTask(taskId, { ws: here });
    if (!stillFocused(focus)) return;
    const term = await import('./terminals.js');
    if (!stillFocused(focus)) return;
    const pane = term.adoptTerminal(info);
    if (!pane) return;
    closeSettings({ focus: false }); // the runs list lives on the settings page
    term.revealPane(pane.key, { focus: true });
  };
  if (ws && (hostID !== activeHostID() || ws !== app.wsId)) {
    bus.emit('open-in-workspace', {
      hostID,
      ws,
      then: () => runInCurrent().catch((e) => toastError('接着问失败：', e)),
    });
    return;
  }
  try {
    if (!ws && hostID !== activeHostID()) {
      const main = await import('./main.js');
      await main._debug.focusHost(hostID);
      if (!hostFocused(hostID)) return;
    }
    await runInCurrent();
  } catch (e) {
    toastError('接着问失败：', e);
  }
}

// The notice stream belongs to the focused host; its seen-ids are that host's.
let socket = null, socketHost = null;
const noticesByHost = new Map();
function noticesFor(hostID) {
  let notices = noticesByHost.get(hostID);
  if (!notices) {
    const key = storageSlot('loom.scheduled.notices', hostID);
    notices = new ScheduledNotices({
      seen: store.get(key, []),
      notify: (n) => { clickableToast(n, hostID); nativeNotify(n.title, n.body, n.id, hostID); },
      save: (ids) => store.set(key, ids),
      warn: () => toast('浏览器拒绝保存通知去重记录（存储空间不足或被禁用），刷新前仍会去重', 'err'),
    });
    noticesByHost.set(hostID, notices);
  }
  return notices;
}
function connectNotices() {
  if (socket && socketHost !== activeHostID()) { socket.close(); socket = null; }
  if (!socket) {
    const notices = noticesFor(socketHost = activeHostID());
    socket = new LiveSocket('/api/scheduled/events', { client: activeClient(), onText: (m) => notices.receive(m) });
  }
}
onCapsReady(connectNotices);
bus.on('host', connectNotices);
bus.on('hosts-removed', (ids) => {
  for (const id of ids || []) {
    removedHostEpoch.set(id, (removedHostEpoch.get(id) || 0) + 1);
    noticesByHost.delete(id);
    if (lastNotice?.hostID === id) lastNotice = null;
    if (socket && socketHost === id) { socket.close(); socket = null; socketHost = null; }
    for (const k of [...inFlightNotices.keys()]) {
      if (k.startsWith(id + '\0')) inFlightNotices.delete(k);
    }
  }
});
window.addEventListener('pagehide', () => { socket?.close(); socket = null; });
window.addEventListener('pageshow', (e) => { if (e.persisted) connectNotices(); });

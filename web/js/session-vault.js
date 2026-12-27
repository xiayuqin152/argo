import { h, icon, cliLogo, cliLabel, bus, timeTag, morph } from './util.js';
import { apiFor } from './api.js';
import { app, focusRef, stillFocused } from './state.js';
import { modal, toast, toastError, contextMenu } from './ui.js';
import { copyText } from './clipboard.js';
import { cachedProfiles, refreshProfiles } from './profiles-cache.js';
import { sessionCliChoice, engineLabel, shortCwd, originTag, snippetParts, matchRoleLabel } from './sessions-model.js';
import { VAULT_PAGE, vaultKey, vaultQuery, vaultPageRows, vaultResumeTarget, vaultDetailFields, staleVaultFilters } from './session-vault-model.js';
import { openFileView } from './file-view.js';
import { autoLabel } from './agentrail-model.js';
import { searchInstallView } from './dependency-install.js';
import { openSessionView } from './session-view.js';
import { parseKey, taskKey, contextRoots } from './contexts.js';
import { openSessionExport } from './session-export.js';
import { openSessionTrash } from './session-trash.js';
import { openSessionCleanup } from './session-cleanup.js';
import { openSessionFork } from './fork.js';
import { refresh as refreshRestoreBar, pickEndedRuns } from './restore.js';
import { resumeAllText, resumeAllNames, resumeMemory } from './end-reason-model.js';
import { resultText, heldTerminal } from './restore-model.js';
import { openTerminal, registerPaneType, addPane, allPanes, revealPane, notePaneFocus, closePane } from './terminals.js';
import { createPaneCloseButton } from './pane-close.js';
import { launchNativeSession } from './sessions.js';
import { sessionFavoriteButton, sameFavorite } from './session-favorites.js';
import { sessionDragAttrs } from './session-drop.js';

export function openSessionVault(options = {}) {
  if (!app.wsId) { toast('先选择一个工作区', 'warn'); return false; }
  const sourceContext = app.ui.ctx;
  const key = `session-vault:${app.wsId}`;
  let pane = allPanes().find((p) => p.key === key);
  if (!pane) pane = addPane({ k: 'session-vault', id: app.wsId }, { ctx: app.ui.ctx });
  if (!pane) return false;
  revealPane(key, { focus: true });
  pane.search({ ...options, sourceContext });
  return true;
}

// The normal pane registry owns creation, tab focus, saved identity and disposal,
// just as it does for file tabs. Queries and transcripts stay out of the layout.
function createSessionVault(leaf, ctx) {
  const key = `session-vault:${leaf.id}`;
  const at = { ...focusRef(), wsID: leaf.id }, hostApi = apiFor(at.hostID);
  const filters = { engine: '', project: '', ws: '', who: '', hideEmpty: true, favorites: false, q: '', body: false, task: '', older: 0 };
  let stopped = false, generation = 0, detailGeneration = 0, restoreGeneration = 0, timer, request, detailRequest, restoreRequest, cleanupRequest;
  let restoreLoaded = false, menuSeq = 0, locationSeq = 0, menuRequest = null;
  const cancelOverlays = () => { menuSeq++; locationSeq++; menuRequest?.abort(); menuRequest = null; };
  let rows = [], nextOffset = 0, currentOffset = 0, profiles = cachedProfiles() || [], selected = '', selectedSource = '', detail = null, deleteArmed = false;
  let installView = null;
  const picked = new Map();
  const safe = () => !stopped && stillFocused(at);
  const visible = () => safe() && !document.hidden && el.isConnected && el.offsetParent !== null
    && !(typeof document !== 'undefined' && document.getElementById?.('overview') && !document.getElementById('overview').hidden);
  const resumeNote = h('span'), resumeMem = h('span.session-resume-mem');
  const resumeAll = h('button.btn.sm.primary', { type: 'button', onclick: async () => {
    resumeAll.disabled = true;
    try {
      const runs = await pickEndedRuns(at.wsID, hostApi, undefined, { isCurrent: safe });
      if (!runs?.length || !safe()) return;
      const r = await hostApi.restoreEndedRun({ ws: at.wsID, runs });
      if (!safe()) return;
      toast(resultText(r), r?.failed?.length ? 'warn' : '');
      if (heldTerminal(r)) await openTerminal(heldTerminal(r), { hostID: at.hostID, ws: at.wsID });
      if (!safe()) return;
      bus.emit('restore-done', r); refreshRestoreBar(at.wsID); load();
    } catch (e) { if (safe()) toastError('续接失败：', e); }
    finally { resumeAll.disabled = false; }
  } }, '全部续接');
  const resumeBar = h('div.session-resume-all', { hidden: true }, resumeNote, resumeMem, resumeAll);
  const status = h('div.vault-status', { role: 'status', 'aria-live': 'polite' });
  const list = h('div.vault-list', { role: 'list', 'aria-label': '历史会话' });
  const details = h('section.vault-details', { 'aria-label': '会话详情' }, h('p.hint', '选择会话查看提示、最近对话和日志。'));
  const input = h('input.text.vault-search', { type: 'search', placeholder: '搜索标题、提示、工作目录或 Session ID…', 'aria-label': '搜索历史会话', spellcheck: 'false', dataset: { localEnter: '1' } });
  const select = (label, options, key) => h('select.text', { 'aria-label': label, onchange: (e) => {
    filters[key] = e.target.value;
    if (key === 'ws' && filters.task && filters.ws !== at.wsID) { filters.task = ''; taskFilter.setAttribute('aria-pressed', 'false'); }
    load({ skipRestore: true });
  } }, options.map(([value, text]) => h('option', { value }, text)));
  const engine = select('Agent 类型', [['', '全部 Agent'], ['claude', 'Claude'], ['codex', 'Codex']], 'engine');
  const project = select('项目', [['', '全部项目']], 'project');
  const older = select('时间', [['0', '全部时间'], ['7', '7 天未更新'], ['30', '30 天未更新'], ['90', '90 天未更新']], 'older');
  const workspace = select('工作区', [['', '全部工作区']], 'ws');
  const who = select('来源', [['', '全部来源'], ['mine', '我开的']], 'who');
  let taskName = '';
  const taskFilter = h('button.btn.sm.vault-current-task', { type: 'button', hidden: true, 'aria-pressed': 'false', title: '只看当前任务各仓库里的会话', onclick: () => {
    filters.task = filters.task ? '' : taskName;
    if (filters.task) { filters.ws = at.wsID; workspace.value = at.wsID; }
    taskFilter.setAttribute('aria-pressed', String(!!filters.task)); load({ skipRestore: true });
  } }, '当前任务');
  const updateTask = (sourceContext) => {
    const k = parseKey(sourceContext), root = k?.type === 'root' ? app.ws?.roots.find((r) => r.path === k.path) : null;
    const name = k?.type === 'task' ? k.name : root?.worktree || '';
    taskName = name && contextRoots(app.ws, taskKey(name)).length ? name : '';
    taskFilter.hidden = !taskName;
    if (filters.task && filters.task !== taskName) { filters.task = ''; taskFilter.setAttribute('aria-pressed', 'false'); return true; }
    return false;
  };
  const mode = h('select.text', { 'aria-label': '搜索范围', onchange: (e) => { filters.body = e.target.value === 'body'; load({ skipRestore: true }); } }, h('option', { value: 'metadata' }, '标题与提示'), h('option', { value: 'body' }, '对话正文'));
  const favorites = h('input', { type: 'checkbox', 'aria-label': '仅看收藏', onchange: (e) => { filters.favorites = e.target.checked; load({ skipRestore: true }); } });
  const favoriteButton = (s) => sessionFavoriteButton(s, { hostID: at.hostID, isCurrent: safe });
  const hideEmpty = h('input', { type: 'checkbox', checked: true, onchange: (e) => { filters.hideEmpty = e.target.checked; load({ skipRestore: true }); } });
  const more = h('button.btn.vault-more', { type: 'button', hidden: true, onclick: () => load({ offset: nextOffset, skipRestore: true }) }, '下一页');
  const previous = h('button.btn.vault-previous', { type: 'button', hidden: true, onclick: () => load({ offset: Math.max(0, currentOffset - VAULT_PAGE), skipRestore: true }) }, '上一页');
  const refresh = h('button.btn.sm', { type: 'button', onclick: () => load({ refresh: true }) }, '刷新');
  const trash = h('button.btn.sm', { type: 'button', onclick: () => {
    void openSessionTrash(at.hostID, { onRestored: () => safe() ? load({ offset: currentOffset }) : undefined });
  } }, '回收站');
  const cleanup = h('button.btn.sm', { type: 'button', onclick: () => {
    cleanupRequest?.abort();
    const ctl = cleanupRequest = new AbortController();
    void openSessionCleanup(at.hostID, { ...filters, q: input.value }, {
      signal: ctl.signal, isCurrent: safe,
      onDone: () => safe() ? load({ offset: currentOffset }) : undefined,
      onOpenTrash: () => { if (safe()) void openSessionTrash(at.hostID, { onRestored: () => safe() ? load({ offset: currentOffset }) : undefined }); },
    }).catch((e) => { if (e.name !== 'AbortError' && safe()) toastError('生成清理计划失败：', e); })
      .finally(() => { if (cleanupRequest === ctl) cleanupRequest = null; });
  } }, '批量清理');
  const chosen = (s) => picked.get(vaultKey(s)) ?? s.profile ?? '';
  const wrap = (fn) => async () => { try { await fn(); } catch (e) { if (stillFocused(at)) toastError('', e); } };
  const openLog = (d) => {
    if (!safe()) return;
    openFileView({ ws: at.wsID, ctx, path: d.logPath, hostID: at.hostID, session: d.id, engine: d.engine, source: d.source });
  };
  const resume = async (s, newTab, drop = null) => {
    if (!safe()) return;
    const profile = chosen(s);
    if (!profile) { toast('请选择用哪个 CLI 恢复', 'warn'); return; }
    // Only a picker change replaces the saved launch configuration, even
    // when the user explicitly chooses the original profile again.
    const explicitProfile = picked.has(vaultKey(s)) ? profile : '';
    const target = vaultResumeTarget(s, at.wsID, newTab);
    if (!target) { toast('这个会话归在「其他」，可在当前工作区新 tab 恢复', 'warn'); return; }
    if (!newTab && target.ws !== at.wsID) { bus.emit('session-launch', { session: s, mode: 'resume', profile: explicitProfile }); return; }
    const result = await launchNativeSession({ ...s, context: target.context }, 'resume', target.ws, { profile: explicitProfile, newTab, ...(drop ? { drop } : {}) });
    if (result !== 'stale') toast(result === 'running' ? '已跳到原窗格' : '已恢复会话');
  };
  const clearDetail = (message) => {
    detailGeneration++; detailRequest?.abort();
    selected = ''; selectedSource = ''; detail = null; deleteArmed = false;
    details.replaceChildren(h('p.hint', message));
  };
  const loadDetail = async (s) => {
    const mine = ++detailGeneration;
    detailRequest?.abort(); detailRequest = new AbortController();
    selected = vaultKey(s); selectedSource = s.source; detail = null; deleteArmed = false; paintSelection();
    details.replaceChildren(h('p.hint', '读取会话详情…'));
    try {
      const d = await hostApi.sessionDetails(s.id, s.engine, chosen(s), detailRequest.signal, s.source);
      if (!safe() || mine !== detailGeneration) return;
      if (!sameFavorite(s, d)) {
        clearDetail('会话来源已变化，请刷新后重新选择'); paintSelection(); return;
      }
      detail = d; paintDetails(d);
    } catch (e) { if (e.name !== 'AbortError' && safe() && mine === detailGeneration) details.replaceChildren(h('p.error-text', e.message)); }
  };
  const navigate = ({ ws, context = null, terminal, path, then }) => {
    if (!safe()) return;
    bus.emit('open-in-workspace', { ws, ctx: context, then: async () => {
      if (focusRef().hostID !== at.hostID) return;
      if (terminal) await openTerminal(terminal, { hostID: at.hostID, ws });
      if (path) bus.emit('files-reveal', { path });
      await then?.();
    } });
  };
  const jumpWorkspace = (s) => navigate({ ws: s.ws, context: s.context });
  const location = async (d, kind) => {
    const seq = ++locationSeq;
    let v;
    try { v = await hostApi.sessionLocation(d.id, d.engine, kind, d.source); }
    catch (e) { if (e?.name !== 'AbortError' && seq === locationSeq && visible()) toastError('', e); return; }
    if (!visible() || seq !== locationSeq) return;
    modal({ title: kind === 'log' ? '日志所在文件夹' : '工作目录', body: h('div', h('p', v.path),
      h('div.vault-location', ...v.items.map((item) => h('div', { class: item.selected ? 'selected' : '' }, `${item.dir ? '▸ ' : ''}${item.name}${item.selected ? ' ← 当前日志' : ''}`))),
      v.truncated ? h('p.hint', '当前目录仅显示前 200 项') : '',
      h('button.btn', { onclick: () => copyText(v.path) }, '复制文件夹路径')),
      buttons: [{ label: '关闭', value: null }] });
  };
  const checkDeleteSource = (d) => {
    if (!safe()) return false;
    if (d.source && rows.some(row => sameFavorite(row, d))) return true;
    toast('会话来源已变化，请刷新后重新确认删除', 'warn'); return false;
  };
  const removeSession = async (d) => {
    if (!deleteArmed || !detail || !sameFavorite(detail, d) || !checkDeleteSource(d)) return;
    const result = await hostApi.deleteSession(d.id, d.engine, d.source);
    if (!safe()) return;
    clearDetail('已移入 Argo 回收站');
    toast(`会话已移入 Argo 回收站（7 天内可撤销）`, '', { action: { label: '撤销', run: async () => {
      try { await hostApi.restoreSession(result.trash); if (safe()) { toast('已恢复本地会话'); await load(); } }
      catch (e) { if (safe()) toastError('撤销失败：', e); }
    } } });
    await load();
  };
  const armDelete = (d) => {
    if (!checkDeleteSource(d)) return;
    detailGeneration++; detailRequest?.abort();
    selected = vaultKey(d); selectedSource = d.source; detail = d;
    deleteArmed = true;
    paintSelection(); paintDetails(d);
    details.querySelector('.vault-delete-confirm button')?.focus({ preventScroll: true });
  };
  const actions = (d) => {
    const s = d;
    return [
      { label: '在新 tab 恢复', disabled: s.empty, onClick: wrap(() => resume(s, true)) },
      { label: '在原 worktree 恢复', disabled: !s.ws || s.empty, onClick: wrap(() => resume(s, false)) },
      d.terminal ? { label: '跳到原窗格', onClick: () => { navigate({ ws: d.terminalWS || at.wsID, terminal: d.terminal }); } } : '',
      { label: '跳到工作区', disabled: !s.ws, onClick: () => jumpWorkspace(s) },
      { label: '复制恢复命令', disabled: !d.resumeCommand, title: d.resumeError, onClick: () => copyText(d.resumeCommand) },
      { label: '复制 Session ID', onClick: () => copyText(s.id) },
      { label: '复制日志路径', onClick: () => copyText(d.logPath) },
      { label: d.firstPromptTruncated ? '复制首条提示预览' : '复制首条提示', disabled: !s.firstPrompt, onClick: () => copyText(s.firstPrompt) },
      { label: d.recentPromptTruncated ? '复制最近提示预览' : '复制最近提示', disabled: !s.recentPrompt, onClick: () => copyText(s.recentPrompt) },
      { label: '打开日志', onClick: () => openLog(d) },
      { label: '显示日志位置', onClick: wrap(() => location(d, 'log')) },
      { label: '打开工作目录', disabled: !s.cwd, onClick: wrap(async () => {
        if (s.ws) navigate({ ws: s.ws, context: s.context, path: s.cwd });
        else await location(d, 'cwd');
      }) },
      { label: '分叉', disabled: !s.ws || s.empty || !chosen(s), onClick: wrap(async () => {
        if (s.ws !== at.wsID) { bus.emit('session-launch', { session: s, mode: 'fork', profile: chosen(s) }); return; }
        await launchNativeSession(s, 'fork', at.wsID, { profile: chosen(s) });
      }) },
      { label: '换 CLI 接着做…', disabled: !s.ws || s.empty, onClick: () => {
        navigate({ ws: s.ws, context: s.context, then: () => openSessionFork(s, async ({ cli, mode, prompt, readonly, handoff }) => {
          const result = await launchNativeSession(s, 'fork', s.ws, { profile: cli, mode, prompt, readonly, handoff });
          if (result !== 'stale') toast('已从会话分叉');
        }, s.ws) });
      } },
      { label: '查看完整对话', disabled: !s.ws, onClick: () => navigate({ ws: s.ws, context: s.context, then: () => openSessionView(s, { ws: s.ws, ctx: s.context }) }) },
      { label: '导出对话', disabled: !s.ws, onClick: () => openSessionExport({ ws: s.ws, session: s, title: s.title }) },
      { label: '删除本地会话…', disabled: !d.deletable, title: d.deleteBlockedReason, danger: true, onClick: () => armDelete(d) },
    ].filter(Boolean);
  };
  const menu = async (s, event) => {
    const seq = ++menuSeq;
    menuRequest?.abort();
    menuRequest = null;
    const rawTarget = event?.currentTarget || null;
    const isBtn = rawTarget?.tagName === 'BUTTON' || rawTarget?.classList?.contains?.('icon-btn');
    const anchor = isBtn ? rawTarget : null;
    const hasCoords = !!(event?.clientX || event?.clientY);
    const rect = !hasCoords && typeof rawTarget?.getBoundingClientRect === 'function' ? rawTarget.getBoundingClientRect() : null;
    const x = hasCoords ? event.clientX : (rect ? rect.left : 8);
    const y = hasCoords ? event.clientY : (rect ? rect.bottom + 4 : 8);
    let d = detail && sameFavorite(detail, s) ? detail : null;
    if (!d) {
      const ctl = menuRequest = typeof AbortController === 'function' ? new AbortController() : null;
      try {
        d = await hostApi.sessionDetails(s.id, s.engine, chosen(s), ctl?.signal, s.source);
      } catch (e) {
        if (menuRequest === ctl) menuRequest = null;
        if (e?.name !== 'AbortError' && seq === menuSeq && visible()) toastError('', e);
        return;
      } finally {
        if (menuRequest === ctl) menuRequest = null;
      }
    }
    if (!visible() || seq !== menuSeq || (anchor && anchor.isConnected === false)) return;
    if (!sameFavorite(s, d) || !rows.some(row => sameFavorite(row, s))) { toast('会话来源已变化，请刷新后重新选择', 'warn'); return; }
    contextMenu(x, y, actions(d), anchor ? { anchor, label: '会话操作' } : { label: '会话操作' });
  };
  function paintDetails(d) {
    const s = d;
    const choice = sessionCliChoice(profiles, s, cliLabel);
    const picker = h('select.text.session-cli', { 'aria-label': '恢复使用的 CLI' }, ...(choice.placeholder ? [h('option', { value: '' }, choice.placeholder)] : []), ...choice.options.map((o) => h('option', { value: o.value, disabled: o.disabled }, o.label)));
    picker.value = chosen(s); picker.onchange = () => { picked.set(vaultKey(s), picker.value); loadDetail(s); };
    const button = (label, fn, disabled = false) => h('button.btn.sm', { type: 'button', disabled, onclick: wrap(fn) }, label);
    details.replaceChildren(h('h3', s.title || '空会话'),
      h('div.vault-detail-actions', favoriteButton(s), picker, button('在新 tab 恢复', () => resume(s, true), s.empty), button('在原 worktree 恢复', () => resume(s, false), !s.ws || s.empty), button('打开日志', () => openLog(d)),
        d.terminal ? button('跳到原窗格', () => { navigate({ ws: d.terminalWS || at.wsID, terminal: d.terminal }); }) : '',
        button('删除本地会话…', () => armDelete(d), !d.deletable),
        h('button.btn.sm', { type: 'button', onclick: (e) => { cancelOverlays(); const anchor = e?.currentTarget || null; const b = (typeof anchor?.getBoundingClientRect === 'function' ? anchor : details.querySelector('.vault-detail-actions')).getBoundingClientRect(); contextMenu(b.left, b.bottom, actions(d), anchor ? { anchor, label: '会话操作' } : { label: '会话操作' }); } }, '更多操作')),
      deleteArmed ? h('section.vault-delete-confirm', { role: 'group', 'aria-label': '删除本地会话确认' },
        h('strong', '删除本地会话？'),
        h('p', `将把「${s.title}」的本地原始日志移入 Argo 回收站：`),
        h('code', d.logPath),
        h('p.hint', `回收站保留 7 天，可从提示或历史会话页的回收站恢复；过期后才真正删除。期间 ${engineLabel(s.engine)} CLI 也无法恢复此会话。`),
        h('div.vault-delete-actions',
          h('button.btn.sm.danger', { type: 'button', onclick: wrap(() => removeSession(d)) }, '移入回收站'),
          button('取消', () => { if (detail && sameFavorite(detail, d) && checkDeleteSource(d)) { deleteArmed = false; paintDetails(detail); } }))) : '',
      d.resumeError ? h('p.hint', d.resumeError) : '',
      h('dl', ...vaultDetailFields(d).flatMap(([label, value]) => [h('dt', label), h('dd', value || '未知')])),
      h('p.hint', d.firstPromptTruncated || d.recentPromptTruncated ? '提示读取不完整；完整原文可打开日志查看。' : ''),
      h('h4', '最近对话'), ...(d.latestTurns.length ? d.latestTurns.map((t) => h('div.vault-turn', h('strong', t.role === 'user' ? '你' : 'Agent'), h('pre', t.text))) : [h('p.hint', '暂无对话')]),
      h('p.hint', '拖动列表中的会话到窗格边缘分栏续接，或到标签栏、窗格中区新开标签续接。'));
  }
  const snippet = (s, m) => h('button.vault-snippet.session-snippet', {
    type: 'button', title: '打开到这条消息（只读）', disabled: !s.ws,
    onclick: (e) => {
      e.stopPropagation();
      navigate({ ws: s.ws, context: s.context, then: () => openSessionView(s, { ws: s.ws, ctx: s.context, match: m, query: input.value }) });
    },
  }, ...(m.by === 'argo' ? [h('span.argo-tag', autoLabel(m))]
    : [h('span.role', matchRoleLabel(m.role)), ...snippetParts(m.snippet, m.ranges).map((p) => p.hit ? h('mark', p.text) : p.text)]));
  function paintRows() {
    // The page re-reads every 30 seconds (every 500 ms while a scan runs), so
    // the rows are updated in place by key: a redraw that replaces the whole
    // list took keyboard focus off the row the user was on (F1, uxload1) and
    // restarted its hover, selection and relative time.
    const groups = new Map();
    for (const s of rows) { if (!groups.has(s.project)) groups.set(s.project, []); groups.get(s.project).push(s); }
    const next = [];
    for (const sessions of groups.values()) {
      next.push(h('div.vault-group', { key: `group:${sessions[0].project || ''}` }, sessions[0].projectName || '其他'));
      for (const s of sessions) {
      const row = h('div.vault-row', { key: `session:${vaultKey(s)}`, role: 'listitem', tabindex: '0', dataset: { session: s.id, engine: s.engine }, class: vaultKey(s) === selected ? 'selected' : '', 'aria-label': s.title || '空会话',
        ...sessionDragAttrs(s, { hostID: at.hostID, onDrop: (session, target) => wrap(() => resume(session, true, target))() }),
        onclick: () => loadDetail(s), onkeydown: (e) => { if (e.target.closest('button')) return; if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); loadDetail(s); } },
        oncontextmenu: (e) => { e.preventDefault(); wrap(() => menu(s, e))(); } },
        h('span.vault-logo', { 'aria-hidden': 'true' }, cliLogo(s.profile || '', s.engine)),
        h('div.vault-row-main', h('div.vault-row-title', s.title || '空会话'), h('div.sub', [engineLabel(s.engine), s.profile, originTag(s), `${s.messages} 条提示`, s.wsName || '其他', shortCwd(s.cwd)].filter(Boolean).join(' · ')),
          ...(s.matches || []).map((m) => snippet(s, m))),
        timeTag(s.updated), favoriteButton(s), h('button.icon-btn', { type: 'button', 'aria-label': `操作 ${s.title || s.id}`, onclick: (e) => { e.stopPropagation(); wrap(() => menu(s, e))(); } }, '⋯'));
      next.push(row);
      }
    }
    if (!rows.length) next.push(h('p.hint', { key: 'empty' }, '没有匹配的会话'));
    morph(list, next);
  }
  function paintSelection() {
    const target = selected ? `session:${selected}` : '';
    for (const child of list.children) {
      const k = child._key ?? child.key;
      if (typeof k === 'string' && k.startsWith('session:')) child.classList.toggle('selected', k === target);
    }
  }
  const optionCache = new WeakMap();
  const sameOptions = (prev, label, values) => {
    if (!prev || prev.label !== label || prev.values.length !== values.length) return false;
    for (let i = 0; i < values.length; i++) {
      if (prev.values[i].id !== values[i].id || prev.values[i].name !== values[i].name) return false;
    }
    return true;
  };
  const options = (el, values, label, value) => {
    const prev = optionCache.get(el);
    if (!sameOptions(prev, label, values)) {
      el.replaceChildren(h('option', { value: '' }, label), ...values.map((v) => h('option', { value: v.id }, v.name)));
      optionCache.set(el, { label, values: values.map((v) => ({ id: v.id, name: v.name })) });
    }
    el.value = value;
  };
  const loadRestore = () => {
    const mine = ++restoreGeneration;
    restoreRequest?.abort();
    const ctl = restoreRequest = new AbortController();
    hostApi.restoreEnded(at.wsID, ctl.signal).then((view) => {
      if (!safe() || mine !== restoreGeneration) return;
      restoreLoaded = true;
      const text = resumeAllText(view), mem = resumeMemory(view);
      resumeNote.textContent = text; resumeNote.title = resumeAllNames(view);
      resumeMem.textContent = text && mem ? mem.text : ''; resumeMem.classList.toggle('low', !!mem?.low);
      resumeBar.hidden = !text; resumeAll.hidden = false;
    }).catch((e) => {
      if (e?.name === 'AbortError') return;
      if (safe() && mine === restoreGeneration) {
        resumeBar.hidden = false; resumeNote.textContent = `读取待续接 Agent 失败：${e.message}`; resumeAll.hidden = true;
      }
    }).finally(() => {
      if (restoreRequest === ctl) restoreRequest = null;
    });
  };
  async function load({ offset = 0, refresh: force = false, skipRestore = false } = {}) {
    clearTimeout(timer); timer = null;
    if (!visible()) return;
    const mine = ++generation;
    installView?.stop(); installView = null;
    request?.abort(); const ctl = request = new AbortController(); more.disabled = true;
    filters.q = input.value;
    status.textContent = '读取历史会话…';
    try {
      if (!skipRestore || (!restoreLoaded && !restoreRequest)) loadRestore();
      const r = await hostApi.sessionVault({ ...vaultQuery(filters, offset), ...(force ? { refresh: '1' } : {}) }, ctl.signal);
      if (!safe() || mine !== generation) return;
      // A filter whose option disappeared (its last session, or its
      // workspace, was removed) must not keep hiding every row behind a
      // select that now paints 「全部」: clear it and read once more.
      const stale = staleVaultFilters(filters, r.projects, r.workspaces);
      if (stale.length) {
        for (const key of stale) {
          filters[key] = '';
          (key === 'project' ? project : workspace).value = '';
        }
        currentOffset = 0;
        return load({ offset: 0, skipRestore: true });
      }
      const previouslySelected = rows.find(row => vaultKey(row) === selected);
      rows = vaultPageRows(r.sessions); nextOffset = r.nextOffset || 0; currentOffset = offset; previous.hidden = offset === 0;
      const current = rows.find(row => vaultKey(row) === selected);
      if (selected && (!current || current.source !== selectedSource)) {
        clearDetail(current ? '会话来源已变化，请重新选择' : '选择会话查看提示、最近对话和日志。');
      } else if (current && previouslySelected && current.favorite !== previouslySelected.favorite) {
        loadDetail(current);
      }
      // Native deletion, a source switch or another page's unstar can remove
      // the final page. Only a completed search supplies a total to rebase on.
      if (offset > 0 && offset >= r.total && !r.scan.scanning && !r.truncated) {
        paintRows();
        return load({ offset: Math.max(0, Math.ceil(r.total / VAULT_PAGE) - 1) * VAULT_PAGE, skipRestore: true });
      }
      options(project, r.projects || [], '全部项目', filters.project); options(workspace, r.workspaces || [], '全部工作区', filters.ws);
      status.textContent = [filters.body && input.value.trim() && !r.total ? '正文中没有匹配' : '', r.scan.scanning ? `正在扫描会话 ${r.scan.scanned} / ${r.scan.total}（Scanning sessions）` : `共 ${r.total} 个会话`, r.scan.error, r.truncated ? '本次搜索达到时间上限；请缩小范围或重试' : ''].filter(Boolean).join(' · ');
      refresh.disabled = r.scan.scanning;
      more.hidden = !nextOffset; more.disabled = false;
      paintRows();
      if (visible()) timer = setTimeout(() => load({ offset: currentOffset, skipRestore: !!r.scan.scanning }), r.scan.scanning ? 500 : 30000);
    } catch (e) {
      if (e.name !== 'AbortError' && safe() && mine === generation) {
        refresh.disabled = false;
        if (e.body?.dependency === 'rg') {
          installView = searchInstallView({
            health: { installations: { rg: e.body.installation } }, client: hostApi, visible,
            onReady: () => { if (safe() && mine === generation && visible()) return load({ skipRestore: true }); },
          });
          status.replaceChildren(installView.node); installView.start();
        } else status.textContent = `读取失败：${e.message}`;
      }
    }
    finally { if (request === ctl) request = null; }
  }
  // Pagination, filter changes and a new query supersede the same pending read.
  input.addEventListener('input', () => {
    generation++; request?.abort(); clearTimeout(timer);
    currentOffset = 0;
    timer = setTimeout(() => load({ skipRestore: true }), 200);
  });
  const visibility = () => { clearTimeout(timer); timer = null; if (visible()) load({ offset: currentOffset }); else cancelOverlays(); };
  const el = h('div.pane.session-vault-pane', { dataset: { pane: key } }, h('div.session-vault',
    h('div.vault-toolbar', input, mode, refresh, trash, cleanup, createPaneCloseButton(() => closePane(key))), h('div.vault-filters', engine, project, older, workspace, who, taskFilter, h('label', favorites, '仅看收藏'), h('label', hideEmpty, '隐藏空会话')), resumeBar, status,
    h('div.vault-columns', h('div.vault-results', list, h('div.vault-pagination', previous, more)), details)));
  el.addEventListener('focusin', () => notePaneFocus(key));
  el.addEventListener('mousedown', () => notePaneFocus(key));
  const cancelStaleCleanup = () => { if (!safe()) cleanupRequest?.abort(); };
  const offFavorite = bus.on('session-favorite', (change) => {
    if (change.hostID !== at.hostID || !safe()) return;
    for (const row of rows) if (sameFavorite(row, change)) row.favorite = change.favorite;
    if (detail && sameFavorite(detail, change)) { detail.favorite = change.favorite; paintDetails(detail); }
    generation++; request?.abort();
    const selectedRow = rows.find((row) => vaultKey(row) === selected && sameFavorite(row, change));
    if (selectedRow) loadDetail(selectedRow);
    load({ offset: filters.favorites ? 0 : currentOffset, skipRestore: true });
  });
  const offFavoritePending = bus.on('session-favorite-pending', (identity) => {
    if (identity.hostID !== at.hostID || !safe()) return;
    paintRows(); if (detail && sameFavorite(detail, identity)) paintDetails(detail);
  });
  const offWorkspace = bus.on('workspace', () => { cancelOverlays(); cancelStaleCleanup(); });
  const offHost = bus.on('host', () => { cancelOverlays(); cancelStaleCleanup(); });
  const offVaultOverlays = ['overview-visibility', 'settings-visibility', 'overlay-open', 'context'].map((ev) => bus.on(ev, cancelOverlays));
  document.addEventListener('visibilitychange', visibility);
  refreshProfiles().then((p) => { if (safe()) { profiles = p; if (detail) paintDetails(detail); } }).catch((e) => { if (safe()) status.textContent = `读取 CLI 列表失败：${e.message}`; });
  updateTask(ctx);
  return {
    kind: 'session-vault', id: leaf.id, key, ctx, el,
    label: () => '历史会话', logo: () => icon('clock'), status: () => null, update() {}, refit() {},
    focus() { input.focus({ preventScroll: true }); notePaneFocus(key); },
    search({ query, focus = false, sourceContext = ctx } = {}) {
      const changedTask = updateTask(sourceContext);
      if (query !== undefined) input.value = query;
      // The body-search command promises a focused full-text search; opening
      // the library normally preserves the tab's current filters and query.
      if (focus) { filters.body = true; mode.value = 'body'; input.focus({ preventScroll: true }); }
      if (focus || query !== undefined || changedTask) load();
    },
    ensureOpen() {
      if (!visible() || request || (timer != null && input.value !== filters.q)) return;
      load({ offset: currentOffset });
      if (detail) loadDetail(detail);
    },
    dispose() {
      installView?.stop();
      stopped = true; cancelOverlays(); generation++; detailGeneration++; restoreGeneration++; clearTimeout(timer); request?.abort(); detailRequest?.abort(); restoreRequest?.abort(); cleanupRequest?.abort();
      offFavorite(); offFavoritePending(); offWorkspace(); offHost();
      for (const off of offVaultOverlays) off();
      document.removeEventListener('visibilitychange', visibility);
    },
  };
}
registerPaneType('session-vault', { create: (leaf, ctx) => leaf.id === app.wsId ? createSessionVault(leaf, ctx) : null });

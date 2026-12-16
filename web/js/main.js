// Loom web UI entry (docs/api.md v1.3 + v1.5): Orca-style context tree on the
// left, the current context's own terminal tabs in the middle, its VS Code on
// the right, the agent team drawer on top. Wires commands, shortcuts, the
// VS Code bridge, workspace and context switching.
import { setPageErrorContext } from './pageerrors.js'; // first: catches errors in every module below (FT27-02)
import './profile-switch.js';
import { beginNavigation, navigationIntent } from './navigation.js';
import { collapseEditorWhenNarrow, codeColumnVisible, sidebarDrag, sidebarWidth, SIDEBAR_WIDTH } from './layout-model.js';
import { h, bus, store, isMac, soon, debounce, icon, highlight, asset } from './util.js';
import { api, apiFor, closeHostSockets, openEarly, terminalIoPath } from './api.js';
import { ensureMediaKey, mediaKey, pageKey } from './page-key.js';
import { activeClient, activeHostID, client, HostScopedMap, hostDirectory, pageHostID, pageOrigin, sameHostID, setActiveHost, workspaceKey, resourceKey } from './host-client.js';
import { initHosts, hostView, hostViews, catalogOf, catalogMap, noteCatalog, loadCatalog, readRouter, routerProblem, hostAction, lastFocus as lastWorkspaceFocus, rememberFocus } from './hosts.js';
import { workspaceListFailure } from './workspace-failure-model.js';
import { authFailed, forgetAuthFailure } from './host-auth.js';
import { startupTarget } from './hosts-model.js';
import { LAYOUT_LAST_WS, storageSlot } from './host-storage.js';
import { applyReadingSettings } from './agent-chat-navigation.js';
import { app, loadUi, saveUi, saveUiNow, saveSettings, ensureEditorTabs, rememberWorkspace, retryLayoutOwnership, focusRef, stillFocused, stampHost, hostFocused, refreshProjectViews, markProjectViewsStale, projectViewsSettled, removingRoot, layoutSavedBeforeOpen } from './state.js';
import { loadTerminalList, classifyListError, MAX_AUTO_FAILURES } from './workspace-load.js';
import { register, installKeys, run as runCommand, runShortcut, keyLabel, shortcutOf } from './commands.js';
import { toast, modal, closeMenu, closeDialogs, setFocusStealCheck, toastError, setToastWhere, showRecentToasts, dialogOpen, menuOpen } from './ui.js';
import { freshWarnings, applyHealthRead } from './health-warnings.js';
import { captureFocusTarget, findFocusTarget, restoreFocus, FOCUSABLE, editorMustGiveBack } from './focus.js';
import { setTitle, inNativeShell, post, openExternal, shellInfo, SHELL_CAP } from './bridge.js';
import { reseedNativeLayout, nativeLayoutReadOnly } from './native-layout.js';
import { WsPrefetch, visibleTerminals } from './wsprefetch-model.js';
import { subscribeFeed, unsubscribeFeed, eventsInfo, retireEvents } from './events.js';
import { checkLayoutOffer, rebaseLayoutSync } from './layout-sync.js';
import { applySyncLayout } from './layout-sync-model.js';
import { relText } from './time-text.js';
import { prefetchUpdate } from './update-prefetch.js';
import { pageStateStatus } from './page-state.js';
import { unreadableNotice } from './state-notice-model.js';
import * as term from './terminals.js';
import { closeTabSearch } from './tabsearch.js';
import { visibleTerminalIds } from './boot-preconnect-model.js';
import { recordPageMain } from './page-identity.js';
import * as code from './vscode.js';
import * as files from './file-explorer.js';
import * as agentHistory from './agent-history.js';
import { initDelegatesPanel } from './delegates-panel.js';
import { openSkills } from './skills.js';
import { openFileView } from './file-view.js';
import * as agents from './agents.js';
import { refreshLaunches } from './launches.js';
import * as overview from './overview.js';
import { initWorkspaceNotes } from './workspace-notes.js';
import { openLeave, initLeave } from './leave.js';
import * as browser from './browser.js';
import './simulator.js';
import './macactivity.js'; // Agent 正在用 Mac/手机 的忙碌徽标（PM-03）
import './presentation.js'; // 「演示中」开关（FT124-02）
import { initKeepAwake } from './keep-awake.js'; // Agent 运行时防止 Mac 休眠
import { initOpenInApps } from './open-in-app.js'; // 「在 Mac 上打开」: app catalog + settings › 外部 App
import './self-notes.js'; // 给自己留一句（FT44-04）：Agent/任务行尾标记与菜单
import * as sidebar from './sidebar.js';
import { tileSidebarMenu } from './tile.js';
import * as settings from './settings.js';
import { openSessions, openSessionsPage, launchNativeSession } from './sessions.js';
import { initStatusbar, sayStatus } from './statusbar.js';
import { openPalette, setPicker, touchMru, paletteOpen, closePalette, addContextProvider, recentContexts } from './palette.js';
import { draftInsert, composerHasFocus } from './delivery.js';
import { previousContext } from './palette-model.js';
import { switcherAgentRows, attentionRank } from './switcher-agents.js';
import { teamMemberRows, teamMemberById, teamExecutionById, teamExecutionQuery } from './team-search-model.js';
import { shortCwd } from './sessions-model.js';
import { marks as newMarks } from './whats-new.js';
import { connectBridge, sendToCode, trySendToCode, selectionFor } from './vsbridge.js';
import { stageCodeContext, resetCodeContexts, codeReferenceTarget } from './code-context.js';
import { contextExists, contextRoots, contextLabel, visibleOrder, allContexts, rootKey, focusPaths, contextOf } from './contexts.js';
import './latency-hint.js'; // FT37-02 slow-link hint toward the composer in Agent panes
import './drop.js'; // drag files to agents, save VS Code before an agent gets the focus (docs/api.md v1.17)
import { openForkDialog } from './fork.js'; // fork a working agent (docs/api.md v1.20)
import './quote.js'; // 「引用给 Agent」: terminal output selections as composer chips (U158)
import './compact-recall.js'; // 「刚压缩过 · 回顾我的要求」 on the pane head (FT36-01, FT48-03)
import './agent-kit.js'; // 会话信息：工具与权限、规则文件 (FT68-02, FT77-01)
import './lead-prompt.js'; // 设置：主 Agent 提示词 (FT77-02)
import './agent-conclusions.js'; // 「结论（n）」 in the session pane (FT93-01)
import './debate.js';
import './automation.js'; // cross-review / failure feedback switches (docs/api.md v1.25 #10 #11)
import './scheduled.js'; // scheduled tasks settings category, notices, palette entry
import './hosts-settings.js'; // 远程 settings category: every host's state, pairing and removal (U133 P2)
import { applyStoredShortcuts } from './custom-shortcuts.js'; // feat/custom-shortcuts: 键盘快捷键设置分类与覆盖层
import './team.js'; // roles, task cards, transcript panes (docs/api.md v1.23)
import './keepfull.js'; // FT89-01 task limits in the team header, 「提醒 LD 补满」
import './agent-insight.js'; // hook failure notice + restart, members' handed-back results (FT68-01, FT70-03)
import './task-brief.js'; // FT118-04: 「重新附上任务说明」 after /clear
import { openRaceCompare } from './race.js'; // same-task multi-CLI comparison: team groups, compare dialog, palette entry (docs/api.md v1.36)
import './board.js'; // review board: one line per task family of a team, 依次打开改动 (UT-07)
import { initWorktreeProtection } from './worktrees.js'; // worktree list/cleanup dialog and repository menu entry (docs/api.md v1.44)
import './review.js'; // review & comments entries (docs/api.md v1.9, v1.11, v1.12; web/docs/review.md)
import './compact-now.js'; // FT7-02 「现在压缩」 in the usage popover
import './agent-approvals.js'; // Agent 全局写入/删除：通知卡片确认与审计
import './trust-notice.js'; // FT50-03 「Argo 已代你信任这个目录」 pane-head notice
import './patrol.js'; // FT173-01 「巡视中」 pane-head notice + 「停止巡视」
import './checkout-notice.js'; // FT33-03/04 commits, discards, branch switches in a shared checkout
import './budget-chip.js'; // 预算护栏的窗格头 chip 与一次性提醒（只提醒，不停止）
import './overlap-row.js'; // FT10-03 「同改 N」 on the Agent's navigation rows
import * as checkpoints from './checkpoints.js'; // workspace checkpoints (docs/api.md v1.31)
import * as perf from './perf.js';
import * as freezewatch from './freezewatch.js'; // answers the Mac shell's hang watchdog; reports a saturated main thread
import { overviewMrSource, workspaceNoteMR, loadExtensions } from './ext-api.js';
import { setCaps, hasCap, CAP, boot, capsReady } from './caps.js';
import './diagbundle.js'; // 「导出诊断包…」 (FT27-01)
import { initLink, linkUnknown, waitForLinkLive } from './link.js';
import { initShellStatus } from './shell-status.js';
import { ReconnectCycle } from './reconnect-policy.js';
import { initHostres, applyHostResources, hostResources, setOwnLevels } from './hostres.js';
import { createVisiblePoller, bindPageVisibility } from './polling.js';
import { needsOwnLevels } from './hostmon-model.js';
import { initDiskBanner } from './disk-banner.js';
import { connectUiEvents } from './uievents.js';
import { newTaskDialog, canCreateTask } from './tasks.js';
import './guide.js'; // 使用说明 (FT8-05), command id userGuide
import './restore.js'; // 「上次有 N 个终端/Agent」 bar (docs/api.md v1.22 #8)
import './quickcommands.js'; // v1.30 常用命令 palette + terminal ＋ menu provider
import { setMrProvider } from './recipe-context.js'; // agent recipe {mr} variable
import './multisend.js'; // Agent 输入框：多个发送对象、发送历史、; 常用话术 (FT6-01..03)
import { openConsults } from './consult.js'; // 只读多 Agent 会诊：主区域标签与逐列原生回答
import './worktreesetup.js'; // v1.43 工作树初始化设置、Agent 启动等待与端口段
import './usagestats.js'; // 今日 Token 状态栏与用量面板
import { checkDigestHint, recheckDigestHint } from './digest.js'; // v1.46 每日回顾：命令面板弹层 + 通知外发设置
import './term-time-hints.js'; // zoned ISO times: hover hint in the user's zone (FT91-01)
import { focusAttention, attentionQueue, nextInQueue, jumpOrigin, handledNotice } from './attention.js';
import { openSessionView } from './session-view.js';
import { confirmTerminals, readBootSnapshot, bootSnapshotStats, flushBootSnapshot } from './boot-snapshot.js';
import { bootSnapshotTerminals } from './boot-snapshot-model.js';
import { editorBootGate } from './editor-boot-gate.js';
import { attachBackgroundSession } from './background.js';
import { installRegionKeys, nextRegion, regionOf } from './regions.js';
import { isImeOwned } from './ime.js';
import { initPorts } from './ports.js';
import { initAppearance } from './appearance.js';
import { initPerformanceMode } from './performance-mode.js';
import { initTermScheme } from './term-scheme.js';
import { initChatScheme } from './chat-scheme.js';
import { applyGitStatus, gitErrorText } from './git-status.js';
import { errorLine } from './error-model.js';
import './git-op-menu.js';
import './unpushed.js';
import './worktree-precheck.js'; // featscan4 #5: 并行 worktree 合并预检与同改文件预警
import { trackPointer } from './pointer-drag.js';

recordPageMain(import.meta.url);

// ---------- frame ----------
// The Mac shell lays native drag strips over the traffic lights (first 78px)
// and the centred third of the top 28px; nothing clickable lives there
// (html.loom-mac). The reconnect strip's button sits at its right end.
if (inNativeShell() && isMac) document.documentElement.classList.add('loom-mac');
// 界面外观 (data-theme) before any pane builds, so terminals start on the right scheme.
initAppearance();
initPerformanceMode();
initTermScheme();
initChatScheme();
const titlebar = h('div#titlebar', { 'aria-hidden': 'true' });
setToastWhere(() => (app.ws ? titlebar.textContent : ''));
// Keep the terminal workspace intact when switching perspectives. Panels
// opened explicitly continue to follow the user's saved choice.
applyReadingSettings(app.settings);
document.documentElement.dataset.workspaceMode = app.settings.workspaceMode;
const sideEl = h('aside#sidebar', { 'aria-label': '工作区与上下文' });
const sashLeft = h('div.col-sash', { role: 'separator', tabindex: '0', 'aria-orientation': 'vertical', 'aria-label': '调整侧栏宽度（双击复位）',
  'aria-valuemin': String(SIDEBAR_WIDTH.min), 'aria-valuemax': String(SIDEBAR_WIDTH.max), title: '拖动调整侧栏宽度，双击复位' });
const center = h('section#center', { 'aria-label': '终端' });
const sashCode = h('div.col-sash', { role: 'separator', tabindex: '0', 'aria-orientation': 'vertical', 'aria-label': '调整 VS Code 宽度' });
const codeEl = h('section#code', { 'aria-label': 'VS Code' });
// Files and session history share the header, width and close action.
const filesPane = h('div.files-pane-body', { id: 'files-pane', role: 'tabpanel', 'aria-labelledby': 'right-tab-files' });
const historyPane = h('div.agent-history-pane-body', { id: 'agent-history-pane', role: 'tabpanel', 'aria-labelledby': 'right-tab-history', hidden: true });
const delegatesPane = h('div.delegates-pane', { id: 'delegates-pane', role: 'tabpanel', 'aria-labelledby': 'right-tab-delegates', hidden: true });
const rightPanelTab = (mode, id, label) => h('button.right-panel-tab', {
  type: 'button', role: 'tab', id, title: label, 'aria-label': label, 'aria-selected': String(files.rightPanel() === mode),
  'aria-controls': mode === 'history' ? 'agent-history-pane' : mode + '-pane', dataset: { panel: mode },
  onclick: () => files.setRightPanel(mode),
}, label);
const fileTab = rightPanelTab('files', 'right-tab-files', '文件');
const historyTab = rightPanelTab('history', 'right-tab-history', '会话历史');
const delegatesTab = rightPanelTab('delegates', 'right-tab-delegates', '子代理');
const panelTabs = [fileTab, historyTab, delegatesTab];
const rightTabs = h('div.right-panel-tabs', { role: 'tablist', 'aria-label': '右侧面板' }, ...panelTabs);
rightTabs.addEventListener('keydown', (e) => {
  const at = panelTabs.indexOf(e.target);
  const offset = { ArrowLeft: -1, ArrowRight: 1, Home: -at, End: panelTabs.length - 1 - at }[e.key];
  if (at < 0 || offset == null) return;
  e.preventDefault();
  const next = panelTabs[(at + offset + panelTabs.length) % panelTabs.length];
  files.setRightPanel(next.dataset.panel);
  next.focus();
});
const openEditor = h('button.icon-btn', { type: 'button', title: '打开 VS Code', 'aria-label': '打开 VS Code', onclick: () => bus.emit('toggle-code', true) }, icon('code'));
const closePanel = h('button.icon-btn', { type: 'button', title: '收起右侧面板', 'aria-label': '收起右侧面板', onclick: () => files.setRightPanel('none') }, icon('x'));
const fileEl = h('aside#files', { 'aria-label': '右侧面板' },
  h('header.right-panel-head', rightTabs, openEditor, closePanel), filesPane, historyPane, delegatesPane);
const sashFiles = h('div.col-sash', { role: 'separator', tabindex: '0', 'aria-orientation': 'vertical', 'aria-label': '调整文件面板宽度', 'aria-valuemin': '220', 'aria-valuemax': '520' });
// Settings is a page inside the main row (review_runtime owns its rendering):
// the sidebar stays usable, the terminal and editor columns give it the width.
const settingsEl = h('section#settings', { hidden: true, 'aria-label': '设置' });
const mainEl = h('div#main', sideEl, sashLeft, center, sashCode, codeEl, sashFiles, fileEl, settingsEl);
const statusEl = h('footer#statusbar');
const overlaysEl = document.getElementById('overlays');
document.getElementById('app').append(titlebar, mainEl, statusEl);

const sideWidth = () => sidebarWidth(app.settings.sidebarWidth ?? app.ui.sizes.sidebar, window.innerWidth);
function setSidebarWidth(width) {
  app.settings.sidebarWidth = width;
  app.ui.sizes.sidebar = width;
  saveSettings();
}
let lastCodeVisible = null;
function emitCodeVisibility(visible) {
  visible = !!visible;
  if (visible === lastCodeVisible) return;
  lastCodeVisible = visible;
  bus.emit('code-visibility', visible);
}
function applyLayout() {
  const u = app.ui;
  // This row keeps its width while its child columns change visibility.
  // Measure before those writes so neither width calculation forces a layout.
  const mainWidth = mainEl.clientWidth;
  // Keep the first displayed workspace's existing width once; subsequent
  // workspace/host layouts no longer choose the window's sidebar width.
  if (app.wsId && !Number.isFinite(app.settings.sidebarWidth)) setSidebarWidth(u.sizes.sidebar);
  const editorOn = hasCap(CAP.editor);
  document.body.classList.toggle('no-editor', !editorOn);
  const projects = app.projects?.length || 0;
  const panelMode = files.rightPanel();
  const codeVisible = editorOn && codeColumnVisible(u, projects) && panelMode === 'editor';
  const fileVisible = (panelMode === 'files' && projects > 0) || (['history', 'delegates'].includes(panelMode) && !!app.wsId);
  fileEl.hidden = !fileVisible; sashFiles.hidden = !fileVisible;
  filesPane.hidden = panelMode !== 'files';
  openEditor.hidden = !editorOn || filesPane.hidden;
  historyPane.hidden = panelMode !== 'history';
  delegatesPane.hidden = panelMode !== 'delegates';
  mainEl.dataset.rightPanel = panelMode;
  for (const tab of panelTabs) {
    const mode = tab.dataset.panel;
    tab.setAttribute('aria-selected', String(panelMode === mode));
    tab.tabIndex = mode === panelMode ? 0 : -1;
  }
  const fileWidth = Math.max(220, Math.min(520, app.settings.filesPanelWidth || 300, mainWidth - (u.sidebarHidden ? 0 : sideWidth()) - 240));
  fileEl.style.setProperty('--files-w', fileWidth + 'px'); sashFiles.setAttribute('aria-valuenow', String(Math.round(fileWidth)));
  // Focus mode is only a frame around a visible editor; a saved record can
  // never hide every column (defensive against mixed old state).
  mainEl.classList.toggle('code-focus', !!u.codeFocused && codeVisible);
  sideEl.classList.toggle('collapsed', !!u.sidebarHidden);
  sashLeft.hidden = !!u.sidebarHidden;
  const sbW = sideWidth();
  sideEl.style.setProperty('--sb-w', Math.round(sbW) + 'px');
  // With no Project there is nothing the editor could edit: do not render the
  // right column at all (the center owns the one 「新建项目」 state). This is a
  // view-time decision; u.codeHidden and the saved layout are untouched.
  codeEl.hidden = projects === 0;
  codeEl.classList.toggle('collapsed', !codeVisible);
  emitCodeVisibility(codeVisible);
  sashCode.hidden = !codeVisible;
  const avail = mainWidth - (u.sidebarHidden ? 0 : sbW);
  // Keep the terminal at its 240px minimum first; only then let the editor
  // shrink below its usual 280px on a narrow window.
  const minCode = Math.min(280, Math.max(200, avail - 240));
  codeEl.style.setProperty('--code-w', Math.round(Math.max(minCode, avail * u.sizes.code)) + 'px');
  sashLeft.setAttribute('aria-valuenow', String(Math.round(sbW)));
  sashCode.setAttribute('aria-valuenow', String(Math.round(u.sizes.code * 100)));
  syncCenterReveal();
  if (!refitRaf) refitRaf = requestAnimationFrame(() => { refitRaf = 0; term.refitAll(); });
}
let centerHidden = false;
function syncCenterReveal() {
  const hidden = !!(mainEl.classList?.contains?.('settings-active') || mainEl.classList?.contains?.('code-focus'));
  const revealed = centerHidden && !hidden;
  centerHidden = hidden;
  if (revealed) term.revealVisibleChats?.();
}
let refitRaf = 0;
let resizeLayoutRaf = 0;
let dragMainRect = null;
const getDragMainRect = () => (dragMainRect ||= mainEl.getBoundingClientRect());
function dragColumn(sash, onMove, onEnd) {
  sash.addEventListener('pointerdown', (e) => {
    e.preventDefault();
    sash.classList.add('drag');
    document.body.classList.add('dragging'); // iframes must not swallow the pointer
    dragMainRect = mainEl.getBoundingClientRect();
    let moveRaf = 0;
    let lastX = e.clientX;
    let ended = false;
    const flushMove = () => {
      moveRaf = 0;
      if (ended) return;
      onMove(lastX, getDragMainRect());
    };
    trackPointer(sash, e, {
      move: (ev) => {
        lastX = ev.clientX;
        if (!moveRaf) moveRaf = requestAnimationFrame(flushMove);
      },
      end: () => {
        ended = true;
        if (moveRaf) { cancelAnimationFrame(moveRaf); moveRaf = 0; onMove(lastX, getDragMainRect()); }
        dragMainRect = null;
        sash.classList.remove('drag');
        document.body.classList.remove('dragging');
        term.endResizeDrag();
        applyLayout();
        onEnd?.();
        saveUiNow();
      },
    });
  });
}
// ST-19: a move only changes --sb-w (the terminals refit once, on release);
// past 150 px the sidebar collapses and the drag ends with it.
sashLeft.addEventListener('pointerdown', (e) => {
  e.preventDefault();
  sashLeft.classList.add('drag');
  document.body.classList.add('dragging'); // iframes must not swallow the pointer
  dragMainRect = mainEl.getBoundingClientRect();
  let collapsed = false;
  let moveRaf = 0;
  let lastX = e.clientX;
  let ended = false;
  const applyLeftMove = () => {
    moveRaf = 0;
    if (ended || collapsed) return;
    const d = sidebarDrag(lastX - getDragMainRect().left);
    if (d.collapse) { collapsed = true; app.ui.sidebarHidden = true; applyLayout(); return; }
    app.settings.sidebarWidth = d.width;
    app.ui.sizes.sidebar = d.width;
    sideEl.style.setProperty('--sb-w', d.width + 'px');
    sashLeft.setAttribute('aria-valuenow', String(d.width));
  };
  trackPointer(sashLeft, e, {
    move: (ev) => {
      if (collapsed) return;
      lastX = ev.clientX;
      if (!moveRaf) moveRaf = requestAnimationFrame(applyLeftMove);
    },
    end: () => {
      ended = true;
      if (moveRaf) { cancelAnimationFrame(moveRaf); moveRaf = 0; if (!collapsed) applyLeftMove(); }
      dragMainRect = null;
      sashLeft.classList.remove('drag'); document.body.classList.remove('dragging'); term.endResizeDrag(); setSidebarWidth(sideWidth()); applyLayout(); saveUiNow();
    },
  });
});
sashLeft.addEventListener('dblclick', () => { setSidebarWidth(SIDEBAR_WIDTH.reset); applyLayout(); saveUiNow(); });
dragColumn(sashCode, (x, r) => {
  const sbW = app.ui.sidebarHidden ? 0 : sideWidth();
  const avail = r.width - sbW;
  const left = r.left + sbW;
  app.ui.sizes.code = Math.min(0.8, Math.max(0.2, (r.right - x) / Math.max(1, r.right - left)));
  const minCode = Math.min(280, Math.max(200, avail - 240));
  codeEl.style.setProperty('--code-w', Math.round(Math.max(minCode, avail * app.ui.sizes.code)) + 'px');
  sashCode.setAttribute('aria-valuenow', String(Math.round(app.ui.sizes.code * 100)));
});
dragColumn(sashFiles, (x, r) => {
  const sbW = app.ui.sidebarHidden ? 0 : sideWidth();
  const maxW = Math.min(520, r.width - sbW - 240);
  const w = Math.max(220, Math.min(maxW, r.right - x));
  app.settings.filesPanelWidth = w;
  fileEl.style.setProperty('--files-w', Math.round(w) + 'px');
  sashFiles.setAttribute('aria-valuenow', String(Math.round(w)));
}, () => { saveSettings(); });
sashFiles.addEventListener('keydown', (e) => { const d = { ArrowLeft: 16, ArrowRight: -16 }[e.key]; if (!d) return; e.preventDefault(); app.settings.filesPanelWidth = Math.max(220, Math.min(520, (app.settings.filesPanelWidth || 300) + d)); saveSettings(); applyLayout(); });
sashLeft.addEventListener('keydown', (e) => {
  const d = { ArrowLeft: -16, ArrowRight: 16 }[e.key];
  if (!d) return;
  e.preventDefault();
  setSidebarWidth(Math.min(SIDEBAR_WIDTH.max, Math.max(SIDEBAR_WIDTH.min, sideWidth() + d)));
  applyLayout(); saveUiNow();
});
sashCode.addEventListener('keydown', (e) => {
  const d = { ArrowLeft: 0.03, ArrowRight: -0.03 }[e.key];
  if (!d) return;
  e.preventDefault();
  app.ui.sizes.code = Math.min(0.8, Math.max(0.2, app.ui.sizes.code + d));
  applyLayout(); saveUiNow();
});
window.addEventListener('resize', () => {
  dragMainRect = null;
  if (!resizeLayoutRaf) resizeLayoutRaf = requestAnimationFrame(() => { resizeLayoutRaf = 0; applyLayout(); });
});

// A VS Code workbench focuses itself while it boots. If the pointer is not over
// the code panel and the user did not Tab into it, that focus was not asked
// for (menus stay open). While the user is working elsewhere it goes back to
// where they were, so typing goes on (PS-2, focus.js editorMustGiveBack).
let pointerInCode = false, lastTab = 0, lastFocus = null, lastFocusTarget = null, inputAt = 0, editorAskedAt = 0;
codeEl.addEventListener('pointerenter', () => { pointerInCode = true; });
codeEl.addEventListener('pointerleave', () => { pointerInCode = false; });
// A key the Mac shell dispatches on window has no node target: not the editor.
const inCode = (t) => t instanceof Node && codeEl.contains(t);
window.addEventListener('keydown', (e) => {
  if (e.key === 'Tab') lastTab = Date.now();
  else if (!inCode(e.target)) inputAt = Date.now();
}, true);
window.addEventListener('pointerdown', (e) => { if (!inCode(e.target)) inputAt = Date.now(); }, true);
document.addEventListener('focusin', (e) => { if (e.target !== document.body) { lastFocus = e.target; lastFocusTarget = captureFocusTarget(e.target); } });
// The user asks the page for the editor (a file link, 「聚焦编辑器」): its
// focus is asked for, until the user works elsewhere again. An Agent's
// `loomd ui open` is not the user asking (BG1-10).
const askEditor = () => { editorAskedAt = Date.now(); };
const recoveredBlurs = new WeakSet();
function reclaimFocus(prev = lastFocus, prevTarget = lastFocusTarget) {
  const a = document.activeElement;
  if (a?.tagName !== 'IFRAME' || !codeEl.contains(a)) return;
  // A menu or modal owns the keyboard until dismissal, including when it
  // opens without a pointer event and a delayed editor load takes focus.
  const inOverlay = (menuOpen() || dialogOpen()) && overlaysEl.contains(prev);
  if (!inOverlay && (pointerInCode || Date.now() - lastTab < 800)) return;
  if (!inOverlay && !editorMustGiveBack({ now: Date.now(), inputAt, askedAt: editorAskedAt })) return;
  // A live render may have replaced the node that held the focus with a
  // fresh copy of the same row/tab/item. Compare the logical target, not the
  // old node, so the keystrokes still have somewhere to go.
  return prev && prev !== a && restoreFocus(prev, prevTarget);
}
// The window's blur fires inside the frame's own focus() call. A focus given
// back right there is undone when that call completes: the page then shows the
// terminal focused while every key goes into the iframe (PS-2). Give it back
// once the call has returned, before the next key event is dispatched; keep
// the element the user was on now, before the frame's focusin replaces it.
window.addEventListener('blur', (event) => {
  const prev = lastFocus, prevTarget = lastFocusTarget;
  queueMicrotask(() => {
    if (reclaimFocus(prev, prevTarget)) recoveredBlurs.add(event);
  });
});
// WebKit can delay the menu's blur callback past the next paint. Recognize
// the exact blur we handled without suppressing a later, real window switch.
setFocusStealCheck(event => recoveredBlurs.has(event) || reclaimFocus());

// ---------- workspaces and contexts ----------
let wsSeq = 0;
let initializedCtx = null;
bus.on('context', (ctx) => { initializedCtx = ctx ? { hostID: activeHostID(), wsId: app.wsId, ctx } : null; });
bus.on('workspace', () => { initializedCtx = null; });
bus.on('host', () => { initializedCtx = null; });
const bootSettled = () => document.documentElement.dataset.ready === '1' && editorBootGate.opened;
const afterFirstTerminalPaint = (fn) => (bootSettled() ? Promise.resolve() : ready.then(() => editorBootGate.wait())).then(fn);
let listRead = null; // the terminal list read the last workspace switch started: {id, done}
// Boot-only: the terminal list for the workspace we are about to enter, read
// in parallel with health and the workspace list (W5). Consumed exactly once
// by loadWorkspaceTerminals, and only when it names the same workspace.
let bootTerminals = null;
// Boot-only (N2): early io sockets for the terminals the saved layout shows.
// The first list decides: the panes take theirs, the rest are closed.
let bootEarly = [];
let bootEarlyHost = null;
function closeBootEarly() { for (const s of bootEarly) s.close(); bootEarly = []; bootEarlyHost = null; }
// Warm-boot snapshot hydration is provisional until live /api/workspaces lands
// for that host (listsRead.has(hostID)). While provisional, terminal reconcile
// stays non-destructive and editor defaults wait for authoritative root.git.
let bootProvisional = null;
const isBootProvisional = (hostID, wsId) => !!bootProvisional && bootProvisional.hostID === hostID && bootProvisional.wsId === wsId && !listsRead.has(hostID);
let termListCycle = null;
let termListCycleWs = null;
let termListRetryTimer = 0;
let deepTerminalFocused = false;
let manualReconnectAt = 0;
let termListManualPending = false;
let wsListSeq = 0;
let wsListLoading = false;
let wsListTimer = 0;
const wsListCycle = new ReconnectCycle(MAX_AUTO_FAILURES);
let wsListPermanentStop = false;
let wsListManualPending = false;
const mediaKeyCycle = new ReconnectCycle(MAX_AUTO_FAILURES);
let mediaKeyLoading = false;
let mediaKeySeq = 0;
let mediaKeyTimer = 0;

async function refreshMediaKey({ manual = false } = {}) {
  if (!pageKey() || mediaKey()) {
    clearTimeout(mediaKeyTimer); mediaKeyTimer = 0;
    mediaKeyCycle.reset();
    return !!mediaKey();
  }
  if (manual) {
    clearTimeout(mediaKeyTimer); mediaKeyTimer = 0;
    mediaKeyCycle.reset();
  } else if (mediaKeyCycle.isExhausted) {
    return false;
  }
  if (mediaKeyLoading || mediaKeyTimer) return false;
  mediaKeyLoading = true;
  const my = ++mediaKeySeq;
  try {
    for (;;) {
      if (my !== mediaKeySeq || !pageKey() || mediaKey()) {
        if (mediaKey()) mediaKeyCycle.reset();
        return !!mediaKey();
      }
      if (linkUnknown(pageHostID())) {
        await waitForLinkLive(pageHostID());
        continue;
      }
      const ok = await ensureMediaKey().catch(() => false);
      if (my !== mediaKeySeq) return !!mediaKey();
      if (ok || mediaKey()) {
        mediaKeyCycle.reset();
        return true;
      }
      if (!pageKey()) return false;
      if (linkUnknown(pageHostID())) continue;
      const failure = mediaKeyCycle.recordFailure();
      if (!failure.exhausted && failure.delay) {
        mediaKeyTimer = setTimeout(() => {
          mediaKeyTimer = 0;
          void refreshMediaKey();
        }, failure.delay);
        mediaKeyTimer?.unref?.();
      }
      return false;
    }
  } finally {
    if (my === mediaKeySeq) mediaKeyLoading = false;
  }
}

function terminalCycleFor(id, reset = false) {
  const key = workspaceKey(activeHostID(), id); // the same ws id on another host is another list
  if (reset || !termListCycle || termListCycleWs !== key) {
    termListCycle = new ReconnectCycle(MAX_AUTO_FAILURES);
    termListCycleWs = key;
  }
  return termListCycle;
}

function firstContext(ws) {
  if (!ws) return null;
  const focus = focusPaths(ws);
  // Focus only narrows requirement/editor navigation. Terminals and Agents
  // always keep the Project's shared directories available: a workspace that
  // has not selected repositories yet still opens its Project default so the
  // user can start a terminal/Agent immediately.
  if (focus.length) {
    const path = focus.includes(ws.path) ? ws.path : focus[0];
    return path && ws.roots.some((r) => r.path === path) ? rootKey(path) : null;
  }
  const path = ws.path && ws.roots.some((r) => r.path === ws.path) ? ws.path : ws.roots?.[0]?.path;
  return path ? rootKey(path) : null;
}
function initEditorStates(ws) {
  if (hasCap(CAP.editor)) ensureEditorTabs(ws);
}

async function loadWorkspaceTerminals(id, my, { announce = true, resetCycle = false, revisit = false, keep = false, prefetched = null, savePrefetched = true, provisional = false } = {}) {
  if (!id || my !== wsSeq || app.wsId !== id) return false;
  // The list belongs to the host the switch began on: bind the request so a
  // host move while it waits cannot read another host's terminals.
  const hostID = activeHostID();
  clearTimeout(termListRetryTimer); termListRetryTimer = 0;
  const cycle = terminalCycleFor(id, resetCycle);
  // N4 (D62): a visited workspace is drawn from its live panes right away and
  // corrected in place when the list lands; so is a workspace whose list the
  // hover prefetch read (N5). FT63-01: a re-read of the workspace on screen
  // (`keep`) leaves its live panes in place the same way. Otherwise the area
  // says it is confirming the list.
  if (!(revisit && (term.showVisited(id) || (prefetched && term.showPrefetched(prefetched, { save: savePrefetched && !provisional, prune: !provisional })))) && !(keep && term.holdWorkspace())) term.beginWorkspace({
    state: 'loading',
    message: linkUnknown()
      ? '等待远程连接恢复。终端不会因为这个页面关闭或连接断开而结束。'
      : '正在向远程确认终端列表。终端不会因为这个页面关闭或连接断开而结束。',
  });
  // The visible panes took their prefetched streams while drawing; close the rest.
  prefetch.release();
  // Boot already asked for this workspace's list while health and the
  // workspace list were in flight. Use that answer for the first attempt;
  // retries always read live (W5).
  const hasBootRead = bootTerminals && bootTerminals.id === id && bootTerminals.hostID === hostID;
  let firstRead = hasBootRead ? bootTerminals.promise : null;
  const readStartedAt = hasBootRead && Number.isFinite(bootTerminals.startedAt) ? bootTerminals.startedAt : Date.now();
  if (firstRead) bootTerminals = null;
  const res = await loadTerminalList({
    wsId: id,
    cycle,
    hostPaused: linkUnknown,
    waitForHost: waitForLinkLive,
    fetchList: () => {
      if (firstRead) { const p = firstRead; firstRead = null; return p; }
      return apiFor(hostID).terminals(id);
    },
    isCurrent: () => my === wsSeq && app.wsId === id,
    // U049: three automatic attempts, then boot/switch still returns. The
    // next attempt after the third comes only from manual 「重试」.
    stopAfterFailure: true,
  });
  if (res.state === 'stale' || my !== wsSeq || app.wsId !== id) return false;
  if (res.state === 'retry') {
    const message = `读取终端列表失败（第 ${res.failures} 次）：${res.error?.message || '无法连接 Argo'}。终端状态未知（没有结束），${Math.ceil(res.delay / 1000)} 秒后自动重试…`;
    term.beginWorkspace({ state: 'loading', message });
    termListRetryTimer = setTimeout(() => {
      termListRetryTimer = 0;
      if (my === wsSeq && app.wsId === id) void loadWorkspaceTerminals(id, my, { announce: false });
    }, res.delay);
    return false;
  }
  if (res.state !== 'ready') {
    // A dev machine's 401 is a pairing problem, not the page's access token:
    // the terminal area says so and offers pairing instead of a dead retry (N2).
    const failure = workspaceListFailure(res, { hostID, pageHostID: pageHostID(), canPair: inNativeShell() });
    const pair = failure.pair ? () => hostAction('pair', hostID) : null;
    // Keep 「重试」 next to 「重新配对」: pairing is the right next step, but a
    // successful pairing may land after this render, and the user can also ask
    // the terminal list to be read again.
    term.beginWorkspace({
      state: 'unknown',
      message: failure.message,
      retry: () => retryWorkspaceTerminals(id, { manual: true }),
      pair,
    });
    if (announce) toast(failure.message, 'err');
    return false;
  }
  const inPlace = term.workspaceSettling();
  const stillProvisional = provisional && isBootProvisional(hostID, id);
  const shown = term.showWorkspace(res.list, { save: !stillProvisional, prune: !stillProvisional, startedAt: readStartedAt });
  // The visible panes took their early streams; the rest are guesses the
  // list did not confirm (N2).
  closeBootEarly();
  if (!shown) {
    const message = 'Argo 返回的终端列表不属于当前工作区。已保存的布局没有改动；点「重试」。';
    term.beginWorkspace({ state: 'unknown', message, retry: () => retryWorkspaceTerminals(id, { manual: true }) });
    if (announce) toast(message, 'err');
    return false;
  }
  if (stillProvisional && bootProvisional) bootProvisional.terminalsReady = true;
  confirmTerminals(id, hostID);
  agents.showWorkspace();
  void refreshLaunches(id, hostID);
  // The list arrived: redraw the context it fills. This is a refresh, not a
  // navigation; the user may have opened settings since the switch began.
  // A revisit was corrected in place and is already drawn.
  if (inPlace) {
    sidebar.render();
    // Keeping the live terminal panes in place (FT63 keep / N4 revisit) means
    // the context is not force-rebuilt, so background Agent session panes are
    // not reconstructed. Reload the hidden team boards once so they carry the
    // freshly read state instead of what the disconnect cleared.
  } else if (app.ui.ctx) {
    if (initializedCtx?.hostID === hostID && initializedCtx?.wsId === id && initializedCtx?.ctx === app.ui.ctx) {
      term.showContext(app.ui.ctx);
      sidebar.render();
      bus.emit('terminals-changed', { terminalListChanged: false, sidebarRendered: true });
    } else switchContext(app.ui.ctx, { force: true, passive: true });
  } else { term.showContext(null); sidebar.render(); }
  const runDeferred = () => {
    if (my !== wsSeq || app.wsId !== id) return;
    refreshGit();
    void offerOtherMacLayout(id, my);
  };
  if (bootSettled()) runDeferred();
  else void afterFirstTerminalPaint(runDeferred);
  // A deep-linked terminal may arrive after the first list attempt failed
  // (D-reconnect keeps retrying). Focus it once, as soon as it exists.
  if (!deepTerminalFocused) {
    const deepTerminal = new URLSearchParams(location.search).get('terminal');
    if (deepTerminal && term.focusTerminal(deepTerminal)) deepTerminalFocused = true;
  }
  return true;
}

// FT28-03: another Mac saved a newer arrangement of this workspace. Offer it
// once; only a click applies it (terminals that are gone are left out, this
// Mac's sizes, editor and local panes stay), and the toast after it undoes it.
async function offerOtherMacLayout(id, my) {
  const ref = focusRef();
  const offer = await checkLayoutOffer({ hostID: ref.hostID, wsId: id, since: layoutSavedBeforeOpen(id, ref.hostID), ui: () => app.ui,
    live: () => new Set(app.terms.keys()), isCurrent: () => my === wsSeq && stillFocused(ref) });
  if (!offer || my !== wsSeq || !stillFocused(ref)) return;
  const gone = offer.total - offer.alive;
  toast(`另一台 Mac 上这个工作区的布局更新（${relText(offer.savedAt)}${gone ? `，其中 ${gone} 个终端已不在` : ''}）`, '', {
    action: { label: '沿用另一台 Mac 的布局', run: () => takeOtherMacLayout(ref, offer) },
  });
}

function relayoutWorkspace(id, contexts, ctx) {
  if (!id || id !== app.wsId) return false;
  app.ui.contexts = contexts;
  if (contextExists(app.ws, ctx)) app.ui.ctx = ctx;
  if (term.workspaceStatus() === 'ready' && term.showWorkspace([...app.terms.values()], { save: true, prune: true })) {
    if (app.ui.ctx && contextExists(app.ws, app.ui.ctx)) switchContext(app.ui.ctx, { force: true, passive: true });
    else { term.showContext(null); sidebar.render(); }
    return true;
  }
  return retryWorkspaceTerminals(id, { manual: true, keep: false });
}

function takeOtherMacLayout(ref, offer) {
  const id = ref.wsID;
  if (!stillFocused(ref)) { toast('已经离开那个工作区，布局没有改动'); return; }
  if (term.workspaceStatus() !== 'ready') { toast('终端列表还在读取，布局没有改动；稍后再试', 'warn'); return; }
  const before = JSON.parse(JSON.stringify({ contexts: app.ui.contexts, ctx: app.ui.ctx }));
  const { ui, skipped } = applySyncLayout(app.ui, offer.layout, new Set(app.terms.keys()));
  relayoutWorkspace(id, ui.contexts, ui.ctx);
  let undone = false;
  toast(`已沿用另一台 Mac 的布局${skipped ? `，跳过 ${skipped} 个已不在的终端` : ''}`, '', {
    action: { label: '撤销', run: () => {
      if (undone || !stillFocused(ref) || term.workspaceStatus() !== 'ready') { toast('无法撤销：工作区已切换或终端列表还在读取', 'warn'); return; }
      undone = true;
      rebaseLayoutSync(ref.hostID, id);
      relayoutWorkspace(id, before.contexts, before.ctx);
    } },
  });
}

function retryWorkspaceTerminals(id = app.wsId, { manual = true, keep = true } = {}) {
  if (!id || id !== app.wsId) return false;
  if (term.workspaceStatus() === 'loading') return false; // one request sequence at a time
  if (app.wsId) saveUiNow(); // keep the latest local layout before re-reading the list
  const cycle = terminalCycleFor(id, manual);
  if (!manual && cycle.isExhausted) return false;
  const my = ++wsSeq;
  void loadWorkspaceTerminals(id, my, { resetCycle: manual, keep });
  return true;
}

// The page with nothing focused: an empty terminal area, no editor.
function showNoWorkspace() {
  term.showWorkspace([]); term.showContext(null); code.show(null); sidebar.render(); setTitle('Argo'); titlebar.textContent = 'Argo';
}
// Moving to a host whose workspace is not in its cache yet: say that something
// is being read, not that the machine has no projects (L2).
function showHostLoading() {
  term.beginWorkspace({ state: 'loading', message: '正在读取这台远程的项目和工作区。' });
  code.show(null); sidebar.render(); setTitle('Argo'); titlebar.textContent = 'Argo';
}
// A navigation the user asked to land in (⌘K, a clicked workspace, a picked
// directory): the keyboard goes to the context's terminal and a screen reader
// hears where it is (FT58-03).
function focusHere() {
  term.focusCurrent();
  const { name, sub } = contextLabel(app.ws, app.ui.ctx);
  if (name) sayStatus(`已切换到 ${name}${sub ? ' · ' + sub : ''}`);
}
// N5: hovering another workspace's row (or one of its Agent rows) reads its
// terminal list and opens the io streams the switch would show first.
let prefetchHost = null;
const prefetch = new WsPrefetch({
  fetchList: (ws) => {
    const hostID = activeHostID();
    prefetchHost = hostID;
    return apiFor(hostID).terminals(ws).then((list) => (hostFocused(hostID) ? list : null));
  },
  targets: (t, list) => {
    const hostID = t.hostID || prefetchHost || activeHostID();
    if (!hostFocused(hostID) || document.visibilityState === 'hidden' || linkUnknown(hostID) || t.ws === app.wsId) return [];
    const ws = app.workspaces.find((w) => w.id === t.ws);
    if (!ws) return [];
    const ui = loadUi(t.ws, hostID);
    const ctx = contextExists(ws, ui.ctx) ? ui.ctx : firstContext(ws);
    return visibleTerminals({ target: t, list, ui, ctx }).filter((id) => !term.hasPane(id, hostID));
  },
  openSocket: (id) => {
    const hostID = prefetchHost || activeHostID();
    if (!hostFocused(hostID) || document.visibilityState === 'hidden' || linkUnknown(hostID)) return null;
    return openEarly(terminalIoPath(id), client(hostID));
  },
  blocked: (t) => {
    const hostID = t.hostID || activeHostID();
    return !hostFocused(hostID) || document.visibilityState === 'hidden' || linkUnknown(hostID) || t.ws === app.wsId || !app.workspaces.some((w) => w.id === t.ws);
  },
});
document.addEventListener('visibilitychange', () => { if (document.visibilityState === 'hidden') { prefetch.leave(); prefetch.cancel(); } });

async function switchWorkspace(id, ctx = null, { focus = false, intent = beginNavigation(), valid = () => true, bootPrefetched = null, provisional = false } = {}) {
  if (!intent() || !valid()) return false;
  sidebar.revealWorkspace(id);
  closeMenu();
  closeTabSearch();
  closeSettingsForNavigation();
  if (id && app.wsId === id) {
    if (ctx) switchContext(ctx, { focus, intent });
    else if (focus) focusHere();
    if (term.workspaceStatus() !== 'ready' && term.workspaceStatus() !== 'loading') retryWorkspaceTerminals(id, { manual: true });
    // Callers follow a switch with "act on this terminal" (Agent row, card, new
    // terminal). While the switch that brought us here is still reading the
    // terminal list there is no pane to act on, so wait for that read; a click
    // in this window used to find no terminal and say it was gone.
    if (listRead?.id === id && term.workspaceStatus() === 'loading') await listRead.done;
    return;
  }
  const my = ++wsSeq;
  const prefetched = prefetch.claim(id)?.list || null;
  if (app.wsId) saveUiNow();
  term.leaveWorkspace(app.wsId);
  codeFocusReturn = null; // per-workspace focus mode never restores another workspace's element
  app.wsId = id;
  rememberWorkspace(id);
  if (id) rememberFocus(activeHostID(), id);
  app.ui = id ? loadUi(id) : loadUi('-');
  app.git = new HostScopedMap();
  // The context is settled before the terminal area is drawn: a revisit draws
  // its terminals right away (N4).
  if (id) app.ui.ctx = ctx && contextExists(app.ws, ctx) ? ctx : contextExists(app.ws, app.ui.ctx) ? app.ui.ctx : firstContext(app.ws);
  // Issue the terminal list read before the workspace listeners start their
  // own requests. Chrome allows six HTTP/1.1 connections per host; sent last,
  // this request waits for a free connection (a whole round trip) and focus,
  // which follows the list, waits with it. It is the switch's critical path.
  let terminalsLoading = null;
  if (id) terminalsLoading = loadWorkspaceTerminals(id, my, { resetCycle: true, revisit: !linkUnknown(), prefetched: prefetched || bootPrefetched, savePrefetched: !bootPrefetched || !!prefetched, provisional });
  const revisit = term.workspaceSettling();
  listRead = id ? { id, done: terminalsLoading } : null;
  bus.emit('workspace');
  if (!id) { showNoWorkspace(); return; }
  connectBridge(id, bridgeHandlers);
  connectUiEvents(id, uiHooks);
  code.dropOtherWorkspaces(id);
  const ws = app.ws;
  const want = app.ui.ctx;
  if (!provisional) initEditorStates(ws);
  if (!provisional || app.ui.editorTabs) collapseEditorWhenNarrow(app.ui, window.innerWidth, app.editorChosen);
  applyLayout();
  // Show the selected context and VS Code while the terminal list is being
  // confirmed; loadWorkspaceTerminals already put the terminal area in that
  // explicit loading state, or drew a revisit's live panes.
  if (want) switchContext(want, { force: true, intent, ...(provisional ? { save: false } : {}) });
  else { app.ui.ctx = null; term.showContext(null); code.show(); sidebar.render(); }
  // A revisit's panes are live: the keyboard goes there now, not after the read.
  if (revisit && focus) focusHere();
  await terminalsLoading;
  if (focus && !revisit && intent() && my === wsSeq && app.wsId === id) focusHere();
}
// Same-workspace switch: no terminal rebuild, no VS Code reload (v1.7: < 100 ms).
// `passive` marks a redraw after a data refresh (the terminal list arrived, the
// current context vanished): the user asked to go nowhere, so the settings page
// they may have opened in the meantime stays.
function switchContext(ctx, { force = false, focus = false, passive = false, intent = null, save = true } = {}) {
  if (!passive) {
    intent ||= beginNavigation();
    if (!intent()) return false;
    closeSettingsForNavigation();
  }
  if (!ctx || !contextExists(app.ws, ctx)) return false;
  const changed = app.ui.ctx !== ctx;
  if (!changed && !force) {
    if (focus) focusHere();
    return true;
  }
  const t0 = performance.now();
  app.ui.ctx = ctx;
  if (changed && save) (typeof saveUi === 'function' ? saveUi : saveUiNow)();
  touchMru(app.wsId, ctx);
  term.showContext(ctx);
  code.show();
  sidebar.render();
  const { name, sub } = contextLabel(app.ws, ctx);
  const title = `${name}${sub ? ' · ' + sub : ''} — ${app.ws.name}`;
  setTitle(`${title} — Argo`);
  titlebar.textContent = title;
  bus.emit('context', ctx);
  watchContext(ctx);
  refreshIndex(ctx);
  if (focus) focusHere();
  window.__loomLastSwitchMs = performance.now() - t0;
  return true;
}
function cycleContext(d) {
  const t = sidebar.currentTree(app.ws);
  const list = visibleOrder(t, { moreOpen: !!app.ui.moreOpen, collapsed: new Set(app.ui.collapsed) });
  if (list.length < 2) return false;
  const i = list.findIndex((x) => x.key === app.ui.ctx);
  return switchContext(list[(i + d + list.length) % list.length].key, { focus: true });
}

// git: the "watch" feed of the window's event socket for the current context's
// roots ({type:"git"|"watch"}, and {type:"worktrees"} for the workspace's
// Project, W-12). Moving to another context subscribes again on the same
// socket; loomd keeps watching the roots both contexts share.
let watched = null; // the running subscription: {key, state}
function watchContext(ctx) {
  const roots = contextRoots(app.ws, ctx);
  const key = JSON.stringify([activeHostID(), app.wsId, ctx, roots]);
  // A redraw of the same context (the terminal list arrived) keeps the running
  // subscription; subscribing again would only make loomd compare every file once more.
  if (roots.length && watched?.key === key && (watched.state === 'open' || watched.state === 'connecting')) return;
  bus.emit('watch-issue', null);
  if (!roots.length) { watched = null; unsubscribeFeed('watch'); return; }
  const mine = watched = { key, state: 'connecting' };
  subscribeFeed('watch', app.wsId, { roots }, { client: activeClient(),
    // A feature feed: its failure is shown on the index item, never as a loomd disconnect.
    onState: (state, info) => {
      mine.state = state;
      if (state === 'open') bus.emit('watch-issue', null);
      else if (state === 'unavailable') bus.emit('watch-issue', { text: '文件监听不可用', title: `${info.message}；Git 与索引状态不会自动刷新，终端和 Agent 不受影响` });
      else if (state === 'exhausted') bus.emit('watch-issue', { text: '文件监听已断开', title: '自动重连已停止（3/3）；Git 与索引状态不会自动刷新；切换上下文可重新连接' });
    },
    onData: (m) => {
      if (m.type === 'git' && m.root) queueWatchGit(m.root);
      if (m.type === 'watch' && roots.includes(m.root)) queueWatchIndex(ctx);
      // D65: what a repository of this Project shows of its linked worktrees
      // changed (one added or removed, one folded into 「更早」 or back).
      if (m.type === 'worktrees') { markProjectViewsStale(); rereadWorkspaces(); bus.emit('worktrees-changed'); }
    },
  });
}
// Coalesce rapid watch git/index notifications during active agent edits so
// bursts never flood GET /api/git/status or GET /api/index/status.
const pendingWatchGit = new Set();
const flushWatchGit = debounce(() => {
  if (!pendingWatchGit.size) return;
  const list = [...pendingWatchGit];
  pendingWatchGit.clear();
  refreshGit(list);
}, 250);
function queueWatchGit(root) { pendingWatchGit.add(root); flushWatchGit(); }
let pendingWatchIndexCtx = null;
const flushWatchIndex = debounce(() => {
  const c = pendingWatchIndexCtx;
  pendingWatchIndexCtx = null;
  if (c && c === app.ui?.ctx) refreshIndex(c);
}, 250);
function queueWatchIndex(ctx) { pendingWatchIndexCtx = ctx; flushWatchIndex(); }
// One re-read for a burst of worktree frames (several repositories at once).
const rereadWorkspaces = debounce(() => { refreshProjectViews().catch(() => { /* the next frame or switch reads again */ }); }, 150);
let gitReadSeq = 0;
const gitAppliedSeq = new Map();
const activeGitControllers = new Set();
function abortActiveGitReads() {
  gitAppliedSeq.clear();
  for (const ctl of activeGitControllers) ctl.abort();
  activeGitControllers.clear();
}
async function refreshGit(roots) {
  await projectViewsSettled();
  const hostID = activeHostID();
  const ws = app.ws;
  if (!ws) return;
  if (!roots) {
    const t = sidebar.currentTree(ws);
    roots = [...t.main, ...(app.ui.moreOpen ? t.more : []), ...t.tasks.flatMap((x) => x.children)].map((x) => x.path);
  }
  roots = roots.filter((p) => ws.roots.some((r) => r.path === p) && !removingRoot(p));
  if (!roots.length) return;
  const seq = ++gitReadSeq;
  const ctl = new AbortController();
  activeGitControllers.add(ctl);
  try {
    const res = await apiFor(hostID).gitStatus(ws.id, roots, { signal: ctl.signal });
    if (ctl.signal.aborted || !hostFocused(hostID) || app.ws !== ws) return;
    // Drop per-root entries superseded by a newer refresh that already settled.
    const fresh = Array.isArray(res)
      ? res.filter((entry) => {
          if (!entry?.root) return true;
          if (seq < (gitAppliedSeq.get(entry.root) ?? 0)) return false;
          gitAppliedSeq.set(entry.root, seq);
          return true;
        })
      : res;
    if (Array.isArray(fresh) && !fresh.length) return;
    for (const e of applyGitStatus(app.git, fresh)) toastError('', { message: gitErrorText(e), detail: e.detail }, { kind: 'warn' });
    sidebar.renderSoon();
    bus.emit('git');
  } catch { /* the tree keeps the listing's values */ }
  finally { activeGitControllers.delete(ctl); }
}
let indexSeq = 0, indexNext = null, indexRead = null;
function applyIndex(read, list) {
  if (!read || read.my !== indexSeq || !stillFocused(read.focus) || app.ui.ctx !== read.ctx) return null;
  bus.emit('index', list);
  // progress only while something is indexing; no polling once ready (v1.7)
  return list.some((x) => x.state === 'indexing') ? 1500 : null;
}
const indexPoller = createVisiblePoller({
  isVisible: () => !document.hidden && !!indexNext && stillFocused(indexNext.focus),
  load: () => {
    const read = indexNext;
    if (!read || !stillFocused(read.focus)) return Promise.resolve({ read: null, list: [] });
    indexRead = read;
    return apiFor(read.focus.hostID).indexStatus(read.wsID, read.roots).then((list) => ({ read, list }));
  },
  onData: ({ read, list }) => applyIndex(read, list),
  onError: () => applyIndex(indexRead, []),
});
function refreshIndex(ctx) {
  const my = ++indexSeq;
  const roots = contextRoots(app.ws, ctx);
  if (!roots.length) {
    indexNext = null;
    indexPoller.pause();
    bus.emit('index', []);
    return Promise.resolve();
  }
  indexNext = { my, ctx, roots, wsID: app.wsId, focus: focusRef() };
  if (!bootSettled()) {
    return afterFirstTerminalPaint(() => (indexNext?.my === my && stillFocused(indexNext.focus) && app.ui.ctx === ctx ? indexPoller.refresh() : undefined));
  }
  return indexPoller.refresh();
}
bindPageVisibility(indexPoller);
indexPoller.start();
// Retire host-scoped pollers, watch debounces, prefetch sockets, and provisional
// boot state synchronously when moving to another host so Host A IDs/paths can
// never leak onto Host B.
bus.on('workspace', () => {
  pendingWatchGit.clear();
  abortActiveGitReads();
});
bus.on('host', () => {
  indexSeq++;
  indexNext = null;
  indexRead = null;
  indexPoller.pause();
  pendingWatchGit.clear();
  abortActiveGitReads();
  pendingWatchIndexCtx = null;
  prefetch.leave();
  prefetch.cancel();
  prefetchHost = null;
  bootTerminals = null;
  closeBootEarly();
  bootProvisional = null;
});

// ---------- linkage (v1.5) ----------
const bridgeHandlers = {
  // Editor references require a visible managed Agent target.
  onSend(m) {
    const p = codeReferenceTarget();
    if (!p) { toast('请先选择一个可见的 Agent 窗格，再引用代码', 'warn'); return; }
    stageCodeContext(m, true);
  },
  onContext: (m) => stageCodeContext(m),
  onDisconnect: resetCodeContexts,
  onCommand(m) { runShortcut(m.id); },
  onWindows() { bus.emit('vscode-windows'); },
  needWindow(ctx) {
    if (!ctx) return;
    if (code.editorTab()?.context === ctx && !app.ui.codeHidden) code.show();
  },
};
term.setSelectionSource(() => { const s = code.source(); return s ? selectionFor(s.context) : null; });
function openInCode({ ctx, path, line, column, preview = false, passive = false, type = 'open', repo, terminal, markdown, image, agent = false }, done) {
  if (!hasCap(CAP.editor)) {
    // D39 local Mac: no embedded editor. File links use the Mac's default
    // application through the existing native open channel.
    if (type === 'open' && typeof path === 'string' && path) openExternal(path);
    done?.(type === 'open' && !!path);
    return;
  }
  const c = ctx && contextExists(app.ws, ctx) ? ctx : app.ui.ctx;
  if (!c) { done?.(false); return; }
  const msg = type === 'changed' ? { type, context: c, repo } : { type, context: c, path };
  if (terminal) msg.terminal = terminal;
  if (markdown) msg.markdown = true;
  if (image) msg.image = image;
  if (type === 'open') { if (line) msg.line = line; if (column) msg.column = column; if (preview) msg.preview = true; }
  if (passive) {
    const s = code.source();
    const sent = !!s && s.context === c && (!path || s.folders.some(r => path === r || path.startsWith(r.endsWith('/') ? r : r + '/'))) && trySendToCode(msg);
    done?.(sent);
    return;
  }
  // Explicit activation opens the editor and points it at the file's own
  // authorized root; only then is the message handed to that context's
  // window. Passive follows above never reach this path.
  code.prepareOpen(c, path).then((tab) => {
    if (!tab) { done?.(false); return; }
    if (files.rightPanel() !== 'editor') files.setRightPanel('editor');
    if (!agent) askEditor();
    applyLayout();
    code.show();
    sendToCode({ ...msg, context: tab.context }, done);
  });
}
// loomd ui events (uievents.js)
const uiHooks = {
  diagnosticPane: (id, hostID) => term.termPool.get(resourceKey(hostID, 'terminal', id)),
  diagnosticsVersion: () => new URL(asset('/js/terminal-diagnostics.js'), pageOrigin()).searchParams.get('v'),
  switchWorkspace: (id) => switchWorkspace(id),
  file: (file) => {
    // An Agent opening a file follows the same quiet-window rule as the
    // editor bridge. Keep the live terminal on screen while the user types.
    const focus = !editorMustGiveBack({ now: Date.now(), inputAt, askedAt: editorAskedAt });
    if (focus && file.ctx !== app.ui.ctx) switchContext(file.ctx);
    if (!openFileView(file, { focus })) throw new Error('无法打开文件所在的工作区或上下文');
    return null;
  },
  code: (msg, done) => openInCode({ ...msg, ctx: msg.context, agent: true }, done), // an Agent's loomd ui …
  addTerminal: (info, ctx, { focus }) => { if (focus && ctx !== app.ui.ctx) switchContext(ctx); term.addTab(info, ctx, { focus }); },
  // 「查看」 on a terminal an Agent made in another workspace (BG481-01).
  showTerminal: async (ws, ctx, id, hostID = activeHostID()) => {
    if (hostID === activeHostID() && !app.workspaces.some((w) => w.id === ws)) { toast('这个工作区已经不在了', 'warn'); return; }
    await openWorkspace(ws, ctx, hostID, { focus: true });
    if (activeHostID() !== hostID) return;
    if (!app.workspaces.some((w) => w.id === ws)) { toast('这个工作区已经不在了', 'warn'); return; }
    if (app.wsId === ws) await term.openTerminal(id, { hostID, ws });
  },
  paneCtx: (id) => term.paneOf(id)?.ctx || null,
  paneKey: (id) => term.paneOf(id)?.key || null,
  focusTerminal: (id, opts) => term.openTerminal(id, opts),
  splitTerminal: (id, direction) => {
    const pane = term.paneOf(id);
    if (!pane || !term.focusTerminal(id)) return false;
    return term.splitPane(pane.key, direction === 'down' ? 'v' : 'h');
  },
  terminalTitle: (id, info) => term.applyTerminalTitle(activeHostID(), id, info.title, info.pinned === true),
  size: () => term.defaultSize(),
};
bus.on('code-image', (o) => openInCode({ ...o, type: 'image' }));
bus.on('code-markdown', (o) => openInCode({ ...o, type: 'open', markdown: true }));
bus.on('open-path', (o) => openInCode({ ...o, type: 'open' }));
bus.on('git-refresh', (roots) => refreshGit(roots));
bus.on('code-open', (o) => openInCode({ ...o, type: 'open', preview: true, passive: true }));
bus.on('code-diff', (o) => openInCode({ ...o, type: 'diff' }));
bus.on('want-context', (ctx, opts) => switchContext(ctx, opts));
// FT156-02: a task row's menu tiles that task's Agents.
sidebar.extendSidebar({ menu: (ws, it) => tileSidebarMenu(ws, it) });
bus.on('editor-show', ({ ctx, root } = {}) => {
  if (!hasCap(CAP.editor) || !ctx || !root) return;
  // Review and other explicit editor actions must select the editor surface
  // too: the right panel can currently be showing files or be closed.
  code.selectRoot(ctx, root).then((ok) => { if (ok) toggleCode(true); });
});
bus.on('editor-layout', applyLayout);
bus.on('open-agent', (run) => agents.openDrawer(run));
bus.on('toggle-code', (force) => toggleCode(force));
bus.on('right-panel', (mode) => {
  if ((mode ?? files.rightPanel()) !== 'editor' && app.ui.codeFocused) clearCodeFocus();
  applyLayout();
  code.show();
});
bus.on('toggle-code-focus', (force) => toggleCodeFocus(force));
bus.on('choose-focus', (id) => {
  const ws = app.workspaces.find((w) => w.id === (id || app.wsId));
  if (ws) sidebar.openFocusPicker(ws); else sidebar.newProject();
});
bus.on('run', (id) => runCommand(id));
const refreshAgentStateSoon = soon(() => term.refreshAgentState());
bus.on('agents', (d) => { if (!d?.wsID || d.wsID === app.wsId) refreshAgentStateSoon(); sidebar.renderSoon(); });
bus.on('terminals-changed', (change) => { if (!change?.sidebarRendered) sidebar.renderSoon(); });
// restore.js has already remapped the saved tab/split ids: correct the panes
// from a validated list (in place when they are live). A failed read is shown
// as unknown, not as empty.
bus.on('restore-done', async () => {
  if (!app.wsId) return;
  const my = ++wsSeq;
  await loadWorkspaceTerminals(app.wsId, my, { resetCycle: true, keep: true });
});
bus.on('settings', (s) => {
  term.setFontSize(s.termFont);
  applyReadingSettings(s);
  if (document.documentElement.dataset.workspaceMode !== s.workspaceMode) {
    document.documentElement.dataset.workspaceMode = s.workspaceMode;
    sidebar.renderSoon();
    bus.emit('right-panel', files.rightPanel());
  }
});
// Another window of this origin changed the shared settings record: redraw the
// layout it feeds (sidebar and files widths) now, not on the next switch.
bus.on('settings-external', () => { applyLayout(); });
bus.on('settings-save-error', ({ message } = {}) => toast(message || '浏览器拒绝保存设置（存储空间不足或被禁用）', 'err'));
bus.on('unauthorized', () => showAuth());
let layoutSaveWarnedAt = 0;
bus.on('layout-save-error', ({ message } = {}) => {
  if (Date.now() - layoutSaveWarnedAt < 10000) return;
  layoutSaveWarnedAt = Date.now();
  toast(message || '保存布局失败，上次保存仍然保留', 'err');
});
window.addEventListener('loom:native', (e) => {
  if (e.detail?.type !== 'layoutError') return;
  reseedNativeLayout(); // the shell's copy may be behind: the next save carries every workspace again
  if (Date.now() - layoutSaveWarnedAt < 10000) return;
  layoutSaveWarnedAt = Date.now();
  toast('Mac 没有写入布局副本，本地浏览器里的布局仍然保留；下次修改会再试', 'warn');
});
// D68: stored state this page cannot read stays as it is; say so once and
// offer the backup that makes the key writable again.
let unreadableDialog = false;
const reportUnreadable = soon(() => {
  const keys = store.unreadableKeys();
  if (!keys.length || unreadableDialog) return;
  unreadableDialog = true;
  const notice = unreadableNotice(keys.map((key) => ({ key, why: store.unreadableWhy(key) })));
  modal({
    title: notice.title,
    center: true,
    body: h('div', h('p', notice.text), h('p.hint', notice.hint)),
    buttons: [{ label: '保持只读', value: false }, { label: '备份后重置', value: true, primary: true }],
  }).then((yes) => {
    if (!yes) return;
    const failed = keys.filter((k) => !store.backup(k));
    if (failed.length) toast('浏览器存储不可用，无法备份，原记录保持只读', 'err');
    else toast('原记录已备份，之后的改动会照常保存', 'ok');
  });
}, 0);
bus.on('store-unreadable', reportUnreadable);
reportUnreadable();
setTimeout(() => {
  if (nativeLayoutReadOnly()) toast('Mac 上的布局副本由更新版本的 Argo 保存，本页不读取也不覆盖它；本地浏览器里的布局照常保存', 'warn', 8000);
  if (pageStateStatus() === 'newer') toast('Mac 上的页面设置副本由更新版本的 Argo 保存，本页不读取也不覆盖它；升级这台 Mac 上的 Argo 后恢复同步', 'warn', 8000);
}, 0);
// FT45-03: the Mac shell says every Agent is idle and the update can go now.
window.addEventListener('loom:native', (e) => {
  if (e.detail?.type === 'appUpdateIdle' && e.detail.message) toast(e.detail.message, 'ok', 10000);
});
let pageStateWarnedAt = 0;
window.addEventListener('loom:native', (e) => {
  if (e.detail?.type !== 'pageStateError' || Date.now() - pageStateWarnedAt < 10000) return;
  pageStateWarnedAt = Date.now();
  toast('Mac 没有写入页面设置副本，本地浏览器里的设置仍然保留；下次修改会再试', 'warn');
});
let layoutOwnerDialog = false;
bus.on('layout-owner-error', ({ message, retry } = {}) => {
  if (layoutOwnerDialog) return;
  layoutOwnerDialog = true;
  modal({
    title: '布局暂未迁移',
    center: true,
    body: h('div',
      h('p', message || '另一个远程的布局占用了这个地址，但备份失败。原布局没有改动。'),
      h('p.hint', '释放浏览器存储空间后可以重试。重试成功会重新加载页面，继续使用原来的布局。')),
    buttons: [{ label: '稍后', value: false }, { label: '重试', value: true, primary: true }],
  }).then((yes) => {
    layoutOwnerDialog = false;
    if (!yes) return;
    const res = (retry || retryLayoutOwnership)();
    if (res?.blocked) { toast(res.error || '仍无法迁移布局，原布局保持不变', 'err'); return; }
    location.reload();
  });
});
bus.on('link', (d) => {
  refreshAgentStateSoon();
  if (pageKey() && !mediaKey() && !linkUnknown(pageHostID())) {
    void refreshMediaKey({ manual: d?.state === 'live' && (!d?.hostID || d.hostID === pageHostID()) });
  }
  if (linkUnknown() || document.documentElement.dataset.ready !== '1') return;
  // Passive live does not restart a failed list cycle. It only
  // completes a user's manual-reconnect intent that arrived while the native
  // host was unknown, or lets an already-waiting loader continue itself.
  if (wsListManualPending) {
    wsListManualPending = false;
    if (!wsListLoading && (!app.workspaces.length || wsListPermanentStop)) void readWorkspaces({ manual: true });
  }
  if (termListManualPending) {
    termListManualPending = false;
    if (app.wsId && term.workspaceStatus() !== 'loading' && term.workspaceStatus() !== 'ready') {
      retryWorkspaceTerminals(app.wsId, { manual: true });
    }
  }
});
// D-reconnect: the UI/Agent event streams lost and regained the server. The
// terminal IO socket is core for the status bar too, but a single pane's
// reconnect must not trigger a workspace re-read (it would clear focus and
// reload the terminal area under the user's cursor). Only the page-level
// event streams call this.
function resyncAfterReconnect() {
  if (pageKey() && !mediaKey() && !linkUnknown(pageHostID())) void refreshMediaKey({ manual: true });
  if (document.documentElement.dataset.ready !== '1' || !app.wsId) return;
  // A user-initiated reconnect already schedules its own one-shot list reads;
  // the socket reopen it causes must not add a duplicate request.
  if (Date.now() - manualReconnectAt < 3000) return;
  if (!wsListLoading) void readWorkspaces();
  if (term.workspaceStatus() !== 'loading') retryWorkspaceTerminals(app.wsId, { manual: false });
  term.refreshAgentState();
}
bus.on('transport-reconnect', resyncAfterReconnect);
bus.on('workspace-lists', () => {
  if (pageKey() && !mediaKey() && !linkUnknown(pageHostID())) void refreshMediaKey({ manual: true });
});
bus.on('manual-reconnect', () => {
  if (pageKey() && !mediaKey()) void refreshMediaKey({ manual: true });
  if (document.documentElement.dataset.ready !== '1') return;
  manualReconnectAt = Date.now();
  if (linkUnknown()) {
    // Keep the user's intent: one subsequent native live continues/restarts
    // the affected list once, not on every passive link event.
    wsListManualPending = true;
    termListManualPending = true;
    return;
  }
  wsListManualPending = false;
  termListManualPending = false;
  // A manual reconnect is a user-requested authoritative catch-up even when
  // the last list read succeeded before the disconnect. Re-read both lists so
  // terminals/workspaces changed by another client while offline appear.
  if (!wsListLoading) void readWorkspaces({ manual: true });
  if (app.wsId && term.workspaceStatus() !== 'loading') retryWorkspaceTerminals(app.wsId, { manual: true });
});
// Refresh Workspace data (Project directories/tasks), optionally navigating to
// `ctx`. The `workspace` identity event belongs to switchWorkspace; emitting it
// for metadata changes would discard pending references and other user drafts.
bus.on('workspace-updated', ({ ws, ctx }) => {
  if (ws.hostID && ws.hostID !== activeHostID()) return;
  const i = app.workspaces.findIndex((x) => x.id === ws.id);
  // Metadata cannot create an identity: a late mutation may follow DELETE.
  // Creation and restoration insert their records explicitly before picking.
  if (i < 0) return;
  app.workspaces[i] = ws;
  if (ws.id !== app.wsId) { sidebar.render(); return; }
  if (ctx && contextExists(ws, ctx)) switchContext(ctx, { force: true });
  else if (!contextExists(ws, app.ui.ctx)) {
    const next = firstContext(ws);
    if (next) switchContext(next, { force: true, passive: true });
    else { app.ui.ctx = null; saveUiNow(); term.showContext(null); sidebar.render(); }
  }
  else sidebar.render();
  refreshGit();
  agents.rescheduleAttention();
});
let authShown = false;
function showAuth() {
  if (authShown) return;
  authShown = true;
  const body = inNativeShell()
    ? h('p', '连接已失效。请从 Argo 重新打开这个窗口，应用会自动完成授权。')
    : h('div',
      h('p', '在运行 Argo 服务的机器上，用启动服务的用户执行 ', h('code', 'argo token'), '。'),
      h('p', '把下面地址中的 <口令> 换成命令输出，再在浏览器里打开。'),
      h('code', pageOrigin() + '/?t=<口令>'));
  modal({ title: '需要访问口令', center: true, body, buttons: [{ label: '知道了', value: true, primary: true }] })
    .then(() => { authShown = false; });
}

function toggleCode(force) {
  if (!hasCap(CAP.editor) || !ensureEditorTabs(app.ws)) return false;
  const hiddenBefore = app.ui.codeHidden || files.rightPanel() !== 'editor';
  if (app.ui.codeFocused) {
    if (hiddenBefore) {
      clearCodeFocus();
    } else if (force === true) {
      applyLayout();
      emitCodeVisibility(true);
      code.show();
      return true;
    } else {
      // In focus mode the editor is already the whole content area: Mod+B exits
      // focus and restores the exact pre-focus visibility instead of applying a
      // second, ambiguous hide/show toggle.
      return setCodeFocus(false);
    }
  }
  app.editorChosen = true; app.ui.codeNarrowAuto = false;
  const show = force === undefined ? (hiddenBefore || app.ui.codeHidden || files.rightPanel() !== 'editor') : !!force;
  files.setRightPanel(show ? 'editor' : 'none');
  app.ui.codeHidden = !show;
  saveUiNow();
  applyLayout();
  emitCodeVisibility(show);
  code.show();
  return true;
}

// Editor focus mode hides the Project/Agent areas with CSS only. The editor
// iframes, dirty buffers and terminal processes stay alive; split sizes and
// their persisted values are never rewritten. The pre-focus codeHidden and
// sidebarHidden values are restored on exit.
let codeFocusReturn = null;
function clearCodeFocus() {
  const restore = app.ui.codeFocusRestore;
  codeFocusReturn = null;
  app.ui.codeFocusRestore = null;
  app.ui.codeFocused = false;
  if (restore?.codeHidden !== undefined) app.ui.codeHidden = restore.codeHidden;
  if (restore?.sidebarHidden !== undefined) app.ui.sidebarHidden = restore.sidebarHidden;
  saveUiNow();
  bus.emit('code-focus', false);
}
function setCodeFocus(on) {
  on = !!on;
  if (on && !hasCap(CAP.editor)) return false;
  if (on && app.ui.codeFocused && (files.rightPanel() !== 'editor' || app.ui.codeHidden)) clearCodeFocus();
  if (on === !!app.ui.codeFocused) { bus.emit('code-focus', on); return true; }
  if (on) {
    if (!ensureEditorTabs(app.ws)) return false;
    if (settings.settingsOpen()) settings.closeSettings({ focus: false });
    app.editorChosen = true; app.ui.codeNarrowAuto = false;
    app.ui.codeFocusRestore = { codeHidden: app.ui.codeHidden, sidebarHidden: app.ui.sidebarHidden, rightPanel: files.rightPanel() };
    const returnEl = document.activeElement && document.activeElement !== document.body ? document.activeElement : null;
    codeFocusReturn = { terminal: term.terminalHasFocus(), el: returnEl, target: captureFocusTarget(returnEl) };
    app.ui.codeHidden = false; // temporary: the editor is the focus surface
    app.ui.codeFocused = true;
    files.setRightPanel('editor');
    saveUiNow();
    applyLayout();
    emitCodeVisibility(true);
    bus.emit('code-focus', true);
    code.show();
    askEditor();
    requestAnimationFrame(() => code.focus());
    return true;
  }
  // Visibility comes from the persisted per-workspace snapshot (survives a
  // workspace switch); the element/terminal focus is session-only.
  const back = {
    rightPanel: app.ui.codeFocusRestore?.rightPanel,
    terminal: codeFocusReturn?.terminal,
    el: codeFocusReturn?.el,
    target: codeFocusReturn?.target,
  };
  clearCodeFocus();
  if (['files', 'history', 'delegates', 'editor', 'none'].includes(back.rightPanel) && files.rightPanel() === 'editor' && back.rightPanel !== 'editor') {
    files.setRightPanel(back.rightPanel);
  } else {
    applyLayout();
    code.show();
  }
  requestAnimationFrame(() => {
    if (back?.terminal) { term.focusCurrent(); return; }
    const backEl = back?.el?.isConnected ? back.el : findFocusTarget(back?.target);
    if (backEl && backEl.offsetParent !== null) { backEl.focus(); return; }
    term.focusCurrent();
  });
  return true;
}
function toggleCodeFocus(force) {
  if (force === undefined) {
    const active = !!app.ui.codeFocused && files.rightPanel() === 'editor' && !app.ui.codeHidden;
    return setCodeFocus(!active);
  }
  return setCodeFocus(force);
}

// ---------- settings page (contents owned by settings.js) ----------
function closeSettingsForNavigation() {
  if (settings.settingsOpen()) settings.closeSettings({ focus: false });
}
bus.on('settings-visibility', (open) => {
  mainEl.classList.toggle('settings-active', !!open);
  settingsEl.hidden = !open;
  if (open) { if (typeof syncCenterReveal === 'function') syncCenterReveal(); }
  else { applyLayout(); requestAnimationFrame(() => term.refitAll()); }
});
bus.on('overview-visibility', (open) => {
  if (!open) term.revealVisibleChats?.();
});
settings.initSettings(settingsEl);
// UX-C03 「回到上一个终端」: one key jumps between the two terminals focused
// last, like tmux last-pane, across contexts and workspaces. Another workspace
// opens the way a sidebar click does (the same terminal-list read first), then
// the terminal is focused; a later press while that switch reads wins.
let lastTermSeq = 0;
let switcherTerminalSeq = 0;
// Both switcher terminal entries and the previous-terminal command land only
// after the target host/workspace's terminal list has been confirmed.
async function focusSwitcherTerminal({ hostID, ws, context, terminal, requireAlive = false }) {
  const my = ++switcherTerminalSeq;
  if (activeHostID() !== hostID) return false;
  if (!app.workspaces.some((w) => w.id === ws)) {
    term.forgetTerminal(terminal, hostID);
    toast('这个终端所在的工作区已经不存在了', 'warn');
    return false;
  }
  try { await switchWorkspace(ws, context || null, { focus: false }); }
  catch (e) { if (activeHostID() === hostID && my === switcherTerminalSeq) toastError('无法切换到终端：', e); return false; }
  if (my !== switcherTerminalSeq || activeHostID() !== hostID || app.wsId !== ws) return false;
  if (term.workspaceStatus() !== 'ready') { toast('终端列表尚未读取成功，请重试', 'warn'); return false; }
  const info = app.terms.get(terminal);
  if (info && ((requireAlive && !info.alive) || info.ws !== ws || info.hostID !== hostID)) {
    term.forgetTerminal(terminal, hostID);
    toast('这个终端已经不在了', 'warn');
    return false;
  }
  if (context && ((info && info.context !== context) || app.ui.ctx !== context)) { toast('这个终端的位置已改变，请重新选择', 'warn'); return false; }
  return term.openTerminal(terminal, { hostID, ws, context, requireAlive, valid: () => my === switcherTerminalSeq });
}
async function focusLastTerminal() {
  const prev = term.previousTerminal();
  if (!prev) { toast('还没有上一个终端'); return true; }
  const my = ++lastTermSeq;
  overview.closeOverview();
  const focused = await focusSwitcherTerminal({ hostID: prev.hostID, ws: prev.ws, context: prev.ctx, terminal: prev.id });
  if (focused && my === lastTermSeq) term.landedOn(prev.from, prev);
  return true;
}
// ---------- commands (window.loom.command ids, docs/api.md v1 … v1.5) ----------
const C = (id, title, runFn, key, extra = {}) => register(id, { title, run: runFn, key, ...extra });
const needCtx = () => !!app.ui.ctx;
const needWs = () => !!app.ws;
C('switchContext', '切换上下文…', () => openPalette('contexts'), ['Mod+K', 'Mod+Ctrl+K'], { icon: 'search', category: '上下文', enabled: needWs });
C('commandPalette', '命令面板…', () => openPalette('commands'), 'Mod+Shift+P', { icon: 'chevron' });
// FT8-01: the Mac 「帮助 › 键盘快捷键」 item and the palette entry.
C('keyboardShortcuts', '键盘快捷键', () => openPalette('shortcuts'), undefined, { icon: 'search', category: '帮助' });
C('nextWorkspace', '本工作区的下一个上下文', () => cycleContext(1), 'Mod+Ctrl+]', { icon: 'chevron', category: '上下文', enabled: needWs });
C('prevWorkspace', '本工作区的上一个上下文', () => cycleContext(-1), 'Mod+Ctrl+[', { icon: 'back', category: '上下文', enabled: needWs });
// FT58-02: back to where the user just was, in any workspace; pressed again
// it flips back (every switch moves the target to the front of the list).
const previousTarget = () => previousContext(recentContexts(), { wsId: app.wsId, ctx: app.ui.ctx,
  exists: (w, c) => contextExists(app.workspaces.find((x) => x.id === w), c) });
C('previousContext', '回到上一个上下文', () => { const t = previousTarget(); if (!t) return false; void switchWorkspace(t.wsId, t.ctx, { focus: true }); return true; },
  'Mod+Ctrl+-', { icon: 'back', category: '上下文', enabled: () => !!previousTarget() });
C('nextContext', '本工作区的下一个上下文', () => cycleContext(1), undefined, { hidden: true });
C('prevContext', '本工作区的上一个上下文', () => cycleContext(-1), undefined, { hidden: true });
C('toggleCode', '显示/隐藏编辑器', () => toggleCode(), 'Mod+B', { icon: 'sidebarRight', category: '视图', hidden: () => !hasCap(CAP.editor), enabled: () => needWs() && hasCap(CAP.editor) });
C('taskHistory', '后台任务', () => {
  const ws = app.wsId, host = app.hostId;
  import('./task-history.js').then(({ openTaskHistory }) => {
    if (app.wsId === ws && app.hostId === host) openTaskHistory();
  }).catch((e) => toastError('打开后台任务失败：', e));
  return true;
}, undefined, { icon: 'task', category: 'Agent', enabled: needWs, keywords: '任务历史 搜索 续跑 轮次 汇报 worker task history' });
C('workspaceFiles', '显示/隐藏文件面板', () => { files.setRightPanel(files.rightPanel() === 'files' ? 'none' : 'files'); return true; }, undefined, { icon: 'files', category: '视图', enabled: needWs });
C('findWorkspaceFile', '查找工作区文件…', () => { files.focusFileSearch(); return true; }, undefined, { icon: 'search', category: '视图', enabled: needCtx });
C('quickOpen', '快速打开文件…', () => {
  if (!app.ws || !app.ui.ctx || !contextExists(app.ws, app.ui.ctx)) { toast('先打开一个有文件夹的工作区', 'warn'); return false; }
  return import('./quick-open.js').then((m) => m.openQuickOpen()).catch((e) => toastError('打开快速打开失败：', e));
}, 'Mod+P', { icon: 'search', category: '视图', enabled: needCtx });
C('toggleCodeFocus', '编辑器专注模式', () => toggleCodeFocus(), 'Mod+Shift+E', { icon: 'maximize', category: '视图', hidden: () => !hasCap(CAP.editor), enabled: () => !!app.ws && hasCap(CAP.editor) });
C('focusCode', '聚焦编辑器', () => { if (app.ui.codeHidden || files.rightPanel() !== 'editor') toggleCode(true); askEditor(); setTimeout(() => code.focus(), 0); return true; }, undefined, { icon: 'code', category: '视图', hidden: () => !hasCap(CAP.editor), enabled: () => needWs() && hasCap(CAP.editor) });
C('reloadCode', '重新加载编辑器', () => code.reload(), undefined, { icon: 'refresh', category: '视图', hidden: () => !hasCap(CAP.editor), enabled: () => needWs() && hasCap(CAP.editor) });
// K-04: Mac menu items that only VS Code implements. With the editor iframe
// focused the key never gets here (VS Code takes it); anywhere else the menu
// item used to do nothing at all. Say where it works instead; focus stays put.
// `search` (⇧⌘F) is not here: it is the page's 「在全部终端中搜索…」 (termsrch.js).
for (const [id, title, key] of [['gitPanel', '源代码管理', 'Mod+Shift+G'],
  ['togglePanel', '显示/隐藏终端', 'Mod+J'], ['splitEditor', '拆分编辑器', 'Mod+\\'], ['save', '保存', 'Mod+S']]) {
  register(id, { title, hidden: true, enabled: () => hasCap(CAP.editor), run: () => {
    const k = keyLabel(key);
    toast(app.ui.codeHidden || !app.ws ? `「${title}」是编辑器里的命令：先打开编辑器（${shortcutOf('toggleCode')}），在编辑器里按 ${k}` : `「${title}」是编辑器里的命令：点进编辑器后按 ${k}`, 'warn');
    return true;
  } });
}
C('toggleSidebar', '显示/隐藏侧栏', () => { if (app.ui.codeFocused) setCodeFocus(false); app.ui.sidebarHidden = !app.ui.sidebarHidden; saveUiNow(); applyLayout(); return true; }, 'Mod+Shift+B', { icon: 'sidebarLeft', category: '视图' });
C('toggleWorkspaceMode', '切换工作模式（会话 / 终端）', () => {
  app.settings.workspaceMode = app.settings.workspaceMode === 'terminal' ? 'session' : 'terminal';
  saveSettings();
  return true;
}, undefined, { category: '视图', keywords: '聊天 界面 会话 终端 chat terminal' });
C('focusTerminal', '聚焦终端', () => { if (!term.focusCurrent()) term.newTerminal(); return true; }, 'Mod+Ctrl+`', { icon: 'terminal', category: '终端', enabled: needCtx });
C('focusLastTerminal', '回到上一个终端', () => focusLastTerminal(), 'Mod+Ctrl+\\', { icon: 'back', category: '终端', enabled: needWs });
// A-01: keyboard regions (regions.js). The sidebar command also shows a
// collapsed sidebar; F6 rotation skips it instead.
const visibleIn = (root) => [...root.querySelectorAll(FOCUSABLE)].find((x) => x.offsetParent !== null) || null;
function focusPaneRegion() {
  if (settings.settingsOpen()) { const t = settingsEl.querySelector('[role="tab"][aria-selected="true"]') || visibleIn(settingsEl); t?.focus(); return !!t; }
  if (overview.overviewOpen()) { document.getElementById('overview')?.focus(); return true; }
  if (term.focusCurrent()) return true;
  const first = visibleIn(center);
  first?.focus();
  return !!first;
}
const regionHooks = {
  available: (name) => {
    if (name === 'sidebar') return !app.ui.sidebarHidden && !app.ui.codeFocused;
    if (name === 'tabs') return !overview.overviewOpen() && center.querySelector('.tabs .tab')?.offsetParent != null;
    if (name === 'statusbar') return !!visibleIn(statusEl);
    return true;
  },
  focus: (name) => {
    if (name === 'sidebar') return sidebar.focusTree();
    if (name === 'tabs') return term.focusTabStrip();
    if (name === 'statusbar') { const b = visibleIn(statusEl); b?.focus(); return !!b; }
    return focusPaneRegion();
  },
  programOwnsKeys: () => term.focusedTerminalIsFullScreen(),
  blocked: (e) => dialogOpen() || menuOpen() || isImeOwned(e),
};
installRegionKeys(regionHooks);
const cycleRegion = (dir) => { const to = nextRegion(regionOf(document.activeElement), dir, regionHooks.available); return to ? regionHooks.focus(to) : false; };
C('focusSidebar', '聚焦侧栏', () => {
  if (app.ui.codeFocused) setCodeFocus(false);
  if (app.ui.sidebarHidden) { app.ui.sidebarHidden = false; saveUiNow(); applyLayout(); }
  return sidebar.focusTree();
}, 'Mod+Ctrl+S', { icon: 'sidebarLeft', category: '视图' });
C('focusTabs', '聚焦终端标签栏', () => term.focusTabStrip(), undefined, { icon: 'terminal', category: '视图', enabled: () => regionHooks.available('tabs') });
C('focusStatusbar', '聚焦状态栏', () => regionHooks.focus('statusbar'), undefined, { icon: 'chart', category: '视图', enabled: () => regionHooks.available('statusbar') });
// The keys are handled by regions.js (commands.js never takes an unmodified key); registered here for the palette label.
C('focusNextRegion', '聚焦下一个区域（侧栏、标签栏、窗格、状态栏）', () => cycleRegion(1), 'F6', { icon: 'chevron', category: '视图' });
C('focusPrevRegion', '聚焦上一个区域', () => cycleRegion(-1), 'Shift+F6', { icon: 'back', category: '视图' });
C('newTerminal', '新建终端', () => { term.newTerminalFromFocused(); return true; }, ['Mod+T', 'Mod+Ctrl+T'], { icon: 'terminal', category: '终端', enabled: needCtx });
C('newSession', '新会话', () => { closeSettingsForNavigation(); overview.closeOverview(); return term.openSession(); }, 'Mod+N', { icon: 'edit', category: 'Agent', enabled: needCtx, keywords: '新建 对话 提问 Agent chat' });
C('newAgent', '新建 Agent…', () => term.openAddMenu(undefined, { agentsOnly: true }), 'Mod+Shift+N', { icon: 'agents', category: 'Agent', enabled: needCtx });
C('newLeader', '新建团队 Leader…', () => term.openAddMenu(undefined, { agentsOnly: true, leader: true }), undefined, { icon: 'agents', category: 'Agent', enabled: needCtx });
C('splitTerminal', '向右拆分终端', () => { term.splitFocused('h'); return true; }, 'Mod+D', { icon: 'splitH', category: '终端', enabled: needCtx });
C('splitTerminalDown', '向下拆分终端', () => { term.splitFocused('v'); return true; }, 'Mod+Shift+D', { icon: 'splitV', category: '终端', enabled: needCtx });
C('equalizePanes', '均分窗格', () => term.equalizeFocused(), undefined, { icon: 'splitH', category: '终端', enabled: needCtx });
C('zoomPane', '放大 / 还原当前窗格', () => term.togglePaneZoom(), 'Mod+Shift+Enter', { icon: 'maximize', category: '终端', enabled: () => needCtx() && !composerHasFocus() && term.canZoomPane(), why: '当前标签只有一个窗格', keywords: '放大 还原 最大化 全屏 窗格 zoom maximize' });
C('unsplitPane', '取消拆分（移到独立标签）', () => term.unsplitFocused(), undefined, { icon: 'restore', category: '终端', enabled: () => needCtx() && term.canUnsplit() });
C('unsplitAllPanes', '全部取消拆分', () => term.unsplitAllFocused(), undefined, { icon: 'restore', category: '终端', enabled: () => needCtx() && term.canUnsplit() });
C('closeTab', '关闭窗格', () => term.closeFocused(), 'Mod+W', { icon: 'x', category: '终端', enabled: needCtx });
C('agentsPanel', 'Agent 会话信息', () => agents.toggleDrawer(), 'Mod+Shift+A', { icon: 'agents', category: 'Agent' });
C('overview', '总览', () => overview.toggleOverview(), 'Mod+Shift+O', { icon: 'layout', category: 'Agent' });
C('activityTimeline', '活动时间线', () => loadTimeline().then((m) => m.toggleTimeline()).catch((e) => toastError('打开活动时间线失败：', e)), undefined, { icon: 'clock', category: 'Agent',
  keywords: '时间线 活动 事件 谁先改了文件 浏览器 通知 复盘 timeline activity' });
C('retireIdleAgents', '退役空闲超过 24 小时的 Agent…', () => sidebar.retireIdleAgents(), undefined, { icon: 'x', category: 'Agent' });
C('nextAttention', '下一个等你处理的 Agent', () => nextAttention(), 'Mod+Ctrl+J', { icon: 'agents', category: 'Agent' });
C('leaveNow', '我先走了…', () => openLeave(), null, { icon: 'clock', category: 'Agent' });
C('skillsCenter', '技能中心…', () => openSkills(), undefined, { icon: 'files', category: 'Agent', enabled: needCtx, why: '先在侧栏选一个仓库或任务', keywords: '技能 skills 安装 更新 回滚' });
C('readonlyConsult', '只读多 Agent 会诊…', () => openConsults(), undefined, { icon: 'agents', category: 'Agent', enabled: needCtx, why: '先在侧栏选一个仓库或任务', keywords: '会诊 只读 多 Agent 比较 共识 分歧 consult' });
C('sessionLibrary', '历史会话…', () => openSessions(), 'Mod+Shift+H', { icon: 'clock', category: 'Agent', enabled: needCtx, keywords: '历史 会话 恢复 resume 继续 会话历史' });
C('sessionLibraryManage', '在整页中管理历史会话…', () => openSessionsPage(), undefined, { icon: 'files', category: 'Agent', enabled: needCtx, why: '先在侧栏选一个仓库或任务', keywords: '历史 会话 回收站 批量 清理 管理' });
C('sessionBodySearch', '搜索历史会话正文…', () => openSessions({ focus: true }), undefined, { icon: 'search', category: 'Agent', enabled: needCtx });
C('activeSessions', '活动会话…', () => sidebar.openActivities(app.ws), undefined, { icon: 'agents', category: 'Agent', enabled: needWs });
C('recentToasts', '最近的提示', () => showRecentToasts(), undefined, { icon: 'bell', category: '视图' });
C('perfDiag', '性能诊断', () => loadPerfdiag().then((m) => m.run()).catch((e) => toastError('性能诊断失败：', e)), undefined, { icon: 'chart', category: '诊断' });
C('pageErrors', '页面脚本错误', () => import('./pageerrors-dialog.js').then((m) => m.openPageErrors()).catch((e) => toastError('打开页面脚本错误失败：', e)), undefined, { icon: 'chart', category: '诊断' });
C('settingsPanel', '设置…', () => settings.openSettings(), 'Mod+,', { icon: 'settings', category: '视图' });
C('newWorkspace', '新建工作区…', () => sidebar.newWorkspace(), undefined, { icon: 'plus', category: '工作区' });
C('restoreWorkspace', '恢复已删除的工作区…', () => sidebar.openDeletedWorkspaces(), undefined, { icon: 'restore', category: '工作区' });
C('retryWorkspaceTerminals', '重试读取当前工作区终端', () => retryWorkspaceTerminals(app.wsId, { manual: true }), undefined, { icon: 'refresh', category: '工作区', enabled: () => !!app.wsId && term.workspaceStatus() === 'unknown',
  why: () => !app.wsId ? '先打开一个工作区'
    : term.workspaceStatus() === 'loading' ? '正在读取当前工作区终端，请稍候'
      : term.workspaceStatus() === 'ready' ? '当前工作区终端已读取，无需重试'
        : '当前工作区终端尚未开始读取',
});
C('newProject', '新建项目…', () => sidebar.newProject(), undefined, { icon: 'folderPlus', category: '项目' });
C('openFolder', '用文件夹新建项目…', () => sidebar.newProject(), 'Mod+O', { icon: 'folderPlus', category: '项目' });
C('newTask', '新建任务…', () => newTaskDialog(app.ws), undefined, { icon: 'branch', category: '工作区', enabled: canCreateTask });
C('filterContexts', '筛选侧栏', () => { if (app.ui.sidebarHidden) { app.ui.sidebarHidden = false; applyLayout(); } sidebar.focusFilter(); return true; }, undefined, { icon: 'search', category: '上下文' });
for (let n = 1; n <= 9; n++) C(`focusTab${n}`, n < 9 ? `切到第 ${n} 个终端标签` : '切到最后一个终端标签', () => term.focusTab(n), `Mod+${n}`, { hidden: n > 1 && n < 9, category: '终端', icon: 'terminal', enabled: needCtx });
C('nextTab', '下一个标签', () => term.cycleTab(1), ['Mod+Shift+]', 'Ctrl+Tab'], { category: '终端', icon: 'chevron', enabled: needCtx });
C('prevTab', '上一个标签', () => term.cycleTab(-1), ['Mod+Shift+[', 'Ctrl+Shift+Tab'], { category: '终端', icon: 'back', enabled: needCtx });
C('focusPaneLeft', '焦点移到左边的窗格', () => term.focusPaneToward('left'), 'Mod+Alt+ArrowLeft', { category: '终端', icon: 'splitH', enabled: needCtx });
C('focusPaneRight', '焦点移到右边的窗格', () => term.focusPaneToward('right'), 'Mod+Alt+ArrowRight', { category: '终端', icon: 'splitH', enabled: needCtx });
C('focusPaneUp', '焦点移到上面的窗格', () => term.focusPaneToward('up'), 'Mod+Alt+ArrowUp', { category: '终端', icon: 'splitV', enabled: needCtx });
C('focusPaneDown', '焦点移到下面的窗格', () => term.focusPaneToward('down'), 'Mod+Alt+ArrowDown', { category: '终端', icon: 'splitV', enabled: needCtx });
const attentionIO = {
  beginNavigation,
  agent: (run, hostID) => apiFor(hostID).agent(run), terminal: (id, hostID) => apiFor(hostID).terminal(id),
  switchWorkspace: (ws, hostID, valid, intent) => openWorkspace(ws, null, hostID, { valid, intent }), focusRef, stillFocused,
  refreshAgents: async (ws, hostID) => {
    if (!await agents.refreshWs(ws, undefined, hostID)) throw new Error('Agent 列表尚未读取成功，请重试');
    return app.agentsByWs.bound(hostID).get(ws);
  },
  focusTerminal: (id, opts) => term.openTerminal(id, { revealLatest: true, ...opts }), openDrawer: agents.openDrawer, openRace: openRaceCompare,
  openFork: (target, opts) => openForkDialog(target.run, { mode: 'handoff', target, ...opts }),
  showTab: (tab, run, opts) => browser.showTab(tab, { run, ...opts }),
  attachBackground: attachBackgroundSession,
  openExternalSession: (s) => openSessionView(s, { external: true, ctx: app.ui.ctx }),
  openOverview: overview.openOverview, openSessions: () => openSessions(),
};
agents.setSwitchCli((target) => focusAttention(target, attentionIO).catch((e) => { toast(e.message, 'warn'); return false; }));
installKeys({
  browser: (ev) => browser.onNativeBrowser(ev),
  // N3: before the shell reloads for new server code, cache what changed.
  prefetchUpdate: () => prefetchUpdate(),
  // MAC-14: text from the Mac's Services menu (「发给 Argo Agent」) becomes a
  // draft in the focused Agent's input box, else the visible Agent's of this
  // context. It is never sent; without an Agent on screen nothing happens.
  draft: (text) => ready.then(() => {
    if (typeof text !== 'string' || !text.trim()) return false;
    const focused = term.focusedPane();
    const target = focused?.agent ? focused : codeReferenceTarget();
    if (!target) { toast('没有打开的 Agent 终端；先打开一个 Agent，再用「服务」菜单发送选中的文字', 'warn'); return false; }
    if (!draftInsert(target.id, text.slice(0, 64 * 1024))) return false;
    toast(`已放进「${target.label()}」的输入框，确认后再发送`);
    return true;
  }),
  // FT45-02 ②: the shell passes the installed build's update notes once
  // after an update; their [cmd:<id>] tags get the 「新」 mark (IA-06).
  whatsNew: (notes) => ready.then(() => newMarks.fromNotes(notes).length),
  // D81: the Mac shell's 「下一个等你处理的 Agent」 target (⌃⌘J, ⌃⌥Space, the
  // status menu), null when its cross-host queue is empty; after boot.
  jump: (target, intent = beginNavigation()) => ready.then(() => jumpTo(target, { intent })),
  // FT62-04: the shell says a jumped-to question was answered; true when the
  // page told the user (it is still on that terminal).
  attentionHandled: (info) => attentionHandled(info),
  attention: (target, intent = beginNavigation()) => ready.then(async () => {
    if (!intent()) return false;
    if (!target?.hostID) throw new Error('提醒没有说明主机');
    if (target.hostID !== activeHostID()) {
      const origin = focusRef();
      await focusHost(target.hostID, { ws: target.ws, intent, valid: () => intent() && stillFocused(origin) });
      if (target.ws && !stillFocused({ hostID: target.hostID, wsID: target.ws })) return false;
    }
    if (!intent() || target.hostID !== activeHostID()) return false;
    noteJump(target); return focusAttention(target, attentionIO, intent);
  }),
});
agents.setBrowserHooks({ shown: browser.tabShown, open: (tab, run) => browser.showTab(tab, { run }) });
// FT10-03: a same-file hint names an Agent of any workspace; it opens like
// a 「等你回答」 target (workspace, terminal, session pane).
bus.on('goto-agent', (target) => focusAttention(target, attentionIO).catch((e) => toast(e.message, 'warn')));
// Escape closes the drawer when nothing else wants it

// ---------- boot ----------
setPicker((wsId, ctx, target) => target
  ? focusSwitcherTerminal({ ...target, ws: wsId, context: ctx })
  : switchWorkspace(wsId, ctx, { focus: true }));
// The sidebar's 新建终端 / 新建 Agent… (cwd: the context's default root unless
// given). FT131-02: a terminal path's 「在这里新建…」 uses the same two, in the
// context the directory belongs to.
const newTerminalIn = async (wsId, ctx, cwd) => { await switchWorkspace(wsId, ctx); term.newTerminal(cwd); };
const newAgentIn = async (wsId, ctx, cwd) => { await switchWorkspace(wsId, ctx); term.openAddMenu(undefined, { agentsOnly: true, cwd }); };
bus.on('open-here', ({ dir, agent }) => {
  const ctx = contextOf(app.ws, dir);
  if (ctx) (agent ? newAgentIn : newTerminalIn)(app.wsId, ctx, dir);
});
// UX-C02: Agents and plain terminals of every workspace, by name or cwd, grouped by
// workspace with their status. The rows come from the summaries and the
// all-workspace terminal list the sidebar already holds (same freshness as
// its rows: this page's own changes at once, other clients' on its refresh).
addContextProvider(({ q, checkTarget, workspaceLabel }) => {
  const hostID = activeHostID();
  const workspaceLabels = new Map(app.workspaces.map(ws => [ws.id, workspaceLabel(ws)]));
  return switcherAgentRows({ q, workspaces: app.workspaces, wsId: app.wsId, agentsByWs: app.agentsByWs, terminals: sidebar.agentTerminals(), hostID,
  rank: attentionRank(attentionQueue(app.agentsByWs, app.workspaces, Date.now(), sidebar.agentTerminals())) })
  .map((r) => ({
    id: 'terminal:' + JSON.stringify([hostID, r.ws, r.context || null, r.terminal, r.run || null]),
    group: `${workspaceLabels.get(r.ws)} · Agent 与终端`,
    check: checkTarget(r.ws, r.context || null, contextRoots(app.workspaces.find(w => w.id === r.ws), r.context), r.terminal, r.run),
    aria: `${r.title}，${r.kind === 'agent' ? 'Agent' : '终端'}${r.stateText ? '，' + r.stateText : ''}，${workspaceLabels.get(r.ws)}${r.cwd ? '，' + r.cwd : ''}`,
    render: () => [icon(r.kind === 'agent' ? 'agents' : 'terminal'), h('span.base', highlight(r.title, r.pos)),
      h('span.dir', { title: r.cwd || undefined }, [r.stateText, r.context ? contextLabel(app.workspaces.find((w) => w.id === r.ws), r.context)?.name : '', r.cwd ? shortCwd(r.cwd) : ''].filter(Boolean).join(' · ')),
      r.status ? term.statusEl(r.status, { sm: true }) : null],
    run: () => focusSwitcherTerminal({ ...r, hostID }),
  }));
});
// Workers of the current workspace's already loaded teams. Searching only reads
// summaries; choosing one opens the matching execution in session info.
addContextProvider(({ q, checkTarget }) => {
  const hostID = activeHostID(), wsID = app.wsId;
  if (!wsID) return [];
  const scopeCheck = checkTarget(wsID, null, []);
  const teams = app.agentsByWs.bound(hostID), leads = teams.get(wsID) || [];
  const exactLookup = leads.some(lead => teamExecutionQuery(lead.members, q).exact);
  return leads.flatMap((lead) => {
    const team = lead.title || lead.profile || lead.engine || '团队';
    const rows = teamMemberRows(lead.members, lead.run, q);
    return (exactLookup ? rows.filter(r => r.exactExecution) : rows).map((r) => {
      const memberID = r.member.id, exact = r.exactExecution === true;
      const check = () => {
        if (wsID !== app.wsId) return '工作区已切换，请重新搜索';
        const why = scopeCheck();
        if (why) return why;
        const current = (teams.get(wsID) || []).find((a) => a.run === lead.run);
        const found = current && (exact ? teamExecutionById(current.members, r.executionID) : teamMemberById(current.members, lead.run, memberID));
        return found ? '' : '成员已变化，请重新搜索';
      };
      const meta = (exact ? [r.round, r.historical ? '历史轮次' : '', r.owner, r.state.text]
        : [r.model === '模型未知' ? '' : r.model, r.owner, r.state.text, r.askMatch]).filter(Boolean).join(' · ');
      return {
        id: 'member:' + JSON.stringify([hostID, wsID, lead.run, memberID]),
        group: `${team} · 团队成员`, check,
        aria: `${r.title}，${meta}，${team}${exact ? '，' + memberID : ''}`,
        render: () => [icon('agents'), h('span.base', { title: exact ? memberID : undefined }, highlight(r.title, r.pos)), h('span.dir', meta)],
        run: () => agents.openDrawer(lead.run, { member: memberID, intent: beginNavigation() }),
      };
    });
  }).slice(0, 40);
});
sidebar.initSidebar(sideEl, {
  sessionDirectory: term.sessionDirectory,
  pick: (wsId, ctx, hostID, opts) => openWorkspace(wsId, ctx, typeof hostID === 'string' ? hostID : activeHostID(), typeof hostID === 'object' ? hostID : opts),
  prefetch: (t) => prefetch.hover(t),
  prefetchLeave: () => prefetch.leave(),
  newTerminal: newTerminalIn,
  newAgent: newAgentIn,
  openCode: async (wsId, ctx) => { await switchWorkspace(wsId, ctx); return toggleCode(true); },
  workspacesChanged: (w, removed) => {
    agents.syncWorkspaces();
    if (removed && removed === app.wsId) { switchWorkspace(app.workspaces[0]?.id || null); return; }
    applyLayout(); // the zero-project first screen renders no editor column
    // A list/metadata update is not a Workspace identity change. Creation and
    // restoration pick explicitly; current deletion returns through switchWorkspace.
    sidebar.render();
  },
});
initLink();
// MAC-04: the shell's reconnect strip lives in the Mac title bar row.
if (document.documentElement.classList.contains('loom-mac')) initShellStatus();
term.initTerminals(center);
// v1.22 #14: a card opens its workspace/context (if needed) and focuses the
// terminal. `stale()` lets a later navigation win while this one still waits
// for its workspace's terminal list.
async function openAgentCard(a, stale = () => false, intent = beginNavigation()) {
  const valid = () => intent() && !stale();
  if (!valid()) return false;
  const hostID = a.hostID || activeHostID();
  // A card of 全部主机 may belong to another host: move the page there first
  // (openWorkspace reads that host's router entry and workspace list) and then
  // open the Agent's workspace on it. The focused host's workspace list cannot
  // validate another host's workspace id.
  if (!sameHostID(hostID, activeHostID())) {
    const nav = openWorkspace(a.ws || null, a.context || null, hostID, { intent, valid });
    const ok = await nav;
    if (!valid()) return false;
    if (!ok) return false;
    if (!sameHostID(hostID, activeHostID())) return false; // a newer move won
    if (a.ws && hostView(hostID)?.online && !app.workspaces.some((w) => w.id === a.ws)) {
      toast('这个 Agent 所在的工作区已经不存在了', 'warn');
      return false;
    }
    return a.terminal ? term.openTerminal(a.terminal, { hostID, ws: a.ws || app.wsId, valid, intent, revealLatest: true }) : false;
  }
  const ws = a.ws || app.wsId;
  if (ws !== app.wsId && !app.workspaces.some((w) => w.id === ws)) { toast('这个 Agent 所在的工作区已经不存在了', 'warn'); return false; }
  const nav = switchWorkspace(ws, a.context || null, { intent, valid });
  // N4 (as the sidebar's Agent row): a revisited workspace is drawn from its
  // live panes before the list read ends; its terminal takes the keyboard now.
  const early = app.wsId === ws && term.workspaceSettling() && term.focusTerminal(a.terminal, { intent, valid, revealLatest: true });
  const ui = app.ui, ctx = app.ui.ctx;
  await nav;
  if (!valid() || !sameHostID(hostID, activeHostID()) || app.wsId !== ws || app.ui !== ui || app.ui.ctx !== ctx) return false;
  if (early) return true;
  return term.openTerminal(a.terminal, { hostID, ws, valid, intent, revealLatest: true });
}
overview.initOverview({ host: center, pick: (a) => openAgentCard(a), pickWorkspace: async (ws) => { await openWorkspace(ws.id, null, ws.hostID || activeHostID(), { focus: true }); return true; }, mr: overviewMrSource });
// feat/activity-timeline: 时间线点回会话复用总览卡片的导航，点回文件先切工作区；按需加载。
let timelineReady = null;
function loadTimeline() {
  return timelineReady ||= import('./activity-timeline.js').then((m) => {
    m.initTimeline({ openAgent: (a) => a.run?.startsWith('external:') ? focusAttention(a, attentionIO) : openAgentCard(a), switchWorkspace });
    return m;
  }).catch((err) => {
    timelineReady = null;
    throw err;
  });
}
const loadPerfdiag = () => import('./perfdiag.js');
const perfdiag = {
  run: (opts) => loadPerfdiag().then((m) => m.run(opts)),
  sample: (opts) => loadPerfdiag().then((m) => m.sample(opts)),
  layoutNow: () => loadPerfdiag().then((m) => m.layoutNow()),
  panesNow: () => loadPerfdiag().then((m) => m.panesNow()),
  terminalBuffersNow: () => loadPerfdiag().then((m) => m.terminalBuffersNow()),
};
// Agent recipes read {mr} through the same sidebar badge reader, and only
// while the optional internal integration is available (recipe-context keeps
// the core bundle free of that integration's name).
setMrProvider((root) => {
  if (!overviewMrSource.available()) return '';
  return overviewMrSource.info(root)?.mr?.url || '';
});
// WN: the workspace details popover reads an internal MR link's state and
// opens the existing MR detail through the same adapter boundary.
initWorkspaceNotes({ mr: workspaceNoteMR });
initWorktreeProtection({ mr: overviewMrSource });
// OR-026 / D81: one key walks the Agents that need the user (waiting, error,
// stuck, finished unseen; attention.js). Inside a Mac shell that owns the
// queue (attention.next) the shell picks the target across every connected
// host, so ⌃⌘J and ⌃⌥Space share one queue and one cursor; it answers with
// window.loom.jump. Elsewhere the queue is this host's, read from the
// summaries already on the page (no request, no loading state). The cursor
// moves at the key press, so repeated presses walk the queue even while a
// workspace switch is still reading its terminals.
const EMPTY_ATTENTION = '没有等你处理的 Agent';
let attentionLast = null;
function currentRun() {
  const terminal = term.currentTerminalId();
  return terminal ? [...app.agents.values()].find((a) => a.terminal === terminal)?.run
    || (app.terms.get(terminal)?.unmanaged?.engine ? 'unmanaged:' + terminal : null) : null;
}
async function nextAttention() {
  const intent = beginNavigation();
  if (inNativeShell() && shellInfo()?.caps.includes(SHELL_CAP.attentionNext)) {
    post({ type: 'nextAttention', current: currentRun() });
    return true;
  }
  const missing = app.workspaces.filter((w) => !app.agentsByWs.has(w.id));
  if (missing.length) await Promise.all(missing.map((w) => agents.refreshWs(w.id)));
  if (!intent()) return false;
  const a = nextInQueue(attentionQueue(app.agentsByWs, app.workspaces, Date.now(), sidebar.agentTerminals()), { current: currentRun(), last: attentionLast });
  attentionLast = a?.run || null;
  return jumpTo(a, { local: true, intent });
}
const cardOf = (t) => (app.agentsByWs.get(t.ws) || []).find((a) => a.run === t.run && a.terminal === t.terminal) || null;
// FT62-04 「回到刚才」: where a chain of jumps began, and the jump answered
// last. Inside a Mac shell the shell watches the question and calls
// loom.attentionHandled (its count spans hosts, it knows the App the user
// came from); in a plain browser the page watches its own queue.
let jumpFrom = null, lastJump = null, answerWatch = null;
const here = () => ({ ws: app.wsId, ctx: app.ui.ctx, terminal: term.currentTerminalId() });
function noteJump(target) {
  jumpFrom = jumpOrigin(jumpFrom, here(), lastJump);
  lastJump = { ws: target.ws, terminal: target.terminal };
}
function attentionHandled({ ws, terminal, remaining = 0, app: from = '' } = {}) {
  const n = handledNotice({ target: { ws, terminal }, here: here(), origin: jumpFrom, remaining, app: from, nextKey: shortcutOf('nextAttention') });
  if (!n) { jumpFrom = null; return false; }
  const back = n.back && app.workspaces.find((w) => w.id === n.back.ws);
  const to = n.back;
  toast(n.text, '', back ? { action: { label: `回到「${back.name || '工作区'}」`, run: async () => {
    const intent = beginNavigation(), hostID = activeHostID();
    jumpFrom = null;
    await switchWorkspace(to.ws, to.ctx || null, { intent });
    if (intent() && stillFocused({ hostID, wsID: to.ws }) && to.terminal) term.focusTerminal(to.terminal, { intent });
  } } } : undefined);
  return true;
}
bus.on('agents', () => {
  if (!answerWatch) return;
  const card = cardOf(answerWatch);
  if (card?.state === 'waiting') return;
  const t = answerWatch;
  answerWatch = null;
  attentionHandled({ ...t, remaining: attentionQueue(app.agentsByWs, app.workspaces, Date.now(), sidebar.agentTerminals()).length });
});
async function jumpTo(target, { local = false, intent = beginNavigation() } = {}) {
  if (!intent()) return false;
  if (!target) { toast(EMPTY_ATTENTION); return true; }
  if (target.hostID && target.hostID !== activeHostID()) {
    const origin = focusRef();
    await focusHost(target.hostID, { ws: target.ws, intent, valid: () => intent() && stillFocused(origin) });
    if (target.ws && !stillFocused({ hostID: target.hostID, wsID: target.ws })) return false;
  }
  if (!intent() || (target.hostID && target.hostID !== activeHostID())) return false;
  if (target.run === 'unmanaged:' + target.terminal
      || target.run?.startsWith('external:')
      || target.run?.startsWith('background:')
      || target.run?.startsWith('debate:')
      || target.tab !== undefined) {
    noteJump(target);
    overview.closeOverview();
    return focusAttention(target, attentionIO, intent);
  }
  noteJump(target);
  answerWatch = local && cardOf(target)?.state === 'waiting' ? { ws: target.ws, run: target.run, terminal: target.terminal } : null;
  overview.closeOverview();
  let card = cardOf(target);
  if (!card) { await agents.refreshWs(target.ws); card = cardOf(target); }
  if (!intent() || (target.hostID && target.hostID !== activeHostID())) return false;
  if (!card) { toast('这个 Agent 已经不在了', 'warn'); return false; }
  return openAgentCard(card, () => !intent(), intent);
}
browser.initBrowser();
code.initCode(codeEl);
files.initFileExplorer(filesPane);
agentHistory.initAgentHistoryPanel(historyPane);
initDelegatesPanel(delegatesPane);
initStatusbar(statusEl);
initLeave();
initPorts();
// The Mac shell answers with the apps installed on this Mac; the workspace and
// file path menus then offer 「在 Mac 上打开」.
initOpenInApps();
applyLayout();

// A host with no workspace must not keep a stale 「正在读取」: once the
// authoritative list read says empty or failed, settle the terminal area. This
// also runs when an offline host finally answers (N4).
function settleNoWorkspace(hostID, error = null) {
  if (activeHostID() !== hostID || app.wsId) return;
  if (document.documentElement.dataset.ready !== '1') return; // boot has its own path
  if (error) term.beginWorkspace({ state: 'unknown', message: error, retry: () => readWorkspaces({ manual: true }) });
  else showNoWorkspace();
}

async function readWorkspaces({ manual = false, background = false } = {}) {
  if (wsListLoading) return false; // one request sequence at a time
  const intent = navigationIntent();
  clearTimeout(wsListTimer); wsListTimer = 0;
  if (manual) {
    wsListCycle.reset();
    wsListPermanentStop = false;
  } else if (wsListPermanentStop) {
    return false; // passive link/online events never restart a permanent failure
  }
  wsListLoading = true;
  const my = ++wsListSeq;
  const hostID = activeHostID();
  try {
    for (;;) {
      if (my !== wsListSeq) return false;
      if (linkUnknown()) {
        sidebar.setLoadError('等待远程连接恢复…', null);
        await waitForLinkLive();
        if (my !== wsListSeq) return false;
        continue;
      }
      let shapeBad = false;
      try {
        const bound = apiFor(hostID);
        const [list, projects, projectLayout] = await Promise.all([bound.workspaces(), bound.projects(), bound.projectLayout()]);
        if (my !== wsListSeq) return false;
        if (!Array.isArray(list) || !Array.isArray(projects) || !projectLayout || !Array.isArray(projectLayout.groups) || !Array.isArray(projectLayout.pinnedWorkspaces)) { shapeBad = true; throw new Error('项目、工作区或侧栏布局格式异常'); }
        wsListCycle.reset();
        wsListPermanentStop = false;
        app.projects = stampHost(projects, hostID);
        app.workspaces = stampHost(list, hostID);
        app.projectLayout = projectLayout;
        listsRead.add(hostID);
        noteCatalog(hostID, projects, list);
        bus.emit('workspace-lists');
        // Boot/offline recovery may have opened the Agent feed on an empty list.
        agents.syncWorkspaces();
        if (document.documentElement.dataset.ready === '1' || !list.length) {
          applyLayout();
          sidebar.setLoadError(null);
        } else {
          sidebar.setLoadError(null, null, { silent: true });
        }
        // Another client may have deleted the workspace this page is on. Do
        // not keep rendering it against a server that no longer knows it.
        if (app.wsId && !list.some((w) => w.id === app.wsId)) {
          void switchWorkspace(list[0]?.id || null);
          return true;
        }
        // A manual retry after the initial workspace-list failure must also
        // enter a workspace; boot's own switchWorkspace has already run.
        if (document.documentElement.dataset.ready === '1' && !app.wsId && list.length) {
          const deepWs = hostID === pageHostID() ? new URLSearchParams(location.search).get('ws') : null;
          const last = store.get(storageSlot(LAYOUT_LAST_WS, hostID), null);
          const want = wantWs?.hostID === hostID ? wantWs : null;
          if (want) wantWs = null;
          if (!intent() || want?.intent && !want.intent()) return true;
          const pick = list.find((w) => w.id === want?.wsID) || list.find((w) => w.id === deepWs) || list.find((w) => w.id === last) || list[0];
          void switchWorkspace(pick.id, want && pick.id === want.wsID ? want.ctx : null, { intent: want?.intent || intent });
        }
        // The host answered and really has no workspace: stop showing "reading".
        if (!app.wsId && !list.length) settleNoWorkspace(hostID);
        return true;
      } catch (e) {
        if (my !== wsListSeq) return false;
        if (linkUnknown()) {
          sidebar.setLoadError('等待远程连接恢复…', null);
          await waitForLinkLive();
          if (my !== wsListSeq) return false;
          continue;
        }
        if (shapeBad) {
          wsListPermanentStop = true;
          const message = 'Argo 返回的工作区列表格式异常。已保存的布局没有改动；点「重试」。';
          sidebar.setLoadError(message, () => readWorkspaces({ manual: true }));
          settleNoWorkspace(hostID, message);
          toast(message, 'err');
          return false;
        }
        const { transient } = classifyListError(e);
        if (!transient) {
          wsListPermanentStop = true;
          const message = `无法读取工作区：${e?.message || '未知错误'}。已保存的布局没有改动；点「重试」。`;
          sidebar.setLoadError(message, () => readWorkspaces({ manual: true }));
          settleNoWorkspace(hostID, message);
          toast(message, 'err');
          return false;
        }
        const failure = wsListCycle.recordFailure();
        if (failure.exhausted) {
          wsListPermanentStop = true;
          const message = `无法读取工作区（自动重连已停止 ${failure.failures}/${failure.max}）：${e?.message || '未知错误'}。已保存的布局没有改动；点「重试」。`;
          sidebar.setLoadError(message, () => readWorkspaces({ manual: true }));
          settleNoWorkspace(hostID, message);
          if (background) toast(message, 'err');
          return false;
        }
        sidebar.setLoadError(`读取工作区失败（第 ${failure.failures} 次）：${errorLine(e)}。${Math.ceil(failure.delay / 1000)} 秒后自动重试…`, () => readWorkspaces({ manual: true }));
        if (background) {
          // Boot must not stay "not ready" while the daemon is unreachable.
          // Retry from a timer for attempts 1 and 2; the third stops above.
          wsListTimer = setTimeout(() => { wsListTimer = 0; void readWorkspaces({ background: true }); }, failure.delay);
          return false;
        }
        await new Promise((r) => setTimeout(r, failure.delay));
        continue;
      }
    }
  } finally {
    if (my === wsListSeq) wsListLoading = false; // a superseded sequence must not clear the new one's flag
  }
}

// What a page script error was recorded under (pageerrors.js): the surface in
// front, never a name or path.
function showHealthWarnings(list) {
  applyHealthRead(list);
  for (const w of freshWarnings(list)) toast(w.message, 'warn');
}
function currentView() {
  if (settings.settingsOpen()) return 'settings';
  if (paletteOpen()) return 'palette';
  const pane = term.focusedPane();
  if (pane) return `pane:${pane.kind}`;
  return app.ws ? 'workspace' : 'boot';
}

// The focused host's lists have been read at least once in this page, so what
// the page holds in app.projects / app.workspaces is the host's own and may be
// kept as its catalog when the page moves on.
const listsRead = new Set();
// The workspace the next list read of a host opens (the user picked it from
// another host's rows, or a notification named it).
let wantWs = null;
// Anything the user did since the page opened. Until then the page may still
// move to the workspace they were last in; after it, it never moves on its own.
let userMoved = false;
// A move to another host is under way: the page is briefly without a workspace and
// must not be "opened" by the idle rule below.
let moving = 0;
let moveSeq = 0; // the newest host move; an older one still waiting is abandoned
// The newest move that already ran setActiveHost. From then on its teardown,
// the workspace it opens and its final `agents.syncWorkspaces()` must finish: only
// a move that has not committed may be cancelled (R6).
let committedSeq = 0;
const cancelUncommittedMove = () => { if (moving && moveSeq > committedSeq) moveSeq++; };
// A move is superseded only while it has not committed. A committed move is
// retired by `activeHostID() !== hostID` alone; a later uncommitted move that
// is itself cancelled must not take the committed move's cleanup with it (X6).
const moveSuperseded = (seq) => seq !== moveSeq && seq !== committedSeq;
// A later real interaction owns focus, including tab/pane controls within
// one workspace. Programmatic layout/focus work does not cancel its own intent.
// Only the exact modal surface owned by that intent keeps its own interaction.
for (const ev of ['pointerdown', 'keydown']) window.addEventListener(ev, (e) => {
  if (!e.isTrusted) return;
  const owner = (typeof overlaysEl === 'undefined' || !overlaysEl || overlaysEl.childElementCount > 0)
    ? e.target?.closest?.('.backdrop')?.navigationIntent
    : null;
  if (!owner?.()) { userMoved = true; beginNavigation(); }
}, true);

// Capabilities, home directory and editor state of one host. Read when the page
// moves to the host and again when the host comes up after being down; a host
// that cannot answer keeps the capabilities its registration listed.
async function loadHostHealth(hostID) {
  try {
    const hl = await apiFor(hostID).health();
    if (activeHostID() !== hostID) return false;
    if (typeof hl?.home === 'string') app.home = hl.home;
    setCaps(hl?.capabilities); code.setEditorHealth(hl);
    return true;
  } catch {
    if (activeHostID() === hostID) setCaps(hostView(hostID)?.capabilities || []);
    return false;
  }
}

// What the user picked: a workspace of the focused host is a plain switch; one
// of another host moves the page to that host first. The host named here is the
// host the workspace belongs to; nothing is looked up by id alone.
async function openWorkspace(wsId, ctx = null, hostID = activeHostID(), opts = {}) {
  if (opts.valid && !opts.valid() || opts.intent && !opts.intent()) return false;
  opts = { ...opts, intent: opts.intent || (opts.auto ? navigationIntent() : beginNavigation()) };
  if (!opts.auto) userMoved = true;
  if (!hostID || hostID === activeHostID()) {
    // A workspace click on this host is an explicit navigation: it wins over a
    // move to another host that has not committed yet (R6).
    cancelUncommittedMove();
    return switchWorkspace(wsId, ctx, opts);
  }
  try {
    return await focusHost(hostID, { ws: wsId, ctx, ...opts });
  } catch (e) {
    // A stale row/menu/notification may name a host the directory no longer
    // has. Say what happened instead of an unhandled rejection (L6/L9).
    toast(`无法打开这台远程：${e?.message || e}`, 'err');
    return false;
  }
}

// U133 P2: the page shows one host's workspace at a time. Moving to another
// host retires everything of the host being left in this tick (its in-flight
// list loads, its single-workspace sockets, its lists) so no late response or
// event can land in the new host's view; the projects of the host being left
// stay in its catalog and the sidebar keeps listing them. A host that is down
// is still entered: its cached projects and layout show, its terminals say
// their state is unknown, and nothing is sent to another host in its place.
async function focusHost(hostID, { ws = null, ctx = null, focus = false, auto = false, valid = () => true, intent = null } = {}) {
  if (!intent) intent = (auto || (hostID === activeHostID() && !ws)) ? navigationIntent() : beginNavigation();
  if (!intent() || !valid()) return false;
  if (!auto) userMoved = true;
  if (hostID === activeHostID()) {
    // Staying on this host is an explicit navigation too: it wins over a move
    // to another host that is still waiting on the router (N5). A move that
    // already committed is not cancelled: its final layout/sidebar/agent-socket
    // work must still run (R6).
    cancelUncommittedMove();
    if (ws) await switchWorkspace(ws, ctx, { focus, intent });
    return intent();
  }
  moving++;
  try { return await moveToHost(hostID, { ws, ctx, focus, valid, intent }); } finally { moving--; }
}
async function moveToHost(hostID, { ws, ctx, focus, valid, intent }) {
  // Later moves win: an older one that is still waiting must not retire or
  // write anything after a newer one started (N5).
  const my = ++moveSeq;
  const routed = await readRouter(); // the registry may have changed since the last read
  // A notification may have validated its source on another host first;
  // the user's later workspace choice also cancels that uncommitted move.
  if (my !== moveSeq || !intent() || !valid()) return false;
  if (!routed) warnRouterProblem();
  if (hostID === activeHostID()) {
    // Another move already made this host active; the call still opens a
    // workspace it asked for.
    if (ws) await switchWorkspace(ws, ctx, { focus, intent });
    return intent();
  }
  // Refuse a host the directory does not list before tearing anything down:
  // an unknown-host move must leave the current host's view untouched.
  if (!hostDirectory().has(hostID)) setActiveHost(hostID); // throws host_unknown
  // The host to retire is the one active now, after the await — not the one
  // that was active when this click started (N5).
  const leaving = activeHostID();
  const leavingKnown = !!hostView(leaving);
  // A host removed from the shell's list has just had its page storage cleared
  // (F9); saving its layout or catalog now would write the keys back.
  if (leavingKnown && app.wsId) saveUiNow();
  if (leavingKnown && listsRead.has(leaving)) noteCatalog(leaving, app.projects, app.workspaces, { fetchedAt: catalogOf(leaving)?.fetchedAt, clearIssue: false });
  // Retire everything of the host being left while it is still the active host:
  // its terminal and browser panes come down exactly as they do on a same-host
  // workspace switch, and each browser pane sends its invisible frame naming
  // this host (H1). A late frame after the page moved could only name the wrong
  // host, and the shell would leave that host's native view on screen.
  retireEvents(leaving);
  term.retireHost(leaving);
  browser.retireHost(leaving);
  agents.retireHost(leaving);
  setActiveHost(hostID); // host_unknown for a host the registry does not list
  // Committed: from here the move owns the page (retired the old host, set the
  // new one). Later explicit focus requests on this host must not cancel its
  // teardown; only a newer move may supersede it (R6).
  committedSeq = my;
  closeMenu(); closeTabSearch(); closeDialogs(); closePalette(); closeSettingsForNavigation(); overview.closeOverview(); // what they offer was built from the host being left
  bus.emit('host', hostID);
  wsSeq++; wsListSeq++; wsListLoading = false;
  clearTimeout(wsListTimer); wsListTimer = 0;
  clearTimeout(termListRetryTimer); termListRetryTimer = 0;
  deepTerminalFocused = true; // a deep link names the page's own host's terminal
  unsubscribeFeed('watch'); watched = null;
  connectBridge(null, bridgeHandlers);
  connectUiEvents(null, uiHooks);
  const cat = catalogOf(hostID);
  Object.assign(app, { projects: cat ? [...cat.projects] : [], workspaces: cat ? [...cat.workspaces] : [], projectLayout: { groups: [], pinnedWorkspaces: [] }, wsId: null, profiles: [], home: null });
  app.ui = loadUi('-');
  app.git = new HostScopedMap();
  applyLayout();
  bus.emit('workspace');
  // The workspace the user last had on this host opens from the cache at once;
  // waiting for the whole list would show an empty terminal area for a round
  // trip (L2). Otherwise the area says it is reading, not that nothing exists.
  const cachedWs = ws || store.get(storageSlot(LAYOUT_LAST_WS, hostID), null);
  const opening = cachedWs && app.workspaces.some((w) => w.id === cachedWs) ? switchWorkspace(cachedWs, ctx, { focus, intent }) : null;
  if (!opening) showHostLoading();
  void loadCatalog(leaving); // no longer focused: its catalog is read by the catalog loop now
  const view = hostView(hostID);
  // Capabilities and the workspace open together: the editor health must not
  // delay the terminal area (L2). A host that cannot answer keeps the ones its
  // registration listed.
  const health = view?.online ? loadHostHealth(hostID) : Promise.resolve(false);
  if (!view?.online) setCaps(view?.capabilities || []);
  wantWs = ws ? { hostID, wsID: ws, ctx, intent } : null;
  const reading = readWorkspaces({ manual: true, background: !view?.online });
  // A host that is up is waited for; one that is down answers whenever it comes
  // back, and the page does not hold the caller until then.
  let loaded = true;
  if (view?.online) {
    const [, , readResult] = await Promise.all([health, opening, reading]);
    if (activeHostID() !== hostID || moveSuperseded(my)) return false; // superseded (N5/X6)
    loaded = readResult;
  } else { void health; void opening; void reading; }
  if (activeHostID() !== hostID || moveSuperseded(my)) return false;
  // The empty/unknown terminal-area state of a host without a workspace is
  // settled by readWorkspaces itself, so it also updates when an offline host
  // comes online later (N4).
  applyLayout(); sidebar.render(); // capabilities and the editor column may have changed
  agents.syncWorkspaces();
  return loaded && intent();
}
let routerWarnedAt = 0;
function warnRouterProblem() {
  if (Date.now() - routerWarnedAt < 10000) return;
  routerWarnedAt = Date.now();
  toast(`无法读取远程目录：${routerProblem() || '未知错误'}。沿用上次的宿主列表；下次切换宿主或页面重新可见时会重试。`, 'warn');
}
bus.on('focus-host', ({ hostID, wsID }) => {
  userMoved = true; // an explicit request (the menu bar, a notification)
  void openWorkspaceOrHost(hostID, wsID);
});
function openWorkspaceOrHost(hostID, wsID) {
  const run = wsID ? openWorkspace(wsID, null, hostID) : focusHost(hostID);
  return Promise.resolve(run).catch((e) => {
    // Menu bar / status menu / settings 「打开」: a stale host must say why it
    // did not open instead of an unhandled rejection (N6).
    toast(`无法打开这台远程：${e?.message || e}`, 'err');
    return false;
  });
}
bus.on('open-settings', (cat) => { void openSettingsWhenIdle(cat); });
// The shell may deliver focusHost and openSettings in one batch ("open host,
// then manage hosts"). moveToHost closes whatever settings page was built from
// the old host, so wait for that navigation to finish before opening (N11).
async function openSettingsWhenIdle(cat) {
  for (let i = 0; i < 100 && moving; i++) await new Promise((r) => setTimeout(r, 10));
  settings.openSettings(cat);
}

// Hosts changed (one connected, dropped, was paired or removed).
let activeWasOnline = null;
bus.on('hosts', () => {
  sidebar.renderSoon();
  const active = hostView(activeHostID());
  if (!active) { void focusHost(pageHostID()); return; } // the focused host was removed
  if (activeWasOnline === false && active.online) {
    // It just came back: what it can do may differ, and its lists are read again.
    void loadHostHealth(active.id).then(() => { if (hostFocused(active.id)) { applyLayout(); sidebar.render(); } });
    if (!wsListLoading) void readWorkspaces({ manual: true });
  }
  activeWasOnline = active.online;
  maybeAutoOpen();
});
// A host left the list for good: nothing on this page may keep talking to it.
// Its parked sockets, panes and auth verdict go; the remaining hosts (and the
// page, if it was the focused one) are handled by the 'hosts' listener above.
bus.on('hosts-removed', (ids) => {
  for (const id of ids) {
    if (prefetchHost === id) { prefetch.leave(); prefetch.cancel(); prefetchHost = null; }
    if (bootEarlyHost === id) closeBootEarly();
    if (bootTerminals?.hostID === id) bootTerminals = null;
    if (bootProvisional?.hostID === id) bootProvisional = null;
    agents.retireHost(id);
    term.closeHost(id);
    browser.retireHost(id);
    code.retireHost(id);
    retireEvents(id);
    closeHostSockets(id);
    forgetAuthFailure(id);
  }
  sidebar.renderSoon();
});
bus.on('hosts-auth', (hostID) => {
  sidebar.renderSoon();
  // Pairing again succeeded: the verdict for that host was cleared, so the
  // focused dev machine's terminal area is read again instead of staying on
  // 「终端状态未知，请重新配对」 until the user clicks the same workspace (R5).
  if (typeof hostID === 'string' && hostID === activeHostID() && !authFailed(hostID)
      && app.wsId && term.workspaceStatus() === 'unknown') {
    retryWorkspaceTerminals(app.wsId, { manual: true });
  }
});
bus.on('hosts-catalog', () => { sidebar.renderSoon(); maybeAutoOpen(); });

// While the user has not touched the page: open the workspace they were last in
// as soon as it can be shown, or, with nothing open, the first workspace of the
// first usable host. This is what makes a Mac with no local project still open
// into the projects of its dev machine.
const bootLast = lastWorkspaceFocus();
function maybeAutoOpen() {
  if (userMoved || moving || document.documentElement.dataset.ready !== '1') return;
  const target = startupTarget({ last: bootLast, views: hostViews(), catalogs: catalogMap(), pageHost: pageHostID() });
  if (!target) return;
  // A cached catalog can arrive while this host's workspace list is retrying.
  // Opening before its metadata exists would reconcile saved tabs against no
  // contexts. The successful list read opens it once that metadata is installed.
  if (target.hostID === activeHostID() && !app.workspaces.some((w) => w.id === target.wsID)) return;
  const restoring = !!bootLast && target.hostID === bootLast.hostID && target.wsID === bootLast.wsID && !(target.hostID === activeHostID() && target.wsID === app.wsId);
  if (app.wsId && !restoring) return;
  void openWorkspace(target.wsID, null, target.hostID, { auto: true });
}

let bootHostres = null;
const ready = (async () => {
  // Obtain the session's narrow media subresource key in parallel with startup
  // reads so initial chat/file/image subresources carry ?mk= (non-fatal offline/unauthed).
  const mediaKeyReady = !pageKey() || mediaKey()
    ? Promise.resolve(!!mediaKey())
    : linkUnknown(pageHostID())
      ? (void refreshMediaKey(), Promise.resolve(false))
      : ensureMediaKey().catch(() => false).then((ok) => {
          if (!ok && pageKey() && !mediaKey()) void refreshMediaKey();
          return ok;
        });
  // W5: a host's workspace list, the terminal list for the workspace the page
  // is about to enter and its health have no data dependency on each other, so
  // they share one round trip instead of running in series. The page's own
  // capabilities are already inline; restoring another host updates capability
  // layout asynchronously when that host's health responds.
  const params = new URLSearchParams(location.search);
  const deepWs = params.get('ws'); // a deep link names a workspace of the page's own host
  let wsListRead = null;
  const startReads = (hostID, want = null) => {
    const last = store.get(storageSlot(LAYOUT_LAST_WS, hostID), null);
    const bootWs = (hostID === pageHostID() ? deepWs : null) || want || last;
    // Prefetch only while the host's link is known live. In the Mac shell an
    // unknown state means the page is about to wait for the tunnel; a list read
    // issued now would be consumed after the wait and describe the pre-outage
    // moment (F6). Outside the shell linkUnknown() is false, so the web UI keeps
    // the extra round-trip saving.
    if (bootWs && !linkUnknown(hostID)) {
      bootTerminals = { hostID, id: bootWs, startedAt: Date.now(), promise: apiFor(hostID).terminals(bootWs) };
      bootTerminals.promise.catch(() => { /* loadTerminalList reports it */ });
      // Start the saved visible panes beside their list read, on that same host.
      bootEarlyHost = hostID;
      bootEarly = visibleTerminalIds(loadUi(bootWs, hostID))
        .map((id) => openEarly(terminalIoPath(id), client(hostID))).filter(Boolean);
    }
    wsListRead = readWorkspaces({ background: true });
    return last;
  };
  // Every host the page can show, before anything is read: the page opens on the
  // host the user was last on when its cached projects have that workspace (the
  // host may still be connecting), otherwise on the daemon that served it.
  // The daemon that served the page says whether it is the desktop router; only
  // then is the host directory read (an ordinary serve is never asked for it,
  // in the Mac shell or out of it). When the user was last on the page's own
  // host (or nowhere yet) the page opens there whatever the directory says, so
  // its reads go out together with that health (W5 for one host, as in A2).
  const pageFirst = !bootLast || bootLast.hostID === pageHostID();
  let last = pageFirst ? startReads(pageHostID()) : null;
  const pageHealth = apiFor(pageHostID()).health();
  pageHealth.catch(() => {}); // The host-bound health handler below owns failure.
  // The page's own daemon already supplied these capabilities in #loom-boot.
  // Only a page without that metadata needs the health round trip first.
  let pageCaps = boot.capabilities;
  if (!Array.isArray(pageCaps)) {
    try { pageCaps = (await pageHealth)?.capabilities; } catch { /* the status bar shows it */ }
  }
  const skipCatalog = !pageFirst ? bootLast?.hostID || null : null;
  await initHosts({ router: Array.isArray(pageCaps) && pageCaps.includes(CAP.desktopRouter), skipCatalog });
  const restore = (() => {
    const last = bootLast;
    if (!last || last.hostID === pageHostID() || !hostView(last.hostID)) return null;
    const cat = catalogOf(last.hostID);
    return cat?.workspaces.some((w) => w.id === last.wsID) ? last : null;
  })();
  if (restore) {
    setActiveHost(restore.hostID);
    const cat = catalogOf(restore.hostID);
    Object.assign(app, { projects: [...cat.projects], workspaces: [...cat.workspaces], projectLayout: { groups: [], pinnedWorkspaces: [] } });
    wantWs = { hostID: restore.hostID, wsID: restore.wsID, ctx: null };
  } else if (skipCatalog) {
    void loadCatalog(skipCatalog);
  }
  activeWasOnline = !!hostView(activeHostID())?.online;
  const bootHost = activeHostID();
  if (bootHost !== pageHostID()) setCaps(hostView(bootHost)?.capabilities || []);
  initKeepAwake({ refreshWs: agents.refreshWs, queueAgentEvent: agents.queueAgentEvent, invalidateListing: agents.invalidateAgentListing });
  // A host that is down is waited for, not blocked on: the page is ready with
  // its cached projects and fills in when the host answers.
  const bootDown = !hostView(bootHost)?.online && hostView(bootHost)?.kind === 'remote';
  const want = restore && restore.hostID === bootHost ? restore.wsID : null;
  if (!wsListRead) last = bootDown ? store.get(storageSlot(LAYOUT_LAST_WS, bootHost), null) : startReads(bootHost, want);
  if (!wsListRead) wsListRead = readWorkspaces({ background: true });
  if (restore) void loadCatalog(pageHostID()); // the page's own host is listed too
  const health = (bootHost === pageHostID() ? pageHealth : apiFor(bootHost).health()).then((hl) => {
    if (activeHostID() !== bootHost) return;
    if (typeof hl?.home === 'string') app.home = hl.home;
    if (bootHost === pageHostID() && typeof hl?.host === 'string' && hl.host) app.pageHostName = hl.host;
    setCaps(hl?.capabilities); code.setEditorHealth(hl);
    if (bootHost !== pageHostID()) {
      if (app.ws) {
        initEditorStates(app.ws);
        collapseEditorWhenNarrow(app.ui, window.innerWidth, app.editorChosen);
      }
      applyLayout();
      if (app.ws) code.show();
      sidebar.render();
    }
    // Browser recovery is shown when its pane first opens, not on every boot.
    // A persistent warning stays in the status bar as ⚠ N; the toast is
    // deduplicated for this tab session so a reload cannot repeat it (OR-012).
    const warnings = (hl?.warnings || []).filter((w) => w.component !== 'browser' && w.message);
    showHealthWarnings(warnings);
    for (const w of freshWarnings(warnings)) toast(w.message, 'warn');
  }, () => { if (activeHostID() === bootHost) setCaps(hostView(bootHost)?.capabilities || []); /* status bar shows it */ });
  if (bootHost === pageHostID() && !Array.isArray(boot.capabilities)) await health;
  await mediaKeyReady;
  const bootWs = (bootHost === pageHostID() ? deepWs : null) || want || last;
  const bootSnap = readBootSnapshot(bootWs);
  let bootOpening = null;
  if (bootWs && bootSnap && !bootDown && !linkUnknown(bootHost)) {
    let hydrated = false;
    if (!listsRead.has(bootHost) && !restore) {
      app.projects = stampHost(bootSnap.projects, bootHost);
      app.workspaces = stampHost(bootSnap.workspaces, bootHost);
      hydrated = true;
    }
    if (bootSnap.agents.length && !app.agentsByWs.has(bootWs)) {
      app.agentsByWs.set(bootWs, stampHost(bootSnap.agents.map((a) => ({ ...a, ws: bootWs })), bootHost));
      hydrated = true;
    }
    if (app.workspaces.some((w) => w.id === bootWs)) {
      const savedUi = loadUi(bootWs, bootHost);
      const snapTerms = bootSnapshotTerminals(bootSnap, savedUi);
      if (snapTerms) {
        const provisional = hydrated && !listsRead.has(bootHost);
        if (provisional) bootProvisional = { hostID: bootHost, wsId: bootWs, savedCtx: savedUi.ctx || null, terminalsReady: false };
        bootOpening = switchWorkspace(bootWs, null, { intent: navigationIntent(), bootPrefetched: snapTerms, provisional });
      } else if (hydrated) sidebar.render();
    } else if (hydrated) sidebar.render();
  }
  initDiskBanner();
  // v1.26 host resource bar: visible-only 30 s refresh, no background polling.
  // In the Mac shell the page reads its own host through the shell's
  // aggregation, which also covers every other open host (loom:native push).
  // The same push carries the Mac's local sample.
  const native = inNativeShell();
  const hostres = bootHostres = initHostres({
    load: native ? () => {
      post({ type: 'hostResources' });
      // A local-project window: its levels are its own loomd's (FT25-02).
      if (needsOwnLevels(hostResources())) {
        apiFor(pageHostID()).hostResources().then((s) => { setOwnLevels(s?.levels); bus.emit('hostres'); }, () => { /* the bar stays uncoloured */ });
      }
      return null;
    } : () => { const hostID = activeHostID(); return apiFor(hostID).hostResources().then((s) => hostFocused(hostID) ? s : null); },
    onUpdate: () => bus.emit('hostres'),
    start: false,
  });
  // After a host change the numbers shown are the old host's: read again once
  // any request already on its way (the old host's, now dropped) is done. The
  // shell answers a request with a push, so one ask is enough there.
  bus.on('host', () => (native ? hostres.refresh() : hostres.refresh().finally(() => hostres.refresh())));
  // A host that came back re-reads its numbers now instead of waiting up to
  // the visible-only 30 s tick. `link` fires only for this host's own online
  // transition; a host move fires 'hosts' before it commits, and reading there
  // would send a request for the host being left (U133).
  bus.on('link', ({ hostID } = {}) => { if (hostID && hostFocused(hostID) && hostView(hostID)?.online) void hostres.refresh(); });
  if (native) {
    window.addEventListener('loom:native', (e) => {
      if (e.detail?.type === 'hostResources') applyHostResources(e.detail);
    });
    const n = window.loomNative;
    if (n && (Array.isArray(n.hostResources) || Object.prototype.hasOwnProperty.call(n, 'localResources'))) {
      const initial = {};
      if (Array.isArray(n.hostResources)) initial.hosts = n.hostResources;
      if (Object.prototype.hasOwnProperty.call(n, 'localResources')) initial.local = n.localResources;
      applyHostResources(initial);
    }
  }
  function finishProvisionalBoot() {
    const p = bootProvisional;
    if (!p || !listsRead.has(p.hostID)) return false;
    bootProvisional = null;
    if (activeHostID() !== p.hostID || app.wsId !== p.wsId || !app.ws) return false;
    if (p.savedCtx && !userMoved && app.ui.ctx !== p.savedCtx && contextExists(app.ws, p.savedCtx)) {
      app.ui.ctx = p.savedCtx;
    }
    initEditorStates(app.ws);
    collapseEditorWhenNarrow(app.ui, window.innerWidth, app.editorChosen);
    applyLayout();
    code.show();
    if (!contextExists(app.ws, app.ui.ctx)) {
      const nextCtx = firstContext(app.ws);
      if (nextCtx) switchContext(nextCtx, { force: true, passive: true });
      else { app.ui.ctx = null; term.showContext(null); }
    } else if (app.ui.ctx) {
      const { name, sub } = contextLabel(app.ws, app.ui.ctx);
      const title = `${name}${sub ? ' · ' + sub : ''} — ${app.ws.name}`;
      setTitle(`${title} — Argo`);
      titlebar.textContent = title;
      watchContext(app.ui.ctx);
      if (p.savedCtx && !userMoved && app.ui.ctx === p.savedCtx) {
        term.showContext(app.ui.ctx);
      }
    }
    if (p.terminalsReady) term.reconcileWorkspace();
    else if (app.ui.editorTabs) saveUi();
    sidebar.render();
    return true;
  }
  bus.on('workspace-lists', finishProvisionalBoot);
  const bootCached = !!restore;
  const listsLoaded = !bootDown && !bootCached && await wsListRead;
  if (!bootCached && !listsLoaded) agents.syncWorkspaces();
  const finalizedProvisional = listsLoaded && finishProvisionalBoot();
  if (bootOpening && !finalizedProvisional && activeHostID() === bootHost && app.ws) {
    if (!contextExists(app.ws, app.ui.ctx)) {
      const nextCtx = firstContext(app.ws);
      if (nextCtx) switchContext(nextCtx, { force: true, passive: true });
      else { app.ui.ctx = null; term.showContext(null); }
    } else if (app.ui.ctx) {
      const { name, sub } = contextLabel(app.ws, app.ui.ctx);
      const title = `${name}${sub ? ' · ' + sub : ''} — ${app.ws.name}`;
      setTitle(`${title} — Argo`);
      titlebar.textContent = title;
      watchContext(app.ui.ctx);
    }
    if (listsLoaded) sidebar.render();
  }
  // v1.39: a notification link opens its workspace and focuses the Agent's
  // terminal. Without the parameters the previous workspace is restored.
  if (want) wantWs = null;
  const first = (userMoved || activeHostID() !== bootHost) && app.ws
    ? app.ws
    : app.workspaces.find((w) => w.id === (bootHost === pageHostID() ? deepWs : null))
      || app.workspaces.find((w) => w.id === want)
      || app.workspaces.find((w) => w.id === last)
      || app.workspaces[0];
  // An unreachable terminal list returns after one attempt and schedules the
  // next (D-reconnect), so boot becomes ready instead of hanging. A deep-linked
  // terminal is focused by the terminal-list success path above.
  const opening = switchWorkspace(first?.id || null, null, { intent: navigationIntent() });
  if (bootDown) void opening; else await opening;
  if (!bootDown && bootOpening) await bootOpening;
  if (bootCached) agents.syncWorkspaces();
  bootTerminals = null;
  closeBootEarly(); // the list never landed (or boot went elsewhere): nothing waits for them
  document.documentElement.dataset.ready = '1';
  // feat/custom-shortcuts: every module-level register() has run, so the
  // stored override layer can now be validated against the real command ids
  // and pushed to the Mac shell's native menu.
  applyStoredShortcuts();
  code.endBootEditorState();
  // No visible terminal to wait for: the editor needs no head start.
  if (!document.querySelector('.term-tabview:not([hidden]) .pane[data-term]')) editorBootGate.open();
  capsReady();
  // FT56-03: an off-machine race summary links ?ws=…&race=<id> to its comparison.
  const deepRace = params.get('race');
  if (deepRace) void openRaceCompare(deepRace);
  maybeAutoOpen();
})();
afterFirstTerminalPaint(() => {
  loadExtensions({
    pick: (wsId, ctx) => switchWorkspace(wsId, ctx, { focus: true }),
    notify: (msg, kind) => toast(msg, kind === 'error' ? 'err' : 'warn'),
    openRef: async (wsId, ctx) => {
      await switchWorkspace(wsId, ctx, { focus: true });
      const a = ctx && (app.agentsByWs.get(wsId) || []).find((x) => x.context === ctx && x.terminal);
      if (a) term.focusTerminal(a.terminal);
    },
  });
  apiFor(activeHostID()).timezone().catch(() => {});
  bootHostres?.start();
});
// WF-19: the once-a-day 「昨天没做完」 read waits until boot is done and the
// first screen has settled, so it never competes with the startup reads.
ready.then(() => setTimeout(() => { void checkDigestHint(); }, 5000));
bus.on('present', () => { void recheckDigestHint(); });
// UK-CK, D73: learn loomd's checkpoint switch and retention count once the
// first screen is up, so the settings page and the one-time automatic
// checkpoint prompt never work from the cached default.
ready.then(() => setTimeout(() => { checkpoints.syncCheckpointSettings().catch(() => {}); }, 1500));

// WF-19: a daily-review row opens its workspace, then the Agent's live
// terminal, else resumes its native session; a background task opens its
// read-only process pane in the current context.
bus.on('digest-open', async (t) => {
  if (!t?.id) return;
  const intent = beginNavigation();
  if (t.ws && t.ws !== app.wsId) {
    if (!app.workspaces.some((w) => w.id === t.ws)) { toast('这一行所在的工作区已经不存在了', 'warn'); return; }
    await switchWorkspace(t.ws, null, { intent });
    if (!intent() || app.wsId !== t.ws) return;
  }
  if (t.kind === 'task') {
    if (!app.ui.ctx) { toast('先选择一个上下文', 'warn'); return; }
    const key = 'transcript:' + t.id;
    if (term.allPanes().some((p) => p.key === key)) term.revealPane(key, { focus: true });
    else term.addPane({ k: 'transcript', id: t.id }, { ctx: app.ui.ctx, focus: true });
    return;
  }
  const ws = app.wsId;
  await agents.refreshWs(ws);
  if (!intent() || app.wsId !== ws) return;
  const card = app.agents.get(t.id);
  if (card?.terminal && term.focusTerminal(card.terminal, { intent })) return; // switches to its context itself
  if (!t.session) { toast('这个 Agent 的终端已关闭，也没有可续接的原生会话', 'warn'); return; }
  try {
    const r = await launchNativeSession({ id: t.session, engine: t.engine }, 'resume', ws, { intent });
    if (r !== 'stale') toast(r === 'running' ? '这个会话已在运行，已切到它的终端' : '已续接会话');
  } catch (e) { toastError('续接失败：', e); }
});

// FT126-03: an automation record acts in its own workspace: switch first.
bus.on('in-workspace', async ({ ws, then } = {}) => {
  if (ws && ws !== app.wsId) {
    if (!app.workspaces.some((w) => w.id === ws)) { toast('这条记录所在的工作区已经不存在了', 'warn'); return; }
    await switchWorkspace(ws);
    if (app.wsId !== ws) return;
  }
  await then?.();
});

// WF-20: a history row of another workspace resumes (or forks) there: switch
// first, then launch with that workspace, so the terminal never lands here.
// FT134-01/FT135-01: a toast's 「打开任务」/「切过去并启动」 for a task made
// in the background: switch there, then (if that worked) run `then`.
bus.on('open-in-workspace', async ({ hostID, ws, ctx = null, then } = {}) => {
  const intent = beginNavigation();
  if (hostID && hostID !== activeHostID()) {
    await focusHost(hostID, { ws, intent });
    if (!intent() || activeHostID() !== hostID) return;
  }
  if (!app.workspaces.some((w) => w.id === ws)) { toast('这个工作区已经不存在了', 'warn'); return; }
  const target = { hostID: hostID || activeHostID(), wsID: ws };
  await switchWorkspace(ws, ctx, { focus: true, intent });
  if (intent() && stillFocused(target)) await then?.();
});
bus.on('session-launch', async ({ hostID, session: s, mode, profile = '', autoProfile = '', newTab = false, ws = s?.ws, drop = null } = {}) => {
  if (!s?.id || !ws) return;
  const intent = beginNavigation();
  if (hostID && hostID !== activeHostID()) {
    await focusHost(hostID, { ws, intent });
    if (!intent() || activeHostID() !== hostID) return;
  }
  if (!intent()) return;
  if (!app.workspaces.some((w) => w.id === ws)) { toast('这个会话所在的工作区已经不存在了', 'warn'); return; }
  if (app.wsId !== ws) await switchWorkspace(ws, null, { intent });
  if (!intent() || app.wsId !== ws) return;
  try {
    const r = await launchNativeSession(s, mode === 'fork' ? 'fork' : 'resume', ws, { profile, ...(autoProfile ? { autoProfile } : {}), ...(newTab ? { newTab: true } : {}), ...(drop ? { drop } : {}), intent });
    if (r !== 'stale') toast(r === 'running' ? '这个会话已在运行，已切到它的终端' : mode === 'fork' ? '已从会话分叉' : '已恢复会话');
  } catch (e) { toastError(`${mode === 'fork' ? '分叉' : '恢复'}失败：`, e); }
});
// The history panel's row click: read-only transcript of a session that may
// belong to another workspace or host; move the page there first.
let sessionOpenSeq = 0;
bus.on('session-open', async ({ hostID, session: s, ws = s?.ws, ctx = s?.context, match = null, query = '' } = {}) => {
  if (!s?.id || !ws) return;
  const mine = ++sessionOpenSeq;
  if (hostID && hostID !== activeHostID()) {
    await focusHost(hostID, { ws });
    if (mine !== sessionOpenSeq || activeHostID() !== hostID) return;
  }
  if (!app.workspaces.some((w) => w.id === ws)) { toast('这个会话所在的工作区已经不存在了', 'warn'); return; }
  if (app.wsId !== ws) await switchWorkspace(ws, ctx, { focus: true });
  if (mine !== sessionOpenSeq || app.wsId !== ws || hostID && activeHostID() !== hostID) return;
  openSessionView({ ...s, ws }, { ws, ctx, match, query });
});

export const _debug = { prefetch, events: eventsInfo, app, bus, term, code, agents, sidebar, browser, checkpoints, perf, perfdiag, freezewatch, switchContext, switchWorkspace, isMac, allContexts, setCaps, hasCap, focusHost, hostApi: apiFor, hostClient: client, hostDirectory, activeHostID, hosts: { views: hostViews, refresh: readRouter, catalog: catalogOf }, bootSnapshot: { stats: bootSnapshotStats, flush: flushBootSnapshot } };
window.__loom = _debug;

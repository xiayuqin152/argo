// Settings page: opened from the sidebar or ⌘, and shown in the workspace
// content area (the sidebar stays visible). Categories on the left, the
// current category's settings on the right, and an explicit way back to the
// workspace. Editor settings still live in VS Code itself.
//
// The page owns `host` (a section#settings created by main); main.js only
// shows/hides it and listens to `settings-visibility`. Feature modules keep
// contributing groups through addSettingsSection (built once, never rebuilt
// while the page is open) and extendSettings (rebuilt through `rerender`).
// The search box and the command palette find what they render from the DOM
// (settings-search.js): a `.set-row` with its `.lbl` title and <small> notes,
// a `.set-group` with an <h3>, an aria-labelled radiogroup; `data-keywords`
// adds words a title does not say.
import { h, icon, isMac, bus, debounce } from './util.js';
import { app, saveSettings, DEFAULT_SETTINGS } from './state.js';
import { inNativeShell, shellHas, shellUpgradeToast, SHELL_CAP, post, previewNotificationSound, sendTestNotification, canOpenInApp } from './bridge.js';
import { api } from './api.js';
import { toast, dialogOpen, toastError } from './ui.js';
import { editHealRulesDialog } from './heal.js';
import { quickCommandSettings } from './quickcommands.js';
import { notifyOutSettings } from './notifyout.js';
import { isImeOwned } from './ime.js';
import { sourceOf, hostState, hostFieldVersion, restoreHostSettings, writeHost, readHost, syncHost } from './host-settings.js';
import { captureFocusTarget, restoreFocus } from './focus.js';
import { networkSettings } from './network-settings.js';
import { cookieSettingsRows, onCookieState, cookieState } from './browser-cookies.js';
import { historyRowModels, clearBrowserHistory } from './browser-history.js';
import { hostViews, hostView, multiHost } from './hosts.js';
import { activeHostID } from './host-client.js';
import { closePhoneChannel } from './phone-channel.js';
import { deviceToolsSettings } from './device-tools.js';
import { channelSettings } from './channels.js';
import { aboutSettings } from './about-settings.js';
import { tpsGatewayRow } from './tps-settings.js';
import { downloadSettingsRow, onDownloadState } from './browser-downloads.js';
import { sleepSettingsRow, onSleepState } from './browser-sleep.js';
import { lockAccessSettingsRow, onLockAccessState, lockAccessState } from './browser-lock-access.js';
import { keepAwakeRow, onKeepAwake, refreshKeepAwakeRow } from './keep-awake.js';
import { keepAwakeState } from './keep-awake-model.js';
import { phoneChannelText } from './phone-model.js';
import { normalizeFontFamily, FONT_CHOICES } from './termfont.js';
import { notifyBlocked, onNotifyAuth, onNotifyDropped, openNotificationSettings } from './notify-auth.js';
import { marks as newMarks, newDot } from './whats-new.js';
import { dataPrivacySettings } from './data-privacy.js';
import { settingItems, createSettingsSearch, firstControl } from './settings-search.js';
import { columnSelectNote } from './term-select.js';
import { toolDriftRow, refreshToolDrift } from './tool-drift.js';
import { cliEnvSettings, cliEnvFound } from './cli-env.js';
import { configTransferFooter } from './config-transfer.js';
import { NOTIFY_SOUND_OPTIONS, normalizeNotifySound, normalizeNotifyVolume } from './notify-bridge-model.js';
import { openInAppSettings } from './open-in-app.js';
import { APPEARANCE_LABELS, CHAT_WIDTHS, CHAT_SIZES } from './appearance-model.js';
import { effectiveAppearance } from './appearance.js';
import { PERFORMANCE_MODE_LABELS } from './performance-model.js';
import { termPoolMax } from './termpool.js';
import { editorLimits } from './layout-model.js';
import { SIDEBAR_STYLE_KEY, DEFAULT_SIDEBAR_STYLE, normalizeSidebarStyle } from './sidebar-model.js';
import { BROWSER_DARK_LABELS } from './browser-dark-model.js';
import { themeById } from './terminal-themes.js';
import { termThemeRow } from './term-theme-settings.js';
import { chatThemeById } from './chat-themes.js';
import { chatThemeRow } from './chat-theme-settings.js';
import { herdrCoreSettings } from './herdr-core-settings.js';

// Feature modules add groups to one category: fn() → Node (may fill itself
// in later). Built once per page open, below the category's own rows.
const sections = [];
export const addSettingsSection = (cat, fn) => { sections.push({ cat, fn }); };
addSettingsSection('notify', notifyOutSettings);
addSettingsSection('terminal', herdrCoreSettings);
// Feature modules may also add their own top-level category:
// {id, label, render(box), after?, enabled?}; `after` is the category id it follows.
export const settingsCategories = [];
// 「在 Mac 上打开」: which apps this Mac has and the user's custom ones. Only
// a Mac shell announcing `open.in.apps` offers the category; elsewhere the
// whole feature is absent.
settingsCategories.push({ id: 'openapps', label: '外部 App', enabled: canOpenInApp,
  render: (box) => { box.append(openInAppSettings()); } });
// Optional integrations add their own groups to 「内部集成」: fn({rerender}) →
// node | null (docs/api.md v1.16). The category is hidden while all are null.
const groups = [];
export const extendSettings = (fn) => { groups.push(fn); };

let hostEl = null;
let page = null;             // built DOM and its controls, null when not built
let open = false;
let prevFocus = null;
let prevFocusTarget = null;
let activeCat = 'terminal';
// A closed page built before a capability change is rebuilt before the
// palette reads it (settingCommands).
let stale = false;
let hostDirty = false;
let hostRenderFrame = 0;
let paletteRelistFrame = 0;
function cancelHostRender() {
  if (hostRenderFrame) { cancelAnimationFrame(hostRenderFrame); hostRenderFrame = 0; }
}
bus.on('caps', () => {
  if (!open) stale = true;
  else page?.invalidateIndex?.();
});
// 「正在使用」 follows the appearance actually on screen: with 「跟随系统」 the
// OS can flip it while the page is open.
let shownMode = null;
bus.on('appearance', (mode) => {
  if (!open || !page || mode === shownMode) return;
  shownMode = mode;
  page.render();
});
// External choices such as scrollback, performanceMode or an appearance with unchanged colors
// need a settings paint even when no appearance event fires.
bus.on('settings-external', ({ keys }) => {
  if (open && keys.some((key) => ['workspaceMode', 'chatFoldPrompts', 'chatTextSize', 'chatWidth', 'uiAppearance', 'performanceMode', 'termThemeDark', 'termThemeLight', 'chatThemeDark', 'chatThemeLight', 'termScrollback'].includes(key))) page?.render();
});
bus.on('performance-mode', () => { if (open) page?.render(); });
bus.on('sidebar-style', () => { if (open) page?.render(); });

let cookieListener = false;
export function initSettings(host) {
  if (!host) return false;
  hostEl = host;
  // The Mac shell answers a browser cookie change (and pushes after a reload).
  if (!cookieListener) {
    cookieListener = true;
    onCookieState(() => { if (open) page?.render(); });
    // FT16-03: macOS allowed or refused notifications while the page is open.
    onNotifyAuth(() => { if (open) page?.render(); });
    onNotifyDropped(notifyDroppedHint);
    onDownloadState(() => { if (open) page?.render(); });
    onSleepState(() => { if (open) page?.render(); });
    onLockAccessState(() => { if (open) page?.render(); });
    onKeepAwake(() => { if (open && !refreshKeepAwakeRow(hostEl)) page?.render(); });
  }
  host.classList.add('settings-host');
  host.setAttribute('aria-label', '设置');
  return true;
}

export const settingsOpen = () => open;

// FT16-03 ③: shown once (the shell sends it once until notifications are
// allowed again). A click opens 设置 › 通知; it also goes away by itself.
function notifyDroppedHint() {
  const t = toast('有 Agent 在等你，但 macOS 未允许 Argo 发通知，这条提醒没有弹出。点这里去「设置 › 通知」', 'warn', 15000);
  if (!t) return;
  t.classList.add('link');
  t.setAttribute('role', 'button');
  t.tabIndex = 0;
  t.onclick = () => { t.remove(); openSettings('notify'); };
}

export function openSettings(cat) {
  if (open) {
    if (cat) page?.show?.(cat);
    return true;
  }
  if (!hostEl) {
    const node = document.getElementById('settings');
    if (!node) return false;
    initSettings(node);
  }
  if (cat) activeCat = cat;
  restoreHostSettings();
  // Rebuild per open, like the old dialog: capability-dependent groups come and
  // go with the connection, and no page state has to survive a close.
  buildPage();
  hostEl.hidden = false;
  open = true;
  prevFocus = document.activeElement;
  prevFocusTarget = captureFocusTarget(prevFocus);
  bus.emit('settings-visibility', true);
  page.tabs.find((t) => t.id === activeCat)?.el.focus();
  // loomd owns some switches: show its real values, or say it could not
  // read them (FT154-02).
  syncHost({ fresh: true });
  return true;
}

export function closeSettings({ focus = true } = {}) {
  if (!open) return false;
  cancelHostRender();
  page?.cancelSearch?.();
  page?.resetFocus?.cancel();
  open = false;
  if (hostEl) hostEl.hidden = true;
  bus.emit('settings-visibility', false);
  if (focus) restoreFocus(prevFocus, prevFocusTarget);
  return true;
}

// ---- words and reasons the command palette adds to the page's own index (IA-01) ----
// The palette lists what the page renders (settingCommands, FT52-01). An
// entry here adds `k`, extra search words, to the item that holds `sel`
// in category `cat`; when nothing on the page holds it, a non-empty `why`
// lists the setting anyway as unavailable with that reason. `hidden` drops
// the entry. Optional modules push their own entries.
const SHELL_ONLY = () => (inNativeShell() ? '' : '只有 Mac 版 Argo 有这一项');
const agentNotifyWhy = () => (!inNativeShell() ? 'Agent 通知由 Mac 版 Argo 发出' : !shellHas(SHELL_CAP.agentNotify) ? '把这台 Mac 上的 Argo 升级到新版本才能收到 Agent 通知' : '');
const agentNotifySoundWhy = () => agentNotifyWhy() || (!shellHas(SHELL_CAP.agentNotifySound) ? '把这台 Mac 上的 Argo 升级到新版本才能设置通知声音和发送测试通知' : '');
export const SETTINGS_INDEX = [
  { cat: 'appearance', sel: '[data-key="workspaceMode"]', label: '工作模式', k: '界面 切换 会话 聊天 终端 工作模式 chat terminal' },
  { cat: 'appearance', sel: '[data-key="uiAppearance"]', label: '界面外观', k: '暗色 亮色 浅色 深色 跟随系统 主题 外观 appearance theme dark light system' },
  { cat: 'appearance', sel: '[data-key="sidebarStyle"]', label: '侧栏风格', k: '侧栏 侧边栏 sidebar persona 经典 风格 样式' },
  { cat: 'appearance', sel: '[data-key="termThemeDark"]', label: '暗色外观时的终端配色', k: '终端 配色 主题 颜色 色板 theme color scheme dracula nord solarized gruvbox tokyo catppuccin' },
  { cat: 'appearance', sel: '[data-key="termThemeLight"]', label: '亮色外观时的终端配色', k: '终端 配色 主题 颜色 色板 theme color scheme solarized github one light' },
  { cat: 'appearance', sel: '[data-key="chatWidth"]', label: '会话行宽', k: '聊天 阅读 宽度 布局 紧凑 舒适 宽屏 铺满 全屏 chat reading width wide' },
  { cat: 'appearance', sel: '[data-key="chatTextSize"]', label: '会话字号', k: '正文 阅读 聊天 文字 大小 字体 chat font size' },
  { cat: 'appearance', sel: '[data-key="chatFoldPrompts"]', label: '折叠长提问', k: '长消息 原文 长文本 聊天 阅读 展开 收起 chat fold' },
  { cat: 'appearance', sel: '[data-key="chatThemeDark"]', label: '暗色外观时的聊天配色', k: '聊天 chat ui markdown 配色 主题 颜色 加粗 蓝色 红色 代码 链接 引用 codex catppuccin rose pine tokyo night' },
  { cat: 'appearance', sel: '[data-key="chatThemeLight"]', label: '亮色外观时的聊天配色', k: '聊天 chat ui markdown 配色 主题 颜色 加粗 蓝色 红色 代码 链接 引用 codex catppuccin rose pine tokyo night' },
  { cat: 'terminal', sel: '[data-key="performanceMode"]', label: '性能模式', k: '性能 高性能 省内存 内存 回收 卸载 缓存 performance eco memory' },
  { cat: 'terminal', sel: '[data-key="termFoldEdits"]', label: '折叠终端代码改动', k: '终端 CLI Codex Claude 文件 编辑 差异 修改 补丁 diff 展开 折叠' },
  { cat: 'terminal', sel: '[data-key="termFont"]', label: '终端字号', k: '字体 字号 文字大小 font size' },
  { cat: 'terminal', sel: '[data-key="termLineHeight"]', label: '终端行距', k: '行高 line height' },
  { cat: 'terminal', sel: '[data-key="usageIndicator"]', label: '状态栏显示今日 Token', k: 'token 用量 额度 费用 成本 状态栏' },
  { cat: 'terminal', sel: '[data-key="tpsGateway"]', label: 'Token 速度：网关校准', k: 'token 速度 tps modelgw metrics 网关 校准' },
  { cat: 'terminal', sel: '#herdr-core-h', label: '终端运行时（herdr-core）', k: 'herdr-core herdr persona 终端 后端 运行时 版本 热重启 更新 socket holder' },
  { cat: 'quick', sel: '.qc-toolbar .btn', label: '常用命令', k: '快捷命令 预设 启动预设 quick command' },
  { cat: 'agent', sel: '.edit-confirm', label: 'Agent 改文件的确认', k: '确认 审批 权限 改动 编辑 diff' },
  { cat: 'agent', sel: '[data-key="workingEnterMode"]', label: '工作中按回车', k: '会话 聊天 输入 追问 排队 插话 enter queue steer' },
  { cat: 'agent', sel: '[data-key="autoManageCLI"]', label: '终端手敲 Claude / Codex 时自动托管', k: '自动托管 手敲 终端 原地 claude codex cli auto manage' },
  { cat: 'agent', sel: '#team-roles-h', label: '团队角色', k: 'team role leader lead 分工 团队' },
  { cat: 'agent', sel: '#model-tiers-h', label: '模型档位', k: 'model tier 模型 能力 额度 不限量 速度 lead ld 自动调度 worker' },
  { cat: 'agent', sel: '#team-cli-h', label: 'Agent CLI', k: 'claude codex gemini cli 连通 测连通 隐藏 手动添加' },
  { cat: 'agent', sel: '#cli-env-h', label: 'CLI 设置里的环境变量', k: 'claude codex settings.json config.toml shell_environment_policy env PATH $PATH 环境变量 找不到 命令 go 体检 doctor 修复', why: () => (cliEnvFound() ? '' : '没有发现 Claude Code、Codex 设置里未展开的 $变量；发现时这里才出现') },
  { cat: 'agent', sel: '[data-key="keepAwake"]', label: '防止 Mac 休眠', k: '保持唤醒 睡眠 电源 自动 始终 关闭 awake sleep power', why: () => (keepAwakeState() ? '' : '只有支持防休眠的 Mac 版 Argo 有这一项') },
  { cat: 'workspace', sel: '[data-key="fastForwardLocalMain"]', label: '创建时安全快进本地默认分支', k: 'git 快进 fast-forward main master 本地分支 工作区 任务 创建' },
  { cat: 'resume', sel: '[data-key="autoResume"]', label: '出错后自动续跑', k: '继续 续跑 resume 出错 错误 自动' },
  { cat: 'resume', sel: '[data-key="continuePlan"]', label: '计划没做完时自动续跑', k: '继续 续跑 计划 plan 自动' },
  { cat: 'resume', sel: '[data-key="continuePlanLimit"]', label: '每个 Agent 最多自动续跑几次', k: '续跑 次数 上限 limit' },
  { cat: 'resume', sel: '[data-key="healRules"]', label: '上游错误自愈规则', k: '自愈 heal 错误 规则 出错' },
  { cat: 'automation', sel: '[data-key="checkpointAuto"]', label: '自动创建检查点', k: 'checkpoint 检查点 快照 回滚 自动化' },
  { cat: 'automation', sel: '[data-key="crossReview"]', label: '写完自动交叉审阅', k: 'review 审阅 审查 自动化' },
  { cat: 'automation', sel: '[data-key="failureFeedback"]', label: '失败自动回传', k: 'check 失败 回传 SCM 自动化' },
  { cat: 'schedule', sel: '.sched-head .btn', label: '定时任务', k: 'cron schedule 定时 计划任务 自动化' },
  { cat: 'notify', sel: '[data-key="notifyNeedsYou"]', label: '需要你时通知（提问、出错）', k: '通知 提醒 需要你 系统通知 角标 notification', why: agentNotifyWhy },
  { cat: 'notify', sel: '[data-key="notifyDone"]', label: '完成时通知', k: '通知 提醒 完成 系统通知 notification', why: agentNotifyWhy },
  { cat: 'notify', sel: '.notify-sound-settings', label: '通知声音与音量', k: '通知 提示音 声音 音量 静音 试听 sound volume preview', why: agentNotifySoundWhy },
  { cat: 'notify', sel: '.notify-test', label: '发送测试通知', k: '通知 测试 mac 权限 系统通知 test notification', why: agentNotifySoundWhy },
  { cat: 'notify', sel: '.nw-group .btn.primary', label: '通知外发（飞书、Webhook）', k: '通知 飞书 lark webhook 机器人 推送 外发' },
  { cat: 'notify', sel: '.dg-settings', label: '每日回顾', k: '通知 日报 回顾 今日 digest 总结' },
  { cat: 'browser', sel: '[data-key="browserAutoOpen"]', label: 'Agent 使用浏览器时在它的终端旁自动打开', k: '浏览器 browser 自动打开 窗格' },
  { cat: 'browser', sel: '[data-key="browserAgentTools"]', label: '为 Agent 自动注册浏览器工具', k: '浏览器 browser 工具 mcp tools' },
  { cat: 'browser', sel: '[data-key="browserAgentTabLimit"]', label: '每个 Agent 最多开几个标签', k: '浏览器 browser 标签 数量 上限 limit tab agent 少开' },
  { cat: 'browser', sel: '[data-key="browserPreview"]', label: '会话模式使用浏览器小窗', k: '浏览器 小窗 预览 并排 分栏 browser preview' },
  { cat: 'browser', sel: '[data-key="browserLinkSwap"]', label: '终端链接打开方式对调', k: '链接 link 点击 系统浏览器' },
  { cat: 'browser', sel: '[data-key="browserDarkMode"]', label: '网页暗色', k: '浏览器 browser 网页 暗色 深色 夜间 dark mode darkreader', why: SHELL_ONLY },
  { cat: 'browser', sel: '[data-key="browserHistory"]', label: '清除这台远程在本地的浏览历史', k: '浏览器 清除 历史 history 地址栏 补全', why: SHELL_ONLY },
  { cat: 'browser', sel: '[data-key="browserCookies"]', label: '允许第三方 Cookie', k: '浏览器 cookie 登录 第三方', why: () => (cookieState() ? '' : '只有 Mac 版 Argo 的浏览器有这一项') },
  { cat: 'browser', sel: '[data-key="browserLockAccess"]', label: '锁屏或熄屏时仍允许 Agent 使用浏览器', k: '浏览器 锁屏 熄屏 休眠 授权 lock screen display sleep', why: () => (lockAccessState() ? '' : '只有支持此设置的 Mac 版 Argo 有这一项') },
  { cat: 'browser', sel: '[data-key="phoneAgentTools"]', label: '为 Agent 自动注册手机工具', k: '手机 phone android adb 工具 tools' },
  { cat: 'network', sel: '.gw-group', label: '网关：被拒来源与封禁', k: '连不上 连接 配对 封禁 解封 解除封禁 拒绝 gateway ban 手机 Mac 网关' },
  { cat: 'network', sel: '.net-h', label: '出网代理', k: '代理 proxy 网络 no_proxy 外网 下载 连接' },
];

// `quiet`: built for the command palette, never shown (settingCommands),
// so its tabs start no 「新」 mark's clock (IA-06).
function buildPage({ quiet = false } = {}) {
  const s = app.settings;
  cancelHostRender();
  page?.resetFocus?.cancel();
  page?.dispose?.();
  hostDirty = false;
  stale = false;
  shownMode = effectiveAppearance();
  hostEl.textContent = '';
  const defs = [];
  const nav = h('nav.settings-nav', { role: 'tablist', 'aria-orientation': 'vertical', 'aria-label': '设置类别' });
  const content = h('div.settings-content');

  // `own` is re-rendered on every render(); `secs` holds the feature sections
  // built once per open; `optional` hides the tab while both are empty.
  const add = (id, label, { keep = false, optional = false, localOnly = false, render } = {}) => {
    const tabId = 'settings-tab-' + id, panelId = 'settings-panel-' + id;
    const own = h('div.settings-own');
    const secs = h('div.settings-ext-sections');
    const box = h('div.settings-section-body', own, secs);
    const panel = h('section.settings-panel', { role: 'tabpanel', id: panelId, 'aria-labelledby': tabId }, box);
    panel.hidden = true;
    const tab = h('button.settings-tab', { type: 'button', role: 'tab', id: tabId, 'aria-controls': panelId, 'aria-selected': 'false', tabindex: '-1',
      dataset: { cat: id }, onclick: () => show(id) }, h('span', label), quiet ? null : newDot('set:' + id));
    const def = { id, label, keep, optional, localOnly, own, secs, box, panel, tab, render };
    defs.push(def);
    for (const { cat, fn } of sections) {
      if (cat !== id) continue;
      let node = null;
      try { node = fn(); } catch (e) { node = h('p.error-text', { role: 'alert' }, '读取设置分组失败：' + (e.message || e)); }
      if (node) secs.append(node);
    }
    return def;
  };
  const featureCats = (after) => {
    for (const cat of settingsCategories) {
      if (cat.after !== after || (cat.enabled && !cat.enabled())) continue;
      // Feature categories own their async loads, forms and refresh events.
      // An unrelated host-setting response must preserve their current draft.
      add(cat.id, cat.label, { keep: true, render: cat.render });
    }
  };

  // Categories follow what the user is looking for, not the module that owns
  // a switch (IA-03): each one says where its settings take effect.
  // 外观: the window's look and the terminal color scheme for each look.
  // The scheme pickers keep their search text while the page re-renders after
  // a pick; closing and reopening 设置 starts clean.
  const schemeUi = { dark: { query: '', scroll: 0 }, light: { query: '', scroll: 0 } };
  const chatSchemeUi = { dark: { query: '', scroll: 0 }, light: { query: '', scroll: 0 } };
  add('appearance', '外观', { localOnly: true, render: (box) => {
    const choose = () => { saveSettings(); page?.render(); };
    const mode = effectiveAppearance();
    labels.termThemeDark = '暗色外观时的终端配色';
    labels.termThemeLight = '亮色外观时的终端配色';
    labels.chatThemeDark = '暗色外观时的聊天配色';
    labels.chatThemeLight = '亮色外观时的聊天配色';
    box.append(
      h('h2.settings-h', '外观'),
      h('p.settings-desc', '为亮色和暗色外观分别设置聊天与终端配色。'),
      h('div.set-group', h('h3', '界面'),
        h('div.set-row', h('div.lbl', '工作模式', h('small', '会话适合跟进任务和阅读结果。终端适合直接操作命令行。切换时保留进程和分栏。')),
          seg('workspaceMode', [['session', '会话'], ['terminal', '终端']], '工作模式', s)),
        h('div.set-row', h('div.lbl', '界面外观', h('small', '选择跟随系统时，窗口和页面一起切换。')),
          seg('uiAppearance', [['dark', APPEARANCE_LABELS.dark], ['light', APPEARANCE_LABELS.light], ['system', APPEARANCE_LABELS.system]], '界面外观', s)),
        h('div.set-row', h('div.lbl', '侧栏风格', h('small', 'Persona 提供状态筛选和批量已读。经典布局显示 CLI 标志与模型。')),
          sidebarStyleSeg())),
      h('div.set-group', h('h3', '会话阅读'),
        h('div.set-row', h('div.lbl', '会话行宽', h('small', '正文和输入框同时调整。分屏时自动适应窗格。')),
          seg('chatWidth', CHAT_WIDTHS, '会话行宽', s)),
        h('div.set-row', h('div.lbl', '会话字号', h('small', '调整对话正文和输入框，终端字号单独设置。')),
          seg('chatTextSize', CHAT_SIZES, '会话字号', s)),
        h('div.set-row', h('div.lbl', '折叠长提问', h('small', '超过 12 行时先显示开头。查找、复制和引用仍可使用全文。')),
          sw('chatFoldPrompts', '折叠长提问', s))),
      h('div.set-group', h('h3', '聊天配色'),
        h('p.settings-desc', '独立于终端配色，专门调整聊天视图里加粗文字、行内代码、链接与引用块的颜色。悬停或按 ↑↓ 先在旁边预览，点选或按回车立即生效，Esc 取消。'),
        chatThemeRow('dark', '暗色外观时用', '默认「极简中性」，也可以随时换成蓝色、珊瑚红、暖金、Catppuccin 等多种风格', s, choose, { inUse: mode === 'dark', ui: chatSchemeUi.dark, accessibleName: '暗色外观时的聊天配色' }),
        chatThemeRow('light', '亮色外观时用', '默认「极简中性」，在亮色纸白底上保持清晰对比度', s, choose, { inUse: mode === 'light', ui: chatSchemeUi.light, accessibleName: '亮色外观时的聊天配色' })),
      h('div.set-group', h('h3', '终端配色'),
        h('p.settings-desc', '暗色和亮色外观各用一套终端配色。悬停或按 ↑↓ 先在旁边预览，点选或按回车才保存并应用到所有已打开的终端，Esc 取消。配色悬停可看来源和许可。'),
        termThemeRow('dark', '暗色外观时用', '默认「Argo 默认」与以往的终端配色完全一致', s, choose, { inUse: mode === 'dark', ui: schemeUi.dark }),
        termThemeRow('light', '亮色外观时用', '默认「Argo 默认」是它的亮色对应版', s, choose, { inUse: mode === 'light', ui: schemeUi.light })));
  } });

  // This form owns its draft, save promise and error until the page is reopened.
  // Unrelated host-setting paints must not replace it with a fresh read.
  const gatewayRow = tpsGatewayRow();
  add('terminal', '终端与显示', { render: (box) => {
    const poolCap = termPoolMax(s.performanceMode);
    const edLimits = editorLimits(s.performanceMode);
    box.append(
      h('h2.settings-h', '终端与显示'),
      h('p.settings-desc', '调整终端的文字、输入和资源使用。更改会立即应用到这台电脑。'),
      h('div.set-group', h('h3', '性能'),
        h('div.set-row', h('div.lbl', '性能模式', h('small', '高性能会保留更多窗口和终端，便于快速切换。省内存会回收空闲 10 分钟的窗口和编辑器，并限制终端缓存。')),
          seg('performanceMode', [['high', PERFORMANCE_MODE_LABELS.high], ['eco', PERFORMANCE_MODE_LABELS.eco]], '性能模式', s))),
      h('div.set-group', h('h3', '文字与回看'),
        h('div.set-row', h('div.lbl', '终端字号', h('small', '终端文字大小，默认 14')),
          num('termFont', 10, 24, '终端字号', s)),
        h('div.set-row', h('div.lbl', '字体', h('small', '多个字体名用逗号隔开，留空使用默认字体。提示符图标需要 Nerd Font。')),
          fontFamilyInput(s)),
        h('div.set-row', h('div.lbl', '终端行距', h('small', '行高倍数为 0.8–3，默认 1。SF Mono 可试试 0.9。')),
          num('termLineHeight', 0.8, 3, '终端行距（行高倍数）', s, 0.05)),
        h('div.set-row', h('div.lbl', '折叠终端代码改动', h('small', 'Codex 和 Claude 的代码改动只显示文件名和增删统计。点击展开，向上滚动或搜索时查看原文。')),
          sw('termFoldEdits', '折叠终端代码改动', s)),
        h('div.set-row', h('div.lbl', '回看行数', h('small', `每个终端保留的历史行数，包含自动换行。120 列时，5000 行约占 7 MB。当前最多缓存 ${poolCap} 个终端。`)),
          seg('termScrollback', [[5000, '5000'], [10000, '1 万'], [20000, '2 万']], '回看行数', s)),
        isMac ? h('div.set-row', h('div.lbl', 'Option 作为 Meta 键', h('small', '开启后 ⌥B、⌥F、⌥D 等发送 Meta 键（shell 里按词移动、删除）；选「左 Option」时右 Option 仍输入 ™、£ 等特殊字符')),
          seg('termOptionMeta', [['off', '关'], ['left', '左 Option'], ['both', '两侧']], 'Option 作为 Meta 键', s)) : null,
        h('div.set-row', h('div.lbl', '自动提亮看不清的文字', h('small', '文字和底色对比低于 4.5:1 时提亮文字（例如黑色字在深色底上）；关闭后完全按程序给的颜色显示')),
          sw('termMinContrast', '自动提亮看不清的文字', s))),
      h('div.set-group', h('h3', '选择与粘贴'),
        h('div.set-row', h('div.lbl', '选中后自动复制', h('small', '松开鼠标时复制所选文字。Agent 多行选区会去除界面缩进和标记。')),
          sw('termCopyOnSelect', '选中后自动复制', s)),
        h('div.set-row', h('div.lbl', '读屏模式', h('small', '让 VoiceOver 等读屏工具逐行朗读终端内容，包括持续刷新的进度。')),
          sw('termScreenReader', '读屏模式', s)),
        h('div.set-row', h('div.lbl', '多行粘贴前确认', h('small', '普通终端未启用括号粘贴时，先确认再执行多行文本。超过 1 MiB 总会确认。')),
          sw('pasteGuard', '多行粘贴前确认', s)),
        h('p.settings-desc', columnSelectNote(isMac))),
      h('div.set-group', h('h3', '状态栏'),
        h('div.set-row', h('div.lbl', '状态栏显示今日 Token', h('small', '从当前主机的 Claude 和 Codex 记录汇总。关闭后仍可在「用量统计」中查看。')),
          sw('usageIndicator', '状态栏显示今日 Token', s)),
        gatewayRow),
      h('div.set-group', h('h3', 'VS Code'),
        h('p.settings-desc', `Argo 右侧的内嵌编辑器，编辑器、快捷键、主题和插件都在它自己的设置里。编辑器标签独立于左侧终端：切换标签或工作区会保留未保存内容，关闭标签时由 VS Code 确认保存，当前模式下最多保留 ${edLimits.tabs} 个编辑器标签（同时运行最多 ${edLimits.frames} 个窗口）。`)));
  } });

  // v1.30: shell lines and Agent launch presets, global or per Project.
  add('quick', '常用命令', { keep: true, render: (box) => quickCommandSettings(box) });

  // Team roles and Agent CLI are added by team.js.
  const cliEnvGroup = cliEnvSettings();
  add('agent', 'Agent', { render: (box) => box.append(
    h('h2.settings-h', 'Agent'),
    h('p.settings-desc', '设置追问方式、终端托管、可用工具和团队角色。'),
    h('div.set-group', h('h3', '会话操作'),
      h('div.set-row', h('div.lbl', '工作中按回车', h('small', '插话会补充到当前轮次。排队会等这轮结束，已有排队消息时按顺序送达。')),
        seg('workingEnterMode', [['cli', '插话'], ['queue', '排队']], '工作中按回车', s)),
      h('div.set-row', h('div.lbl', '侧栏点击跟随', h('small', '开启后单击 Agent 就跳到对应终端。关闭时单击选中，双击或按 Enter 打开。')),
        sw('sidebarFollowOnPress', '侧栏点击跟随', s)),
      h('div.set-row.edit-confirm', h('div.lbl', 'Agent 改文件的确认', h('small', 'Claude 按自身权限模式处理改动。默认「完全自主」无需确认。需要确认时，请在终端答复。编辑器中的预览只供查看。')))),
    h('div.set-group', h('h3', '终端托管'),
      h('div.set-row', h('div.lbl', '终端手敲 Claude / Codex 时自动托管', h('small', hostScopeNote() + '保留当前环境和权限，退出后回到原 shell。脚本、管道和单次命令直接运行。可用 ARGO_NO_AUTO_MANAGE=1 或 \\claude 临时跳过。'),
        h('small.set-scope', '对已打开终端的下一条命令生效')),
        sw('autoManageCLI', '终端手敲 Claude / Codex 时自动托管', s)),
      h('div.set-row', h('div.lbl', '提示接管手动启动的会话', h('small', '识别到未托管的 Claude 或 Codex 时提醒一次。也可以点击窗格顶部的「未托管」。')),
        sw('takeoverHint', '提示接管手动启动的会话', s)),
      keepAwakeRow()),
    h('div.set-group', h('h3', '工具与搜索'),
      h('div.set-row', h('div.lbl', '为 Agent 自动注册界面工具', h('small', '允许新启动的 Claude 和 Codex 在右侧打开文件、对比改动或预览报告。输入焦点留在当前会话。')),
        sw('uiAgentTools', '为 Agent 自动注册界面工具', s)),
      h('div.set-row', h('div.lbl', '选 CLI 时提示联网搜索不可用', h('small', '如果最近几次 WebSearch 都没有执行搜索，在 CLI 旁显示提示。仍可正常启动。')),
        sw('webSearchHint', '选 CLI 时提示联网搜索不可用', s))),
    cliEnvGroup) });

  // WF-FF: what creating a task worktree may do to the repository's Git
  // state. Off by default: a fast-forward moves the user's branch and working
  // tree, which must be their explicit choice.
  add('workspace', '工作区与 Git', { render: (box) => box.append(
    h('h2.settings-h', '工作区与 Git'),
    h('p.settings-desc', '创建任务和给任务添加仓库时，对仓库的 Git 状态做什么。'),
    h('div.set-group', h('h3', '新建任务'),
      h('div.set-row', h('div.lbl', '创建时安全快进本地默认分支', h('small', '默认关。开启后，创建前获取 origin 的默认分支，只在本地分支与远端同名、主检出干净、没有本地独有提交、不在 rebase/合并/cherry-pick 中、没有活跃写入者时，把本地 main/master 快进到远端最新；任一条件不满足就跳过并说明原因，不影响创建。只在创建时执行，不做后台同步。'),
        h('small.set-scope', '由工作区所在主机执行')),
        sw('fastForwardLocalMain', '创建时安全快进本地默认分支', s)))) });

  // IA-04: every way Argo carries on after an error or a stop, with where it
  // runs. Both switches are loomd's (/api/agents/continue/settings: errors
  // and plan, FT154-01), so they also act with the window closed.
  add('resume', '出错与续跑', { render: (box) => box.append(
    h('h2.settings-h', '出错与续跑'),
    h('p.settings-desc', '设置 Agent 出错或停下后如何接着做。'),
    h('div.set-group', h('h3', '自动续跑'),
      h('div.set-row', h('div.lbl', '出错后自动续跑', h('small', '适用于托管和手动启动的 Claude / Codex。上游出错时由会话所在主机退避续跑，默认关闭。未托管会话连续最多 3 次，输入框有内容或有对话框就停止；主机休眠后恢复检查并错开投递'),
        h('small.set-scope', '由会话所在主机执行，关闭窗口后仍生效')),
        sw('autoResume', '出错后自动续跑', s)),
      h('div.set-row', h('div.lbl', '计划没做完时自动续跑', h('small', 'Agent 停下时计划还有未完成项，就发送续跑（写明还剩几步）；默认关闭，可在 Agent 自己的面板里单独开关'),
        h('small.set-scope', '由会话所在主机执行，关闭窗口后仍生效')),
        sw('continuePlan', '计划没做完时自动续跑', s)),
      h('div.set-row', h('div.lbl', '每个 Agent 最多自动续跑几次', h('small', '只用于「计划没做完时自动续跑」；计划没有进展时更早停止，有进展会重新计数，默认 3')),
        continueLimitInput(s)),
      h('p.hint', '要停掉正在看的 Agent 的自动续跑，用命令面板里的「取消自动续跑」。')),
    h('div.set-group', h('h3', '上游错误自愈'),
      h('div.set-row', h('div.lbl', '错误卡片上的自愈规则', h('small', '按 Agent 的原始错误匹配本地命令；只有你在卡片上点「执行」才运行，不会自动执行。内置示例也一样。')),
        h('button.btn.sm', { type: 'button', dataset: { key: 'healRules' }, onclick: () => editHealRulesDialog() }, '编辑规则…')))) });

  // Cross review and failure feedback are added by automation.js.
  add('automation', '自动化', { render: (box) => box.append(
    h('h2.settings-h', '自动化'),
    h('p.settings-desc', 'Argo 在后台替你做的事，由远程执行，窗口关着也生效。'),
    h('div.set-group', h('h3', '检查点'),
      h('div.set-row', h('div.lbl', '自动创建检查点', h('small', 'Agent 每次开始工作（新一轮，或回答问题后继续）前为工作区关注的所有仓库创建检查点；同一 Agent 至少间隔 2 分钟，默认关闭；对所有工作区生效')),
        sw('checkpointAuto', '自动创建检查点', s)),
      // UK-CK: the count is loomd's; until it answered this session the
      // cached number may be wrong, so the row keeps its place but stays
      // invisible instead of showing 30 and then 12.
      h('div.set-row', { style: app.checkpointSynced ? undefined : { visibility: 'hidden' }, dataset: { checkpointKeepRow: '1' } }, h('div.lbl', '每类检查点保留几个', h('small', `手动、自动（含恢复前）检查点各保留最近 ${s.checkpointKeep} 个，固定的不算在内；对所有工作区生效，1–200`)),
        checkpointKeepInput(s)),
      ...(s.checkpointAutoError ? [h('p.ck-auto-error', { role: 'status' }, '上次自动创建检查点失败：' + s.checkpointAutoError)] : []))) });
  featureCats('automation');

  add('notify', '通知', { render: (box) => {
    box.append(h('h2.settings-h', '通知'));
    // D57/N-10: outside the Mac shell there is no system notification, and
    // the page never asks for the browser permission.
    if (!inNativeShell()) {
      box.append(h('p.settings-desc', 'Agent 通知由 Mac 版 Argo 发出。'));
    } else if (!shellHas(SHELL_CAP.agentNotify)) {
      // D49/N-7: a new page with an old shell must say so, never fall back to
      // posting its own notifications.
      box.append(h('p.settings-desc', '把这台 Mac 上的 Argo 升级到新版本才能收到 Agent 通知。'));
    } else {
      // FT16-03: the switches stay what the user chose, but say they do
      // nothing while macOS refuses Argo's notifications.
      const blocked = notifyBlocked();
      const off = blocked ? '；macOS 未允许，当前不会生效' : '';
      box.append(
        h('p.settings-desc', 'Agent 需要你回答或出错时提醒你；完成通知会稍后再发，正在看的 Agent 不打扰。'),
        ...(blocked ? [h('div.notify-denied', { role: 'alert' },
          h('span', 'macOS 未允许 Argo 发通知，下面的开关当前不会生效。'),
          h('button.btn', { type: 'button', onclick: openNotificationSettings }, '打开系统设置'))] : []),
        h('div.set-group',
          h('div.set-row', h('div.lbl', '需要你时通知（提问、出错）', h('small', '通过 Mac 系统通知与 Dock 角标；CLI 意外退出也算' + off)),
            sw('notifyNeedsYou', '需要你时通知（提问、出错）', s)),
          ...(shellHas(SHELL_CAP.agentNotifySound) ? notificationSoundRows('waiting', s) : []),
          // FT79-01: a sub-switch of 「需要你时通知」, so it sits indented under it.
          h('div.set-row.set-sub', h('div.lbl', '把以问句结尾的完成也当作等你回答', h('small', 'Agent 用文字最后问你一句（以「？」结尾）时，提醒、计数、排序都按「等你回答」')),
            sw('notifyAsking', '把以问句结尾的完成也当作等你回答', s)),
          h('div.set-row', h('div.lbl', '完成时通知', h('small', 'Agent 完成时提醒；普通终端的完成信号也归这里' + off)),
            sw('notifyDone', '完成时通知', s)),
          ...(shellHas(SHELL_CAP.agentNotifySound) ? notificationSoundRows('done', s) : []),
          // FT74-02: a sub-switch of 「完成时通知」.
          h('div.set-row.set-sub', h('div.lbl', '通知里显示 Agent 最后一句话', h('small', '「完成了」第二行写它做成了什么；锁屏是否显示由 macOS 的「显示预览」决定')),
            sw('notifyReply', '通知里显示 Agent 最后一句话', s)),
          ...(shellHas(SHELL_CAP.agentNotifySound) ? [notificationTestRow()] : []),
          ...(!shellHas(SHELL_CAP.agentNotifySound) ? [h('p.settings-desc', '把这台 Mac 上的 Argo 升级到新版本，可分别设置两类通知的声音、音量并发送测试通知。')] : [])));
    }
  } });

  const browserDrift = toolDriftRow('argo_browser', { fetch: !quiet });
  const phoneDrift = toolDriftRow('argo_phone', { fetch: false });
  const phoneChannel = phoneChannelRow();
  const deviceTools = deviceToolsGroup();
  add('browser', '浏览器与手机', { render: (box) => box.append(
    h('h2.settings-h', '浏览器与手机'),
    h('p.settings-desc', 'Agent 使用浏览器和手机时的窗格与工具，以及终端链接的打开方式。'),
    h('div.set-group', h('h3', '浏览器'),
      h('div.set-row', h('div.lbl', 'Agent 使用浏览器时在它的终端旁自动打开', h('small', '复用当前会话的网页，保留输入焦点。关闭后仍可从会话标题栏打开。')),
        sw('browserAutoOpen', 'Agent 使用浏览器时在它的终端旁自动打开', s)),
      h('div.set-row', h('div.lbl', '会话模式使用浏览器小窗', h('small', '在输入框旁查看网页和最近操作，需要时再展开或接管。关闭后直接并排显示。')),
        sw('browserPreview', '会话模式使用浏览器小窗', s)),
      h('div.set-row', h('div.lbl', '为 Agent 自动注册浏览器工具', h('small', hostScopeNote() + 'Argo 启动的 Claude/Codex 可直接调用 browser_click 等工具；只对该会话生效，不改你的 Claude/Codex 配置；新启动的 Agent 生效，已在运行的列在下方，可重启并接原会话')),
        sw('browserAgentTools', '为 Agent 自动注册浏览器工具', s)),
      browserDrift,
      h('div.set-row', h('div.lbl', '每个 Agent 最多开几个标签', h('small', hostScopeNote() + 'Agent 默认在自己当前的标签里跳转，只有明确要求新开才多开一个；达到上限后改用它最久没用、且你没接管的标签，不会动你的或别的 Agent 的标签。1–20')),
        agentTabLimitInput(s)),
      h('div.set-row', h('div.lbl', '终端链接打开方式对调', h('small', s.browserLinkSwap ? `${isMac ? '⌘' : 'Ctrl'}+点击用系统浏览器，${isMac ? '⇧⌘' : 'Shift+Ctrl'}+点击用 Argo 浏览器` : `${isMac ? '⌘' : 'Ctrl'}+点击用 Argo 浏览器，${isMac ? '⇧⌘' : 'Shift+Ctrl'}+点击用系统浏览器`)),
        sw('browserLinkSwap', '终端链接打开方式对调', s)),
      h('div.set-row', h('div.lbl', '网页暗色', h('small', 'Mac 内置浏览器：用 Dark Reader 处理白底网站，已自带暗色的网站保持原样。「跟随 Argo 外观」在 Argo 是暗色时处理网页、是亮色时不处理；「始终暗色」不看 Argo 外观；「跟随网站」不处理。工具栏「页面菜单」可为当前站点设例外，切换立即生效')),
        seg('browserDarkMode', [['app', '跟随 Argo 外观（默认）'], ['dark', '始终暗色'], ['site', '跟随网站']], '网页暗色', s)),
      // The address bar's completion source. It lives only in this Mac's
      // preferences (BrowserHistorySettings), never on the dev machine.
      ...(inNativeShell() ? historySettingsRows(hostViews()) : []),
      ...cookieSettingsRows(hostViews()), downloadSettingsRow(), sleepSettingsRow(s.performanceMode), lockAccessSettingsRow()),
    h('div.set-group', h('h3', '手机'),
      h('p.settings-desc', 'Android 支持 Agent 截图、点按和输入；iOS 支持设备发现和按需截图。手机插在 Mac 上，ADB 随 App 内置；首次使用请在 Mac 能力中允许手机，iPhone 需解锁并信任 Mac。'),
      h('div.set-row', h('div.lbl', '为 Agent 自动注册手机工具', h('small', hostScopeNote() + 'Argo 启动的 Claude/Codex 可直接调用 phone_screenshot、phone_ui_tree、phone_tap 等工具；只对该会话生效，不改你的 Claude/Codex 配置；新启动的 Agent 生效，已在运行的列在下方，可重启并接原会话')),
        sw('phoneAgentTools', '为 Agent 自动注册手机工具', s)),
      phoneDrift,
      phoneChannel,
      deviceTools)) });

  // R9: managed device-bridge tools (Android adb + built-in iOS usbmux), with
  // an in-settings self-update button for the downloadable adb binary.
  function deviceToolsGroup() {
    const tools = deviceToolsSettings(hostView(activeHostID())?.name || '当前主机');
    return h('div.set-group', tools, h('h3', 'Mac 通道与监听端口'), channelSettings());
  }

  // PM-10: the channel the switch above does not close, with its own button.
  function phoneChannelRow() {
    const state = h('small', '正在读取…');
    const btn = h('button.btn.sm', { type: 'button', disabled: true, onclick: async () => {
      btn.disabled = true;
      if (await closePhoneChannel()) refresh(); else btn.disabled = false;
    } }, '关闭手机通道');
    const refresh = () => api.channels().then((r) => {
      const t = phoneChannelText(r?.channels);
      state.textContent = t.text;
      btn.disabled = !t.open;
    }, (e) => { state.textContent = `读取通道状态失败：${e?.message || e}`; btn.disabled = false; });
    refresh();
    return h('div.set-row', { dataset: { row: 'phone-channel' } }, h('div.lbl', '手机通道（adb、hdc、usbmux）', state), btn);
  }

  // The network section loads its own state from loomd and holds an unsaved
  // draft, so it renders once per page; a re-render (an async settings sync
  // landing after open) must not reset it to 「正在读取…」.
  add('network', '连接与网络', { keep: true, render: (box) => networkSettings(box) });

  // Integration groups (extendSettings) are rebuilt on every render.
  const extDef = add('integrations', '内部集成', { optional: true, render: (box) => {
    const nodes = [];
    for (const fn of groups) {
      let node = null;
      try { node = fn({ rerender: render }); } catch (e) { node = h('p.error-text', { role: 'alert' }, '读取设置分组失败：' + (e.message || e)); }
      if (node) nodes.push(node);
    }
    if (nodes.length) box.append(h('h2.settings-h', '内部集成'), h('p.settings-desc', '按能力开启的内部集成。'), ...nodes);
  } });

  // FT14-02: storage inventory, read when the panel first shows.
  add('privacy', '数据与隐私', { keep: true, render: dataPrivacySettings });

  // Feature-owned categories without a place of their own.
  featureCats(undefined);

  // About (version, docs) stays last.
  add('about', '关于', { keep: true, render: (box) => aboutSettings(box) });

  // One order for keyboard navigation, search results and the visible list.
  const sectionsByUse = [
    ['偏好设置', ['appearance', 'notify', 'shortcuts']],
    ['开发环境', ['terminal', 'quick', 'workspace', 'browser', 'openapps']],
    ['Agent 与任务', ['agent', 'resume', 'automation', 'schedule']],
    ['连接与数据', ['hosts', 'network', 'integrations', 'privacy']],
  ];
  const byID = new Map(defs.map((def) => [def.id, def]));
  defs.length = 0;
  for (const [heading, ids] of sectionsByUse) {
    const group = ids.map((id) => byID.get(id)).filter(Boolean);
    if (!group.length) continue;
    nav.append(h('div.settings-nav-heading', { 'aria-hidden': 'true' }, heading));
    for (const def of group) {
      defs.push(def);
      byID.delete(def.id);
      nav.append(def.tab);
    }
  }
  for (const def of byID.values()) {
    defs.push(def);
    nav.append(def.tab);
  }
  for (const def of defs) content.append(def.panel);

  const revealTab = () => {
    const current = nav.querySelector('[aria-selected="true"]');
    if (current && (nav.scrollWidth > nav.clientWidth || nav.scrollHeight > nav.clientHeight)) {
      current.scrollIntoView({ block: 'nearest', inline: 'nearest' });
    }
  };
  const show = (id) => {
    const def = defs.find((d) => d.id === id && !d.tab.hidden) || defs[0];
    if (activeCat !== def.id) {
      page?.resetFocus?.cancel();
      content.parentElement.scrollTop = 0;
    }
    activeCat = def.id;
    // IA-06: a category the user opened is no longer new.
    newMarks.used('set:' + def.id);
    def.tab.querySelector('.new-dot')?.remove();
    for (const d of defs) {
      const on = d === def;
      d.panel.hidden = !on;
      d.tab.setAttribute('aria-selected', on ? 'true' : 'false');
      d.tab.tabIndex = on ? 0 : -1;
    }
    if (open) {
      if (nav.contains(document.activeElement) && def.tab !== document.activeElement) def.tab.focus({ preventScroll: true });
      revealTab();
    }
    bus.emit('settings-category', activeCat);
  };

  let cmdCache = null;
  const invalidateIndex = () => { cmdCache = null; };
  const visibleTabs = () => defs.filter((d) => !d.tab.hidden).map((d) => d.tab);
  const render = ({ hostOnly = false } = {}) => {
    const claim = page?.content === content ? page.resetFocus : null;
    claim?.beforePaint();
    try {
      invalidateIndex();
      const active = document.activeElement;
      const focusKey = active && content.contains(active) ? active.dataset.key || active.id || null : null;
      const focusById = !!(active && content.contains(active) && !active.dataset.key && active.id);
      const sel = active && content.contains(active) && active.tagName === 'INPUT' && typeof active.selectionStart === 'number'
        ? { start: active.selectionStart, end: active.selectionEnd, dir: active.selectionDirection }
        : null;
      for (const d of defs) {
        if ((d.keep || (hostOnly && d.localOnly)) && d.own.childNodes.length) continue;
        d.own.textContent = '';
        d.render(d.own);
        if (d.optional) d.tab.hidden = !d.own.childNodes.length && !d.secs.childNodes.length;
      }
      if (extDef.tab.hidden && activeCat === extDef.id) show('terminal');
      // Reset buttons are created here, so restore their focus afterwards too.
      decorate(content);
      if (focusKey) {
        const again = focusById
          ? [...content.querySelectorAll('[id]')].find((x) => x.id === focusKey)
          : [...content.querySelectorAll('[data-key]')].find((x) => x.dataset.key === focusKey);
        if (again && again !== document.activeElement) {
          again.focus();
          if (sel && again.tagName === 'INPUT' && typeof again.setSelectionRange === 'function') {
            try { again.setSelectionRange(sel.start, sel.end, sel.dir); } catch { /* non-text input */ }
          }
        }
      }
      // A sync landing right after a palette reveal re-renders the row: keep
      // its flash on the new node.
      if (flash && Date.now() < flash.until) settingItems(cats()).find((it) => it.key === flash.key)?.el.classList.add('set-flash');
    } finally { claim?.afterPaint(); }
  };
  let flash = null;
  const cats = () => defs.map((d) => ({ id: d.id, label: d.label, box: d.box, tab: d.tab }));

  const narrow = !quiet && typeof matchMedia === 'function' ? matchMedia('(max-width: 720px)') : null;
  const orient = () => {
    nav.setAttribute('aria-orientation', narrow?.matches ? 'horizontal' : 'vertical');
    if (open) revealTab();
  };
  orient();
  narrow?.addEventListener('change', orient);
  nav.addEventListener('keydown', (e) => {
    const tabs = visibleTabs();
    const i = tabs.indexOf(document.activeElement);
    if (i < 0) return;
    let next = null;
    if (e.key === (narrow?.matches ? 'ArrowRight' : 'ArrowDown')) next = tabs[(i + 1) % tabs.length];
    else if (e.key === (narrow?.matches ? 'ArrowLeft' : 'ArrowUp')) next = tabs[(i - 1 + tabs.length) % tabs.length];
    else if (e.key === 'Home') next = tabs[0];
    else if (e.key === 'End') next = tabs[tabs.length - 1];
    else return;
    e.preventDefault();
    next.focus();
    show(next.dataset.cat);
  });

  const back = h('button.icon-btn.settings-back', { type: 'button', title: '返回工作区 (Esc)', 'aria-label': '返回工作区', onclick: () => closeSettings() }, icon('back'));
  // FT52-01: one query over titles, notes and keywords of every category.
  const query = h('input.settings-search', { type: 'text', role: 'searchbox', placeholder: '搜索设置', 'aria-label': '搜索设置', spellcheck: 'false', autocomplete: 'off',
    title: `搜索设置 (${isMac ? '⌘F' : 'Ctrl+Shift+F'})` });
  const status = h('p.set-search-status', { role: 'status' });
  const search = createSettingsSearch({ content, cats, show, active: () => activeCat }, status);
  const changed = h('button.settings-changed', {
    type: 'button', 'aria-pressed': 'false', title: '只看修改过的设置',
    onclick: () => {
      const words = query.value.trim().split(/\s+/).filter(Boolean);
      query.value = (words.includes('已改') ? words.filter((w) => w !== '已改') : [...words, '已改']).join(' ');
      flushSearch();
    },
  }, '已改');
  const applySearch = () => {
    changed.setAttribute('aria-pressed', String(query.value.split(/\s+/).includes('已改')));
    search.set(query.value);
  };
  const runSearch = debounce(applySearch, 60);
  const cancelSearch = () => runSearch.cancel();
  const flushSearch = () => { runSearch.cancel(); applySearch(); };
  query.addEventListener('input', (e) => {
    if (e.isComposing) return;
    if (!query.value) { flushSearch(); return; }
    runSearch();
  });
  query.addEventListener('compositionend', flushSearch);
  query.addEventListener('keydown', (e) => {
    if (isImeOwned(e)) return;
    if (e.key === 'Escape' && query.value) {
      // The first Esc clears the query; the next one leaves the page.
      e.preventDefault();
      clearSearch();
    } else if (e.key === 'Enter' && query.value.trim()) {
      e.preventDefault();
      flushSearch();
      const c = search.firstControl();
      if (c) { c.scrollIntoView({ block: 'nearest' }); c.focus(); }
    }
  });
  const clearSearch = () => { query.value = ''; flushSearch(); };
  const reveal = (key) => {
    const it = settingItems(cats()).find((x) => x.key === key);
    if (!it) return false;
    if (it.kind === 'cat') { it.el.closest('.settings-panel')?.scrollIntoView({ block: 'start' }); defs.find((d) => d.id === it.cat)?.tab.focus(); return true; }
    flash = { key, until: Date.now() + 1500 };
    it.el.scrollIntoView({ block: 'center' });
    it.el.classList.remove('set-flash');
    void it.el.offsetWidth; // restart the animation on a second reveal
    it.el.classList.add('set-flash');
    setTimeout(() => { if (flash?.key === key) settingItems(cats()).find((x) => x.key === key)?.el.classList.remove('set-flash'); }, 1600);
    firstControl(it.el)?.focus({ preventScroll: true });
    return true;
  };
  const head = h('header.settings-head', back, h('h1.settings-title', '设置'), query, changed,
    h('span.settings-sub', hostView(activeHostID())?.name || '当前主机'));
  const shell = h('div.settings-page', { role: 'region', 'aria-label': '设置' }, head,
    h('div.settings-body', nav, h('div.settings-content-wrap', status, content, configTransferFooter())));
  shell.addEventListener('keydown', (e) => {
    if (e.key !== 'Escape' || e.defaultPrevented || isImeOwned(e) || dialogOpen()) return;
    e.preventDefault();
    if (query.value) { clearSearch(); query.focus(); }
    else closeSettings();
  });
  hostEl.append(shell);

  // Modules that load first (network, team roles, CLIs) render their rows
  // after the build. While the page is closed an open command palette is
  // the one reading it: re-run its query (an input event on the palette's
  // own field) so a late row is listed without another keystroke.
  let relist = 0;
  const mo = new MutationObserver(() => {
    cmdCache = null;
    if (open || relist || !document.querySelector('.palette input')) return;
    relist = requestAnimationFrame(() => {
      relist = 0;
      const input = document.querySelector('.palette input');
      if (!open && page?.content === content && input?.value.startsWith('>')) input.dispatchEvent(new Event('input'));
    });
  });
  const dispose = () => {
    mo.disconnect();
    narrow?.removeEventListener('change', orient);
    search.dispose();
    if (relist) { cancelAnimationFrame(relist); relist = 0; }
    cancelSearch();
  };

  // tabs must expose the same order the nav renders
  page = {
    shell, nav, content, tabs: defs.map((d) => ({ id: d.id, el: d.tab })),
    render, show, cats, query, clearSearch, reveal,
    invalidateIndex, cancelSearch,
    getCmdCache: () => cmdCache,
    setCmdCache: (v) => { cmdCache = v; },
    dispose,
  };
  render();
  show(defs.find((d) => d.id === activeCat && !d.tab.hidden)?.id || 'terminal');
  mo.observe(content, { childList: true, subtree: true, attributes: true, attributeFilter: ['hidden', 'data-keywords'], characterData: true });
}

// ⌘F while the page is open (the `find` command asks first).
export function focusSettingsSearch() {
  if (!open || !page) return false;
  page.query.focus();
  page.query.select();
  return true;
}

function buildCommandIndex(p) {
  const items = settingItems(p.cats());
  const byCat = new Map();
  const matched = new Map();
  for (const it of items) {
    let list = byCat.get(it.cat);
    if (!list) { list = []; byCat.set(it.cat, list); }
    list.push(it);
    matched.set(it, []);
  }
  const unmatched = [];
  for (const e of SETTINGS_INDEX) {
    const el = p.content.querySelector(`#settings-panel-${e.cat} ${e.sel}`);
    const list = el && byCat.get(e.cat);
    const at = list ? list.findLast((it) => it.el.contains(el)) : null;
    if (at) matched.get(at).push(e);
    else unmatched.push(e);
  }
  const titleCounts = new Map();
  for (const it of items) {
    if (it.kind !== 'row') continue;
    const k = `${it.cat}\0${it.title}`;
    titleCounts.set(k, (titleCounts.get(k) || 0) + 1);
  }
  const rows = items.map((it) => {
    const entries = matched.get(it);
    const duplicate = it.kind === 'row' && (titleCounts.get(`${it.cat}\0${it.title}`) || 0) > 1;
    const rowKey = duplicate ? (it.el.querySelector('[data-key]:not(.set-reset)')?.dataset?.key || '') : '';
    const label = duplicate ? ((rowKey && labels[rowKey]) || (entries.length === 1 && entries[0].label) || it.title) : it.title;
    return {
      id: 'setting:' + it.key,
      key: it.key,
      title: '设置：' + label,
      category: it.kind === 'cat' ? '设置' : '设置 · ' + it.catLabel,
      baseKeywords: [it.desc, it.keywords].filter(Boolean).join(' '),
      switchKey: it.kind === 'row' ? (it.el.querySelector('[role="switch"][data-key]')?.dataset.key || '') : '',
      indexEntries: entries,
    };
  });
  return { indexLen: SETTINGS_INDEX.length, rows, unmatched };
}

// Command palette entries 「设置：〈标题〉」 (FT52-01), read from the page
// itself. A page that was never built, or was built before a capability
// change, is built hidden first: the same build ⌘, does, nothing shown.
export function settingCommands() {
  if (!open && (!page || stale)) {
    if (!hostEl) {
      const node = document.getElementById('settings');
      if (!node) return [];
      initSettings(node);
    }
    buildPage({ quiet: true });
  }
  if (!open && hostDirty && page) {
    hostDirty = false;
    decorate(page.content);
  }
  let cache = page.getCmdCache();
  if (!cache || cache.indexLen !== SETTINGS_INDEX.length) {
    cache = buildCommandIndex(page);
    page.setCmdCache(cache);
  }
  // The listed switch states come from loomd, not only from this page's cache.
  syncHost();
  const errors = hostState().errors;
  const out = [];
  for (const r of cache.rows) {
    let keywords = r.baseKeywords;
    if (r.indexEntries.length) {
      const extra = r.indexEntries.filter((e) => !e.hidden?.()).map((e) => e.k).filter(Boolean).join(' ');
      if (extra) keywords = keywords ? `${keywords} ${extra}` : extra;
    }
    // FT154-04: a switch of this page flips right here, with its state shown.
    const key = r.switchKey;
    if (key && key in labels) {
      const state = errors[key] ? '未能读取' : onOff(app.settings[key]);
      out.push({
        id: r.id, title: `${r.title} · ${state}`, category: r.category,
        icon: 'settings', keys: [], keywords, setting: true,
        run: () => flipFromPalette(key),
      });
    } else {
      out.push({
        id: r.id, title: r.title, category: r.category,
        icon: 'settings', keys: [], keywords, setting: true,
        run: () => revealSetting(r.key),
      });
    }
  }
  for (const e of cache.unmatched) {
    if (e.hidden?.()) continue;
    const why = e.why?.();
    if (why) out.push({ id: 'setting-off:' + e.label, title: '设置：' + e.label, category: '设置', icon: 'settings', keys: [], keywords: e.k, setting: true, why, run: () => {} });
  }
  return out;
}

// Opens the setting's category with the search cleared, scrolls the item
// into view, flashes it and focuses its first control. A module that loads
// before rendering (team roles, automation) gets up to 3 s.
export function revealSetting(key) {
  const cat = String(key).split(':')[1];
  if (!openSettings(cat)) return false;
  page.clearSearch();
  if (page.reveal(key)) return true;
  const at = page;
  const mo = new MutationObserver(() => { if (page !== at || !open || at.reveal(key)) { mo.disconnect(); clearTimeout(timer); } });
  const timer = setTimeout(() => mo.disconnect(), 3000);
  mo.observe(at.content, { childList: true, subtree: true });
  return true;
}

// ---- switches loomd owns (shared with checkpoint startup/dialogs) ----
function hostWrite(key, value, message) {
  const src = sourceOf(key);
  return writeHost(src, { [src.fields[key]]: value }, {
    onError: (err) => toastError(message, err, { kind: 'warn' }),
  }).then(() => {
    if (open && (key === 'browserAgentTools' || key === 'phoneAgentTools')) refreshToolDrift();
    return true;
  }, () => false);
}
bus.on('host-settings', (detail) => {
  if (!open) {
    hostDirty = true;
    const input = document.querySelector('.palette input');
    if (!paletteRelistFrame && input?.value.startsWith('>')) {
      paletteRelistFrame = requestAnimationFrame(() => {
        paletteRelistFrame = 0;
        const cur = document.querySelector('.palette input');
        if (!open && cur?.value.startsWith('>')) cur.dispatchEvent(new Event('input'));
      });
    }
    return;
  }
  if (detail?.batch) {
    if (!hostRenderFrame) {
      hostRenderFrame = requestAnimationFrame(() => {
        hostRenderFrame = 0;
        if (open) page?.render({ hostOnly: true });
      });
    }
    return;
  }
  cancelHostRender();
  page?.render({ hostOnly: true });
});
bus.on('host', () => {
  stale = true;
  cancelHostRender();
  if (open) { buildPage(); syncHost({ fresh: true }); }
});

// ---- changed marks, reset, unread notes (FT154-02/03) ----
const labels = {}; // key -> the label of its control
const onOff = (v) => (v ? '开' : '关');
// How a default reads in the 「已改」 mark: a switch as 开/关, a choice by its label.
const CHOICE_TEXT = { chatWidth: (v) => CHAT_WIDTHS.find(([id]) => id === v)?.[1], chatTextSize: (v) => CHAT_SIZES.find(([id]) => id === v)?.[1], workingEnterMode: (v) => v === 'queue' ? '排队' : '插话', workspaceMode: (v) => v === 'terminal' ? '终端' : '会话', uiAppearance: (v) => APPEARANCE_LABELS[v], performanceMode: (v) => PERFORMANCE_MODE_LABELS[v], browserDarkMode: (v) => BROWSER_DARK_LABELS[v], termThemeDark: (v) => themeById(v)?.name, termThemeLight: (v) => themeById(v)?.name, chatThemeDark: (v) => chatThemeById(v)?.name, chatThemeLight: (v) => chatThemeById(v)?.name };
const valueText = (v, key) => (typeof v === 'boolean' ? onOff(v) : CHOICE_TEXT[key]?.(v) ?? String(v));
const defaultOf = (key) => (sourceOf(key) ? hostState().defaults[key] : DEFAULT_SETTINGS[key]);

// Marks every row of a known setting from the current values; run after each
// render and after a change that does not re-render.
function decorate(root) {
  const s = app.settings;
  const rows = root.classList?.contains('set-row') ? [root] : root.querySelectorAll('.set-row');
  for (const row of rows) {
    const control = row.querySelector('[data-key]:not(.set-reset)');
    const key = control?.dataset.key;
    if (!key || !(key in labels)) continue;
    for (const old of row.querySelectorAll('.set-changed, .set-reset, .set-read-err')) old.remove();
    const words = (row.dataset.keywords || '').split(' ').filter((w) => w && w !== '已改');
    const lbl = row.querySelector('.lbl');
    if (hostState().errors[key]) {
      const id = 'set-read-err-' + key;
      lbl.append(h('small.set-read-err', { id }, `未能读取，显示的是缓存值：${hostState().errors[key]}`));
      control.setAttribute('aria-describedby', id);
    } else {
      control.removeAttribute('aria-describedby');
      const def = defaultOf(key);
      if (def !== undefined && s[key] !== def) {
        const text = valueText(def, key);
        lbl.insertBefore(h('span.set-changed', { role: 'img', 'aria-label': `已改，默认：${text}`, title: `默认：${text}` }), lbl.querySelector('small'));
        row.append(h('button.btn.sm.set-reset', { type: 'button', dataset: { key: 'reset:' + key }, title: `恢复为默认：${text}`, 'aria-label': `恢复默认：${labels[key]}`,
          onclick: () => resetSetting(key) }, '恢复默认'));
        words.push('已改');
      }
    }
    if (words.length) row.dataset.keywords = words.join(' ');
    else delete row.dataset.keywords;
  }
  if (page) page.invalidateIndex();
}
function decorateRow(el) {
  if (!page) return;
  decorate(el?.closest?.('.set-row') || page.content);
}

function resetSetting(key) {
  const s = app.settings, def = defaultOf(key);
  const id = activeHostID(), owner = page, category = activeCat;
  const host = hostState(id), visit = host.readVersion;
  owner.resetFocus?.cancel();
  let active = document.activeElement, cancelled = false, painting = false;
  const current = () => !cancelled && id === activeHostID() && host.readVersion === visit && open && page === owner && activeCat === category && !dialogOpen();
  const cancel = () => {
    cancelled = true;
    document.removeEventListener('focusin', moved, true);
    document.removeEventListener('focusout', moved, true);
    if (owner.resetFocus === claim) owner.resetFocus = null;
  };
  const validate = () => { if (!current() || document.activeElement !== active) cancel(); };
  const focusKey = (node) => node?.dataset.key || node?.id;
  const moved = (event) => {
    // A render may restore the same logical control on a replacement node.
    // Other focusin events are newer intent, even when caused during paint.
    if (painting && (event.type === 'focusout' || focusKey(active) && owner.content.contains(event.target) && focusKey(event.target) === focusKey(active))) return;
    cancel();
  };
  const claim = {
    cancel,
    beforePaint: () => { validate(); painting = true; },
    afterPaint: () => { painting = false; if (!cancelled) active = document.activeElement; },
  };
  owner.resetFocus = claim;
  document.addEventListener('focusin', moved, true);
  document.addEventListener('focusout', moved, true);
  // Only our own paint can transfer this focus claim across removed nodes.
  // A body fallback or a disconnected node alone never establishes ownership.
  const focus = () => {
    validate();
    if (current()) focusSettingControl(owner.content, key);
  };
  const restore = (saving) => saving.then(focus).finally(cancel);
  if (typeof def === 'boolean') { restore(setSwitch(key, def)); return; }
  if (key === 'continuePlanLimit') { restore(setPlanLimit(def)); return; }
  if (key === 'browserAgentTabLimit') { restore(setAgentTabLimit(def)); return; }
  if (key === 'checkpointKeep') { restore(setCheckpointKeep(def)); return; }
  s[key] = def;
  saveSettings();
  page?.render();
  try { focus(); } finally { cancel(); }
}

// ---- small controls (shared by the built-in categories) ----
const pick = (root) => [...root.querySelectorAll('[data-key]')];
function focusSettingControl(root, key) {
  const el = pick(root).find((x) => x.dataset.key === key);
  if (!el) return;
  const role = el.getAttribute?.('role');
  const nativeFocusable = el.tagName === 'BUTTON' || el.tagName === 'INPUT' || el.tagName === 'SELECT' || el.tagName === 'TEXTAREA' || el.tagName === 'A';
  if (role === 'radiogroup' || role === 'group' || (!nativeFocusable && !el.hasAttribute?.('tabindex'))) {
    const kids = pick(el).filter((x) => x !== el);
    const active = kids.find((x) => x.getAttribute?.('aria-checked') === 'true' || x.getAttribute?.('aria-pressed') === 'true')
      || kids.find((x) => x.getAttribute?.('tabindex') === '0')
      || kids[0];
    if (active) { active.focus(); return; }
    const row = el.closest?.('.set-row');
    const fallback = row?.querySelector?.('input, button:not(.set-reset), select, textarea');
    if (fallback) { fallback.focus(); return; }
  }
  el.focus();
}
function setPlanLimit(v) {
  return hostWrite('continuePlanLimit', v, '没有保存自动续跑次数：');
}
// These limits are enforced by loomd, through the same host-owned save path.
function setAgentTabLimit(v) {
  return hostWrite('browserAgentTabLimit', v, '没有保存 Agent 标签上限：');
}
function agentTabLimitInput(s) {
  labels.browserAgentTabLimit = '每个 Agent 最多开几个标签';
  return h('input.num', { type: 'number', min: '1', max: '20', step: '1', value: s.browserAgentTabLimit, 'aria-label': '每个 Agent 最多开几个标签', dataset: { key: 'browserAgentTabLimit' },
    onchange: (e) => {
      const hasNum = Number.isFinite(e.target.valueAsNumber);
      const v = Math.max(1, Math.min(20, hasNum ? Math.round(e.target.valueAsNumber) : s.browserAgentTabLimit));
      e.target.value = v;
      if (v !== s.browserAgentTabLimit || (hostState().errors.browserAgentTabLimit && hasNum)) setAgentTabLimit(v);
    } });
}
function continueLimitInput(s) {
  labels.continuePlanLimit = '每个 Agent 最多自动续跑几次';
  return h('input.num', { type: 'number', min: '1', max: String(10), step: '1', value: s.continuePlanLimit, 'aria-label': '每个 Agent 最多自动续跑几次', dataset: { key: 'continuePlanLimit' },
    onchange: (e) => {
      const v = Math.max(1, Math.min(10, Number.isFinite(e.target.valueAsNumber) ? e.target.valueAsNumber : s.continuePlanLimit));
      e.target.value = v;
      setPlanLimit(v);
    } });
}
// The retention count is loomd's (it prunes at creation): save it there and
// show the server's value, reverting on failure.
function setCheckpointKeep(v) {
  return hostWrite('checkpointKeep', v, '没有保存检查点保留数量：');
}
function checkpointKeepInput(s) {
  labels.checkpointKeep = '每类检查点保留几个';
  return h('input.num', { type: 'number', min: '1', max: '200', step: '1', value: s.checkpointKeep, 'aria-label': '每类检查点保留几个', dataset: { checkpointKeep: '1', key: 'checkpointKeep' },
    onchange: (e) => {
      const hasNum = Number.isFinite(e.target.valueAsNumber);
      const v = Math.max(1, Math.min(200, hasNum ? Math.round(e.target.valueAsNumber) : s.checkpointKeep));
      e.target.value = v;
      if (v !== s.checkpointKeep || (hostState().errors.checkpointKeep && hasNum)) setCheckpointKeep(v);
    } });
}
function num(key, min, max, label, s, step = 1) {
  labels[key] = label;
  return h('input.num', { type: 'number', min, max, step, value: s[key], 'aria-label': label, dataset: { key },
    onchange: (e) => {
      const raw = Math.max(min, Math.min(max, Number.isFinite(e.target.valueAsNumber) ? e.target.valueAsNumber : s[key]));
      const v = step < 1 ? Math.round(raw * 100) / 100 : raw;
      s[key] = v; e.target.value = v; saveSettings();
      decorateRow(e.target);
    } });
}
// A switch kept by the focused host's loomd (Agent tools): with several hosts
// the hint says which one it changes (review_bmerge L5).
const hostScopeNote = () => (multiHost() ? `只作用于当前主机「${hostView(activeHostID())?.name || '当前主机'}」。` : '');

// One 「浏览历史」 row per host (browser-history.js has the model).
function historySettingsRows(views) {
  return historyRowModels(views).map((m) => h('div.set-row', h('div.lbl', m.label, h('small', '地址栏补全使用；只保存在这台 Mac，每台远程最多 1000 条，不上传远程')),
    h('button.btn.sm', { type: 'button', dataset: { key: 'browserHistory', host: m.hostID }, 'aria-disabled': shellHas(SHELL_CAP.browserHistory) ? 'false' : 'true',
      title: shellHas(SHELL_CAP.browserHistory) ? '' : shellUpgradeToast('清除浏览历史'),
      onclick: () => {
        // An old shell ignores `browserHistory`; the button used to do
        // nothing at all (S-2). Say what is missing instead.
        if (!shellHas(SHELL_CAP.browserHistory)) { toast(shellUpgradeToast('清除浏览历史'), 'warn'); return; }
        // The shell asks for a native confirmation before removing anything.
        clearBrowserHistory(m.hostID);
      } }, m.button)));
}

// FT18-02: a font-family list with the usual choices offered; text that is
// not one is refused and the field shows the saved value again.
function fontFamilyInput(s) {
  labels.termFontFamily = '终端字体';
  const list = h('datalist', { id: 'set-term-fonts' }, FONT_CHOICES.map((f) => h('option', { value: f })));
  const input = h('input.text', { type: 'text', value: s.termFontFamily || '', placeholder: '默认（SF Mono、Menlo…）', list: 'set-term-fonts', spellcheck: 'false',
    'aria-label': '终端字体', dataset: { key: 'termFontFamily' },
    onchange: (e) => {
      const v = normalizeFontFamily(e.target.value);
      if (v === null) { toast('这不是字体名列表（不能含 ; { } < > 或控制字符，最长 200 字）', 'warn'); e.target.value = s.termFontFamily || ''; return; }
      s.termFontFamily = v; e.target.value = v; saveSettings();
      decorateRow(e.target);
    } });
  return h('span.set-font', input, list);
}
function readSidebarStyleSetting() {
  try {
    return normalizeSidebarStyle(typeof localStorage !== 'undefined' ? localStorage.getItem(SIDEBAR_STYLE_KEY) : null);
  } catch { return DEFAULT_SIDEBAR_STYLE; }
}
function writeSidebarStyleSetting(next) {
  const value = normalizeSidebarStyle(next);
  try { if (typeof localStorage !== 'undefined') localStorage.setItem(SIDEBAR_STYLE_KEY, value); } catch {}
  bus.emit('sidebar-style-request', value);
  page?.render();
}
function sidebarStyleSeg() {
  const cur = readSidebarStyleSetting();
  return h('div.seg', { role: 'group', 'aria-label': '侧栏风格', dataset: { key: 'sidebarStyle' } },
    [['persona', 'Persona（默认）'], ['classic', '经典']].map(([v, text]) =>
      h('button', { type: 'button', 'aria-pressed': cur === v ? 'true' : 'false', dataset: { key: 'sidebarStyle:' + v },
        onclick: () => writeSidebarStyleSetting(v) }, text)));
}
function seg(key, opts, label, s) {
  labels[key] = label;
  // The group carries the key so FT154-03 marks a value other than the default.
  const box = h('div.seg', { role: 'group', 'aria-label': label, dataset: { key } }, opts.map(([v, text, title]) =>
    h('button', { type: 'button', title, 'aria-pressed': s[key] === v ? 'true' : 'false', dataset: { key: key + ':' + v },
      onclick: () => { s[key] = v; saveSettings(); page?.render(); } }, text)));
  return box;
}
function notificationSoundRows(kind, s) {
  const waiting = kind === 'waiting';
  const prefix = waiting ? 'notifyNeedsYou' : 'notifyDone';
  const category = waiting ? '等你回答' : '已完成';
  const soundKey = prefix + 'Sound', volumeKey = prefix + 'Volume';
  const fallback = waiting ? 'default' : 'none';
  const sound = normalizeNotifySound(s[soundKey], fallback);
  const volume = normalizeNotifyVolume(s[volumeKey]);
  labels[soundKey] = `${category}的提示音`;
  labels[volumeKey] = `${category}的音量`;
  const select = h('select.text.notify-sound-select', { 'aria-label': `${category}的提示音`, dataset: { key: soundKey },
    onchange: (e) => {
      if (!NOTIFY_SOUND_OPTIONS.some(([id]) => id === e.target.value)) return;
      s[soundKey] = e.target.value;
      saveSettings();
      page?.render();
    } },
    NOTIFY_SOUND_OPTIONS.map(([id, text]) => h('option', { value: id }, text)));
  select.value = sound;
  const custom = sound !== 'default' && sound !== 'none';
  const preview = h('button.btn.sm.notify-preview', { type: 'button', disabled: !custom,
    title: sound === 'default' ? '系统默认提示音由 macOS 管理，请用下面的测试通知试听' : sound === 'none' ? '已选择静音' : `试听${category}提示音`,
    onclick: () => { if (!previewNotificationSound(kind)) toast(shellUpgradeToast('通知试听'), 'warn'); } }, '试听');
  const output = h('output.notify-volume-value', { 'aria-live': 'off' }, `${volume}%`);
  const range = h('input.notify-volume', { type: 'range', min: '0', max: '100', step: '5', value: String(volume),
    'aria-label': `${category}的音量`, 'aria-valuetext': `${volume}%`, disabled: !custom, dataset: { key: volumeKey },
    oninput: (e) => { output.value = `${e.target.value}%`; e.target.setAttribute('aria-valuetext', `${e.target.value}%`); },
    onchange: (e) => {
      const next = Math.max(0, Math.min(100, Math.round(e.target.valueAsNumber / 5) * 5));
      s[volumeKey] = Number.isFinite(next) ? next : volume;
      e.target.value = String(s[volumeKey]);
      output.value = `${s[volumeKey]}%`;
      saveSettings();
      decorateRow(e.target);
    } });
  return [
    h('div.set-row.set-sub.notify-sound-settings', h('div.lbl', '提示音', h('small', `${category}通知使用 macOS 内置声音；选择静音只关闭声音，保留系统通知`)), select, preview),
    h('div.set-row.set-sub.notify-volume-row', h('div.lbl', '音量', h('small', custom ? '只调整这类通知的提示音，不改 Mac 的系统音量' : '系统默认提示音的音量由 macOS 管理；静音时没有可调整的音量')), range, output),
  ];
}

function notificationTestRow() {
  const kind = h('select.text.notify-test-kind', { 'aria-label': '测试通知类型' },
    h('option', { value: 'waiting' }, '等你回答'), h('option', { value: 'done' }, '已完成'));
  return h('div.set-row.notify-test', h('div.lbl', '发送测试通知', h('small', '走真实 Mac 系统通知与权限链路，不受 Agent 通知开关和“正在看的不打扰”影响；系统未允许时打开现有权限设置')), kind,
    h('button.btn.sm', { type: 'button', dataset: { action: 'notify-test' }, onclick: () => {
      if (notifyBlocked()) {
        openNotificationSettings();
        return;
      }
      if (sendTestNotification(kind.value)) toast('测试通知已交给 Mac 系统通知链路；首次使用请在系统弹窗中允许通知');
      else toast(shellUpgradeToast('测试通知'), 'warn');
    } }, '发送测试通知'));
}
function sw(key, label, s) {
  labels[key] = label;
  // A host value that could not be read is shown as its cached position but
  // undetermined; a click reads again first (FT154-02).
  const unread = !!hostState().errors[key];
  return h('div.switch', { role: 'switch', tabindex: '0', 'aria-checked': unread ? 'mixed' : s[key] ? 'true' : 'false', 'aria-label': label,
    dataset: { key, ...(unread ? { cached: s[key] ? 'on' : 'off' } : {}) },
    onclick: () => clickSwitch(key), onkeydown: (e) => { if (e.key === ' ' || e.key === 'Enter') { e.preventDefault(); clickSwitch(key); } } }, h('span.knob'));
}
function clickSwitch(key) {
  if (!hostState().errors[key]) { toggle(key, app.settings); return; }
  // The user flipped what they saw: aim at the other side of the cached value.
  const target = !app.settings[key];
  setSwitch(key, target, { reread: true }).then((r) => {
    if (r.status === 'same') toast(`「${labels[key]}」在这台主机上已经是${onOff(target)}`);
  });
}

// Sets a switch to target the way a click does. reread asks loomd first
// (the shown value may be stale): when the host already holds target there
// is nothing to write. The result carries the field version owned by this
// operation, captured before waiting for its PUT. expectedVersion retires a
// palette operation if a later edit happened while its GET was pending.
async function setSwitch(key, target, { reread = false, expectedVersion } = {}) {
  const src = sourceOf(key), id = activeHostID(), host = hostState(id), version = host.readVersion;
  let read = true;
  if (src && reread) {
    read = await readHost(src, id).then(() => true, () => false);
    if (id !== activeHostID() || host.readVersion !== version) return { status: 'unread' };
  }
  if (expectedVersion !== undefined && hostFieldVersion(key, id) !== expectedVersion) return { status: 'stale' };
  if (!read) {
    toast(`还是没能读到「${labels[key]}」的当前值，没有修改：${host.errors[key]}`, 'warn');
    return { status: 'unread' };
  }
  if (app.settings[key] === target) return { status: 'same', version: hostFieldVersion(key, id) };
  const wrote = toggle(key, app.settings), fieldVersion = hostFieldVersion(key, id);
  return { status: await wrote ? 'set' : 'failed', version: fieldVersion };
}

// FT154-04: the palette flips a switch without opening the page, after
// reading a host value again; the toast undoes it while nothing changed it
// since.
async function flipFromPalette(key) {
  const id = activeHostID(), host = hostState(id), version = host.readVersion;
  const from = app.settings[key], target = !from, label = labels[key];
  const r = await setSwitch(key, target, { reread: !!sourceOf(key), expectedVersion: hostFieldVersion(key, id) });
  if (id !== activeHostID() || host.readVersion !== version || hostFieldVersion(key, id) !== r.version || app.settings[key] !== target) return;
  if (r.status === 'same') toast(`「${label}」已经是${onOff(target)}`);
  if (r.status !== 'set') return;
  toast(`已${target ? '打开' : '关闭'}「${label}」`, '', { action: { label: '撤销', run: async () => {
    if (id !== activeHostID() || host.readVersion !== version) return;
    if (hostFieldVersion(key, id) !== r.version || app.settings[key] !== target) { toast(`「${label}」之后又改过，没有撤销`, 'warn'); return; }
    const back = await setSwitch(key, from, { reread: !!sourceOf(key), expectedVersion: r.version });
    if (id !== activeHostID() || host.readVersion !== version || hostFieldVersion(key, id) !== back.version) return;
    if (back.status === 'same') toast(`「${label}」已经是${onOff(from)}`);
    if (back.status === 'set') toast(`已${from ? '打开' : '关闭'}「${label}」`);
  } } });
}

// Flips a switch; a host one is written to loomd and flipped back when the
// write fails. Resolves false on that failure.
function toggle(key, s) {
  const src = sourceOf(key);
  let wrote;
  if (src) wrote = hostWrite(key, !s[key], `没有保存「${labels[key]}」：`);
  else {
    s[key] = !s[key];
    saveSettings();
    if (open) page?.render();
    else hostDirty = true;
    wrote = Promise.resolve(true);
  }
  if (open) pick(page?.content || document).find((x) => x.dataset.key === key)?.focus();
  return wrote;
}

// Command palette metadata kept beside the registry (IA-01/IA-02, pure,
// node-testable). Titles stay with each register() call: they are the one
// name a command has on every surface (the Mac menu is checked against them
// in shortcut-conflicts.test.mjs). Here are only
//   KEYWORDS — extra words `>` also matches (synonyms, English, what users
//              type: 「通知」「token」), lower ranked than a title hit;
//   WHY      — the one line the palette shows for a command that cannot run
//              right now (string, or fn → string).
// Optional modules put `keywords` / `why` on their own register() defs
// instead; those win over these tables.
// Every id here must be a registered page command (command-meta.test.mjs).
import { fuzzy } from './fuzzy.js';
import { PINYIN } from './pinyin-table.js';

const PICK_CONTEXT = '先在侧栏选一个仓库或任务';
const OPEN_WORKSPACE = '先打开一个工作区';
const FOCUS_TERMINAL = '先点一下要操作的终端';
const FOCUS_BROWSER = '先点一下浏览器窗格（需要 Mac 版 Argo）';
const FOCUS_AGENT = '先点一下 Agent 的终端';
const NEED_BLOCKS = '当前终端还没有识别出命令（需要 shell 集成）';
const PICK_TASK = '先在侧栏选中一个任务';
const WEB_PAGE = '需要 Mac 版 Argo，并在浏览器窗格里打开一个网页';
const PICK_GIT = '先在侧栏选一个 git 仓库或任务（需要编辑器）';

export const KEYWORDS = {
  switchContext: '切换 跳转 仓库 任务 分支 上下文 repo branch',
  previousContext: '上一个 返回 来回 切换 最近 back last',
  commandPalette: '命令 全部命令 command',
  newTerminal: '终端 terminal shell',
  newAgent: 'agent claude codex gemini 启动',
  newLeader: '团队 team leader lead 分工 启动 agent',
  agentsPanel: '会话 团队 agent 详情 抽屉',
  overview: '所有工作区 全部 agent 总览',
  sessionLibrary: '历史 会话 恢复 resume 继续',
  sessionBodySearch: '历史 会话 搜索 正文',
  activeSessions: '会话 后台 运行中 活动 附加',
  usageStats: 'token 用量 额度 费用 成本 统计',
  dailyDigest: '日报 回顾 今日 总结 digest',
  settingsPanel: '打开设置 偏好设置 选项 preferences settings',
  perfDiag: '卡顿 性能 慢 perf 诊断',
  scheduledTasks: 'cron 定时 计划任务 自动化',
  quickCommands: '常用 快捷 预设 quick',
  broadcastInput: '广播 同时输入 多个终端',
  macChannels: '通道 设备桥 mac',
  openPorts: '端口 port 转发 预览',
  checkpointCreate: '检查点 快照 checkpoint',
  checkpointList: '检查点 快照 回滚 恢复 checkpoint',
  manageWorktrees: 'worktree 工作树',
  newTask: '任务 task 分支 worktree',
  taskAddRepo: '任务 仓库 添加 repo',
  retireTask: '任务 删除 退役 归档',
  raceStart: '同题 对比 比较 race 多个 agent',
  forkAgent: '分叉 fork 复制 会话',
  toggleSidebar: '侧栏 sidebar',
  toggleCode: '编辑器 vscode code',
  reopenClosedTerminal: '最近关闭 恢复 终端',
  recentlyClosed: '最近关闭 恢复 终端',
  cancelAutoContinue: '续跑 停止 取消 自动',
  agentComposer: '多行 输入框 composer',
  agentQueue: '排队 队列 消息',
};

export const WHY = {
  switchContext: OPEN_WORKSPACE,
  nextWorkspace: OPEN_WORKSPACE,
  previousContext: '还没有去过别的上下文',
  prevWorkspace: OPEN_WORKSPACE,
  toggleCode: OPEN_WORKSPACE,
  workspaceFiles: OPEN_WORKSPACE,
  taskHistory: OPEN_WORKSPACE,
  findWorkspaceFile: PICK_CONTEXT,
  quickOpen: PICK_CONTEXT,
  toggleCodeFocus: OPEN_WORKSPACE,
  focusCode: OPEN_WORKSPACE,
  reloadCode: OPEN_WORKSPACE,
  focusTerminal: PICK_CONTEXT,
  focusLastTerminal: OPEN_WORKSPACE,
  focusTabs: '当前没有显示终端标签栏',
  focusStatusbar: '状态栏现在没有可聚焦的按钮',
  renameTerminal: FOCUS_TERMINAL,
  focusTab1: PICK_CONTEXT,
  newTerminal: PICK_CONTEXT,
  newSession: PICK_CONTEXT,
  newAgent: PICK_CONTEXT,
  newLeader: PICK_CONTEXT,
  splitTerminal: PICK_CONTEXT,
  splitTerminalDown: PICK_CONTEXT,
  // MAC-08 tab and pane keys.
  nextTab: PICK_CONTEXT,
  prevTab: PICK_CONTEXT,
  focusPaneLeft: PICK_CONTEXT,
  focusPaneRight: PICK_CONTEXT,
  focusPaneUp: PICK_CONTEXT,
  focusPaneDown: PICK_CONTEXT,
  closeTab: PICK_CONTEXT,
  sessionLibrary: PICK_CONTEXT,
  sessionBodySearch: PICK_CONTEXT,
  activeSessions: OPEN_WORKSPACE,
  newTask: '这个工作区还没有 git 仓库：先在工作区菜单里「添加关注仓库…」',
  taskAddRepo: PICK_TASK,
  retireTask: PICK_TASK,
  newBrowser: PICK_CONTEXT,
  browserZoomIn: FOCUS_BROWSER,
  browserZoomOut: FOCUS_BROWSER,
  browserZoomReset: FOCUS_BROWSER,
  browserFocusAddress: FOCUS_BROWSER,
  browserReload: FOCUS_BROWSER,
  browserHardReload: FOCUS_BROWSER,
  browserBack: FOCUS_BROWSER,
  browserForward: FOCUS_BROWSER,
  browserFindNext: '先在网页里打开查找栏',
  browserFindPrevious: '先在网页里打开查找栏',
  browserDemo: WEB_PAGE,
  browserInspect: WEB_PAGE,
  browserQuoteSelection: WEB_PAGE,
  togglePresentation: '需要 Mac 版 Argo（新版）',
  browserPickElement: WEB_PAGE,
  browserShowAgent: OPEN_WORKSPACE,
  broadcastInput: '当前标签里至少要有两个终端',
  stopBroadcast: '现在没有在广播输入',
  focusAgentRail: '当前终端没有可定位的 Agent 消息',
  reopenClosedTerminal: OPEN_WORKSPACE,
  recentlyClosed: OPEN_WORKSPACE,
  copyTerminalOutput: FOCUS_TERMINAL,
  saveTerminalOutput: FOCUS_TERMINAL,
  terminalSearch: FOCUS_TERMINAL,
  search: OPEN_WORKSPACE,
  equalizePanes: PICK_CONTEXT,
  unsplitPane: '当前标签只有一个窗格',
  unsplitAllPanes: '当前标签只有一个窗格',
  tidyContext: PICK_CONTEXT,
  restoreTerminals: OPEN_WORKSPACE,
  resumeEndedAgents: OPEN_WORKSPACE,
  prevCommand: NEED_BLOCKS,
  nextCommand: NEED_BLOCKS,
  copyCommandOutput: NEED_BLOCKS,
  sendCommandToAgent: NEED_BLOCKS,
  viewCommandOutput: NEED_BLOCKS,
  prevFailedCommand: NEED_BLOCKS,
  nextFailedCommand: NEED_BLOCKS,
  commandOutputEnd: NEED_BLOCKS,
  rerunCommand: '当前终端没有可以重新运行的命令（Agent 终端不支持）',
  scrollTerminalBottom: FOCUS_TERMINAL,
  excludeBroadcastPane: '当前窗格没有在参与广播',
  includeBroadcastPane: '当前窗格没有被排除在广播之外',
  openLastNotice: '还没有收到定时任务通知',
  taskProgress: '先在侧栏选中一个任务或它的工作树',
  cancelAutoContinue: '当前没有显示中的 Agent',
  agentComposer: FOCUS_AGENT,
  quoteSelection: '先在终端里选中输出，或在网页里选中文字',
  renameAgent: FOCUS_AGENT,
  showAgentPlan: '当前 Agent 还没有计划',
  resetAgentState: FOCUS_AGENT,
  viewAgentAnswer: '先点一下 Claude 或 Codex 的 Agent 终端',
  copyAgentAnswer: '先点一下 Claude 或 Codex 的 Agent 终端',
  agentQueue: FOCUS_AGENT,
  quickCommands: PICK_CONTEXT,
  forkAgent: PICK_CONTEXT,
  raceStart: OPEN_WORKSPACE,
  checkpointCreate: OPEN_WORKSPACE,
  checkpointList: OPEN_WORKSPACE,
  manageWorktrees: '先新建一个项目',
  worktreeSetup: '先在侧栏选一个仓库',
  openPorts: OPEN_WORKSPACE,
  reviewChanges: PICK_GIT,
  compareBranches: PICK_GIT,
  reviewAgent: PICK_GIT,
  find: '先点一下要查找的终端或浏览器窗格',
};

// The fallback keeps the palette honest for a command without its own line.
export const whyText = (id, def) => {
  const w = def?.why ?? WHY[id];
  return (typeof w === 'function' ? w() : w) || '现在用不了这条命令';
};

// Splits the keywords of a command (or a settings entry) into words: a
// space-separated string, or a list of words (a module's own register()).
export const words = (text) => (Array.isArray(text) ? text.join(' ') : String(text || '')).split(/\s+/).filter(Boolean);

// FT53-02: a command id's words, the English an English-IME user types
// (splitTerminal → split terminal, focusTab1 → focus tab 1).
export const idWords = (id) => String(id || '').replace(/([a-z])([A-Z0-9])/g, '$1 $2').replace(/([A-Z]+)([A-Z][a-z])/g, '$1 $2').toLowerCase();

// The pinyin of a title, initials and full: Chinese characters by the
// generated table (pinyin-table.js), ASCII words kept (Agent → agent), the
// rest dropped. A polyphone listed as 'xing|hang' gives one variant per
// reading (at most 8 per title).
const MAX_VARIANTS = 8;
export function pinyinVariants(title) {
  let out = [{ initials: '', full: '' }];
  for (const part of String(title || '').match(/\p{Script=Han}|[A-Za-z0-9]+/gu) || []) {
    const readings = PINYIN[part] ? PINYIN[part].split('|') : /^[A-Za-z0-9]+$/.test(part) ? [part.toLowerCase()] : [];
    if (!readings.length) continue;
    const next = [];
    for (const v of out) for (const r of readings) if (next.length < MAX_VARIANTS) next.push({ initials: v.initials + (PINYIN[part] ? r[0] : r), full: v.full + r });
    out = next;
  }
  return out;
}
export const pinyinKeys = (title) => pinyinVariants(title)[0];

// `>` matching: the title first (fuzzy, highlighted), then a keyword or a
// word of the command id that contains the whole query (no scattered
// letters across synonyms), then the title's pinyin for an ASCII query
// (initials or full, contiguous). Each later kind ranks below the earlier.
export function matchEntry(q, title, keywords, id = '') {
  if (!q) return { score: 0, pos: [], via: '' };
  const t = fuzzy(q, title);
  if (t) return { score: t.score + 100, pos: t.pos, via: '' };
  const want = q.replace(/\s+/g, '').toLowerCase();
  let best = null;
  for (const w of [...words(keywords), ...words(idWords(id))]) {
    const at = w.toLowerCase().indexOf(want);
    if (at < 0) continue;
    const score = 50 + want.length * 4 - w.length * 0.1 - (at ? 1 : 0);
    if (!best || score > best.score) best = { score, pos: [], via: w };
  }
  if (best || !/^[a-z0-9]+$/.test(want)) return best;
  for (const v of pinyinVariants(title)) {
    if (v.initials.includes(want) || v.full.includes(want)) return { score: want.length * 2, pos: [], via: '' };
  }
  return null;
}

// Quick commands and launch presets (docs/api.md v1.30). Runs the user's
// reusable shell lines, Agent launches and messages for the current Agent
// (FT6-01) from the command palette (运行常用命令…), the terminal ＋ menu and
// the settings page. Execution reuses the existing paths: current-terminal
// input (delivery paste rules), a new terminal via POST /api/terminals, a new
// Agent via terminals.newAgent with the opening prompt delivered by loomd's
// one first-message path, and deliver() for a message (queued while the Agent
// works or waits on a question, D69).
//
// This module is imported by main.js for its command and by settings.js for
// its 「常用命令」 section.
import { h, icon, cliLabel, cliLogo, highlight, asset, ensureStylesheet, store, bus } from './util.js';
import { apiFor, api, writesPaused } from './api.js';
import { activeHostID, HostScopedMap } from './host-client.js';
import { hostView } from './hosts.js';
import { app, hostIdentity, focusRef, stillFocused } from './state.js';
import { refreshProfiles as loadProfiles } from './profiles-cache.js';
import { LINK_WAIT_MS, newAttemptID } from './link.js';
import { register } from './commands.js';
import { modal, toast, toastError, confirmDialog, pickFolder, keyboardFocusIn, registerDialog, menuOpen } from './ui.js';
import { showError, errorView } from './error-detail.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { captureFocusTarget, restoreFocus } from './focus.js';
import * as term from './terminals.js';
import * as M from './quickcommands-model.js';
import { extractVars, renderRecipe, missingRecipeText, RECIPE_VARS as recipeVars } from './recipe-model.js';
import { recipeValues } from './recipe-context.js';
import { taskBrief, briefPrompt } from './taskflow-model.js';
import { uiStatus } from './agentstate.js';
import { loadHistory, historyKey, messageSuggestions, messageDraft } from './multisend-model.js';
import { commandBlockSaveReason } from './cmdblocks.js';

const cache = new HostScopedMap(); // projectId ("" for global) -> {global, project}, per host

// A pending selection belongs to the context where the user made it. Equal
// IDs after navigating away and back must not revive that selection.
let scopeGeneration = 0;
let scopeFocus = focusRef(), scopeContext = app.ui.ctx;
for (const event of ['host', 'workspace', 'context']) bus.on(event, () => {
  // The terminal list also emits context when it redraws the same scope.
  if (stillFocused(scopeFocus) && app.ui.ctx === scopeContext) return;
  scopeGeneration++;
  scopeFocus = focusRef();
  scopeContext = app.ui.ctx;
});
function commandScope() {
  const focus = focusRef(), ctx = app.ui.ctx, generation = scopeGeneration;
  return { hostID: focus.hostID, valid: () => generation === scopeGeneration && stillFocused(focus) && app.ui.ctx === ctx };
}

export function invalidateQuickCommands(hostID = activeHostID()) { cache.bound(hostID).clear(); }

async function fetchList(projectId = '', hostID = activeHostID()) {
  const key = projectId || '';
  const view = await apiFor(hostID).quickCommands(key);
  const data = { global: Array.isArray(view?.global) ? view.global : [], project: Array.isArray(view?.project) ? view.project : [] };
  cache.bound(hostID).set(key, data);
  return data;
}

// The message commands of a Project for the Agent composer's ; list: the
// cached rows (null before the first read); loadMessageCommands reads anew.
export function messageCommands(projectId = '', hostID = activeHostID()) {
  const data = cache.bound(hostID).get(projectId || '');
  return data ? M.mergeCommands(data.global, data.project).filter(M.isMessage) : null;
}
export const loadMessageCommands = (projectId = '', hostID = undefined) => fetchList(projectId, hostID ?? activeHostID()).then(() => messageCommands(projectId, hostID));

// FT43-04: when each command was last run from the palette or the ＋ menu
// (id → time, page storage, this origin only).
let recent = null;
function recentHostKey(hostID) {
  const h = hostID || (typeof activeHostID === 'function' ? activeHostID() : '') || 'self';
  return `${M.RECENT_KEY}.${h}`;
}
function recentUses(hostID) {
  if (!recent) recent = new Map();
  const key = recentHostKey(hostID);
  if (recent.has(key)) return recent.get(key);
  let parsed = M.parseRecent(store.get(key, {}));
  if (!parsed) { store.reject(key); parsed = new Map(); }
  recent.set(key, parsed);
  return parsed;
}
function noteUse(item, hostID) {
  if (!item?.id) return;
  const key = recentHostKey(hostID);
  const next = M.recordUse(recentUses(hostID), item.id, Date.now());
  recent.set(key, next);
  store.set(key, Object.fromEntries(next));
}
if (typeof bus?.on === 'function') {
  bus.on('hosts-removed', (ids = []) => {
    if (!recent || !Array.isArray(ids)) return;
    for (const id of ids) recent.delete(recentHostKey(id));
  });
}

// FT32-04: commands the user keeps running in this workspace's terminals,
// read from the command blocks the open terminals already hold (no request).
function suggestionsFor(items) {
  if (!M.wantsSuggestions(items)) return [];
  const blocks = [];
  for (const p of term.allPanes()) {
    if (p.kind !== 'terminal' || p.agent || p.ws !== app.wsId) continue;
    for (const [, rec] of p.blocks?.recs || []) blocks.push(rec.b);
  }
  return M.suggestCommands(blocks, { existing: items });
}
// Opens the ordinary new-command form filled from a suggestion; nothing runs
// and nothing is saved until the user saves it.
function saveSuggestion(s) {
  const projectId = app.ws?.projectId || '';
  const project = app.projects.find((p) => p.id === projectId);
  return editDialog(null, projectId, invalidateQuickCommands, M.suggestionDraft(s, project?.path || app.ws?.path || '', { taskRoots: taskRoots() }));
}
// A command-block click captures its scope before importing this module. The
// existing form alone saves, and editDialog repeats the scope check after I/O.
export function saveCommandBlock(suggestion, focus) {
  if (!stillFocused(focus)) return false;
  const reason = commandBlockSaveReason(suggestion);
  if (reason) {
    toast(reason, 'warn');
    return false;
  }
  return saveSuggestion({ ...suggestion, cwds: suggestion.cwd ? [suggestion.cwd] : [] });
}
// FT137-04: sentences this page's send history says the user keeps sending
// to Agents, while there are fewer than three message commands. Computed
// here only; the history never leaves the page.
function messageSuggestionsFor(items) {
  if (items.filter(M.isMessage).length >= M.SUGGEST.few) return [];
  let storage;
  try { storage = window.localStorage; } catch { return []; }
  const key = historyKey(hostIdentity());
  return messageSuggestions(loadHistory(storage, key), { existing: items });
}
// Opens the new message command form with a sent text; nothing is saved
// until the user saves it.
export const saveMessageSuggestion = (text) => editDialog(null, app.ws?.projectId || '', invalidateQuickCommands, messageDraft(text));
const messageLabel = (s) => `存为常用话术：${s.text.replace(/\s+/g, ' ').trim()}`;
const messageDetail = (s) => `近 7 天发给 ${s.agents} 个 Agent，共 ${s.count} 次`;

// The worktree directories of this workspace's tasks (FT144-02).
const taskRoots = () => (app.ws?.tasks || []).flatMap((t) => t.roots || []);
const suggestionLabel = (s) => `存为常用命令：${s.command}`;
const suggestionDetail = (s) => `近 7 天运行 ${s.count} 次`;

function addMenuItemRows(data, scope = commandScope()) {
  const all = M.mergeCommands(data.global, data.project);
  const items = M.launchCommands(all);
  const out = [];
  if (items.some((it) => M.isRecipe(it))) {
    out.push({ header: 'Agent 配方' },
      { label: '运行 Agent 配方…', icon: 'agents', sub: '带上下文变量的启动预设', onClick: () => openQuickCommandPalette({ recipesOnly: true }) });
  }
  if (items.length) {
    const { visible, more } = M.menuSlice(items);
    out.push({ header: '常用命令' });
    for (const item of visible) out.push(menuItem(item));
    if (more.length) out.push({ label: `更多常用命令…（${more.length}）`, icon: 'chevron', onClick: () => openQuickCommandPalette() });
  }
  if (M.wantsSuggestions(all)) {
    const sug = suggestionsFor(all);
    if (sug.length) out.push({ header: '这几天常运行的命令' }, ...sug.map((x) => ({ label: suggestionLabel(x), icon: 'plus', sub: suggestionDetail(x), title: x.command, onClick: () => saveSuggestion(x) })));
    out.push({ label: '新建常用命令…', icon: 'plus', onClick: () => editDialog(null, app.ws?.projectId || '', invalidateQuickCommands) });
  }
  return out.map((row) => row.onClick ? { ...row, onClick: () => scope.valid() ? row.onClick() : false } : row);
}

// The last successfully read rows, synchronously, for the ＋ menu's first
// frame (F4). null means this Project has never been read.
export function cachedAddMenuItems(projectId = '') {
  const data = cache.get(projectId || '');
  return data ? addMenuItemRows(data) : null;
}

// First-frame rows for the ＋ menu, registered synchronously (see
// terminals.js addMenuSnapshots; the two modules intentionally do not import
// each other).
term.addMenuSnapshots.push((projectId) => cachedAddMenuItems(projectId));

// The ＋ menu calls this provider before it opens; a failed read leaves the
// terminal menu usable instead of blocking it.
term.addMenuProviders.push(async ({ ws } = {}) => {
  // Read fresh each open: a change made by another Argo window or the API
  // must show up in the ＋ menu without a page reload. A failed read throws:
  // the menu then keeps the rows it painted from its snapshot instead of
  // removing the user's commands (F4/F5).
  const scope = commandScope();
  const data = await fetchList(ws?.projectId || app.ws?.projectId || '');
  return scope.valid() ? addMenuItemRows(data, scope) : [];
});

function kindIcon(item) {
  if (item.kind === 'agent') return cliLogo(item.cli, app.profiles.find((p) => p.name === item.cli)?.engine);
  return icon(M.isMessage(item) ? 'send' : 'terminal');
}

function menuItem(item) {
  const profile = app.profiles.find((p) => p.name === item.cli);
  return {
    label: item.name,
    ...(item.kind === 'agent' ? { logo: cliLogo(item.cli, profile?.engine) } : { icon: 'terminal' }),
    sub: M.commandDetail(item),
    title: item.kind === 'agent' ? `启动 ${cliLabel(item.cli)}${item.prompt ? '并发送开场 prompt' : ''}` : item.command,
    onClick: () => runQuickCommand(item),
  };
}

// ---------- execution ----------
function focusedTerminal() {
  const p = term.focusedPane();
  return p && p.kind === 'terminal' ? p : null;
}

// The Agent a message goes to: the focused pane when it is an Agent, else the
// context's Agent terminal. Never a plain shell, where the text would run.
function messageTarget() {
  const focused = term.focusedPane();
  if (focused?.kind === 'terminal' && focused.agent) return focused;
  const t = term.targetTerminal(app.ui.ctx);
  const p = t && term.paneOf(t.id);
  return p?.agent ? p : null;
}

export async function runQuickCommand(item) {
  const hostID = typeof activeHostID === 'function' ? activeHostID() : 'self';
  const ok = await runOne(item);
  if (ok) noteUse(item, hostID);
  return ok;
}

// Renders a recipe's {vars} before launch. A plain prompt (no variables)
// returns as-is. A missing variable stops the launch with its names instead
// of filling ""; when every value is present the user confirms the rendered
// text once, so the exact prompt that starts the Agent is visible. Returns
// null when the user cancels or a variable is missing.
async function resolveRecipePrompt(item, cwd, valid) {
  const raw = item.prompt || '';
  if (!extractVars(raw).vars.length) return raw;
  const values = await recipeValues(cwd);
  if (!valid()) return null;
  const { text, missing, unknown } = renderRecipe(raw, values);
  if (unknown) {
    toast(`配方变量 {${unknown}} 无法识别，请编辑这条常用命令`, 'err');
    return null;
  }
  if (missing.length) {
    toast(missingRecipeText(missing) + ' 无法填充，已取消启动（不会用空值代替）', 'err');
    return null;
  }
  ensureStylesheet('quickcommands', asset('/css/quickcommands.css'));
  const go = await modal({
    title: `确认配方「${item.name}」`,
    body: h('div.qc-recipe-preview',
      h('p.hint', '变量已按当前上下文渲染，确认后启动 Agent：'),
      h('pre.qc-recipe-text', { 'aria-label': '渲染后的开场 prompt' }, text)),
    buttons: [
      { label: '取消', value: false },
      { label: '启动 Agent', primary: true, value: true },
    ],
  });
  return go ? text : null;
}

async function runOne(item) {
  if (!item) return false;
  const { hostID, valid } = commandScope();
  if (M.isMessage(item)) {
    const p = messageTarget();
    if (!p) { toast('当前没有 Agent，先打开或切到一个 Agent 终端', 'warn'); return false; }
    if (p.hostID && p.hostID !== hostID) { toast('请先切到该浮动 Agent 所在的主机再发送常用话术', 'warn'); return false; }
    const run = p.agent?.run;
    const targetValid = () => valid() && term.paneOf(p.id, hostID) === p && !!p.agent && p.agent.run === run && p.info?.alive !== false;
    // delivery.js pulls in the Agent views; settings.js imports this module
    // without them.
    const { deliver } = await import('./delivery.js');
    if (!targetValid()) return false;
    const r = await deliver({ terminal: p.id, text: item.text || '', submit: true, source: 'quick-command', hostID, valid: targetValid });
    return r.ok;
  }
  const pane = focusedTerminal();
  const isCurrentTarget = item.kind !== 'agent' && (item.target || 'current') === 'current';
  const targetHost = isCurrentTarget && pane?.hostID ? pane.hostID : hostID;
  const ctx = app.ui.ctx;
  if (!isCurrentTarget && !ctx) { toast('先选择一个目录，再运行常用命令', 'warn'); return false; }
  const ws = app.ws;
  if (!isCurrentTarget && !ws) { toast('当前没有工作区', 'warn'); return false; }
  const project = ws ? app.projects.find((p) => p.id === ws.projectId) : null;
  const cwdPane = isCurrentTarget ? pane : (pane && (!pane.hostID || pane.hostID === hostID) ? pane : null);
  const terminalCwd = cwdPane ? (cwdPane.info?.cwdNow || cwdPane.info?.cwd || '') : '';
  const cwd = M.resolveCwd(item, { projectPath: project?.path || ws?.path || '', terminalCwd });
  if (!isCurrentTarget && !cwd) {
    toast(item.cwd?.kind === 'current' ? '当前没有可用终端目录，先打开一个终端' : '没有可用的项目目录', 'warn');
    return false;
  }

  if (item.kind === 'agent') {
    // FT117-01: in a task's worktree the Agent is told the task first, as the
    // ＋ menu's 「附上任务说明」 does by default.
    const prompt = await resolveRecipePrompt(item, cwd, valid);
    if (prompt === null || !valid()) return false;
    const info = await term.newAgent(item.cli, cwd, { prompt: briefPrompt(taskBrief(ws, cwd), prompt), valid });
    return !!info;
  }

  if ((item.target || 'current') === 'new') {
    const info = await term.newTerminal(cwd);
    if (!info || !valid()) return false;
    const created = term.paneOf(info.id);
    return typeCommand(info.id, item, { bracketedMode: !!created?.bracketedMode, hostID, valid });
  }

  if (!pane) { toast('当前没有终端，先打开一个终端或把这条命令改成「新终端」', 'warn'); return false; }
  if (!pane.info?.alive) { toast('当前终端已退出', 'warn'); return false; }
  const targetValid = () => valid() && term.paneOf(pane.id, targetHost) === pane && !!pane.info?.alive;
  const isAgent = M.needsAgentConfirm(item, { agent: !!pane.agent, unmanagedEngine: pane.info?.unmanaged?.engine || '' });
  const running = M.runningCommand(pane.blocks);
  if (isAgent) {
    const go = await confirmDialog('当前是 Agent 会话，确认要发送吗？', '这条常用命令会把文本直接输入当前 Agent 终端，而不是运行在 shell 里。', { ok: '发送' });
    if (!go) return false;
  } else if (running) {
    const choice = await askBusy(running);
    if (choice === 'new') {
      if (!valid()) return false;
      if (targetHost !== hostID || (pane.ws && pane.ws !== app.wsId)) {
        toast('请先切回这个终端所在的工作区再在新终端运行');
        return false;
      }
      if (!cwd) { toast('没有可用的终端目录', 'warn'); return false; }
      const info = await term.newTerminal(cwd);
      if (!info || !valid()) return false;
      const created = term.paneOf(info.id);
      return typeCommand(info.id, item, { bracketedMode: !!created?.bracketedMode, hostID, valid });
    }
    if (choice !== 'send') return false;
  }
  if (!targetValid()) return false;
  const ok = await typeCommand(pane.id, item, { agent: isAgent, bracketedMode: !!pane.bracketedMode, hostID: targetHost, valid: targetValid }, true);
  if (ok && targetValid()) {
    if (pane.floating) pane.focus?.();
    else if (targetHost === activeHostID()) term.focusTerminal(pane.id);
  }
  return ok;
}

// OR-034: the shell's foreground is running something; typing would go to
// that program. → 'send' | 'new' | null
function askBusy(running) {
  return modal({ title: `当前终端正在运行 ${running}`, center: true,
    body: h('p', '发送会将命令输入当前程序。'),
    buttons: [{ label: '取消', value: null }, { label: '仍然发送', value: 'send' }, { label: '新终端里运行', value: 'new', primary: true }] });
}

// FT13-03: a command block's 「重新运行」 types the same command into its own
// terminal, with Enter. Only plain shells (the menu offers it nowhere else);
// a busy foreground asks as 常用命令 does. The answer is checked against the
// terminal as it is after the dialog: one that ended meanwhile gets nothing.
export async function rerunInTerminal(pane, command) {
  if (!command || !pane || pane.isAgentPane) return false;
  if (pane.released || !pane.info?.alive) { toast('这个终端已退出', 'warn'); return false; }
  const hostID = pane.hostID || activeHostID();
  const valid = () => !pane.released && term.paneOf(pane.id, hostID) === pane && !!pane.info?.alive;
  const item = { kind: 'shell', command };
  const running = M.runningCommand(pane.blocks);
  if (running) {
    const focus = focusRef();
    const choice = await askBusy(running);
    if (choice === 'new') {
      if (!stillFocused(focus) || (pane.hostID && pane.hostID !== focus.hostID) || (pane.ws && pane.ws !== focus.wsID)) {
        toast('请先切回这个终端所在的主机和工作区，再在新终端里运行', 'warn');
        return false;
      }
      const info = await term.newTerminal(pane.info.cwdNow || pane.info.cwd);
      if (!info) return false;
      return typeCommand(info.id, item, { hostID: focus.hostID, valid: () => stillFocused(focus), bracketedMode: !!term.paneOf(info.id, focus.hostID)?.bracketedMode });
    }
    if (choice !== 'send') return false;
    if (!valid()) { toast('这个终端已退出，命令没有发送', 'warn'); return false; }
  }
  const ok = await typeCommand(pane.id, item, { hostID, valid, bracketedMode: !!pane.bracketedMode }, true);
  if (ok) {
    if (pane.floating) pane.focus?.();
    else if (hostID === activeHostID()) term.focusTerminal(pane.id);
  }
  return ok;
}
term.setBlockRerun(rerunInTerminal);

// Type a shell command into terminal id (M.shellInput). Only a terminal this
// command just created skips loomd's check: whatever the page believes, an
// existing one may run an Agent CLI showing a dialog (BG20-03).
async function typeCommand(id, item, opts, existing = false) {
  const { data, submit } = M.shellInput(item, opts);
  if (!data) { toast('常用命令内容为空', 'warn'); return false; }
  if (!existing) return term.writeTo(id, data, opts.hostID, opts.valid);
  // A whole command waits for an unknown link like the composer and is
  // typed once even if its answer is lost (FT37-01).
  const whole = submit ? { attempt: newAttemptID(), waitLink: LINK_WAIT_MS } : {};
  if (submit && writesPaused(opts.hostID)) toast(`等连接恢复后发送（最多 ${LINK_WAIT_MS / 1000} 秒）`);
  const r = await term.quickSend(id, data, submit, { ...whole, hostID: opts.hostID, valid: opts.valid });
  if (r.code === 'dialog_enter' || r.code === 'guard' || (r.code === 'dialog' && !r.unknown)) { blocked(id, item, r, opts); return r.ok; }
  if (r.unknown) { toast('接收结果未知 · 请查看原会话', 'warn'); return true; }
  if (r.code) blocked(id, item, r, opts);
  return r.ok;
}

// loomd's guard refused the command (FT142-02): its reason as it is
// (BG205-01), with the run's queue where it holds the command until the
// Agent is done, else 去处理.
function blocked(id, item, { code, message }, { hostID = activeHostID(), valid = () => true } = {}) {
  const pane = term.paneOf(id, hostID);
  const run = pane?.agent?.run || '';
  const n = M.blockedNotice(code, { run, state: uiStatus(pane?.card()) || '' });
  if (!n) { toast('写入终端失败：' + message, 'err'); return; }
  const run1 = n.action === 'queue'
    ? async () => {
      if (!valid()) return false;
      if (hostID !== activeHostID()) { toast('请先切到该 Agent 所在的主机再排队常用命令', 'warn'); return false; }
      const { deliver } = await import('./delivery.js');
      return deliver({ run, text: item.command || '', submit: item.appendEnter !== false, source: 'quick-command', when: 'queue', focus: false, hostID, valid });
    }
    : () => {
      if (!valid()) return false;
      const p = term.paneOf(id, hostID);
      if (p?.floating) { p.focus?.(); return true; }
      return hostID === activeHostID() ? term.focusTerminal(id) : false;
    };
  toast(M.blockedText(item, message), 'warn', { action: { label: n.label, run: run1 } });
}

// ---------- command palette entry ----------
let palette = null;
const shortTarget = (text, max = 24) => {
  const chars = Array.from(text);
  return chars.length > max ? chars.slice(0, max - 1).join('') + '…' : chars.join('');
};

export function openQuickCommandPalette({ recipesOnly = false } = {}) {
  ensureStylesheet('quickcommands', asset('/css/quickcommands.css'));
  if (palette) { palette.input.focus(); return true; }
  const scope = focusRef();
  const shell = focusedTerminal();
  const msg = messageTarget();
  const bound = {
    ctx: app.ui.ctx,
    key: shell?.key || (shell?.id ? 'terminal:' + shell.id : ''),
    shell: shell?.id || '', shellHost: shell?.hostID || scope.hostID,
    message: msg?.id || '', messageHost: msg?.hostID || scope.hostID,
  };
  const projectId = app.ws?.projectId || '';
  const listId = 'qc-pal-list';
  const title = recipesOnly ? '运行 Agent 配方' : '运行常用命令';
  const host = activeHostID() === 'self' ? '' : hostView(activeHostID())?.name || '远程';
  const workspace = app.ws?.name || '未选择工作区';
  const target = [host, workspace].filter(Boolean).join(' · ');
  const hint = host ? `${shortTarget(host, 12)} · ${shortTarget(workspace, 12)}` : shortTarget(workspace);
  const input = h('input', { type: 'text', role: 'combobox', 'aria-expanded': 'true', 'aria-controls': listId, 'aria-autocomplete': 'list', spellcheck: 'false',
    'aria-label': `${title}，当前目标 ${target}`, title: `当前目标：${target}`, placeholder: `${title}：${hint}` });
  const ime = createImeGuard();
  bindImeGuard(input, ime);
  const ul = h('ul', { id: listId, role: 'listbox', 'aria-label': recipesOnly ? 'Agent 配方' : '常用命令' });
  const foot = h('div.p-foot', h('span', h('kbd', '↑↓'), ' 选择'), h('span', h('kbd', '↵'), ' 运行'), h('span', h('kbd', 'Esc'), ' 关闭'));
  const back = h('div.backdrop', { 'data-native-overlay': true, onmousedown: (e) => { if (e.target === back && dialog.isTop() && !(typeof menuOpen === 'function' && menuOpen())) close(); } },
    h('div.palette', { role: 'dialog', 'aria-modal': 'true', 'aria-label': recipesOnly ? '运行 Agent 配方' : '运行常用命令' }, h('div.pinput', icon('terminal'), input), ul, foot));
  const prev = document.activeElement;
  const prevTarget = captureFocusTarget(prev);
  const me = { input, items: [], all: [], sel: 0, closed: false };
  palette = me;
  let seq = 0;
  let optionEls = [];
  let markedSel = -1;
  const offScope = [];

  function close(restore = true) {
    if (me.closed) return;
    me.closed = true;
    seq++;
    for (const off of offScope) off();
    dialog.remove();
    back.remove();
    palette = null;
    document.removeEventListener('keydown', onKey, true);
    if (restore) restoreFocus(prev, prevTarget);
  }
  // me.items are the rows: {item, recent} commands, then (few commands, no
  // query) {suggest} rows and one {create} row. Section heads are not options.
  const head = (text) => h('li.qc-sec', { role: 'presentation' }, text);
  function option(row, i) {
    const attrs = { role: 'option', id: 'qc-pal-' + i, 'aria-selected': i === me.sel ? 'true' : 'false',
      onmousemove: () => { if (me.sel !== i) { me.sel = i; mark({ scroll: false }); } }, onclick: () => choose(i) };
    if (row.message) {
      const s = row.message;
      return h('li', { ...attrs, 'aria-label': `${messageLabel(s)}，${messageDetail(s)}`, title: s.text },
        icon('send'), h('span.base', messageLabel(s)), h('span.dir', messageDetail(s)));
    }
    if (row.suggest) {
      const s = row.suggest;
      return h('li', { ...attrs, 'aria-label': `${suggestionLabel(s)}，${suggestionDetail(s)}`, title: s.command },
        icon('plus'), h('span.base', suggestionLabel(s)), h('span.dir', suggestionDetail(s)));
    }
    if (row.create) return h('li', { ...attrs, 'aria-label': '新建常用命令…' }, icon('plus'), h('span.base', '新建常用命令…'));
    const item = row.item;
    const detail = M.commandDetail(item);
    return h('li', { ...attrs, 'aria-label': `${row.recent ? '最近用过，' : ''}${item.name}，${item.scope === 'global' ? '全局' : '项目'}，${detail}` },
      kindIcon(item),
      h('span.base', highlight(item.name, row.pos || [])),
      h('span.dir', detail),
      h('span.qc-scope', item.scope === 'global' ? '全局' : '项目'));
  }
  function paint() {
    ul.textContent = '';
    optionEls = [];
    markedSel = -1;
    if (!me.items.length) {
      ul.append(h('li.none', { role: 'presentation' }, recipesOnly ? '还没有 Agent 配方；在设置「常用命令」里新建启动 Agent 并在开场 prompt 插入变量' : '没有匹配的常用命令'));
      input.removeAttribute('aria-activedescendant');
      return;
    }
    const frag = typeof document.createDocumentFragment === 'function' ? document.createDocumentFragment() : null;
    const nodes = [];
    const push = (el) => (frag ? frag.append(el) : nodes.push(el));
    let section = null;
    me.items.forEach((row, i) => {
      const kind = row.recent ? 'recent' : row.item ? 'all' : row.suggest || row.message ? 'suggest' : 'create';
      if (kind !== section) {
        if (kind === 'recent') push(head('最近用过'));
        else if (kind === 'all' && section === 'recent') push(head('全部常用命令'));
        else if (kind === 'suggest') push(head('这几天常运行的命令'));
        else if (kind === 'create' && !section) push(head('还没有常用命令'));
        section = kind;
      }
      const el = option(row, i);
      optionEls.push(el);
      push(el);
    });
    if (frag) ul.append(frag);
    else if (nodes.length) ul.append(...nodes);
    mark();
  }
  function mark({ scroll = true } = {}) {
    const nextSel = me.sel >= 0 && me.sel < optionEls.length ? me.sel : -1;
    if (markedSel !== nextSel) {
      if (markedSel >= 0 && optionEls[markedSel]) optionEls[markedSel].setAttribute('aria-selected', 'false');
      if (nextSel >= 0 && optionEls[nextSel]) optionEls[nextSel].setAttribute('aria-selected', 'true');
      markedSel = nextSel;
    }
    if (me.items[me.sel]) input.setAttribute('aria-activedescendant', 'qc-pal-' + me.sel);
    else input.removeAttribute('aria-activedescendant');
    if (scroll) optionEls[me.sel]?.scrollIntoView({ block: 'nearest' });
  }
  function choose(i) {
    const row = me.items[i];
    if (!row) return;
    // A successor dialog captures the original opener; a successful terminal
    // action can then move focus to its own destination.
    close();
    if (row.message) saveMessageSuggestion(row.message.text);
    else if (row.suggest) saveSuggestion(row.suggest);
    else if (row.create) editDialog(null, projectId, invalidateQuickCommands);
    else runQuickCommand(row.item);
  }
  function filter() {
    const q = input.value.trim();
    const all = recipesOnly ? me.all.filter((it) => M.isRecipe(it)) : me.all;
    me.items = M.paletteRows(all, q, recentUses());
    if (!q && !recipesOnly) {
      // Command and sentence suggestions side by side (FT32-04, FT137-04).
      const cmds = M.wantsSuggestions(me.all) ? suggestionsFor(me.all) : [];
      me.items.push(...cmds.map((s) => ({ suggest: s })), ...messageSuggestionsFor(me.all).map((s) => ({ message: s })));
      if (M.wantsSuggestions(me.all)) me.items.push({ create: true });
    }
    me.sel = Math.min(Math.max(0, me.sel), Math.max(0, me.items.length - 1));
    paint();
  }
  function onKey(e) {
    if (!dialog.isTop() || (typeof menuOpen === 'function' && menuOpen())) return;
    // The IME owns candidate keys, including WebKit's final unmarked Enter
    // redispatch after compositionend.
    if (ime.ownsKeyDown(e)) return;
    if (e.key === 'ArrowDown') { e.preventDefault(); e.stopPropagation(); me.sel = me.items.length ? (me.sel + 1) % me.items.length : 0; mark(); }
    else if (e.key === 'ArrowUp') { e.preventDefault(); e.stopPropagation(); me.sel = me.items.length ? (me.sel - 1 + me.items.length) % me.items.length : 0; mark(); }
    else if (e.key === 'Enter') { e.preventDefault(); e.stopPropagation(); choose(me.sel); }
    else if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); close(); }
    else if (e.key === 'Tab' && !e.metaKey && !e.ctrlKey && !e.altKey) { e.preventDefault(); e.stopPropagation(); if (document.activeElement !== input) input.focus(); }
  }
  input.addEventListener('input', (e) => { if (!e.isComposing && !ime.composing) filter(); });
  input.addEventListener('compositionend', () => filter());
  const dialog = registerDialog({ close: () => close(), onShortcut: (id, event) => {
    if (id === 'closeTab') close();
    // Match the main palette: window capture already consumed the shortcut,
    // so overlapping local keys must be handled here.
    else if (event) onKey(event);
  } });
  document.addEventListener('keydown', onKey, true);
  const alive = (id, hID) => !id || !!term.paneOf(id, hID)?.info?.alive;
  const scopeChanged = () => {
    if (!stillFocused(scope) || app.ui.ctx !== bound.ctx || !alive(bound.shell, bound.shellHost) || !alive(bound.message, bound.messageHost)) close(false);
  };
  const focusChanged = (key) => { if (key !== bound.key) close(false); else scopeChanged(); };
  for (const event of ['host', 'workspace', 'context', 'terminals-changed']) offScope.push(bus.on(event, scopeChanged));
  // Compare the event's logical target, not the palette's new DOM focus.
  for (const event of ['terminal-focus', 'terminal-will-focus']) offScope.push(bus.on(event, focusChanged));
  document.getElementById('overlays').append(back);
  input.focus();

  // The list read before paints at once; a fresh read follows, so a command
  // added by another window or the API shows up. It repaints only when the
  // list changed and keeps the selected row.
  const mine = ++seq;
  const cached = cache.get(projectId || '');
  const show = (data) => {
    const items = M.mergeCommands(data.global, data.project);
    const sig = JSON.stringify(items);
    if (me.shown === sig) return;
    me.shown = sig;
    const was = rowKey(me.items[me.sel]);
    me.all = items;
    filter();
    const at = me.items.findIndex((r) => rowKey(r) === was);
    if (at >= 0 && at !== me.sel) { me.sel = at; mark(); }
  };
  if (cached) show(cached);
  fetchList(projectId).then((data) => {
    if (me.closed || mine !== seq) return;
    show(data);
  }).catch((e) => {
    if (me.closed || mine !== seq || cached) return;
    ul.textContent = '';
    ul.append(h('li.none', { role: 'presentation' }, errorView(e, '读取常用命令失败：')));
  });
  return true;
}
const rowKey = (r) => (!r ? '' : r.item ? (r.recent ? 'recent:' : '') + r.item.id : r.suggest ? 'suggest:' + r.suggest.command : r.message ? 'message:' + r.message.text : 'create');

register('quickCommands', {
  title: '运行常用命令…', icon: 'terminal', category: '终端',
  enabled: () => !!app.ui.ctx,
  run: () => openQuickCommandPalette(),
});

register('agentRecipes', {
  title: '运行 Agent 配方…', icon: 'agents', category: 'Agent',
  keywords: '配方 recipe 变量 模板 {branch} 启动',
  enabled: () => !!app.ui.ctx,
  why: '先在侧栏选一个仓库或任务',
  run: () => openQuickCommandPalette({ recipesOnly: true }),
});

// ---------- settings section ----------
// Layout of the settings page: one group per scope (global first, then each
// Project), with explicit up/down ordering and a dialog for everything else.
let activeQuickSync = null;
let quickSyncBound = false;
function panelVisible(el) {
  if (!el?.isConnected) return false;
  for (let n = el; n; n = n.parentNode) {
    if (n.hidden) return false;
  }
  return true;
}
function bindQuickSync() {
  if (quickSyncBound) return;
  quickSyncBound = true;
  const run = () => activeQuickSync?.();
  bus.on('settings-visibility', run);
  bus.on('settings-category', run);
}

export function quickCommandSettings(box) {
  ensureStylesheet('quickcommands', asset('/css/quickcommands.css'));
  const err = h('div.error-text', { role: 'alert' });
  const list = h('div.qc-list', h('div.qc-empty', '正在读取…'));
  let loaded = false;
  let loading = false;
  let loadSeq = 0;
  const reload = async () => {
    const my = ++loadSeq;
    loading = true;
    try {
      const ok = await renderGroups(box, list, err, reload, () => my === loadSeq);
      if (my === loadSeq && ok) loaded = true;
    } finally {
      if (my === loadSeq) loading = false;
    }
  };
  box.append(
    h('h2.settings-h', '常用命令'),
    h('p.settings-desc', '在命令面板（运行常用命令…）、终端 ＋ 菜单里直接运行；「发给当前 Agent」的话也能在 Agent 输入框里输入 ; 选用，任何 CLI 都能用。项目命令由该项目的所有工作区共用；数据存放在 Argo 状态目录，不写入仓库。'),
    h('div.qc-toolbar',
      h('button.btn.primary', { type: 'button', onclick: () => {
        const hostID = activeHostID();
        editDialog(null, app.ws?.projectId || '', () => { if (box.isConnected && activeHostID() === hostID) reload(); });
      } }, icon('plus'), '新建常用命令'),
      err),
    list);
  const sync = () => {
    if (!box.isConnected) {
      if (activeQuickSync === sync) activeQuickSync = null;
      return;
    }
    if (loaded || loading || !panelVisible(box)) return;
    reload();
  };
  activeQuickSync = sync;
  bindQuickSync();
  sync();
}

async function loadGroups() {
  const projects = Array.isArray(app.projects) ? app.projects : [];
  const [globalView, ...views] = await Promise.all([
    fetchList(''),
    ...projects.map((p) => fetchList(p.id).catch((e) => ({ error: e }))),
  ]);
  const groups = [{ projectId: '', name: '全局', items: globalView.global }];
  projects.forEach((p, i) => {
    const v = views[i];
    if (v?.error) throw v.error;
    if (v?.project?.length) groups.push({ projectId: p.id, name: p.name, items: v.project });
  });
  return groups;
}

async function renderGroups(box, list, err, reload, isCurrent = () => true) {
  // The list's reorder and delete go to the host it was read from (L1).
  const hostID = activeHostID();
  const hostApi = apiFor(hostID);
  const safeReload = () => { if (box.isConnected && activeHostID() === hostID) reload(); };
  list.textContent = '';
  list.append(h('div.qc-empty', '正在读取…'));
  let groups;
  try {
    groups = await loadGroups();
    if (!isCurrent()) return false;
    err.textContent = '';
  } catch (e) {
    if (!isCurrent()) return false;
    list.textContent = '';
    showError(err, e, '读取常用命令失败：');
    return false;
  }
  if (!box.isConnected || !isCurrent()) return false;
  list.textContent = '';
  if (!groups.some((g) => g.items.length)) list.append(h('div.qc-empty', '还没有常用命令。新建一条后可以从命令面板或终端 ＋ 菜单运行。'));
  // FT32-04: the current Project's own list decides; the rows only open the form.
  const pid = app.ws?.projectId || '';
  const mine = M.mergeCommands(groups[0]?.items || [], groups.find((g) => g.projectId === pid && pid)?.items || []);
  const sug = suggestionsFor(mine);
  if (sug.length) {
    list.append(h('div.qc-suggest', h('div.qc-scope-head', h('span', '这几天常运行的命令')),
      ...sug.map((x) => h('div.qc-row',
        icon('terminal'),
        h('div.qc-main', h('div.qc-detail', x.command), h('div.qc-where', suggestionDetail(x) + (x.cwd ? ' · ' + x.cwd : ''))),
        h('div.qc-acts', h('button.btn.sm', { type: 'button', 'aria-label': suggestionLabel(x), onclick: () => editDialog(null, pid, safeReload, M.suggestionDraft(x, app.projects.find((p) => p.id === pid)?.path || '', { taskRoots: taskRoots() })) }, '存为常用命令'))))));
  }
  for (const group of groups) {
    if (!group.items.length) continue;
    list.append(h('div.qc-scope-head', h('span', group.name), h('span.count-pill', String(group.items.length))));
    group.items.forEach((item, i) => list.append(row(group, item, i)));
  }
  return true;
  async function reorder(group, from, to) {
    if (to < 0 || to >= group.items.length) return;
    const ids = group.items.map((x) => x.id);
    [ids[from], ids[to]] = [ids[to], ids[from]];
    try {
      await hostApi.reorderQuickCommands({ scope: group.projectId ? 'project' : 'global', projectId: group.projectId || undefined, ids });
      invalidateQuickCommands(hostID);
      safeReload();
    } catch (e) { if (box.isConnected && activeHostID() === hostID) showError(err, e, '排序失败：'); }
  }
  function row(group, item, i) {
    return h('div.qc-row',
      kindIcon(item),
      h('div.qc-main',
        h('div.qc-name', h('span.qc-title', item.name), h('span.qc-badge', M.isRecipe(item) ? '配方' : item.kind === 'agent' ? 'Agent' : M.isMessage(item) ? '消息' : 'Shell')),
        h('div.qc-detail', M.commandDetail(item)),
        h('div.qc-where', M.isMessage(item) ? '发给当前 Agent' : M.resolveCwd(item, { projectPath: '项目默认目录', terminalCwd: '当前终端目录' }))),
      h('div.qc-acts',
        h('button.btn.sm', { type: 'button', title: '上移', 'aria-label': '上移', disabled: i === 0 || undefined, onclick: () => reorder(group, i, i - 1) }, '↑'),
        h('button.btn.sm', { type: 'button', title: '下移', 'aria-label': '下移', disabled: i === group.items.length - 1 || undefined, onclick: () => reorder(group, i, i + 1) }, '↓'),
        h('button.icon-btn', { type: 'button', title: '编辑', 'aria-label': `编辑 ${item.name}`, onclick: () => editDialog(item, group.projectId, safeReload) }, icon('edit')),
        h('button.icon-btn', { type: 'button', title: '删除', 'aria-label': `删除 ${item.name}`, onclick: (e) => remove(group, item, i, e.currentTarget) }, icon('trash'))));
  }
  // FT141-01: delete at once; 撤销 puts the same id back at the same place
  // (POST /api/quick-commands/restore) from the copy this page still holds.
  async function remove(group, item, index, button) {
    try { await hostApi.deleteQuickCommand(item.id); }
    catch (e) { if (box.isConnected && activeHostID() === hostID) showError(err, e, '删除失败：'); return; }
    const focus = keyboardFocusIn(button);
    invalidateQuickCommands(hostID);
    safeReload();
    toast(`已删除「${item.name}」`, '', { action: { label: '撤销', run: () => restore(group, item, index) }, focus });
  }
  async function restore(group, item, index) {
    try {
      await hostApi.restoreQuickCommand({ ...item, scope: group.projectId ? 'project' : 'global', projectId: group.projectId || undefined, index });
      toast(`已恢复「${item.name}」`);
    } catch (e) {
      if (e.status === 409) toast(`「${item.name}」已经恢复过`, 'warn');
      else toastError('撤销失败：', e);
    }
    invalidateQuickCommands(hostID);
    safeReload();
  }
}

// ---------- edit dialog ----------
// item edits a stored command; draft (no item) only fills the new form.
async function editDialog(item, preferredProjectId, done, draft = null) {
  ensureStylesheet('quickcommands', asset('/css/quickcommands.css'));
  const v = item || draft;
  let profiles = app.profiles;
  const focus = focusRef();
  try { profiles = await loadProfiles(); } catch { /* keep the last list */ }
  if (!stillFocused(focus)) return; // the page moved to another host while the profiles loaded
  const hostApi = apiFor(focus.hostID); // the save goes to the host the dialog is for (L1)

  const name = h('input.text', { value: v?.name || '', 'aria-label': '名称', placeholder: '例如：跑单测', spellcheck: 'false' });
  const scope = h('select.text', { 'aria-label': '作用域' },
    h('option', { value: '' }, '全局（所有项目）'),
    ...app.projects.map((p) => h('option', { value: p.id }, '项目：' + p.name)));
  scope.value = preferredProjectId || '';
  const kind = h('select.text', { 'aria-label': '类型' }, h('option', { value: 'shell' }, 'Shell 命令'), h('option', { value: 'agent' }, '启动 Agent'), h('option', { value: 'message' }, '发给当前 Agent'));
  kind.value = v?.kind || 'shell';
  const command = h('textarea.text', { rows: '3', 'aria-label': '命令内容', placeholder: '例如：make check', spellcheck: 'false' });
  command.value = v?.command || '';
  const appendEnter = h('input', { type: 'checkbox', checked: v ? v.appendEnter !== false : true });
  const target = h('select.text', { 'aria-label': '在哪里运行' }, h('option', { value: 'current' }, '当前终端'), h('option', { value: 'new' }, '新终端'));
  target.value = v?.target || 'current';
  const cli = h('select.text', { 'aria-label': 'Agent CLI' });
  const available = profiles.filter((p) => !p.hidden);
  if (!available.length) cli.append(h('option', { value: '' }, '没有可用的 Agent CLI'));
  for (const p of available) {
    cli.append(h('option', { value: p.name, disabled: !p.available || undefined }, cliLabel(p.name) + (p.available ? '' : '（不可用）')));
  }
  cli.value = v?.cli || available.find((p) => p.available)?.name || '';
  const prompt = h('textarea.text', { rows: '3', 'aria-label': '开场 prompt', placeholder: '可选：Agent 启动后自动发送的第一条消息', spellcheck: 'false' });
  prompt.value = v?.prompt || '';
  const insertVar = (name) => {
    const token = `{${name}}`;
    const at = prompt.selectionStart ?? prompt.value.length;
    prompt.value = prompt.value.slice(0, at) + token + prompt.value.slice(prompt.selectionEnd ?? at);
    const next = at + token.length;
    prompt.setSelectionRange(next, next);
    prompt.focus();
    prompt.dispatchEvent(new Event('input', { bubbles: true }));
  };
  const varChips = h('div.qc-vars', { 'aria-label': '插入配方变量' },
    ...Object.entries(recipeVars).map(([name, label]) => h('button.btn.sm.qc-var-chip', {
      type: 'button', title: label, onclick: () => insertVar(name),
    }, h('code', `{${name}}`), ' ', label)));
  const recipeNote = h('p.qc-var-hint', '在开场 prompt 里插入变量即成为「配方」：启动时按当前仓库、选区、编辑器和 MR 渲染；变量没有值时会明确提示并取消，不会用空值代替。');
  const text = h('textarea.text', { rows: '4', 'aria-label': '消息内容', placeholder: '例如：先跑相关单测，贴出结果再下结论', spellcheck: 'false' });
  text.value = v?.text || '';
  const cwdKind = h('select.text', { 'aria-label': '运行目录' }, h('option', { value: 'project' }, '项目根目录'), h('option', { value: 'path' }, '具体目录'), h('option', { value: 'current' }, '当前终端的目录'));
  cwdKind.value = v?.cwd?.kind || 'project';
  const cwdPath = h('input.text.code', { value: v?.cwd?.path || '', 'aria-label': '具体目录路径', placeholder: '/path/to/directory', spellcheck: 'false' });
  const pick = h('button.btn.sm', { type: 'button', onclick: async () => {
    const p = await pickFolder({ title: '选择命令的运行目录', start: cwdPath.value || '' });
    if (p) cwdPath.value = p;
  } }, '选择…');

  const shellBox = h('div.form-row', h('label', '命令内容'), command,
    h('label.qc-check', appendEnter, '执行后追加回车（关闭时只粘贴、不运行）'));
  const targetRow = h('div.form-row', h('label', '在哪里运行'), target);
  const agentBox = h('div', h('div.form-row', h('label', 'Agent CLI'), cli), h('div.form-row', h('label', '开场 prompt'), prompt, varChips, recipeNote),
    h('p.hint', 'Agent 总是在新终端启动；开场 prompt 会在 CLI 就绪后作为首条消息发送。'));
  const messageBox = h('div', h('div.form-row', h('label', '消息内容'), text),
    h('p.hint', '发给当前 Agent 并回车：Agent 在工作或在等你回答时先排队，做完再送达。Agent 输入框里输入 ; 可以搜索并插入。'));
  const cwdRow = h('div.form-row', h('label', '运行目录'), cwdKind, draft?.note ? h('p.hint.qc-dirs', draft.note) : null);
  const pathRow = h('div.form-row', h('label', '具体目录'), h('div.row', cwdPath, pick),
    h('p.hint', '项目命令的具体目录必须在项目已登记的目录内；全局命令只要求目录存在。'));
  const err = h('div.error-text', { role: 'alert' });

  function toggle() {
    const agent = kind.value === 'agent', message = kind.value === 'message';
    shellBox.hidden = agent || message;
    targetRow.hidden = agent || message;
    agentBox.hidden = !agent;
    messageBox.hidden = !message;
    cwdRow.hidden = message;
    pathRow.hidden = message || cwdKind.value !== 'path';
  }
  kind.addEventListener('change', toggle);
  cwdKind.addEventListener('change', toggle);
  toggle();

  await modal({
    title: item ? '编辑常用命令' : '新建常用命令', draftKey: 'quick-command:' + (item?.id || 'new'),
    body: h('div.qc-dialog',
      h('div.form-row', h('label', '名称'), name),
      h('div.qc-cols',
        h('div.form-row', h('label', '作用域'), scope),
        h('div.form-row', h('label', '类型'), kind)),
      shellBox, targetRow, agentBox, messageBox,
      cwdRow, pathRow,
      err),
    buttons: [
      { label: '取消', value: null },
      { label: '保存', primary: true, onClick: async () => {
        const body = {
          scope: scope.value ? 'project' : 'global',
          projectId: scope.value || undefined,
          name: name.value,
          kind: kind.value,
          cwd: { kind: cwdKind.value, ...(cwdKind.value === 'path' ? { path: cwdPath.value.trim() } : {}) },
        };
        if (kind.value === 'shell') {
          body.command = command.value;
          body.appendEnter = appendEnter.checked;
          body.target = target.value;
        } else if (kind.value === 'message') {
          body.text = text.value;
          body.target = 'current';
          body.cwd = { kind: 'project' };
        } else {
          body.cli = cli.value;
          body.prompt = prompt.value;
          body.target = 'new';
          const { unknown } = extractVars(prompt.value);
          if (unknown) { err.textContent = `配方变量 {${unknown}} 无法识别，可用：${Object.keys(recipeVars).map((n) => `{${n}}`).join('、')}`; prompt.focus(); return false; }
        }
        if (!body.name.trim()) { err.textContent = '请填写名称'; name.focus(); return false; }
        if (body.kind === 'shell' && !body.command.trim()) { err.textContent = '请填写命令内容'; command.focus(); return false; }
        if (body.kind === 'message' && !body.text.trim()) { err.textContent = '请填写消息内容'; text.focus(); return false; }
        if (body.kind === 'agent' && !body.cli) { err.textContent = '请选择 Agent CLI'; cli.focus(); return false; }
        if (body.cwd.kind === 'path' && !body.cwd.path) { err.textContent = '请选择具体目录'; cwdPath.focus(); return false; }
        try {
          if (item) await hostApi.updateQuickCommand(item.id, body);
          else await hostApi.createQuickCommand(body);
          invalidateQuickCommands(focus.hostID);
          if (done !== invalidateQuickCommands) done(focus.hostID);
          return true;
        } catch (e) {
          showError(err, e, '保存失败：');
          return false;
        }
      } },
    ],
  });
}

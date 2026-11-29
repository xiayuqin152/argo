// 「在 Mac 上打开」: the workspace menu and the file path menu offer the Mac
// apps the shell reports, and 设置 › 外部 App manages custom ones. The shell
// (mac/Sources/Loom/OpenInAppService.swift) does the opening: it matches a
// remote host to the user's ssh config alias and launches the app with an
// argument array. This module only shapes the menus, the settings form and the
// bridge messages (docs/api.md).
import { h, put, bus, asset } from './util.js';
import { canOpenInApp, queryOpenInApps, saveOpenInApps, openInApp } from './bridge.js';
import { hostView } from './hosts.js';
import { toast } from './ui.js';
import { cleanCatalog, menuItems, saveProblem, savePayload, openMessage, MAX_CUSTOM, remoteLabel } from './open-in-app-model.js';

if (typeof document !== 'undefined' && !document.querySelector('link[data-loom="open-in-app"]')) {
  document.head.append(h('link', { rel: 'stylesheet', href: asset('/css/open-in-app.css'), dataset: { loom: 'open-in-app' } }));
}

let apps = [];
let ready = false;
let seq = 0;
let started = false;
const pending = new Map();  // open request id → { label } for a failure toast
const replies = new Map();  // query/save id → resolve(message)
let mounted = null;         // the settings panel on screen, if any
const nextID = () => ++seq;

// The catalog is Mac-wide (settings, not a host's page state), so it is asked
// once per page and again after each settings save.
export function initOpenInApps() {
  if (started || !canOpenInApp()) return false;
  started = true;
  window.addEventListener('loom:native', onNative);
  askCatalog();
  return true;
}

function askCatalog() {
  const id = nextID();
  queryOpenInApps(id);
  return wait(id);
}

function wait(id) {
  return new Promise((resolve) => {
    replies.set(id, resolve);
    setTimeout(() => { if (replies.delete(id)) resolve(null); }, 5000);
  });
}

function onNative(e) {
  const m = e.detail;
  if (!m) return;
  if (m.type === 'openInApps') {
    if (Array.isArray(m.apps)) { apps = cleanCatalog(m.apps); ready = true; }
    const done = replies.get(m.id);
    if (done) { replies.delete(m.id); done(m); }
    else if (m.error) toast(String(m.error).slice(0, 800), 'warn', { ms: 9000 });
    if (mounted?.box?.isConnected) mounted.render();
  } else if (m.type === 'openInAppResult') {
    const request = pending.get(m.id);
    pending.delete(m.id);
    if (!m.ok) toast(String(m.message || (request ? `无法在 ${request.label} 中打开` : '打开失败')).slice(0, 900), 'warn', { ms: 9000 });
  }
}

export const openInAppCatalog = () => apps;
export const openInAppsReady = () => ready;

// The active page shows one host's workspaces; a path's host decides whether
// Finder/local apps apply. An unknown host is treated as remote (the safer
// side: local-only rows are then disabled with the reason on screen).
function hostKind(hostID) {
  const view = hostView(hostID);
  if (view?.kind === 'local' || view?.kind === 'remote') return view.kind;
  const raw = (globalThis.window?.loomNative?.hosts || []).find((row) => row && row.id === hostID);
  return raw?.kind === 'local' ? 'local' : 'remote';
}

// Rows for the workspace menu / file path menu; [] until the shell answers
// (or when this is not the Mac shell), so an old shell simply has no group.
export function openInAppItems({ hostID, paths, isDir, line }) {
  if (!canOpenInApp() || !ready) return [];
  const list = (paths || []).filter((p) => typeof p === 'string' && p !== '');
  if (!list.length) return [];
  return menuItems({
    apps,
    hostKind: hostKind(hostID),
    isDir: !!isDir,
    onOpen: (entry) => requestOpen(entry, hostID, list, line),
    onCustomize: () => bus.emit('open-settings', 'openapps'),
  });
}

function requestOpen(entry, hostID, paths, line) {
  const id = nextID();
  const msg = openMessage({ id, hostID, appId: entry.id, paths, line });
  if (!msg) { toast('这个路径不能在这里打开', 'warn'); return; }
  pending.set(id, { label: entry.label });
  if (!openInApp(msg)) pending.delete(id);
}

// ---------- 设置 › 外部 App ----------

// The category is registered by settings.js (it owns the tab list); this
// builds the panel. `state` is module-level: settings.js re-renders the panel
// on unrelated setting changes, and an unsaved draft must survive that.
let state = null;
let saving = false;

export function openInAppSettings() {
  initOpenInApps();
  if (!state) state = { draft: [], dirty: false, error: '' };
  const box = h('div.oi-settings');
  mounted = { box, render: () => paint(box) };
  paint(box);
  return box;
}

function paint(box) {
  if (!state.dirty) state.draft = apps.filter((a) => a.custom).map((a) => ({ label: a.label, command: a.command }));
  const problem = h('p.error-text', { role: 'alert', hidden: !state.error }, state.error);
  const detected = h('div.set-group', { role: 'group', 'aria-labelledby': 'open-in-app-detected' },
    h('h3#open-in-app-detected', '本地已安装'), ...detectedRows());
  const rows = h('div.oi-rows', ...draftRows(box));
  const addBtn = h('button.btn.sm', { type: 'button', disabled: !ready || state.draft.length >= MAX_CUSTOM,
    onclick: () => { state.draft.push({ label: '', command: '' }); state.dirty = true; paint(box); } }, '添加 App');
  const saveBtn = h('button.btn.sm.primary', { type: 'button', disabled: saving, onclick: () => save(box) }, '保存');
  const refreshBtn = h('button.btn.sm', { type: 'button', disabled: saving, onclick: () => refresh() }, '重新检测');
  const custom = h('div.set-group', { role: 'group', 'aria-labelledby': 'open-in-app-custom' },
    h('h3#open-in-app-custom', '自定义 App'),
    h('p.settings-desc', `填一个已安装的 App 的命令（如 code、cursor、zed、/usr/local/bin/subl），Argo 打开文件时把它放在参数里，不带参数、空格或 shell 语法；命令名会按 /usr/local/bin、/opt/homebrew/bin、/usr/bin 等常见位置查找。最多 ${MAX_CUSTOM} 个。`),
    rows, h('div.oi-toolbar', addBtn, saveBtn, refreshBtn), problem);
  put(box,
    h('h2.settings-h', '外部 App'),
    h('p.settings-desc', '用这台 Mac 上已安装的编辑器或 Finder 打开工作区和文件。远程工作区通过 VS Code / Cursor 的 Remote-SSH（或 Zed 的 SSH）打开，宿主信息取自「远程」里已配对的主机，不需要再填一次；只调用你已有的 App 和 ssh 配置，不安装任何扩展。'),
    detected, custom);
}

function detectedRows() {
  const found = apps.filter((a) => !a.custom);
  if (!found.length) {
    return [h('p.settings-desc', ready ? '本地没有检测到 VS Code、Cursor 或 Zed。' : '正在读取这台 Mac 上的 App…')];
  }
  return found.map((entry) => h('div.set-row.oi-row',
    h('div.lbl', entry.label,
      h('small', entry.id === 'finder' ? '本地文件夹；远程工作区不走 Finder' : `远程：${remoteLabel(entry)}`)),
    h('span.oi-state' + (entry.installed ? '.ok' : ''), entry.installed ? '已安装' : (entry.id === 'finder' ? '' : '未安装'))));
}

function draftRows(box) {
  if (!state.draft.length) return [h('p.settings-desc', ready ? '还没有自定义 App。' : '正在读取…')];
  return state.draft.map((draft, index) => {
    const label = h('input.text.oi-label', { type: 'text', value: draft.label, placeholder: '名称（如 Sublime Text）', 'aria-label': 'App 名称',
      maxlength: '60', oninput: (e) => { draft.label = e.currentTarget.value; state.dirty = true; } });
    const command = h('input.text.oi-command', { type: 'text', value: draft.command, placeholder: '命令（如 subl）', 'aria-label': 'App 命令',
      maxlength: '300', spellcheck: 'false', oninput: (e) => { draft.command = e.currentTarget.value; state.dirty = true; } });
    // A saved command the shell could not find is called out before saving.
    const typed = draft.command.trim();
    const saved = typed ? apps.find((a) => a.custom && (a.command === typed || a.command.endsWith('/' + typed))) : null;
    const remove = h('button.btn.sm', { type: 'button', title: '移除这个 App', 'aria-label': `移除 ${draft.label || '这个 App'}`,
      onclick: () => { state.draft.splice(index, 1); state.dirty = true; paint(box); } }, '删除');
    return h('div.set-row.oi-row', h('div.lbl', label, saved && !saved.installed ? h('small.warn', '本地未找到这个命令') : null), command, remove);
  });
}

async function save(box) {
  const text = saveProblem(state.draft);
  state.error = text;
  if (text) { paint(box); return; }
  const id = nextID();
  const reply = wait(id);
  saving = true;
  paint(box);
  saveOpenInApps(id, savePayload(state.draft));
  const answer = await reply;
  saving = false;
  if (!answer) state.error = 'Mac 没有回应保存请求；稍后再试';
  else if (answer.error) state.error = answer.error;
  else { state.error = ''; state.dirty = false; toast('已保存外部 App'); }
  if (mounted?.box?.isConnected) mounted.render();
}

async function refresh() {
  state.error = '';
  ready = false;
  const answer = await askCatalog();
  if (!answer) { state.error = 'Mac 没有回应；稍后再试'; if (mounted?.box?.isConnected) mounted.render(); return; }
  if (mounted?.box?.isConnected) mounted.render();
}

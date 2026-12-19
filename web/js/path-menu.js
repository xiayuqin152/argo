// File path links in a terminal: a plain click opens a menu like a URL
// link's (FT3-02); ⌘/Ctrl+click keeps the default action. Hovering a path
// with a line number shows the lines around it (FT31-02). Feature modules add
// entries to both through pathMenuExtras (the Codebase link, FT17-03).
import { h, bus, basename, dirname, isMac } from './util.js';
import { app } from './state.js';
import { contextMenu, toast, confirmDialog, toastError } from './ui.js';
import { inNativeShell, shellHas, shellUpgradeToast, SHELL_CAP } from './bridge.js';
import { fileURL } from './images-model.js';
import { openLocalPath } from './file-links.js';
import { readRange, lines } from './file-read.js';
import { downloadToMac } from './xfer.js';
import { relativePath, peekWindow, dirZipURL, dirConfirmText, skippedText } from './path-menu-model.js';
import { activeHostID, clientFor } from './host-client.js';
import { openInAppItems } from './open-in-app.js';
import { apiFor } from './api.js';
import { copyText } from './clipboard.js';
import { errorView } from './error-detail.js';

// (file) → {label, icon?, onClick} | null, shown in the menu and the peek.
export const pathMenuExtras = [];

const PEEK_DELAY = 500;
const PEEK_BYTES = 1 << 20; // the same bound as other read-only previews
const roots = () => (app.ws?.roots || []).map((r) => r.path);
const where = (file) => file.path + (file.line ? `:${file.line}` : '');
const tilde = (p) => (app.home && p.startsWith(app.home + '/') ? '~' + p.slice(app.home.length) : p);


// download saves the file on the Mac (the shell writes it into 下载 and
// selects it in Finder) or, in a plain browser, as the browser's download.
// Fetch uses the authenticated same-origin browser request. WPE's native
// download task omits Fetch Metadata and is correctly refused by auth.
async function browserDownload(hostClient, url, name) {
  let objectURL;
  try {
    const response = await hostClient.fetchRouted(url, { credentials: 'same-origin' });
    if (!response.ok) throw Error(`HTTP ${response.status}`);
    objectURL = URL.createObjectURL(await response.blob());
    const a = h('a', { href: objectURL, download: name, hidden: true });
    // native-overlay-exempt: empty download link, clicked and removed synchronously.
    document.body.append(a); a.click(); a.remove();
    return true;
  } catch (e) { toastError('下载失败：', e); return false; }
  finally { if (objectURL) setTimeout(() => URL.revokeObjectURL(objectURL), 30000); }
}
export function downloadFile(file) {
  const hostID = file.hostID;
  if (!inNativeShell()) return browserDownload(clientFor(hostID), fileURL(file, 'download'), basename(file.path));
  if (!shellHas(SHELL_CAP.fileDownload)) { toast(shellUpgradeToast('「下载到 Mac」'), 'warn'); return; }
  downloadToMac({ ...file, hostID });
}

// FT131-03: a directory as one zip. loomd plans it first (what is zipped,
// what is skipped); a large one is confirmed with its numbers, which the
// download then carries so loomd refuses a directory that grew since.
export async function downloadDir(file) {
  const mac = inNativeShell();
  const hostID = file.hostID, hostClient = clientFor(hostID);
  if (mac && !shellHas(SHELL_CAP.fileDownloadDir)) { toast(shellUpgradeToast('「打包下载到 Mac」'), 'warn'); return; }
  let plan;
  try { plan = await apiFor(hostID).dirPlan(file); } catch (e) { toastError('打包下载失败：', e); return; }
  if (!plan.files) { toast(`「${basename(file.path)}」里没有可下载的文件${skippedText(plan.skipped)}`, 'warn'); return; }
  if (plan.confirm && !await confirmDialog('打包下载这个文件夹？', dirConfirmText(plan), { ok: '打包下载' })) return;
  // 目录规划与确认可能晚于页面切焦，原生下载仍使用文件的来源 host。
  if (mac) { downloadToMac({ ...file, hostID }, plan); return; }
  if (!await browserDownload(hostClient, hostClient.path(dirZipURL(file, plan)), plan.name)) return;
  toast(`正在下载 ${plan.name}：${plan.files} 个文件${skippedText(plan.skipped)}`);
}

const extras = (file) => pathMenuExtras.map((fn) => fn(file)).filter(Boolean);

// route is pathRoute's answer for the link: preview | code | dir.
export function openPathMenu(file, ev, route, focusTerminal) {
  leavePath(true);
  const rel = relativePath(file.path, roots());
  // FT131-02: a terminal or an Agent in the directory (a file: a terminal in
  // its directory). A path is a link only once loomd stat'ed it, which it
  // does only inside the workspace, so the directory always has a context.
  const dir = route === 'dir' ? file.path : dirname(file.path);
  const here = (label, icon, agent) => ({ label, icon, title: dir, onClick: () => bus.emit('open-here', { hostID: file.hostID || activeHostID(), ws: file.ws || app.wsId, ctx: file.ctx || null, dir, agent }) });
  // The Mac apps this Mac has (VS Code/Cursor/Zed/Finder/custom), with a
  // remote host reached through the user's own ssh config alias.
  const external = openInAppItems({ hostID: file.hostID || activeHostID(), paths: [file.path], isDir: route === 'dir', line: file.line });
  const items = [
    { header: tilde(where(file)), title: where(file) },
    { label: route === 'dir' ? '浏览文件夹' : '打开文件', icon: route === 'dir' ? 'folder' : 'file',
      key: `${isMac ? '⌘' : 'Ctrl'}+点击`, onClick: () => openLocalPath(file) },
    route !== 'dir' ? { label: '打开并保留', onClick: () => openLocalPath(file, { pin: true }) } : null,
    route !== 'dir' ? { label: '在文件树中定位', icon: 'files', onClick: () => bus.emit('files-reveal', file) } : null,
    route === 'dir'
      ? { label: inNativeShell() ? '打包下载到 Mac' : '打包下载', icon: 'file', title: '打成 zip 下载；指向目录外的软链接不打包', onClick: () => downloadDir(file) }
      : { label: inNativeShell() ? '下载到 Mac' : '下载', icon: 'file', title: inNativeShell() ? '存进 Mac 的「下载」并在 Finder 里选中' : '用浏览器下载这个文件', onClick: () => downloadFile(file) },
    here(route === 'dir' ? '在这里新建终端' : '在所在目录新建终端', 'terminal', false),
    route === 'dir' ? here('在这里新建 Agent…', 'agents', true) : null,
    ...(external.length ? ['-', ...external] : []),
    '-',
    { label: '复制路径', icon: 'copy', onClick: () => copyText(file.path, '已复制路径') },
    rel ? { label: '复制相对路径', icon: 'copy', title: rel, onClick: () => copyText(rel, '已复制相对路径') } : null,
    ...extras(file),
  ].filter(Boolean);
  const x = Number.isFinite(ev?.clientX) ? ev.clientX : 8, y = Number.isFinite(ev?.clientY) ? ev.clientY : 8;
  const el = contextMenu(x, y, items, { label: '文件操作' });
  const base = el._restore;
  // Escape and the menu's own actions give the keyboard back to the terminal.
  el._restore = (reason) => {
    if ((reason === 'escape' || reason === 'action') && focusTerminal) { try { focusTerminal(); return; } catch { /* closed */ } }
    base?.(reason);
  };
}

// ---------- code peek (FT31-02) ----------

let timer = 0, hideTimer = 0, peek = null, seq = 0, peekBound = false;

function onPeekPointerDown(e) {
  if (!peek || peek.contains?.(e?.target)) return;
  leavePath(true);
}
function onPeekKeyDown(e) {
  if (!peek || e?.key !== 'Escape' || e.isComposing || e.keyCode === 229) return;
  if (peek.contains?.(typeof document !== 'undefined' ? document.activeElement : null)) {
    e.preventDefault?.();
    e.stopPropagation?.();
  }
  leavePath(true);
}
function bindPeekDismiss() {
  if (peekBound || typeof document === 'undefined' || typeof document.addEventListener !== 'function') return;
  peekBound = true;
  document.addEventListener('pointerdown', onPeekPointerDown, true);
  document.addEventListener('keydown', onPeekKeyDown, true);
}
function unbindPeekDismiss() {
  if (!peekBound) return;
  peekBound = false;
  if (typeof document !== 'undefined') {
    document.removeEventListener?.('pointerdown', onPeekPointerDown, true);
    document.removeEventListener?.('keydown', onPeekKeyDown, true);
  }
}

export function hoverPath(ev, file, route) {
  leavePath(true);
  if (!file.line || route === 'dir' || !route) return;
  const x = ev.clientX, y = ev.clientY, mine = ++seq;
  const startHost = typeof activeHostID === 'function' ? activeHostID() : '';
  const startWs = app?.wsId;
  timer = setTimeout(() => showPeek(file, x, y, mine, startHost, startWs), PEEK_DELAY);
}

// leavePath hides the peek; the pointer may still move into it.
export function leavePath(now = false) {
  if (typeof clearTimeout === 'function') {
    clearTimeout(timer);
    clearTimeout(hideTimer);
  }
  timer = 0;
  hideTimer = 0;
  seq++;
  if (!peek) { unbindPeekDismiss(); return; }
  if (now) { peek.remove(); peek = null; unbindPeekDismiss(); return; }
  const el = peek;
  hideTimer = setTimeout(() => {
    if (peek === el && !el.matches(':hover')) { el.remove(); peek = null; unbindPeekDismiss(); }
  }, 250);
}

async function showPeek(file, x, y, mine, startHost, startWs) {
  let body;
  try {
    const r = await readRange(file, PEEK_BYTES);
    if (r.binary) return; // a binary file gets no peek
    const w = peekWindow(lines(r), file.line, r.complete);
    body = w.problem ? h('div.peek-note', w.problem)
      : h('div.peek-code', { role: 'presentation' }, ...w.lines.map((l, i) => {
        const n = w.from + i;
        return h('div.peek-line' + (n === file.line ? '.on' : ''), h('span.peek-no', String(n)), h('span.peek-tx', l || ' '));
      }));
  } catch (e) {
    body = h('div.peek-note', errorView(e));
  }
  if (mine !== seq) return; // the pointer left while the file was read
  if ((typeof activeHostID === 'function' && activeHostID() !== startHost) || app?.wsId !== startWs) return;
  const acts = [{ label: '打开', onClick: () => openLocalPath(file) }, ...extras(file)];
  peek = h('div.code-peek', { 'data-native-overlay': true, role: 'group', 'aria-label': '代码速览', style: { left: Math.max(4, Math.min(x, innerWidth - 560)) + 'px', top: Math.max(4, Math.min(y + 16, innerHeight - 260)) + 'px' } },
    h('div.peek-head', h('span.peek-path', { title: where(file) }, basename(file.path) + ':' + file.line),
      ...acts.map((a) => h('button.btn.sm', { type: 'button', title: a.title, onclick: () => { leavePath(true); a.onClick(); } }, a.label))),
    body);
  peek.addEventListener('mouseleave', () => leavePath());
  document.body.append(peek);
  bindPeekDismiss();
}

for (const ev of ['workspace', 'host', 'hosts-removed', 'context', 'terminal-focus', 'settings-visibility', 'overview-visibility', 'floating-terminal', 'pane-zoom', 'overlay-open']) {
  bus.on(ev, () => leavePath(true));
}
bus.on('overlay', (on) => { if (on) leavePath(true); });
window.addEventListener('blur', () => leavePath(true));
document.addEventListener('scroll', () => leavePath(true), true);

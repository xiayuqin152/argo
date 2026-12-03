// Drag files and images to agents (docs/api.md v1.17) and save VS Code
// before an agent terminal gets the focus.
//
// Drop targets: any terminal pane, a sidebar agent row, or an Agent session
// tab (team/history). The last three mean that pane's own Agent terminal. A drag from the embedded
// VS Code carries URIs (drop-format.js lists the measured types) and becomes
// `@<path relative to the terminal's cwdNow>`; a drag from the Mac carries
// File objects, which go to POST /api/upload first and become the returned
// dev-machine paths. Agent terminals get a bracketed paste, never Enter, through
// delivery.js (queued while the Agent works, v1.22 #6).
import { pageKey } from './page-key.js';
import { h, bus, cliLabel, asset, ensureStylesheet } from './util.js';
import { app } from './state.js';
import { clientFor, pageHostID } from './host-client.js';
import { clearAuthFailed, reportUnauthorized } from './host-auth.js';
import { toast } from './ui.js';
import { paneOf, captureDropTarget, writeTo, focusTerminal, setUnsavedFiles, pasteWatchers } from './terminals.js';
import { deliver } from './delivery.js';
import { sendBridge, onBridge } from './vsbridge.js';
import { hasFiles, isVscodeDrag, vscodePaths, safeForTerminal, dropText, dropPaste, overlayText, targetName, checkFiles, fmtBytes } from './drop-format.js';
import { isRemoteDrag, readRemoteDrag, macLocalPath } from './xfer-format.js';
import { transferDrop, pastedPathInfo, uploadPastedPath } from './xfer.js';
import { inNativeShell, shellHas, SHELL_CAP } from './bridge.js';

// ---------- targets ----------
// The terminal a drop on element `el` goes to: {termId, host, pane} or null.
function targetOf(el) {
  if (!(el instanceof Element)) return null;
  let termId = null, host = null;
  const paneEl = el.closest('.pane[data-term]');
  const row = !paneEl && el.closest('.t-row.agent-row');
  const session = !paneEl && !row && el.closest('.agent-session-pane');
  if (paneEl) { termId = paneEl.dataset.term; host = paneEl; }
  else if (row) { termId = row.dataset.id.slice('agent:'.length); host = row; }
  else if (session) { termId = app.agents.get(session.dataset.run)?.terminal; host = session; }
  const pane = termId && paneOf(termId);
  return pane && pane.kind === 'terminal' ? { termId, host, pane } : null;
}
const nameOf = (p) => targetName({ agent: p.agent, unmanaged: p.info?.unmanaged, title: p.label() }, cliLabel);
const wanted = (dt) => !!dt && (isRemoteDrag(dt.types) || hasFiles(dt.types) || isVscodeDrag(dt.types) || [...dt.types].includes('text/uri-list'));
const fileCount = (dt) => [...(dt.items || [])].filter((i) => i.kind === 'file').length;
// The message composer stages file references in its own draft instead of
// pasting them into the native CLI input. Remote transfers still use the pane.
const inComposer = (el) => el instanceof Element && !!el.closest('.dq-composer');

// ---------- hover overlay ----------
let overlay = null, overlayHost = null, hideTimer = 0;
function showOverlay(t, files) {
  ensureStylesheet('drop', asset('/css/drop.css'));
  if (!overlay) {
    overlay = h('div.drop-overlay', { 'data-native-overlay': true, 'aria-hidden': 'true' }, h('div.drop-label'));
    (document.getElementById('overlays') || document.body).append(overlay);
  }
  if (overlayHost !== t.host) { overlayHost?.classList.remove('drop-target'); overlayHost = t.host; t.host.classList.add('drop-target'); }
  const r = t.host.getBoundingClientRect();
  Object.assign(overlay.style, { left: r.left + 'px', top: r.top + 'px', width: r.width + 'px', height: r.height + 'px' });
  overlay.classList.toggle('small', r.height < 80);
  overlay.firstChild.textContent = overlayText(nameOf(t.pane), files);
  overlay.hidden = false;
  clearTimeout(hideTimer);
  hideTimer = setTimeout(hideOverlay, 250); // dragover repeats every ~50 ms while hovering
}
function hideOverlay() {
  clearTimeout(hideTimer);
  if (overlay) overlay.hidden = true;
  overlayHost?.classList.remove('drop-target');
  overlayHost = null;
}

window.addEventListener('dragover', (e) => {
  if (!wanted(e.dataTransfer)) return;
  if (e.target instanceof Element && e.target.closest('.chat-composer')) return;
  if (inComposer(e.target) && !isRemoteDrag(e.dataTransfer.types)) return;
  const t = targetOf(e.target);
  if (!t) { hideOverlay(); return; }
  e.preventDefault(); // accept the drop here
  e.dataTransfer.dropEffect = 'copy';
  showOverlay(t, hasFiles(e.dataTransfer.types) ? fileCount(e.dataTransfer) : 0);
}, true);
window.addEventListener('dragenter', (e) => { if (wanted(e.dataTransfer) && !inComposer(e.target) && targetOf(e.target)) e.preventDefault(); }, true);
window.addEventListener('dragleave', (e) => { if (!e.relatedTarget) hideOverlay(); }, true);
window.addEventListener('dragend', hideOverlay, true);
window.addEventListener('drop', (e) => {
  const dt = e.dataTransfer;
  if (!wanted(dt)) return;
  if (e.target instanceof Element && e.target.closest('.chat-composer')) return;
  if (inComposer(e.target) && !isRemoteDrag(dt.types)) return; // delivery.js stages the reference
  const remote = isRemoteDrag(dt.types) || readRemoteDrag((k) => dt.getData(k));
  if (!remote && !hasFiles(dt.types) && !isVscodeDrag(dt.types)) return;
  const t = targetOf(e.target);
  hideOverlay();
  if (!t) return;
  e.preventDefault();
  e.stopPropagation();
  t.context = captureDropTarget(t.pane);
  if (!t.context) return;
  if (remote) transferDrop(dt, t, insert);
  else if (hasFiles(dt.types) && dt.files.length) upload([...dt.files], t); // a Mac drag may also list Mac file:// URIs: ignore them
  else insertPaths(vscodePaths((k) => dt.getData(k), dt.types), t);
}, true);

// ---------- insert ----------
async function insert(t, paths, uploaded) {
  const { hostID, terminal, run, target, valid, cwd, agent } = t.context;
  const changed = () => toast(`页面或终端会话已切换，没有插入路径${uploaded ? `；文件已上传到原主机 ${hostID}：${paths.join('、')}` : ''}`, 'warn');
  if (!valid()) { changed(); return false; }
  const p = paneOf(terminal, hostID);
  const ok = paths.filter(safeForTerminal);
  if (ok.length < paths.length) toast(`跳过了 ${paths.length - ok.length} 个含控制字符的路径`, 'warn');
  if (!ok.length) return false;
  const text = dropText(ok, { cwd, agent, uploaded });
  // An Agent terminal goes through the one delivery path (v1.22 #6): queued
  // while the Agent works, a bracketed paste without Enter otherwise; a CLI
  // started by hand gets loomd's dialog check (BG196-03).
  const sent = p.isAgentPane
    ? (await deliver({ terminal, run, hostID, target, text, source: 'drop', valid, focus: false })).ok
    : await writeTo(terminal, dropPaste(text, { agent: false, bracketedMode: p.bracketedMode }), hostID, valid);
  if (!valid()) { if (!sent) changed(); return sent; }
  if (sent) focusTerminal(terminal);
  return sent;
}
function insertPaths(paths, t) {
  if (!paths.length) { toast('拖入的内容里没有文件路径', 'warn'); return; }
  insert(t, paths, false);
}

// ---------- upload (POST /api/upload, multipart) ----------
function upload(files, t) {
  const bad = checkFiles(files);
  if (bad) { toast('没有上传：' + bad, 'err'); return; }
  const total = files.reduce((n, f) => n + f.size, 0);
  const name = nameOf(t.pane);
  // The upload goes to the host that owns the target pane, however long it takes.
  const hostID = t.context.hostID;
  let xhr;
  try { xhr = clientFor(hostID).openXHR('POST', '/api/upload'); } catch (e) { toast('没有上传：' + e.message, 'err'); return; }
  const bar = h('progress', { max: '100', value: '0', 'aria-label': '上传进度' });
  const label = h('span', `上传 ${files.length} 个文件（${fmtBytes(total)}）给 ${name}…`);
  const cancel = h('button.btn.sm', { type: 'button', onclick: () => xhr.abort() }, '取消');
  ensureStylesheet('drop', asset('/css/drop.css'));
  const chip = h('div.drop-progress', { 'data-native-overlay': true, role: 'status', 'aria-live': 'polite' }, label, bar, cancel);
  (document.getElementById('overlays') || document.body).append(chip);
  const done = () => chip.remove();
  const form = new FormData();
  for (const f of files) form.append('file', f, f.name);
  xhr.upload.onprogress = (e) => { if (e.lengthComputable) bar.value = Math.round((e.loaded / e.total) * 100); };
  xhr.onload = () => {
    done();
    let body = null;
    try { body = JSON.parse(xhr.responseText); } catch { /* not JSON */ }
    if (xhr.status !== 200 || !Array.isArray(body)) {
      // The credential dialog belongs to the page's daemon; a dev machine that
      // refuses the shell's pairing says so on its own row (M1).
      if (xhr.status === 401) reportUnauthorized(hostID, pageHostID(), { remoteHeader: xhr.getResponseHeader('X-Loom-Remote-Host') || null });
      else clearAuthFailed(hostID);
      toast('上传失败：' + (body?.error || `HTTP ${xhr.status}`), 'err');
      return;
    }
    clearAuthFailed(hostID);
    insert(t, body.map((x) => x.path), true);
  };
  xhr.onerror = () => { done(); toast('上传失败：无法连接 Argo', 'err'); };
  xhr.onabort = () => { done(); toast('已取消上传'); };
  if (pageKey()) xhr.setRequestHeader('X-Loom-Session', pageKey());
  xhr.withCredentials = true;
  xhr.send(form);
}

// ---------- a pasted Mac path (FT59-07) ----------
// The text goes in as it is; when the shell says it names a file on this Mac
// (only for a remote host), a toast offers to upload it and insert the
// dev-machine path after it, like a Finder drop. Not clicking changes nothing.
pasteWatchers.push(async (pane, text) => {
  const path = inNativeShell() && shellHas(SHELL_CAP.pastedPath) && macLocalPath(text);
  if (!path) return;
  const context = captureDropTarget(pane);
  if (!context) return;
  const info = await pastedPathInfo(path, context.hostID);
  if (!info?.found || !context.valid()) return;
  const name = typeof info.name === 'string' ? info.name : path.split('/').pop();
  if (!(info.size <= info.max)) { toast(`Mac 上的「${name}」超过 ${Math.round((info.max || 0) / 1048576)} MiB，不能上传到远程`, 'warn'); return; }
  const t = { termId: pane.id, context };
  toast(`这是 Mac 上的文件「${name}」（${fmtBytes(info.size)}），${nameOf(pane)} 读不到`, '', { action: { label: '上传到远程并插入路径', run: async () => {
    if (!context.valid()) { toast('页面或终端会话已切换，请在原终端重新粘贴路径', 'warn'); return; }
    toast(`请在 Mac 上确认上传「${name}」`);
    const m = await uploadPastedPath(path, context.hostID);
    if (m?.phase === 'done' && typeof m.file?.path === 'string') {
      if (await insert(t, [m.file.path], true)) toast(`已上传并插入远程路径；原来的 Mac 路径还在输入里，不需要可以删掉`);
    } else if (m?.phase === 'cancelled') toast(`已取消上传「${name}」`);
    else toast('上传 Mac 文件失败：' + (m?.error || 'Mac 没有回应'), 'err');
  } } });
});

// ---------- save VS Code before an agent terminal gets the focus ----------
// `holder` is the agent pane known to hold the focus; focus moving anywhere
// else (another pane, the VS Code iframe, the sidebar) clears it, so only a
// real focus change into an agent terminal saves.
let holder = null;
document.addEventListener('focusin', (e) => { if (holder && !paneOfKey(holder)?.el.contains(e.target)) holder = null; }, true);
function saveBeforeAgent(key) {
  const p = paneOfKey(key);
  if (!p?.agent || holder === key) return;
  holder = key;
  sendBridge({ type: 'saveAll', context: app.ui.ctx });
}
const paneOfKey = (key) => (typeof key === 'string' && key.startsWith('terminal:') ? paneOf(key.slice('terminal:'.length)) : null);
bus.on('terminal-will-focus', saveBeforeAgent); // pointerdown on the pane, or focus() from code
bus.on('terminal-focus', saveBeforeAgent);      // keyboard focus (Tab) has no "before"; already sent otherwise
// UD-07: loomd counts the files that save could not write (on connect and on
// every change); the Agent panes of this workspace say so in their header.
// Only the current bridge socket delivers, so the count is app.wsId's.
onBridge('unsaved', (m) => setUnsavedFiles(app.wsId, Number.isInteger(m.count) ? m.count : 0));

export const _debug = { targetOf };

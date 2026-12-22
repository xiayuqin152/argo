// v1.26: the Mac shell relays bytes between its two existing gateway
// listeners. The page only supplies a drag offer and inserts returned paths.
import { h, asset, ensureStylesheet } from './util.js';
import { app } from './state.js';
import { activeHostID } from './host-client.js';
import { post, inNativeShell } from './bridge.js';
import { toast } from './ui.js';
import { vscodePaths, safeForTerminal } from './drop-format.js';
import { skippedText } from './path-menu-model.js';
import { FILE_TRANSFER_MIME, dragReference, readRemoteDrag, sourceFiles, resultFiles, transferPercent } from './xfer-format.js';

const pending = new Map();
const downloads = new Map(); // fileDownload id → resolve

export function decorateDrag(e) {
  if (!e.isTrusted || !e.dataTransfer) return;
  const dt = e.dataTransfer;
  const target = e.target?.closest ? e.target : e.target?.parentElement;
  const el = target?.closest?.('[data-loom-path], .files-row[data-path], .files-hit[data-path]');
  const term = target?.closest?.('[data-loom-terminal], .pane[data-term]');
  let paths = el ? [el.dataset.loomPath || el.dataset.path] : vscodePaths((k) => dt.getData(k), dt.types);
  // A selected absolute path in terminal output can be dragged too. The
  // daemon, not the selected text, decides whether a temp path is authorized.
  if (!paths.length && term) {
    const selected = dt.getData('text/plain');
    if (selected.startsWith('/') && safeForTerminal(selected)) paths = [selected];
  }
  if ((el || term) && paths.length && paths.every(safeForTerminal)) dt.setData('codefiles', JSON.stringify(paths));
  if (!inNativeShell()) return;
  const ws = el?.dataset?.loomWs || term?.dataset?.loomWs || term?.dataset?.ws || app.wsId;
  const files = sourceFiles(paths, ws, term?.dataset?.loomTerminal || term?.dataset?.term);
  const drag = crypto.randomUUID();
  // The offer belongs to the host the files are on — the source pane/element's
  // own host when present, falling back to the host the page shows.
  const hostID = el?.dataset?.loomHost || term?.dataset?.loomHost || term?.dataset?.host || activeHostID();
  const ref = dragReference(hostID, drag);
  if (!files || !ref) return;
  if (post({ type: 'fileDrag', hostID, drag, files })) {
    dt.setData(FILE_TRANSFER_MIME, JSON.stringify(ref));
    dt.setData('text/uri-list', `loom-file://${ref.host}/${ref.drag}`);
  }
}

function receive(m) {
  const done = downloads.get(m?.id);
  if (done) { downloads.delete(m.id); done(m); return; }
  const item = pending.get(m?.id);
  if (!item) return;
  if (m.phase === 'done' || m.phase === 'error') {
    pending.delete(m.id);
    item.chip.remove();
    if (m.phase === 'error') { toast('文件传输失败：' + (m.error || '未知错误'), 'err'); item.resolve(null); }
    else {
      const files = resultFiles(m.files);
      if (!files) toast('文件传输失败：目标主机返回的路径无效', 'err');
      item.resolve(files ? { files, uploaded: m.uploaded === true } : null);
    }
    return;
  }
  item.label.textContent = `${m.phase === 'upload' ? '上传到目标主机' : '从来源主机下载'}（${m.file}/${m.count}）…`;
  const percent = transferPercent(m);
  if (percent === null) item.bar.removeAttribute('value');
  else item.bar.value = percent;
}

export async function transferDrop(dt, target, insert) {
  const ref = readRemoteDrag((k) => dt.getData(k));
  if (!ref || !inNativeShell()) { toast('跨主机文件拖拽需要两个已连接的 Argo Mac 窗口', 'warn'); return; }
  const id = crypto.randomUUID();
  // The drop target is on the focused host; the offer names its source. The
  // shell routes this message by `hostID` (the target) and checks `source`
  // against the host that recorded the offer (M4).
  const hostID = target.context.hostID;
  const bar = h('progress', { max: '100', 'aria-label': '跨主机传输进度' });
  const label = h('span', '正在跨主机传输文件…');
  const cancel = h('button.btn.sm', { type: 'button', onclick: () => post({ type: 'fileTransferCancel', hostID, id }) }, '取消');
  ensureStylesheet('drop', asset('/css/drop.css'));
  const chip = h('div.drop-progress', { 'data-native-overlay': true, role: 'status', 'aria-live': 'polite' }, label, bar, cancel);
  (document.getElementById('overlays') || document.body).append(chip);
  const result = await new Promise((resolve) => {
    pending.set(id, { resolve, chip, label, bar, hostID });
    if (!post({ type: 'fileTransfer', hostID, id, source: ref.host, drag: ref.drag })) receive({ id, phase: 'error', error: 'Mac 文件传输桥未连接' });
  });
  if (result) await insert(target, result.files.map((f) => f.path), result.uploaded);
}

// FT3-02 「下载到 Mac」: the shell asks on the Mac first (nothing is written
// before that click, BG75-01), then fetches one dev-machine file through this
// window's own gateway into 下载 (a free name, never an overwrite, marked
// with macOS's quarantine attribute) and selects it in Finder unless it is
// an executable. With a directory plan (FT131-03) it saves one zip of the
// directory; dir carries the planned numbers the user saw.
export async function downloadToMac({ hostID, ws, path, terminal }, plan = null) {
  const id = crypto.randomUUID();
  const name = plan ? plan.name : path.split('/').pop();
  toast(`请在 Mac 上确认保存 ${name}`);
  const m = await new Promise((resolve) => {
    downloads.set(id, resolve);
    const dir = plan ? { dir: { files: plan.files, bytes: plan.bytes } } : {};
    if (!post({ type: 'fileDownload', hostID, id, file: { ws, path, ...(terminal ? { terminal } : {}) }, ...dir })) receive({ id, phase: 'error', error: 'Mac 文件传输桥未连接' });
  });
  const skipped = skippedText(m.skipped);
  if (m.phase === 'done') toast(m.revealed === false ? `已下载到「下载」：${m.name}（可执行文件，没有在 Finder 中选中；打开前 macOS 会先确认）${skipped}` : `已下载到「下载」：${m.name}（已在 Finder 中选中）${skipped}`);
  else if (m.phase === 'cancelled') toast(`已取消下载 ${name}`);
  else toast('下载到 Mac 失败：' + (m.error || '未知错误'), 'err');
  return m;
}

// FT59-07: a Mac path pasted as text into this (remote) host's terminal.
// The shell answers only for the path on the Mac's clipboard and only on a
// remote host's page: {found, name, size, max} (found false otherwise, or
// null without an answer). The upload asks on the Mac before anything leaves
// it: {phase: 'done', file} | {phase: 'cancelled'} | {phase: 'error', error}.
const ask = (msg) => new Promise((resolve) => {
  const id = crypto.randomUUID();
  downloads.set(id, resolve);
  if (!post({ ...msg, id })) { downloads.delete(id); resolve(null); }
});
export const pastedPathInfo = (path, hostID = activeHostID()) => ask({ type: 'pastedPath', hostID, path });
export const uploadPastedPath = (path, hostID = activeHostID()) => ask({ type: 'pastedPathUpload', hostID, path });

// Native windows use the same offer as a drag inside the file panel.
window.loomFileTransfer = { decorateDrag, receive };
document.addEventListener('dragstart', decorateDrag, true);
window.addEventListener('beforeunload', () => {
  for (const [id, item] of pending) post({ type: 'fileTransferCancel', hostID: item.hostID, id });
});

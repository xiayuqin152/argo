import { activeHostID, clientFor } from './host-client.js';
// Local paths share one click route in replies and terminals. The source is
// captured when rendered, never inferred from whichever agent has focus.
import { bus } from './util.js';
import { app } from './state.js';
import { apiFor } from './api.js';
import { toast, toastError } from './ui.js';
import { inNativeShell } from './bridge.js';
import { contextExists } from './contexts.js';
import { isImage, previewKind, previewsPath, fileURL } from './images-model.js';
import { previewArtifact } from './images.js';
import { navigationIntent } from './navigation.js';

// pathRoute is where a click on file goes: 'preview' when the artifact viewer
// can read it, else 'code' when it exists ('dir' for a directory), else null
// (not a link). Markdown
// previews inside VS Code, so it only has to exist; a table or log is read
// by range through /api/download (FT3-04). Answers live 15 s.
const routes = new Map();
export function pathRoute(file) {
  const key = JSON.stringify([file.hostID || activeHostID(), file.ws, file.path, file.terminal]);
  const c = routes.get(key);
  if (c && Date.now() - c.at < 15000) return c.p;
  const stat = () => apiFor(file.hostID || activeHostID()).stat(file.ws, file.path).then((s) => (s ? (s.dir ? 'dir' : 'code') : null), () => null);
  const p = !previewsPath(file.path, inNativeShell()) ? stat()
    : previewKind(file.path) === 'markdown' ? stat().then((r) => r && 'preview')
      : clientFor(file.hostID || activeHostID()).fetch(fileURL({ ...file, hostID: file.hostID || activeHostID() }, previewKind(file.path) === 'data' ? 'download' : isImage(file.path), { leaf: true }), { method: 'HEAD', credentials: 'same-origin' })
        .then((r) => r.ok, () => false).then((ok) => (ok ? 'preview' : stat()));
  routes.set(key, { p, at: Date.now() });
  return p;
}

// TM-14: the routes of several files (a hovered terminal line), with one
// /api/stats for every path whose route is decided by existence alone; a
// previewable non-Markdown file keeps pathRoute's HEAD on its preview URL.
// Same rules and the same 15 s cache as pathRoute. → Promise<route[]>
const STATS_MAX = 64; // loomd's maxStatPaths
export function pathRoutes(files) {
  const now = Date.now();
  const out = files.map(() => Promise.resolve(null));
  const batch = new Map(); // ws -> [{i, key, path, preview}]
  files.forEach((file, i) => {
    if (!file?.path) return;
    const hostID = file.hostID || activeHostID();
    const key = JSON.stringify([hostID, file.ws, file.path, file.terminal]);
    const c = routes.get(key);
    if (c && now - c.at < 15000) { out[i] = c.p; return; }
    const preview = previewsPath(file.path, inNativeShell());
    if (preview && previewKind(file.path) !== 'markdown') { out[i] = pathRoute(file); return; }
    const group = JSON.stringify([hostID, file.ws]);
    if (!batch.has(group)) batch.set(group, []);
    batch.get(group).push({ i, key, path: file.path, preview });
  });
  for (const [group, list] of batch) {
    const [hostID, ws] = JSON.parse(group);
    for (let k = 0; k < list.length; k += STATS_MAX) {
      const part = list.slice(k, k + STATS_MAX);
      const res = apiFor(hostID).stats(ws, part.map((x) => x.path)).then((r) => r?.items || [], () => []);
      part.forEach((x, j) => {
        const p = res.then((items) => (items[j] ? (items[j].dir ? 'dir' : x.preview ? 'preview' : 'code') : null));
        routes.set(x.key, { p, at: now });
        out[x.i] = p;
      });
    }
  }
  return Promise.all(out);
}

export async function openLocalPath(file, { intent = navigationIntent() } = {}) {
  try {
    if (!intent()) return;
    const source = { hostID: file.hostID || activeHostID(), ws: file.ws, ctx: file.ctx };
    if (!file.hostID) file = { ...file, hostID: source.hostID };
    if (file.ws !== app.wsId || !contextExists(app.ws, file.ctx)) throw new Error('来源工作区或上下文已关闭，请重新打开这条回复');
    const route = await pathRoute(file);
    if (!intent()) return;
    if (route === 'preview' || route === 'code') (await import('./file-view.js')).openFileView(file, { intent });
    else if (route === 'dir') {
      // The file explorer browses the current scope; file panes accept their source context.
      if (source.hostID !== activeHostID() || source.ws !== app.wsId || source.ctx !== app.ui.ctx || !contextExists(app.ws, source.ctx)) throw new Error('请先切回文件夹所在的主机、工作区和上下文');
      bus.emit('files-reveal', file);
    }
    else throw new Error('文件不存在或无权读取');
  } catch (e) { toastError('打开文件失败：', e); }
}

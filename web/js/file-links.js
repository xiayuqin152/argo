import { activeHostID, clientFor } from './host-client.js';
// Local paths share one click route in replies and terminals. The source is
// captured when rendered, never inferred from whichever agent has focus.
import { bus } from './util.js';
import { app } from './state.js';
import { apiFor } from './api.js';
import { toast, toastError } from './ui.js';
import { copyText } from './clipboard.js';
import { inNativeShell } from './bridge.js';
import { contextExists, contextRoots } from './contexts.js';
import { resolveTermPath } from './linkage.js';
import { isImage, previewKind, previewsPath, fileURL } from './images-model.js';
import { navigationIntent } from './navigation.js';

// Folder, document preview and source links share the reader. Cache hits
// briefly, but let a new file become clickable as soon as it exists.
const routes = new Map();
const lastStatStatus = new Map();
function pruneRoutes(now = Date.now()) {
  if (routes.size <= 512) return;
  for (const [k, v] of routes) if (now - v.at >= 15000) routes.delete(k);
  if (routes.size > 1024) routes.clear();
}
if (typeof bus?.on === 'function') {
  bus.on('hosts-removed', (ids = []) => {
    if (!Array.isArray(ids) || !ids.length) return;
    const set = new Set(ids);
    for (const k of [...routes.keys()]) {
      try { if (set.has(JSON.parse(k)[0])) routes.delete(k); } catch {}
    }
  });
  bus.on('terminal-disposed', ({ hostID, id, closed = false } = {}) => {
    if (!closed || !id) return;
    for (const k of [...routes.keys()]) {
      try {
        const parsed = JSON.parse(k);
        if (parsed[3] === id && (!hostID || parsed[0] === hostID)) routes.delete(k);
      } catch {}
    }
  });
}
function noteStatStatus(key, status) {
  if (lastStatStatus.size >= 128 && !lastStatStatus.has(key)) lastStatStatus.clear();
  lastStatStatus.set(key, status);
}
function joinRootPath(relPath, rootPath) {
  if (typeof resolveTermPath === 'function') return resolveTermPath(relPath, rootPath, '');
  if (!relPath || !rootPath || !rootPath.startsWith('/')) return null;
  const segs = [];
  for (const s of `${rootPath.replace(/\/+$/, '')}/${relPath}`.split('/')) {
    if (!s || s === '.') continue;
    if (s === '..') segs.pop();
    else segs.push(s);
  }
  return '/' + segs.join('/');
}
function workspaceProbeRoots(ws, ctx) {
  if (!ws || typeof ws !== 'object') return [];
  const roots = Array.isArray(ws.roots) ? ws.roots : [];
  if (!roots.length) return [];
  const ordered = [];
  const seen = new Set();
  const add = (p) => {
    if (typeof p === 'string' && p.startsWith('/') && !seen.has(p)) {
      seen.add(p);
      ordered.push(p);
    }
  };
  if (typeof contextRoots === 'function' && ctx) {
    for (const p of contextRoots(ws, ctx)) add(p);
  } else if (typeof ctx === 'string' && ctx.startsWith('root:')) {
    const p = ctx.slice(5);
    if (roots.some((r) => r?.path === p)) add(p);
  }
  for (const r of roots) add(r?.path);
  return ordered;
}
function isOutsideWorkspace(ws, p) {
  if (!p || !p.startsWith('/')) return false;
  const roots = (Array.isArray(ws?.roots) ? ws.roots : [])
    .map((r) => (typeof r?.path === 'string' ? r.path : ''))
    .filter(Boolean);
  if (!roots.length) return false;
  return !roots.some((root) => {
    const clean = root.length > 1 ? root.replace(/\/+$/, '') : root;
    return p === clean || p.startsWith(clean === '/' ? '/' : clean + '/');
  });
}

export function pathRoute(file) {
  if (!file?.path) return Promise.resolve(null);
  const hostID = file.hostID || activeHostID();
  const key = JSON.stringify([hostID, file.ws, file.path, file.terminal]);
  const c = routes.get(key);
  if (c && Date.now() - c.at < 15000) return c.p;
  lastStatStatus.delete(key);
  const stat = () => apiFor(hostID).stat(file.ws, file.path).then(
    (s) => {
      if (s) {
        lastStatStatus.delete(key);
        return s.dir ? 'dir' : 'code';
      }
      if (!lastStatStatus.has(key)) noteStatStatus(key, 0);
      return null;
    },
    (e) => {
      if (e?.status || !lastStatStatus.has(key)) noteStatStatus(key, Number(e?.status) || 0);
      return null;
    },
  );
  const raw = !previewsPath(file.path, inNativeShell()) ? stat()
    : previewKind(file.path) === 'markdown' ? stat().then((r) => r && 'preview')
      : clientFor(hostID).fetch(fileURL({ ...file, hostID }, previewKind(file.path) === 'data' ? 'download' : isImage(file.path), { leaf: true }), { method: 'HEAD', credentials: 'same-origin' })
        .then((r) => {
          if (r.ok) return true;
          if (r.status === 403) noteStatStatus(key, 403);
          return false;
        }, () => false).then((ok) => (ok ? 'preview' : stat()));
  const p = raw.then((route) => {
    if (route === null) {
      if (routes.get(key)?.p === p) routes.delete(key);
    } else {
      lastStatStatus.delete(key);
    }
    return route;
  });
  pruneRoutes();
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
  pruneRoutes(now);
  const out = files.map(() => Promise.resolve(null));
  const batch = new Map(); // ws -> [{i, key, path, preview, file}]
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
    batch.get(group).push({ i, key, path: file.path, preview, file });
  });
  for (const [group, list] of batch) {
    const [hostID, ws] = JSON.parse(group);
    const hostApi = apiFor(hostID);
    if (typeof hostApi?.stats !== 'function') {
      for (const x of list) out[x.i] = pathRoute(x.file);
      continue;
    }
    for (let k = 0; k < list.length; k += STATS_MAX) {
      const part = list.slice(k, k + STATS_MAX);
      const res = hostApi.stats(ws, part.map((x) => x.path)).then((r) => r?.items || [], () => []);
      part.forEach((x, j) => {
        const p = res.then((items) => {
          const route = items[j] ? (items[j].dir ? 'dir' : x.preview ? 'preview' : 'code') : null;
          if (route === null && routes.get(x.key)?.p === p) routes.delete(x.key);
          return route;
        });
        routes.set(x.key, { p, at: now });
        out[x.i] = p;
      });
    }
  }
  return Promise.all(out);
}

export async function openLocalPath(file, { intent = navigationIntent(), pin = false } = {}) {
  try {
    if (!intent() || !file || typeof file !== 'object') return;
    const source = { hostID: file.hostID || activeHostID(), ws: file.ws, ctx: file.ctx };
    if (!file.hostID) file = { ...file, hostID: source.hostID };
    if (!app || file.ws !== app.wsId || !contextExists(app.ws, file.ctx)) throw new Error('来源工作区或上下文已关闭，请重新打开这条回复');
    let targetFile = file;
    let route = file.path ? await pathRoute(file) : null;
    if (!intent()) return;
    if (route === null && file.relPath) {
      const seenPaths = new Set(file.path ? [file.path] : []);
      const candidates = [];
      for (const rootPath of workspaceProbeRoots(app.ws, file.ctx)) {
        const candPath = joinRootPath(file.relPath, rootPath);
        if (!candPath || seenPaths.has(candPath)) continue;
        seenPaths.add(candPath);
        candidates.push({ ...file, path: candPath });
      }
      if (candidates.length) {
        const probed = await pathRoutes(candidates);
        if (!intent()) return;
        const hitIdx = probed.findIndex((r) => r === 'preview' || r === 'code' || r === 'dir');
        if (hitIdx >= 0) {
          targetFile = candidates[hitIdx];
          route = probed[hitIdx];
        }
      }
    }
    if (route === 'preview' || route === 'code') (await import('./file-view.js')).openFileView(targetFile, { intent, pin });
    else if (route === 'dir') {
      // The file explorer browses the current scope; file panes accept their source context.
      if (source.hostID !== activeHostID() || source.ws !== app.wsId || source.ctx !== app.ui.ctx || !contextExists(app.ws, source.ctx)) throw new Error('请先切回文件夹所在的主机、工作区和上下文');
      bus.emit('files-reveal', targetFile);
    } else {
      if (file.path) {
        const key = JSON.stringify([source.hostID, file.ws, file.path, file.terminal]);
        const hasRecorded = lastStatStatus.has(key);
        let status = hasRecorded ? lastStatStatus.get(key) : null;
        lastStatStatus.delete(key);
        if (!hasRecorded && typeof apiFor(source.hostID)?.stat === 'function') {
          try {
            await apiFor(source.hostID).stat(file.ws, file.path);
            status = 0;
          } catch (err) {
            status = Number(err?.status) || 0;
          }
          if (!intent()) return;
        }
        if (status === 403 || isOutsideWorkspace(app.ws, file.path)) {
          if (typeof copyText === 'function') {
            const ok = await copyText(file.path, '该路径不在当前工作区目录内，已复制路径');
            if (ok === false && typeof toast === 'function') toast('该路径不在当前工作区目录内', 'warn');
          } else if (typeof toast === 'function') {
            toast('该路径不在当前工作区目录内，已复制路径');
          }
          return;
        }
      }
      throw new Error('文件不存在或无权读取');
    }
  } catch (e) { toastError('打开文件失败：', e); }
}

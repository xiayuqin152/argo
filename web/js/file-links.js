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
      const code = Number(e?.status) || 0;
      if (!lastStatStatus.has(key) || (code && lastStatStatus.get(key) !== 404)) noteStatStatus(key, code);
      return null;
    },
  );
  const kind = previewKind(file.path);
  const statBasedPreview = kind === 'markdown' || kind === 'notebook' || kind === 'mermaid';
  const raw = !previewsPath(file.path, inNativeShell()) ? stat()
    : statBasedPreview ? stat().then((r) => r && 'preview')
      : clientFor(hostID).fetch(fileURL({ ...file, hostID }, kind === 'data' ? 'download' : isImage(file.path), { leaf: true }), { method: 'HEAD', credentials: 'same-origin' })
        .then((r) => {
          if (r.ok) return true;
          if (r.status === 403 || r.status === 404) noteStatStatus(key, r.status);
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
    const kind = preview ? previewKind(file.path) : null;
    if (preview && kind !== 'markdown' && kind !== 'notebook' && kind !== 'mermaid') { out[i] = pathRoute(file); return; }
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

// Batched workspace existence probe for inline-code source candidates in AgentChat.
// Uses only GET /api/stats (HTTP 200 batch, zero 404 console spam, zero negative route caching).
// Returns Array<{ matched: object } | { demote: true } | { unknown: true }>, or null if stats API unavailable / aborted.
export async function probeLocalPaths(files, opts = {}) {
  if (!Array.isArray(files) || !files.length) return [];
  const signal = opts?.signal || null;
  if (signal?.aborted) return null;
  const perFile = files.map((file) => {
    if (!file || typeof file !== 'object') return { file: null, hostID: '', ws: '', terminal: '', cands: [], outsideCwd: false, onActiveWs: false };
    const hostID = file.hostID || activeHostID();
    const ws = file.ws || '';
    const onActiveWs = !!(app?.ws && hostID === activeHostID() && ws === app.wsId);
    if (!onActiveWs) {
      return { file, hostID, ws, terminal: '', cands: [], outsideCwd: false, onActiveWs: false };
    }
    const seen = new Set();
    const cands = [];
    const outsideCwd = !!(file.path && isOutsideWorkspace(app.ws, file.path));
    const termScope = outsideCwd && file.terminal ? String(file.terminal) : '';
    if (file.path && (!outsideCwd || termScope)) {
      seen.add(file.path);
      cands.push(file.path);
    }
    if (file.relPath) {
      for (const rootPath of workspaceProbeRoots(app.ws, file.ctx)) {
        const joined = joinRootPath(file.relPath, rootPath);
        if (joined && !seen.has(joined)) {
          seen.add(joined);
          cands.push(joined);
        }
      }
    }
    return { file, hostID, ws, terminal: termScope, cands, outsideCwd, onActiveWs };
  });

  const groups = new Map(); // groupKey -> Set(path)
  for (const entry of perFile) {
    if (!entry.onActiveWs || !entry.ws || !entry.cands.length) continue;
    const gKey = JSON.stringify([entry.hostID, entry.ws, entry.terminal]);
    if (!groups.has(gKey)) groups.set(gKey, new Set());
    const set = groups.get(gKey);
    for (const p of entry.cands) set.add(p);
  }

  const found = new Map(); // `${gKey}\0${path}` -> stat item
  const failedGroups = new Set();
  let anySucceeded = false;
  for (const [gKey, pathSet] of groups) {
    if (signal?.aborted) return null;
    const [hostID, ws, terminal] = JSON.parse(gKey);
    const hostApi = apiFor(hostID);
    if (typeof hostApi?.stats !== 'function') {
      failedGroups.add(gKey);
      continue;
    }
    const allPaths = [...pathSet];
    for (let k = 0; k < allPaths.length; k += STATS_MAX) {
      if (signal?.aborted) return null;
      const slice = allPaths.slice(k, k + STATS_MAX);
      let items;
      try {
        const res = signal
          ? await hostApi.stats(ws, slice, terminal || undefined, { signal })
          : (terminal ? await hostApi.stats(ws, slice, terminal) : await hostApi.stats(ws, slice));
        if (signal?.aborted) return null;
        items = Array.isArray(res?.items) ? res.items : null;
      } catch (e) {
        if (signal?.aborted || e?.name === 'AbortError') return null;
        items = null;
      }
      if (!items) {
        failedGroups.add(gKey);
        break;
      }
      anySucceeded = true;
      for (let j = 0; j < slice.length; j++) {
        if (items[j]) found.set(`${gKey}\0${slice[j]}`, items[j]);
      }
    }
  }
  if (groups.size > 0 && !anySucceeded) return null;

  return perFile.map(({ file, hostID, ws, terminal, cands, outsideCwd, onActiveWs }) => {
    if (!file || !ws || !onActiveWs) return { unknown: true };
    const gKey = JSON.stringify([hostID, ws, terminal]);
    for (const p of cands) {
      const item = found.get(`${gKey}\0${p}`);
      if (item) {
        return { matchedPath: p, dir: Boolean(item.dir) };
      }
    }
    if (failedGroups.has(gKey)) return { unknown: true };
    return cands.length > 0 || outsideCwd ? { demote: true } : { unknown: true };
  });
}

export async function openLocalPath(file, { intent = navigationIntent(), pin = false } = {}) {
  try {
    if (!intent() || !file || typeof file !== 'object') return;
    const source = { hostID: file.hostID || activeHostID(), ws: file.ws, ctx: file.ctx };
    if (!file.hostID) file = { ...file, hostID: source.hostID };
    if (!app || file.ws !== app.wsId || !contextExists(app.ws, file.ctx)) throw new Error('来源工作区或上下文已关闭，请重新打开这条回复');
    const sameActiveHost = source.hostID === activeHostID();
    let targetFile = file;
    const primaryStatKey = file.path ? JSON.stringify([source.hostID, file.ws, file.path, file.terminal]) : '';
    let route = file.path ? await pathRoute(file) : null;
    const hasPrimaryStatus = primaryStatKey ? lastStatStatus.has(primaryStatKey) : false;
    let primaryStatus = hasPrimaryStatus ? lastStatStatus.get(primaryStatKey) : null;
    if (primaryStatKey) lastStatStatus.delete(primaryStatKey);
    if (!intent()) return;
    // Allow opening real files inside an Agent's creation-time out-of-workspace worktree (authorized via /api/download?terminal=...)
    // before falling back to workspaceProbeRoots so worktree files take priority over same-named main-repo files.
    if (route === null && file.path && file.terminal && (!sameActiveHost || isOutsideWorkspace(app.ws, file.path))
      && typeof clientFor === 'function' && typeof fileURL === 'function') {
      try {
        const headRes = await clientFor(source.hostID).fetch(fileURL({ ...file, hostID: source.hostID }, 'download', { leaf: true }), { method: 'HEAD', credentials: 'same-origin' });
        if (!intent()) return;
        if (headRes?.ok) {
          route = previewsPath(file.path, inNativeShell()) ? 'preview' : 'code';
        } else if (headRes?.status === 404) {
          primaryStatus = 404;
        }
      } catch { /* fall through */ }
    }
    if (route === null && file.relPath && sameActiveHost) {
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
      // Only treat explicit non-relative paths (/abs/... or ~/...) as intentional outside-workspace paths;
      // relative tokens whose tentative cwd join missed are simply non-existent files in this workspace.
      if (file.path && !file.relPath) {
        let status = primaryStatus;
        if (!hasPrimaryStatus && status === null && typeof apiFor(source.hostID)?.stat === 'function') {
          try {
            await apiFor(source.hostID).stat(file.ws, file.path);
            status = 0;
          } catch (err) {
            status = Number(err?.status) || 0;
          }
          if (!intent()) return;
        }
        if (status !== 404 && (status === 403 || (sameActiveHost && isOutsideWorkspace(app.ws, file.path)))) {
          if (typeof copyText === 'function') {
            const ok = await copyText(file.path, '该路径不在当前工作区目录内，已复制路径', { silentFail: true });
            if (ok === false && typeof toast === 'function') {
              toast('该路径不在当前工作区目录内', 'warn', {
                action: { label: '复制路径', run: () => copyText(file.path, '已复制路径') },
              });
            }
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

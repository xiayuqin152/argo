// Parallel-worktree merge precheck warnings on sidebar rows (featscan4 #5).
// The data comes from GET /api/worktrees/precheck (read-only git merge-tree
// plus same-file sets); this module only fetches, indexes worktree paths and
// registers one sidebar badge. Unmanaged, hand-started sessions are covered
// because the server reads Git state, not Argo runs.
import { h, bus } from './util.js';
import { app, hostFocused } from './state.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { extendSidebar } from './sidebar.js';
import { sameFileBadge, mergeBadge, warningsFor } from './worktree-precheck-model.js';

// hostID → project → path-indexed precheck. One small in-memory cache; the
// server itself caches merge-tree answers by commit pair.
const cache = new Map();
const inflight = new Map();
const pending = new Set();
const debouncers = new Map();

function index(result) {
  const byPath = new Map();
  for (const m of result?.merges || []) byPath.set(m.path, { merge: m });
  for (const w of result?.sameFiles || []) {
    for (const p of w.worktrees || []) {
      const row = byPath.get(p) || {};
      (row.sameFiles ||= []).push(w);
      byPath.set(p, row);
    }
  }
  return { byPath, warnings: Array.isArray(result?.warnings) ? result.warnings : [] };
}

// Only one workspace/project precheck is active on the focused host: a switch
// or project change clears that project's not-yet-fired debounce timer and
// aborts the in-flight request, so rapid switching cannot leave heavy
// merge-tree reads queued behind each other.
function supersede(hostID, wsId, keepKey) {
  for (const [key, d] of [...debouncers]) {
    if (d.hostID !== hostID || d.wsId !== wsId || key !== keepKey) {
      clearTimeout(d.timer);
      debouncers.delete(key);
      pending.delete(key);
    }
  }
  for (const [key, req] of [...inflight]) {
    if (req.hostID !== hostID || req.wsId !== wsId || key !== keepKey) {
      try { req.controller?.abort(); } catch { /* already settled */ }
      inflight.delete(key);
      pending.delete(key);
    }
  }
}

// refreshProject loads one project's precheck on the focused host. Coalesced:
// a burst of worktree frames triggers one fetch.
export function refreshPrecheck(projectId = app.ws?.projectId) {
  const hostID = activeHostID();
  const wsId = app.wsId;
  if (!projectId || !hostFocused(hostID)) { supersede(hostID, wsId, null); return; }
  const key = hostID + '\x00' + projectId;
  supersede(hostID, wsId, key);
  if (inflight.has(key)) { pending.add(key); return; }
  clearTimeout(debouncers.get(key)?.timer);
  const current = () => hostFocused(hostID) && app.wsId === wsId
    && (app.ws?.projectId ?? projectId) === projectId;
  const entry = { hostID, wsId, projectId, timer: 0 };
  entry.timer = setTimeout(async () => {
    if (debouncers.get(key) !== entry) return;
    debouncers.delete(key);
    if (!current()) return;
    const req = { controller: new AbortController(), hostID, wsId, projectId };
    inflight.set(key, req);
    try {
      const result = await apiFor(hostID).worktreePrecheck(projectId, '', { signal: req.controller.signal });
      if (req.controller.signal.aborted || !current()) return;
      const hostCache = cache.get(hostID) || new Map();
      hostCache.set(projectId, index(result));
      cache.set(hostID, hostCache);
      bus.emit('precheck-changed');
    } catch {
      // A failed precheck leaves the rows without pills; the worktrees dialog
      // shows the same failure explicitly.
    } finally {
      if (inflight.get(key) === req) {
        inflight.delete(key);
        if (pending.delete(key) && current()) refreshPrecheck(projectId);
      }
    }
  }, 400);
  debouncers.set(key, entry);
}

// entryFor returns the cached precheck row and the warnings that name this
// worktree path on this host. A warning-only entry is enough to show the
// sidebar that the same-file set is incomplete.
export function entryFor(path) {
  const hostCache = cache.get(activeHostID());
  if (!hostCache || !path) return null;
  for (const entry of hostCache.values()) {
    const row = entry.byPath.get(path) || null;
    const warnings = warningsFor(path, { warnings: entry.warnings });
    if (row || warnings.length) return { row, warnings };
  }
  return null;
}

function pill(badge) {
  if (!badge) return null;
  return h('span.count-pill.wt-pre-pill' + (badge.tone === 'warn' ? '.warn' : '.ok'), {
    title: badge.title, 'aria-hidden': 'true',
  }, badge.text);
}

extendSidebar({
  badge: (ws, it) => {
    if (ws.id !== app.wsId || !it?.path) return null;
    const found = entryFor(it.path);
    if (!found) return null;
    const { row, warnings } = found;
    const conflict = row?.merge ? mergeBadge({ path: it.path }, { merges: [row.merge] }) : null;
    const overlap = row ? sameFileBadge(it.path, { sameFiles: row.sameFiles || [] }) : null;
    const incomplete = warnings.length
      ? { tone: 'warn', text: '预检不完整', title: warnings.join('\n') }
      : null;
    const parts = [];
    if (conflict?.tone === 'warn') parts.push(conflict);
    else if (overlap) parts.push(overlap);
    if (incomplete) parts.push(incomplete);
    if (!parts.length) return null;
    const label = parts.map((b) => b.text).join(' · ');
    const el = parts.length === 1 ? pill(parts[0]) : h('span.wt-pre-pills', ...parts.map(pill));
    return { label, el };
  },
});

// Boot: once the workspace lists arrive, read the current project's precheck.
bus.on('workspace-lists', () => refreshPrecheck());
// The watch hub debounces git/file events into {type:"worktrees"} frames;
// main.js turns them into this bus event.
bus.on('worktrees-changed', () => refreshPrecheck());
bus.on('workspace', () => refreshPrecheck());
bus.on('hosts-removed', (ids) => {
  for (const id of ids || []) {
    cache.delete(id);
    for (const [key, d] of [...debouncers]) {
      if (d.hostID === id) {
        clearTimeout(d.timer);
        debouncers.delete(key);
        pending.delete(key);
      }
    }
    for (const [key, req] of [...inflight]) {
      if (req.hostID === id) {
        try { req.controller?.abort(); } catch { /* already settled */ }
        inflight.delete(key);
        pending.delete(key);
      }
    }
  }
});

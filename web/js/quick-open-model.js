// Pure rules of Quick Open (⌘P): query parsing, the recently opened list,
// matching and ranking. The picker module only builds DOM from these answers,
// so node tests cover the behaviour without a browser.
import { fuzzy } from './fuzzy.js';
import { store, basename } from './util.js';

export const RECENT_MAX = 50;
export const QUICK_LIMIT = 100;
const RECENT_BONUS = 1000;

// parseQuery splits the trailing :line off a query ("src/app.js:120"). A bare
// ":42" keeps an empty query (the recent list) and only sets the line.
export function parseQuery(raw) {
  const s = String(raw ?? '').trim();
  const m = /^(.*?):(\d+)$/.exec(s);
  if (!m) return { q: s.replace(/\\/g, '/'), line: 0 };
  return { q: m[1].replace(/\\/g, '/'), line: Number(m[2]) || 0 };
}

const rootsOf = (roots) => (roots || []).filter((r) => typeof r === 'string' && r).map((r) => r.replace(/\/+$/, '')).sort((a, b) => b.length - a.length);

// relativePath is the path inside the deepest root that holds it; a path in no
// root keeps its absolute form.
export function relativePath(path, roots) {
  for (const root of rootsOf(roots)) {
    if (path === root) return basename(path);
    if (path.startsWith(root + '/')) return path.slice(root.length + 1);
  }
  return path;
}

// entryOf is the row model for one absolute path: the name shown, the path
// relative to its deepest root, and that root.
export function entryOf(path, roots) {
  const sorted = rootsOf(roots);
  let root = '';
  for (const r of sorted) {
    if (path === r || path.startsWith(r + '/')) { root = r; break; }
  }
  return { path, name: basename(path), rel: relativePath(path, sorted), root };
}

// recentKey keeps one MRU per host and workspace; absolute paths are unique
// inside it and the picker filters to the current context's roots.
const recentKey = (hostID, ws) => `loom.quickOpen.recent.${hostID}|${ws}`;

export function readRecent(hostID, ws) {
  const list = store.get(recentKey(hostID, ws), []);
  return Array.isArray(list) ? list.filter((p) => typeof p === 'string' && p.startsWith('/')).slice(0, RECENT_MAX) : [];
}

// noteRecentFile records an opened file, newest first.
export function noteRecentFile(file) {
  if (!file?.path || !file.hostID || !file.ws) return;
  const key = recentKey(file.hostID, file.ws);
  const list = readRecent(file.hostID, file.ws).filter((p) => p !== file.path);
  list.unshift(file.path);
  store.set(key, list.slice(0, RECENT_MAX));
}

// rankFiles answers the picker: parsed query, the selected line, how many
// files matched and the top rows. An empty query lists recently opened files
// first, then the bounded file list in path order. A non-empty query is a
// fuzzy match on the relative path; a recently opened file outranks the same
// match that was never opened, and the fuzzy score keeps the filename and
// consecutive runs in front.
export function rankFiles(query, files, { limit = QUICK_LIMIT, recent = [] } = {}) {
  const { q, line } = parseQuery(query);
  const list = Array.isArray(files) ? files.filter((f) => f?.path) : [];
  if (!q) {
    const byPath = new Map(list.map((f) => [f.path, f]));
    const rows = [];
    const seen = new Set();
    for (const path of recent) {
      const f = byPath.get(path);
      if (!f || seen.has(path)) continue;
      rows.push({ ...f, recent: true, score: 0, pos: [] });
      seen.add(path);
    }
    for (const f of list) {
      if (seen.has(f.path)) continue;
      rows.push({ ...f, recent: false, score: 0, pos: [] });
    }
    return { q, line, total: list.length, items: rows.slice(0, limit) };
  }
  const recentAt = new Map(recent.map((p, i) => [p, i]));
  const scored = [];
  for (const f of list) {
    const m = fuzzy(q, f.rel || f.path);
    if (!m) continue;
    let score = m.score;
    const at = recentAt.get(f.path);
    if (at !== undefined) score += RECENT_BONUS - Math.min(at, RECENT_MAX - 1);
    scored.push({ ...f, recent: at !== undefined, score, pos: m.pos });
  }
  scored.sort((a, b) => b.score - a.score || a.rel.localeCompare(b.rel));
  return { q, line, total: scored.length, items: scored.slice(0, limit) };
}

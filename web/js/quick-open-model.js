// Pure rules of Quick Open (⌘P): query parsing, the recently opened list,
// matching and ranking. The picker module only builds DOM from these answers,
// so node tests cover the behaviour without a browser.
import { fuzzy } from './fuzzy.js';
import { store } from './util.js';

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

export function normalizeRoots(roots) {
  return (roots || [])
    .filter((r) => typeof r === 'string' && r)
    .map((r) => r.replace(/\/+$/, ''))
    .filter(Boolean)
    .sort((a, b) => b.length - a.length);
}

function fastBasename(p) {
  let end = p.length;
  while (end > 0 && p.charCodeAt(end - 1) === 47) end--;
  if (end === 0) return '';
  const idx = p.lastIndexOf('/', end - 1);
  return idx === -1 ? (end === p.length ? p : p.slice(0, end)) : p.slice(idx + 1, end);
}

// relativePath is the path inside the deepest root that holds it; a path in no
// root keeps its absolute form.
export function relativePath(path, roots) {
  for (const root of normalizeRoots(roots)) {
    if (path === root) return fastBasename(path);
    if (path.startsWith(root + '/')) return path.slice(root.length + 1);
  }
  return path;
}

// entryOfSorted builds one row model against pre-normalized roots (and optional
// `root + '/'` prefixes) without re-normalizing on every file.
export function entryOfSorted(path, sorted, prefixes) {
  const name = fastBasename(path);
  const list = sorted || [];
  for (let i = 0; i < list.length; i++) {
    const r = list[i];
    if (path === r) return { path, name, rel: name, root: r };
    const prefix = prefixes ? prefixes[i] : r + '/';
    if (path.startsWith(prefix)) return { path, name, rel: path.slice(prefix.length), root: r };
  }
  return { path, name, rel: path, root: '' };
}

// entryOf is the row model for one absolute path: the name shown, the path
// relative to its deepest root, and that root.
export function entryOf(path, roots) {
  return entryOfSorted(path, normalizeRoots(roots));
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
  const src = Array.isArray(files) ? files : [];
  if (!q) {
    const cap = Math.max(0, limit);
    const recentList = Array.isArray(recent) ? recent : [];
    const recentSet = recentList.length ? new Set(recentList) : null;
    const byPath = recentSet ? new Map() : null;
    let total = 0;
    for (let i = 0; i < src.length; i++) {
      const f = src[i];
      if (!f?.path) continue;
      total++;
      if (recentSet && recentSet.has(f.path)) byPath.set(f.path, f);
    }
    const items = [];
    const seen = recentSet ? new Set() : null;
    if (cap > 0) {
      if (byPath && byPath.size) {
        for (let i = 0; i < recentList.length && items.length < cap; i++) {
          const path = recentList[i];
          if (seen.has(path)) continue;
          const f = byPath.get(path);
          if (!f) continue;
          seen.add(path);
          items.push({ ...f, recent: true, score: 0, pos: [] });
        }
      }
      for (let i = 0; i < src.length && items.length < cap; i++) {
        const f = src[i];
        if (!f?.path || (seen && seen.has(f.path))) continue;
        items.push({ ...f, recent: false, score: 0, pos: [] });
      }
    }
    return { q, line, total, items };
  }
  const recentAt = new Map(recent.map((p, i) => [p, i]));
  const scored = [];
  for (let i = 0; i < src.length; i++) {
    const f = src[i];
    if (!f?.path) continue;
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

// Pure rules of Quick Open (⌘P): query parsing, the recently opened list,
// matching and ranking. The picker module only builds DOM from these answers,
// so node tests cover the behaviour without a browser.
import { fuzzy } from './fuzzy.js';
import { store } from './util.js';

export const RECENT_MAX = 50;
export const QUICK_LIMIT = 100;
const RECENT_BONUS = 1000;
const REL_COLLATOR = new Intl.Collator(undefined);
const entryMeta = new WeakMap();

function asciiMask(s, start) {
  let mask = 0;
  for (let i = start; i < s.length; i++) {
    const c = s.charCodeAt(i);
    if (c < 128) mask |= 1 << (c & 31);
  }
  return mask;
}

function buildMeta(target) {
  const relLower = target.toLowerCase();
  const base = relLower.lastIndexOf('/') + 1;
  const baseMask = asciiMask(relLower, base);
  let mask = baseMask;
  for (let i = 0; i < base; i++) {
    const c = relLower.charCodeAt(i);
    if (c < 128) mask |= 1 << (c & 31);
  }
  return { target, relLower, base, mask, baseMask };
}

function cacheEntryMeta(entry) {
  const meta = buildMeta(entry.rel || entry.path || '');
  entryMeta.set(entry, meta);
  return meta;
}

function metaOf(f) {
  const target = f.rel || f.path || '';
  const cached = entryMeta.get(f);
  if (cached && cached.target === target) return cached;
  const meta = buildMeta(target);
  entryMeta.set(f, meta);
  return meta;
}

function isBoundaryCode(c) {
  return c === 47 || c === 46 || c === 95 || c === 45 || c === 32 || c === 183;
}

// Zero-allocation fuzzy score matching fuzzy(q, s).score exactly.
function fuzzyScore(qNorm, qCpLen, qMask, t, base, baseMask) {
  const tLen = t.length;
  const at = t.indexOf(qNorm);
  if (at >= 0) {
    let score = 0;
    let prev = -2;
    for (let k = 0; k < qCpLen; k++) {
      const i = at + k;
      score += 1;
      if (i === prev + 1) score += 3;
      if (i === 0 || isBoundaryCode(t.charCodeAt(i - 1))) score += 2;
      if (i >= base) score += 2;
      prev = i;
    }
    return score - tLen * 0.01;
  }
  const qLen = qNorm.length;
  for (let pass = 0; pass < 2; pass++) {
    if (pass === 0 && (baseMask & qMask) !== qMask) continue;
    const start = pass === 0 ? base : 0;
    if (pass === 1 && base === 0) break;
    let qi = 0;
    let qCh = qNorm.charCodeAt(0);
    let score = 0;
    let prev = -2;
    for (let i = start; i < tLen; i++) {
      if (t.charCodeAt(i) === qCh) {
        score += 1;
        if (i === prev + 1) score += 3;
        if (i === 0 || isBoundaryCode(t.charCodeAt(i - 1))) score += 2;
        if (i >= base) score += 2;
        prev = i;
        qi++;
        if (qi === qLen) return score - tLen * 0.01;
        qCh = qNorm.charCodeAt(qi);
      }
    }
  }
  return NaN;
}

// Negative if `a` ranks before (is better than) `b`.
function compareBest(a, b) {
  if (a.score !== b.score) return b.score - a.score;
  const cmp = REL_COLLATOR.compare(a.rel, b.rel);
  return cmp !== 0 ? cmp : a.idx - b.idx;
}

// Max-heap in compareBest order so heap[0] is the worst among the top-K winners.
function heapSiftUp(heap, i) {
  const item = heap[i];
  while (i > 0) {
    const p = (i - 1) >> 1;
    if (compareBest(item, heap[p]) <= 0) break;
    heap[i] = heap[p];
    i = p;
  }
  heap[i] = item;
}

function heapSiftDown(heap, i) {
  const n = heap.length;
  const item = heap[i];
  while (true) {
    let worst = i;
    const l = (i << 1) + 1;
    const r = l + 1;
    if (l < n && compareBest(heap[l], item) > 0) worst = l;
    if (r < n && compareBest(heap[r], worst === i ? item : heap[worst]) > 0) worst = r;
    if (worst === i) break;
    heap[i] = heap[worst];
    i = worst;
  }
  heap[i] = item;
}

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
    if (path === r) {
      const entry = { path, name, rel: name, root: r };
      cacheEntryMeta(entry);
      return entry;
    }
    const prefix = prefixes ? prefixes[i] : r + '/';
    if (path.startsWith(prefix)) {
      const entry = { path, name, rel: path.slice(prefix.length), root: r };
      cacheEntryMeta(entry);
      return entry;
    }
  }
  const entry = { path, name, rel: path, root: '' };
  cacheEntryMeta(entry);
  return entry;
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
  const cap = Math.max(0, limit);
  const qNorm = q.replace(/\s+/g, '').toLowerCase();
  const qCpLen = [...qNorm].length;
  const qMask = asciiMask(qNorm, 0);
  let recentAt = null;
  if (Array.isArray(recent) && recent.length) {
    recentAt = new Map();
    for (let i = 0; i < recent.length; i++) recentAt.set(recent[i], i);
  }
  const heap = [];
  let total = 0;
  for (let i = 0; i < src.length; i++) {
    const f = src[i];
    if (!f?.path) continue;
    const meta = metaOf(f);
    if ((meta.mask & qMask) !== qMask) continue;
    let score = qNorm ? fuzzyScore(qNorm, qCpLen, qMask, meta.relLower, meta.base, meta.baseMask) : 0;
    if (score !== score) continue; // NaN = no match
    total++;
    if (cap === 0) continue;
    const at = recentAt ? recentAt.get(f.path) : undefined;
    if (at !== undefined) score += RECENT_BONUS - Math.min(at, RECENT_MAX - 1);
    const rel = f.rel || '';
    if (heap.length < cap) {
      heap.push({ f, rel, recent: at !== undefined, score, idx: i });
      heapSiftUp(heap, heap.length - 1);
    } else {
      const worst = heap[0];
      if (score < worst.score) continue;
      if (score === worst.score && REL_COLLATOR.compare(rel, worst.rel) >= 0) continue;
      worst.f = f;
      worst.rel = rel;
      worst.recent = at !== undefined;
      worst.score = score;
      worst.idx = i;
      heapSiftDown(heap, 0);
    }
  }
  heap.sort(compareBest);
  const items = new Array(heap.length);
  for (let i = 0; i < heap.length; i++) {
    const w = heap[i];
    const m = fuzzy(q, w.f.rel || w.f.path);
    items[i] = { ...w.f, recent: w.recent, score: w.score, pos: m ? m.pos : [] };
  }
  return { q, line, total, items };
}

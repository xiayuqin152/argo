// Pure rules for links and images inside a Markdown file preview: resolve a
// destination against the document (or its root), keep it inside the current
// context's folders, and read a line anchor (#L12 or :42). A remote URL is not a
// document target: it never becomes a local file path.

const SCHEME = /^[a-z][\w+.-]*:/i;
const ROOT_FILE_LINE_RE = /^[a-z][\w+.-]*\.[a-z][a-z0-9_]{0,9}:(\d{1,7})(?::(\d{1,5}))?(?:[-–](\d{1,7}))?$/i;
const PATH_LINE_SUFFIX_RE = /^(.*?):(\d{1,7})(?::(\d{1,5}))?(?:[-–](\d{1,7}))?$/;

function isRootFileLineAnchor(pathPart) {
  const m = ROOT_FILE_LINE_RE.exec(pathPart);
  if (!m) return false;
  const line = Number(m[1]);
  if (!(line > 0)) return false;
  if (m[3] !== undefined) {
    const endVal = Number(m[3]);
    if (m[2] !== undefined ? (endVal < Number(m[2]) && endVal < line) : endVal < line) return false;
  }
  return true;
}

function stripPathLineSuffix(pathPart) {
  const m = PATH_LINE_SUFFIX_RE.exec(pathPart);
  if (!m || !m[1] || m[1].endsWith('/')) return { cleanPath: pathPart, line: 0, col: 0, endLine: 0 };
  const line = Number(m[2]);
  const hasCol = m[3] !== undefined;
  const col = hasCol ? Number(m[3]) : 0;
  const hasEnd = m[4] !== undefined;
  const endVal = hasEnd ? Number(m[4]) : 0;
  if (!(line > 0) || (hasEnd && (hasCol ? (endVal < col && endVal < line) : endVal < line))) {
    return { cleanPath: pathPart, line: 0, col: 0, endLine: 0 };
  }
  const endLine = hasEnd ? (endVal >= line ? endVal : line) : 0;
  return { cleanPath: m[1], line, col, endLine };
}

// normalizePath joins and resolves . and .. without touching the filesystem.
// A path that climbs above / is refused (null).
export function normalizePath(p) {
  const parts = [];
  for (const seg of String(p || '').split('/')) {
    if (!seg || seg === '.') continue;
    if (seg === '..') { if (!parts.length) return null; parts.pop(); continue; }
    parts.push(seg);
  }
  return '/' + parts.join('/');
}

const dirOf = (p) => p.slice(0, Math.max(0, p.lastIndexOf('/'))) || '/';

// splitDest separates a Markdown destination into its path and fragment. A
// scheme, a protocol-relative URL, control characters or an over-long string
// is not a local destination. Query strings are not part of the file name.
export function splitDest(dest) {
  const s = String(dest || '');
  if (!s || s.length > 2048 || /[\x00-\x1f]/.test(s) || s.startsWith('//')) return null;
  const hash = s.indexOf('#');
  let path = hash >= 0 ? s.slice(0, hash) : s;
  const fragment = hash >= 0 ? s.slice(hash + 1) : '';
  const query = path.indexOf('?');
  if (query >= 0) path = path.slice(0, query);
  if (SCHEME.test(path) && !isRootFileLineAnchor(path)) return null;
  try { path = decodeURIComponent(path); } catch { return null; }
  if (/[\x00-\x1f]/.test(path) || path.startsWith('//')) return null;
  if (SCHEME.test(path) && !isRootFileLineAnchor(path)) return null;
  return { path, fragment };
}

// parseLineFragment parses GitHub-style and #line-N fragments:
// #L12, #L12C5, #L12-L20, #L12–L20, #L12C5-L20C8, #line-12.
export function parseLineFragment(fragment) {
  const raw = String(fragment || '');
  if (!raw) return null;
  const gh = /^L(\d{1,7})(?:C(\d{1,5}))?(?:[-–]L?(\d{1,7})(?:C\d{1,5})?)?$/i.exec(raw);
  if (gh) {
    const line = Number(gh[1]);
    if (!(line > 0)) return null;
    const col = gh[2] !== undefined ? Number(gh[2]) : 0;
    const hasEnd = gh[3] !== undefined;
    const endLine = hasEnd ? Number(gh[3]) : line;
    if (hasEnd && endLine < line) return null;
    return { line, col, endLine };
  }
  const ln = /^line-?(\d{1,7})$/i.exec(raw);
  if (ln) {
    const line = Number(ln[1]);
    return line > 0 ? { line, col: 0, endLine: line } : null;
  }
  return null;
}

// lineFromFragment reads GitHub-style line anchors: #L12, #L12-L20, #line-12.
export function lineFromFragment(fragment) {
  return parseLineFragment(fragment)?.line || 0;
}

// resolveDocPath is where a relative link or image in filePath points:
// another document of the same context, or the file itself for a #anchor.
// Roots are ordered deepest first by the caller; a target outside all of them
// is null (never opened), which also keeps ../ out of unrelated trees.
export function resolveDocPath(filePath, dest, roots) {
  const split = splitDest(dest);
  if (!split) return null;
  const normRoot = (r) => {
    const s = String(r || '');
    if (!s) return '';
    return s.replace(/\/+$/, '') || (s.startsWith('/') ? '/' : '');
  };
  const withinRoot = (p, r) => p === r || p.startsWith(r === '/' ? '/' : r + '/');
  const list = (roots || []).map(normRoot).filter(Boolean).sort((a, b) => b.length - a.length);
  const root = list.find((r) => withinRoot(filePath, r));
  if (!root) return null;
  const fragLine = lineFromFragment(split.fragment);
  if (!split.path) return { path: filePath, fragment: split.fragment, line: fragLine };
  const { cleanPath, line: suffixLine } = stripPathLineSuffix(split.path);
  const base = cleanPath.startsWith('/') ? root : dirOf(filePath);
  const joined = normalizePath(base + '/' + cleanPath.replace(/^\/+/, ''));
  if (!joined) return null;
  if (!list.some((r) => withinRoot(joined, r))) return null;
  return { path: joined, fragment: split.fragment, line: fragLine || suffixLine };
}

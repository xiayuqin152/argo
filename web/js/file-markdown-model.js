// Pure rules for links and images inside a Markdown file preview: resolve a
// destination against the document (or its root), keep it inside the current
// context's folders, and read a line anchor (#L12). A remote URL is not a
// document target: it never becomes a local file path.

const SCHEME = /^[a-z][\w+.-]*:/i;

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
  if (!s || s.length > 2048 || /[\x00-\x1f]/.test(s)) return null;
  if (SCHEME.test(s) || s.startsWith('//')) return null;
  const hash = s.indexOf('#');
  let path = hash >= 0 ? s.slice(0, hash) : s;
  const fragment = hash >= 0 ? s.slice(hash + 1) : '';
  const query = path.indexOf('?');
  if (query >= 0) path = path.slice(0, query);
  try { path = decodeURIComponent(path); } catch { return null; }
  return { path, fragment };
}

// lineFromFragment reads GitHub-style line anchors: #L12, #L12-L20, #line-12.
export function lineFromFragment(fragment) {
  const m = /^(?:L|line-?)(\d+)(?:-L?\d+)?$/i.exec(String(fragment || ''));
  return m ? Number(m[1]) : 0;
}

// resolveDocPath is where a relative link or image in filePath points:
// another document of the same context, or the file itself for a #anchor.
// Roots are ordered deepest first by the caller; a target outside all of them
// is null (never opened), which also keeps ../ out of unrelated trees.
export function resolveDocPath(filePath, dest, roots) {
  const split = splitDest(dest);
  if (!split) return null;
  const list = (roots || []).filter(Boolean).slice().sort((a, b) => b.length - a.length);
  const root = list.find((r) => filePath === r || filePath.startsWith(r + '/'));
  if (!root) return null;
  if (!split.path) return { path: filePath, fragment: split.fragment, line: lineFromFragment(split.fragment) };
  const base = split.path.startsWith('/') ? root : dirOf(filePath);
  const joined = normalizePath(base + '/' + split.path.replace(/^\/+/, ''));
  if (!joined) return null;
  if (!list.some((r) => joined === r || joined.startsWith(r + '/'))) return null;
  return { path: joined, fragment: split.fragment, line: lineFromFragment(split.fragment) };
}

import { codePath } from './path-tokens.js';
import { resolveTermPath } from './linkage.js';
import { splitDest, lineFromFragment } from './file-markdown-model.js';

const GIT_REF_LIKE_RE = /^(?:fix|feat|bugfix|hotfix|chore|refactor|perf|revert|origin|upstream|refs\/heads|refs\/tags)\/[A-Za-z0-9._/-]+$/;
const HAS_FILE_EXT_RE = /(?:^\/|\/)[\p{L}\p{N}_-]+$|\.[A-Za-z0-9_-]{1,12}$/u;

// A transcript's paths belong to the source captured for that message.
// Relative paths need its recorded cwd; the live terminal cwd is unrelated.
export function chatSourceFile(text, source, markdown = false) {
  if (!source?.hostID || !source.ws || !source.ctx) return null;
  let value = String(text), line = 0;
  const hash = value.indexOf('#');
  if (hash >= 0) {
    line = lineFromFragment(value.slice(hash + 1));
    if (!line) return null;
    value = value.slice(0, hash);
  }
  if (markdown) {
    const split = splitDest(value);
    if (split) value = split.path;
    else { try { value = decodeURIComponent(value); } catch { return null; } }
  }
  const token = codePath(value);
  if (!token || /^[a-z][\w+.-]*:/i.test(token.path) || token.path.includes('://')) return null;
  const isRelative = !token.path.startsWith('/') && !token.path.startsWith('~/');
  if (!markdown && isRelative) {
    const base = token.path.split('/').pop() || '';
    const hasDotOrExt = base.startsWith('.') || /\.[A-Za-z0-9_-]{1,12}$/.test(base);
    const hasExplicitRelPrefix = token.path.startsWith('./') || token.path.startsWith('../');
    const effectiveLine = line || token.line;
    if (!hasDotOrExt && !effectiveLine && !hasExplicitRelPrefix) {
      // Reject shell commands containing spaces (`git push origin/master`), common MIME types
      // (`application/json`), and standard Git branch/ref names (`fix/bugfix-...`, `origin/master`),
      // while letting legitimate extensionless repo paths (`src/Makefile`, `cmd/argo`, `web/js`)
      // proceed to `/api/stats` existence probing.
      if (/\s/.test(token.path) || GIT_REF_LIKE_RE.test(token.path) || /^(?:text|application|image|audio|video|multipart|font)\/[a-z0-9.+-]+$/i.test(token.path)) {
        return null;
      }
    }
  }
  const path = resolveTermPath(token.path, source.cwd, source.home || '');
  if (!path && !isRelative) return null;
  const result = {
    hostID: source.hostID,
    ws: source.ws,
    ctx: source.ctx,
    terminal: source.terminal,
    path: path || '',
    line: line || token.line,
    column: token.col,
  };
  if (isRelative) result.relPath = token.path;
  return result;
}

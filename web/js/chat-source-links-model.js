import { codePath } from './path-tokens.js';
import { resolveTermPath } from './linkage.js';
import { splitDest, lineFromFragment } from './file-markdown-model.js';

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

// Pure rules of the terminal file-path menu and code peek (FT3-02, FT31-02),
// apart from the DOM so node can test them.
import { sizeText } from './checkpoints-model.js';

// relativePath is abs below the deepest workspace root holding it, or null.
export function relativePath(abs, roots) {
  let best = null;
  for (const r of roots || []) if ((abs === r || abs.startsWith(r.replace(/\/+$/, '') + '/')) && (!best || r.length > best.length)) best = r;
  if (best === null || abs === best) return null;
  return abs.slice(best.replace(/\/+$/, '').length + 1);
}

export const PEEK_RADIUS = 5;

// peekWindow picks line n (1-based) and PEEK_RADIUS lines around it from the
// lines of a file head. complete says the head is the whole file; a line past
// an incomplete head is out of reach, past a complete one it does not exist.
export function peekWindow(lines, n, complete, radius = PEEK_RADIUS) {
  if (n > lines.length) return { problem: complete ? `文件只有 ${lines.length} 行，没有第 ${n} 行` : `第 ${n} 行在文件开头 1 MiB 之外，无法速览` };
  const from = Math.max(1, n - radius), to = Math.min(lines.length, n + radius);
  return { from, to, lines: lines.slice(from - 1, to) };
}

// ---------- directory zip (FT131-03) ----------

// dirZipURL is the plain-Web download; files/bytes are the confirmed plan.
export function dirZipURL({ ws, path, terminal }, plan) {
  const q = new URLSearchParams({ ws, path, files: String(plan.files), bytes: String(plan.bytes) });
  if (terminal) q.set('terminal', terminal);
  return `/api/download/dir?${q}`;
}

// What the page asks before a large zip (loomd says when: plan.confirm).
export const dirConfirmText = (plan) => `「${plan.name}」会有 ${plan.files} 个文件，共 ${sizeText(plan.bytes)}，打包和传输都会比较久。`;

// skippedText is appended to the done toast; loomd counts every entry it left out.
export const skippedText = (n) => (n > 0 ? `；跳过 ${n} 项（指向目录外的软链接、非普通文件或读不了的文件）` : '');

// The command palette's pure rules (palette.js uses them; node-testable).
import { matchEntry } from './command-meta.js';

// Workspace names and their owning project share one search row. The caller's
// lists are the focused host's visible catalog; stamped foreign rows never join
// by a bare project/workspace ID. An empty query keeps the existing MRU list.
export function workspaceMatches(q, workspaces, projects, hostID) {
  q = q.trim();
  if (!q) return [];
  const onHost = (row) => !row.hostID || row.hostID === hostID;
  const scopedProjects = projects.filter(onHost);
  const byProject = new Map(scopedProjects.map((p) => [p.id, p]));
  const names = new Map();
  for (const p of scopedProjects) names.set(p.name, (names.get(p.name) || 0) + 1);
  const rows = [];
  for (const ws of workspaces.filter(onHost)) {
    const project = byProject.get(ws.projectId);
    if (!project) continue;
    const projectLabel = names.get(project.name) > 1 ? `${project.name} (${project.id})` : project.name;
    const label = `${ws.name} · ${projectLabel}`;
    const match = matchEntry(q, label);
    if (match) rows.push({ ws, projectLabel, label, ...match });
  }
  return rows.sort((a, b) => b.score - a.score);
}

// FT53-01: command mode starts with 「>」, or the 「》」「＞」 a Chinese IME
// types for ⇧. — fixed is the value with the sign made half-width (null when
// it already is, or when this is not command mode).
const SIGNS = ['>', '》', '＞'];
export function commandPrefix(v) {
  const s = String(v || '');
  if (!SIGNS.includes(s[0])) return { command: false, query: s.trim(), fixed: null };
  return { command: true, query: s.slice(1).trim(), fixed: s[0] === '>' ? null : '>' + s.slice(1) };
}

// FT58-01: ⌘K ↵ goes back to where the user just was. With no query the
// list is most-recent first, so its first row is where they are now: start
// on the next one (VS Code ⌃R, macOS ⌘Tab). A query starts on the best match.
export const initialSelection = (rows, q) => (!q && rows.length > 1 && rows[0]?.cur ? 1 : 0);

// FT78-01: rows that cannot run right now (`why` set) go after the ones that
// can; with a query, by score inside each part.
// WOW-05: a bare 「>」 lists, under small headings, what the user ran here
// lately (`recent`, newest first, RECENT_SHOWN of them), then the common
// commands (新建项目 first while there is no project), then the rest by
// category in registry order, then the rows that cannot run. A command shows
// once, in the first group that has it. Rows come back as copies with `group`.
export const RECENT_SHOWN = 5;
export const COMMON_COMMANDS = ['newAgent', 'newTerminal', 'switchContext', 'overview', 'settingsPanel', 'usageStats'];
export function orderCommandRows(rows, q, { recent = [], noProject = false } = {}) {
  const byScore = (a, b) => b.score - a.score;
  const on = rows.filter((r) => !r.why), off = rows.filter((r) => r.why);
  if (q) return [...on.sort(byScore), ...off.sort(byScore)];
  const byId = new Map(on.map((r) => [r.id, r]));
  const out = [], used = new Set();
  const put = (r, group) => { if (r && !used.has(r.id)) { used.add(r.id); out.push({ ...r, group }); } };
  recent.filter((id) => byId.has(id)).slice(0, RECENT_SHOWN).forEach((id) => put(byId.get(id), '最近用过'));
  (noProject ? ['newProject', ...COMMON_COMMANDS] : COMMON_COMMANDS).forEach((id) => put(byId.get(id), '常用'));
  // Categories keep their registry order whatever the recent list holds.
  const cats = new Map();
  for (const r of on) { const c = r.category || '其他'; if (!cats.has(c)) cats.set(c, []); cats.get(c).push(r); }
  for (const [c, list] of cats) list.forEach((r) => put(r, c));
  off.forEach((r) => put(r, '现在不可用'));
  return out;
}

// The recently run palette commands, newest first, `id` moved to the front.
export const RECENT_KEPT = 20;
export const pushRecent = (list, id) => [id, ...(Array.isArray(list) ? list : []).filter((x) => x !== id && typeof x === 'string')].slice(0, RECENT_KEPT);

// FT58-02: 「回到上一个上下文」 — the newest entry of the recently-used list
// (`<wsId>|<ctx>`, newest first, palette.js touchMru) that is not where the
// user is and still exists, in any workspace. Every switch moves the target to
// the front, so pressing it again flips back.
export function previousContext(mru, { wsId, ctx, exists }) {
  for (const k of mru || []) {
    const i = typeof k === 'string' ? k.indexOf('|') : -1;
    if (i <= 0) continue;
    const w = k.slice(0, i), c = k.slice(i + 1);
    if (!c || (w === wsId && c === ctx) || !exists(w, c)) continue;
    return { wsId: w, ctx: c };
  }
  return null;
}

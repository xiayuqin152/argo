// 每日回顾 row targets and the once-a-day 「昨天没做完」 hint (WF-19). Pure
// module (node-testable).
import { taggedName } from './sidebar-model.js';
import { addDays, dateIn } from './tz.js';
import { noteList } from './self-notes-model.js';

// The place a review row opens: an Agent (its live terminal, else its native
// session) or a background task (its read-only process pane). Null for rows
// without an identity.
export function rowTarget(row) {
  if (!row || typeof row.id !== 'string' || !row.id) return null;
  const ws = row.workspaceId || '';
  if (row.kind === 'task') return { kind: 'task', id: row.id, ws };
  if (row.kind === 'agent') return { kind: 'agent', id: row.id, ws, engine: row.engine || '', session: row.session || '' };
  return null;
}

// FT24-01: a requirement row opens the background task that completed it;
// the server sends task only when that task's record exists.
export function requirementTarget(q) {
  return q?.task ? rowTarget({ kind: 'task', id: q.task, workspaceId: q.workspaceId }) : null;
}

// FT24-02: the copy without the 合入 subjects the user unticked. Each item
// carries its exact Markdown line; one occurrence is dropped per unticked
// item, so two commits with the same subject stay distinct.
export function markdownWithout(markdown, lines) {
  if (!lines?.length) return markdown;
  const drop = new Map();
  for (const l of lines) drop.set(l, (drop.get(l) || 0) + 1);
  return markdown.split('\n').filter((l) => {
    const n = drop.get(l);
    if (!n) return true;
    drop.set(l, n - 1);
    return false;
  }).join('\n');
}

// What a day left for the user: rows still waiting for them (an answer, or a
// finished turn to read: 「等你看结果」, US-05), Agents whose own plan has
// open steps and whatever the user left a note on (FT44-04). One Agent
// counts once even when it is several of these.
export function unfinishedCount(report, notes = null) {
  const keys = new Set();
  for (const w of report?.workspaces || []) {
    for (const a of [...(w.agents || []), ...(w.tasks || [])]) if (a.state === 'waiting' || a.state === 'idle') keys.add(`${a.kind}:${a.id}`);
  }
  for (const t of report?.todos || []) keys.add(`${t.kind}:${t.id}`);
  for (const n of noteList(notes)) keys.add(n.kind === 'agent' ? `agent:${n.run}` : `note:${n.ws}\u0000${n.name}`);
  return keys.size;
}

// FT44-04: the review's 「留给自己的话」, every note newest first. An Agent
// note carries the review's row for its run when the window has one (state,
// jump target); the row then leaves its own section, so it is listed once.
export function notedRows(report, notes) {
  const rows = new Map();
  for (const w of report?.workspaces || []) for (const a of w.agents || []) rows.set(a.id, a);
  return noteList(notes).map((n) => (n.kind === 'agent' ? { ...n, row: rows.get(n.run) || null } : n));
}

export const HINT_KEY = 'loom.digestHintDay';
// The hint's read record has the same shape as OR-012's seen warnings, but it
// is per day across tabs and reloads (localStorage), not per tab session: the
// first page opened today shows it, later ones and reloads do not.
export function hintDue(day, storage = globalThis.localStorage, key = HINT_KEY) {
  try { return storage?.getItem(key) !== day; } catch { return false; }
}
export function lastHint(storage = globalThis.localStorage, key = HINT_KEY) {
  try { return storage?.getItem(key) || ''; } catch { return ''; }
}
export function markHint(day, storage = globalThis.localStorage, key = HINT_KEY) {
  try { storage?.setItem(key, day); } catch { /* no storage: hintDue already reports false */ }
}

// FT143-03: a review row's name: its title, then loomd's suffix for
// same-titled Agents of the workspace (internal/nametags, the sidebar's rule).
export const rowName = (a) => taggedName(a.title, a.nameTag);

// FT148-02: the hint's window. It starts on the day the hint last ran (that
// day's work was not reviewed yet), at most 7 days back, and ends with
// yesterday; never hinted means yesterday. today and last are YYYY-MM-DD in
// the user's zone. null when the hint already ran today.
const WEEKDAYS = ['周日', '周一', '周二', '周三', '周四', '周五', '周六'];
export function hintRange(last, today) {
  const to = addDays(today, -1);
  if (last && last >= today) return null;
  let from = last && last <= to ? last : to;
  if (from < addDays(today, -7)) from = addDays(today, -7);
  const days = Math.round((Date.parse(today) - Date.parse(from)) / 86400000);
  const label = from === to ? '昨天'
    : days <= 6 ? `${WEEKDAYS[new Date(from + 'T00:00:00Z').getUTCDay()]}以来`
      : `${from.slice(5)} 以来`;
  return { from, to, label };
}

// FT148-02: a present report (the user is back) re-checks the hint when the
// user's day has changed since the last check; checked is { zone, day } of
// that check ('' before the first one).
export function recheckDue(checked, now = new Date()) {
  if (!checked?.zone || !checked.day) return true;
  return dateIn(checked.zone, now) !== checked.day;
}

// FT4-05 with WF-22: 「提交与对外操作」 is every Agent or task of the
// workspace with commits or with external/destructive commands in the
// window (internal/digest Outgoing), in the report's order.
export function outgoing(w) {
  return [...(w?.agents || []), ...(w?.tasks || [])].filter((a) => (a.effects || []).length || a.commits > 0);
}

// 「推送到远端 ×2、强制推送 ×1」 in first-seen order (internal/digest EffectCounts).
export function effectCounts(list) {
  const n = new Map();
  for (const e of list || []) n.set(e.what, (n.get(e.what) || 0) + 1);
  return [...n].map(([what, k]) => `${what} ×${k}`).join('、');
}

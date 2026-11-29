// UD-05: retire Agents that sat idle for a day. Pure parts: who is idle, and
// carrying out a confirmed list against the state at that moment. The page
// lists them first and the user confirms; nothing retires on its own.
import { uiStatus, sinceOf } from './agentstate.js';

export const IDLE_RETIRE_MS = 24 * 3600e3;
const DAY = 86400e3;

// Idle: finished (done / interrupted / never started), its terminal still
// open, no background command still running (BG152-01: closing the terminal
// would kill a dev server or a load test the turn left behind), and nothing
// happened for at least `minMs` (since the state began, else since the run
// was created).
export function idleSince(a) {
  const s = sinceOf(a);
  if (s) return s;
  const c = Date.parse(a?.created || '');
  return Number.isFinite(c) ? c : 0;
}
export function isIdle(a, now = Date.now(), minMs = IDLE_RETIRE_MS) {
  if (!a?.terminal || !a.run) return false;
  const st = uiStatus(a);
  if (st !== 'done' && st !== 'interrupted' && st !== 'idle') return false;
  if (a.backgroundCommands > 0) return false;
  const t = idleSince(a);
  return !!t && now - t >= minMs;
}

// byWs: Map wsId → cards; wsName: id → name. Oldest first.
export function idleAgents(byWs, wsName = () => '', now = Date.now(), minMs = IDLE_RETIRE_MS) {
  const out = [];
  for (const [ws, list] of byWs || []) {
    for (const a of list || []) {
      if (!isIdle(a, now, minMs)) continue;
      out.push({ ws, workspace: wsName(ws) || ws, run: a.run, terminal: a.terminal, title: a.title || a.profile || 'Agent', since: idleSince(a), days: Math.floor((now - idleSince(a)) / DAY) });
    }
  }
  return out.sort((x, y) => x.since - y.since);
}

// Carries out the confirmed list. Each entry is checked again against the
// cards as they are now (current(run) → card or null): one that started
// working, got a question or was closed after the list was shown is skipped,
// not closed. A failed close does not stop the others; 404 counts as closed.
export async function retireConfirmed(list, { current, close, now = () => Date.now(), minMs = IDLE_RETIRE_MS }) {
  const result = { closed: [], skipped: [], failed: [] };
  for (const it of list || []) {
    const a = current(it.run);
    if (!a || a.terminal !== it.terminal || !isIdle(a, now(), minMs)) { result.skipped.push(it); continue; }
    try { await close(it.terminal); result.closed.push(it); }
    catch (e) {
      if (e?.status === 404) result.closed.push(it);
      else result.failed.push({ ...it, error: e?.message || String(e) });
    }
  }
  return result;
}

// Claude agents --json (v1.26). These jobs are observed separately from Loom's
// managed runs; their id is an attach handle, never a Loom run/session id.
import { contextOf } from './contexts.js';

export const backgroundProfiles = (profiles) => profiles.filter((p) => p.engine === 'claude' && p.available && !p.hidden);

export function backgroundState(s) {
  if (s.state) return ({ working: 'working', blocked: 'waiting', done: 'done', failed: 'error', stopped: 'interrupted' })[s.state] || 'unknown';
  return ({ busy: 'working', waiting: 'waiting', idle: 'idle' })[s.status] || 'unknown';
}

// Merge without changing the managed-agent map. Background jobs also bring a
// repository out of "more repositories" and give its context an attention dot.
export function withBackground(managed, ws, snapshot, { unknown = false } = {}) {
  const result = new Map([...managed].map(([key, list]) => [key, [...list]]));
  const seen = new Set();
  for (const s of snapshot?.sessions || []) {
    const ctx = contextOf(ws, s.cwd);
    if (!ctx || !s.id || seen.has(s.id)) continue;
    seen.add(s.id);
    const a = { run: 'background:' + JSON.stringify([snapshot.profile, s.id]), profile: snapshot.profile,
      title: s.name || `后台会话 ${s.id}`, state: unknown ? 'unknown' : backgroundState(s), background: s };
    if (!result.has(ctx)) result.set(ctx, []);
    result.get(ctx).push(a);
  }
  return result;
}

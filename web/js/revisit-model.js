// N4 (D62): coming back to a workspace this page has already shown. Its
// terminal panes stayed in the pool with their sockets receiving output
// (termpool.js), so the page can draw them at once from the list it had when
// it left, and correct in place when GET /api/terminals?ws answers. That is
// only done when the first frame cannot be incomplete: every terminal the
// saved layout places must still have a pane in the pool. Otherwise (first
// visit, last read failed, a pane gone from the pool) the switch keeps the
// explicit 「正在读取终端…」 state.
//
// A released pane still belongs to the pool: the LRU budget dropped its xterm
// and socket but kept the pane and its slot. It is present for the first frame
// and revives (one replay) on demand, so one released member of a large team no
// longer forces the whole workspace back to the loading state. A terminal the
// pool no longer holds at all is what keeps the loading state.

// Terminal ids a saved split tree places (current {k, id} and old {t} leaves).
export function terminalLeaves(n) {
  if (!n || typeof n !== 'object') return [];
  if (n.t) return [n.t];
  if (n.k) return n.k === 'terminal' && n.id ? [n.id] : [];
  return [...terminalLeaves(n.a), ...terminalLeaves(n.b)];
}

// cached: the workspace's terminal infos when the page left it, or nothing.
// contexts: its saved layout (app.ui.contexts). present(id): the pool still
// holds a pane for that terminal (live, or released pending a revive). Returns
// the infos to show now, or null for the loading state.
export function revisitList({ cached, contexts, present }) {
  if (!Array.isArray(cached)) return null;
  const list = cached.filter((t) => t?.id && present(t.id));
  if (!list.length) return null;
  const ids = new Set(list.map((t) => t.id));
  for (const c of Object.values(contexts || {})) {
    for (const tab of Array.isArray(c?.tabs) ? c.tabs : []) {
      if (terminalLeaves(tab?.tree).some((id) => !ids.has(id))) return null;
    }
  }
  return list;
}

// FT63-01: the workspace on screen reads its list again. terms: its terminal
// infos (app.terms); ready: its last list was confirmed. Returns the infos it
// stays drawn with, or null for the loading state (never confirmed, a failed
// read, nothing to keep, a pane released).
export function holdList({ ready, terms, live }) {
  if (!ready || !Array.isArray(terms) || !terms.length) return null;
  return terms.every((t) => t?.id && live(t.id)) ? terms : null;
}

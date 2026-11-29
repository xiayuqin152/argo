// 沿用另一台 Mac 的布局 (FT28-03). Pure rules (node --test) for the part of a
// workspace layout that goes to loomd and back to another Mac:
//   * only tabs, splits and terminal/Agent references cross; sizes, the
//     editor, browser/phone/log panes and every other field stay on this Mac;
//   * the other device's copy is rebuilt through the same whitelist on the
//     way in (it came over the network);
//   * an offer needs a newer copy, a live terminal in it and a different
//     arrangement; each copy is offered once;
//   * applying drops references to terminals that are gone and keeps this
//     Mac's local-only panes in their own tabs.

// Leaves whose identity lives on the remote host.
export const SYNC_LEAF_KINDS = new Set(['terminal', 'agent-session', 'transcript']);
const MAX_DEPTH = 24;
const MAX_TABS = 200;
const MAX_CONTEXTS = 200;
const plain = (v) => !!v && typeof v === 'object' && !Array.isArray(v);
const goodId = (v) => typeof v === 'string' && v.length > 0 && v.length <= 400 && !/[\x00-\x1f\x7f]/.test(v);

// A split tree with only synced leaves ({k, id, run?, view?}); null when
// nothing synced is left. Unknown shapes are dropped, never guessed.
function syncTree(n, depth = 0) {
  if (!plain(n) || depth > MAX_DEPTH) return null;
  if (typeof n.k === 'string') {
    if (!SYNC_LEAF_KINDS.has(n.k) || !goodId(n.id)) return null;
    const leaf = { k: n.k, id: n.id };
    if (goodId(n.run)) leaf.run = n.run;
    if (goodId(n.view)) leaf.view = n.view;
    return leaf;
  }
  const a = syncTree(n.a, depth + 1), b = syncTree(n.b, depth + 1);
  if (!a || !b) return a || b;
  const r = Number.isFinite(n.r) && n.r > 0 && n.r < 1 ? n.r : 0.5;
  return { d: n.d === 'v' ? 'v' : 'h', r, a, b };
}

// The tree with every synced leaf removed (what only this Mac can show).
function localTree(n) {
  if (!plain(n)) return null;
  if (typeof n.k === 'string') return SYNC_LEAF_KINDS.has(n.k) ? null : n;
  const a = localTree(n.a), b = localTree(n.b);
  if (!a || !b) return a || b;
  return { ...n, a, b };
}

const leafKey = (n) => `${n.k}:${n.id}`;
const leaves = (n) => (!n ? [] : n.k ? [n] : [...leaves(n.a), ...leaves(n.b)]);

// The synced part of a page UI record (or of another device's copy):
// {ctx, contexts: {key: {tabs: [{id, tree, focus}], active}}}.
export function syncLayout(ui) {
  if (!plain(ui)) return null;
  const contexts = {};
  let n = 0;
  for (const [key, c] of Object.entries(plain(ui.contexts) ? ui.contexts : {})) {
    if (n >= MAX_CONTEXTS) break;
    if (!goodId(key) || !plain(c) || !Array.isArray(c.tabs)) continue;
    const tabs = [], ids = new Set(), seen = new Set();
    for (const t of c.tabs.slice(0, MAX_TABS)) {
      if (!plain(t) || !goodId(t.id) || ids.has(t.id)) continue;
      const tree = syncTree(t.tree);
      // A leaf in two tabs would be two panes for one terminal.
      if (!tree || leaves(tree).some((l) => seen.has(leafKey(l)))) continue;
      for (const l of leaves(tree)) seen.add(leafKey(l));
      const keys = leaves(tree).map(leafKey);
      ids.add(t.id);
      tabs.push({ id: t.id, tree, focus: keys.includes(t.focus) ? t.focus : keys[0] });
    }
    if (!tabs.length) continue;
    contexts[key] = { tabs, active: ids.has(c.active) ? c.active : tabs[0].id };
    n += 1;
  }
  return { ctx: goodId(ui.ctx) && contexts[ui.ctx] ? ui.ctx : null, contexts };
}

// Only terminals in `live` (a Set of ids) stay; null live keeps them all.
function liveTree(n, live) {
  if (!n) return null;
  if (n.k) return n.k !== 'terminal' || !live || live.has(n.id) ? n : null;
  const a = liveTree(n.a, live), b = liveTree(n.b, live);
  if (!a || !b) return a || b;
  return { ...n, a, b };
}

// What a save must publish: the arrangement, not which tab has focus.
export function syncFingerprint(snap, live = null) {
  if (!snap) return '';
  const out = [];
  for (const key of Object.keys(snap.contexts).sort()) {
    const tabs = snap.contexts[key].tabs.map((t) => [t.id, liveTree(t.tree, live)]).filter(([, tree]) => tree);
    if (tabs.length) out.push([key, tabs]);
  }
  return JSON.stringify(out);
}

const countTerminals = (snap, live) => {
  let total = 0, alive = 0;
  for (const c of Object.values(snap.contexts)) for (const t of c.tabs) for (const l of leaves(t.tree)) {
    if (l.k !== 'terminal') continue;
    total += 1;
    if (live.has(l.id)) alive += 1;
  }
  return { total, alive };
};

export const offerKey = (o) => `${o.device}@${o.savedAt}`;

// The other device's copy to offer, or null. devices: GET …/layouts;
// self: this Mac's device id; since: when this Mac's own arrangement last
// changed (its own copy, else its local save time); offered: the key already
// offered for this workspace; live: ids of the workspace's terminals now.
export function pickOffer({ devices, self, since = 0, offered = '', live, ui }) {
  if (!Array.isArray(devices) || !(live instanceof Set)) return null;
  const own = devices.find((d) => d?.device === self);
  const mine = Number.isFinite(own?.savedAt) ? own.savedAt : since;
  let best = null;
  for (const d of devices) {
    if (!d || d.device === self || typeof d.device !== 'string' || !Number.isFinite(d.savedAt)) continue;
    if (d.savedAt <= mine || (best && d.savedAt <= best.savedAt)) continue;
    best = d;
  }
  if (!best || offerKey(best) === offered) return null;
  const layout = syncLayout(best.layout);
  if (!layout) return null;
  const { total, alive } = countTerminals(layout, live);
  if (!alive) return null;
  if (syncFingerprint(layout, live) === syncFingerprint(syncLayout(ui), live)) return null;
  return { device: best.device, savedAt: best.savedAt, layout, alive, total };
}

// The page UI after taking `layout` (a syncLayout result): its tabs replace
// this Mac's synced tabs in each context it names, terminals not in `live`
// are left out, and this Mac's local-only panes stay as tabs after them.
// Contexts it does not name and every other field are unchanged.
export function applySyncLayout(ui, layout, live) {
  const contexts = { ...(plain(ui?.contexts) ? ui.contexts : {}) };
  let skipped = 0;
  for (const [key, c] of Object.entries(layout.contexts)) {
    const tabs = [], ids = new Set();
    for (const t of c.tabs) {
      skipped += leaves(t.tree).filter((l) => l.k === 'terminal' && !live.has(l.id)).length;
      const tree = liveTree(t.tree, live);
      if (!tree) continue;
      const keys = leaves(tree).map(leafKey);
      ids.add(t.id);
      tabs.push({ id: t.id, tree, focus: keys.includes(t.focus) ? t.focus : keys[0] });
    }
    const local = plain(contexts[key]) ? contexts[key] : { tabs: [], active: null, lastRoot: null };
    for (const t of Array.isArray(local.tabs) ? local.tabs : []) {
      const tree = localTree(t?.tree);
      if (!tree) continue;
      const id = ids.has(t.id) ? `${t.id}-local` : t.id;
      const keys = leaves(tree).map(leafKey);
      ids.add(id);
      tabs.push({ ...t, id, tree, focus: keys.includes(t.focus) ? t.focus : keys[0] });
    }
    contexts[key] = { ...local, tabs, active: ids.has(c.active) ? c.active : tabs[0]?.id || null };
  }
  const ctx = layout.ctx && contexts[layout.ctx]?.tabs?.length ? layout.ctx : ui?.ctx ?? null;
  return { ui: { ...ui, contexts, ctx }, skipped };
}

// Sends this Mac's copy of each workspace (one per page). Until a
// workspace's open check has set its baseline, its saves are not sent: the
// save that follows reading the terminal list only reconciles and must not
// look like a newer arrangement. After that a save is sent when its
// arrangement differs from the last one sent, debounced. A failed send is
// retried after retryMs with the same savedAt (a newer save replaces it); an
// answer that cannot change by retrying (400, 404, 409) stops this
// workspace's sends for the page session. rebase(id) drops what is pending
// and makes the next save the baseline (an undone apply is not published).
export function createLayoutPublisher({ put, delayMs = 2000, retryMs = 15000, now = Date.now, schedule = setTimeout, cancel = clearTimeout }) {
  const all = new Map();
  const state = (id) => {
    if (!all.has(id)) all.set(id, { base: null, pending: null, timer: 0, busy: false, stopped: false, rebase: false, generation: 0 });
    return all.get(id);
  };
  const arm = (s, id, ms) => { cancel(s.timer); s.timer = schedule(() => { s.timer = 0; void send(id); }, ms); };
  async function send(id) {
    const s = state(id);
    if (!s.pending || s.busy || s.stopped) return;
    const p = s.pending;
    const generation = s.generation;
    s.busy = true;
    try {
      await put(id, p.savedAt, p.layout);
      if (s.pending === p) s.pending = null;
      // Undo establishes a new baseline even while this PUT is in flight.
      // Its old reply must not make the next unchanged save publish the undo.
      if (s.generation === generation) s.base = p.fp;
    } catch (e) {
      if ([400, 404, 409].includes(e?.status)) { s.stopped = true; s.pending = null; } else if (s.pending === p) arm(s, id, retryMs);
    } finally { s.busy = false; }
    if (s.pending && s.pending !== p) arm(s, id, delayMs);
  }
  return {
    baseline(id, layout) { const s = state(id); s.base = syncFingerprint(layout); },
    // An open check found no copy of this Mac: send the current one as of
    // its last local save.
    seed(id, layout, savedAt) {
      const s = state(id);
      if (s.stopped || !(savedAt > 0)) return;
      s.pending = { layout, fp: syncFingerprint(layout), savedAt };
      void send(id);
    },
    saved(id, layout) {
      const s = all.get(id);
      if (!s || s.base === null || s.stopped || !layout) return false;
      const fp = syncFingerprint(layout);
      if (s.rebase) { s.rebase = false; s.base = fp; return false; }
      if (fp === (s.pending?.fp ?? s.base)) return false;
      // A send in flight can still replace base; keep the return move queued
      // until that send settles. Only an unsent change can be cancelled here.
      if (fp === s.base && !s.busy) { s.pending = null; cancel(s.timer); s.timer = 0; return false; }
      s.pending = { layout, fp, savedAt: now() };
      arm(s, id, delayMs);
      return true;
    },
    rebase(id) { const s = all.get(id); if (!s) return; s.pending = null; cancel(s.timer); s.timer = 0; s.rebase = true; s.generation += 1; },
    flush() { for (const [id, s] of all) if (s.pending && !s.busy) { cancel(s.timer); s.timer = 0; void send(id); } },
    pending: (id) => all.get(id)?.pending || null,
  };
}

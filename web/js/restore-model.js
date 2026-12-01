// Terminals left open by a ptyd that died (docs/api.md v1.22 #8), web side:
// the shapes of GET/POST /api/restore this page uses and the prompt text.
// Pure module, no DOM: runs under `node --test` too.
//
// GET  /api/restore?ws=  → {count, agents, shells, terminals: [Entry]}
//      Entry: {id, ws, context, cwd, title, kind: "agent"|"shell", profile?,
//              engine?, run?, session?, created}
// POST /api/restore {ws, ids?, cols?, rows?}
//      → {restored:[{from,id,kind,resumed}], skipped:[{from,reason,of?}],
//         failed:[{from,error,terminal?}]}
// POST /api/restore {ws, ids, dismiss: true} → {dismissed, gone}
// GET  /api/restore/ended?ws= → {count, agents: [{run, title?, profile?, reason}]}
// POST /api/restore/ended {ws, runs?, dismiss?} (「全部续接」 / 「忽略」)
//      「忽略」 always names what the bar showed (BG231-01): the server
//      refuses a dismissal without ids/runs, and dismisses only those still
//      offered → {dismissed, gone} (BG263-02).

import { resumeAllText, resumeAllNames } from './end-reason-model.js';
import { removeEven } from './split-model.js';

const nameOf = (e) => {
  if (!e || typeof e !== 'object') return '';
  if (typeof e.title === 'string' && e.title) return e.title;
  if (typeof e.profile === 'string' && e.profile) return e.profile;
  if (typeof e.cwd === 'string' && e.cwd) return e.cwd.replace(/\/+$/, '').split('/').pop() || e.cwd;
  if (typeof e.run === 'string' && e.run) return e.run;
  return typeof e.id === 'string' ? e.id : '';
};

// summary(view) → {count, agents, shells, label, detail}; a view without the
// list still counts what the server says.
export function summary(view) {
  const terminals = Array.isArray(view?.terminals) ? view.terminals.filter((e) => e && typeof e.id === 'string') : [];
  const count = Number.isInteger(view?.count) && view.count >= 0 ? view.count : terminals.length;
  const agents = terminals.filter((e) => e.kind === 'agent').length;
  const shells = terminals.length - agents;
  const facts = [];
  if (agents) facts.push(`${agents} 个 Agent`);
  if (shells) facts.push(`${shells} 个终端`);
  // agents whose CLI outlived the old ptyd are not reopened (would fork their session)
  const live = terminals.filter((e) => e.kind === 'agent' && e.running === true).length;
  if (live) facts.push(`其中 ${live} 个 Agent 仍在运行，不会重开`);
  return { count, agents, shells, label: count ? `上次有 ${count} 个终端/Agent` : '', detail: facts.join('、') };
}

// preview names the offered terminals, at most max, without repeating a name.
export function preview(terminals, max = 4) {
  const list = Array.isArray(terminals) ? terminals : [];
  const names = [];
  for (const e of list) {
    const name = nameOf(e);
    if (name && !names.includes(name)) names.push(name);
    if (names.length === max) break;
  }
  const shown = names.join('、');
  return list.length > names.length ? `${shown} 等 ${list.length} 项` : shown;
}

// restoreBody validates what the page sends; the server accepts only these
// fields, and only ids that are still on its list.
export function restoreBody(ws, { ids, cols, rows } = {}) {
  if (typeof ws !== 'string' || !ws) throw new Error('缺少工作区');
  const body = { ws };
  if (ids !== undefined) {
    if (!Array.isArray(ids)) throw new Error('ids 必须是数组');
    const list = [...new Set(ids)];
    for (const id of list) if (typeof id !== 'string' || !id) throw new Error('终端 id 不合法');
    if (list.length) body.ids = list;
  }
  if (Number.isInteger(cols) && cols > 0 && cols <= 1000) body.cols = cols;
  if (Number.isInteger(rows) && rows > 0 && rows <= 1000) body.rows = rows;
  return body;
}

export function dismissBody(ws, ids) {
  const body = restoreBody(ws, { ids });
  if (!body.ids) throw new Error('没有要忽略的终端');
  return { ...body, dismiss: true };
}

// shownItems(view, ended) → {ids, runs}: the terminals and Agents a bar drawn
// from these reads offers, so 「忽略」 leaves anything filed after it alone.
export function shownItems(view, ended) {
  const ids = (Array.isArray(view?.terminals) ? view.terminals : []).filter((e) => e && typeof e.id === 'string' && e.id).map((e) => e.id);
  const runs = (Array.isArray(ended?.agents) ? ended.agents : []).filter((x) => x && typeof x.run === 'string' && x.run).map((x) => x.run);
  return { ids, runs };
}

export function endedBody(ws, { runs, dismiss } = {}) {
  if (typeof ws !== 'string' || !ws) throw new Error('缺少工作区');
  const body = { ws };
  if (runs !== undefined) {
    const list = [...new Set(runs)];
    for (const r of list) if (typeof r !== 'string' || !r) throw new Error('Agent 不合法');
    if (list.length) body.runs = list;
  }
  if (dismiss) {
    if (!body.runs) throw new Error('没有要忽略的 Agent');
    body.dismiss = true;
  }
  return body;
}

// FT63-04: the sidebar's 「待恢复 N」 on the other workspaces' rows.
// pendingCounts(view) → Map ws → offered terminals, from GET /api/restore
// without ws (every entry carries its WS). A dismissed terminal has left the
// list on the server, so it is not counted.
export function pendingCounts(view) {
  const out = new Map();
  for (const e of Array.isArray(view?.terminals) ? view.terminals : []) {
    if (!e || typeof e.id !== 'string' || !e.id || typeof e.ws !== 'string' || !e.ws) continue;
    out.set(e.ws, (out.get(e.ws) || 0) + 1);
  }
  return out;
}

// mergePending(prev, at, counts, only) → the new Map ws → {n, at}. at is
// when the read was sent (a rising number); only names the one workspace a
// ws-scoped read covered, null for the all-workspace read. Per workspace the
// read sent last wins: an all-workspace read that was in flight while the bar
// restored or dismissed lands with its older count and must not bring it back.
export function mergePending(prev, at, counts, only = null) {
  const out = new Map(prev instanceof Map ? prev : []);
  const keys = only ? [only] : new Set([...out.keys(), ...counts.keys()]);
  for (const ws of keys) {
    if ((out.get(ws)?.at ?? -Infinity) > at) continue;
    // A zero keeps its stamp: an older read landing later cannot revive it.
    out.set(ws, { n: counts.get(ws) || 0, at });
  }
  return out;
}

export const pendingText = (n) => `待恢复 ${n}`;

// barState(restoreView, endedView) → what the one bar says (FT166-02), or
// null for no bar. The restore list wins the label; Agents a ptyd restart
// ended (UD-02 「全部续接」) are named after it, or alone when there is no
// list. mode: restore | ended | both; primary is the main button's text.
export function barState(view, ended) {
  const sum = summary(view);
  const endedCount = resumeAllText(ended) ? (Number.isInteger(ended.count) ? ended.count : ended.agents.length) : 0;
  if (sum.count) {
    const detail = [sum.detail, endedCount ? `另有 ${endedCount} 个 Agent 可续接` : ''].filter(Boolean).join('；');
    return { mode: endedCount ? 'both' : 'restore', label: sum.label, detail, names: preview(view.terminals), primary: '恢复' };
  }
  if (!endedCount) return null;
  return { mode: 'ended', label: resumeAllText(ended), detail: '', names: resumeAllNames(ended), primary: '全部续接' };
}

// choiceRows(terminals) → the 「选择…」 rows (FT166-01): name, kind, the
// last segment of the directory, and for an Agent its CLI and whether it
// continues its native session.
export function choiceRows(terminals) {
  const out = [];
  for (const e of Array.isArray(terminals) ? terminals : []) {
    if (!e || typeof e.id !== 'string' || !e.id) continue;
    const where = typeof e.cwd === 'string' ? e.cwd.replace(/\/+$/, '').split('/').pop() : '';
    const agent = e.kind === 'agent';
    const what = e.running === true ? '仍在运行，不会重开' : e.session ? '续接原会话' : '新会话';
    out.push({ id: e.id, name: nameOf(e), kind: agent ? 'agent' : 'shell', where, running: e.running === true, note: agent ? [e.profile, what].filter(Boolean).join(' · ') : '' });
  }
  return out;
}

// 「只选 Agent」: the Agents that would actually come back.
export const agentChoices = (rows) => (rows || []).filter((r) => r.kind === 'agent' && !r.running).map((r) => r.id);

// The tab/split tree is a web layout (`loom.ws.<id>` in localStorage). When
// the page loads after a restart, the terminal list no longer has the old
// ids and the layout code drops their leaves at once, before the user can
// click 「恢复」. So restore.js keeps a copy of the saved contexts taken
// before that (snapshotContexts) for as long as the offer is pending, and
// restoredLayout rebuilds each saved tab from it with the new ids.
//
const EMPTY_OBJ = Object.freeze({});
const EMPTY_TABS = Object.freeze([]);
const EMPTY_CTX = Object.freeze({ tabs: EMPTY_TABS, active: null });

function cloneJsonValue(v, seen) {
  if (v && typeof v === 'object' && typeof v.toJSON === 'function') v = v.toJSON();
  if (v === null) return null;
  const t = typeof v;
  if (t === 'string' || t === 'boolean') return v;
  if (t === 'number') return Number.isFinite(v) ? v : null;
  if (t === 'bigint') throw new TypeError('BigInt cannot be serialized');
  if (t !== 'object') return undefined;
  if (v instanceof Number) { const n = Number(v); return Number.isFinite(n) ? n : null; }
  if (v instanceof String) return String(v);
  if (v instanceof Boolean) return v.valueOf();
  if (seen.has(v)) throw new TypeError('Circular structure');
  seen.add(v);
  let out;
  if (Array.isArray(v)) {
    const len = v.length;
    out = new Array(len);
    for (let i = 0; i < len; i++) {
      const item = cloneJsonValue(v[i], seen);
      out[i] = item === undefined ? null : item;
    }
  } else {
    out = {};
    for (const k in v) {
      if (!Object.hasOwn(v, k)) continue;
      const val = cloneJsonValue(v[k], seen);
      if (val !== undefined) out[k] = val;
    }
  }
  seen.delete(v);
  return out;
}

function cloneJson(v) {
  return cloneJsonValue(v, new Set());
}

function jsonPrimitive(v) {
  if (v && typeof v === 'object' && typeof v.toJSON === 'function') v = v.toJSON();
  if (v === null) return null;
  const t = typeof v;
  if (t === 'string' || t === 'boolean') return v;
  if (t === 'number') return Number.isFinite(v) ? v : null;
  if (t !== 'object') return undefined;
  if (v instanceof Number) { const n = Number(v); return Number.isFinite(n) ? n : null; }
  if (v instanceof String) return String(v);
  if (v instanceof Boolean) return v.valueOf();
  return v;
}

function sameJson(a, b) {
  if (a === b) return true;
  a = jsonPrimitive(a);
  b = jsonPrimitive(b);
  if (a === b) return true;
  if (!a || !b || typeof a !== 'object' || typeof b !== 'object') return false;
  const aArr = Array.isArray(a);
  if (aArr !== Array.isArray(b)) return false;
  if (aArr) {
    const len = a.length;
    if (len !== b.length) return false;
    for (let i = 0; i < len; i++) {
      let ai = jsonPrimitive(a[i]), bi = jsonPrimitive(b[i]);
      if (ai === undefined) ai = null;
      if (bi === undefined) bi = null;
      if (!sameJson(ai, bi)) return false;
    }
    return true;
  }
  let aCount = 0;
  for (const k in a) {
    if (!Object.hasOwn(a, k)) continue;
    const av = jsonPrimitive(a[k]);
    if (av === undefined) continue;
    aCount++;
    if (!Object.hasOwn(b, k)) return false;
    const bv = jsonPrimitive(b[k]);
    if (bv === undefined || !sameJson(av, bv)) return false;
  }
  let bCount = 0;
  for (const k in b) {
    if (!Object.hasOwn(b, k)) continue;
    if (jsonPrimitive(b[k]) !== undefined) bCount++;
  }
  return aCount === bCount;
}

function sameTabIds(a, b) {
  const al = Array.isArray(a) ? a.length : 0;
  const bl = Array.isArray(b) ? b.length : 0;
  if (al !== bl) return false;
  for (let i = 0; i < al; i++) if (a[i]?.id !== b[i]?.id) return false;
  return true;
}

function sameContextLayout(a, b) {
  if (a === b) return true;
  const aActive = a?.active ?? null;
  const bActive = b?.active ?? null;
  if (aActive !== bActive) return false;
  const aTabs = a ? a.tabs : EMPTY_TABS;
  const bTabs = b ? b.tabs : EMPTY_TABS;
  if (aTabs === bTabs) return true;
  if (aTabs === undefined || bTabs === undefined) return aTabs === bTabs;
  return sameJson(aTabs, bTabs);
}

function sameContextsLayout(a, b) {
  if (a === b) return true;
  if (!a || !b || typeof a !== 'object' || typeof b !== 'object') return false;
  for (const ctx in a) {
    if (!Object.hasOwn(a, ctx)) continue;
    if (!sameContextLayout(a[ctx], b[ctx])) return false;
  }
  for (const ctx in b) {
    if (!Object.hasOwn(b, ctx) || Object.hasOwn(a, ctx)) continue;
    if (!sameContextLayout(undefined, b[ctx])) return false;
  }
  return true;
}

export function syncRecoveryBaseline(r, contexts) {
  if (!r) return false;
  if (sameContextsLayout(r.baseline, contexts)) return false;
  r.baseline = snapshotContexts(contexts);
  return true;
}

// snapshotContexts(contexts) → a deep copy of {ctx: {tabs:[{id,tree,focus}], active}}.
export function snapshotContexts(contexts) {
  if (!contexts || typeof contexts !== 'object') return {};
  try {
    const out = cloneJson(contexts);
    return out && typeof out === 'object' ? out : {};
  } catch { return {}; }
}

// restoredLayout(snapshot, restored, contexts) → {ctx: {tabs, active}}: the saved tabs
// with old terminal ids replaced. Other pane kinds are taken from the live
// layout by typed identity, never revived from the snapshot. Their tabs also
// anchor the saved order. Unrestored terminals stay pending in the snapshot.
// Split nodes are {d, r, a, b}; leaves {k, id}.
export function restoredLayout(snapshot, restored, contexts = {}) {
  const map = new Map();
  for (const r of Array.isArray(restored) ? restored : []) {
    if (r && typeof r.from === 'string' && typeof r.id === 'string' && r.from && r.id) map.set(r.from, r.id);
  }
  const out = {};
  if (!map.size || !snapshot || typeof snapshot !== 'object') return out;
  const rebuild = (n, live) => {
    if (!n || typeof n !== 'object') return null;
    if (n.k) {
      if (n.k !== 'terminal') return live.get(`${n.k}:${n.id}`) || null;
      if (!map.has(n.id)) return null;
      const id = map.get(n.id);
      return live.get(`terminal:${id}`) || { ...n, id };
    }
    const a = rebuild(n.a, live), b = rebuild(n.b, live);
    if (!a) return b;
    if (!b) return a;
    return { d: n.d === 'v' ? 'v' : 'h', r: typeof n.r === 'number' ? n.r : 0.5, a, b };
  };
  for (const [ctx, c] of Object.entries(snapshot)) {
    if (!c || !Array.isArray(c.tabs)) continue;
    const live = new Map();
    const collect = (n) => {
      if (n?.k) live.set(`${n.k}:${n.id}`, n);
      else if (n) { collect(n.a); collect(n.b); }
    };
    for (const tab of contexts[ctx]?.tabs || []) collect(tab.tree);
    const tabs = [];
    let active = null;
    for (const tab of c.tabs) {
      const tree = rebuild(tab?.tree, live);
      if (!tree) continue;
      const keys = treeKeys(tree);
      const mapped = typeof tab.focus === 'string' && tab.focus.startsWith('terminal:') && map.has(tab.focus.slice(9)) ? `terminal:${map.get(tab.focus.slice(9))}` : tab.focus;
      const focus = keys.includes(mapped) ? mapped : keys[0];
      const id = tab.id;
      tabs.push({ id, tree, focus });
      if (tab.id === c.active && keys.includes(mapped)) active = id;
    }
    // A context needs an actual terminal target; nonterminal-only tabs are
    // live anchors, not an instruction to resurrect a saved layout.
    if (tabs.some((tab) => treeKeys(tab.tree).some((key) => key.startsWith('terminal:')))) out[ctx] = { tabs, active };
  }
  return out;
}

// Apply the rebuilt tabs and selection. A terminal list may have discovered
// the new ids before the restore response arrived; remove those leaves from
// their current tabs first so the saved split has exactly one copy of each.
// Other leaves stay in their own tabs. Returns the number of restored tabs
// applied to changed contexts; applying the same result twice is a no-op.
export function mergeLayout(contexts, layout, edits = new Map()) {
  if (!contexts || typeof contexts !== 'object' || !layout) return 0;
  let changed = 0;
  for (const [ctx, l] of Object.entries(layout)) {
    let c = contexts[ctx];
    if (!c || typeof c !== 'object') c = contexts[ctx] = { tabs: [], active: null, lastRoot: null };
    if (!Array.isArray(c.tabs)) c.tabs = [];
    const before = snapshotContexts(c);
    const currentFocus = c.tabs.find((t) => t.id === c.active)?.focus;
    const edit = edits.get(ctx);
    const fixed = edit?.fixed || new Set();
    const sourceKeySets = l.tabs.map((tab) => new Set(treeKeys(tab.tree)));
    const sources = new Map();
    const restored = new Set();
    for (let i = 0; i < l.tabs.length; i++) {
      const keySet = sourceKeySets[i];
      let hasTerminal = false;
      for (const k of keySet) if (k.startsWith('terminal:')) { hasTerminal = true; break; }
      if (!hasTerminal) continue;
      sources.set(l.tabs[i].id, keySet);
      for (const k of keySet) if (!fixed.has(k)) restored.add(k);
    }
    const remaining = (n) => {
      if (!n) return null;
      if (n.k) return restored.has(`${n.k}:${n.id}`) ? null : n;
      const a = remaining(n.a), b = remaining(n.b);
      return !a ? b : !b ? a : a === n.a && b === n.b ? n : { ...n, a, b };
    };
    let tabs = [];
    const vacant = new Map();
    const liveKeys = [];
    const vacantIds = new Set();
    for (const tab of c.tabs) {
      const tree = remaining(tab.tree);
      if (tree) {
        const nextTab = tree === tab.tree ? tab : { ...tab, tree, focus: treeHasKey(tree, tab.focus) ? tab.focus : firstTreeKey(tree) };
        tabs.push(nextTab);
        liveKeys.push(new Set(treeKeys(tree)));
      } else {
        const srcSet = sources.get(tab.id);
        if (srcSet && treeHasAny(tab.tree, srcSet)) {
          // Keep the exact live tab's slot while its leaves are reassembled.
          // Identity must match both the tab and a pane; an ID collision alone
          // never grants ownership of another tab.
          tabs.push({ id: tab.id, tree: null });
          liveKeys.push(null);
          vacant.set(tab.id, tab);
          vacantIds.add(tab.id);
        }
      }
    }
    const ids = new Set();
    for (let i = 0; i < tabs.length; i++) if (tabs[i].tree) ids.add(tabs[i].id);
    let active = null;
    const keep = (n) => {
      if (!n) return null;
      if (n.k) return restored.has(`${n.k}:${n.id}`) ? n : null;
      const a = keep(n.a), b = keep(n.b);
      return !a ? b : !b ? a : { ...n, a, b };
    };
    const firstSlot = (srcIdx) => {
      const srcKeys = sourceKeySets[srcIdx], srcId = l.tabs[srcIdx].id;
      for (let i = 0; i < tabs.length; i++) {
        const lk = liveKeys[i];
        if (lk ? setsOverlap(lk, srcKeys) : tabs[i].id === srcId) return i;
      }
      return -1;
    };
    const lastSlot = (srcIdx) => {
      const srcKeys = sourceKeySets[srcIdx], srcId = l.tabs[srcIdx].id;
      for (let i = tabs.length - 1; i >= 0; i--) {
        const lk = liveKeys[i];
        if (lk ? setsOverlap(lk, srcKeys) : tabs[i].id === srcId) return i;
      }
      return -1;
    };
    for (let index = 0; index < l.tabs.length; index++) {
      const tab = l.tabs[index];
      const tree = keep(tab.tree);
      if (!tree) continue;
      const keys = treeKeys(tree);
      const base = tab.id;
      let id = base;
      for (let n = 1; ids.has(id); n++) id = `${base}-restore-${n}`;
      ids.add(id);
      const focus = keys.includes(tab.focus) ? tab.focus : keys[0];
      const hole = vacantIds.has(tab.id) ? tabs.findIndex((t) => !t.tree && t.id === tab.id) : -1;
      if (hole >= 0) {
        const previous = vacant.get(tab.id);
        previous.tree = tree; previous.focus = focus;
        tabs[hole] = previous;
        liveKeys[hole] = new Set(keys);
        if (tabs.findIndex((t) => !t.tree && t.id === tab.id) < 0) vacantIds.delete(tab.id);
      } else {
        // A user-owned sibling keeps its position. A newly returned fragment
        // belongs beside that sibling, or beside its saved neighbouring tab.
        // Only leaves present in the actual saved topology reach this path.
        let at = lastSlot(index);
        if (at >= 0) at += 1;
        else {
          for (let j = index + 1; j < l.tabs.length; j++) {
            const s = firstSlot(j);
            if (s >= 0) { at = s; break; }
          }
          if (at < 0) {
            for (let j = index - 1; j >= 0; j--) {
              const s = lastSlot(j);
              if (s >= 0) { at = s + 1; break; }
            }
          }
          if (at < 0) at = tabs.length;
        }
        tabs.splice(at, 0, { ...tab, id, tree, focus });
        liveKeys.splice(at, 0, new Set(keys));
      }
      if (tab.id === l.active) active = id;
    }
    c.tabs = tabs = tabs.filter((tab) => tab.tree);
    const owner = (key) => tabs.find((t) => treeHasKey(t.tree, key));
    for (const key of edit?.focus.values() || []) {
      const tab = owner(key);
      if (tab) tab.focus = key;
    }
    // Reparenting can remove the selected tab, or leave it holding a different
    // pane. Resolve both saved and current intent against the final owners.
    const select = (key) => {
      const tab = owner(key);
      if (tab) tab.focus = key;
      return tab?.id;
    };
    c.active = select(edit ? edit.selected?.key : l.tabs.find((t) => t.id === l.active)?.focus)
      || select(currentFocus) || tabs.find((t) => t.id === c.active)?.id || active || tabs[0]?.id || null;
    if (!sameJson(c, before)) changed += l.tabs.length;
  }
  return changed;
}

function collectTreeKeys(n, out) {
  if (!n) return out;
  if (n.k) { out.push(`${n.k}:${n.id}`); return out; }
  collectTreeKeys(n.a, out);
  collectTreeKeys(n.b, out);
  return out;
}
const treeKeys = (n) => collectTreeKeys(n, []);
function treeHasKey(n, key) {
  if (!n) return false;
  if (n.k) return `${n.k}:${n.id}` === key;
  return treeHasKey(n.a, key) || treeHasKey(n.b, key);
}
function treeHasAny(n, set) {
  if (!n || !set.size) return false;
  if (n.k) return set.has(`${n.k}:${n.id}`);
  return treeHasAny(n.a, set) || treeHasAny(n.b, set);
}
function firstTreeKey(n) {
  while (n && !n.k) n = n.a || n.b;
  return n ? `${n.k}:${n.id}` : undefined;
}
function setsOverlap(a, b) {
  if (a.size <= b.size) { for (const k of a) if (b.has(k)) return true; }
  else { for (const k of b) if (a.has(k)) return true; }
  return false;
}
function contextKeys(contexts) {
  const out = [];
  if (!contexts || typeof contexts !== 'object') return out;
  for (const ctx in contexts) {
    if (!Object.hasOwn(contexts, ctx)) continue;
    const tabs = contexts[ctx]?.tabs;
    if (!Array.isArray(tabs)) continue;
    for (let i = 0; i < tabs.length; i++) collectTreeKeys(tabs[i]?.tree, out);
  }
  return out;
}

// A close finishing off screen follows dropClosedPane's layout rules too:
// equal rows stay equal and closing the selected tab selects its neighbour.
export function closeLayoutTerminal(contexts, id) {
  const key = `terminal:${id}`;
  for (const c of Object.values(contexts)) {
    const index = c.tabs?.findIndex((t) => treeHasKey(t.tree, key)) ?? -1;
    if (index < 0) continue;
    const tab = c.tabs[index];
    tab.tree = removeEven(tab.tree, key);
    if (!tab.tree) {
      c.tabs.splice(index, 1);
      if (c.active === tab.id) c.active = (c.tabs[index] || c.tabs[index - 1])?.id || null;
    } else if (tab.focus === key) tab.focus = firstTreeKey(tab.tree);
  }
}

// Advance the existing snapshot in place in identity space, retaining failed
// leaves and their split ratios. No extra fields or storage format are needed.
export function advanceSnapshot(contexts, restored, closed = new Set()) {
  if (!contexts || typeof contexts !== 'object') return false;
  const map = new Map();
  if (restored) {
    for (const item of restored) {
      if (item && typeof item.from === 'string' && typeof item.id === 'string') map.set(item.from, item.id);
    }
  }
  const hasClosed = closed && closed.size > 0;
  if (map.size === 0 && !hasClosed) return false;
  const key = (value) => value?.startsWith('terminal:') && map.has(value.slice(9)) ? `terminal:${map.get(value.slice(9))}` : value;
  const tree = (n) => {
    if (!n) return null;
    if (n.k) {
      if (n.k !== 'terminal') return n;
      const id = map.get(n.id) || n.id;
      return (hasClosed && (closed.has(n.id) || closed.has(id))) ? null : id === n.id ? n : { ...n, id };
    }
    const a = tree(n.a), b = tree(n.b);
    return !a ? b : !b ? a : a === n.a && b === n.b ? n : { ...n, a, b };
  };
  let changed = false;
  for (const ctx in contexts) {
    if (!Object.hasOwn(contexts, ctx)) continue;
    const c = contexts[ctx];
    if (!Array.isArray(c?.tabs)) continue;
    let nextTabs = null;
    for (let i = 0; i < c.tabs.length; i++) {
      const t = c.tabs[i];
      const next = tree(t?.tree), focus = key(t?.focus);
      if (next && next === t.tree && focus === t.focus) {
        if (!treeHasKey(next, t.focus)) {
          t.focus = firstTreeKey(next);
          changed = true;
        }
        if (nextTabs) nextTabs.push(t);
        continue;
      }
      changed = true;
      if (!nextTabs) nextTabs = c.tabs.slice(0, i);
      if (next) {
        const nextFocus = treeHasKey(next, focus) ? focus : firstTreeKey(next);
        nextTabs.push({ ...t, tree: next, focus: nextFocus });
      }
    }
    if (nextTabs) c.tabs = nextTabs;
    let hasActive = false;
    for (let i = 0; i < c.tabs.length; i++) if (c.tabs[i].id === c.active) { hasActive = true; break; }
    if (!hasActive) {
      const nextActive = c.tabs[0]?.id || null;
      if (c.active !== nextActive) { c.active = nextActive; changed = true; }
    }
  }
  return changed;
}

// Only an outstanding recovery owns these copies. Automatic reconciliation
// replaces `baseline` at its explicit after boundary; ordinary saves compare
// against it so identical final layouts can still have different histories.
export function recovery(snapshot, contexts, offered) {
  const present = new Set(contextKeys(contexts));
  const pending = new Set(offered ?? contextKeys(snapshot).filter((k) => k.startsWith('terminal:') && !present.has(k)).map((k) => k.slice(9)));
  const known = new Set(contextKeys(snapshot).filter((k) => k.startsWith('terminal:') && present.has(k) && !pending.has(k.slice(9))).map((k) => k.slice(9)));
  // Reconstruct only automatic pruning. A surviving typed leaf still has
  // its saved owner here: a move before the click (or before a reload) must
  // be observed as an edit, not permission to take it back from its new tab.
  const baseline = snapshotContexts(snapshot);
  const prune = (n) => {
    if (!n) return null;
    if (n.k) return present.has(`${n.k}:${n.id}`) ? n : null;
    const a = prune(n.a), b = prune(n.b);
    return !a ? b : !b ? a : { ...n, a, b };
  };
  for (const ctx of new Set([...Object.keys(baseline), ...Object.keys(contexts)])) {
    const c = baseline[ctx] ||= { tabs: [], active: null };
    c.tabs = (c.tabs || []).map((tab) => ({ ...tab, tree: prune(tab.tree) })).filter((tab) => tab.tree);
    for (const tab of c.tabs) if (!treeHasKey(tab.tree, tab.focus)) tab.focus = firstTreeKey(tab.tree);
    // Newly discovered terminal tabs have no earlier placement to compare.
    for (const tab of contexts[ctx]?.tabs || []) if (!c.tabs.some((t) => t.id === tab.id)) c.tabs.push(snapshotContexts(tab));
    if (!c.tabs.some((tab) => tab.id === c.active)) c.active = c.tabs[0]?.id || null;
  }
  const r = { snapshot: snapshotContexts(snapshot), baseline, pending, known, mapped: new Map(), closed: new Set(), edits: new Map() };
  observeRecovery(r, contexts);
  return r;
}

export function observeRecovery(r, contexts) {
  const src = contexts && typeof contexts === 'object' ? contexts : EMPTY_OBJ;
  const base = r.baseline && typeof r.baseline === 'object' ? r.baseline : EMPTY_OBJ;
  let anyChanged = false;
  const checkCtx = (ctx) => {
    const before = base[ctx] || EMPTY_CTX;
    const after = src[ctx] || EMPTY_CTX;
    if (sameContextLayout(before, after)) return;
    anyChanged = true;
    const edit = r.edits.get(ctx) || { fixed: new Set(), focus: new Map(), selected: null };
    const beforeTabs = Array.isArray(before.tabs) ? before.tabs : EMPTY_TABS;
    const afterTabs = Array.isArray(after.tabs) ? after.tabs : EMPTY_TABS;
    const old = new Map();
    for (let i = 0; i < beforeTabs.length; i++) old.set(beforeTabs[i].id, beforeTabs[i]);
    if (!sameTabIds(beforeTabs, afterTabs)) {
      for (let i = 0; i < beforeTabs.length; i++) for (const key of treeKeys(beforeTabs[i].tree)) edit.fixed.add(key);
      for (let i = 0; i < afterTabs.length; i++) for (const key of treeKeys(afterTabs[i].tree)) edit.fixed.add(key);
    }
    for (let i = 0; i < afterTabs.length; i++) {
      const tab = afterTabs[i];
      const prev = old.get(tab.id);
      if (!sameJson(prev?.tree, tab.tree)) {
        for (const key of treeKeys(prev?.tree)) edit.fixed.add(key);
        for (const key of treeKeys(tab.tree)) edit.fixed.add(key);
      }
      if (prev?.focus !== tab.focus) { edit.focus.delete(tab.id); edit.focus.set(tab.id, tab.focus); }
    }
    let selected = null;
    for (let i = 0; i < afterTabs.length; i++) if (afterTabs[i].id === after.active) { selected = afterTabs[i]; break; }
    edit.selected = selected ? { key: selected.focus } : null;
    r.edits.set(ctx, edit);
  };
  for (const ctx in base) if (Object.hasOwn(base, ctx)) checkCtx(ctx);
  for (const ctx in src) if (Object.hasOwn(src, ctx) && !Object.hasOwn(base, ctx)) checkCtx(ctx);
  if (anyChanged) {
    const present = new Set(contextKeys(src));
    for (const key of contextKeys(base)) {
      if (key.startsWith('terminal:') && !present.has(key)) r.closed.add(key.slice(9));
    }
    r.baseline = snapshotContexts(src);
  }
  return r.closed.size > 0 && advanceSnapshot(r.snapshot, [], r.closed);
}

export function applyRecovery(r, contexts, restored) {
  observeRecovery(r, contexts);
  const before = snapshotContexts(contexts);
  const mappings = (Array.isArray(restored) ? restored : []).filter((x) => typeof x?.from === 'string' && x.from && typeof x.id === 'string' && x.id);
  for (const { from, id } of mappings) {
    r.mapped.set(from, id); r.known.delete(from); r.known.add(id); r.pending.delete(from);
    if (r.closed.has(from)) r.closed.add(id);
  }
  advanceSnapshot(r.snapshot, mappings, r.closed);
  advanceSnapshot(contexts, mappings, r.closed);
  const key = (k) => k?.startsWith('terminal:') && r.mapped.has(k.slice(9)) ? `terminal:${r.mapped.get(k.slice(9))}` : k;
  const edits = new Map([...r.edits].map(([ctx, e]) => [ctx, {
    fixed: new Set([...e.fixed].map(key)), focus: new Map([...e.focus].map(([tab, k]) => [tab, key(k)])),
    selected: e.selected && { ...e.selected, key: key(e.selected.key) },
  }]));
  const layout = restoredLayout(r.snapshot, [...r.known].filter((id) => !r.closed.has(id)).map((id) => ({ from: id, id })), contexts);
  mergeLayout(contexts, layout, edits);
  r.baseline = snapshotContexts(contexts);
  return !sameJson(r.baseline, before);
}

// resultText is the toast after a restore: how many came back, how many were
// skipped as duplicates/already running, and the first reason a launch failed.
// heldTerminal is the Argo terminal a failed reopen names: that session is
// already open there (BG44-01), so the page goes to it.
export function heldTerminal(res) {
  const f = Array.isArray(res?.failed) ? res.failed.find((x) => x && typeof x.terminal === 'string' && x.terminal) : null;
  return f ? f.terminal : '';
}

export function resultText(res) {
  const restored = Array.isArray(res?.restored) ? res.restored.length : 0;
  const skipped = Array.isArray(res?.skipped) ? res.skipped.length : 0;
  const failed = Array.isArray(res?.failed) ? res.failed.length : 0;
  const gone = Array.isArray(res?.gone) ? res.gone.length : 0; // picked, no longer offered (FT149-03)
  if (!restored && !skipped && !failed) return gone ? `${gone} 个 Agent 已不在可续接列表` : '没有需要恢复的终端';
  const parts = [];
  if (restored) parts.push(`已恢复 ${restored} 个`);
  const running = Array.isArray(res?.skipped) ? res.skipped.filter((x) => x && x.reason === 'running').length : 0;
  if (skipped) parts.push(running ? `跳过 ${skipped} 个（${running} 个仍在运行）` : `跳过 ${skipped} 个`);
  if (failed) parts.push(`失败 ${failed} 个`);
  if (gone) parts.push(`${gone} 个已不在可续接列表`);
  let out = parts.join('，');
  const reason = firstFailure(res)?.error;
  if (reason) out += `：${reason}`;
  return out;
}

const firstFailure = (res) => (Array.isArray(res?.failed) ? res.failed.find((f) => f && typeof f.error === 'string' && f.error) : null);

// resultDetail is loomd's original text for the reason resultText names
// (err_proto), '' when there is none.
export function resultDetail(res) {
  const d = firstFailure(res)?.detail;
  return typeof d === 'string' ? d : '';
}

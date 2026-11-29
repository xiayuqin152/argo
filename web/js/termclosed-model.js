// Pure helpers for the recently-closed terminal list (docs/api.md v1.41).
// The page owns the list (localStorage, one key per workspace); ptyd and loomd
// are not involved. Closing a terminal records what is needed to recreate it:
// the type, cwd, title, context, the tab/split slot and, for an Agent, the
// native conversation. Only a user's explicit close records; batch unloads
// (workspace switch, restore, LRU release) never reach recordClosed().
//
// FT46-01: panes closed by one user action (关闭其他/右侧标签, closing a split
// tab, 收拾这个上下文) share a `batch` id and the layout and position of their
// tab before the first close (`slot`). The cap counts groups, so one batch is one of the
// 20 entries however many terminals it holds.
import { atPrompt } from './close-text.js';
import { removeEven, evenAfterInsert } from './split-model.js';

export const MAX_CLOSED = 20;
// Hard bound on stored records (a batch of every terminal in a big workspace
// still fits); groups are the user-visible limit.
const MAX_RECORDS = 200;
export const CLOSE_USER = 'user';
export const BATCH_WHY = { tab: '关闭标签', others: '关闭其他标签', right: '关闭右侧标签', tidy: '收拾上下文', workspace: '删除工作区' };

const KINDS = new Set(['shell', 'agent', 'unmanaged']);
const NUM = (n) => (typeof n === 'number' && Number.isFinite(n) ? n : null);

// The same-task race a managed Agent belongs to. Race members are not cards of
// their own: they appear in their lead's GET /api/agents `members`, and the
// task card's `run` is the member terminal's agent.run. Returns the race id or
// '' (an old server without task.run, a native sub-agent, or a plain Agent).
export function raceOfRun(cards, run) {
  if (!run) return '';
  for (const card of cards || []) {
    for (const m of card?.members || []) {
      const task = m?.task;
      if (!task || task.run !== run) continue;
      const id = task.race?.id;
      if (typeof id === 'string' && id) return id;
    }
  }
  return '';
}

// A stable identity for deduplication: reopening the same shell (or Agent
// session) and closing it again replaces the old entry instead of adding a
// duplicate. Titles/cwd are part of a shell's identity; a native session id is
// the Agent's, qualified by its physical source when known.
export function recordKey(r) {
  if (!r || !KINDS.has(r.kind)) return '';
  const source = typeof r.source === 'string' && r.source ? [r.source] : [];
  if (r.kind === 'agent') return ['agent', r.engine || '', r.session || r.run || '', ...source].join('\u0000');
  if (r.kind === 'unmanaged') return ['unmanaged', r.engine || '', r.session || '', r.cwd || '', ...source].join('\u0000');
  return ['shell', r.context || '', r.cwd || '', r.title || ''].join('\u0000');
}

const str = (v) => (typeof v === 'string' ? v : '');
export const newClosedId = () => Math.random().toString(36).slice(2, 10) + Date.now().toString(36);
// One list entry or one whole batch.
const groupOf = (r) => (r.batch ? 'b\u0000' + r.batch : 'r\u0000' + (r.id || recordKey(r)));

function capGroups(list, max) {
  const seen = new Set();
  const out = [];
  for (const r of list) {
    const g = groupOf(r);
    if (!seen.has(g)) { if (seen.size >= max) continue; seen.add(g); }
    if (out.push(r) >= MAX_RECORDS) break;
  }
  return out;
}

// groupClosed folds a batch into one entry, newest first: [{batch, why, recs}].
// batch is '' for a single close.
export function groupClosed(list) {
  const groups = new Map();
  for (const r of list || []) {
    const g = groupOf(r);
    if (!groups.has(g)) groups.set(g, { batch: r.batch || '', why: r.why || '', recs: [] });
    groups.get(g).recs.push(r);
  }
  return [...groups.values()];
}

// recordClosed returns a new list. reason is the caller's close origin: only
// CLOSE_USER records. A bulk unload is a deliberate no-op even if a caller
// mistakenly forwards it. A close replaces an older single entry of the same
// identity; batch members are never replaced (two shells at the same cwd and
// title are two terminals to reopen, and a batch reopens whole).
export function recordClosed(list, rec, { reason = CLOSE_USER, max = MAX_CLOSED } = {}) {
  const cur = Array.isArray(list) ? list : [];
  if (reason !== CLOSE_USER || !rec || !KINDS.has(rec.kind) || !rec.cwd) return cur;
  const key = recordKey(rec);
  const batch = str(rec.batch);
  const entry = {
    id: str(rec.id) || newClosedId(),
    pane: str(rec.pane),
    kind: rec.kind,
    context: rec.context || '',
    cwd: rec.cwd,
    title: rec.title || '',
    pinned: rec.pinned === true,
    tabId: rec.tabId || null,
    placement: normalizePlacement(rec.placement),
    engine: rec.engine || '',
    profile: rec.profile || '',
    session: rec.session || '',
    ...(str(rec.source) ? { source: rec.source } : {}),
    run: rec.run || '',
    // Leader mode, the run this Agent was forked from, and the same-task race
    // it belonged to. A reopen restores Leader mode; fork/race relations are
    // not restorable through the session resume API, so the page warns.
    leader: rec.leader === true,
    fork: typeof rec.fork === 'string' ? rec.fork : '',
    race: typeof rec.race === 'string' ? rec.race : '',
    closedAt: rec.closedAt || new Date().toISOString(),
    ...(batch ? { batch, why: str(rec.why), slot: normalizeSlot(rec.slot) } : {}),
  };
  const rest = cur.filter((x) => x.batch || recordKey(x) !== key);
  return capGroups([entry, ...rest], Math.max(1, max));
}

export function normalizeClosed(list) {
  if (!Array.isArray(list)) return [];
  return capGroups(list.filter((r) => r && KINDS.has(r.kind) && typeof r.cwd === 'string' && r.cwd)
    .map((r) => {
      const n = {
        ...r,
        id: str(r.id),
        pane: str(r.pane),
        pinned: r.pinned === true,
        leader: r.leader === true,
        fork: str(r.fork),
        race: str(r.race),
        placement: normalizePlacement(r.placement),
        // ST-11: a single close's tab position (batches use slot.prev).
        tabIndex: Number.isInteger(r.tabIndex) && r.tabIndex >= 0 ? r.tabIndex : null,
      };
      delete n.batch; delete n.why; delete n.slot;
      if (!str(r.source)) delete n.source;
      return str(r.batch) ? { ...n, batch: r.batch, why: str(r.why), slot: normalizeSlot(r.slot) } : n;
    }), MAX_CLOSED);
}

// The closed tab's split tree and the ids of the tabs before it at close
// time, nearest first (its position: an absolute index would be wrong as soon
// as an earlier tab of the batch is not back).
const MAX_PREV = 64;
function normalizeSlot(s) {
  const tree = normalizeTree(s?.tree);
  const prev = Array.isArray(s?.prev) ? s.prev.filter((x) => typeof x === 'string' && x).slice(0, MAX_PREV) : [];
  return tree ? { tree, prev } : null;
}
// Where a reopened tab goes among `tabIds`: right after the nearest tab that
// preceded it and is open now, else first.
export function slotIndex(tabIds, prev) {
  for (const id of prev || []) {
    const i = tabIds.indexOf(id);
    if (i >= 0) return i + 1;
  }
  return 0;
}
function normalizeTree(n, depth = 0) {
  if (!n || typeof n !== 'object' || depth > 32) return null;
  if (n.k) return typeof n.k === 'string' && typeof n.id === 'string' && n.id ? { k: n.k, id: n.id } : null;
  const a = normalizeTree(n.a, depth + 1), b = normalizeTree(n.b, depth + 1);
  if (!a || !b) return a || b;
  return { d: n.d === 'v' ? 'v' : 'h', r: Math.min(0.9, Math.max(0.1, NUM(n.r) ?? 0.5)), a, b };
}

// rebuildTree puts a batch's tab back: each leaf whose pane key is in `map`
// becomes map's leaf (the reopened terminal, or a pane still open in that tab);
// any other leaf is dropped as a close would drop it (FT110-01: an equal row
// stays equal). null when nothing is left.
export function rebuildTree(tree, map) {
  let t = tree;
  for (const k of leafKeys(tree)) if (!map.has(k)) t = removeEven(t, k);
  const swap = (n) => (!n ? null : n.k ? map.get(keyOf(n)) : { d: n.d, r: n.r, a: swap(n.a), b: swap(n.b) });
  return swap(t);
}

// FT15-02 收拾这个上下文: preselect an Agent that finished and whose result was
// seen, or a plain shell at its prompt (D70 block state). Never a working,
// waiting or errored Agent, an unread result, a hand-started CLI, an exited
// terminal, or a shell without blocks (it cannot tell). BG364-01: nor a
// finished Agent with background commands (its card's backgroundCommands);
// closing it ends them (FT120-02).
const bgCount = (n) => (Number.isInteger(n) && n > 0 ? n : 0);
export function tidyPreselect({ alive, agent = false, cli = false, status = null, unread = false, recs = null, background = 0 }) {
  if (!alive) return false;
  if (agent) return status === 'done' && !unread && !bgCount(background);
  if (cli) return false;
  return atPrompt(recs);
}
// BG219-01: a live row the preselection would not pick (checked by hand)
// ends something the user may still want, so it gets the 「结束并关闭」
// question closeTabs asks (D70: a shell without blocks still asks).
export const tidyNeedsConfirm = (s) => !!s.alive && !tidyPreselect(s);

// ST-11: where a reopened terminal's own tab goes when its old tab is gone:
// back at the position it was closed from (clamped), else at the end.
export const reopenIndex = (rec, length) => (Number.isInteger(rec?.tabIndex) && rec.tabIndex >= 0 ? Math.min(rec.tabIndex, length) : length);

// One checklist row: whether it starts checked, its words and whether closing
// it asks. label is the Agent's stateLabel. openTidy compares the words at
// 关闭 with the ones it showed, so anything that makes a row unsafe to put
// away (a command, a new result, a background command) must change them.
export function tidyRow(s) {
  const pick = tidyPreselect(s);
  let text;
  if (!s.alive) text = '已退出';
  else if (s.agent) {
    const bg = s.status === 'done' ? bgCount(s.background) : 0;
    text = (s.label || '') + (bg ? ` · 后台 ${bg} 个命令` : '') + (s.unread ? ' · 有未读结果' : '');
  } else if (s.cli) text = '手动启动的 CLI';
  else if (pick) text = '停在提示符';
  else text = s.recs?.size ? '运行中' : '无法判断是否空闲';
  return { pick, text, ask: tidyNeedsConfirm(s) };
}

function normalizePlacement(p) {
  if (!p || typeof p !== 'object') return null;
  const siblings = Array.isArray(p.siblings) ? p.siblings.filter((k) => typeof k === 'string' && k) : [];
  if (!siblings.length) return null;
  return {
    dir: p.dir === 'v' ? 'v' : 'h',
    r: Math.min(0.9, Math.max(0.1, NUM(p.r) ?? 0.5)),
    side: p.side === 'a' ? 'a' : 'b',
    siblings,
  };
}

const keyOf = (n) => (n && n.k ? `${n.k}:${n.id}` : '');
export const leafKeys = (n) => (!n ? [] : n.k ? [keyOf(n)] : [...leafKeys(n.a), ...leafKeys(n.b)]);

// placementOf finds the tab slot a pane occupied: the nearest split node whose
// child is this pane, the direction/ratio it had, which side it was on, and the
// sibling subtree's exact leaf set (used to find the same subtree on reopen).
export function placementOf(tree, key) {
  const walk = (n) => {
    if (!n || n.k) return null;
    if (keyOf(n.a) === key) return { dir: n.d === 'v' ? 'v' : 'h', r: NUM(n.r) ?? 0.5, side: 'a', siblings: leafKeys(n.b) };
    if (keyOf(n.b) === key) return { dir: n.d === 'v' ? 'v' : 'h', r: NUM(n.r) ?? 0.5, side: 'b', siblings: leafKeys(n.a) };
    return walk(n.a) || walk(n.b);
  };
  return normalizePlacement(walk(tree));
}

const sameKeys = (a, b) => a.length === b.length && a.every((k, i) => k === b[i]);

function findSubtree(n, keys) {
  if (!n) return null;
  if (n.k) return sameKeys([keyOf(n)], keys) ? n : null;
  if (sameKeys(leafKeys(n), keys)) return n;
  return findSubtree(n.a, keys) || findSubtree(n.b, keys);
}

function replaceSubtree(n, target, repl) {
  if (!n) return null;
  if (n === target) return repl;
  if (n.k) return n;
  const a = replaceSubtree(n.a, target, repl);
  const b = replaceSubtree(n.b, target, repl);
  return a === n.a && b === n.b ? n : { ...n, a, b };
}

// reinsert puts a reopened pane back next to the sibling subtree it was split
// with. Returns null when that subtree no longer exists (caller opens a new
// tab instead); a stale placement is never guessed into a different slot.
export function reinsert(tree, placement, leaf) {
  const p = normalizePlacement(placement);
  if (!tree || !leaf || !p) return null;
  const sibling = findSubtree(tree, p.siblings);
  if (!sibling) return null;
  const split = p.side === 'a' ? { d: p.dir, r: p.r, a: leaf, b: sibling } : { d: p.dir, r: p.r, a: sibling, b: leaf };
  return evenAfterInsert(tree, sibling, replaceSubtree(tree, sibling, split), split);
}

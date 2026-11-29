// 平铺显示 (FT19-01, FT156-01). Only edits the current context's tab layout
// (tile-model.js): terminals keep running and keep their streams, no PTY call
// is made. A tile tab remembers where each pane came from; closing it asks
// whether to put them back. While it is open, Agents started later are
// offered by a 「加入平铺」 button in the tab bar (never moved on their own),
// and an Agent that ended gets 「移出平铺」 in its pane head. 均分窗格 is
// terminals.js's equalizeTab (split-model), one command for both.
//
// The sidebar has no multi-select on this line (FT6-02 is not merged), so the
// tile command takes every live Agent of the current context: for a task that
// is the task's Agents.
import { h, icon, bus } from './util.js';
import { modal, toast } from './ui.js';
import { tileTabs, untileTabs, returnable, joinTile, joinState, leaveTile, tileOffer, MAX_TILE } from './tile-model.js';

let L = null; // layout access handed over by terminals.js

const isAgent = (p) => p?.kind === 'terminal' && (!!p.agent || !!p.info?.unmanaged?.engine) && p.info?.alive !== false;
const tileId = () => 'tile-' + Date.now().toString(36);
let extra = 0;
const extraId = () => `tab-back-${Date.now().toString(36)}-${++extra}`;

// Replace the context's tabs and show `active`. Tabs that went away drop
// their broadcast silently; a tab that lost panes re-checks its own.
function apply(c, tabs, active) {
  const ids = new Set(tabs.map((t) => t.id));
  for (const t of c.tabs) if (!ids.has(t.id)) L.stopBroadcast(t, { message: '' });
  c.tabs.splice(0, c.tabs.length, ...tabs);
  L.commit(active);
  paintTileJoin();
}

const agentKeys = (c) => (c?.tabs || []).flatMap((t) => L.leafKeys(t.tree)).filter((k) => isAgent(L.pane(k)));
// ctx: tile that context (a task row's menu); it becomes the current one.
export function tileAgents(ctx = null) {
  if (ctx && ctx !== L.cur()) { L.want(ctx); if (L.cur() !== ctx) return false; }
  const c = L.tabs();
  if (!c) return false;
  const keys = agentKeys(c);
  const offer = tileOffer(keys.length);
  if (!offer.ok) {
    toast(keys.length > MAX_TILE ? `${offer.why}；同时看更多请用总览（${L.shortcutOf('overview')}）` : offer.why, keys.length > MAX_TILE ? 'warn' : '');
    return false;
  }
  const focused = c.tabs.find((t) => t.id === c.active)?.focus;
  const r = tileTabs(c.tabs, keys, L.paneKey, tileId());
  if (!r) return false;
  if (keys.includes(focused)) r.tile.focus = focused;
  apply(c, r.tabs, r.tile.id);
  return true;
}

// ---------- FT156-02 entries: tab menu and the sidebar's task row ----------
const ENTRY = '平铺这个任务的 Agent';
function entry(c, ctx = null) {
  const offer = tileOffer(agentKeys(c).length);
  return { label: ENTRY, icon: 'layout', disabled: !offer.ok, title: offer.why || '把这个任务里运行中的 Agent 移进一个标签并排显示，关闭时可放回原处', onClick: () => tileAgents(ctx) };
}
export const tileTabMenuItem = () => entry(L.tabs());
// A task row of the current workspace; another workspace says to open it first.
export function tileSidebarMenu(ws, it) {
  if (!L || it.kind !== 'task' || it.retired) return [];
  if (ws.id !== L.wsId()) return [{ label: ENTRY, icon: 'layout', disabled: true, title: '先打开这个工作区' }];
  return [entry(L.tabsOf(it.key), it.key)];
}

// ---------- FT156-01 加入平铺 / 移出平铺 ----------
// The tile tab of the current context the button and chips act on: the
// active one when it is a tile tab, else the first.
function tileOf(c) {
  const active = c?.tabs.find((t) => t.id === c.active);
  return active?.tile ? active : c?.tabs.find((t) => t.tile) || null;
}
// Live Agents of this context outside every tile tab, in tab order.
function waiting(c) {
  return c.tabs.filter((t) => !t.tile).flatMap((t) => L.leafKeys(t.tree)).filter((k) => isAgent(L.pane(k)));
}
let joinBtn = null;
export function tileJoinButton() {
  // Named before it first shows too (a hidden button is still listed).
  joinBtn = h('button.btn.sm.tile-join', { type: 'button', hidden: true, title: '加入平铺', 'aria-label': '加入平铺', onclick: () => joinWaiting() }, icon('layout'), h('span'));
  return joinBtn;
}
export function paintTileJoin() {
  if (!L) return;
  paintLeaves();
  if (!joinBtn) return;
  const c = L.tabs();
  const tile = tileOf(c);
  const keys = tile ? waiting(c) : [];
  const st = tile ? joinState(L.leafKeys(tile.tree).length, keys.length) : null;
  joinBtn.hidden = !st;
  if (!st) return;
  joinBtn.lastChild.textContent = st.label;
  joinBtn.disabled = st.disabled;
  const names = keys.map((k) => `「${L.pane(k).label()}」`).join('、');
  joinBtn.title = st.disabled
    ? `平铺标签已有 ${MAX_TILE} 个窗格，放不下 ${names}`
    : `把 ${names} 移进平铺标签${keys.length > st.n ? `（只放得下 ${st.n} 个）` : ''}`;
  joinBtn.setAttribute('aria-label', joinBtn.title);
}
function joinWaiting() {
  const c = L.tabs();
  const tile = tileOf(c);
  if (!tile) return false;
  // Read again at click time: the list may have changed since the paint.
  const keys = waiting(c);
  const r = joinTile(c.tabs, tile.id, keys, L.paneKey);
  if (!r) { paintTileJoin(); toast(keys.length ? `平铺标签已满（最多 ${MAX_TILE} 个）` : '没有要加入平铺的 Agent'); return false; }
  apply(c, r.tabs, r.tile.id);
  if (r.added.length < keys.length) toast(`平铺标签最多 ${MAX_TILE} 个，还有 ${keys.length - r.added.length} 个 Agent 留在原标签`, 'warn');
  return true;
}
// An Agent pane whose process ended, inside a tile tab.
const ended = (p) => p?.kind === 'terminal' && (!!p.agent || !!p.info?.unmanagedExited?.engine) && p.info?.alive === false;
const leaveBtns = new WeakMap(); // pane → its chip
function paintLeave(p) {
  const b = leaveBtns.get(p);
  if (!b) return;
  const c = L.tabs();
  b.hidden = !(ended(p) && c?.tabs.some((t) => t.tile && L.leafKeys(t.tree).includes(p.key)));
}
// The current context's panes; another context repaints when its strip renders.
function paintLeaves() {
  const c = L?.tabs();
  for (const t of c?.tabs || []) for (const k of L.leafKeys(t.tree)) paintLeave(L.pane(k));
}
function leave(p) {
  const c = L.tabs();
  const tile = c?.tabs.find((t) => t.tile && L.leafKeys(t.tree).includes(p.key));
  if (!tile) { paintLeave(p); return false; }
  const r = leaveTile(c.tabs, tile.id, p.key, L.paneKey, extraId);
  if (!r) return false;
  apply(c, r.tabs, r.tabs.some((t) => t.id === tile.id) ? tile.id : r.home);
  return true;
}

function untile(c, tab) {
  const r = untileTabs(c.tabs, tab.id, L.paneKey, extraId);
  if (!r) return false;
  const home = r.homes.get(tab.focus);
  apply(c, r.tabs, home || (r.tabs.some((t) => t.id === c.active) ? c.active : r.tabs[0]?.id || null));
  return true;
}
export function untileTab(tab) {
  const c = L.tabs();
  const now = c?.tabs.find((t) => t.id === tab.id);
  return !!now && untile(c, now);
}

// Before closeTabs ends anything, tile tabs (isTileTab) ask first.
// → 'cancel' (nothing happens), 'back' (the tile tabs were put back; the
// caller closes only the other tabs), 'end' (end everything; this dialog
// already said what still runs).
export async function confirmTileClose(tiles, liveText) {
  const n = tiles.reduce((s, t) => s + returnable(t, L.paneKey).length, 0);
  const v = await modal({
    title: '关闭平铺标签？', center: true,
    body: [h('p', `平铺标签里的 ${n} 个终端是从各自的标签移过来的。放回原处后它们照常运行，布局恢复成平铺之前的样子。`), liveText ? h('p', liveText) : null],
    buttons: [
      { label: '保持平铺', value: 'cancel' },
      { label: '结束并关闭', value: 'end', danger: true },
      { label: '放回原处', value: 'back', primary: true },
    ],
  });
  if (v !== 'back') return v || 'cancel';
  // The layout may have been rebuilt while the dialog was open (a terminal
  // list refresh replaces the tab objects): find the tabs again by id.
  const c = L.tabs();
  for (const { id } of tiles) { const t = c?.tabs.find((x) => x.id === id); if (t) untile(c, t); }
  return 'back';
}

export const isTileTab = (tab) => returnable(tab, L.paneKey).length > 0;

export function installTile(deps) {
  L = deps;
  deps.register('tileAgents', {
    title: '平铺显示同一任务的全部 Agent', icon: 'layout', category: '终端',
    enabled: () => !!L.tabs(),
    run: () => tileAgents(),
  });
  deps.paneChips.push((p) => {
    if (p.kind !== 'terminal') return null;
    const b = h('button.pane-link.tile-leave', { type: 'button', hidden: true, title: '这个 Agent 已结束：把它移回原来的标签，平铺里其余的窗格重新均分', onclick: () => leave(p) },
      icon('restore'), h('span', '移出平铺'));
    leaveBtns.set(p, b);
    return b;
  });
  bus.on('terminal-ended', paintLeaves);
  bus.on('terminals-changed', paintLeaves);
}

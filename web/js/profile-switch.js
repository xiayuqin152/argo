// 「切换默认 CLI」: one short status-bar entry for the CLIs new Agents start
// on; its tooltip names the current default per engine that has two or more
// to choose from. Its menu, opened above the item like the other status-bar
// menus, switches it by hand and then lists
// the running Agents still on another CLI of that engine. The user ticks
// the ones to restart in place on the new CLI (same session, same tab
// place: restart.js); the rest are not touched. A ticked Agent that is
// mid-turn or waiting is asked about once more before it is restarted.
// Nothing switches or restarts on its own. No dialog: one menu, redrawn in
// place for the three steps (pick, tick, confirm). Rules: profile-switch-model.js.
import { h, icon, cliLabel, cliLogo } from './util.js';
import { app } from './state.js';
import { api } from './api.js';
import { activeHostID } from './host-client.js';
import { cachedProfiles, refreshProfiles } from './profiles-cache.js';
import { recentCLIs, useCLI } from './terminals.js';
import { contextMenu, closeMenu, toast, toastError } from './ui.js';
import { restartOnProfile } from './restart.js';
import { cardOf } from './interrupt.js';
import { register } from './commands.js';
import {
  switchGroups, runningCounts, barState, pickRows, switchRows, plan,
  affectedHeader, AFFECTED_TITLE, actionLabel, confirmHeader, CONFIRM_TITLE, confirmLabel,
} from './profile-switch-model.js';

const groups = () => switchGroups(cachedProfiles(), recentCLIs());
const allCards = () => [...app.agentsByWs.values()].flat();
const wsName = (id) => app.workspaces.find((w) => w.id === id)?.name || '';

// The catalog is read once per host for the item; every later change of it
// (the ＋ menu's refresh, 添加 CLI) reaches the bar through the 'profiles' event.
let asked = '';
function ensureCatalog() {
  const host = activeHostID();
  if (asked === host) return;
  asked = host;
  refreshProfiles(host).catch(() => {});
}

const ITEM = 'button.sb-item.profile-switch'; // h()'s form and the DOM selector at once

// profileSwitchItem is the status-bar button; null while no engine has two
// CLIs to choose from (or the catalog is not read yet).
export function profileSwitchItem() {
  ensureCatalog();
  const state = barState(groups(), cliLabel);
  if (!state) return null;
  return h(ITEM, {
    type: 'button', dataset: { key: 'profile-switch' }, title: state.title, 'aria-label': '新建 Agent 的默认 CLI，点击管理', 'aria-haspopup': 'menu',
    onclick: (e) => openSwitchMenu(e.currentTarget),
  }, icon('agents'), '新建默认');
}

// The one open menu: mode 'pick' (the CLIs; `reading` while loomd is asked who
// is still on the old one), 'affected' (tick Agents) or 'confirm' (busy ones).
let view = null;

// A menu row closes the menu before it runs (unless it keeps it), and closing
// forgets `view`: every handler works on the `state` it was drawn from.
const live = (state) => view === state && state.el.isConnected;

function items(state) {
  if (state.mode === 'pick') {
    const running = runningCounts(allCards());
    const out = [];
    for (const g of groups()) {
      out.push({ header: g.header });
      for (const r of pickRows(g, running, cliLabel)) {
        out.push({ id: r.id, label: r.label, logo: cliLogo(r.name, g.engine), checked: r.checked, disabled: r.disabled, sub: r.sub, title: r.title, keep: true, onClick: () => choose(state, r.name) });
      }
    }
    if (state.reading) out.push('-', { header: '正在查看哪些 Agent 还在用别的 CLI…' });
    return [{ header: '新建 Agent 默认用', title: '换一个后，新建 Agent 和「再开一个」默认用它。已经在运行的 Agent 不会被改动，下一步可以选哪些重启到新的 CLI 上。' }, ...out];
  }
  const label = cliLabel(state.target);
  if (state.mode === 'affected') {
    const n = plan(state.rows, state.picked).list.length;
    return [
      { header: affectedHeader(state.rows.length, label), title: AFFECTED_TITLE },
      ...state.rows.map((r) => ({
        id: `run:${r.run}`, label: r.name, checked: state.picked.has(r.run), checkbox: true, disabled: !r.ok, sub: r.sub, warn: !!r.busy, title: r.title, keep: true,
        onClick: () => { if (state.picked.has(r.run)) state.picked.delete(r.run); else state.picked.add(r.run); redraw(state); },
      })),
      '-',
      { id: 'restart', label: actionLabel(n), icon: 'refresh', disabled: !n, keep: true, title: AFFECTED_TITLE, onClick: () => go(state) },
      { id: 'later', label: '暂不重启', title: '默认已经切换；这些 Agent 继续在原来的 CLI 上运行' },
    ];
  }
  const { list, busy } = plan(state.rows, state.picked);
  return [
    { header: confirmHeader(busy.length), title: CONFIRM_TITLE },
    ...busy.map((r) => ({ id: `busy:${r.run}`, label: r.name, sub: r.sub, warn: true, disabled: true, title: r.title })),
    { header: '正在运行的先打断再重启；在等你回答的直接重启，它们还没写进会话的内容会丢。' },
    '-',
    { id: 'confirm', label: confirmLabel(list.length), icon: 'refresh', danger: true, onClick: () => execute(state, list, new Set(busy.map((r) => r.run))) },
    { id: 'back', label: '返回', keep: true, onClick: () => { state.mode = 'affected'; redraw(state); } },
  ];
}

// The menu grows upwards from the status bar: keep its bottom edge at the item.
// The bar rebuilds its buttons on every event (switching the default changes
// the item's text), so the item is found again when the one clicked is gone.
function place(state) {
  if (!state.anchor.isConnected) state.anchor = document.querySelector(ITEM) || state.anchor;
  if (!state.anchor.isConnected) return;
  const r = state.anchor.getBoundingClientRect();
  // Near the right edge the menu is squeezed to the room left of it and widens once it moves
  // left: measure it where there is room, so the clamp below sees its real width.
  state.el.style.left = '4px';
  const box = state.el.getBoundingClientRect();
  state.el.style.left = Math.max(4, Math.min(r.left, innerWidth - box.width - 6)) + 'px';
  state.el.style.top = Math.max(4, r.top - 8 - box.height) + 'px';
}

function redraw(state) {
  if (!live(state)) return;
  state.el._setItems(items(state));
  place(state);
}

export function openSwitchMenu(anchor) {
  if (!anchor?.isConnected) return false;
  const r = anchor.getBoundingClientRect();
  const state = { mode: 'pick', anchor, reading: false, rows: [], cards: new Map(), picked: new Set(), target: '' };
  view = state;
  const el = contextMenu(r.left, 0, [], { label: '默认 CLI', anchor });
  state.el = el;
  const restore = el._restore;
  el._restore = (reason) => { if (view === state) view = null; restore(reason); };
  redraw(state);
  (el.querySelector('[aria-checked="true"]') || el.querySelector('[role^="menuitem"]:not([aria-disabled])'))?.focus();
  return true;
}

// choose makes `name` the default (it may be it already: then only the list
// follows) and asks which running Agents are still on another CLI of its
// engine.
async function choose(state, name) {
  const g = groups().find((x) => x.options.some((p) => p.name === name));
  if (!g || state.reading) return;
  if (g.current.name !== name) useCLI(name);
  state.target = name;
  state.reading = true;
  redraw(state);
  let check, cards;
  try { [check, cards] = await Promise.all([api.profileSwitch(name), api.agents()]); }
  catch (e) {
    if (live(state)) closeMenu('action');
    toastError(`默认已切到 ${cliLabel(name)}，但没能读取哪些 Agent 还在用别的 CLI：`, e);
    return;
  }
  if (!live(state)) return;
  state.reading = false;
  state.cards = new Map(cards.map((a) => [a.run, a]));
  state.rows = switchRows(check, cards, { label: cliLabel, wsName });
  if (!state.rows.length) {
    closeMenu('action');
    toast(`新建 Agent 默认用 ${cliLabel(name)}`);
    return;
  }
  state.picked = new Set(state.rows.filter((r) => r.checked).map((r) => r.run));
  state.mode = 'affected';
  redraw(state);
}

// go: restart the ticked Agents, asking first when some are mid-turn.
function go(state) {
  const { list, busy } = plan(state.rows, state.picked);
  if (!list.length) return;
  if (busy.length) { state.mode = 'confirm'; redraw(state); return; }
  execute(state, list, new Set());
}

function execute(state, list, confirmed) {
  const { target, cards: read } = state;
  closeMenu('action');
  // The page's live cards say whether a turn started since the list was read.
  const cards = list.map((r) => cardOf(r.run) || read.get(r.run)).filter(Boolean);
  void restartOnProfile(cards, target, { confirmed, label: cliLabel(target) });
}

register('switchProfile', {
  title: '切换默认 CLI（账号）…', icon: 'arrowsRightLeft', category: 'Agent',
  enabled: () => groups().length > 0,
  why: () => '没有可切换的 CLI：同一引擎（Claude 系或 Codex 系）至少要有两个可用的 CLI',
  run: () => {
    const anchor = document.querySelector(ITEM);
    return anchor ? openSwitchMenu(anchor) : false;
  },
});

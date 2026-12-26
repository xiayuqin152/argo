// 「切换默认 CLI」 lives in the new Agent menu and command palette. It lists
// the running Agents still on another CLI of that engine. The user ticks
// the ones to restart in place on the new CLI (same session, same tab
// place: restart.js); the rest are not touched. A ticked Agent that is
// mid-turn or waiting is asked about once more before it is restarted.
// Nothing switches or restarts on its own. No dialog: one menu, redrawn in
// place for the three steps (pick, tick, confirm). Rules: profile-switch-model.js.
import { bus, cliLabel, cliLogo } from './util.js';
import { app } from './state.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { cachedProfiles, refreshProfiles } from './profiles-cache.js';
import { recentCLIs, useCLI } from './terminals.js';
import { contextMenu, closeMenu, toast, toastError } from './ui.js';
import { restartOnProfile } from './restart.js';
import { cardOf } from './interrupt.js';
import { register } from './commands.js';
import {
  switchGroups, runningCounts, pickRows, switchRows, plan,
  affectedHeader, AFFECTED_TITLE, actionLabel, confirmHeader, CONFIRM_TITLE, confirmLabel,
} from './profile-switch-model.js';

const groups = () => switchGroups(cachedProfiles(), recentCLIs());
const allCards = () => [...app.agentsByWs.values()].flat();
const wsName = (id) => app.workspaces.find((w) => w.id === id)?.name || '';

// The one open menu: mode 'pick' (the CLIs; `reading` while loomd is asked who
// is still on the old one), 'affected' (tick Agents) or 'confirm' (busy ones).
let view = null;

// A menu row closes the menu before it runs (unless it keeps it), and closing
// forgets `view`: every handler works on the `state` it was drawn from.
const live = (state) => view === state && state.el.isConnected && state.host === activeHostID();
bus.on('host', () => { if (view?.el.isConnected && view.host !== activeHostID()) closeMenu('host'); });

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

function redraw(state) {
  if (live(state)) state.el._setItems(items(state));
}

async function openSwitchMenu() {
  const host = activeHostID();
  const anchor = document.querySelector('.tab-new');
  if (cachedProfiles(host) === null) {
    try { await refreshProfiles(host); }
    catch (e) {
      if (host === activeHostID()) toastError('读取 CLI 列表失败：', e);
      return;
    }
  }
  if (host !== activeHostID()) return;
  if (!groups().length) {
    closeMenu('action');
    toast('同一引擎至少需要两个可用的 CLI 才能切换');
    return;
  }
  const r = anchor?.getBoundingClientRect();
  const state = { host, mode: 'pick', reading: false, rows: [], picked: new Set() };
  const el = contextMenu(r?.left ?? innerWidth / 2, r?.bottom + 4 || 40, items(state), { label: '默认 CLI', anchor });
  state.el = el;
  view = state;
  const restore = el._restore;
  el._restore = (reason) => { if (view === state) view = null; restore(reason); };
  el.querySelector('[aria-checked="true"]')?.focus();
}

// choose makes `name` the default (it may be it already: then only the list
// follows) and asks which running Agents are still on another CLI of its
// engine.
async function choose(state, name) {
  const g = groups().find((x) => x.options.some((p) => p.name === name));
  if (!live(state) || !g || state.reading) return;
  if (g.current.name !== name) useCLI(name);
  state.target = name;
  state.reading = true;
  redraw(state);
  const hostApi = apiFor(state.host);
  let check, cards;
  try { [check, cards] = await Promise.all([hostApi.profileSwitch(name), hostApi.agents()]); }
  catch (e) {
    if (!live(state)) return;
    closeMenu('action');
    toastError(`默认已切到 ${cliLabel(name)}，但没能读取哪些 Agent 还在用别的 CLI：`, e);
    return;
  }
  if (!live(state)) return;
  state.reading = false;
  const stamped = (cards || []).map((a) => (a?.hostID ? a : { ...a, hostID: state.host }));
  state.cards = new Map(stamped.map((a) => [a.run, a]));
  state.rows = switchRows(check, stamped, { label: cliLabel, wsName });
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
  if (state.host !== activeHostID()) return;
  const { target, cards: read } = state;
  closeMenu('action');
  // The page's live cards say whether a turn started since the list was read.
  const cards = list.map((r) => {
    const c = cardOf(r.run, state.host) || read.get(r.run);
    return c ? (c.hostID ? c : { ...c, hostID: state.host }) : null;
  }).filter(Boolean);
  void restartOnProfile(cards, target, { confirmed, label: cliLabel(target), hostID: state.host });
}

register('switchProfile', {
  title: '切换默认 CLI（账号）…', icon: 'arrowsRightLeft', category: 'Agent',
  enabled: () => cachedProfiles() === null || groups().length > 0,
  why: () => '同一引擎至少需要两个可用的 CLI',
  run: openSwitchMenu,
});

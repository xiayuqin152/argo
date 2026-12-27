// FT5-01: after 20 minutes hidden or unfocused, a dismissible line at the top
// of the sidebar says what the Agents of this host did meanwhile 「离开 1 小时
// 12 分：3 个做完 · 1 个出错 · 1 个等你」. Each part opens the overview
// filtered to those cards. It goes away on ×, on the next key sent to an Agent,
// on opening an Agent row, or after 60 s. Counts come from the cards the page
// already has (app.agentsByWs); nothing is fetched for it. The pure parts are
// in away-model.js. While 「我先走了」 (FT23-01, leave.js) is on, presence
// changes are ignored here; coming back from it calls showSince with the
// departure, and the line then also says when nothing happened.
import { h, icon, bus } from './util.js';
import { activeHostID, sameHostID } from './host-client.js';
import { app, hostFocused } from './state.js';
import { awaySummary, awayLabel, presenceStep, AWAY_KINDS, SHOW_FOR } from './away-model.js';
import { openOverview } from './overview.js';

// A click that activates the window lands right after the return; it is not
// yet an Agent operation.
const POINTER_GRACE = 1000;

let el = null;
let leftAt = 0;
let shown = null; // { since, back, timer, sig, force, hostID }
let held = false;

const here = () => document.visibilityState !== 'hidden' && document.hasFocus();
const cards = () => [...app.agentsByWs.values()].flat();

export function awayTip() {
  if (el) return el;
  el = h('div.sb-away', { hidden: true, role: 'status' });
  const check = () => {
    if (held) return;
    const now = Date.now();
    const step = presenceStep(leftAt, here(), now);
    leftAt = step.leftAt;
    if (step.since) show(step.since, now);
  };
  document.addEventListener('visibilitychange', check);
  window.addEventListener('focus', check);
  // Focus moving into the editor iframe also blurs the window, but
  // hasFocus() is already true during that blur (WebKit and Chromium).
  window.addEventListener('blur', check);
  document.addEventListener('keydown', onKey, true);
  document.addEventListener('pointerdown', onPointer, true);
  bus.on('agents', (ev) => { if (shown && (!ev?.hostID || sameHostID(ev.hostID, shown.hostID))) render(); });
  bus.on('host', () => { hide(); leftAt = 0; });
  bus.on('hosts-removed', (ids) => {
    if (shown && Array.isArray(ids) && ids.some((id) => sameHostID(id, shown.hostID))) hide();
  });
  check();
  return el;
}

function show(since, now, force = false, hostID = activeHostID()) {
  if (!hostFocused(hostID)) return;
  hide();
  shown = { since, back: now, timer: setTimeout(hide, SHOW_FOR), force, hostID };
  render();
}

// leave.js: hold the presence-based summary while the user has said they
// left; showSince is their return.
export function holdAway(on) {
  held = on;
  leftAt = 0;
  if (on) hide();
}
export function showSince(since, hostID = activeHostID()) {
  if (el && hostFocused(hostID)) show(since, Date.now(), true, hostID);
}

function hide() {
  if (!shown) return;
  clearTimeout(shown.timer);
  shown = null;
  el.hidden = true;
  el.textContent = '';
}

function render() {
  if (!shown || !hostFocused(shown.hostID)) { hide(); return; }
  const c = awaySummary(cards(), shown.since);
  // Agent events arrive often; rebuild (and re-announce) only on a change.
  const sig = `${c.done}/${c.error}/${c.waiting}`;
  if (sig === shown.sig) return;
  shown.sig = sig;
  el.textContent = '';
  el.hidden = !c.total && !shown.force;
  if (el.hidden) return;
  const parts = [];
  for (const [kind, suffix] of AWAY_KINDS) {
    if (!c[kind]) continue;
    if (parts.length) parts.push(h('span.sb-away-sep', { 'aria-hidden': 'true' }, '·'));
    const text = `${c[kind]} ${suffix}`;
    parts.push(h('button.sb-away-seg', { type: 'button', dataset: { kind }, title: '在总览里只看这些 Agent', 'aria-label': `${text}，在总览里查看`,
      onclick: () => { if (!shown || !hostFocused(shown.hostID)) { hide(); return; } const since = shown.since; hide(); openOverview({ away: { since, kind } }); } }, text));
  }
  // In a narrow sidebar the parts move under the lead as one group; × stays
  // on the right.
  el.append(
    h('span.sb-away-text', h('span.sb-away-lead', `离开 ${awayLabel(shown.back - shown.since)}：`), parts.length ? h('span.sb-away-parts', ...parts) : h('span', '没有 Agent 有新结果')),
    h('button.icon-btn.sb-away-close', { type: 'button', title: '关闭', 'aria-label': '关闭离开期间的摘要', onclick: hide }, icon('x')));
}

// Typing into an Agent terminal (or its composer) or session page is the next
// Agent operation. ⌘ shortcuts are page commands, not input to the Agent.
function onKey(e) {
  if (!shown || e.metaKey || ['Shift', 'Control', 'Alt', 'Meta'].includes(e.key)) return;
  if (agentPane(e.target)) hide();
}
function onPointer(e) {
  if (!shown || Date.now() - shown.back < POINTER_GRACE) return;
  if (e.target.closest?.('.t-row[data-kind="agent"]')) hide();
}
function agentPane(target) {
  if (!target?.closest) return false;
  if (target.closest('.session-info')) return true;
  const term = target.closest('.pane-term')?.dataset.term;
  return !!term && cards().some((a) => a.terminal === term);
}

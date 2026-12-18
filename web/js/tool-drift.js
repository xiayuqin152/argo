// 「当前有 N 个 Agent 是按旧设置启动的」 (FT52-02): under the browser and phone
// tool switches in settings, the running Agents whose launch registered that
// tool differently from the switch now. The line opens the list; each Agent
// has 「重启并接原会话」 (FT13-02, never forced), or the reason it has none —
// a turn running or a question waiting. Nothing restarts on its own.
// Data: GET /api/agents/tool-drift; the live cards (app.agents) decide the
// buttons, so an Agent that starts a turn while the list is open loses its
// button; loomd refuses a click that races a turn anyway (409 busy).
import { h, bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { hostFocused } from './state.js';
import { toast } from './ui.js';
import { cardOf, titleOf } from './interrupt.js';
import { restartBetweenTurns } from './restart.js';
import { driftOn, driftCountText, driftNote, restartReason } from './tool-drift-model.js';

// Per-host answer and per-tool open state survive the settings page's
// re-renders on the same host, without bleeding across hosts.
const states = new Map(); // hostID → { last, open, busy, inflight, again, gen }
const rows = new Map();   // Element → hostID

function stateOf(hostID = activeHostID()) {
  let st = states.get(hostID);
  if (!st) {
    st = { last: null, open: new Set(), busy: new Map(), inflight: null, again: false, gen: 0 };
    states.set(hostID, st);
  }
  return st;
}

// refresh reads the list again. A call while a read is in flight reads once
// more after it: the switch's PUT may land after the first read started.
function refresh(hostID = activeHostID()) {
  const st = stateOf(hostID);
  if (st.inflight) { st.again = true; return st.inflight; }
  const gen = st.gen;
  const req = apiFor(hostID).toolDrift().then((d) => {
    if (states.get(hostID) === st && st.gen === gen && hostFocused(hostID)) {
      st.last = d;
      st.busy.clear();
    }
  }, () => {
    if (states.get(hostID) === st && st.gen === gen) {
      st.last = null;
      st.busy.clear();
    }
  }).finally(() => {
    if (st.inflight === req) st.inflight = null;
    if (states.get(hostID) === st && st.gen === gen) {
      if (hostFocused(hostID)) {
        fillAll(hostID);
        if (st.again) { st.again = false; refresh(hostID); }
      } else {
        st.again = false;
      }
    }
  });
  st.inflight = req;
  return req;
}

function fillAll(targetHost = activeHostID()) {
  for (const [el, rowHost] of rows) {
    if (!el.isConnected) { rows.delete(el); continue; }
    if (rowHost === targetHost && hostFocused(rowHost)) fill(el, rowHost);
  }
}

bus.on('agents', (d) => {
  const hostID = d?.hostID || activeHostID();
  if (rows.size && hostFocused(hostID)) fillAll(hostID);
});
bus.on('host', () => {
  const cur = activeHostID();
  for (const [id, st] of states) {
    if (id !== cur) {
      st.gen++;
      st.last = null;
      st.busy.clear();
      st.inflight = null;
      st.again = false;
    }
  }
  for (const el of [...rows.keys()]) if (!el.isConnected) rows.delete(el);
  if (rows.size) fillAll(cur);
});
bus.on('hosts-removed', (ids) => {
  for (const id of ids || []) {
    states.delete(id);
    for (const [el, rowHost] of [...rows.entries()]) {
      if (rowHost === id || !el.isConnected) rows.delete(el);
    }
  }
});

async function restart(a, hostID = activeHostID()) {
  if (!hostFocused(hostID)) return;
  const card = { ...(cardOf(a.run, hostID) || a), hostID };
  const out = await restartBetweenTurns(card);
  if (out?.stale || !hostFocused(hostID)) return;
  if (out?.res) {
    toast(`已重启「${titleOf(card)}」，接着原会话`);
    await refresh(hostID);
  } else if (out?.busy) {
    stateOf(hostID).busy.set(a.run, out.busy);
    toast(`「${titleOf(card)}」没有重启：${out.busy}`, 'warn');
    fillAll(hostID);
  } else if (out?.error) {
    toast(`重启「${titleOf(card)}」失败：${out.error}`, 'err');
  }
}

function fill(el, hostID = rows.get(el) || activeHostID()) {
  if (!hostFocused(hostID)) {
    el.hidden = true;
    el.replaceChildren();
    return;
  }
  const st = stateOf(hostID);
  const tool = el.dataset.tool;
  const list = driftOn(st.last, tool);
  el.hidden = !list.length;
  if (!list.length) { el.replaceChildren(); return; }
  const isOpen = st.open.has(tool);
  const toggle = h('button.link.drift-toggle', { type: 'button', 'aria-expanded': String(isOpen),
    onclick: () => { if (st.open.has(tool)) st.open.delete(tool); else st.open.add(tool); fill(el, hostID); } }, driftCountText(list.length));
  const items = isOpen ? h('ul.drift-list', list.map((a) => {
    const card = cardOf(a.run, hostID);
    const why = restartReason(a, card, st.busy.get(a.run));
    return h('li.drift-item', { dataset: { run: a.run } },
      h('span.drift-title', { title: a.wsName || '' }, titleOf(card || a)),
      h('span.drift-note', driftNote(a, tool)),
      why ? h('span.drift-why', why)
        : h('button.btn.sm.drift-restart', { type: 'button', title: '结束它的进程，用同一个会话重新启动，换上现在的工具设置', onclick: () => restart(a, hostID) }, '重启并接原会话'));
  })) : null;
  el.replaceChildren(toggle, items || '');
}

export const refreshToolDrift = (hostID = activeHostID()) => refresh(hostID);

// toolDriftRow is the line under the switch of tool (an MCP server name).
export function toolDriftRow(tool, { fetch = true, hostID = activeHostID() } = {}) {
  const el = h('div.drift-row', { dataset: { tool }, hidden: true, role: 'group', 'aria-label': '按旧设置启动的 Agent' });
  rows.set(el, hostID);
  fill(el, hostID);
  if (fetch) refresh(hostID);
  return el;
}

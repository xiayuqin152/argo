// 「当前有 N 个 Agent 是按旧设置启动的」 (FT52-02): under the browser and phone
// tool switches in settings, the running Agents whose launch registered that
// tool differently from the switch now. The line opens the list; each Agent
// has 「重启并接原会话」 (FT13-02, never forced), or the reason it has none —
// a turn running or a question waiting. Nothing restarts on its own.
// Data: GET /api/agents/tool-drift; the live cards (app.agents) decide the
// buttons, so an Agent that starts a turn while the list is open loses its
// button; loomd refuses a click that races a turn anyway (409 busy).
import { h, bus } from './util.js';
import { api } from './api.js';
import { toast } from './ui.js';
import { cardOf, titleOf } from './interrupt.js';
import { restartBetweenTurns } from './restart.js';
import { driftOn, driftCountText, driftNote, restartReason } from './tool-drift-model.js';

// The last answer and per-tool open state survive the settings page's
// re-renders, so a re-render shows the old line until the new answer lands
// (no loading flash).
let last = null;
const open = new Set();
const busy = new Map(); // run → loomd's refusal since the list was read
const rows = new Set(); // mounted row elements, re-filled on Agent events
let inflight = null, again = false;

// refresh reads the list again. A call while a read is in flight reads once
// more after it: the switch's PUT may land after the first read started.
function refresh() {
  if (inflight) { again = true; return inflight; }
  inflight = api.toolDrift().then((d) => { last = d; busy.clear(); }, () => {}).finally(() => {
    inflight = null;
    fillAll();
    if (again) { again = false; refresh(); }
  });
  return inflight;
}

function fillAll() {
  for (const el of rows) {
    if (el.isConnected) fill(el);
    else rows.delete(el);
  }
}
bus.on('agents', () => { if (rows.size) fillAll(); });

async function restart(a) {
  const card = cardOf(a.run) || { ...a };
  const out = await restartBetweenTurns(card);
  if (out.res) {
    toast(`已重启「${titleOf(card)}」，接着原会话`);
    await refresh();
  } else if (out.busy) {
    busy.set(a.run, out.busy);
    toast(`「${titleOf(card)}」没有重启：${out.busy}`, 'warn');
    fillAll();
  } else toast(`重启「${titleOf(card)}」失败：${out.error}`, 'err');
}

function fill(el) {
  const tool = el.dataset.tool;
  const list = driftOn(last, tool);
  el.hidden = !list.length;
  if (!list.length) { el.replaceChildren(); return; }
  const isOpen = open.has(tool);
  const toggle = h('button.link.drift-toggle', { type: 'button', 'aria-expanded': String(isOpen),
    onclick: () => { if (open.has(tool)) open.delete(tool); else open.add(tool); fill(el); } }, driftCountText(list.length));
  const items = isOpen ? h('ul.drift-list', list.map((a) => {
    const card = cardOf(a.run);
    const why = restartReason(a, card, busy.get(a.run));
    return h('li.drift-item', { dataset: { run: a.run } },
      h('span.drift-title', { title: a.wsName || '' }, titleOf(card || a)),
      h('span.drift-note', driftNote(a, tool)),
      why ? h('span.drift-why', why)
        : h('button.btn.sm.drift-restart', { type: 'button', title: '结束它的进程，用同一个会话重新启动，换上现在的工具设置', onclick: () => restart(a) }, '重启并接原会话'));
  })) : null;
  el.replaceChildren(toggle, items || '');
}

export const refreshToolDrift = () => refresh();

// toolDriftRow is the line under the switch of tool (an MCP server name).
export function toolDriftRow(tool, { fetch = true } = {}) {
  const el = h('div.drift-row', { dataset: { tool }, hidden: true, role: 'group', 'aria-label': '按旧设置启动的 Agent' });
  rows.add(el);
  fill(el);
  if (fetch) refresh();
  return el;
}

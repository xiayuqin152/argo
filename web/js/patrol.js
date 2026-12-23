// FT173-01: an Agent that keeps sleeping and looking at its workers shows
// 「巡视中 · 第 N 次等待 · 已 X」 in its pane head (loomd's state.Patrolling;
// usage.js has the wording), with 「停止巡视」. Only a click sends anything:
// PATROL_STOP_TEXT through deliver, "now" so it reaches the CLI while it
// works; loomd still writes nothing while a dialog is on screen (D69).
import { h, bus } from './util.js';
import { activeHostID } from './host-client.js';
import { toast } from './ui.js';
import { paneChips, allPanes } from './terminals.js';
import { patrolOf, patrolText, PATROL_STOP_TEXT } from './usage.js';

const chips = new WeakMap(); // pane -> {box, text}

function paint(pane) {
  const c = chips.get(pane);
  if (!c) return;
  if (!pane.agent) { c.box.hidden = true; return; }
  const p = patrolOf(pane.card?.());
  c.box.hidden = !p;
  if (p) c.text.textContent = patrolText(p);
}

paneChips.push((pane) => {
  if (!pane.agent) return null;
  const text = h('span.pane-patrol-text');
  const box = h('span.pane-patrol', { hidden: true }, text,
    h('button.pane-link', { type: 'button', title: `向这个 Agent 发送「${PATROL_STOP_TEXT}」`, onclick: () => stopPatrol(pane) }, '停止巡视'));
  chips.set(pane, { box, text });
  pane.onHeadUpdate?.(() => paint(pane));
  paint(pane);
  return box;
});
bus.on('agents', (d) => { for (const p of allPanes()) if (!d?.wsID || p.ws === d.wsID) paint(p); });
bus.on('terminals-changed', () => { for (const p of allPanes()) if (chips.has(p)) paint(p); });

async function stopPatrol(pane) {
  const run = pane?.agent?.run;
  if (!run) return;
  const hostID = pane.hostID || activeHostID();
  if (hostID !== activeHostID()) {
    toast('请先切回这个 Agent 所在的主机，再停止巡视', 'warn');
    return;
  }
  // delivery.js pulls in the Agent views, which import terminals.js.
  const { deliver } = await import('./delivery.js');
  const r = await deliver({ terminal: pane.id, run, hostID, text: PATROL_STOP_TEXT, submit: true, source: 'patrol', when: 'now' });
  if (r.delivered) toast(`已向 ${r.name} 发送「停止巡视」`, 'ok');
}

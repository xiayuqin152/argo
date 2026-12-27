// A run the user handed to a fork (FT34-04: its card carries handedTo). The
// source keeps running — it is the user's session — but before the user sends
// it a message (deliver(): composer, references, review notes; or typing in
// its terminal) they confirm once; going on takes it back (DELETE …/handed).
import { h, bus, cliLabel } from './util.js';
import { apiFor } from './api.js';
import { activeHostID, HostScopedMap } from './host-client.js';
import { app } from './state.js';
import { modal, toast, toastError } from './ui.js';
import { setInputHold } from './terminals.js';
import { handedText } from './fork-model.js';

const asking = new HostScopedMap(); // host + run → Promise<boolean>, one dialog per run

// confirmHanded resolves true when the message may go to run.
export function confirmHanded(run, { hostID, ws, valid = () => true } = {}) {
  const originActiveHost = activeHostID(), targetHost = hostID || originActiveHost;
  const ownAsking = asking.bound(targetHost);
  const findCard = () => {
    if (!run) return { card: null, wsID: ws || '' };
    const byWs = app.agentsByWs?.bound?.(targetHost);
    if (byWs) {
      if (ws && byWs.has(ws)) {
        const hit = (byWs.get(ws) || []).find((x) => x.run === run);
        if (hit) return { card: hit, wsID: ws };
      }
      for (const [wsID, list] of byWs) {
        const hit = (list || []).find((x) => x.run === run);
        if (hit) return { card: hit, wsID };
      }
    }
    if (targetHost === originActiveHost) {
      const hit = app.agents?.get?.(run) || null;
      if (hit) return { card: hit, wsID: ws || app.wsId || '' };
    }
    return { card: null, wsID: ws || '' };
  };
  const initial = findCard();
  const a = initial.card;
  if (!a?.handedTo) return Promise.resolve(true);
  if (ownAsking.has(run)) return ownAsking.get(run);
  const p = (async () => {
    const ok = await modal({
      title: handedText(a.handedTo), center: true,
      body: h('p', `「${a.title || cliLabel(a.profile)}」的工作已交接给 ${a.handedTo.name || '另一个 Agent'}。仍要给它发消息吗？发送后它不再标为已交接。`),
      buttons: [{ label: '取消', value: false }, { label: '仍要发送', primary: true, value: true }],
    });
    if (!ok || activeHostID() !== originActiveHost || !valid()) return false;
    try { await apiFor(targetHost).clearHanded(run); } catch (e) { toastError('取消「已交接」标记失败：', e, { kind: 'warn' }); return true; }
    a.handedTo = null;
    const live = findCard();
    if (live.card) live.card.handedTo = null;
    if (targetHost === activeHostID()) {
      const boundCard = app.agents?.get?.(run);
      if (boundCard) boundCard.handedTo = null;
    }
    const wsID = live.wsID || initial.wsID || '';
    if (targetHost !== activeHostID()) bus.emit('agents-host', { hostID: targetHost, wsID });
    else if (wsID && app.wsId && wsID !== app.wsId) bus.emit('agents', { hostID: targetHost, wsID });
    else bus.emit('agents-changed');
    return true;
  })().finally(() => ownAsking.delete(run));
  ownAsking.set(run, p);
  return p;
}

// Keystrokes typed into a handed Agent's terminal wait for the answer and
// are sent after 「仍要发送」, dropped after 「取消」.
const held = new Map(); // pane → typed text
bus.on('terminal-disposed', ({ hostID, id } = {}) => {
  const hID = hostID || activeHostID();
  for (const pane of [...held.keys()]) {
    if (pane.id === id && (pane.hostID || activeHostID()) === hID) held.delete(pane);
  }
});
setInputHold((pane, data) => {
  const run = pane.agent?.run;
  const card = pane.card?.() || (run && (!pane.hostID || pane.hostID === activeHostID()) ? app.agents?.get?.(run) : null);
  if (!run || !card?.handedTo) return false;
  if (held.has(pane)) { held.set(pane, held.get(pane) + data); return true; }
  held.set(pane, data);
  confirmHanded(run, {
    hostID: pane.hostID,
    ws: pane.ws,
    valid: () => !pane.released && pane.agent?.run === run,
  }).then((ok) => {
    const text = held.get(pane);
    held.delete(pane);
    if (ok && text && !pane.released && pane.agent?.run === run) pane.userInput(text);
  });
  return true;
});

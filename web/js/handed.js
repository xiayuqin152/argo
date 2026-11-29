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
export function confirmHanded(run, { valid = () => true } = {}) {
  const hostID = activeHostID(), ownAsking = asking.bound(hostID);
  const a = run && app.agents.get(run);
  if (!a?.handedTo) return Promise.resolve(true);
  if (ownAsking.has(run)) return ownAsking.get(run);
  const p = (async () => {
    const ok = await modal({
      title: handedText(a.handedTo), center: true,
      body: h('p', `「${a.title || cliLabel(a.profile)}」的工作已交接给 ${a.handedTo.name || '另一个 Agent'}。仍要给它发消息吗？发送后它不再标为已交接。`),
      buttons: [{ label: '取消', value: false }, { label: '仍要发送', primary: true, value: true }],
    });
    if (!ok || activeHostID() !== hostID || !valid()) return false;
    try { await apiFor(hostID).clearHanded(run); } catch (e) { toastError('取消「已交接」标记失败：', e, { kind: 'warn' }); return true; }
    a.handedTo = null;
    bus.emit('agents-changed');
    return true;
  })().finally(() => ownAsking.delete(run));
  ownAsking.set(run, p);
  return p;
}

// Keystrokes typed into a handed Agent's terminal wait for the answer and
// are sent after 「仍要发送」, dropped after 「取消」.
const held = new Map(); // pane → typed text
setInputHold((pane, data) => {
  const run = pane.agent?.run;
  if (!app.agents.get(run)?.handedTo) return false;
  if (held.has(pane)) { held.set(pane, held.get(pane) + data); return true; }
  held.set(pane, data);
  confirmHanded(run).then((ok) => {
    const text = held.get(pane);
    held.delete(pane);
    if (ok && text) pane.userInput(text);
  });
  return true;
});

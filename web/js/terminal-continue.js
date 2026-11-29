import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { h, bus } from './util.js';
import { toastError } from './ui.js';
import { terminalContinueText } from './terminal-continue-model.js';

// Capture the owning host when rendering: a later host switch cannot retarget
// a queued click. The server rechecks the original CLI/session before input.
export function terminalContinueChip(terminal, v, hostID = activeHostID()) {
  if (!v) return null;
  const label = terminalContinueText(v);
  const row = h('span.terminal-continue', { role: 'status', title: label, dataset: { wake: v.id } }, h('span', label));
  if (v.status !== 'pending') return row;
  const hostApi = apiFor(hostID);
  const act = (now) => async (event) => {
    event.stopPropagation();
    const button = event.currentTarget;
    button.disabled = true;
    try {
      if (now) await hostApi.continueTerminalNow(terminal, v.id);
      else await hostApi.cancelTerminalWake(terminal, v.id);
      bus.emit('agent-extras');
    } catch (e) { toastError(now ? '续跑失败：' : '取消失败：', e); }
    finally { button.disabled = false; }
  };
  row.append(h('button.btn.sm', { type: 'button', onclick: act(false) }, '取消'),
    h('button.btn.sm', { type: 'button', onclick: act(true) }, '立即继续'));
  return row;
}

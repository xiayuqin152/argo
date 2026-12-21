// FT7-02: 「现在压缩」 in an Agent's usage popover while its context is in the
// warn zone and it is idle, so the user can compact between turns instead of
// having an automatic compaction interrupt the next one. Argo does not turn
// the CLI's own automatic compaction off; this only moves the compaction to a
// moment the user is not waiting.
// A managed Agent's command goes through deliver(), the one write path into
// Agent terminals: loomd queues it if the Agent turned busy before the write.
// A CLI the user started by hand has no queue: loomd types the command itself
// (POST /api/terminals/{id}/compact) after re-reading the CLI's state, the
// input box and any dialog on the terminal's own host, and says why when it
// does not.
import { h } from './util.js';
import { toast, toastError } from './ui.js';
import { usagePopActions, closeUsagePopover, focusTerminal } from './terminals.js';
import { deliver } from './delivery.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { errorParts } from './error-model.js';
import { compactCommand, unmanagedCompactCommand } from './compact-model.js';

const offer = (pane) => {
  if (pane.info.alive === false) return '';
  return pane.agent ? compactCommand(pane.card()) : unmanagedCompactCommand(pane.info.unmanaged);
};

usagePopActions.push((pane) => {
  const cmd = offer(pane);
  if (!cmd) return null;
  const hand = !pane.agent;
  return h('div.up-act',
    h('button.btn.sm', { type: 'button', title: hand ? `向这个终端里的 CLI 发送 ${cmd}` : `向这个 Agent 发送 ${cmd}`, onclick: () => compactNow(pane) }, '现在压缩'),
    h('span.hint', hand ? `这一轮已结束，发送 ${cmd}；CLI 自己的自动压缩照常保留，这里只是把压缩挪到回合之间`
      : `空闲时手动压缩，发送 ${cmd}`));
});

async function compactNow(pane) {
  // The popover may still show a card that has moved on (a turn started
  // between its last refill and this click): ask again, send nothing.
  const cmd = offer(pane);
  if (!cmd) {
    // Only an unmanaged offer loses several independent conditions (idle,
    // session and context). Keep the managed path's existing wording.
    toast(pane.agent ? 'Agent 已不在空闲状态，没有发送压缩命令' : '当前已不再满足压缩条件，没有发送压缩命令', 'warn');
    closeUsagePopover();
    return;
  }
  closeUsagePopover();
  const hostID = pane.hostID || activeHostID();
  if (pane.agent) {
    if (hostID !== activeHostID()) {
      toast('请先切回这个 Agent 所在的主机，再发送压缩命令', 'warn');
      return;
    }
    await deliver({ terminal: pane.id, run: pane.agent.run, hostID, text: cmd, submit: true, source: 'compact' });
    return;
  }
  // The host is the terminal's own, not whichever is focused when loomd answers.
  try {
    await apiFor(hostID).compactTerminal(pane.id);
    if (hostID === activeHostID()) focusTerminal(pane.id);
  } catch (e) {
    if (e.status === 409) toast(errorParts(e).summary, 'warn'); // loomd's reason: busy, draft, dialog, context no longer high…
    else toastError('压缩命令没有发送：', e);
  }
}

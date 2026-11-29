// MAC-04 / N11: the reconnect strip over the Mac title bar (shell-status-model.js).
// It sits in the 28 px title bar row, so it never moves or covers the
// terminals; the only control, 「重新连接」, is at the right end, outside both
// native drag strips (the traffic lights and the centred third).
import { bus, h } from './util.js';
import { linkShell, linkUnknown } from './link.js';
import { LinkNoticeGate } from './link-notice.js';
import { shellStrip } from './shell-status-model.js';
import { manualReconnect } from './reconnect.js';

export function initShellStatus(parent = document.body) {
  const label = h('span.ls-text');
  const button = h('button.ls-retry', { type: 'button', onclick: () => manualReconnect() }, '重新连接');
  const el = h('div#link-strip', { role: 'status', 'aria-live': 'polite', hidden: true }, h('span.conn-dot'), label, button);
  parent.append(el);
  const gate = new LinkNoticeGate();
  let timer = 0;
  const render = () => {
    clearTimeout(timer); timer = 0;
    const strip = shellStrip(linkShell(), { unknown: linkUnknown() });
    const g = gate.update(strip);
    if (!g.show) {
      el.hidden = true;
      if (g.dueAt) timer = setTimeout(render, Math.max(0, g.dueAt - Date.now()));
      return;
    }
    el.hidden = false;
    el.dataset.kind = strip.kind;
    label.textContent = strip.text;
    el.title = strip.title;
    button.hidden = !strip.retry;
  };
  bus.on('link', render);
  render();
  return el;
}

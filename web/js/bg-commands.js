// FT120-01: 「后台 N」 opens the list of what an Agent left running in the
// background: the command, how long it has run, the last lines of its output
// (read-only, from loomd), and the whole output in the read-only viewer.
import { h } from './util.js';
import { api, apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { focusRef, stillFocused } from './state.js';
import { modal, toast, toastError } from './ui.js';
import { openViewer, textView } from './data-viewer.js';
import { bgRows } from './bg-commands-model.js';

function scopeValid(scope, crossHost) {
  if (!scope || typeof stillFocused !== 'function') return true;
  if (crossHost) return typeof activeHostID === 'function' ? activeHostID() === scope.hostID : true;
  return stillFocused(scope);
}

async function openOutput(run, row, client = api, isCurrent = () => true) {
  try {
    const res = await client.agentBackgroundOutput(run, row.id);
    if (!isCurrent()) return;
    await openViewer({ title: row.title, sub: res?.truncated ? '只显示最后 1 MB' : '完整输出', view: textView(res?.text || '') });
  } catch (e) { if (isCurrent()) toastError('读取输出失败：', e); }
}

export async function openBackground(run, name = 'Agent', hostID = '') {
  const scope = typeof focusRef === 'function' ? focusRef() : null;
  const crossHost = !!(hostID && scope && hostID !== scope.hostID);
  const client = hostID ? apiFor(hostID) : api;
  let res;
  try { res = await client.agentBackground(run); } catch (e) { if (scopeValid(scope, crossHost)) toastError('读取后台命令失败：', e); return; }
  if (!scopeValid(scope, crossHost)) return;
  const rows = bgRows(res?.commands);
  const list = h('div.bg-cmds', { role: 'list', 'aria-label': '后台命令' },
    rows.length ? rows.map((r) => h('div.bg-cmd', { role: 'listitem' },
      h('div.bg-cmd-head', h('span.bg-cmd-title', { title: r.title }, r.title), r.ran ? h('span.bg-cmd-ran', r.ran) : null),
      r.tail.length ? h('pre.bg-cmd-tail', r.tail.join('\n')) : null,
      r.note ? h('p.hint.bg-cmd-note', r.note) : null,
      r.canOpen ? h('button.btn.sm.bg-cmd-open', { type: 'button', onclick: () => openOutput(run, r, client, () => list.isConnected !== false && scopeValid(scope, crossHost)) }, '打开完整输出') : null))
      : h('p.hint', '后台命令已经都结束了'));
  await modal({
    title: `${name} 的后台命令`,
    body: h('div', list, h('p.hint', '要停掉某个命令，请直接告诉 Agent。')),
    buttons: [{ label: '关闭', value: null }],
  });
}

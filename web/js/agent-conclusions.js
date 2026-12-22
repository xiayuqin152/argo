// 「结论（n）」 in the Agent session pane (FT93-01): the answers marked
// 「记为结论」 in the answer layer, in conversation order. A row opens the
// layer at its turn; 「复制全部」 gives a Markdown list to paste elsewhere.
// Nothing shows while there is no conclusion.
import { h, icon, bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app } from './state.js';
import { toast, toastError } from './ui.js';
import { drawerSections, contextOfRun, patchSessionDetail } from './agents.js';
import { openAnswer } from './agent-answer.js';
import { conclusionsMarkdown, conclusionClock, conclusionPreview } from './agent-answer-model.js';
import { copyText } from './clipboard.js';

const line = (s) => String(s || '').replace(/\s+/g, ' ').trim();

bus.on('agent-conclusions', ({ run, items, hostID }) => patchSessionDetail(run, { conclusions: items, conclusionsNotice: '' }, hostID));

// A deleted conclusion can be put back from its toast with its id, time
// and place (a selected part cannot be marked again once its turn is gone).
async function remove(run, c, hostID = activeHostID()) {
  const hostApi = apiFor(hostID);
  let l;
  try { l = await hostApi.removeConclusion(run, c.id); } catch (e) { toastError('删除结论失败：', e); return; }
  patchSessionDetail(run, { conclusions: l.items, conclusionsNotice: '' }, hostID);
  toast('已删除结论', '', { action: { label: '撤销', run: () => putBack(run, c, hostID) } });
}

async function putBack(run, c, hostID = activeHostID()) {
  try {
    const l = await apiFor(hostID).addConclusion(run, { id: c.id, saved: c.saved, turn: c.turn, prompt: c.prompt, at: c.at || undefined, question: c.question, text: c.text, part: !!c.part });
    patchSessionDetail(run, { conclusions: l.items, conclusionsNotice: '' }, hostID);
  } catch (e) { toastError('撤销删除失败：', e); }
}

function row(a, c, readOnly) {
  const hostID = a.hostID || activeHostID();
  const open = () => openAnswer({ run: a.run, hostID, ws: a.ws || app.wsId, terminal: a.terminal, ctx: contextOfRun(a.run) }, { prompt: c.prompt });
  const question = line(c.question) || `第 ${c.turn} 轮`;
  return h('div.list-row.cc-row', {
    role: 'listitem', tabindex: '0', title: `${question}\n${c.text}`, 'aria-label': `结论：${question}，打开那一轮的回答`,
    onclick: open, onkeydown: (e) => { if (e.target === e.currentTarget && (e.key === 'Enter' || e.key === ' ')) { e.preventDefault(); open(); } },
  }, h('span.sub.cc-at', conclusionClock(c.at || c.saved)), h('span.nm.cc-q', question), h('span.sub.cc-a', (c.part ? '节选：' : '') + conclusionPreview(c.text)),
  readOnly ? null : h('button.icon-btn.cc-del', { type: 'button', title: '删除这条结论', 'aria-label': `删除结论：${question}`, onclick: (e) => { e.stopPropagation(); remove(a.run, c, hostID); } }, icon('x')));
}

drawerSections.push((a, d) => {
  const items = d?.conclusions || [];
  if (!items.length && !d?.conclusionsNotice) return null;
  const box = h('div.cc-sec');
  box.append(h('div.sec', '结论', h('span.count-pill', String(items.length)),
    items.length ? h('button.btn.sm.cc-copy', { type: 'button', title: '复制为「- 问：… 答：…」Markdown 列表', onclick: () => copyText(conclusionsMarkdown(items), `已复制 ${items.length} 条结论`) }, icon('copy'), '复制全部') : null));
  // A file set aside (with how to restore it) or a newer build's read-only file.
  if (d.conclusionsNotice) box.append(h('div.sub.cc-notice', { role: 'status' }, d.conclusionsNotice));
  if (items.length) box.append(h('div.agent-list', { role: 'list', 'aria-label': '结论' }, ...items.map((c) => row(a, c, d.conclusionsReadOnly))));
  return box;
});

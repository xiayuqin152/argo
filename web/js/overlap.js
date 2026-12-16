// Same-file hints (FT10-03): a compact chip on the Agent's sidebar row and
// terminal tab, and the 「同改文件」 section of its session pane. No popup:
// the chip opens the Agent (its terminal and session pane), the section
// links each file to its diff and each other Agent to its own pane.
import { h, icon, bus, basename } from './util.js';
import { app } from './state.js';
import { toast } from './ui.js';
import { overlapSummary, sameFileRows, cardOf } from './overlap-model.js';

// Opens a run in any workspace: its terminal, then its session pane.
export function gotoAgent(run) {
  const a = cardOf(app.agentsByWs, run);
  if (!a?.terminal) { toast('这个 Agent 已经不在了', 'warn'); return; }
  bus.emit('goto-agent', { ws: a.ws, run: a.run, terminal: a.terminal });
}

export function overlapChip(card) {
  const s = overlapSummary(card);
  if (!s) return null;
  return h('button.overlap-chip', {
    type: 'button', tabindex: '-1', title: s.title, 'aria-label': `${s.label}，查看`,
    onclick: (e) => { e.stopPropagation(); gotoAgent(card.run); },
  }, s.short);
}

// ctx: the context whose editor opens the diffs; openMember(id) opens a
// member of this team inside the pane.
export function sameFileSection(d, { ctx, leave, openMember }) {
  const rows = sameFileRows(d);
  if (!rows.length) return null;
  const list = h('div.agent-list', { role: 'list', 'aria-label': '同改文件' });
  const box = h('div.same-files', h('div.sec', '同改文件', h('span.count-pill', String(rows.length))), list);
  for (const r of rows) {
    const diff = () => bus.emit('code-diff', { ctx, path: r.path });
    const who = r.kind === 'team'
      ? [...r.members.flatMap((m, i) => [i ? '、' : null, m.id === null || m.id === undefined ? h('span', m.name)
        : h('button.sf-link', { type: 'button', title: `查看 ${m.name}`, onclick: () => openMember(m.id) }, m.name)]), ' 都改过']
      : ['也被 ', ...r.agents.flatMap((a, i) => [i ? '、' : null,
        h('button.sf-link', { type: 'button', title: `切到 ${a.title || 'Agent'}`, onclick: () => { leave(); gotoAgent(a.run); } }, a.title || 'Agent')]), ' 改过'];
    list.append(h('div.list-row.same-file', { role: 'listitem', dataset: { kind: r.kind } },
      h('button.sf-link.same-file-name', { type: 'button', title: `${r.path}\n点击查看 diff`, 'aria-label': `查看 ${r.rel || r.name} 的 diff`, onclick: diff },
        icon('diff'), basename(r.path) || r.name),
      h('span.sub.same-file-who', ...who)));
  }
  return box;
}

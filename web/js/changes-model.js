// The drawer's 改动 and 提交 (FT84-01, FT87-01): pure decisions, no DOM.
import { whenText } from './time-text.js';

// A change is inside the run's checkout unless loomd says otherwise; an old
// loomd (no scope) keeps the single list.
export const outsideCheckout = (ch) => ch?.scope === 'repo' || ch?.scope === 'outside';

// splitChanges keeps loomd's order within each section.
export function splitChanges(changes) {
  const inside = [], outside = [];
  for (const ch of changes || []) (outsideCheckout(ch) ? outside : inside).push(ch);
  return { inside, outside };
}

// A HEAD diff only shows something when HEAD has the file. head is absent
// when loomd could not ask git (or is older): the plain diff stays.
export const canDiff = (ch) => ch?.head !== false;

// openAction is what a click does: 'diff' against HEAD, else the file
// itself, Markdown as the editor's preview.
export function openAction(ch) {
  if (canDiff(ch)) return 'diff';
  return /\.(md|markdown)$/i.test(ch?.path || '') ? 'markdown' : 'open';
}

// A team card's reported file with its loomd answer (report.changed[i] ↔
// changedScopes[i]).
export const reportedScope = (card, i) => card?.changedScopes?.[i] || {};

// ---------- 提交 ----------

export const shortSHA = (sha) => String(sha || '').slice(0, 9);

const ACTIONS = { amend: '已修改提交', merge: '合并提交', 'cherry-pick': 'cherry-pick', revert: '撤销提交', initial: '首个提交' };
// actionTag is the row's small word for anything but a plain commit.
export const actionTag = (c) => ACTIONS[c?.action] || '';

// ownerNote: a commit made while another run worked in the same checkout is
// not decided either way.
export function ownerNote(c) {
  const titles = [...new Set((c?.others || []).map((o) => o.title || o.run).filter(Boolean))];
  if (!titles.length) return '';
  return `可能是 ${titles.join('、')} 的`;
}

// commitTitle is the row's hover text.
export function commitTitle(c) {
  const lines = [`${c.sha}  ${c.subject || ''}`.trim()];
  if (c.action === 'amend') lines.push(c.replaced ? `替换了 ${shortSHA(c.replaced)}（${c.replaced}）` : '替换前的提交已不在最近 200 条 reflog 里');
  const note = ownerNote(c);
  if (note) lines.push(`这段时间同一检出里还有别的 Agent 在工作：${note}`);
  return lines.join('\n');
}

// reviewRefs are the refs-mode sides of one commit; a root commit has no
// parent to compare against (null).
export const reviewRefs = (c) => (c?.root ? null : { base: `${c.sha}^`, head: c.sha });

// savedNote (FT50-02): a change the user also saved in Argo's editor after
// the Agent started (loomd's savedAt; saves are kept in memory) gets a tag
// with the time of the last save, today as HH:MM, another day MM-DD HH:MM.
export function savedNote(ch, now = new Date()) {
  const at = whenText(ch?.savedAt, now);
  if (!at) return null;
  return { tag: `你也改过（${at}）`, title: `Agent 开始之后你也在 Argo 编辑器里保存过这个文件（最后一次 ${at}）；终端里手敲的改动 Argo 看不到` };
}

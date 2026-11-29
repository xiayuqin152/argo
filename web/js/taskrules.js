// Pure rules for multi-repo tasks (tasks.js), node-testable.
import { kindOf } from './contexts.js';

// same rule as loomd (git check-ref-format --branch, not starting with '-'), checked again there
export function taskNameError(s) {
  if (!s) return '请填写任务名';
  if (s.length > 200) return '任务名太长';
  if (s.startsWith('-') || s.startsWith('/') || s.endsWith('/') || s.endsWith('.') || s.endsWith('.lock') || /\s|\.\.|\/\/|@\{|[~^:?*[\\\x00-\x1f\x7f]/.test(s) || s === '@') return '任务名不合法：不能有空格、..、~^:?*[\\，不能以 - 开头';
  return '';
}
// A branch-safe name from the local time, e.g. race-1106-021530 (races,
// FT33-01's 「在新工作树里启动」 tasks).
export function stampName(prefix, now = new Date()) {
  const p = (n) => String(n).padStart(2, '0');
  return `${prefix}-${p(now.getMonth() + 1)}${p(now.getDate())}-${p(now.getHours())}${p(now.getMinutes())}${p(now.getSeconds())}`;
}
// Any primary Git checkout can supply a task, regardless of directory layout.
export function taskRepos(ws) {
  return (ws?.roots || []).filter((r) => (['main', 'repo'].includes(kindOf(r)) && r.git));
}

// 「归入任务」 / 「移出任务」 for one worktree row (FT105-01). targets are the
// other active tasks; moveOut is the task value that takes the worktree out
// (null: nothing to take it out of): a manual assignment is withdrawn (""),
// a worktree the branch rule put into a task stands alone under its own
// directory name.
export function taskOfChoices(ws, path) {
  const root = (ws?.roots || []).find((r) => r.path === path && kindOf(r) === 'worktree');
  if (!root) return null;
  const current = (ws.tasks || []).find((t) => (t.roots || []).includes(path))?.name || '';
  const manual = ws.taskOf?.[path] || '';
  let moveOut = null;
  if (manual && manual !== root.worktree) moveOut = '';
  else if (!manual && current && current !== root.worktree) moveOut = root.worktree;
  return { current, moveOut, targets: (ws.tasks || []).filter((t) => !t.retired && t.name !== current).map((t) => t.name) };
}

// The notice after 取消退役 (FT139-01): missing worktree paths, and per path
// the commits the confirmed prune saved for it (newest last). saved lists
// the ones that can be rebuilt, each from its newest saved commit.
export function restoreNotice(task, missing = [], rescued = {}) {
  const saved = missing.map((path) => ({ path, r: (rescued?.[path] || []).at(-1) })).filter((x) => x.r);
  if (!missing.length) return { text: `已取消退役「${task}」`, saved };
  const what = saved.length === 1 && missing.length === 1 ? `${saved[0].r.repoName} 的 worktree 已不在，有一个保存的提交`
    : `${missing.length} 个仓库的 worktree 已不在${saved.length ? `，其中 ${saved.length} 个有保存的提交` : '，只恢复剩下的'}`;
  return { text: `已取消退役「${task}」：${what}`, saved };
}

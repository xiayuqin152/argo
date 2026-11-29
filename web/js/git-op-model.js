// A git rebase/merge/cherry-pick/revert/am stopped half way (FT30-01): what
// the sidebar, pane head and status bar say about it, and what its three
// actions send. Pure, for node --test. The state comes from
// GET /api/git/status `operation` + `conflicts` (git-status.js keeps it in
// app.git as `op`).
import { targetKey } from './manual-agents.js';

const NAMES = { rebase: 'rebase', merge: '合并', 'cherry-pick': 'cherry-pick', revert: 'revert', am: 'git am' };
const name = (kind) => NAMES[kind] || kind;
// Joins Chinese and Latin pieces with one space at each script boundary:
// cj('中止', 'rebase', '？') → '中止 rebase？', cj('中止', '合并', '？') → '中止合并？'.
const latin = (c) => /[A-Za-z0-9-]/.test(c);
const cj = (...parts) => parts.filter(Boolean).reduce((a, b) => a + (a && latin(a.at(-1)) !== latin(b[0]) && /[\u4e00-\u9fff]/.test(latin(a.at(-1)) ? b[0] : a.at(-1)) ? ' ' : '') + b, '');

// One status entry → the op app.git keeps, or null. files: the unmerged paths.
export function opOf(r) {
  if (!r?.operation?.kind) return null;
  const files = (r.files || []).filter((f) => f.status === 'U').map((f) => f.path);
  return { ...r.operation, conflicts: r.conflicts ?? files.length, files, truncated: !!r.truncated };
}

// 「rebase 中 3/7 · 2 个冲突」; compact (the narrow sidebar row) 「rebase 3/7 · 2 冲突」.
// A truncated status may have more conflicts.
export function opText(op, { compact = false } = {}) {
  if (!op) return '';
  const step = op.step > 0 && op.total > 0 ? ` ${op.step}/${op.total}` : '';
  const conflicts = op.conflicts > 0 ? ` · ${op.conflicts}${op.truncated ? '+' : ''} ${compact ? '' : '个'}冲突` : '';
  return (compact && step ? name(op.kind) : cj(name(op.kind), '中')) + step + conflicts;
}

// What 「在终端里继续」 types (never with Enter: the user runs it).
export const continueCommand = (kind) => `git ${kind} --continue`;

// The confirm dialog of 「中止」. plan (GET /api/git/abort, BG35-01): what
// the abort discards besides the operation's own work. merge/cherry-pick/
// revert/am reset every staged entry; rebase resets hard.
export function abortConfirm(op, repo, plan) {
  const n = name(op.kind);
  const lost = plan.unstaged
    ? cj('这次', n, '里已经完成的步骤和所有已跟踪文件的未提交改动（暂存的和没暂存的）都会丢掉；未跟踪的文件保留。')
    : cj('已解决的冲突和这次', n, '里已经完成的步骤都会丢掉；已暂存（git add）的改动会被重置，没有暂存的改动和未跟踪的文件保留。');
  return {
    title: cj('中止', n, '？'),
    body: cj(`会在 ${repo} 执行 git ${op.kind} --abort，回到开始`, n, '之前的状态：') + lost,
    backup: plan.backup.length ? cj(`下面 ${plan.backup.length} 个文件里的改动不属于这次`, n, '，会先备份，中止后可以恢复：') : '',
    ok: cj('中止', n),
  };
}

// After an abort that backed changes up: what the result dialog says, and the
// command that restores the backup later from a terminal (handles added,
// changed and deleted files alike).
export function backupText(op, backup) {
  return {
    body: cj(`${backup.paths.length} 个不属于这次`, name(op.kind), '的改动已备份。恢复会把它们写回工作区（不暂存）：'),
    later: `以后也可以在仓库根目录执行：git diff --binary ${backup.ref}~ ${backup.ref} | git apply`,
  };
}

// The message 「让 Agent 解决」 sends: operation, repository, conflict files
// (relative to the repository), and what to do when it cannot.
export function agentText(op, root) {
  const rel = (p) => (p.startsWith(root + '/') ? p.slice(root.length + 1) : p);
  const where = op.step > 0 && op.total > 0 ? `停在第 ${op.step}/${op.total} 个提交` : '停在半路';
  const lines = [`仓库 ${root} 的 git ${op.kind} ${where}。`];
  if (op.files.length) {
    lines.push(`有 ${op.conflicts}${op.truncated ? ' 个以上' : ' 个'}冲突文件：`, ...op.files.map((p) => `- ${rel(p)}`));
    lines.push(`请解决这些冲突，只 git add 这些冲突文件（不要 git add -A 或 git add .，以免把无关的改动一起暂存），之后执行 ${continueCommand(op.kind)}，直到操作完成，再汇报结果。`);
  } else {
    lines.push(`没有冲突文件，请检查后执行 ${continueCommand(op.kind)}，直到操作完成，再汇报结果。`);
  }
  lines.push(`如果无法安全解决，说明原因并停下，不要执行 git ${op.kind} --abort。`);
  return lines.join('\n');
}

// The roots among paths with an operation, in the given order.
export const opsOf = (git, paths) => paths.map((root) => ({ root, op: git.get(root)?.op })).filter((x) => x.op);

// The Agents of list (manual-agents deliverableAgents: managed and hand-started)
// working in the root whose context key is key, per ctxOf(agent) (the context
// of the agent's cwd). first (a targetKey, the pane's own Agent) leads.
export function agentsInRoot(list, key, ctxOf, first = '') {
  const here = list.filter((a) => a.terminal && ctxOf(a) === key);
  return first ? [...here.filter((a) => targetKey(a) === first), ...here.filter((a) => targetKey(a) !== first)] : here;
}

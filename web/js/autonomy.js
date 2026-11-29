// The one permission-level table (FT43-03). Team roles, races, scheduled
// tasks, background task rows and the ＋ menu's 启动权限 all show these
// names; the ids are loomd's (internal/agent/model/autonomy.go). No DOM
// here, so node --test can load it.

export const AUTONOMY_FIELD = '权限级别';

// One description per level for both kinds of launch: a background task
// (team role, race, scheduled task) and an interactive Agent from the ＋ menu
// (FT8-03). What a level does not allow is refused in a task and asked in the
// terminal of an interactive Claude 系 Agent (measured with Claude Code
// 2.1.289, perm_hint report). `short` is the ＋ menu's one-line summary.
export const AUTONOMY = [
  { id: 'full', label: '完全自主', short: '不逐条确认', hint: '改文件、执行任意命令（含 rm、git push）都不逐条确认；提交、发布等仍需任务明确授权（Claude 系 bypassPermissions；Codex 不设沙箱）' },
  { id: 'workspace-shell', label: '改文件 + 跑命令', short: '不能开子 Agent', hint: '可以改文件、执行任意 shell 命令（测试、构建），不提供子 Agent 工具（Claude 系 acceptEdits + Bash/Read/Write/Edit/Glob/Grep 白名单、禁用 Agent/Task；Codex workspace-write 并关闭 multi_agent）；白名单外的工具（如联网读取）在后台任务里直接拒绝，在交互 Agent 里要你在终端确认。它派出或续跑的任务只能是这一档或只读，也不能用 Argo 分叉 Agent、操作浏览器或 Mac（按任务的 systemd scope 识别，后台运行、被收养的进程同样受限）；能跑命令就不是沙箱：worker 自己用 systemd-run 另起 scope 或直接运行别的程序仍能绕过' },
  { id: 'workspace', label: '只改文件', short: '只放行文件命令', hint: '可以改工作目录里的文件（含 touch、mkdir 这类文件命令），保留子 Agent；不提供任意 shell 命令（Claude 系 acceptEdits，其它命令在后台任务里直接拒绝，在交互 Agent 里要你在终端确认；Codex workspace-write 沙箱，命令直接执行但只能写工作目录、无网络）。它派出的任务只能是这一档或只读' },
  { id: 'readonly', label: '只读', short: '不能改文件', hint: '只能读文件、看 git 记录：只读工具白名单，其余直接拒绝，没有子 Agent（Claude 系 dontAsk、禁用 Agent/Task；Codex read-only 沙箱并关闭 multi_agent）' },
];

export const validAutonomy = (id) => AUTONOMY.some((a) => a.id === id);
// The level record of an id; an unknown or empty id is the full default.
export const levelOf = (id) => AUTONOMY.find((a) => a.id === id) || AUTONOMY[0];
// An empty level is loomd's default for that record: full for tasks and
// roles, readonly for scheduled tasks (the caller says which).
export const autonomyLabel = (id, empty = 'full') => AUTONOMY.find((a) => a.id === (id || empty))?.label || id;

// The last level picked in each entry ({race, scheduled}), stored under one
// page key. It only preselects the next form; nothing already saved or
// running changes with it.
export const LAST_AUTONOMY_KEY = 'loom.autonomy.last';

export function lastAutonomy(record, entry) {
  const id = record && typeof record === 'object' && !Array.isArray(record) ? record[entry] : '';
  return validAutonomy(id) ? id : '';
}

export function rememberAutonomy(record, entry, id) {
  const base = record && typeof record === 'object' && !Array.isArray(record) ? record : {};
  return validAutonomy(id) ? { ...base, [entry]: id } : base;
}

// The form's starting level: the remembered pick, else the entry's default.
// `remembered` tells the form to say 「上次选的」.
export function initialAutonomy(record, entry, fallback) {
  const last = lastAutonomy(record, entry);
  return last ? { id: last, remembered: true } : { id: fallback, remembered: false };
}

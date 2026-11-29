// Pure helpers for the scheduled-task settings section. The daemon owns
// validation, scheduling and run state; nothing here persists a schedule.

import { whenText } from './time-text.js';
import { levelBlocked } from './clis.js';

export const MODE_OPTIONS = [
  { id: 'agent', label: 'Agent', hint: '用 argo task start 外派后台任务' },
  { id: 'shell', label: 'Shell', hint: '在新后台终端里运行命令，不注入 Agent' },
];

// FT55-02: loomd decides from the item's level whether a finished round
// notifies; the page only shows and edits it.
export const NOTIFY_OPTIONS = [
  { id: 'always', label: '每次', hint: '每轮结束都通知' },
  { id: 'failure', label: '只在失败时', hint: 'Shell 退出码非 0、Agent 任务失败时才通知' },
  { id: 'off', label: '不通知', hint: '只记录运行结果，不弹通知' },
];

// Row chips for settings that differ from a new item's defaults.
export function itemTags(item) {
  const tags = [];
  if (item?.catchUp) tags.push('错过补跑');
  if (item?.notify === 'always') tags.push('每次通知');
  if (item?.notify === 'off') tags.push('不通知');
  return tags;
}

export const modeLabel = (v) => MODE_OPTIONS.find((a) => a.id === v)?.label || v;

// FT55-04: one click fills a common expression; the daemon's parser still
// decides what it means (preview), the page only names the presets back.
export const CRON_PRESETS = [
  { cron: '*/30 * * * *', label: '每 30 分钟' },
  { cron: '0 * * * *', label: '每小时' },
  { cron: '0 9 * * *', label: '每天 9:00' },
  { cron: '30 9 * * 1-5', label: '工作日 9:30' },
  { cron: '0 10 * * 1', label: '每周一 10:00' },
];

export function cronLabel(expr) {
  const e = String(expr || '').trim().split(/\s+/).join(' ');
  return CRON_PRESETS.find((p) => p.cron === e)?.label || '';
}

// FT127-03: a library demo (GET /api/browser/demos) replayed on a schedule.
// It is a shell round, not an Agent: the replay exits non-zero on the first
// failed step, so 只在失败时 notifies, and no autonomy is widened (a readonly
// Agent cannot run loomd). Both ids go into a shell line, so only the shapes
// loomd hands out are accepted. A demo that needs variables is refused: a
// schedule has nowhere safe to keep a password or a one-time code.
const DEMO_ID = /^d[a-z0-9]{8,32}$/;
const WS_ID = /^[A-Za-z0-9_-]{1,64}$/;

export function demoReplayItem(demo, ws) {
  if (!demo || !DEMO_ID.test(String(demo.id || ''))) return { error: '演示 id 无效，不能用来定时回放' };
  if (!WS_ID.test(String(ws || ''))) return { error: '工作区 id 无效，不能用来定时回放' };
  const vars = (Array.isArray(demo.vars) ? demo.vars : []).filter((v) => typeof v === 'string' && v);
  if (vars.length) {
    return { error: `这段演示要填变量 ${vars.map((v) => `{{${v}}}`).join('、')}，定时回放没有地方填值（定时任务不保存密码或验证码）。先在演示里把它们改回固定值，或删掉这些步骤再建。` };
  }
  return { draft: { name: `回放 · ${demo.name || demo.id}`, cron: '0 9 * * *', mode: 'shell', notify: 'failure', workspaceId: ws,
    command: `argo browser --workspace ${ws} replay demo:${demo.id}` } };
}

// BG178-01: loomd opened the state file read-only and runs nothing until it
// restarts; the daemon's message says why and what to do.
export function readOnlyText(snap) {
  return snap?.readOnly ? `定时任务已暂停（不会运行，也不能保存）：${snap.readOnly}` : '';
}

export function nextRunText(item) {
  if (item?.invalid) return '无效，不会运行';
  if (!item?.enabled) return '已停用';
  return item.nextRun ? `下次 ${whenText(item.nextRun)}` : '没有下次运行时间';
}

// The latest check lives on the daemon, so a page reload keeps the same
// explanation. A failed check takes precedence over the cheap stale marker.
export function scheduleProfile(item, roles = [], profiles = []) {
  const role = roles.find((r) => r.name === item?.role);
  const cli = item?.cli || role?.profile || role?.cli;
  return profiles.find((p) => p.name === cli) || profiles.find((p) => p.command === cli);
}

export function precheckSummary(item, roles = [], profiles = []) {
  if (item?.mode === 'agent') {
    const p = scheduleProfile(item, roles, profiles);
    const blocked = p && levelBlocked(p, item.autonomy || 'readonly');
    if (blocked) return { tone: 'bad', text: `需处理：${blocked}` };
  }
  const check = item?.precheck;
  if (!check) return null;
  if (!check.ok) {
    const failed = (check.checks || []).filter((c) => c.status === 'failed');
    const labels = failed.map((c) => c.label).filter(Boolean).join('、') || '环境不可用';
    const fix = failed.find((c) => c.fix)?.fix || '';
    return { tone: 'bad', text: `上次预检失败：${labels}${fix ? `；${fix}` : ''}` };
  }
  if (check.stale) return { tone: 'warn', text: '预检后目录或 CLI 已变化；修改执行内容或运行前会重新检查' };
  return null;
}

// Routing errors happen before a remote daemon can answer. Present the host
// as the failed check instead of disguising it as a business save/run error.
export function hostPrecheckFailure(error) {
  const code = String(error?.code || '');
  if (!['host_offline', 'host_unknown', 'host_missing', 'host_unreachable'].includes(code)) return null;
  const fix = code === 'host_offline' ? '在侧栏该宿主行点「重连」，恢复后重新预检' : '重新读取宿主目录并选择已连接的执行主机';
  return { ok: false, checkedAt: new Date().toISOString(), checks: [
    { id: 'host', label: '目标主机', status: 'failed', detail: error.message || String(error), fix },
  ] };
}

export const RUN_LABEL = {
  running: '运行中', done: '完成', failed: '失败', unknown: '状态未知', skipped: '已跳过', missed: '错过',
};

export function runTone(status) {
  if (status === 'done') return 'ok';
  if (status === 'failed') return 'bad';
  if (status === 'running') return 'run';
  return 'warn';
}

// A catch-up round (FT55-01) re-ran a slot missed while loomd was down.
export function runLabel(run) {
  const label = RUN_LABEL[run.status] || run.status;
  return run.trigger === 'catchup' ? `补跑 · ${label}` : label;
}

export function runText(run) {
  if (!run) return '';
  const when = whenText(run.plan);
  const tail = run.summary || run.error || '';
  return tail ? `${when} · ${runLabel(run)} · ${tail}` : `${when} · ${runLabel(run)}`;
}

// The run target is what the completion notice opens: a task detail card or
// the background terminal.
export function runTarget(run) {
  if (!run) return null;
  if (run.taskId) return { kind: 'task', id: run.taskId };
  if (run.terminalId) return { kind: 'terminal', id: run.terminalId };
  return null;
}

// FT55-03: what a round's task dialog offers, from loomd's transcript view:
// 「在新 Agent 里接着问」 once the task ended with a session to fork from, a
// hint when it ended without one, nothing while it runs.
export const CONTINUE_LABEL = '在新 Agent 里接着问';
export function continueOffer(t) {
  if (!t?.ended) return { button: false, hint: '' };
  return { button: !!t.continue, hint: t.continue ? '' : t.noContinue || '' };
}

export function targetLabel(item, projects = [], workspaces = []) {
  const project = projects.find((p) => p.id === item.projectId);
  const ws = workspaces.find((w) => w.id === item.workspaceId);
  return [project?.name || item.projectId, ws?.name || item.workspaceId, item.dir].filter(Boolean).join(' · ');
}

// Keep the client honest for fields the daemon would reject, but never claim
// a cron expression is valid: only the daemon's parser decides that.
export function formProblem(f) {
  if (!f.name?.trim()) return '请填写名称';
  if (!f.cron?.trim()) return '请填写 cron 表达式';
  if (!f.projectId) return '请选择项目';
  if (!f.workspaceId) return '请选择工作区';
  if (!f.dir?.trim()) return '请选择目录';
  if (f.mode === 'agent') {
    if (!f.role && !f.cli) return '请选择角色或 CLI';
    if (!f.prompt?.trim()) return '请填写提示词';
  } else if (!f.command?.trim()) {
    return '请填写要运行的命令';
  }
  return '';
}

// Same dedupe contract as automation notices: ids survive reconnects and
// reloads, bodies stay on the daemon.
export class ScheduledNotices {
  constructor({ seen = [], notify, save = () => true, warn = () => {} }) {
    this.seen = new Set(Array.isArray(seen) ? seen.filter((s) => typeof s === 'string').slice(-200) : []);
    this.notify = notify;
    this.save = save;
    this.warn = warn;
    this.saveFailed = false;
  }

  receive(message) {
    const notices = message?.type === 'history' ? message.notices : message?.type === 'notice' ? [message.notice] : [];
    if (!Array.isArray(notices)) return;
    for (const n of notices) {
      if (!n || typeof n.id !== 'string' || !n.id || typeof n.title !== 'string' || typeof n.body !== 'string' || this.seen.has(n.id)) continue;
      this.notify(n);
      this.seen.add(n.id);
      while (this.seen.size > 200) this.seen.delete(this.seen.values().next().value);
      // Show one warning per page session; the in-memory set still dedupes.
      if (this.save([...this.seen]) === false && !this.saveFailed) {
        this.saveFailed = true;
        this.warn();
      }
    }
  }
}

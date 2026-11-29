// Agent insight decisions without the DOM; agent-insight.js renders them.
//   FT68-01 the run's own Argo hook keeps failing (teamView.hookFailure).
//   FT70-03 an ended subagent's handed-back result (memberDetail.result, D77).
//   FT97-01 what a working agent said last this turn (said, D78).
import { relText } from './time-text.js';
import { redactText } from './redact.js';

export const HOOK_FAILURE_TEXT = '状态钩子失败，状态可能不准';
export const RESTART_LABEL = '重启这个 Agent（保留会话）';

// hookFailureTitle: the tooltip / detail line, from {event, at, stderr}.
export function hookFailureTitle(h, timeText = (iso) => iso) {
  if (!h) return '';
  const when = h.at ? timeText(h.at) : '';
  return `${h.event || '钩子'} 钩子失败${when ? `（${when}）` : ''}${h.stderr ? `：${h.stderr}` : ''}`;
}

// restartBlock is why the run cannot be restarted on its session ('' when it
// may be tried), checked before its terminal is closed: card from GET
// /api/agents, detail from GET /api/agents/{run}, profiles from GET
// /api/agents/profiles (the resume starts the same CLI configuration).
export function restartBlock(card, detail, profiles) {
  if (!card?.terminal) return '终端已关闭，请用「重新打开」';
  if (card.engine !== 'claude' && card.engine !== 'codex') return '只能重启 Claude Code、Codex 和它们的包装器';
  if (!detail?.session) return '还没有可接着的原生会话';
  const name = String(detail.profile || '').toLowerCase();
  const usable = (profiles || []).some((p) => p.available !== false && (String(p.name).toLowerCase() === name || String(p.command).toLowerCase() === name));
  if (!usable) return `CLI 配置「${detail.profile || '?'}」已经不在或不可用`;
  return '';
}

// ptyd answers a kill before the CLI has exited; until its wrapper is gone the
// resume answers 409 naming that run (BG99-01). Only that is waited for; any
// other owner (another terminal, Orca, a task) fails at once.
export const RESUME_RETRY_MS = 300;
export const RESUME_TRIES = 34; // about 10 s
export const retryResume = (e, run) => e?.status === 409 && !e.body?.terminal && !!run && e.body?.run === run;

// restartFailText: the old process is already gone, its session is not.
export const restartFailText = (title, message) => `重启「${title}」失败：${message}。Agent 已结束，会话还在，可以再次恢复`;

export const RESULT_LINES = 20; // 「交回的结果」 (FT70-03)
export const TASK_LINES = 12;   // a task's description, 「交代的任务」 (FT70-02)

// foldResult: the lines shown, and how many stay hidden while folded.
export function foldResult(text, open, limit = RESULT_LINES) {
  const lines = String(text || '').replace(/\s+$/, '').split('\n');
  if (open || lines.length <= limit) return { text: lines.join('\n'), hidden: 0 };
  return { text: lines.slice(0, limit).join('\n'), hidden: lines.length - limit };
}

// resultQuote is the text 「引用到输入框」 puts into the lead's draft: where it
// came from, then the whole result as a Markdown quote.
export function resultQuote(name, result) {
  const head = redactText(`子 Agent「${name || '子 Agent'}」交回的结果${result?.partial ? `（未完成：${result.reason || '未完成'}）` : ''}：`);
  const body = redactText(String(result?.text || '')).replace(/\s+$/, '').split('\n').map((l) => (l ? '> ' + l : '>')).join('\n');
  return `${head}\n${body}\n\n`;
}

// saidParts: the 「说：…」 line of a working agent and its age, or null. The
// server sends `said` only while the agent works; a stale card that still
// carries it after the state changed shows nothing.
export function saidParts(said, working, now = Date.now()) {
  if (!working || !said?.text) return null;
  return { text: '说：' + said.text, ago: relText(said.at, now) };
}

// ---------- FT99-01 Workflow runs ----------
const WF_STATUS = { running: '运行中', completed: '已完成', killed: '已停止', stopped: '已停止（CLI 已退出）' };
export const workflowStatusText = (w) => WF_STATUS[w?.status] || w?.status || '';

// workflowPhaseText: 「阶段 2/4 Simulate」, or '' before any agent started.
export function workflowPhaseText(w) {
  const n = w?.phases?.length || 0;
  if (!w?.phase || !n) return '';
  return `阶段 ${w.phase}/${n} ${w.phases[w.phase - 1] || ''}`.trim();
}

// workflowLine: what the session pane and the sidebar chip say about a run.
export function workflowLine(w) {
  const phase = workflowPhaseText(w);
  const head = w.status === 'running' && phase ? `工作流 · ${phase}` : `工作流 ${w.name}`;
  const counts = `${w.done}/${w.agents} 个 Agent 完成${w.failed ? ` · ${w.failed} 个出错` : ''}`;
  return { text: head, title: [w.name, workflowStatusText(w), phase, counts].filter(Boolean).join(' · '), counts };
}

// runningWorkflows: the runs a card shows, newest first.
export const runningWorkflows = (list) => (list || []).filter((w) => w.status === 'running').reverse();

// orderWorkflowMembers keeps other members first, then each run's agents by
// phase, keeping their order within a phase.
export function orderWorkflowMembers(records, workflows) {
  const runIndex = new Map((workflows || []).map((w, i) => [w.id, i]));
  const phaseIndex = (m) => {
    const w = (workflows || []).find((x) => x.id === m.workflow);
    const i = w ? w.phases.indexOf(m.phase) : -1;
    return i < 0 ? Number.MAX_SAFE_INTEGER : i;
  };
  const plain = records.filter((m) => !m.workflow);
  const wf = records.filter((m) => m.workflow).map((m, i) => ({ m, i }))
    .sort((x, y) => (runIndex.get(x.m.workflow) ?? 1e9) - (runIndex.get(y.m.workflow) ?? 1e9) || phaseIndex(x.m) - phaseIndex(y.m) || x.i - y.i)
    .map((x) => x.m);
  return [...plain, ...wf];
}

// workflowGroup: the header data of a member's run + phase group. A phase is
// folded by default once all its members ended and the run moved past it.
export function workflowGroup(m, records, workflows) {
  if (!m?.workflow) return null;
  const w = (workflows || []).find((x) => x.id === m.workflow) || { id: m.workflow, name: m.workflow, phases: [], phase: 0, status: '' };
  const members = records.filter((x) => x.workflow === m.workflow && x.phase === m.phase);
  const ended = members.filter((x) => ['complete', 'error', 'stopped'].includes(x.status)).length;
  const i = w.phases.indexOf(m.phase);
  const phase = m.phase ? (i >= 0 ? `阶段 ${i + 1}/${w.phases.length} ${m.phase}` : m.phase) : '';
  const current = w.status === 'running' && i + 1 === w.phase;
  return {
    key: `wf:${m.workflow}#${m.phase || ''}`,
    label: [`工作流 ${w.name}`, phase].filter(Boolean).join(' · '),
    count: `${ended}/${members.length}`,
    folded: ended === members.length && !current,
  };
}

// ---------- FT70-01 member durations ----------
const stamp = (iso) => { const t = Date.parse(iso || ''); return t > 0 ? t : 0; };
const running = (m) => m?.status === 'active' && !stamp(m.ended);

export function spanText(ms) {
  const min = Math.floor(ms / 60e3);
  if (min < 1) return '不到 1 分钟';
  if (min < 60) return `${min} 分钟`;
  return `${Math.floor(min / 60)} 小时${min % 60 ? ` ${min % 60} 分钟` : ''}`;
}

// memberDuration: 「已 12 分钟」 while a member runs (since: tick from it),
// 「用时 8 分钟」 once it ended; null without a start. A running member that
// took over three times the median of its lead's completed members warns.
export function memberDuration(m, siblings, now = Date.now()) {
  const start = stamp(m?.started);
  if (!start) return null;
  if (!running(m)) {
    const end = stamp(m.ended);
    return end ? { text: '用时 ' + spanText(Math.max(0, end - start)), warn: false, since: '' } : null;
  }
  const took = (siblings || []).filter((x) => x.status === 'complete' && stamp(x.started) && stamp(x.ended))
    .map((x) => stamp(x.ended) - stamp(x.started)).sort((a, b) => a - b);
  const median = took.length ? (took.length % 2 ? took[(took.length - 1) / 2] : (took[took.length / 2 - 1] + took[took.length / 2]) / 2) : 0;
  const elapsed = Math.max(0, now - start);
  return { text: '已 ' + spanText(elapsed), warn: median > 0 && elapsed > 3 * median, since: m.started };
}

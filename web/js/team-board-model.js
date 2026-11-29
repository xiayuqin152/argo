// Derived worker-board state. Every classification comes from the existing
// member summary; these helpers perform no I/O and never mutate process state.
import { memberLifecycle, reportBadge, compactLine } from './team-model.js';

export const normalTeamResult = (m) => !!m?.task?.id && m.task.latest === m.task.id
  && m.task.state === 'done' && m.task.outcome === 'reported_done' && !m.task.autoPending && !m.task.autoNext;

const lifeLabel = { running: '执行中', starting: '启动中', queued: '排队中', waiting: '待回复' };
const reviewStates = {
  unconfirmed: { text: '待复核', tone: 'warn' },
  failed: { text: '复核失败', tone: 'bad' },
  timeout: { text: '复核超时', tone: 'bad' },
};

export function teamReviewState(m) {
  const task = m.task;
  if (!task?.id || task.latest !== task.id || task.state !== 'done' || task.outcome !== 'reported_done'
    || task.autoPending || task.autoNext) return null;
  return Object.hasOwn(reviewStates, task.check?.state) ? reviewStates[task.check.state] : null;
}

// The list, detail and board share these labels. A worker's done report is not
// an acceptance or merge result, so it is never shortened to 「已完成」.
export function teamMemberState(m) {
  const life = memberLifecycle(m);
  if (life) return { text: lifeLabel[life], tone: life };
  if (['failed', 'crashed'].includes(m.task?.state)) return { text: '失败', tone: 'bad' };
  if (m.task?.state === 'cancelled') return { text: '已取消', tone: 'idle' };
  if (m.task?.state === 'unknown' || !m.task && m.status === 'unknown') return { text: '状态未知', tone: 'idle' };
  const review = teamReviewState(m);
  if (review) return review;
  const badge = reportBadge(m.task);
  if (badge && m.task.outcome !== 'reported_done') return { text: badge.text, tone: badge.tone };
  if (m.task?.outcome === 'reported_done') return { text: '已汇报', tone: 'complete' };
  return { text: m.status === 'error' ? '失败' : m.status === 'complete' ? '已完成' : '已结束',
    tone: m.status === 'error' ? 'bad' : 'complete' };
}

export const TEAM_BOARD_LANES = [
  { key: 'waiting', label: '等待 / 排队', empty: '没有排队或等待回复的执行' },
  { key: 'running', label: '运行 / 启动', empty: '没有正在执行或启动的执行' },
  { key: 'attention', label: '需处理', empty: '没有失败、受阻或待处理结果' },
  { key: 'reported', label: '已汇报（未验收）', empty: '没有等待查看的 worker 汇报' },
  { key: 'ended', label: '其他终态', empty: '没有取消或其他终态执行' },
];

export function teamBoardLane(m) {
  const task = m.task, life = memberLifecycle(m);
  // A running worker's question is coordination, not an ended blocked report.
  if (life === 'queued' || life === 'waiting' && task?.state !== 'done') return 'waiting';
  // A recorded automatic continuation is coordination already in progress;
  // its previous round must not look like a new human-blocking failure.
  if (task?.autoPending || task?.autoNext) return 'waiting';
  const failed = task ? ['failed', 'crashed'].includes(task.state)
    || task.state === 'done' && ['blocked', 'partial', 'protocol_error', 'failed', 'unreported', 'unsupported'].includes(task.outcome)
    : m.status === 'error';
  if (failed || teamReviewState(m) || task?.state === 'unknown' || !task && m.status === 'unknown') return 'attention';
  // A done blocked outcome without a question still needs a human decision.
  if (life === 'waiting') return 'attention';
  if (life === 'running' || life === 'starting') return 'running';
  if (normalTeamResult(m)) return 'reported';
  return 'ended';
}

export function teamBoardProgress(m) {
  if (m.task) return compactLine(m.task);
  const text = m.ask?.text || m.ask?.question?.text || m.activity || m.now || '';
  return { text, tone: m.status === 'error' ? 'bad' : m.status === 'waiting' ? 'warn' : '' };
}

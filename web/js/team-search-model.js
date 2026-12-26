// Compact, in-memory session member search. An exact task execution ID
// can resolve an earlier round without opening another tab.
import { groupFamilies, taskAsk, memberLifecycle, reportBadge } from './team-model.js';

const lifeLabel = { running: '执行中', starting: '启动中', queued: '排队中', waiting: '等待主会话' };
const reviewStates = {
  unconfirmed: { text: '待复核', tone: 'warn' },
  failed: { text: '复核失败', tone: 'bad' },
  timeout: { text: '复核超时', tone: 'bad' },
};

function teamReviewState(m) {
  const task = m.task;
  if (!task?.id || task.latest !== task.id || task.state !== 'done' || task.outcome !== 'reported_done'
    || task.autoPending || task.autoNext) return null;
  return Object.hasOwn(reviewStates, task.check?.state) ? reviewStates[task.check.state] : null;
}

// The list and detail share these labels. A worker's done report is not
// an acceptance or merge result, so it is never shortened to 「已完成」.
function stateOf(m) {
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

export const teamMembers = (p) => p.agent?.members || p.detail?.members || [];
const latestMembers = (members, run) => groupFamilies([{ id: '' }, ...members], run).slice(1);
const nameOf = (m) => m.name || '未命名任务';
const ownerOf = (m) => m.task?.cli || m.cli || 'Agent';
export function memberModel(...records) {
  // Observed usage models precede explicit/requested models. Each group
  // retains the caller's source freshness order; CLI/profile is never a model.
  const values = [...records.map((r) => r?.usage?.model), ...records.flatMap((r) => [r?.model, r?.task?.model])];
  return values.find((v) => typeof v === 'string' && v.trim() && !/^(unknown|codex|claude|kimi|kimicc)$/i.test(v.trim()))?.trim() || '模型未知';
}
function memberAsk(m) {
  const text = m.task ? taskAsk(m.task) : m.ask?.text || m.ask?.question?.text;
  return typeof text === 'string' ? text : '';
}
// Search only the supplied current summary. A boolean ask and stale full
// detail cannot supply text, and an explicitly older round cannot become current.
export function teamMemberMatch(m, query, model = memberModel(m)) {
  const q = String(query || '').trim().toLocaleLowerCase();
  const named = `${nameOf(m)} ${m.familyName || ''} ${model} ${ownerOf(m)}`.toLocaleLowerCase().includes(q);
  const current = !m.task?.latest || m.task.latest === m.task.id;
  const ask = !!q && current && memberAsk(m).toLocaleLowerCase().includes(q);
  return named || ask ? { askMatch: ask ? '问题/阻塞正文命中' : '' } : null;
}
// Ordinary member search keeps latest-only family semantics. A complete
// execution ID instead reads raw task records; neither path performs I/O.
export function teamExecutionById(members, id) {
  if (id === null || id === undefined) return null;
  return (Array.isArray(members) ? members : []).find((m) => m.task && String(m.task.id) === String(id)) || null;
}

const EXECUTION_ID = /^t\d{4}-\d{6}-[0-9a-f]{8}$/;
export function teamExecutionQuery(members, query) {
  const input = String(query || '').trim(), prefixed = input.startsWith('task:'), id = prefixed ? input.slice(5) : input;
  return { id, exact: prefixed || EXECUTION_ID.test(id) || !!teamExecutionById(members, id) };
}

export function teamMemberRows(members, run, query) {
  const input = String(query || '').trim();
  if (!input) return [];
  const { id, exact: lookup } = teamExecutionQuery(members, query);
  if (lookup) {
    const exact = teamExecutionById(members, id);
    if (!exact) return [];
    const task = exact.task, round = Number.isFinite(task.round) && Number.isFinite(task.rounds)
      && task.round > 0 && task.rounds >= task.round ? `第 ${task.round}/${task.rounds} 轮` : '';
    return [{ member: exact, title: nameOf(exact), model: memberModel(exact), owner: ownerOf(exact), state: stateOf(exact), pos: [],
      exactExecution: true, executionID: String(task.id), round, historical: !!task.latest && String(task.latest) !== String(task.id) }];
  }
  const q = input.toLocaleLowerCase();
  return latestMembers(Array.isArray(members) ? members : [], run).flatMap((m) => {
    const title = nameOf(m), model = memberModel(m), owner = ownerOf(m);
    const match = teamMemberMatch(m, q, model);
    if (!match) return [];
    const at = title.toLocaleLowerCase().indexOf(q);
    return [{ member: m, title, model, owner, state: stateOf(m), ...match, pos: at < 0 ? [] : Array.from({ length: q.length }, (_, i) => at + i) }];
  });
}

export function teamMemberById(members, run, id) {
  if (id === null || id === undefined) return null;
  return latestMembers(Array.isArray(members) ? members : [], run).find((m) => String(m.id) === String(id)) || null;
}

// 「打断」 (FT13-01) decisions without the DOM; interrupt.js renders them.

// Engines whose interrupt key loomd writes (internal/server/queue.go
// interruptKey). The Claude Code wrappers are engine claude.
export const INTERRUPT_ENGINES = new Set(['claude', 'codex']);

// interruptBlock is why card a cannot be interrupted now ('' when it can).
export function interruptBlock(a) {
  if (!a) return '没有找到这个 Agent';
  if (!INTERRUPT_ENGINES.has(a.engine)) return '这个 CLI 的打断键还没有核对过，请在它的终端里打断（支持 Claude Code、Codex 和它们的包装器）';
  if (a.state !== 'working') return '它没有在运行';
  return '';
}

// resultText is the toast for one POST …/interrupt answer.
export function resultText(res, title) {
  const who = `「${title || 'Agent'}」`;
  if (res.sent && res.stopped) return `已打断${who}${res.held ? `，${res.held} 条排队消息暂停送达` : ''}`;
  if (res.sent) return `已向${who}发送 Esc，它还没有停下，请看一下终端`;
  if (res.reason === 'idle') return `${who}已经在等输入，没有发送 Esc`;
  return `${who}已经停下了`;
}

// batchText summarizes a multi-select interrupt: outcomes are
// {res} or {error} per Agent.
export function batchText(outcomes) {
  let stopped = 0, pending = 0, idle = 0;
  const failed = [];
  for (const o of outcomes) {
    if (o.error) failed.push(o.error);
    else if (o.res.sent && o.res.stopped) stopped++;
    else if (o.res.sent) pending++;
    else idle++;
  }
  const parts = [];
  if (stopped) parts.push(`已打断 ${stopped} 个 Agent`);
  if (pending) parts.push(`${pending} 个已发送 Esc 但还没停下`);
  if (idle) parts.push(`${idle} 个已经停下`);
  if (failed.length) parts.push(`${failed.length} 个失败：${failed[0]}`);
  return { text: parts.join('，') || '没有打断任何 Agent', kind: failed.length ? 'err' : pending ? 'warn' : '' };
}

// Automatic checkpoints are taken in the background just after a turn
// starts; one created this close before the start still marks it.
const TURN_SLACK_MS = 1000;

// turnCheckpoint picks run's automatic checkpoint for the turn that started
// at since (ISO, loomd's clock like the checkpoints'). list is GET
// /api/checkpoints (newest first), so it is run's newest one; exact is false
// when that is older than the turn (one run gets at most one per 2 minutes,
// and an unchanged tree reuses the previous one): restoring it may then also
// undo what happened before the turn. null when the run has none.
export function turnCheckpoint(list, run, since) {
  const cp = (list || []).find((c) => c.trigger === 'auto' && c.run === run);
  if (!cp) return null;
  const start = Date.parse(since);
  return { cp, exact: Number.isFinite(start) && Date.parse(cp.created) >= start - TURN_SLACK_MS };
}

// liveMark is the pane-head 「已打断」 mark while it still describes the
// latest turn: a newer turn (working since after the interrupted one began,
// both loomd times) drops it.
export function liveMark(mark, card) {
  if (!mark) return null;
  if (card?.state === 'working' && Date.parse(card.stateStartedAt) > Date.parse(mark.turnStartedAt)) return null;
  return mark;
}

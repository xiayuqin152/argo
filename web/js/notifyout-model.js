// FT14-01: the target editor's 「发出去长什么样」 preview. loomd renders the
// payload with the code that sends it (POST /api/notify/preview); the page
// only says which unsaved choices to render.
export const DIGEST = 'notify.digest';

// feat/notify-outbox: the persisted delivery states of one record, in the
// order the history and the status line use them. tone maps to the existing
// status color classes.
export const OUTBOX_STATUS = Object.freeze({
  pending: ['待投递', 'warn'],
  sent: ['已送达', 'ok'],
  failed: ['发送失败', 'bad'],
  expired: ['已过期', 'muted'],
});

export function outboxStatusLabel(status) {
  return OUTBOX_STATUS[status]?.[0] || status || '未知';
}

export function outboxTone(status) {
  return OUTBOX_STATUS[status]?.[1] || '';
}

// outboxCounts is the status line's 「待投递 N · 失败 M」; empty when clean.
export function outboxCounts(st) {
  const queued = Number(st?.queued) || 0;
  const failed = Number(st?.failed) || 0;
  if (!queued && !failed) return '';
  return [queued ? `待投递 ${queued}` : '', failed ? `发送失败 ${failed}` : ''].filter(Boolean).join(' · ');
}

// The selectable events in loomd's order (internal/notify AllEvents) with
// their labels. agent.done (EX1-09) is the only one a new target leaves off:
// every finished turn would be one message.
export const EVENTS = [
  ['agent.question', 'Agent 等你回答'],
  ['agent.error', 'Agent 出错'],
  ['agent.stuck', 'Agent 疑似卡住（每个 Agent 一次）'],
  ['agent.budget', 'Agent 超出预算（每个阈值一次）'],
  ['agent.continue', '自动续跑停止或失败'],
  ['agent.done', 'Agent 做完一轮'],
  ['task.done', '后台任务完成'],
  ['task.failed', '后台任务失败'],
  ['task.question', '没有 Lead 的后台任务提问或受阻（勾了「后台任务完成」也会收到）'],
  ['schedule.result', '定时任务结果'],
  ['scm.result', 'SCM 编译失败或超时'],
  ['scm.passed', 'SCM 编译通过'],
];
const OFF_BY_DEFAULT = new Set(['agent.done']);

export function defaultEvents() {
  return EVENTS.map((e) => e[0]).filter((e) => !OFF_BY_DEFAULT.has(e));
}

// The events a preview can show: the chosen ones in UI order, then the daily
// review, which any target can be picked for.
export function previewEvents(chosen) {
  return [...chosen, DIGEST];
}

// The request for the current form. The secret itself never leaves the
// form: the preview only needs to know a signature will be added.
export function previewRequest({ kind, includeBody, event, secretTyped, hasSecret, clearSecret }) {
  const signed = kind === 'lark' && (!!secretTyped || (!!hasSecret && !clearSecret));
  return { kind, includeBody: !!includeBody, signed, event };
}

// A fresh preview replaces the shown text only when it answers the newest
// request; an older answer arriving late is dropped (no flashing back).
export function createLatest() {
  let seq = 0;
  return {
    next: () => ++seq,
    current: (n) => n === seq,
  };
}

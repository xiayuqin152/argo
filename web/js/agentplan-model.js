// v1.40 Agent plan progress (docs/api.md「v1.40 增补：Agent 计划进度」), pure.
// loomd puts the agent's own plan on its card and members:
// plan: {items: [{text, status: pending|in_progress|done}], done, total, updated}.
// Total and done count every step; items holds at most the first 50.

// The plan of a card or member, or null: an absent or malformed plan is no plan.
export function planOf(x) {
  const p = x?.plan;
  if (!p || !Array.isArray(p.items) || !Number.isInteger(p.total) || p.total < 1 || !Number.isInteger(p.done)) return null;
  return p;
}

export const planDone = (p) => !!p && p.done >= p.total;
export const currentStep = (p) => p?.items.find((i) => i.status === 'in_progress') || null;
// How many steps the popover cannot list.
export const planHidden = (p) => (p ? Math.max(0, p.total - p.items.length) : 0);

export const chipText = (p) => `${p.done}/${p.total}`;

// The chip's tooltip and accessible name.
export function chipLabel(p) {
  const step = currentStep(p);
  if (planDone(p)) return `计划 ${chipText(p)}，全部完成`;
  return `计划 ${chipText(p)}${step ? `，当前：${step.text}` : ''}`;
}

const MARK = { done: '✓', in_progress: '▸', pending: '' };
export const stepMark = (status) => MARK[status] ?? '';

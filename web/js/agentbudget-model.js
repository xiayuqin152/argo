// Budget guard formatting and validation. Pure helpers only: no DOM or
// browser globals, so node tests load this module directly. The numbers come
// from loomd's card `budget` view; this module never estimates a cost itself.
import { formatTokens, elapsed } from './usage.js';
import { formatCost } from './usagestats-model.js';

// The three thresholds in the order the panel and the notice use.
export const BUDGET_FIELDS = [
  ['minutes', '时间', '分钟'],
  ['tokens', 'Token', ''],
  ['cost', '费用', ''],
];

const positive = (n) => Number.isFinite(n) && n > 0;

// budgetOf is the card's budget when any threshold is set, else null.
export function budgetOf(card) {
  const b = card?.budget;
  if (!b || !(positive(b.minutes) || positive(b.tokens) || positive(b.cost))) return null;
  return b;
}

// budgetRows lists the thresholds that are set and how far each has gone.
export function budgetRows(b) {
  if (!b) return [];
  const rows = [];
  if (positive(b.minutes)) {
    const limit = b.minutes * 60;
    rows.push({ kind: 'minutes', label: '时间', used: b.elapsedSeconds || 0, limit, pct: limit > 0 ? (b.elapsedSeconds || 0) / limit : 0,
      usedText: elapsed(b.elapsedSeconds || 0), limitText: elapsed(limit) });
  }
  if (positive(b.tokens)) {
    rows.push({ kind: 'tokens', label: 'Token', used: b.tokensUsed || 0, limit: b.tokens,
      pct: b.tokensKnown ? (b.tokensUsed || 0) / b.tokens : null,
      usedText: b.tokensKnown ? (formatTokens(b.tokensUsed) || '0') : '—', limitText: formatTokens(b.tokens) || String(b.tokens) });
  }
  if (positive(b.cost)) {
    rows.push({ kind: 'cost', label: '费用', used: b.costUsed || 0, limit: b.cost,
      pct: b.costKnown ? (b.costUsed || 0) / b.cost : null,
      usedText: b.costKnown ? formatCost(b.costUsed, b.currency) : '—', limitText: formatCost(b.cost, b.currency) });
  }
  return rows;
}

// budgetRatio is the closest threshold's share, or null when no measured
// threshold exists (a time budget always has one; tokens/cost need data).
export function budgetRatio(b) {
  const pcts = budgetRows(b).map((r) => r.pct).filter((p) => Number.isFinite(p));
  return pcts.length ? Math.max(...pcts) : null;
}

export const budgetExceeded = (b) => b?.exceeded || [];

// chipText is the pane head's compact label: the closest share, or
// 「预算超了」 once any threshold is over.
export function budgetChip(b) {
  if (!b) return null;
  const over = budgetExceeded(b);
  const ratio = budgetRatio(b);
  const pct = ratio === null ? null : Math.round(ratio * 100);
  if (over.length) return { text: '预算超了', warn: true, pct, over };
  return { text: pct === null ? '预算' : `预算 ${pct}%`, warn: false, pct, over };
}

// chipTitle is the hover text: every threshold, its figure and its limit.
export function chipTitle(b) {
  if (!b) return '';
  const lines = budgetRows(b).map((r) => `${r.label} ${r.usedText} / ${r.limitText}`);
  if (positive(b.tokens) && b.tokensKnown && b.tokensTotal > b.tokensUsed) lines.push(`含缓存读共 ${formatTokens(b.tokensTotal) || '0'} Token`);
  const notice = b.notice?.text ? [b.notice.text] : [];
  if (budgetExceeded(b).length) notice.push('超过的阈值只提醒一次；调高后到新阈值会再提醒');
  return [...lines, ...notice].join('\n');
}

// budgetSummary is the menu row's subtitle: 「30 分钟 · 500万 Token · $5」.
export function budgetSummary(b) {
  if (!b) return '不设置';
  const parts = [];
  if (positive(b.minutes)) parts.push(`${b.minutes} 分钟`);
  if (positive(b.tokens)) parts.push(`${formatTokens(b.tokens) || b.tokens} Token`);
  if (positive(b.cost)) parts.push(formatCost(b.cost, b.currency || 'USD'));
  return parts.join(' · ') || '不设置';
}

// thresholdInput turns a stored threshold into an input value ('' when off).
export const thresholdInput = (v) => (positive(v) ? String(v) : '');

// parseThreshold reads one input: '' means off, otherwise a non-negative
// number. Returns {value} or {error}.
export function parseThreshold(kind, raw) {
  const text = String(raw ?? '').trim();
  if (!text) return { value: 0 };
  if (kind === 'tokens') {
    const scaled = /^(\d+(?:\.\d+)?)\s*(万|亿)$/.exec(text);
    if (scaled) {
      const factor = scaled[2] === '亿' ? 1e8 : 1e4;
      const n = Math.round(Number(scaled[1]) * factor);
      return Number.isFinite(n) && n >= 0 ? { value: n } : { error: 'Token 预算不是有效数字' };
    }
  }
  if (!/^\d+(?:\.\d+)?$/.test(text)) return { error: kind === 'cost' ? '费用要填数字（可带小数）' : '要填非负整数' };
  const n = Number(text);
  if (!Number.isFinite(n) || n < 0) return { error: '不能是负数' };
  if (kind !== 'cost' && !Number.isInteger(n)) return { error: '要填整数' };
  return { value: n };
}

// budgetFromInputs validates the whole form. Returns {budget:{minutes,
// tokens, cost}} or {error}.
export function budgetFromInputs({ minutes, tokens, cost }) {
  const out = { minutes: 0, tokens: 0, cost: 0 };
  for (const [kind] of BUDGET_FIELDS) {
    const parsed = parseThreshold(kind, { minutes, tokens, cost }[kind]);
    if (parsed.error) return { error: parsed.error };
    out[kind] = parsed.value;
  }
  if (out.minutes > 525600) return { error: '时间预算最多 525600 分钟（一年）' };
  if (out.tokens > 1e15) return { error: 'Token 预算太大了' };
  if (out.cost > 1e9) return { error: '费用预算太大了' };
  return { budget: out };
}

// noticeButtonState says which notice actions make sense for the card.
export function noticeActions(card) {
  const a = card || {};
  const working = a.state === 'working';
  return {
    watch: { label: '继续观察' },
    open: { label: '打开会话' },
    interrupt: { label: '打断', disabled: !working, title: working ? '向这个 Agent 的终端发送 Esc，停下正在运行的这一轮（CLI 不退出）' : '这个 Agent 现在没有在跑' },
  };
}

// budgetNoticeKey identifies one announced crossing, so the page toasts each
// once even across card re-reads. null without a notice.
export function budgetNoticeKey(b) {
  return b?.notice?.at ? `${b.notice.kind}@${b.notice.at}` : null;
}

// COST_UNKNOWN_TEXT names why the panel has no cost estimate. The reason is
// loomd's `costUnknown` on the budget view, never a guess by the page.
export const COST_UNKNOWN_TEXT = {
  noTokens: '没有实时累计 Token，费用无法估算',
  noModel: '还不知道使用的模型，费用无法估算',
  noPrice: '这个模型没有配置价格，费用无法估算',
  noPriceTable: '没有配置价格表，费用无法估算',
};

export function costUnknownText(b) {
  return COST_UNKNOWN_TEXT[b?.costUnknown] || '费用无法估算';
}

// costLine is the panel's estimate or its reason for having none.
export function costLine(b) {
  return b?.costKnown ? `估算 ${formatCost(b.costUsed, b.currency)}` : `费用 —（${costUnknownText(b)}）`;
}

// budgetHints are the panel's sentences about thresholds that cannot fire.
// Cost is priced from the same live counters as Token, so without them only
// the time budget can measure anything; with counters but no price only cost
// is out.
export function budgetHints(b) {
  if (!b) return [];
  const lines = [];
  if (!b.tokensKnown) {
    lines.push('这个 CLI 没有实时累计 Token：Token 和费用预算都不会触发，只有时间预算可用');
  } else if (positive(b.cost) && !b.costKnown) {
    lines.push(`${costUnknownText(b)}，费用预算不会触发；Token 和时间预算可用`);
  }
  if (b.tokensKnown && b.tokensTotal > b.tokensUsed) {
    lines.push(`Token 不含缓存读；含缓存读共 ${formatTokens(b.tokensTotal) || '0'}`);
  }
  return lines;
}

// unmeasuredCost is the one reason knowable before a run has a budget: a card
// without live token counters cannot estimate any cost, because the cost is
// priced from those same counters. Price-table reasons need the budget view,
// which does not exist until the first thresholds are saved.
export function unmeasuredCost(card) {
  return card && !card.usage?.telemetry ? 'noTokens' : '';
}

// budgetSavedText is the save toast. Setting a cost threshold the run cannot
// measure says so instead of promising a notice that will never fire.
export function budgetSavedText(budget, view, card = null) {
  const base = `预算提醒：${budgetSummary(budget)}`;
  if (!positive(budget?.cost) || view?.costKnown) return base;
  const reason = view ? costUnknownText(view) : COST_UNKNOWN_TEXT[unmeasuredCost(card)];
  return reason ? `${base}；${reason}，费用阈值不会触发` : base;
}

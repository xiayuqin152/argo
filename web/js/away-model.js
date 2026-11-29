// FT5-01 「你不在时发生了什么」, pure. The page counts as away while it is
// hidden or the window does not have focus (a focused editor iframe still
// counts as here: document.hasFocus() covers descendant frames). Coming back
// after AWAY_FOR or longer offers a one-line summary of the Agents whose card
// state started after the moment the user left; nothing else is derived.
import { sinceOf } from './agentstate.js';

export const AWAY_FOR = 20 * 60 * 1000;
export const SHOW_FOR = 60 * 1000;

// The three outcomes the summary names, in its order. An interrupted done is
// the user's own Esc, not something that happened while away.
export const AWAY_KINDS = [
  ['done', '个做完'],
  ['error', '个出错'],
  ['waiting', '个等你'],
];
const kindOf = (a) => (a.state === 'done' ? (a.interrupted ? null : 'done') : a.state === 'error' || a.state === 'waiting' ? a.state : null);

// Whether this card belongs to the summary: its state started after `since`
// and (when given) is that outcome.
export function changedSince(a, since, kind = null) {
  const k = a ? kindOf(a) : null;
  return !!k && (!kind || k === kind) && sinceOf(a) > since;
}

export function awaySummary(list, since) {
  const out = { done: 0, error: 0, waiting: 0, total: 0 };
  for (const a of list || []) {
    if (!changedSince(a, since)) continue;
    out[kindOf(a)] += 1;
    out.total += 1;
  }
  return out;
}

// 「1 小时 12 分」「25 分钟」「不到 1 分钟」
export function awayLabel(ms) {
  const min = Math.max(0, Math.floor(ms / 60000));
  if (min < 1) return '不到 1 分钟'; // 「我先走了」 then right back
  if (min < 60) return `${min} 分钟`;
  const hr = Math.floor(min / 60), rest = min % 60;
  return rest ? `${hr} 小时 ${rest} 分` : `${hr} 小时`;
}

// One presence transition. `leftAt` is when the user left (0 while here).
// Returns the next leftAt and, on a return after AWAY_FOR or longer, the
// moment the summary starts from.
export function presenceStep(leftAt, here, now) {
  if (!here) return { leftAt: leftAt || now, since: 0 };
  if (!leftAt) return { leftAt: 0, since: 0 };
  return { leftAt: 0, since: now - leftAt >= AWAY_FOR ? leftAt : 0 };
}

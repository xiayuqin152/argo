// 「当前有 N 个 Agent 是按旧设置启动的」 (FT52-02) decisions without the DOM;
// tool-drift.js renders them under each tool switch in settings.
// Data: GET /api/agents/tool-drift → {switches, agents: [{run, ws, wsName,
// terminal, title, profile, engine, state, tools: [{name, registered}],
// noRecord, error}]}.

import { TOOL_LABELS } from './agent-kit-model.js';
import { restartBlock } from './restart-model.js';

// driftOn: the Agents of d started under the other setting of tool, plus
// those whose launch record is missing or unreadable (which tools they have
// is not known).
export const driftOn = (d, tool) => (d?.agents || []).filter((a) => a.noRecord || a.error || a.tools?.some((t) => t.name === tool));

export const driftCountText = (n) => `当前有 ${n} 个 Agent 是按旧设置启动的`;

// driftNote: what that Agent's launch had.
export function driftNote(a, tool) {
  const label = TOOL_LABELS[tool] || tool;
  if (a.error) return `读不出它的启动记录：${a.error}`;
  if (a.noRecord) return `启动时没有留下工具记录，不确定有没有${label}工具`;
  return a.tools.find((t) => t.name === tool)?.registered ? `启动时有${label}工具，设置现在关了` : `启动时没有${label}工具`;
}

// restartReason is why 「重启并接原会话」 is not offered ('' when it is).
// card is the page's live card (fresher than the list); busy is the refusal
// a click got from loomd since.
export function restartReason(a, card, busy = '') {
  if (busy) return busy;
  const s = card?.state || a.state;
  if (s === 'working') return '正在运行这一轮：等它停下，或先「打断」再重启';
  if (s === 'waiting') return '在等你回答：先在终端里回答再重启';
  return restartBlock(card || { engine: a.engine, terminal: a.terminal });
}

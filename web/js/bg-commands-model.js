// FT120-01: the rows of 「后台 N」, from GET /api/agents/{run}/background.
// Pure, so node --test covers it. There is no stop action: Argo has no
// process id for these commands (the user asks the Agent to stop them).
import { elapsed } from './usage.js';

const at = (iso) => { const t = Date.parse(iso || ''); return Number.isNaN(t) ? null : t; };

// bgRows(commands, now) → [{id, title, ran, tail, canOpen, note}]
export function bgRows(commands, now = Date.now()) {
  return (Array.isArray(commands) ? commands : []).map((c) => {
    const start = at(c?.started);
    return {
      id: String(c?.id || ''),
      title: c?.description || `后台命令 ${c?.id || ''}`.trim(),
      ran: start === null ? '' : `已运行 ${elapsed((now - start) / 1000)}`,
      tail: Array.isArray(c?.tail) ? c.tail.map(String) : [],
      canOpen: c?.output === true,
      note: c?.note || (c?.output ? '' : 'Agent 没有说输出写在哪里'),
    };
  });
}

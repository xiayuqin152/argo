import { statusText as agentStatusText } from './status-words.js';
export const DEFAULTS = Object.freeze({ maxRounds: 3, quietRounds: 1, argueSuggestions: false, tokenBudget: 0 });
export const statusText = { briefing: '等作者写决策简报', 'brief-ready': '简报等你确认', running: agentStatusText('running'), paused: '已暂停', stopped: agentStatusText('stopped'), interrupted: agentStatusText('interrupted') };
export const ended = (d) => d.status === 'stopped' || d.status === 'interrupted';
export function configValues({ maxRounds, quietRounds, argueSuggestions, tokenBudget }) {
  const c = { maxRounds: Number(maxRounds), quietRounds: Number(quietRounds), argueSuggestions: !!argueSuggestions, tokenBudget: tokenBudget === '' ? 0 : Number(tokenBudget) };
  if (!Number.isInteger(c.maxRounds) || c.maxRounds < 1 || c.maxRounds > 10) throw Error('最多轮数需要 1–10');
  if (!Number.isInteger(c.quietRounds) || c.quietRounds < 1 || c.quietRounds > 10) throw Error('连续无新阻塞轮数需要 1–10');
  if (!Number.isSafeInteger(c.tokenBudget) || c.tokenBudget !== 0 && (c.tokenBudget < 1000 || c.tokenBudget > 1000000000)) throw Error('token 预算需要 1000–1000000000，或留空表示不限');
  return c;
}
export const authorRef = (pane) => pane.agent?.run ? { run: pane.agent.run } : { terminal: pane.id };
export const latestFor = (items, id) => [...items].reverse().find((d) => d.author?.terminal === id || d.reviewer?.terminal === id);
export function progressText(d) {
  const who = { author: '作者', reviewer: '审阅方' }[d.turn];
  return [statusText[d.status] || d.status, d.round ? `第 ${d.round}/${d.config.maxRounds} 轮` : '', !ended(d) && who ? `轮到${who}` : ''].filter(Boolean).join(' · ');
}
export function tokenText(d) {
  const n = d.tokensTotal || 0, budget = d.config.tokenBudget;
  return budget ? `token ${n.toLocaleString()} / ${budget.toLocaleString()}（${Math.round(n / budget * 100)}%）` : `token ${n.toLocaleString()}`;
}
export const GROUPS = [
  ['accepted', '已接受并修改'], ['withdrawn', '审阅方已撤回'], ['disputed', '待你裁决'],
  ['adjudicated', '你已裁决'], ['advice', '建议与风险提示'], ['unmarked', '未标记'],
];
export const issueStatus = { open: '新提出', accepted: '已接受并修改', rebutted: '作者反驳', insisted: '审阅方坚持', withdrawn: '审阅方撤回', adopted: '你接受', dismissed: '你驳回', unmarked: '未标记' };

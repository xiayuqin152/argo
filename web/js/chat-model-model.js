// Session model choices use the existing CLI/model table, never other accounts'
// observed models. Native CLI/account validation still happens on the next call.
export const chatModelNameOK = (name) => typeof name === 'string' && !!name && name.length <= 200 && !name.startsWith('-') && !/[\s\p{Cc}*?\[\]]/u.test(name);

export function chatModelOptions(tiers, agent) {
  return [...new Set((tiers || []).filter(t => t.profile === agent.profile && t.engine === agent.engine && t.available && !t.problem && chatModelNameOK(t.model)).map(t => t.model))];
}

export function chatModelBlock(chat, card) {
  if (!chat.identity || !chat.p.agent?.run) return '当前会话没有托管 Agent 的恢复绑定，请在终端中使用 CLI 自己的模型选择';
  if (!['claude', 'codex'].includes(chat.identity.engine)) return '这个 CLI 尚无保留会话的模型切换能力，请在终端中选择';
  if (card?.state === 'working' || card?.state === 'waiting') return '请等当前任务结束或回答完问题后再切换模型';
  if (chat.uploading || [...(chat.sending || [])].some(it => chat.canRetry(it)) || chat.pending.some(it => !it.status && !it.failed)) return '附件或消息正在投递，请等投递结束后再切换模型';
  return '';
}

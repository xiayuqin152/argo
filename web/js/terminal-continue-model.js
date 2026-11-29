import { clockText } from './time-text.js';

export function terminalContinueText(v) {
  if (!v) return '';
  if (v.status === 'pending') return `上游中断，${clockText(v.wakeAt)} 第 ${v.autoRound}/${v.autoLimit} 次自动续跑`;
  if (v.status === 'delivered') return `已自动续跑 ${v.autoRound}/${v.autoLimit} 次`;
  return v.reason || (v.status === 'cancelled' ? '已取消自动续跑' : '已停止自动续跑，请查看终端');
}

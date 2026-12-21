// Prepare the notes against the original workspace, then record only a
// successful handoff. Never retry the write when its receipt is uncertain.
export async function dispatchNotes(data, { host, valid, send }) {
  const { ws, requestId } = data;
  if (!valid()) throw new Error('会话已切换，请重新选择 Agent');
  const prepared = await host.sendReviewNotes({ ...data, target: 'terminal' });
  if (!valid()) throw new Error('会话已切换，未发送批注');
  const result = await send(prepared.text);
  if (result.unknown) throw new Error('投递结果未知，请先检查原会话，避免重复发送');
  if (!result.ok) throw new Error(result.error || '批注未发送');
  if (!valid()) throw new Error('会话已切换，请检查原会话的投递结果');
  if (result.pasted) return '已放入 Agent 输入框，等待发送';
  try {
    await host.confirmReviewSend({ ws, requestId });
  } catch (error) {
    throw new Error(`批注已投递，记录发送状态失败。请勿重复发送。${error.message}`);
  }
  return result.queued ? '已加入 Agent 队列' : '已发送给 Agent';
}

// Only the visible question and the actions it offers identify a reply.
// Unread markers and changed-file counts may change while the link recovers.
export function questionFields(ask) {
  return [ask.questionID, ask.agent, ask.kind, ask.risk, ask.text, ask.options, ask.optionNotes, ask.optionPreviews,
    ask.index, ask.count, ask.questions, ask.multi, ask.preview, ask.plan, ask.terminalOnly, ask.async, ask.followUp];
}

// Chat, the session inspector and the terminal composer use the same /reply
// protocol. Snapshot before waitLink: even a card mutated in place must match
// just before the POST. A missing receipt after dispatch is never safe to retry.
export async function sendQuestionReply(api, { run, terminal, ask, text }, { attempt, waitLink, currentAsk }) {
  const { questionID, agent = '', followUp } = ask;
  const target = JSON.stringify(questionFields(ask));
  let dispatched = false;
  try {
    const receipt = await api.replyAgent(run, { terminal, agent, questionID, text, ...(followUp ? { followUp: true } : {}) }, {
      attempt, waitLink,
      onDispatch() {
        const live = currentAsk();
        if (!live || live.terminalOnly || JSON.stringify(questionFields(live)) !== target) {
          throw Object.assign(new Error('问题已变化或已切换会话，没有发送'), { notSent: true });
        }
        dispatched = true;
      },
    });
    if (receipt?.status !== 'sent' || receipt.id !== questionID
      || (receipt.submittedID !== undefined && typeof receipt.submittedID !== 'string')) {
      throw Object.assign(new Error('回复状态未知，请到终端查看'), { mayHaveBeenDelivered: true });
    }
    return receipt;
  } catch (e) {
    if (dispatched && !e.notSent) e.mayHaveBeenDelivered = true;
    throw e;
  }
}

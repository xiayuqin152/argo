// The fake CLI's own record is the ground truth for Agent state. This reads
// the native transcript the fake agent writes (the same file loomd observes)
// and derives working / waiting / done / error from the last records, without
// asking loomd what it thinks. Comparing that with `/api/agents` and the page
// is how the soak catches state projection bugs.

import fs from 'node:fs';
import path from 'node:path';

export const claudeSlug = (cwd) => cwd.replace(/[^\p{L}\p{N}]/gu, '-');

export function transcriptPath(home, cwd, session) {
  if (!session) return '';
  return path.join(home, '.claude', 'projects', claudeSlug(cwd), `${session}.jsonl`);
}

// Newest transcript under the cwd's project directory, used while a just
// started agent has not answered `/api/agents/{run}` yet.
export function newestTranscript(home, cwd) {
  const dir = path.join(home, '.claude', 'projects', claudeSlug(cwd));
  let names;
  try { names = fs.readdirSync(dir); } catch { return ''; }
  let best = '';
  let bestAt = -1;
  for (const name of names) {
    if (!name.endsWith('.jsonl')) continue;
    const file = path.join(dir, name);
    try {
      const st = fs.statSync(file);
      if (st.mtimeMs > bestAt) { bestAt = st.mtimeMs; best = file; }
    } catch { /* removed */ }
  }
  return best;
}

export function inferTranscriptState(file) {
  if (!file) return { state: 'unknown', reason: '没有 transcript', records: 0 };
  let buf;
  try {
    const st = fs.statSync(file);
    const start = Math.max(0, st.size - (512 << 10));
    const fd = fs.openSync(file, 'r');
    try {
      buf = Buffer.alloc(st.size - start);
      fs.readSync(fd, buf, 0, buf.length, start);
    } finally { fs.closeSync(fd); }
  } catch { return { state: 'unknown', reason: 'transcript 不可读', records: 0 }; }
  let text = buf.toString('utf8');
  if (buf.length && text.length && !text.startsWith('{')) text = text.slice(text.indexOf('\n') + 1);
  const records = [];
  for (const line of text.split('\n')) {
    if (!line.startsWith('{')) continue;
    try { records.push(JSON.parse(line)); } catch { /* a truncated first/last line */ }
  }
  if (!records.length) return { state: 'done', reason: 'transcript 尚无回合', records: 0, lastAt: 0 };

  let lastIndex = records.length - 1;
  while (lastIndex >= 0 && !['assistant', 'user', 'system'].includes(records[lastIndex].type)) lastIndex--;
  const lastAny = lastIndex >= 0 ? records[lastIndex] : null;
  const at = Date.parse(lastAny?.timestamp || '') || 0;

  // A user record after the last assistant is a new turn (a prompt) or a tool
  // result inside the current turn. Either way the fake is working; looking
  // back for an older end_turn would misread that as done.
  if (lastAny?.type === 'user') {
    return { state: 'working', reason: '最后记录是新回合的输入/工具结果', records: records.length, lastAt: at };
  }
  if (lastAny?.type === 'system' && lastAny.subtype === 'turn_duration') {
    return { state: 'done', reason: 'turn_duration 已写入', records: records.length, lastAt: at };
  }

  let ai = lastIndex;
  while (ai >= 0 && records[ai].type !== 'assistant') ai--;
  const assistant = ai >= 0 ? records[ai] : null;

  if (!assistant) {
    return { state: lastAny ? 'working' : 'done', reason: `最后记录 ${lastAny?.type || '空'}`, records: records.length, lastAt: at };
  }

  const message = assistant.message || {};
  if (assistant.isApiErrorMessage || message.isApiErrorMessage) {
    return { state: 'error', reason: '助手回复带 API 错误标记', records: records.length, lastAt: at };
  }
  const content = Array.isArray(message.content) ? message.content : [];
  const ask = content.find((c) => c && c.type === 'tool_use' && c.name === 'AskUserQuestion');
  if (ask) {
    // An AskUserQuestion blocks the turn until a tool_result for that exact
    // call arrives. Until then loomd shows `waiting`.
    let answered = false;
    for (let i = ai + 1; i < records.length; i++) {
      const r = records[i];
      const c = r?.message?.content;
      if (r?.type === 'user' && Array.isArray(c) && c.some((x) => x && x.type === 'tool_result' && x.tool_use_id === ask.id)) {
        answered = true;
        break;
      }
    }
    return answered
      ? { state: 'working', reason: '问题已回答，回合继续', records: records.length, lastAt: at }
      : { state: 'waiting', reason: 'AskUserQuestion 等待回答', records: records.length, lastAt: at };
  }
  if (message.stop_reason === 'end_turn' || message.stop_reason === 'stop_sequence') {
    return { state: 'done', reason: '回合结束', records: records.length, lastAt: at };
  }
  if (message.stop_reason === 'tool_use') {
    return { state: 'working', reason: '工具调用进行中', records: records.length, lastAt: at };
  }
  if (lastAny?.type === 'system' && lastAny.subtype === 'turn_duration') {
    return { state: 'done', reason: 'turn_duration 已写入', records: records.length, lastAt: at };
  }
  if (lastAny?.type === 'user') {
    return { state: 'working', reason: '工具结果已写入，等待下一步', records: records.length, lastAt: at };
  }
  return { state: 'working', reason: `助手回复 stop_reason=${message.stop_reason || '无'}`, records: records.length, lastAt: at };
}

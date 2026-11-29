// 「重启 Agent（接着当前会话）」 (FT13-02) decisions without the DOM;
// restart.js renders them.

// Engines loomd resumes in place (restore.Resumable: Claude Code with a first
// message on disk, Codex with a bound thread). The Claude Code wrappers are
// engine claude. Whether the session exists is the server's call.
const ENGINES = new Set(['claude', 'codex']);

// restartBlock is why card a cannot be restarted ('' when it may be tried).
export function restartBlock(a) {
  if (!a) return '没有找到这个 Agent';
  if (!ENGINES.has(a.engine)) return '只能重启 Claude Code、Codex 和它们的包装器';
  if (!a.terminal) return '终端已关闭，请用「重新打开」';
  return '';
}

// busyNow: the card says a turn runs, so the server would answer 409 busy.
export const busyNow = (a) => a?.state === 'working' || a?.state === 'waiting';

// batchText summarizes 「重启多个 Agent」: outcomes are {res}, {busy} or
// {error} per Agent. onProfile names the CLI of a 「切换默认 CLI」 restart.
export function batchText(outcomes, onProfile = '') {
  const done = outcomes.filter((o) => o.res).length;
  const busy = outcomes.filter((o) => o.busy).length;
  const failed = outcomes.filter((o) => o.error);
  const parts = [];
  if (done) parts.push(`${onProfile ? `已在 ${onProfile} 上重启` : '已重启'} ${done} 个 Agent，接着原会话`);
  if (busy) parts.push(`${busy} 个正在运行这一轮，没有重启`);
  if (failed.length) parts.push(`${failed.length} 个失败：${failed[0].error}`);
  return { text: parts.join('，') || '没有重启任何 Agent', kind: failed.length ? 'err' : busy ? 'warn' : '' };
}

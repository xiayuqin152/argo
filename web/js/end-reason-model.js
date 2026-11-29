// Why an Agent ended (UD-02): loomd records end_reason in the run's
// runtime.json and sends it as endReason (agent cards, session library),
// with exitCode. This pure module turns them into the short word a sidebar
// row or a history row shows and the sentence of its tooltip.
// Runs under `node --test` too.
//
// endReason: user_close | user_restart | ptyd_restart | ptyd_lost | oom | signal:N | exit |
// hangup; empty when none was recorded (the row then shows nothing).
// endMemory {fullAvg60, availablePercent} is the host's memory when a
// SIGKILL ended it (FT47-04); earlyEnd {seconds} marks a fork that ended
// before its first reply (UD-09).

import { formatTokens } from './usage.js';

const SIGNALS = { 1: 'SIGHUP', 2: 'SIGINT', 3: 'SIGQUIT', 4: 'SIGILL', 6: 'SIGABRT', 7: 'SIGBUS', 8: 'SIGFPE', 9: 'SIGKILL', 11: 'SIGSEGV', 13: 'SIGPIPE', 15: 'SIGTERM' };

const code = (v) => (Number.isInteger(v) ? v : null);
const num = (v) => (typeof v === 'number' && Number.isFinite(v) ? v : null);
const pct = (v) => `${v < 10 ? Math.round(v * 10) / 10 : Math.round(v)}%`;

// memoryText(m) → 「内存压力 12%（近 60 秒 full avg60），可用内存 3%」, '' without a reading.
export function memoryText(m) {
  const full = num(m?.fullAvg60), avail = num(m?.availablePercent);
  return [full === null ? '' : `内存压力 ${pct(full)}（近 60 秒 full avg60）`, avail === null ? '' : `可用内存 ${pct(avail)}`].filter(Boolean).join('，');
}

// endReason(x) → {key, short, long} or null when nothing ended. x is an
// object with endReason and exitCode (an agent card or a session row).
export function endReason(x) {
  const reason = typeof x?.endReason === 'string' ? x.endReason : '';
  const exit = code(x?.exitCode);
  const sig = /^signal:(\d+)$/.exec(reason);
  if (sig) {
    const n = Number(sig[1]);
    const name = SIGNALS[n] ? `（${SIGNALS[n]}）` : '';
    const mem = memoryText(x?.endMemory);
    return { key: 'signal', short: `信号 ${n}`, long: `Agent 进程被信号 ${n}${name}结束${mem ? `；当时${mem}` : ''}` };
  }
  switch (reason) {
    case 'oom': {
      const mem = memoryText(x?.endMemory);
      return { key: reason, short: '内存不足', long: `内存不足，被系统结束（信号 9）${mem ? `；当时${mem}` : ''}` };
    }
    case 'user_close': return { key: reason, short: '你关闭的', long: '你关闭了这个 Agent 的终端' };
    case 'user_restart': return { key: reason, short: '你重启的', long: '你重启了这个 Agent，重启没有完成；可以再点一次「重启」' };
    case 'ptyd_restart': return { key: reason, short: 'ptyd 重启', long: '终端守护进程 ptyd 重启，Agent 随之结束' };
    case 'ptyd_lost': return { key: reason, short: 'ptyd 失联', long: '升级换了终端守护进程协议，这个 Agent 还在旧的 ptyd 里运行，Argo 接不回来' };
    case 'hangup': return { key: reason, short: '终端挂断', long: '终端被挂断，Argo 没有记录原因' };
    case 'exit':
      return exit === 0 || exit === null
        ? { key: reason, short: '正常退出', long: 'Agent 自己退出（退出码 0）' }
        : { key: reason, short: `退出码 ${exit}`, long: `Agent 自己退出（退出码 ${exit}）` };
  }
  return null;
}

// earlyEnd(x) → {key, short, long} for a fork that ended before its first
// reply (UD-09), else null. long says how long it ran and why it ended.
export function earlyEnd(x) {
  const secs = code(x?.earlyEnd?.seconds);
  if (secs === null || !x?.fork) return null;
  const why = endReason(x);
  const ran = secs < 1 ? '不到 1 秒' : ` ${secs} 秒`;
  return { key: 'early', short: '没开始就结束', long: `分叉没开始就结束了：运行${ran}，还没有回复${why ? `。原因：${why.long}` : ''}` };
}

const KILLED = (r) => r === 'oom' || r === 'signal:9';

// FT74-01: an end the user did not cause (the CLI failed with a non-zero
// code, was killed, or is lost on another ptyd). Esc leaves no end; exit 0
// (/exit, Ctrl+D, a one-shot Agent that finished, BG105-01), closing the tab
// and a ptyd restart are normal, the user's or the restore bar's.
export const unexpectedEnd = (x) => {
  const r = typeof x?.endReason === 'string' ? x.endReason : '';
  if (r === 'exit') return Number.isInteger(x?.exitCode) && x.exitCode !== 0;
  return r === 'oom' || r === 'ptyd_lost' || /^signal:\d+$/.test(r);
};

// The session library's 「全部续接」 line for GET /api/restore/ended.
export function resumeAllText(view) {
  const agents = Array.isArray(view?.agents) ? view.agents : [];
  const n = Number.isInteger(view?.count) ? view.count : agents.length;
  if (!n) return '';
  const lost = agents.filter((a) => a?.reason === 'ptyd_lost').length;
  const killed = agents.filter((a) => KILLED(a?.reason)).length;
  if (killed === n) return agents.some((a) => a?.reason === 'oom') ? `${n} 个 Agent 被系统结束（疑似内存不足）` : `${n} 个 Agent 被系统强制结束（信号 9）`;
  if (killed) return `${n} 个 Agent 因 ptyd 重启、失联或被系统结束`;
  if (lost === n) return `${n} 个 Agent 与 ptyd 失联`;
  return lost ? `${n} 个 Agent 因 ptyd 重启结束或失联` : `${n} 个 Agent 因 ptyd 重启结束`;
}

// LOW_MEMORY is the available share under which the line advises freeing
// memory first (FT47-04); it never stops the click.
export const LOW_MEMORY = 10;

// resumeMemory(view) → {text, low}: the host's memory now, shown before
// 「全部续接」 when it offers killed Agents; null without a reading.
export function resumeMemory(view) {
  const avail = num(view?.memory?.availablePercent);
  if (avail === null) return null;
  const low = avail < LOW_MEMORY;
  return { low, text: low ? `当前可用内存只剩 ${pct(avail)}，建议先停掉一些再续接` : `当前可用内存 ${pct(avail)}` };
}

// BG105-02: the lost Agents a 「全部续接」 line shows. Showing them is the
// user looking at them, so their unexpected-end mark (and Dock badge) clears.
export const lostRuns = (view) => (Array.isArray(view?.agents) ? view.agents : [])
  .filter((a) => a?.reason === 'ptyd_lost' && typeof a.run === 'string' && a.run).map((a) => a.run);

// The offered Agents' names, for the line's tooltip.
export const resumeAllNames = (view) => (Array.isArray(view?.agents) ? view.agents : [])
  .map((a) => a?.title || a?.profile || a?.run).filter(Boolean).join('、');

// FT149-03: what resuming an offered Agent re-reads into the prompt cache.
// The latest resume's SessionStart number (with its cost) when the session
// did not grow since; else the last context occupancy, marked as an
// estimate; 0 tokens when neither is known (loomd has not read the run yet).
export function resumeCost(a) {
  const hook = num(a?.recache?.tokens), ctx = num(a?.context);
  if (hook > 0 && !(ctx > hook)) {
    const usd = num(a.recache.usd);
    return { tokens: hook, text: `约 ${formatTokens(hook)} token${usd === null ? '' : `（约 $${usd.toFixed(2)}）`}` };
  }
  if (ctx > 0) return { tokens: ctx, text: `约 ${formatTokens(ctx)} token（按上下文估算）` };
  return { tokens: 0, text: '大小未知' };
}

// resumeCostTotal is the confirm's line for the checked runs; '' for none.
export function resumeCostTotal(agents, picked) {
  const chosen = (Array.isArray(agents) ? agents : []).filter((a) => picked.has(a?.run));
  if (!chosen.length) return '';
  const costs = chosen.map(resumeCost);
  const sum = costs.reduce((n, c) => n + c.tokens, 0), unknown = costs.filter((c) => !c.tokens).length;
  const total = sum ? `合计约 ${formatTokens(sum)} token` : '';
  return [total, unknown ? `${unknown} 个大小未知` : ''].filter(Boolean).join('，');
}

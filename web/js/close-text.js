// Confirmation text for closing a terminal pane or a whole tab. An Agent's
// conversation stays in the session library and can be resumed, so claiming
// 「无法恢复」 for it is wrong; a plain shell really is unrecoverable (OR-013).
//
// FT120-02: bg {count, names} is what the Agents left running in the
// background (their cards' backgroundCommands / backgroundNames). Those
// commands die with the process and a resume cannot bring them back, so the
// text says so, names the first two, and the button reads 「仍然关闭」.
import { preview } from './delivery-model.js';

const BG_SHOWN = 2;
function bgText(bg) {
  const n = Number.isInteger(bg?.count) ? bg.count : 0;
  if (n <= 0) return '';
  const names = (Array.isArray(bg.names) ? bg.names : []).filter(Boolean);
  const list = names.length ? `：${names.slice(0, BG_SHOWN).join('、')}${n > BG_SHOWN ? ' 等' : ''}` : '';
  return `还有 ${n} 个后台命令在跑${list}。关闭会一起结束${n > 1 ? '它们' : '它'}，续接也拿不回来。`;
}
const okText = (bg) => (bgText(bg) ? '仍然关闭' : '结束并关闭');

// note is queueNote's sentence (FT16-02), after everything else.
export function closePaneText(label, agent, bg = null, note = '') {
  const what = agent ? `Agent「${label}」还在运行` : `「${label}」里的进程还在运行`;
  const body = agent
    ? `${what}。${bgText(bg)}关闭会结束 Agent 进程；对话保存在会话库，可随时续接。只是关窗口的话终端会继续在后台运行。`
    : `${what}。关闭会结束这个终端，无法恢复。只是关窗口的话终端会继续在后台运行。`;
  return { title: '关闭终端？', body: body + note, ok: agent ? okText(bg) : '结束并关闭' };
}

// names is the already-joined 「…」、「…」 list; live is how many processes
// are still running and agentCount how many of them are managed Agents.
export function closeTabText(names, live, agentCount, bg = null, note = '') {
  let body;
  if (agentCount === live) {
    body = `${names} 还在运行。关闭标签会结束${live > 1 ? '这些 Agent 进程' : '这个 Agent 进程'}；对话保存在会话库，可随时续接。只是关窗口的话终端会继续在后台运行。`;
  } else if (agentCount > 0) {
    body = `${names} 还在运行。关闭标签会结束这些终端；Agent 的对话保存在会话库，可随时续接，普通终端无法恢复。只是关窗口的话终端会继续在后台运行。`;
  } else {
    body = `${names} 还在运行。关闭标签会结束${live > 1 ? '这些终端' : '这个终端'}，无法恢复。只是关窗口的话终端会继续在后台运行。`;
  }
  const extra = agentCount > 0 ? bgText(bg) : '';
  return { title: '关闭标签？', body: (extra ? body.replace(' 还在运行。', ` 还在运行。${extra}`) : body) + note, ok: extra ? '仍然关闭' : '结束并关闭' };
}

// FT16-02: messages queued for an Agent being closed are not delivered by
// the closed run; resuming its session takes them along. n is how many are
// queued, texts the ones loomd listed (the first two are named).
export function queueNote(n, texts = []) {
  if (!n) return '';
  const heads = texts.slice(0, 2).map((t) => `「${preview(t, 24)}」`).join('、');
  return `还有 ${n} 条排队消息没送达，续接后会继续送达${heads ? '：' + heads : ''}${heads && n > 2 ? '等' : ''}。`;
}

// D70 (ST-08): closing asks only when it would end something. A plain shell
// whose newest command block is not running sits at its prompt (the page's
// own block state, as D56 does for 常用命令). A shell without blocks (no
// shell integration, e.g. fish) cannot tell, so it still asks; an Agent or a
// recognised CLI always asks.
export function atPrompt(recs) {
  let latest = null;
  for (const [seq, rec] of recs || []) if (!latest || seq > latest.seq) latest = { seq, b: rec.b };
  return !!latest && latest.b?.state !== 'running';
}
export function closeNeedsConfirm({ alive, agent = false, cli = false, recs = null }) {
  if (!alive) return false;
  if (agent || cli) return true;
  return !atPrompt(recs);
}

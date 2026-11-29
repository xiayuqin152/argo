// v1.10 agent state model on the page (docs/api.md 「Agent 状态」), pure.
// loomd sends each agent card (GET /api/agents, terminal.agent, team view)
// with `state` working|waiting|done|error, `interrupted`, `stateText`,
// `stateStartedAt`, `unread`. The page derives what to draw and ranks
// attention the same way loomd does, so the 30-minute window can expire
// without asking the server again (one timer, no polling).
import { whenText, clockText } from './time-text.js';
import { isStuck } from './usage.js';

export const UNREAD_FOR = 30 * 60 * 1000;
export const FRESH_FOR = 60 * 1000;

const ZERO = (t) => !t || Number.isNaN(Date.parse(t)) || Date.parse(t) < Date.UTC(2000, 0, 1); // Go zero time is 0001-01-01
export const sinceOf = (a) => (a && !ZERO(a.stateStartedAt) ? Date.parse(a.stateStartedAt) : 0);

// What the status indicator draws: working | waiting | error | done | interrupted | idle.
export function uiStatus(a) {
  if (!a) return null;
  switch (a.state) {
    case 'working': case 'waiting': case 'error': return a.state;
    case 'done': return a.interrupted ? 'interrupted' : sinceOf(a) ? 'done' : 'idle';
  }
  return 'idle';
}
const TEXT = { working: '运行中', waiting: '等你回答', error: '出错', done: '已完成', interrupted: '已中断', idle: '空闲' };

// FT79-01: a done turn that ended with a question (loomd's endsAsking, sent
// while the run is unseen) ranks and counts like a question; the state stays
// done. The 「需要你时通知」 sub-switch 「把以问句结尾的完成也当作等你回答」 (settings
// notifyAsking) turns it off; seeing the run clears unread, so it at once.
let askingCounts = true;
export const setAskingCounts = (on) => { askingCounts = on !== false; };
export const asking = (a) => askingCounts && !!a && a.state === 'done' && !a.interrupted && a.unread === true
  && typeof a.endsAsking === 'string' && a.endsAsking !== '';
// What 「等你回答」 counts: a question, or a turn that ended with one.
export const isNeedsYou = (a) => !!a && (a.state === 'waiting' && a.unread !== false || asking(a));

// A read/reply receipt acknowledges only the questions it names. Preserve
// business state and the actual question; a concurrent new id still reminds.
export function acknowledgeWaiting(a, ids = []) {
  if (!a || a.state !== 'waiting' || !Array.isArray(a.waitingIDs)) return;
  a.waitingIDs = a.waitingIDs.filter((id) => !ids.includes(id));
  a.unread = a.waitingIDs.length > 0;
  a.attention = a.unread ? 5 : 0;
  if (a.ask && ids.includes(a.ask.questionID)) a.ask = { ...a.ask, unread: false };
  for (const ask of a.asks || []) if (ids.includes(ask.questionID)) ask.unread = false;
}

// FT99-02: a done turn that ended with ScheduleWakeup agreed to continue by
// itself at wakeup.at (loomd's card field; overdue 5 minutes past it with
// nothing new, when loomd also marks it stuck). The state stays done.
const hhmm = (t) => clockText(t); // a wakeup is at most an hour ahead
export const wakeupOf = (a) => (a && a.state === 'done' && !a.interrupted && a.wakeup && !Number.isNaN(Date.parse(a.wakeup.at)) ? a.wakeup : null);
// 「约好 05:42 继续（还有 28 分钟）· 检查测试结果」, '' without a wakeup.
export function wakeupText(a, now = Date.now()) {
  const w = wakeupOf(a);
  if (!w) return '';
  const at = Date.parse(w.at);
  const left = Math.ceil((at - now) / 60000);
  const head = `约好 ${hhmm(at)} 继续${left > 0 ? `（还有 ${left} 分钟）` : ''}`;
  return w.prompt ? `${head}${left > 0 ? '· ' : ' · '}${w.prompt}` : head;
}
// The composer's placeholder while it waits: typing does not wait for it.
export const wakeupPlaceholder = (a) => { const w = wakeupOf(a); return w ? `它约好 ${hhmm(Date.parse(w.at))} 自己继续，现在发会提前叫醒` : ''; };

// loomd's label wins (「上游出错」 for a model-service error); ours otherwise.
export function stateLabel(a, now = Date.now()) {
  if (asking(a)) return '已完成 · 在问你';
  const w = wakeupOf(a);
  if (w) return `约好 ${hhmm(Date.parse(w.at))} 继续${w.overdue ? ' · 已超时' : ''}`;
  const text = (a && typeof a.stateText === 'string' && a.stateText) || TEXT[uiStatus(a)] || '空闲';
  const reset = a?.state === 'error' ? quotaResetText(a, now) : '';
  return reset ? `${text} · ${reset}` : text;
}

// waiting (and a turn ending with a question) 5 > error 4 > stuck working 3 > done and unseen within 30 minutes
// 2 > working 1 > idle 0. A working agent is stuck only when its open call is
// overdue and timed (isStuck also excludes untimed hand-offs), matching the
// attention loomd sends on cards.
export function attention(a, now = Date.now()) {
  if (!a) return 0;
  if (isNeedsYou(a)) return 5;
  if (a.state === 'error') return 4;
  if (wakeupOf(a)) return a.wakeup.overdue ? 3 : 1; // continues by itself, as if working
  if (a.state === 'working') return isStuck(a, now) ? 3 : 1;
  if (a.state === 'done' && a.unread && sinceOf(a) && now - sinceOf(a) < UNREAD_FOR) return 2;
  return 0;
}
// The four kinds that ask for the user, by attention rank (D81): the
// 「下一个等你处理的 Agent」 queue, the overview's e/w/s/u keys and counts.
const KINDS = { 5: 'waiting', 4: 'error', 3: 'stuck', 2: 'unread' };
export const attentionKind = (a, now = Date.now()) => KINDS[attention(a, now)] || null;
export const isUnread = (a, now = Date.now()) => !!a && a.unread === true && a.state !== 'working' && !(a.state === 'done' && sinceOf(a) && now - sinceOf(a) >= UNREAD_FOR);
// autoResumeNote is what loomd's 「出错后自动续跑」 did with the error the
// card shows (FT154-01; loomd decides and writes, the page only reports):
// '' when there is nothing to say, else the sentence and whether it is the
// stop at the consecutive limit (notified once).
const AUTO_RESUME_SAY = { 'needs-you': '自动续跑没有发送：', failed: '自动续跑失败：', quota: '', stopped: '' };
export function autoResumeNote(a) {
  const e = a?.continue?.error;
  if (!e || a.state !== 'error' || !(e.status in AUTO_RESUME_SAY) || !e.error || Date.parse(e.error) !== Date.parse(a.errorAt || '')) return null;
  return { text: AUTO_RESUME_SAY[e.status] + (e.reason || ''), stopped: e.status === 'stopped', key: e.error };
}
// failLine is the error card's sentence beside its label (FT100-02): why a
// model or policy error needs the user. '' when there is none; when an
// exhausted quota is back is in the label (quotaResetText).
export function failLine(a) {
  if (!a || a.state !== 'error') return '';
  return a.failNote || '';
}
// modelChoices is what the 「模型不可用」 card offers (FT100-05), or null for
// any other card. Claude Code takes `/model <id>` (argumentHint [model] in
// 2.1.289), Codex opens its own picker on `/model`. The known models are the
// ones other Agents of the same engine on this host run now (their cards'
// usage.model), never the one that just failed.
const MODEL_ID = /^[\w.:/@[\]-]{1,80}$/;
export const modelIdOK = (s) => MODEL_ID.test(String(s || '').trim());
export function modelChoices(a, agents) {
  if (!a || a.state !== 'error' || a.failKind !== 'model') return null;
  const failed = String(a.failNote || '').startsWith('模型不可用：') ? a.failNote.slice('模型不可用：'.length) : '';
  const bad = new Set([failed, a.usage?.model].filter(Boolean));
  const models = new Set();
  for (const x of agents || []) {
    const m = x?.usage?.model;
    if (x.run !== a.run && x.engine === a.engine && x.failKind !== 'model' && modelIdOK(m) && !bad.has(m)) models.add(m);
  }
  const arg = a.engine === 'claude';
  return { arg, models: arg ? [...models].sort() : [], failed };
}
// quotaResetAt is when an exhausted quota resets (quotaResetsAt), null when
// unknown; loomd continues it once after that time (FT154-01, cli_gaps).
export const quotaResetAt = (a) => {
  const t = a?.quota === true && a.quotaResetsAt ? Date.parse(a.quotaResetsAt) : NaN;
  return Number.isFinite(t) ? t : null;
};
// 「额度用尽 · 15:00 重置」: the reset time of an exhausted quota, with the
// date when it is not today: loomd's own text when it wrote one
// (resetsClock, FT100-03), else whenText in the user's zone.
export function quotaResetText(a, now = Date.now()) {
  const t = quotaResetAt(a);
  if (t === null || t <= now) return '';
  if (a.resetsClock) return `${a.resetsClock} 重置`;
  return `${whenText(t, new Date(now))} 重置`;
}
export const maxAttention = (list, now) => (list || []).reduce((m, a) => Math.max(m, attention(a, now)), 0);
// The card with the highest attention (first one on ties).
export function topAgent(list, now) {
  let best = null, rank = -1;
  for (const a of list || []) { const r = attention(a, now); if (r > rank) { best = a; rank = r; } }
  return best;
}
// When the next "done and unseen" card drops below working; null if none.
export function nextExpiry(list, now = Date.now()) {
  let next = null;
  for (const a of list || []) {
    if (a.state !== 'done' || !a.unread || !sinceOf(a)) continue;
    const t = sinceOf(a) + UNREAD_FOR;
    if (t > now && (next === null || t < next)) next = t;
  }
  return next;
}

// Contexts created in this window sit on top for 60 s (key -> created ms).
const fresh = new Map();
export function markFresh(key, now = Date.now()) { fresh.set(key, now); }
export function freshSince(key, now = Date.now()) {
  const t = fresh.get(key);
  if (t === undefined) return 0;
  if (now - t >= FRESH_FOR) { fresh.delete(key); return 0; }
  return t;
}
export function nextFreshExpiry(now = Date.now()) {
  let next = null;
  for (const t of fresh.values()) if (t + FRESH_FOR > now && (next === null || t + FRESH_FOR < next)) next = t + FRESH_FOR;
  return next;
}

// D54: the runs this page is actually showing. The shell suppresses their
// Agent notifications; an empty list means "nothing is being read here".
// `isVisible(terminalId)` is the page's own pane check, so the rule stays
// testable without a DOM. A run waiting in browser ask-user (B-01) is being
// read when the tab it waits in is on screen (`isTabVisible(tabId)`): that is
// where the request and its 「完成」 are, not the terminal.
export function visibleRuns(agents, isVisible, isTabVisible = () => false) {
  const runs = [];
  for (const a of agents) {
    if (!a || !a.run) continue;
    const ask = a.state === 'waiting' && a.ask?.kind === 'browser' && a.ask.tab ? a.ask : null;
    if (ask ? isTabVisible(ask.tab) : a.terminal && isVisible(a.terminal)) runs.push(a.run);
  }
  return runs.sort();
}

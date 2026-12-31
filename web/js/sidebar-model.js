// Pure model for the Workspace → Agent rows in the left sidebar. One row per
// opened terminal: loomd's managed agent summaries win, and a plain terminal
// whose foreground process is a recognised agent CLI (terminal.unmanaged) is
// shown as an unmanaged Agent. Terminals with an ordinary shell are never
// invented as Agents. Deduplication is by terminal id, so an Agent's metadata
// and its terminal never produce two rows.
import { handedText } from './fork-model.js';
import { sameHostID } from './host-client.js';
import { uiStatus, attention, isUnread, isNeedsYou, stateLabel, asking } from './agentstate.js';
import { statusText } from './status-words.js';
import { isStuck, busySeconds, stuckAt } from './usage.js';
import { nameTags, contextName } from './name-tags.js';
import { spanText, runningWorkflows, workflowPhaseText } from './agent-insight-model.js';
import { targetKey, isSupersededByUnmanaged } from './manual-agents.js';
import { nativeMembers, memberSnapshotKey } from './agent-members-model.js';
import { shortAgo, subagentStableKey } from './sidebar-subagents-model.js';

export { shortAgo };

const EPOCH_2000 = Date.UTC(2000, 0, 1);
const parseValidMs = (t) => {
  if (!t) return 0;
  const ms = Date.parse(t);
  return ms >= EPOCH_2000 ? ms : 0;
};
const ZERO = (t) => parseValidMs(t) === 0;
const TITLE_TYPES = new Set(['功能', '设计', '修复', '优化', '发布', '探索', '文档', '研究', '评审']);

// Display parts for the documented automatic title form:
//   类型 | 主题
// The exact text stays in the row's aria-label/title; these spans exist only
// so a narrow row can keep the type visible while giving the topic the rest of
// the width (and drop the separator instead of the fields). Manual titles that
// do not match the form remain one topic span, unchanged. A legacy MMDD date
// is never shown: loomd strips it before the title reaches the browser.
export function titleParts(title) {
  const s = typeof title === 'string' ? title : '';
  const fields = s.split(' | ');
  if (fields.length === 2 && TITLE_TYPES.has(fields[0]) && fields[1].trim()) {
    return { type: fields[0], topic: fields[1] };
  }
  return { type: '', topic: s };
}

// One display title for a terminal that is not a managed Agent. A user rename
// (`pinned`) wins, then the proven native session title, then the terminal
// title. The tab and the sidebar both use this, so one Agent never shows two
// names. A manual CLI with no evidence stays explicit instead of invented.
// A legacy MMDD date on an automatic terminal title is dropped on display; a
// pinned manual name keeps exactly what the user typed.
function withoutAutoTitleDate(s) {
  const f = String(s || '').split(' | ');
  return f.length === 3 && (/^\d{4}$/.test(f[0]) || f[0] === '未命名') && TITLE_TYPES.has(f[1]) && f[2].trim()
    ? `${f[1]} | ${f.slice(2).join(' | ')}`
    : s;
}

export function unmanagedTitle(t) {
  if (!t) return '未命名会话';
  if (t.pinned && t.title) return t.title;
  return t.unmanaged?.title || withoutAutoTitleDate(t.title) || '未命名会话';
}

// Managed children are authoritative statuses from snap.Agents. Counting a
// child as busy only while its status is active and it has not ended avoids
// fake spinners for idle/queued or stale/ended children. `pending` is queued,
// not processing, so it does not spin.
const runningChild = (m) => !m?.task && (m?.status === 'active' || m?.status === 'working' || m?.status === 'running') && ZERO(m.ended);
const childActive = (a) => nativeMembers(a).some(runningChild);
const workflowActive = (a) => runningWorkflows(a?.workflows).length > 0;

// One display status for an owning Agent. A live child or running workflow
// keeps the spinner on that row even when the root turn has already completed,
// but an explicit waiting-user state always wins and stops the spinner; error
// stays explicit.
export function agentDisplayStatus(a) {
  const own = uiStatus(a);
  if (own === 'waiting') return 'waiting';
  if (own === 'error') return 'error';
  if (own === 'working' || childActive(a) || workflowActive(a)) return 'working';
  if (a?.state === 'unknown') return 'unknown';
  return own;
}

export function unmanagedDisplayStatus(u) {
  if (!u?.engine) return null;
  const own = u.state || 'unknown';
  const promoted = agentDisplayStatus({
    state: own,
    stateStartedAt: u.stateAt || '',
    workflows: Array.isArray(u.workflows) ? u.workflows : null,
    members: Array.isArray(u.members) ? u.members : null,
  });
  return (own === 'unknown' || own === 'done' || own === 'interrupted') && promoted === 'idle' ? own : promoted;
}

// FT70-04: how long each running child has run, longest first, from its
// started (no request of its own).
function childRuns(a, now) {
  return nativeMembers(a).filter(runningChild).map((m) => {
    const t = Date.parse(m.started || '');
    return { name: m.name || m.id, ms: t > 0 ? Math.max(0, now - t) : null };
  }).sort((x, y) => (y.ms ?? -1) - (x.ms ?? -1));
}
// childRunLines: the tooltip's 「名字 · 已 12 分钟」 lines.
export const childRunLines = (a, now = Date.now()) => childRuns(a, now).map((c) => (c.ms === null ? c.name : `${c.name} · 已 ${spanText(c.ms)}`));

function runningWorkflowSummary(w) {
  const head = w.name ? `工作流 ${w.name}` : '工作流';
  const phase = workflowPhaseText(w);
  const counts = w.agents > 0 ? `${w.done || 0}/${w.agents}` : '';
  const detail = [phase, counts].filter(Boolean).join(' · ');
  return detail ? `${head} · ${detail}` : `${head} 运行中`;
}

export function agentDisplayText(a, now = Date.now()) {
  const own = uiStatus(a);
  if (own === 'waiting') return stateLabel(a);
  if (own === 'error' || own === 'working') return stateLabel(a);
  const wfs = runningWorkflows(a?.workflows);
  if (wfs.length) return runningWorkflowSummary(wfs[0]);
  const runs = childRuns(a, now);
  if (runs.length) return `${runs.length} 个子 Agent 运行中${runs[0].ms === null ? '' : ` · 最久 ${spanText(runs[0].ms)}`}`;
  return stateLabel(a);
}

// OR-023: the short word at the end of a sidebar Agent row. Only the states
// that may need the user say why (「等你回答」「额度用尽」「上游出错」); running,
// done and idle rows stay a dot and a title. How long a row has been in its
// state is the time column (rowAge), not a word.
const MIN = 60e3, HOUR = 3600e3, DAY = 86400e3;
// 「12 分」「1 小时 5 分」: minutes, never seconds, so a row changes at most
// once a minute (ST-09: a redraw replaces the hovered row).
function minutesText(ms) {
  const m = Math.floor(ms / MIN);
  if (m < 60) return `${m} 分`;
  const h = Math.floor(m / 60), r = m % 60;
  return r ? `${h} 小时 ${r} 分` : `${h} 小时`;
}
const stuckSince = (a, now) => {
  const t = a?.stuck?.suspected ? Date.parse(a.stuck.since) : NaN;
  if (Number.isFinite(t)) return t;
  return now - busySeconds(a?.busy, now) * 1000;
};
// A managed row's stuck state is on its Agent summary; a hand-started CLI's
// (a loop only) on its terminal's unmanaged block, kept as stuckAgent.
const stuckAgent = (row) => (row?.managed ? row.agent : row?.stuckAgent);
const stuckNow = (row, now) => {
  const a = stuckAgent(row);
  return !!a && row.status === 'working' && uiStatus(a) === 'working' && isStuck(a, now);
};

// The one short word at the end of a managed Agent row, with its tone:
//   waiting / error → its state text (OR-023);
//   working and suspected stuck → 「疑似卡住 N 分」 (EX1-01, the drawer's rule).
// Nothing else, so ordinary rows stay a dot, a title and the time column.
export function rowWord(row, now = Date.now()) {
  if (!row) return null;
  if (row.status === 'waiting' || row.status === 'error') return row.stateText ? { text: row.stateText, tone: row.status } : null;
  return stuckNow(row, now) ? { text: `疑似卡住 ${minutesText(Math.max(0, now - stuckSince(stuckAgent(row), now)))}`, tone: 'stuck' } : null;
}

// The time column of a row: how long ago its state began (managed) or its
// terminal last signalled (hand-started); '' when the row has no time.
export const rowAge = (row, now = Date.now()) => {
  const at = parseValidMs(row?.at);
  return at === 0 ? '' : shortAgo(now - at);
};
// The model column: only a running row names the model its last call used.
export const rowModel = (row) => (row?.status === 'working' ? row.model || '' : '');

// The summary half of 「标题 - 摘要」 is drawn one step dimmer (Orca): the row's
// text stays one string, only the span that carries it changes.
export function topicParts(topic) {
  const s = typeof topic === 'string' ? topic : '';
  const i = s.indexOf(' - ');
  return i > 0 ? { lead: s.slice(0, i), tail: s.slice(i) } : { lead: s, tail: '' };
}

// When the next row text changes by time alone: a row's next 「5m」→「6m」
// (every minute under an hour, hourly under a day, then daily), active
// workflow/subagent shortAgo ticks, and a suspected stuck row's next minute.
// null if none, so the page keeps its one attention timer and never redraws by
// the second.
export function nextRowTick(rows, now = Date.now()) {
  let next = null;
  const take = (t) => { if (t > now && (next === null || t < next)) next = t; };
  const takeAge = (iso) => {
    const at = parseValidMs(iso);
    if (at === 0) return;
    const age = Math.max(0, now - at);
    const unit = age < HOUR ? MIN : age < DAY ? HOUR : DAY;
    take(at + unit * (Math.floor(age / unit) + 1));
  };
  for (const row of rows || []) {
    takeAge(row?.at);
    const wfs = row?.managed ? row.agent?.workflows : row?.workflows;
    for (const w of runningWorkflows(wfs)) takeAge(w.started);
    const members = row?.managed ? nativeMembers(row.agent) : nativeMembers(row);
    for (const m of members) {
      if (runningChild(m)) takeAge(m.started);
    }
    const a = row?.managed ? row.agent : null;
    if (a && row.status === 'working' && uiStatus(a) === 'working') {
      // The open call turns 「疑似卡住」 at its own threshold (wait_aware: a declared wait + 1 min).
      if (a.busy && !a.busy.untimed && !isStuck(a, now)) take(now + (stuckAt(a.busy) - busySeconds(a.busy, now)) * 1000);
      if (isStuck(a, now)) { const s = stuckSince(a, now); take(s + MIN * (Math.floor((now - s) / MIN) + 1)); }
    }
  }
  return next;
}

// ST-10: what Enter in the sidebar filter opens. A workspace whose own name
// matched wins; otherwise the first matching Agent; otherwise the first row.
// rows: [{kind: 'project'|'ws'|'agent'|…, nameHit}] in display order.
export function enterTarget(rows) {
  const list = rows || [];
  let i = list.findIndex((r) => r.kind === 'ws' && r.nameHit);
  if (i < 0) i = list.findIndex((r) => r.kind === 'agent');
  if (i < 0) i = list.findIndex((r) => r.kind === 'ws');
  return i < 0 ? (list.length ? 0 : -1) : i;
}

export const agentBusy = (a) => agentDisplayStatus(a) === 'working';
// A child waits on its lead. Only the lead can ask the user a question.
export const agentWaiting = isNeedsYou;

// One display row. `agent` is a managed summary (GET /api/agents) or, for a
// not-yet-summarised managed terminal, the terminal's embedded agent state.
// Both carry the run manifest's creation time.
function managedRow(a, terminalId, now = Date.now()) {
  // The row's time (tooltip, waiting order): when the state began, else when
  // the run was created. Never `updated`: it moves on every summary refresh,
  // and a tooltip that changes each refresh replaces the hovered row (ST-09).
  const at = !ZERO(a.stateStartedAt) ? a.stateStartedAt : (!ZERO(a.created) ? a.created : '');
  const status = agentDisplayStatus(a);
  return {
    key: 'run:' + (a.run || terminalId), run: a.run || '',
    terminalId, managed: true, agent: a, hostID: a.hostID || '', scheduled: a.scheduled || null,
    profile: a.profile || '', engine: a.engine || '',
    titleSource: a.title || a.profile || a.engine || 'Agent',
    context: a.context || '', at, createdAt: a.created || '',
    model: a.usage?.model || '',
    // FT34-04: handed to a fork; a question or an error still says so.
    status, stateText: a.handedTo && status !== 'waiting' && status !== 'error' ? handedText(a.handedTo) : agentDisplayText(a, now),
    handed: !!a.handedTo,
    attention: Math.max(attention(a), status === 'working' ? 1 : 0),
    unseenDone: status === 'done' && a.unread === true,
    unread: isUnread(a) || (status === 'done' && a.unread === true),
  };
}

function unmanagedRow(t, now = Date.now()) {
  const u = t.unmanaged || {};
  const own = u.state || 'unknown';
  const workflows = Array.isArray(u.workflows) ? u.workflows : null;
  const members = Array.isArray(u.members) ? u.members : null;
  const uLike = {
    state: own,
    stateText: u.stateText || '未托管，状态未知',
    stateStartedAt: u.stateAt || '',
    workflows,
    members,
  };
  const status = unmanagedDisplayStatus(u) || own;
  const stateText = status !== own ? agentDisplayText(uLike, now) : (u.stateText || '未托管，状态未知');
  return {
    key: 'term:' + t.id, run: '',
    terminalId: t.id, managed: false, agent: null, hostID: t.hostID || '', scheduled: t.scheduled || null,
    terminalContinue: u.continue || null,
    profile: u.name || u.engine || '', engine: u.engine || '',
    // The same title the tab shows: a user-assigned title first, then the
    // manual worker's proven native session title, then the terminal title.
    titleSource: unmanagedTitle(t),
    // `at` is the terminal's last state signal, else when it was started.
    context: t.context || '', at: ZERO(u.stateAt) ? t.created || '' : u.stateAt, createdAt: t.created || '',
    model: u.usage?.model || '',
    // v1.21: generic terminal signals give a basic state; without one it is
    // explicitly unknown, never "working".
    status, stateText,
    backgroundCommands: u.backgroundCommands || 0,
    workflows,
    members,
    // cli_more 缺口 3: the bound transcript's open question (read-only).
    ask: u.ask || null,
    stuckAgent: u.stuck ? { state: status, stuck: u.stuck } : null,
    unseenDone: status === 'done' && u.unread === true,
    attention: status === 'waiting' && u.unread !== false ? 5 : status === 'working' ? 1 : 0, unread: u.unread === true,
  };
}

// Persona-style four-state sidebar indicator:
// - working (`working` / `background` when only bg commands remain)
// - needs you (`waiting` including unseen done-asking / `error`)
// - finished & unseen (`unread-done`: filled emerald circle-check + glow)
// - finished & seen (`seen`: calm muted check)
export function sidebarRowIndicator(row) {
  if (!row) return 'unknown';
  const bgCount = row.managed ? (row.agent?.backgroundCommands || 0) : (row.backgroundCommands || 0);
  if ((row.status === 'done' || row.status === 'interrupted') && bgCount > 0) return 'background';
  if (row.status === 'waiting' || (row.managed && asking(row.agent))) return 'waiting';
  if (row.status === 'error') return 'error';
  if (row.status === 'working') return 'working';
  if (row.status === 'done') return row.unseenDone ? 'unread-done' : 'seen';
  return row.status || 'unknown';
}

// managed: agent summaries for one workspace (GET /api/agents).
// terminals: GET /api/terminals for every workspace (may be empty while loading).
export function agentRows(wsId, managed = [], terminals = [], now = Date.now()) {
  const byTerminal = new Map();
  // Creation time is the stable order key. State timestamps, read markers and
  // the terminal list's arrival all move while the user clicks through rows,
  // so none of them may reorder it (OR-006). Every managed summary carries the
  // run manifest's created time; a row must not fall back to `updated`, which
  // changes on a state refresh or when opening the Agent marks it seen.
  for (const a of managed) {
    if (!a || !a.terminal) continue;
    byTerminal.set(a.terminal, managedRow(a, a.terminal, now));
  }
  for (const t of terminals) {
    if (!t || t.ws !== wsId || !t.alive) continue;
    if (t.agent?.run) {
      // The summary socket may still be connecting; show the terminal's own
      // managed metadata rather than hiding an opened Agent.
      if (!byTerminal.has(t.id)) {
        // The outer record carries the host stamp. Mark-seen works on the
        // embedded card, so bind it too, without relabeling a foreign card.
        if (t.hostID && t.agent.hostID && !sameHostID(t.hostID, t.agent.hostID)) continue;
        const card = { ...t.agent, terminal: t.id, context: t.context, hostID: t.hostID || t.agent.hostID };
        byTerminal.set(t.id, managedRow(card, t.id, now));
      }
      continue;
    }
    if (t.unmanaged?.engine) {
      const existing = byTerminal.get(t.id);
      if (!existing || (existing.managed && isSupersededByUnmanaged(existing.agent, t))) {
        byTerminal.set(t.id, unmanagedRow(t, now));
      }
    }
  }
  // Rows stay in the order the user created them (U172): oldest first, a new
  // Agent at the end. No state pins a row to the top; the row's own state mark
  // and ⌃⌘J / ⌃⌥Space (D81) point at the ones that need the user.
  const rows = [...byTerminal.values()];
  if (rows.length <= 1) return rows;
  const createdMs = new Map();
  for (const r of rows) createdMs.set(r, Date.parse(r.createdAt) || 0);
  return rows.sort((a, b) =>
    (createdMs.get(a) - createdMs.get(b))
    || a.titleSource.localeCompare(b.titleSource, 'zh-CN'));
}

// Sidebar cache input only: keep the real card (including every historical
// execution) on the row and its handlers. Project only sidebar-rendered and
// cache-relevant agent fields so volatile telemetry (`updated`, `activity`,
// `usage`, `busy`, `stuck`, `patrol`, `reply`, `workflows`, `overlaps`,
// `checkout`, `lastCheck`, ...) never busts the W8 project/workspace caches.
export function sidebarGroupItem(item, { showDelegates = true } = {}) {
  if (!item) return item;
  if (item.agent) {
    const a = item.agent;
    const sub = showDelegates && subagentStableKey(a.workflows, nativeMembers(a));
    const p = a.plan;
    const plan = p && Array.isArray(p.items) && Number.isInteger(p.total) && p.total >= 1 && Number.isInteger(p.done)
      ? { done: p.done, total: p.total, ok: p.done >= p.total, current: p.items.find((i) => i.status === 'in_progress')?.text || '' }
      : null;
    const bgCount = a.backgroundCommands || 0;
    return {
      ...item,
      agent: {
        title: a.title || '',
        leader: a.leader === true,
        members: showDelegates && memberSnapshotKey(a.members),
        fork: !!a.fork,
        earlyEnd: a.earlyEnd || null,
        endReason: a.endReason || '',
        endMemory: a.endMemory || null,
        exitCode: a.exitCode ?? null,
        hookFailure: a.hookFailure || null,
        said: item.status === 'working' ? (a.said?.text || '') : '',
        backgroundCommands: bgCount,
        backgroundNames: a.state === 'done' && bgCount > 0 ? (a.backgroundNames || null) : null,
        handedTo: a.handedTo || null,
        risky: Array.isArray(a.risky) && a.risky.length ? a.risky.slice(0, 3) : null,
        interrupted: !!a.interrupted,
        endsAsking: asking(a) ? a.endsAsking : '',
        wakeup: a.wakeup || null,
        plan,
        continue: a.continue?.plan || null,
        queued: a.queued || 0,
        state: a.state || '',
        stateText: a.stateText || '',
        stateStartedAt: a.stateStartedAt || '',
        unread: a.unread,
        waitingIDs: a.waitingIDs || null,
        quota: a.state === 'error' && a.quota === true ? [a.quotaResetsAt || '', a.resetsClock || ''] : null,
      },
      ...(sub ? { subagentKey: sub } : {}),
    };
  }
  if (!item.members && !item.workflows) return item;
  const sub = showDelegates && subagentStableKey(item.workflows, nativeMembers(item));
  const { members: _m, workflows: _w, ...rest } = item;
  return sub ? { ...rest, subagentKey: sub } : rest;
}

// The title a row shows (sidebar and tab). cli maps a profile/engine name to
// its display label; the page passes util.js cliLabel.
export function rowTitle(item, cli = (s) => s) {
  return item.managed ? (item.agent?.title || cli(item.profile) || 'Agent') : (item.titleSource || cli(item.profile));
}

// FT67-02: terminal id → the suffix that tells same-titled Agents of one
// workspace apart (name-tags.js). clock renders a start time as HH:MM.
export function agentNameTags(wsId, rows, { cli = (s) => s, clock = () => '' } = {}) {
  if (rows.length <= 1) return new Map();
  const titles = rows.map((r) => rowTitle(r, cli));
  const counts = new Map();
  for (const t of titles) counts.set(t, (counts.get(t) || 0) + 1);
  let hasDup = false;
  for (const n of counts.values()) if (n > 1) { hasDup = true; break; }
  if (!hasDup) return new Map();
  return nameTags(rows.map((r, i) => {
    const dup = counts.get(titles[i]) > 1;
    return {
      key: r.terminalId, group: wsId, title: titles[i], place: dup ? contextName(r.context) : '',
      cli: dup ? (cli(r.profile || r.engine) || '') : '', time: dup && !ZERO(r.createdAt) ? clock(r.createdAt) : '',
    };
  }));
}

// FT137-02: the same suffixes keyed by run, for the places that name an
// Agent by its run (multi-send menu and results, the answer title, the team
// view); taggedName is how a title and its suffix read together. A
// hand-started CLI has no run: it is keyed by manual-agents targetKey.
export function tagsByRun(rows, tags) {
  const out = new Map();
  for (const r of rows) { const t = tags.get(r.terminalId); if (t) out.set(targetKey({ run: r.run, terminal: r.terminalId }), t); }
  return out;
}
export const taggedName = (title, tag) => (tag ? `${title} · ${tag}` : title);

// Search a row by the Agent title, its engine/profile name, (for legacy
// unmanaged rows) the terminal title, and the trusted latest-task hint the
// row shows on hover. Callers also match the workspace/project.
export function matchesAgent(row, needle, { trusted = true } = {}) {
  const q = (needle || '').trim().toLocaleLowerCase();
  if (!q) return true;
  return [row.titleSource, row.profile, row.engine, row.nameTag]
    .some((s) => s && String(s).toLocaleLowerCase().includes(q))
    || latestTaskHint(row, trusted).toLocaleLowerCase().includes(q);
}

// What an Agent row's handlers capture beyond what the row shows (ST-09):
// opening it needs the workspace, terminal and context, the plan chip and
// the menu find the live card by run. Everything else on the summary
// (`updated`, usage, members…) either shows in the row's DOM, which
// patchChildren compares anyway, or nowhere; a change there must not
// replace the row under the pointer (U147).
export const agentRowSig = (wsId, item) => [wsId, item.terminalId, item.context, item.run];

// The order the rows had while the pointer is over the sidebar (ST-02). A row
// that changes state (turns 「等你回答」) would otherwise jump to the top and
// push the row the user is aiming at down by one. Known rows keep their held
// place, new rows go to the end of their workspace, gone rows drop out; the
// new order applies once the pointer leaves or rests.
// `held` lists terminal ids, the identity the drawn rows carry.
export function heldOrder(items, held) {
  if (!held) return items;
  const at = new Map(held.map((k, i) => [k, i]));
  const kept = items.filter((it) => at.has(it.terminalId)).sort((a, b) => at.get(a.terminalId) - at.get(b.terminalId));
  return [...kept, ...items.filter((it) => !at.has(it.terminalId))];
}

// ST-20: a collapsed current workspace opens once when an Agent was just
// started in it, so the new row is visible; rows that merely appear (a page
// load, a slow summary) or were started a while ago never override the
// user's collapse. `seen` is the terminal ids drawn last time (undefined on
// the first look at this workspace).
export const FRESH_ROW_MS = 2 * 60e3;
export function justStarted(seen, items, now = Date.now()) {
  if (!seen) return false;
  return (items || []).some((it) => !seen.has(it.terminalId) && now - Date.parse(it.createdAt || '') < FRESH_ROW_MS);
}

// N7: a press that may select its row at once: the primary button of a mouse
// or pen without a modifier (a modified click, a right/middle press and a
// touch, which may become a scroll, are left to their own handlers).
export const selectsOnPress = (e) => e.button === 0 && e.pointerType !== 'touch' && !e.ctrlKey && !e.metaKey && !e.shiftKey && !e.altKey;

// Persona sidebar quick status filters (pure predicate + summary counter).
export const SIDEBAR_FILTERS = Object.freeze(['all', 'unseen', 'working', 'attention', 'pinned']);

export function matchesStatusFilter(row, filter) {
  if (!filter || filter === 'all' || filter === 'pinned') return true;
  if (!row) return false;
  const ind = sidebarRowIndicator(row);
  if (filter === 'unseen') return ind === 'unread-done';
  if (filter === 'working') return ind === 'working' || ind === 'background';
  if (filter === 'attention') return ind === 'waiting' || ind === 'error';
  return true;
}

// One host, one render. Counts, mark-seen candidates and the visible tree
// must resolve managed vs manual ownership and sort each workspace only once.
export function sidebarAgentIndex(workspaces, agentsByWs, terminals = [], now = Date.now()) {
  const terminalsByWs = new Map(), orphanUnmanaged = [];
  for (const t of terminals || []) {
    if (!t?.alive) continue;
    if (!t.ws) {
      if (!t.agent && t.unmanaged?.engine) orphanUnmanaged.push(t);
      continue;
    }
    let list = terminalsByWs.get(t.ws);
    if (!list) { list = []; terminalsByWs.set(t.ws, list); }
    list.push(t);
  }
  const rowsByWs = new Map(), unseenCards = [];
  const counts = { unseen: 0, working: 0, attention: 0 };
  for (const ws of workspaces || []) {
    if (!ws?.id) continue;
    const managed = agentsByWs?.get(ws.id) || [];
    const terms = terminalsByWs.get(ws.id) || [];
    if (!managed.length && !terms.length) continue;
    const rows = agentRows(ws.id, managed, terms, now);
    rowsByWs.set(ws.id, rows);
    for (const r of rows) {
      const ind = sidebarRowIndicator(r);
      if (ind === 'unread-done') {
        counts.unseen++;
        if (r.managed && r.agent?.run) unseenCards.push(r.agent);
      } else if (ind === 'waiting' || ind === 'error') counts.attention++;
      else if (ind === 'working' || ind === 'background') counts.working++;
    }
  }
  return { terminalsByWs, orphanUnmanaged, rowsByWs, unseenCards, counts };
}

// One readable, single-line preview and its side cues for an Agent row
// (sidebar and ⌘K). Every input is the summary the page already holds: no
// request per row, no model call. An explicit question wins, then the finished
// turn's gist (card.reply), then what it is saying while working (said) and
// finally the current activity. Volatile activity updates in place in the
// sidebar, so it never invalidates the W8 row/group caches.
const PREVIEW_MAX = 64, PREVIEW_FULL_MAX = 240;
const HINT_MAX = 48, HINT_FULL_MAX = 140;
export const EMPTY_PREVIEW = Object.freeze({
  kind: '', text: '', full: '', hint: '', hintFull: '', unreadReplies: 0, wait: '', meta: '',
});
function previewLine(value) {
  const raw = String(value ?? '');
  // Most replies already use single spaces. Avoid rebuilding every word
  // on each refresh unless a control, other whitespace or a run needs it.
  if (!/[\u0000-\u001f]|[^\S ]|  /.test(raw)) return raw.trim();
  return raw.replace(/[\u0000-\u001f\s]+/g, ' ').trim();
}
const clipRunes = (s, max) => {
  if (s.length <= max) return s;
  // Each code point needs at most two UTF-16 units. Inspect one extra
  // unit to distinguish an exact fit from a longer all-emoji string.
  const chars = Array.from(s.slice(0, max * 2 + 1));
  return chars.length <= max ? s : chars.slice(0, max - 1).join('').trimEnd() + '…';
};
function previewCandidate(kind, raw) {
  const line = typeof raw === 'string' ? previewLine(raw) : '';
  return line ? { kind, line } : null;
}

// unreadReplies is optional on agent cards. Use it
// only while the card is unread and the value is a positive finite number.
// Old cards without the field keep their existing unread mark.
export function unreadReplyCount(card) {
  if (!card || card.unread !== true) return 0;
  const n = card.unreadReplies;
  if (typeof n !== 'number' || !Number.isFinite(n) || n <= 0) return 0;
  return Math.floor(n);
}

function canPreview(item, trusted) {
  if (!item || !trusted) return false;
  const card = item.managed ? item.agent : null;
  return !card?.hostID || !item.hostID || card.hostID === item.hostID;
}

// Use the hover text limit, including a copied ellipsis, without formatting
// the reply or activity for every keystroke.
export function latestTaskHint(item, trusted = true) {
  if (!item?.managed || !item.agent?.latestTitle || !canPreview(item, trusted)) return '';
  return clipRunes(previewLine(item.agent.latestTitle), HINT_FULL_MAX);
}

// agentPreview(row, { now, trusted }): preview for one agentRows() row.
// `trusted: false` (a card mapped to another host with the same id) returns
// no content, so a foreign host's reply/ask can never leak into this row.
export function agentPreview(item, { now = Date.now(), trusted = true } = {}) {
  if (!canPreview(item, trusted)) return EMPTY_PREVIEW;
  const managed = item.managed === true;
  const card = managed ? item.agent || null : null;
  const ask = managed ? card?.ask : item.ask;
  const finished = card?.state === 'done' || item.status === 'done' || item.status === 'interrupted';
  const working = card?.state === 'working' || item.status === 'working';
  const candidate = previewCandidate('ask', ask?.text)
    || (asking(card) && previewCandidate('ask', card.endsAsking))
    || (finished && previewCandidate('reply', card?.reply))
    || (working && (previewCandidate('said', card?.said?.text) || previewCandidate('activity', card?.activity)));
  // Normalize each source once, before either the row or the hover text
  // is shortened. A long question can also be the latest task title.
  const latest = previewLine(card?.latestTitle || '');
  let kind = '', text = '', full = '', hint = '', hintFull = '';
  if (candidate || latest) {
    const title = previewLine(item.titleSource).toLocaleLowerCase();
    const state = previewLine(item.stateText).toLocaleLowerCase();
    const line = candidate ? candidate.line.toLocaleLowerCase() : '';
    if (line && line !== title && line !== state) {
      kind = candidate.kind;
      full = clipRunes(candidate.line, PREVIEW_FULL_MAX);
      text = clipRunes(candidate.line, PREVIEW_MAX);
    }
    const key = latest.toLocaleLowerCase();
    if (key && key !== title && key !== state && key !== line && key !== full.toLocaleLowerCase() && key !== text.toLocaleLowerCase()) {
      hintFull = clipRunes(latest, HINT_FULL_MAX);
      hint = clipRunes(latest, HINT_MAX);
    }
  }
  const unreadReplies = managed && card ? unreadReplyCount(card) : 0;
  // Waiting time for a turn that needs the user, from the existing state
  // timestamp (falling back to creation), rendered through time-text.js.
  let wait = '';
  const needsUser = item.status === 'waiting' || item.status === 'error' || item.unseenDone === true
    || (managed && card && (asking(card) || card.state === 'waiting'));
  if (needsUser) {
    const at = parseValidMs(item.at) || parseValidMs(card?.stateStartedAt) || parseValidMs(card?.created);
    if (at) wait = `等了 ${spanText(Math.max(0, now - at))}`;
  }
  const parts = [];
  if (unreadReplies > 0) parts.push(`${unreadReplies > 99 ? '99+' : unreadReplies} 条新回复`);
  if (wait) parts.push(wait);
  const meta = parts.join(' · ');
  if (!kind && !text && !hint && !unreadReplies && !meta) return EMPTY_PREVIEW;
  return { kind, text, full: full || text, hint, hintFull: hintFull || hint, unreadReplies, wait, meta };
}

// Signal-priority trailing metadata for Persona Agent rows:
// urgent rowWord (waiting / error / stuck) > expiring cache > unread-done ('未看')
// > interrupted ('已中断') > quiet recency age.
export function rowTrailingSignal({ word = null, cache = '', indicator = '', age = '' } = {}) {
  if (word?.text) return { text: word.text, tone: word.tone || 'waiting' };
  if (cache) return { text: cache, tone: 'cache' };
  if (indicator === 'unread-done') return { text: '未看', tone: 'unseen' };
  if (indicator === 'interrupted') return { text: statusText('interrupted'), tone: 'interrupted' };
  if (age) return { text: age, tone: 'age' };
  return null;
}

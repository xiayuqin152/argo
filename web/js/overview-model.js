// Pure model for the 「总览」 card wall (docs/api.md v1.22 #14): attention
// counts, ordering and per-workspace grouping. No DOM, so node --test can
// cover it; overview.js renders these values.
//
// EX1-04 / FT36-03 add the keyboard targets, the filter, the usage line and
// the per-open sort here too; the clock and usage wording reuse usage.js.
//
// Everything reads the server's derived card state (state, attention,
// stateText from GET /api/agents), not the raw lead `status`: a permission
// request leaves the raw status `active` while the card is `waiting`, and a
// reset clears the card without touching the raw status.

import { usagePercent, formatTokens, isStuck, stuckText, busyText, elapsed, patrolOf, patrolText } from './usage.js';
import { attention, attentionKind, isNeedsYou } from './agentstate.js';
import { agentDisplayStatus } from './sidebar-model.js';
import { unexpectedEnd } from './end-reason-model.js';
import { normHostID } from './host-client.js';

// waiting/error ask for an answer (`total`, the badge); a turn that ended
// with a question counts as waiting (FT79-01). Stuck and finished unseen
// (FT171-02) too: one rank for the sidebar, ⌃⌘J and these counts.
export function attentionCounts(list = [], now = Date.now()) {
  const c = { waiting: 0, error: 0, stuck: 0, unread: 0 };
  for (const a of list || []) { const k = attentionKind(a, now); if (k) c[k] += 1; }
  return { ...c, total: c.waiting + c.error };
}

// FT47-03: the grouped error notice opens the wall with only the failed
// Agents; null shows everything.
// FT74-01: grouped exits open it with only the Agents that ended unexpectedly.
export function filterAgents(list = [], only = null) {
  if (only === 'error') return (list || []).filter((a) => a.state === 'error');
  if (only === 'exited') return (list || []).filter(unexpectedEnd);
  return list || [];
}

// Server attention rank (5 waiting, 4 error, 3 stuck, 2 done unseen, 1 working, 0
// idle) first; ties keep the server's order (no jumping cards).
const rank = (a) => a.state === 'waiting' ? attention(a) : isNeedsYou(a) ? 5 : a.attention || 0;
export function sortForAttention(list = []) {
  return list
    .map((a, i) => [a, i])
    .sort((x, y) => (rank(y[0]) - rank(x[0])) || (x[1] - y[1]))
    .map(([a]) => a);
}

// Agents grouped by workspace in the workspace list's order; agents of a
// workspace that is no longer listed go last under a null ws. Empty groups
// are dropped, so the wall shows only places that actually have agents.
// OVF-ALL: a workspace id alone is not an identity — two hosts may each have a
// workspace with the same id — so a group is keyed by host + workspace.
export function groupByWorkspace(agents = [], workspaces = []) {
  const groups = new Map();
  for (const ws of workspaces || []) {
    const key = projectKey(ws.hostID, ws.id);
    groups.set(key, { hostID: ws.hostID || '', wsID: ws.id, ws, agents: [] });
  }
  for (const a of agents || []) {
    const key = projectKey(a.hostID, a.ws);
    if (!groups.has(key)) groups.set(key, { hostID: a.hostID || '', wsID: a.ws || '', ws: null, agents: [] });
    groups.get(key).agents.push(a);
  }
  const out = [];
  for (const [key, g] of groups) {
    if (!g.agents.length) continue;
    out.push({ key, wsId: g.wsID, hostID: g.hostID, ws: g.ws, agents: sortForAttention(g.agents), ...attentionCounts(g.agents) });
  }
  return out;
}

// ---------- FT36-03: usage line and sort ----------
// A field shows only when the CLI reported a positive value: the server sends
// compactions 0 and a 0% context before the first request, which are not
// facts worth a line, and nothing is padded with 0.
const posCount = (n) => (Number.isFinite(n) && n > 0 ? n : null);
function usageFacts(u) {
  if (!u || typeof u !== 'object') return { percent: null, input: null, output: null, cacheHit: null, compactions: null };
  const pct = usagePercent(u);
  const hasContext = Number.isFinite(u.context) && u.context > 0;
  const tel = u.telemetry && typeof u.telemetry === 'object' ? u.telemetry : null;
  const input = tel ? posCount(tel.inputTokens) : null;
  const output = tel ? posCount(tel.outputTokens) : null;
  const cacheRead = tel ? posCount(tel.cacheReadTokens) : null;
  const cacheCreation = tel ? posCount(tel.cacheCreationTokens) : null;
  const prompt = (input || 0) + (cacheRead || 0) + (cacheCreation || 0);
  // B11: 卡片信息密度——除上下文/输入/压缩外，补充输出量与缓存命中率（数据本就采集，仅未展示）。
  return {
    percent: pct !== null && hasContext ? pct : null,
    input,
    output,
    cacheHit: cacheRead && prompt > 0 ? Math.round((cacheRead * 100) / prompt) : null,
    compactions: posCount(u.compactions),
  };
}

// usageLine is the card's grey line, e.g. 「上下文 78% · 累计未缓存输入 1200万 · 输出 50万 · 缓存 60% · 压缩 3 次」;
// '' when nothing is known.
export function usageLine(u) {
  const f = usageFacts(u);
  return [
    f.percent === null ? '' : `上下文 ${f.percent}%`,
    f.input === null ? '' : `累计未缓存输入 ${formatTokens(f.input)}`,
    f.output === null ? '' : `输出 ${formatTokens(f.output)}`,
    f.cacheHit === null ? '' : `缓存 ${f.cacheHit}%`,
    f.compactions === null ? '' : `压缩 ${f.compactions} 次`,
  ].filter(Boolean).join(' · ');
}

export const SORTS = [
  { key: 'attention', label: '按注意力' },
  { key: 'context', label: '按上下文占用' },
  { key: 'spend', label: '按累计消耗' },
];

// sortCards orders one list for the wall. attention is the server rank;
// context/spend put the largest first, unknown values last, and ties keep the
// attention order.
export function sortCards(list = [], by = 'attention') {
  const ranked = sortForAttention(list);
  if (by !== 'context' && by !== 'spend') return ranked;
  const key = (a) => { const f = usageFacts(a.usage); return by === 'context' ? f.percent : f.input; };
  return ranked
    .map((a, i) => [a, i, key(a)])
    .sort((x, y) => (x[2] === null) - (y[2] === null) || (y[2] ?? 0) - (x[2] ?? 0) || x[1] - y[1])
    .map(([a]) => a);
}

// ---------- EX1-04: clock, filter, keyboard targets ----------
// Go's zero time ("0001-01-01T00:00:00Z") parses to a valid date; it means
// "never", not two thousand years.
function startedSeconds(at, now) {
  const t = Date.parse(at);
  return Number.isFinite(t) && t > 0 ? Math.max(0, Math.round((now - t) / 1000)) : null;
}

// cardClock is the card's time line: the Agent pane's 「疑似卡住」 wording
// (stuckText/busyText, same thresholds) when it is stuck, else its 巡视
// (FT173-01) or 「运行 N」 for how long it has been working. null for the
// other states.
export function cardClock(a, now = Date.now()) {
  if (!a) return null;
  if (isStuck(a, now)) {
    const who = a.stuck?.agent || a.busy?.agent;
    return { stuck: true, text: (who ? `${who}：` : '') + (a.stuck?.suspected ? stuckText(a.stuck, now, a.busy) : busyText(a.busy, now)) };
  }
  if (a.state !== 'working') return null;
  const patrol = patrolOf(a, now);
  if (patrol) return { stuck: false, text: patrolText(patrol, now) };
  const s = startedSeconds(a.stateStartedAt, now);
  return s === null ? null : { stuck: false, text: `运行 ${elapsed(s)}` };
}

export function queryTerms(query) {
  return String(query || '').toLowerCase().split(/\s+/).filter(Boolean);
}

export function matchesTerms(fields, terms) {
  if (!terms.length) return true;
  const hay = (fields || []).filter(Boolean).join('\n').toLowerCase();
  return terms.every((t) => hay.includes(t));
}

// matchesQuery: every whitespace-separated term appears in one of the fields
// (title, workspace, context, activity), case-insensitive.
export function matchesQuery(fields, query) {
  return matchesTerms(fields, queryTerms(query));
}

// ---------- OVF-ALL: host scope, cross-host identity and aggregation ----------
// The wall reads one host by default (the page's behavior until now) and may
// be widened to every host in the directory. A run, workspace or terminal id
// is only unique inside its host: every key and every lookup below carries the
// host, and responses are accepted only from the newest request generation of
// a host still in the directory.
// A host id can never contain '/' (host-client's HOST_ID), so one slash keeps
// the composite readable, paintable into a DOM attribute and accepted by a CSS
// attribute selector; the workspace/run half may contain anything.
export const HOST_SEP = '/';
export const HOST_SCOPE_CURRENT = 'current';
export const HOST_SCOPE_ALL = 'all';
export const HOST_SCOPES = Object.freeze([
  { key: HOST_SCOPE_CURRENT, label: '当前主机' },
  { key: HOST_SCOPE_ALL, label: '全部主机' },
]);
export const HOST_CONCURRENCY = 4;
export const HOST_TIMEOUT_MS = 10000;
export const HOST_RESULT_LIMIT = 500;
export const HOST_SCOPE_KEY = 'loom.overview.hostScope';

export const sanitizeHostScope = (scope) => (scope === HOST_SCOPE_ALL ? HOST_SCOPE_ALL : HOST_SCOPE_CURRENT);

// The scope is a per-window choice like the filters: a reload of this tab
// keeps it; a new window starts on 当前主机.
export function loadOverviewHostScope(storage) {
  try { return sanitizeHostScope(storage?.getItem(HOST_SCOPE_KEY)); } catch { return HOST_SCOPE_CURRENT; }
}
export function saveOverviewHostScope(storage, scope) {
  try {
    if (sanitizeHostScope(scope) === HOST_SCOPE_ALL) storage?.setItem(HOST_SCOPE_KEY, HOST_SCOPE_ALL);
    else storage?.removeItem(HOST_SCOPE_KEY);
  } catch { /* storage off: this page keeps its own scope */ }
}

// A card's identity: the host it belongs to, then its run. Two hosts may use
// the same run id (they are separate daemons), so a bare run is never a key.
export const agentKey = (a) => `${normHostID(a?.hostID)}${HOST_SEP}${String(a?.run || '')}`;
// The project a card is drawn under: host + workspace id ('' is a real card
// without a workspace). Persisted filters use this composite text.
export const projectKey = (hostID, wsID) => `${normHostID(hostID)}${HOST_SEP}${String(wsID || '')}`;
export function splitProjectKey(key) {
  const s = String(key || '');
  const at = s.indexOf(HOST_SEP);
  return at < 0 ? null : { hostID: s.slice(0, at), wsID: s.slice(at + 1) };
}

// One host's result as the wall needs it. `status` is ok/partial (the Agent
// list arrived, a secondary read did not), offline (the directory says so) or
// error (the Agent list itself failed). Agents only exist for ok/partial.
export function mergeHostCards(results = []) {
  const hosts = [];
  const agents = [];
  for (const r of results || []) {
    if (!r || typeof r.hostID !== 'string' || !r.hostID) continue;
    const status = r.status === 'offline' || r.status === 'error' || r.status === 'partial' ? r.status : 'ok';
    const list = Array.isArray(r.agents) ? r.agents : [];
    const name = r.name || r.hostID;
    hosts.push({ hostID: r.hostID, name, status, error: r.error || '', count: list.length, truncated: Math.max(0, Number(r.truncated) || 0) });
    if (status === 'ok' || status === 'partial') {
      for (const a of list) agents.push({ ...a, hostID: r.hostID, hostName: name });
    }
  }
  return { agents, hosts };
}

// Result size cap per host: one pathological host must not make the wall
// allocate and draw an unbounded list. The caller reports the dropped count.
export function capHostCards(list = [], limit = HOST_RESULT_LIMIT) {
  const all = Array.isArray(list) ? list : [];
  const max = Number.isFinite(limit) && limit > 0 ? Math.floor(limit) : 0;
  return { agents: all.slice(0, max), dropped: Math.max(0, all.length - max) };
}

// A host response is applied only when it belongs to the newest load of its
// own host and that host is still part of this view. `hosts` is the host id
// list of the load that started the request (null means "not checked").
export function hostResultCurrent({ gen, loadGen, hostID, scope = HOST_SCOPE_CURRENT, activeHostID = '', hosts = null } = {}) {
  if (!hostID || gen !== loadGen) return false;
  if (scope !== HOST_SCOPE_ALL && normHostID(hostID) !== normHostID(activeHostID)) return false;
  return !hosts || hosts.some((id) => normHostID(id) === normHostID(hostID));
}

// mapLimit runs fn over items with at most `limit` in flight, keeping the
// items' order in the result. One host's failure is the caller's to catch, so
// it never stops the other hosts.
export async function mapLimit(items = [], limit = HOST_CONCURRENCY, fn = (x) => x) {
  const list = Array.from(items || []);
  const out = new Array(list.length);
  let next = 0;
  const workers = Math.max(1, Math.min(Math.floor(limit) || 1, list.length || 1));
  const work = async () => {
    for (;;) {
      const i = next++;
      if (i >= list.length) return;
      out[i] = await fn(list[i], i);
    }
  };
  await Promise.all(Array.from({ length: workers }, work));
  return out;
}

// ---------- OVF: project / state / MR filters ----------
// The wall can be narrowed by project (the workspace a card belongs to), by
// state and by the card's Codebase MR state, in any combination, with the text
// query on top. Every card falls in exactly one state bucket below, so the
// five counts add up to the cards whose state is known. A hand-started CLI
// whose state is still unknown belongs to no bucket and is never guessed into
// 空闲 (docs/api.md「Agent 状态」).
export const OVERVIEW_STATES = Object.freeze([
  { key: 'waiting', label: '等你回答' },
  { key: 'working', label: '运行中' },
  { key: 'done', label: '已完成' },
  { key: 'idle', label: '空闲' },
  { key: 'error', label: '出错' },
]);

// stateBucket: the card's one bucket. A done turn that ended with a question
// counts as 等你回答 (FT79-01, same as the head and the sidebar); an
// interrupted run is still 已完成; a done card loomd never saw start (zero
// stateStartedAt) is 空闲, exactly uiStatus's rule.
export function stateBucket(a) {
  if (!a) return '';
  if (a.state === 'waiting' || isNeedsYou(a)) return 'waiting';
  const st = agentDisplayStatus(a);
  if (st === 'waiting') return 'waiting';
  if (st === 'error') return 'error';
  if (st === 'working') return 'working';
  if (a.state === 'done') return st === 'idle' ? 'idle' : 'done';
  return '';
}

// MR buckets of the sidebar's MR badge (the internal adapter): an open MR is
// 草稿 when `draft`, and 「无 MR」 means a successful read found none (or the
// root is not a repository at all). Unknown — never read, a failed read, or a
// path outside every read root — is '' and matches no MR filter: absence of
// data is not 「无」 (same rule as FT103-01's 「MR 未知」).
export const MR_FILTERS = Object.freeze([
  { key: 'open', label: '进行中' },
  { key: 'draft', label: '草稿' },
  { key: 'merged', label: '已合并' },
  { key: 'closed', label: '已关闭' },
  { key: 'none', label: '无 MR' },
]);

// info is the adapter's badge for the card's root: {mr, at, error}, with
// `na: true` for a root read as not a repository.
export function mrBucket(info) {
  if (!info) return '';
  if (info.na) return 'none';
  if (!info.at || info.error) return '';
  const mr = info.mr;
  if (!mr) return 'none';
  if (mr.status === 'open') return mr.draft ? 'draft' : 'open';
  if (mr.status === 'merged' || mr.status === 'closed') return mr.status;
  return '';
}

const EMPTY = () => ({ projects: [], hosts: [], states: [], mrs: [] });
const unique = (list) => [...new Set(list)];

// sanitizeFilters keeps only known state/MR keys and host-scoped ids (the
// empty workspace is a real card without a workspace, labelled 未知工作区), so
// a stored or hand-edited value can never hide cards silently. A project from
// before the host scope (a bare workspace id, no host) is dropped: it cannot
// say which host it meant, and keeping it would hide every card.
export function sanitizeFilters(raw) {
  const states = new Set(OVERVIEW_STATES.map((x) => x.key));
  const mrs = new Set(MR_FILTERS.map((x) => x.key));
  const take = (v) => (Array.isArray(v) ? v : []);
  return {
    projects: unique(take(raw?.projects).filter((x) => typeof x === 'string' && x.includes(HOST_SEP)).map((x) => {
      const p = splitProjectKey(x);
      return projectKey(p.hostID, p.wsID);
    })),
    hosts: unique(take(raw?.hosts).filter((x) => typeof x === 'string' && x).map(normHostID)),
    states: unique(take(raw?.states).filter((x) => states.has(x))),
    mrs: unique(take(raw?.mrs).filter((x) => mrs.has(x))),
  };
}
export const hasFilters = (f) => !!(f && (f.projects?.length || f.hosts?.length || f.states?.length || f.mrs?.length));

// sessionStorage keeps the chosen filters across a reload of this tab only
// (the same window-level scope as the shell's other drafts). A closed or
// unavailable storage only loses them on reload, never the current page.
export const OVERVIEW_FILTER_KEY = 'loom.overview.filters';
export function loadOverviewFilters(storage) {
  try {
    return sanitizeFilters(JSON.parse(storage?.getItem(OVERVIEW_FILTER_KEY) || 'null'));
  } catch {
    return EMPTY();
  }
}
export function saveOverviewFilters(storage, filters) {
  const f = sanitizeFilters(filters);
  try {
    if (hasFilters(f)) storage?.setItem(OVERVIEW_FILTER_KEY, JSON.stringify(f));
    else storage?.removeItem(OVERVIEW_FILTER_KEY);
  } catch { /* storage off: this page keeps its own filters */ }
}

// Single-pass filtering and faceted counts for the Agent wall. Query terms and
// filter Sets are built once; when `query` is empty `fields(a)` is skipped, and
// cards excluded by the text query skip facet/MR evaluation completely.
export function filterAndCountCards(list, { query = '', filters, fields, mr, mrOn = true } = {}) {
  const f = sanitizeFilters(filters);
  const pSet = f.projects.length ? new Set(f.projects) : null;
  const hSet = f.hosts.length ? new Set(f.hosts) : null;
  const sSet = f.states.length ? new Set(f.states) : null;
  const mSet = mrOn !== false && f.mrs.length ? new Set(f.mrs) : null;
  const terms = queryTerms(query);
  const shown = [];
  const counts = { projects: {}, hosts: {}, states: {}, mrs: {} };
  for (const a of list || []) {
    if (terms.length && !matchesTerms(fields ? fields(a) : [], terms)) continue;
    const project = projectKey(a.hostID, a.ws);
    const host = normHostID(a.hostID);
    const state = stateBucket(a);
    const cardMr = mrOn === false ? '' : mrBucket(mr ? mr(a) : null);
    const pOk = !pSet || pSet.has(project);
    const hOk = !hSet || hSet.has(host);
    const sOk = !sSet || sSet.has(state);
    const mOk = !mSet || mSet.has(cardMr);
    if (pOk && hOk && sOk && mOk) shown.push(a);
    if (hOk && sOk && mOk) counts.projects[project] = (counts.projects[project] || 0) + 1;
    if (host && pOk && sOk && mOk) counts.hosts[host] = (counts.hosts[host] || 0) + 1;
    if (state && pOk && hOk && mOk) counts.states[state] = (counts.states[state] || 0) + 1;
    if (cardMr && pOk && hOk && sOk) counts.mrs[cardMr] = (counts.mrs[cardMr] || 0) + 1;
  }
  return { shown, counts };
}

// filterCards applies the text query and all three structured dimensions.
// `mrOn` false (no MR capability) ignores MR choices instead of hiding
// every card behind a filter the user can no longer see.
export function filterCards(list, options = {}) {
  return filterAndCountCards(list, options).shown;
}

// filterCounts is the hit count shown beside every filter item. A project's
// count keeps the selected hosts/states/MR/query but not the selected
// projects, a host's count keeps everything but the host choice, and so on —
// each chip states what clicking it would show. Unknown states and unknown
// MRs match no bucket and so appear in no count.
export function filterCounts(list, options = {}) {
  return filterAndCountCards(list, options).counts;
}

// projectOptions lists the host-scoped projects present in the list, in
// first-seen (server) order, once each. `labelOf(hostID, wsID)` names one; the
// caller may append a selected project that has no cards right now so its chip
// stays visible and switchable.
export function projectOptions(list = [], labelOf = (hostID, wsID) => wsID) {
  const seen = new Map();
  for (const a of list || []) {
    const id = projectKey(a?.hostID, a?.ws);
    if (!seen.has(id)) seen.set(id, { id, hostID: a?.hostID || '', wsID: a?.ws || '', label: labelOf(a?.hostID, a?.ws) });
  }
  return [...seen.values()];
}

// hostOptions lists the hosts present in the list (first-seen order, once
// each), for the 「主机」 facet. A selected host without cards right now is
// appended by the caller the same way as a project.
export function hostOptions(list = [], labelOf = (id) => id) {
  const seen = new Map();
  for (const a of list || []) {
    const id = normHostID(a?.hostID);
    if (!id) continue;
    if (!seen.has(id)) seen.set(id, { id, label: labelOf(id) });
  }
  return [...seen.values()];
}

// nextMatching is the index of the first card after `from` (wrapping; -1
// starts at the top) that passes `pred`, or -1 when none does. The current
// card itself is found last, so pressing again cycles.
export function nextMatching(list, from, pred) {
  const n = list.length;
  for (let step = 1; step <= n; step++) {
    const i = (((from < 0 ? -1 : from) + step) % n + n) % n;
    if (pred(list[i])) return i;
  }
  return -1;
}

// spatialTarget picks the card above/below in the drawn grid: the nearest row
// beyond the current card's edge (groups included), then the closest centre
// on x. rects are {left, top, right, bottom} in DOM order. -1 when none.
export function spatialTarget(rects, from, dir) {
  const cur = rects[from];
  if (!cur) return -1;
  const down = dir === 'down';
  const beyond = rects.map((r, i) => [r, i]).filter(([r, i]) => i !== from && (down ? r.top >= cur.bottom - 1 : r.bottom <= cur.top + 1));
  if (!beyond.length) return -1;
  const edge = down ? Math.min(...beyond.map(([r]) => r.top)) : Math.max(...beyond.map(([r]) => r.bottom));
  const row = beyond.filter(([r]) => (down ? r.top - edge : edge - r.bottom) <= 2);
  const cx = (r) => (r.left + r.right) / 2;
  row.sort((x, y) => Math.abs(cx(x[0]) - cx(cur)) - Math.abs(cx(y[0]) - cx(cur)) || x[1] - y[1]);
  return row[0][1];
}

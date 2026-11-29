// New-task flow decisions (WF-01/02/03), pure so node tests cover them.
//   WF-03: each chosen repo's base comes from POST /api/workspaces/{id}/task-base
//          (origin's default branch, fetched); a failed fetch is only replaced
//          by the local branch when the user chooses that.
//   WF-01/02: one Agent per created worktree, its first message naming the
//          sibling worktrees of the same task.
//   FT54-04: each repo picks its own CLI, a team role or 「不启动」.
import { autonomyLabel } from './autonomy.js';

import { attention, uiStatus, sinceOf } from './agentstate.js';

// One progress row of the dialog for a repo's base: {state, text}.
//   state: 'pending' | 'ok' | 'local' | 'error'
export function baseRow(r) {
  if (!r) return { state: 'pending', text: '正在获取 origin 的默认分支…' };
  if (r.useLocal) return { state: 'local', text: `用本地 ${r.local || '当前分支'} 继续` };
  if (r.error) return { state: 'error', text: `获取失败：${r.error}` };
  if (r.existing) return { state: 'ok', text: `已有分支 ${r.base}，直接检出` };
  if (r.noRemote) return { state: 'local', text: `没有 origin 远端，用本地 ${r.base}` };
  return { state: 'ok', text: `${r.base}（已获取）` };
}

// WF-FF: the one line the create toast adds for the optional safe
// fast-forward of each repository's local default branch. results is the
// task-base answer per repository path, roots the repositories the task
// actually created. '' when no repository attempted it (switch off, typed
// base, no fetch): nothing of the sort is said then.
export function fastForwardLine(results, roots, nameOf = (p) => p) {
  const seen = new Set();
  const parts = [];
  for (const root of roots) {
    const ff = results?.get?.(root)?.fastForward;
    const text = ff?.text || '';
    if (!text || seen.has(root)) continue;
    seen.add(root);
    parts.push((roots.length > 1 ? `${nameOf(root)}：` : '') + text);
  }
  return parts.join('；');
}

// The bases to create with. results: Map(path -> task-base answer, or
// {error, local, useLocal?}). A failed repo blocks creation unless the user
// chose its local branch; a repo without origin or with an existing branch
// sends no base (loomd then uses the current branch / checks the branch out).
//   → {bases: {path: base}, failed: [path]}
export function chosenBases(paths, results) {
  const bases = {};
  const failed = [];
  for (const p of paths) {
    const r = results.get(p);
    if (!r || (r.error && !r.useLocal)) { failed.push(p); continue; }
    if (r.useLocal) { if (r.local && r.local !== 'HEAD') bases[p] = r.local; continue; }
    if (r.fetched) bases[p] = r.base;
  }
  return { bases, failed };
}

// The first message of the Agent in `self`: which task it works on and where
// the other repos of the task are (read-only reference), then the request.
// No siblings and no request: no message, the Agent starts as from ＋.
export function taskAgentPrompt({ task, repos, self, text, requirement }) {
  // FT39-01: the task's requirement leads, the Agent-specific note follows.
  const request = [requirementText(requirement), (text || '').trim()].filter(Boolean).join('\n\n');
  const others = (repos || []).filter((r) => r.path !== self);
  if (!others.length) return request;
  const lines = [
    `本需求是任务「${task}」，涉及 ${repos.length} 个仓库，每个仓库一个 Agent。你负责 ${self}。`,
    '其他仓库的 worktree（只读参考，不要修改，由各自的 Agent 负责）：',
    ...others.map((r) => `- ${r.name}: ${r.path}`),
  ];
  if (request) lines.push('', '需求：', request);
  return lines.join('\n');
}

// A task's worktrees as its Agents' prompts name them: the root name
// without 「 · task」 (the server's naming), else the directory name.
export function taskWorktrees(ws, task, roots) {
  const nameOf = (p) => { const r = ws?.roots?.find((x) => x.path === p); return r?.name ? r.name.replace(` · ${r.worktree || task}`, '') : p.split('/').filter(Boolean).pop() || p; };
  return roots.map((p) => ({ name: nameOf(p), path: p }));
}

// FT117-01: an Agent started later in a task (＋ menu, quick command) is told
// what the task's own Agents were: taskAgentPrompt for the worktree holding
// `cwd` (FT118-04: an Agent's directory may have moved inside it). null when
// cwd is in no task's worktree or there is nothing to tell (one repo, no
// requirement). sub says what is attached, for the menu row.
export function taskBrief(ws, cwd) {
  const inside = (root) => !!cwd && (cwd === root || cwd.startsWith(root.endsWith('/') ? root : root + '/'));
  let task = null, self = '';
  for (const t of ws?.tasks || []) for (const r of t.roots || []) if (inside(r) && r.length > self.length) { task = t; self = r; }
  if (!task) return null;
  const args = { task: task.name, repos: taskWorktrees(ws, task.name, task.roots), self, requirement: task.requirement || null };
  const body = taskAgentPrompt({ ...args, text: '' });
  if (!body) return null;
  const others = args.repos.length - 1;
  const sub = [requirementText(args.requirement) ? '需求' : '', others > 0 ? `另外 ${others} 个仓库的路径` : ''].filter(Boolean).join(' + ');
  return { args, body, sub };
}
// Alone, the brief is background: the Agent waits for the user's ask. With a
// quick command's own prompt, that prompt is the ask.
export const BRIEF_WAIT = '这是任务背景，等用户给出具体要做的事。';
export function briefPrompt(brief, text = '') {
  if (!brief) return text;
  return text.trim() ? taskAgentPrompt({ ...brief.args, text }) : `${brief.body}\n\n${BRIEF_WAIT}`;
}

// Launch order with a stagger, so N CLIs do not start in the same instant.
export const AGENT_STAGGER_MS = 300;

// ---------- FT54-04 a CLI per repo ----------

// A row's value is a profile name, a team role or 「不启动」. Profile names
// cannot hold control characters (providers/profiles.go), so these never
// collide with one.
export const ROLE_PICK = '\u0001role:';
export const SKIP_PICK = '\u0001skip';

// The dialog's CLI rows in picker order, [{path, value, touched}]: a row the
// user never changed follows the first. → {profiles: {path: profile}} for the
// repos that start an Agent, or {error}. roles: GET /api/roles entries.
export function launchProfiles(rows, roles = []) {
  const profiles = {};
  for (const r of rows) {
    const value = r.touched ? r.value : rows[0].value;
    if (value === SKIP_PICK) continue;
    if (!value) return { error: '选择要启动的 Agent CLI' };
    if (value.startsWith(ROLE_PICK)) {
      const name = value.slice(ROLE_PICK.length);
      const role = roles.find((x) => x.name === name);
      if (!role) return { error: `角色 ${name} 不在团队角色表里` };
      profiles[r.path] = role.cli;
    } else profiles[r.path] = value;
  }
  return Object.keys(profiles).length ? { profiles } : { error: '所有仓库都选了「不启动」；不需要 Agent 就取消勾选' };
}

// A team role as a row option. An Agent started here has no permission level
// of its own (POST /api/agents runs it fully autonomous), so a role with a
// lower level cannot be picked rather than run with more than it allows.
export function roleOption(role) {
  const lower = role.autonomy && role.autonomy !== 'full';
  const title = lower ? `角色 ${role.name} 是「${autonomyLabel(role.autonomy)}」，这里启动的 Agent 只能完全自主，不能按角色的权限档启动`
    : !role.available ? `角色 ${role.name} 的 CLI ${role.cli} 不可用` : '';
  return { value: ROLE_PICK + role.name, label: `角色 ${role.name}（${role.cli}）`, disabled: !!title, title };
}

// The created task's worktrees (POST …/tasks repos, root = the checkout each
// came from) and the Agents to start: a left-out repo is still named to the
// others as a sibling worktree.
export function taskLaunches(repos, profiles) {
  const all = repos.map((x) => ({ name: x.name, path: x.path }));
  const starts = repos.filter((x) => profiles[x.root]).map((x) => ({ name: x.name, path: x.path, profile: profiles[x.root] }));
  return { all, starts };
}

// ---------- FT39-01 the task's requirement ----------

const URL_RE = /https?:\/\/[^\s<>"'）】」]+/;

// parseRequirement turns the dialog's one field into {text, url}: a lone
// link is just the url; text keeps its words and its first link is the url.
// Empty input is null (no requirement).
export function parseRequirement(raw) {
  const s = String(raw || '').trim();
  if (!s) return null;
  if (/^https?:\/\/\S+$/.test(s)) return { url: s };
  const m = s.match(URL_RE);
  return m ? { text: s, url: m[0] } : { text: s };
}

// The requirement as one block for prompts and summaries.
export function requirementText(req) {
  if (!req) return '';
  const text = (req.text || '').trim();
  const url = (req.url || '').trim();
  return text.includes(url) ? text : [text, url].filter(Boolean).join('\n');
}

// One line for a hover title or a menu header, at most max characters.
export function requirementLine(req, max = 80) {
  const s = requirementText(req).replace(/\s+/g, ' ').trim();
  if (!s) return '';
  const chars = [...s];
  return chars.length > max ? chars.slice(0, max - 1).join('') + '…' : s;
}

// ---------- FT43-02 recently used values per repository ----------

// rememberValue puts value first in the list of every key (repository
// path), without duplicates, at most max per key. map is not changed.
export function rememberValue(map, keys, value, max) {
  const v = String(value || '').trim();
  const out = { ...(map && typeof map === 'object' ? map : {}) };
  if (!v) return out;
  for (const k of keys || []) {
    const list = Array.isArray(out[k]) ? out[k].filter((x) => typeof x === 'string' && x !== v) : [];
    out[k] = [v, ...list].slice(0, max);
  }
  return out;
}

// recentFor lists the values every key has, in the first key's order; no
// keys, none.
export function recentFor(map, keys) {
  const lists = (keys || []).map((k) => (Array.isArray(map?.[k]) ? map[k] : []));
  if (!lists.length) return [];
  return lists[0].filter((v) => lists.every((l) => l.includes(v)));
}

// ---------- FT39-02 task progress ----------

// The core cells of one worktree from GET …/tasks/{name}/changes.
//   need: what is still to do in words (for the summary), '' when nothing.
export function progressCells(w) {
  if (w.error) return [{ key: 'error', text: '读取失败', title: w.error, tone: 'bad', need: '' }];
  const count = `${w.count}${w.truncated ? '+' : ''}`;
  return [
    { key: 'changes', text: w.count ? `未提交 ${count}` : '已提交', tone: w.count ? 'warn' : 'ok', need: w.count ? '提交' : '' },
    { key: 'base', text: w.baseAhead < 0 ? '基线未知' : `领先基线 ${w.baseAhead}`, tone: w.baseAhead > 0 ? 'ok' : 'none', need: '', title: w.baseAhead < 0 ? '这个分支不是 Argo 建的，没有记录起点' : '' },
    w.unpushed < 0
      ? { key: 'push', text: '没有远端', tone: 'none', need: '', title: '这个仓库没有远端分支可比' }
      : { key: 'push', text: w.unpushed ? `未推送 ${w.unpushed}` : '已推送', tone: w.unpushed ? 'warn' : 'ok', need: w.unpushed ? '推送' : '' },
  ];
}

const joinNeeds = (list) => (list.length > 1 ? `${list.slice(0, -1).join('、')}和${list[list.length - 1]}` : list[0]);

// progressSummary: 「还差：b 提交；c 推送和编译」, or that nothing is left.
// A cell that could not be read (cell.unknown {what, why}) is its own
// sentence, 「a、b 的 MR 没读到（原因）」, never part of 「还差」 (FT103-01):
// an unread MR must not read as one to create.
// rows: [{name, cells:[{need, unknown?}]}]
// FT103-02: a row's Agent cell (cell.agent, its uiStatus) leads with
// 「b 的 Agent 在等你回答」; while it works the row's 「提交」 is not still to do
// but 「a 的 Agent 还在改」.
export function progressSummary(rows) {
  const agentOf = (r) => r.cells.find((c) => c.key === 'agent')?.agent;
  const parts = rows.map((r) => {
    const needs = [...new Set(r.cells.filter((c) => !c.unknown).map((c) => c.need).filter(Boolean))]
      .filter((n) => !(n === '提交' && agentOf(r) === 'working'));
    return needs.length ? `${r.name} ${joinNeeds(needs)}` : '';
  }).filter(Boolean);
  const named = (st) => rows.filter((r) => agentOf(r) === st).map((r) => r.name).join('、');
  const waiting = named('waiting'), working = named('working');
  if (rows.some((r) => r.cells.some((c) => c.key === 'error'))) parts.push('有仓库读取失败');
  const unread = new Map(); // "what\u0000why" -> names
  for (const r of rows) for (const c of r.cells) if (c.unknown) {
    const k = `${c.unknown.what}\u0000${c.unknown.why || ''}`;
    unread.set(k, [...(unread.get(k) || []), r.name]);
  }
  const notes = [...unread].map(([k, names]) => { const [what, why] = k.split('\u0000'); const w = /^[\x20-\x7e]+$/.test(what) ? ` ${what} ` : what; return `${names.join('、')} 的${w}没读到${why ? `（${why}）` : ''}`; });
  const head = parts.length ? '还差：' + parts.join('；') : '';
  const out = [waiting && `${waiting} 的 Agent 在等你回答`, head, working && `${working} 的 Agent 还在改`, ...notes].filter(Boolean);
  return out.length ? out.join('。') : '各仓库都没有剩下的事';
}

// ---------- FT144-01 what still runs in a task about to be retired ----------
// From what the page already has (no request): the Agent cards whose context
// is the task or one of its worktrees and whose terminal is still alive, and
// the other live terminals there. Waiting first, then working, then the rest.
// ctxs: Set of context keys; cards: Agent cards; terms: Map id → terminal info.
const RUN_WORDS = { waiting: '等你确认', working: '工作中' };
const RUN_ORDER = { waiting: 0, working: 1 };
export function retireRunning(ctxs, cards, terms) {
  const alive = (id) => terms.get(id)?.alive !== false;
  const agents = cards.filter((a) => ctxs.has(a.context) && a.terminal && alive(a.terminal))
    .sort((a, b) => (RUN_ORDER[a.state] ?? 2) - (RUN_ORDER[b.state] ?? 2))
    .map((a) => ({ run: a.run, terminal: a.terminal, title: a.title || a.cli || a.profile || 'Agent', state: RUN_WORDS[a.state] || '空闲', busy: a.state in RUN_WORDS }));
  const own = new Set(agents.map((a) => a.terminal));
  const shells = [...terms.values()].filter((t) => ctxs.has(t.context) && t.alive !== false && !own.has(t.id)).length;
  return { agents, busy: agents.filter((a) => a.busy).length, shells };
}

// FT103-02: the 「Agent」 cell of a 任务进度 row: the Agent working in this
// checkout (cwd at or under root, terminal alive); with several, the one that
// needs the user most (attention, as the sidebar ranks them).
// cards: Agent cards; terms: Map id → terminal info.
const AGENT_CELL = { working: 'warn', waiting: 'bad', error: 'bad', done: 'ok', interrupted: 'warn', idle: 'none' };
const AGENT_WORDS = { waiting: '等你回答', done: '完成', error: '出错', interrupted: '已中断', idle: '空闲' };
export function progressAgentCell(cards, root, terms, now = Date.now()) {
  const inRoot = (p) => p === root || (typeof p === 'string' && p.startsWith(root + '/'));
  const live = cards.filter((a) => inRoot(a.cwd) && a.terminal && terms.get(a.terminal)?.alive !== false);
  if (!live.length) return { key: 'agent', text: '没有 Agent', tone: 'none', need: '' };
  const a = live.reduce((x, y) => (attention(y, now) > attention(x, now) ? y : x));
  const st = uiStatus(a);
  const mins = sinceOf(a) ? Math.floor((now - sinceOf(a)) / 60000) : 0;
  const text = st === 'working' ? `工作中 · ${mins < 1 ? '不到 1 分钟' : `${mins} 分钟`}` : AGENT_WORDS[st];
  const title = [a.title || a.cli || 'Agent', live.length > 1 ? `这里共 ${live.length} 个 Agent` : '', '点击切到它'].filter(Boolean).join(' · ');
  return { key: 'agent', text, tone: AGENT_CELL[st], need: '', agent: st, title, run: a.run, terminal: a.terminal, context: a.context };
}

// BG251-01: which task a create the page waited for made, after a reload.
// Create refuses an existing name, so a same-named task is this request's
// only when it carries the nonce the request sent; otherwise the request
// was refused (or never got there) and the task belongs to someone else.
//   → {task} | {why: 'missing' | 'taken'}
export function claimPending(ws, e) {
  const task = (ws?.tasks || []).find((t) => t.name === e.name);
  if (!task) return { why: 'missing' };
  return e.nonce && task.nonce === e.nonce ? { task } : { why: 'taken' };
}

// FT134-02: the task worktrees that already have an Agent — a live Agent
// terminal there, or a launch loomd holds while the worktree initialises
// (FT72-02: no terminal yet, but it will start).
export function startedPaths(terms, held, roots) {
  const cwds = [...(terms || []).filter((t) => t.agent && t.alive !== false).map((t) => t.cwd), ...(Array.isArray(held) ? held : []).map((v) => v.cwd)];
  return new Set(cwds.filter((p) => roots.includes(p)));
}

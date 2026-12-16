// Contexts (docs/api.md v1.3): every item of the Orca-style sidebar tree is a
// context — a trunk repo, a task (worktrees of the same
// name across repos) or one worktree of a task. Each context owns its own
// terminal tabs and its own VS Code window. Pure module (node-testable).
import { fuzzy } from './fuzzy.js';
import { opText } from './git-op-model.js';
import { uiStatus, maxAttention, topAgent, freshSince, isUnread, isNeedsYou } from './agentstate.js';

export const rootKey = (path) => 'root:' + path;
// The switcher's most-recently-used contexts ('ws|key'), shared by ⌘K and the
// directory dialog.
export const CTX_MRU_KEY = 'loom.ctxMru';
export const taskKey = (name) => 'task:' + name;
export function parseKey(key) {
  if (typeof key !== 'string') return null;
  if (key.startsWith('root:')) return { type: 'root', path: key.slice(5) };
  if (key.startsWith('task:')) return { type: 'task', name: key.slice(5) };
  return null;
}

// Kind of a root; manual (v1/v1.1) workspaces carry no `kind`.
export const kindOf = (r) => r.kind || (r.worktree ? 'worktree' : 'repo');
const within = (p, root) => p === root || p.startsWith(root.endsWith('/') ? root : root + '/');

// Editor defaults (2026-10 feedback): a repository context opens its own
// editor; a manual folder starts terminal-only
// and ask for a directory the first time the user opens the editor.
const REPO_KINDS = new Set(['main', 'worktree', 'repo']);
const TRUNK_KINDS = new Set(['main', 'repo', 'folder']);
export function contextKind(ws, key) {
  const k = parseKey(key);
  if (!k) return null;
  if (k.type === 'task') return 'task';
  const r = ws?.roots?.find((x) => x.path === k.path);
  return r ? kindOf(r) : null;
}
// Directories the editor may show for one context. A multi-repo task offers
// its own repos; a plain folder offers every authorized workspace root so the
// user can pick a repository; a single repo context offers only that root.
export function editorRoots(ws, key) {
  if (!ws) return [];
  const kind = contextKind(ws, key);
  if (kind === 'folder') return (ws.roots || []).map((r) => r.path);
  return contextRoots(ws, key);
}
const rootOfContext = (ws, key) => {
  const k = parseKey(key);
  return k?.type === 'root' ? ws?.roots?.find((r) => r.path === k.path) || null : null;
};
// A real Git checkout (root.git from the workspace API) opens its matching
// code directory by default. An ordinary manual folder/workspace, including a
// plain parent of repositories, starts terminal-only and requires an explicit
// editor open/directory choice.
export const editorOpensByDefault = (ws, key) => {
  const kind = contextKind(ws, key);
  if (kind === 'task') return true;
  if (!REPO_KINDS.has(kind)) return false;
  return !!rootOfContext(ws, key)?.git;
};
// A task keeps its existing multi-root window: review and file links for the
// whole task rely on every task folder being present, and the bar names it
// instead of picking one repository. The workspace directory picker
// is where a multi-repo workspace chooses a concrete directory.
export const editorUsesAllRoots = (ws, key) => contextKind(ws, key) === 'task';
export function editorDefaultRoot(ws, key, preferred) {
  const kind = contextKind(ws, key);
  if (kind === 'task') return null;
  if (!REPO_KINDS.has(kind) || !rootOfContext(ws, key)?.git) return null;
  const roots = editorRoots(ws, key);
  return roots.includes(preferred) ? preferred : roots[0] || null;
}

export function contextRoots(ws, key) {
  const k = parseKey(key);
  if (!ws || !k) return [];
  const roots = Array.isArray(ws.roots) ? ws.roots : [];
  if (!roots.length) return [];
  if (k.type === 'root') return roots.some((r) => r?.path === k.path) ? [k.path] : [];
  const t = (Array.isArray(ws.tasks) ? ws.tasks : []).find((x) => x?.name === k.name);
  const taskRoots = Array.isArray(t?.roots) ? t.roots : [];
  if (!taskRoots.length) return [];
  if (taskRoots.length === 1) {
    const p = taskRoots[0];
    return roots.some((r) => r?.path === p) ? [p] : [];
  }
  const rootSet = new Set(roots.map((r) => r?.path).filter(Boolean));
  return taskRoots.filter((p) => rootSet.has(p));
}
// Prefer a live checkout of the same task when the last one went offline.
// Keep an unavailable path when all are missing so the launch reports it.
export function launchRoot(ws, key, preferred) {
  const roots = contextRoots(ws, key);
  if (roots.length < 2) return roots[0];
  const missing = new Set(ws.roots.filter(r => r.missing).map(r => r.path));
  if (roots.includes(preferred) && !missing.has(preferred)) return preferred;
  return roots.find(path => !missing.has(path)) || roots[0];
}
export const contextExists = (ws, key) => contextRoots(ws, key).length > 0;

// The editor tab an explicit file link opens in (WF-11). An existing tab that
// already has the file's repository as one of its folders keeps cross-repo
// search and navigation: the active tab first, then one of the link's own
// context, then the widest. Without one, a task link opens the task's
// multi-root editor; anything else opens the repository's own tab. A tab only
// counts when it has the file's deepest root itself, so a parent folder tab
// does not swallow a repository's links. Null when no root holds the path.
export function editorTabForPath(ws, tabs, active, ctx, path) {
  const root = contextOf(ws, path);
  if (!root) return null;
  const repo = root.slice(5);
  let rootSet = null;
  const authorized = (t) => {
    if (!rootSet) rootSet = new Set((ws.roots || []).map((r) => r.path));
    return t.roots.every((p) => rootSet.has(p));
  };
  const score = (t) => [t.id === active, t.context === ctx, t.roots.length];
  const best = (tabs || []).filter((t) => t.roots.includes(repo) && authorized(t))
    .sort((a, b) => { const x = score(a), y = score(b); return (y[0] - x[0]) || (y[1] - x[1]) || (y[2] - x[2]); })[0];
  if (best) return { context: best.context, roots: [...best.roots] };
  if (editorUsesAllRoots(ws, ctx)) {
    const roots = contextRoots(ws, ctx);
    if (roots.includes(repo)) return { context: ctx, roots };
  }
  return { context: root, roots: [repo] };
}

// The context a path belongs to: the deepest root containing it.
export function contextOf(ws, path) {
  let best = null;
  for (const r of ws?.roots || []) if (within(path, r.path) && (!best || r.path.length > best.path.length)) best = r;
  return best ? rootKey(best.path) : null;
}

// The cwd an agent's links and operations use: the cwd it reported while that
// stays inside the workspace, else the terminal's own cwd. A cwd outside the
// workspace never invents a context.
export function agentCwd(ws, cwd, terminalCwd) {
  return cwd && contextOf(ws, cwd) ? cwd : terminalCwd || null;
}

// The context an agent belongs to. Its reported cwd wins when it maps to an
// existing root; otherwise the terminal keeps its context. A task grouping is
// kept while the cwd stays inside one of that task's roots (v1.26 #9).
export function agentContext(ws, cwd, terminalCtx) {
  const byCwd = cwd ? contextOf(ws, cwd) : null;
  if (!byCwd) return terminalCtx || null;
  const k = parseKey(terminalCtx);
  if (k && k.type === 'task' && contextRoots(ws, terminalCtx).some((p) => rootKey(p) === byCwd)) return terminalCtx;
  return byCwd;
}

function rootLabel(r) {
  if (kindOf(r) === 'worktree') {
    const suffix = ' · ' + r.worktree;
    return { name: r.name?.endsWith(suffix) ? r.name.slice(0, -suffix.length) : r.repo || r.name, sub: r.worktree || '' };
  }
  return { name: r.name, sub: '' };
}

export function contextLabel(ws, key) {
  const k = parseKey(key);
  if (!ws || !k) return { name: '', sub: '' };
  if (k.type === 'task') return { name: k.name, sub: '任务' };
  const r = ws.roots.find((x) => x.path === k.path);
  if (!r) return { name: k.path.split('/').pop(), sub: '' };
  return rootLabel(r);
}

// v1.10 attention (agentstate.js): waiting > error > done unseen < 30 min >
// working > idle; contexts created in the last 60 s sit on top.
export const needsYou = (agents) => (agents || []).some(isNeedsYou); // FT79-01: a turn ending with a question too
// The status shown for a group of agents: that of the most urgent one.
export const topStatus = (agents) => uiStatus(topAgent(agents));
// Fresh first (newest on top), then attention, else the original order.
export function sortItems(items) {
  const rank = (it) => it.attention ?? (it.need ? 4 : 0);
  return items.map((it, i) => [it, i]).sort((a, b) => ((b[0].fresh || 0) - (a[0].fresh || 0)) || (rank(b[0]) - rank(a[0])) || (a[1] - b[1])).map((x) => x[0]);
}

function item(r, info) {
  const key = rootKey(r.path);
  const kind = kindOf(r);
  const g = info.git?.get(r.path) || r.git || {};
  const agents = info.agents?.get(key) || [];
  const label = rootLabel(r);
  return {
    key, kind, path: r.path, roots: [r.path], repo: r.repo || '', name: label.name, sub: label.sub, idle: r.idle || '', activity: r.activity || 0,
    branch: g.branch || '', dirty: g.dirty ?? null, op: g.op || null, agents, status: topStatus(agents), need: needsYou(agents),
    attention: maxAttention(agents, info.now), unread: agents.some((a) => isUnread(a, info.now)), fresh: freshSince(key, info.now),
    busy: !!info.busy?.has(key), external: !!r.external,
  };
}

const MORE_THRESHOLD = 8;

// A workspace's explicitly focused directories (server field). The current
// contract always returns an array; an empty one means no repository has been
// selected for requirement/editor navigation yet. It never removes directory
// authorization, terminals, Agents or already-open editor tabs.
export const focusPaths = (ws) => {
  const roots = new Set((ws?.roots || []).map((r) => r.path));
  return (Array.isArray(ws?.focus) ? ws.focus : []).filter((p) => roots.has(p));
};
// Tree filter input: a Set of the focused paths. An omitted focus is an empty
// selection, not an implicit "all directories" fallback.
export const focusFilter = (ws) => new Set(focusPaths(ws));

// A task folds into 「更早」 (D65) when every worktree of it is idle (loomd's
// root.idle: 14 days without activity, or merged and a day old) and nothing
// of it needs the user now: no Agent, no live terminal, not just created.
const isEarlier = (t) => t.children.length > 0 && t.children.every((c) => c.idle)
  && !t.agents.length && !t.busy && !t.need && !t.fresh && t.children.every((c) => !c.agents.length && !c.busy);

// Build the sidebar tree of one workspace.
//   info: {selected: Set(path), agents: Map(key -> [summary]), busy: Set(key),
//          git: Map(path -> {branch, dirty, op}), q: filter text, now: ms (tests),
//          focus: Set(path) — explicit requirement-view subset (empty = none)}
// → {main: [item], more: [item], tasks: [taskItem{children}], earlier: [taskItem]}
// A linked worktree (root.linked, D65) comes with its repository: it is shown
// when the saved root it comes with is focused. With a query, matching
// earlier tasks join `tasks` (marked earlier) so search still finds them.
export function buildTree(ws, info = {}) {
  const roots = ws?.roots || [];
  const focus = info.focus || new Set();
  const linkedOf = new Map();
  // An external worktree the user showed/adopted on the worktree page is a
  // view-only root selected on its own, so it bypasses the workspace focus
  // filter instead of waiting to be picked in 「管理关注仓库」.
  const externalPaths = new Set();
  const byPath = new Map();
  for (const r of roots) {
    byPath.set(r.path, r);
    if (r.linked) linkedOf.set(r.path, r.linked);
    if (r.external) externalPaths.add(r.path);
  }
  const inFocus = (p) => focus.has(p) || (linkedOf.has(p) && focus.has(linkedOf.get(p))) || externalPaths.has(p);
  const trunk = [];
  for (const r of roots) if (TRUNK_KINDS.has(kindOf(r)) && inFocus(r.path)) trunk.push(item(r, info));
  // manual workspaces: v1.1 worktree roots that belong to no task stay in the trunk list
  const inTask = new Set();
  for (const t of ws?.tasks || []) for (const p of t.roots) inTask.add(p);
  for (const r of roots) if (kindOf(r) === 'worktree' && !inTask.has(r.path) && inFocus(r.path)) trunk.push(item(r, info));
  const selected = info.selected || new Set();
  let main, more;
  if (trunk.length <= MORE_THRESHOLD) { main = trunk; more = []; }
  else {
    main = [];
    more = [];
    for (const it of trunk) {
      if (selected.has(it.path) || it.busy || it.need || it.fresh || it.agents.length > 0) main.push(it);
      else more.push(it);
    }
  }
  let tasks = (ws?.tasks || []).filter(t => info.includeRetired || !t.retired).map((t) => {
    const key = taskKey(t.name);
    const children = t.roots.filter((p) => byPath.has(p) && inFocus(p)).map((p) => item(byPath.get(p), info));
    // W-05: two worktrees of one repository in one task (the same name in
    // two parent directories) are told apart by the parent's name.
    const seen = new Map();
    for (const c of children) seen.set(c.name, (seen.get(c.name) || 0) + 1);
    for (const c of children) if (seen.get(c.name) > 1) c.name = `${c.name} · ${c.path.split('/').slice(-2, -1)[0] || c.path}`;
    const own = info.agents?.get(key) || [];
    const all = [...own, ...children.flatMap((c) => c.agents)];
    return {
      key, kind: 'task', name: t.name, retired: t.retired === true, requirement: t.requirement || null, sub: `${t.retired ? '已退役 · ' : ''}${children.length} 个仓库`, roots: children.map((c) => c.path), path: null,
      branch: commonBranch(children), dirty: children.some((c) => c.dirty) ? true : children.every((c) => c.dirty === false) ? false : null,
      agents: own, status: topStatus(all), need: needsYou(all), attention: maxAttention(all, info.now), unread: all.some((a) => isUnread(a, info.now)),
      fresh: Math.max(freshSince(key, info.now), ...children.map((c) => c.fresh)), busy: !!info.busy?.has(key), children: sortItems(children),
      activity: Math.max(0, ...children.map((c) => c.activity)),
    };
  }).filter((t) => t.children.length);
  // W-04: most recent activity first (loomd's reflog time); sortItems below
  // still lifts fresh and attention-needing tasks and keeps this order otherwise.
  tasks.sort((a, b) => b.activity - a.activity);
  let earlier = [];
  for (const t of tasks) if (isEarlier(t)) { t.earlier = true; earlier.push(t); }
  if (earlier.length) tasks = tasks.filter((t) => !t.earlier);
  const q = (info.q || '').trim();
  if (q) {
    const hit = (it) => !!(
      (it.name && fuzzy(q, it.name)) ||
      (it.branch && fuzzy(q, it.branch)) ||
      (it.repo && fuzzy(q, it.repo)) ||
      (it.sub && fuzzy(q, it.sub))
    );
    const matchedMain = [];
    for (const it of main) if (hit(it)) matchedMain.push(it);
    for (const it of more) if (hit(it)) matchedMain.push(it);
    const matchedTasks = [];
    for (const list of [tasks, earlier]) {
      for (const t of list) {
        if (hit(t)) { matchedTasks.push(t); continue; }
        const children = t.children.filter(hit);
        if (children.length) matchedTasks.push({ ...t, children });
      }
    }
    return { main: sortItems(matchedMain), more: [], tasks: sortItems(matchedTasks), earlier: [] };
  }
  return { main: sortItems(main), more: sortItems(more), tasks: sortItems(tasks), earlier: earlier.sort((a, b) => a.name.localeCompare(b.name)) };
}
function commonBranch(children) {
  const b = [...new Set(children.map((c) => c.branch).filter(Boolean))];
  return b.length === 1 ? b[0] : '';
}

// Contexts in visual order (for Ctrl+Cmd+] / [ and the switcher).
export function visibleOrder(tree, { moreOpen = false, collapsed = new Set() } = {}) {
  const out = [];
  out.push(...tree.main);
  if (moreOpen) out.push(...tree.more);
  for (const t of tree.tasks) { out.push(t); if (!collapsed.has(t.key)) out.push(...t.children); }
  return out;
}
// Every context of a workspace, flat (the Cmd+K switcher searches all of them).
// The second line of a directory row. A retired task says so first: its branch
// used to take the line, and 「显示已退役任务」 listed it like an active one.
// A view-only external worktree (shown/adopted on the worktree page) leads
// with 外部 so it is never mistaken for an Argo-created project directory.
export const contextDetail = (it) => {
  const base = it.retired ? ['已退役', it.branch].filter(Boolean).join(' · ')
    : it.earlier ? ['更早', it.branch || it.sub].filter(Boolean).join(' · ')
      : it.op ? [opText(it.op), it.branch].filter(Boolean).join(' · ') : it.branch || it.sub || it.path || '';
  return it.external ? ['外部', base].filter(Boolean).join(' · ') : base;
};
// earlier: also the tasks folded into 「更早」 (search, Agent lookup).
export function allContexts(tree, { earlier = false } = {}) {
  const tasks = earlier ? [...tree.tasks, ...(tree.earlier || [])] : tree.tasks;
  return [...tree.main, ...tree.more, ...tasks.flatMap((t) => [t, ...t.children])];
}
// The ⌘K switcher's rows (W-09). A task with exactly one repository is one
// row, not a task row plus its worktree row: the row carries both keys so the
// switcher can open whichever of the two the user used last.
// earlier: include tasks folded into 「更早」 (the switcher does when the user
// types a query).
export function switcherContexts(tree, { earlier = false } = {}) {
  const out = [...tree.main, ...tree.more];
  for (const t of earlier ? [...tree.tasks, ...(tree.earlier || [])] : tree.tasks) {
    if (t.children.length !== 1) { out.push(t, ...t.children); continue; }
    const c = t.children[0];
    out.push({ ...t, sub: `${t.retired ? '已退役 · ' : ''}${c.name}`, branch: t.branch || c.branch, repo: c.repo || c.name, path: c.path, keys: [t.key, c.key], single: c });
  }
  return out;
}

// Switcher order (W-09). Without a query: most recently used first, then the
// current workspace. With a query the fuzzy score leads and recent use (top
// 10, decreasing) and the current workspace add a bonus scaled to the best
// score, so a strong match still beats a weak recent one.
//   rows: [{it, ws, score}] · mru: ['ws|key', …] · wsId: current workspace
export const MRU_BONUS_TOP = 10;
export function rankSwitcher(rows, { q = '', mru = [], wsId = '' } = {}) {
  const index = new Map();
  mru.forEach((k, i) => { if (!index.has(k)) index.set(k, i); });
  const keysOf = (it) => it.keys || [it.key];
  const rank = (r) => Math.min(...keysOf(r.it).map((k) => index.get(`${r.ws.id}|${k}`) ?? 1e9));
  const cur = (r) => (r.ws.id === wsId ? 1 : 0);
  const list = rows.map((r, i) => ({ r, i, rank: rank(r) }));
  if (!q) return list.sort((a, b) => a.rank - b.rank || cur(b.r) - cur(a.r) || a.i - b.i).map((x) => x.r);
  const best = Math.max(0, ...rows.map((r) => r.score || 0));
  const bonus = (x) => ((x.rank < MRU_BONUS_TOP ? 0.5 * (MRU_BONUS_TOP - x.rank) / MRU_BONUS_TOP : 0) + 0.2 * cur(x.r)) * best;
  for (const x of list) x.final = (x.r.score || 0) + bonus(x);
  return list.sort((a, b) => b.final - a.final || a.rank - b.rank || a.i - b.i).map((x) => x.r);
}

// The key a switcher row opens: a merged single-repository task opens the
// one of its two contexts used last, else the task.
export function switcherKey(it, wsId, mru = []) {
  if (!it.keys) return it.key;
  let best = it.key, at = Infinity;
  for (const k of it.keys) {
    const i = mru.indexOf(`${wsId}|${k}`);
    if (i >= 0 && i < at) { at = i; best = k; }
  }
  return best;
}

// Fuzzy search for the switcher over name / task name / branch / repo.
export function searchContexts(list, q) {
  q = (q || '').trim();
  if (!q) return list.map((it) => ({ it, score: 0, pos: [] }));
  const out = [];
  for (const it of list) {
    const label = it.sub && it.kind === 'worktree' ? `${it.name} · ${it.sub}` : it.name;
    const fields = [[label, 3], [it.branch, 1], [it.repo, 1]];
    let best = null;
    for (const [s, w] of fields) {
      if (!s) continue;
      const m = fuzzy(q, s);
      if (m && (!best || m.score * w > best.score)) best = { score: m.score * w, pos: s === label ? m.pos : [] };
    }
    if (best) out.push({ it, ...best, label });
  }
  return out.sort((a, b) => b.score - a.score);
}

// W-02: saved directories for the 关注仓库 / 项目目录 panels. Every
// whitespace-separated term must appear (case-insensitive) in the name or
// path. Repositories come first, each followed by its saved worktrees, then
// plain folders, then directories that no longer exist (root.missing).
export function directoryRows(roots, q = '') {
  const terms = String(q).toLowerCase().split(/\s+/).filter(Boolean);
  const hit = (r) => {
    if (!terms.length) return true;
    const hay = `${r.name || ''}\n${r.path}`.toLowerCase();
    return terms.every((t) => hay.includes(t));
  };
  const repoName = new Map((roots || []).filter((r) => kindOf(r) !== 'worktree' && kindOf(r) !== 'folder').map((r) => [r.repo || r.path, r.name || '']));
  const key = (r) => {
    const k = kindOf(r);
    if (r.missing) return [3, r.name || r.path, ''];
    if (k === 'folder') return [2, r.name || r.path, ''];
    return [k === 'worktree' ? 1 : 0, repoName.get(r.repo) ?? r.name ?? '', k === 'worktree' ? r.name || r.path : ''];
  };
  return (roots || []).filter(hit).map((r) => [key(r), r]).sort(([a], [b]) =>
    ((a[0] >= 2 ? a[0] : 0) - (b[0] >= 2 ? b[0] : 0)) || a[1].localeCompare(b[1]) || a[0] - b[0] || a[2].localeCompare(b[2])).map(([, r]) => r);
}

// FT106-02: a project whose directories are all plain folders (added before
// D65, e.g. a WorkspaceKit workspace root) shows no tasks; its folders are
// where to look for repositories to offer. [] once it has any repository.
export function repoHintFolders(project) {
  const roots = project?.roots || [];
  return roots.length && roots.every((r) => kindOf(r) === 'folder') ? roots.map((r) => r.path) : [];
}
export const repoHintText = (n) => `这个目录里有 ${n} 个仓库，加入后任务和工作树才会出现`;

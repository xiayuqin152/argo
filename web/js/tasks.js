// Multi-repo tasks (docs/api.md v1.10 「多仓库任务」): one name, one worktree
// per chosen repo, created in one go by loomd (all or nothing).
//   POST   /api/workspaces/{id}/tasks {name, repos:[path], base?, bases?:{path: base}} → {name, repos:[{repo, root, path, branch, base, commit, newBranch}], workspace}
//          409 {error, suggestion} when the name is taken or was used before (retired)
//   POST   /api/workspaces/{id}/task-base {repo, branch?|task?} → {root, base, commit?, fetched, existing?, noRemote?, local}
//          502 {error, local}: origin could not be read (git's message), local is the fallback branch
//   POST   /api/workspaces/{id}/tasks/{name}/repos {repo, base?} → same shape
//   GET    /api/workspaces/{id}/tasks/{name}/changes → {name, worktrees:[{root, repo, branch, ahead, behind, count, truncated, files, error?}]}
//   DELETE /api/workspaces/{id}/tasks/{name} → {ok, workspace}: retires the Project group, retaining roots and contexts
// After a change the page gets the new workspace object and emits
// bus 'workspace-updated' {ws, ctx?}; main.js swaps it in and switches.
import { h, icon, bus, basename, cliLabel, store } from './util.js';
import { apiFor, ApiError } from './api.js';
import { activeHostID } from './host-client.js';
import { storageSlot } from './host-storage.js';
import { app, focusRef, stillFocused, hostFocused, isFocusedWs, refreshProjectViews } from './state.js';
import { modal, toast, toastError } from './ui.js';
import { showError } from './error-detail.js';
import { taskKey, rootKey, parseKey } from './contexts.js';
import { withNew } from './whats-new.js';
import { taskNameError, taskRepos, taskOfChoices, restoreNotice } from './taskrules.js';
import { markFresh } from './agentstate.js';
import { groupProfiles, lastCLI } from './clis.js';
import { cachedProfiles, refreshProfiles } from './profiles-cache.js';
import { webSearchHint } from './websearch-model.js';
import { newAgent, recentCLIs, newTerminal, endTerminal, focusTerminal } from './terminals.js';
import { register } from './commands.js';
import { hintWorktreeSetup } from './worktreesetup.js';
import { claimPending, startedPaths, retireRunning, progressAgentCell, baseRow, chosenBases, fastForwardLine, taskAgentPrompt, taskWorktrees, AGENT_STAGGER_MS, launchProfiles, taskLaunches, roleOption, SKIP_PICK, parseRequirement, requirementText, requirementLine, rememberValue, recentFor, progressCells, progressSummary } from './taskflow-model.js';
import { errorLine } from './error-model.js';
import { commonPresetNames, dirsError, parseDirs } from './sparse-model.js';

const repoName = (r) => r.name || r.repo || basename(r.path);

// FT43-02: the last 5 bases the user typed, per repository (page storage).
// Shown as buttons that fill the field; never filled in automatically, so
// an empty field keeps meaning 「origin 的默认分支」.
const RECENT_BASES = 'loom.task.recentBases';
export const RECENT_MAX = 5;
const recentBasesKey = (hostID = activeHostID()) => storageSlot(RECENT_BASES, hostID);
export const recentBasesFor = (repos, hostID = activeHostID()) => recentFor(store.get(recentBasesKey(hostID), {}), repos);
export function rememberBase(repos, value, hostID = activeHostID()) {
  const key = recentBasesKey(hostID);
  store.set(key, rememberValue(store.get(key, {}), repos, value, RECENT_MAX));
}
// recentChips renders 「最近：a · b」 for values into box (empty: hidden).
export function recentChips(box, values, pick, label = '最近：') {
  box.replaceChildren(...(values.length ? [h('span.hint', label), ...values.map((v) => h('button.btn.sm.code', { type: 'button', title: `填入 ${v}`, onclick: () => pick(v) }, v))] : []));
  box.hidden = !values.length;
}
const baseChips = (base, repos, hostID = activeHostID()) => {
  const box = h('div.recent-chips', { role: 'group', 'aria-label': '最近用过的基线', hidden: true });
  const paint = () => recentChips(box, recentBasesFor(repos(), hostID), (v) => { base.value = v; base.focus(); });
  return { box, paint };
};
const bases = (repos) => repos.map((x) => `${x.name || basename(x.root || x.path)}（${x.newBranch === false ? `已有分支 ${x.base || x.branch}，未用基线` : `基于 ${x.base || '当前分支'}`}）`).join('、');

// Every request of a task dialog goes to the host of the workspace it was opened
// for, even when the page shows another host by the time it is sent.
const wsApi = (ws) => apiFor(ws?.hostID || activeHostID());

async function applied(res, ctx, hostID = activeHostID()) {
  if (!res?.workspace?.id || !hostFocused(hostID)) return;
  try {
    await refreshProjectViews();
    if (ctx && hostFocused(hostID) && app.wsId === res.workspace.id) bus.emit('workspace-updated', { ws: app.ws, ctx });
  } catch (e) { toastError('任务已保存，刷新失败：', e); }
}
// After a create the dialog would move the user to `ctx` and start the chosen
// Agents (`start`, which only works in the current workspace: newAgent).
// FT135-01: finished in the background, it refreshes the sidebar and marks
// the rows new instead; the toast offers 「打开任务」. FT134-01: when the user
// has gone to another workspace the Agents are not started; the toast says
// how many and offers 「切过去并启动」, kept like an error (FT73-01).
async function followUp(res, { hostID, text, ctx, background, agents, start }) {
  const ws = res.workspace.id;
  const target = { hostID, wsID: ws };
  await applied(res, background ? null : ctx, hostID);
  const open = then => bus.emit('open-in-workspace', { hostID, ws, ctx, then });
  if (agents && !stillFocused(target)) {
    toast(`${text}，还有 ${agents} 个 Agent 没启动`, 'err', { action: { label: '切过去并启动', run: () => open(() => start(target, true)) } });
    return;
  }
  toast(text, '', background ? { action: { label: '打开任务', run: () => open() } } : undefined);
  if (agents) await start(target);
}
// FT134-02: a create this page waits for is noted in sessionStorage (this
// window only, cleared with it) before the request and dropped when its
// follow-up ran. A page reloaded in between finishes the ones younger than
// PENDING_FOR from the workspace list: the task is there with this request's
// nonce (BG251-01: a same-named task without it is someone else's, the
// request was refused) → the result notice and the ticked Agents not yet
// started; otherwise say there was no result. No polling.
const PENDING = 'loom.task.pendingCreates';
export const PENDING_FOR = 2 * 60 * 1000;
const pendingList = () => { try { const v = JSON.parse(sessionStorage.getItem(PENDING) || '[]'); return Array.isArray(v) ? v : []; } catch { return []; } };
const savePending = (list) => { try { if (list.length) sessionStorage.setItem(PENDING, JSON.stringify(list)); else sessionStorage.removeItem(PENDING); } catch { /* storage off: nothing to finish after a reload */ } };
const dropPending = (nonce) => savePending(pendingList().filter((x) => x.nonce !== nonce));
const recentPending = () => pendingList().filter(e => e.hostID && Date.now() - e.at < PENDING_FOR);
const notePending = (e) => savePending([...recentPending(), e]);
// The Agents a created task's launch starts (FT54-04: repos left out start none).
const agentStarts = (repos, launch) => (launch ? taskLaunches(repos.map((x) => ({ name: x.name, root: x.root, path: x.path })), launch.profiles || {}).starts : []);
async function resumePending(hostID, list) {
  const hostApi = apiFor(hostID);
  // The first workspace event can be a provisional boot snapshot from
  // before the create. Check the nonce against the host's current state.
  let workspaces;
  try { workspaces = await hostApi.workspaces(); }
  catch (err) { toastError('恢复后台任务时读取工作区失败：', err); return; }
  for (const e of list) {
    dropPending(e.nonce);
    const ws = workspaces.find((w) => w.id === e.ws);
    const { task, why } = claimPending(ws, e);
    if (why === 'missing') { toast(`「新建任务 ${e.name}」没有结果：页面在等它时重新载入了，任务列表里没有这个任务`, 'warn'); continue; }
    if (why === 'taken') { toast(`「新建任务 ${e.name}」没有结果：页面在等它时重新载入了；已有的同名任务不是这次建的（这次请求多半因重名被拒），没有在它里面启动 Agent`, 'warn'); continue; }
    const rootOf = (p) => ws.roots.find((x) => x.path === p);
    const nameOf = (p) => { const r = rootOf(p); return r?.name ? r.name.replace(` · ${r.worktree || task.name}`, '') : basename(p); };
    // root: the checkout it came from, which the per-repo CLI rows key on (FT54-04).
    const repos = task.roots.map((p) => ({ path: p, name: nameOf(p), root: rootOf(p)?.repo || '' }));
    // The old page may have started some of the Agents; read which, again
    // when 「切过去并启动」 runs later.
    let missing = 0, skip;
    if (e.launch) {
      try {
        skip = await runningPaths(hostApi, ws.id, task.roots);
        missing = agentStarts(repos, e.launch).filter((x) => !skip.has(x.path)).length;
      }
      catch (err) { toastError(`已建任务「${task.name}」，读取终端失败，没有启动 Agent：`, err); continue; }
    }
    void hintSetup(repos, hostID);
    const text = `已建任务「${task.name}」（页面重新载入前已在后台建好）${e.after ? `；「${e.after}」没有确认完成，请在任务里重做` : ''}`;
    await followUp({ workspace: ws }, { hostID, text, ctx: taskKey(task.name), background: true, agents: missing, start: (target, recheck) => launchTaskAgents(task.name, repos, e.launch, { target, skip, nonce: e.nonce, recheck }) });
  }
}
// Recover only requests inherited at load, once on their original host.
// A host switch emits an intermediate workspace event without a selection.
function recoverPending() {
  const inherited = new Map();
  const recent = recentPending();
  for (const entry of recent) {
    if (!inherited.has(entry.hostID)) inherited.set(entry.hostID, []);
    inherited.get(entry.hostID).push(entry);
  }
  if (recent.length !== pendingList().length) savePending(recent);
  if (inherited.size) {
    const offResume = bus.on('workspace', () => {
      if (!app.wsId) return;
      const hostID = activeHostID();
      const list = inherited.get(hostID);
      if (!list) return;
      inherited.delete(hostID);
      if (!inherited.size) { offResume(); clearTimeout(expire); }
      const fresh = list.filter(e => Date.now() - e.at < PENDING_FOR);
      if (fresh.length !== list.length) savePending(recentPending());
      if (fresh.length) void resumePending(hostID, fresh);
    });
    const expire = setTimeout(() => {
      offResume();
      inherited.clear();
      savePending(recentPending());
    }, PENDING_FOR);
  }
}
recoverPending();
// FT128-03: each created worktree, named like the toast above, for the setup hint.
const hintSetup = (created, hostID) => hintWorktreeSetup(created.map((x) => ({ path: x.path, name: x.name || basename(x.root || x.path) })), hostID);
function freshen(name, repos) {
  if (name) markFresh(taskKey(name));
  for (const x of repos || []) if (x.path) markFresh(rootKey(x.path));
}

// A filterable list of checkboxes (multi) or radios (single).
function repoPicker(repos, { multi, chosen = new Set(), label }) {
  const filter = h('input.text', { type: 'search', placeholder: '筛选仓库', 'aria-label': `筛选${label}`, spellcheck: 'false', dataset: { localEnter: '1' } });
  const list = h('div.repo-pick', { role: 'group', 'aria-label': label });
  const count = h('span.hint', { 'aria-live': 'polite' });
  const name = 'rp-' + Math.random().toString(36).slice(2);
  const rows = repos.map((r) => {
    const input = h('input', { type: multi ? 'checkbox' : 'radio', name, value: r.path, checked: chosen.has(r.path) ? true : undefined });
    const row = h('label.repo-row', { title: r.path }, input, icon('repo'), h('span.nm', repoName(r)), r.git?.branch ? h('span.br', r.git.branch) : null);
    input.addEventListener('change', () => paint());
    return { r, input, row };
  });
  const paint = () => {
    const q = filter.value.trim().toLowerCase();
    let shown = 0;
    for (const x of rows) {
      const hit = !q || repoName(x.r).toLowerCase().includes(q) || x.r.path.toLowerCase().includes(q);
      x.row.hidden = !hit && !x.input.checked;
      if (!x.row.hidden) shown++;
    }
    const n = rows.filter((x) => x.input.checked).length;
    count.textContent = multi ? `已选 ${n} 个仓库${q ? `，显示 ${shown} 个` : ''}` : '';
  };
  filter.addEventListener('input', paint);
  filter.addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); const vis = rows.filter((x) => !x.row.hidden); if (vis.length === 1) { vis[0].input.checked = multi ? !vis[0].input.checked : true; paint(); } } });
  list.append(...rows.map((x) => x.row));
  if (!rows.length) list.append(h('div.none', '没有可用的仓库'));
  paint();
  return { el: h('div', filter, list, count), selected: () => rows.filter((x) => x.input.checked).map((x) => x.r.path), filter };
}

// WF-03: the base of each repo when the user left it empty: origin's default
// branch, fetched first, one request per repo so the dialog shows each one's
// progress. Answers are kept across clicks of 「创建」: a retry fetches only
// what failed, and a repo switched to its local branch is not fetched again.
function baseProgress(repos, hostApi) {
  const list = h('ul.nt-fetch', { 'aria-label': '各仓库的基线', 'aria-live': 'polite', hidden: true });
  const results = new Map();
  const rows = new Map();
  const paint = (p) => {
    const row = rows.get(p);
    if (!row) return;
    const { state, text } = baseRow(results.get(p));
    row.status.className = 'nt-st' + ({ error: ' err-text', local: ' warn-text', ok: '', pending: ' muted' })[state];
    row.status.textContent = text;
    row.status.title = text;
  };
  const fetch = async (wsId, paths, query) => {
    list.hidden = false;
    list.replaceChildren(...paths.map((p) => {
      const r = repos.find((x) => x.path === p);
      const status = h('span.nt-st');
      const li = h('li', { dataset: { path: p } }, icon('repo'), h('b', r ? repoName(r) : basename(p)), status);
      rows.set(p, { li, status });
      return li;
    }));
    for (const p of [...results.keys()]) if (!paths.includes(p)) results.delete(p);
    await Promise.all(paths.map(async (p) => {
      const known = results.get(p);
      if (known && (!known.error || known.useLocal)) return paint(p);
      results.delete(p);
      paint(p);
      try { results.set(p, await hostApi.taskBase(wsId, { repo: p, ...query })); }
      catch (e) { results.set(p, { error: errorLine(e), local: e instanceof ApiError ? e.body?.local || '' : '' }); }
      paint(p);
    }));
    return chosenBases(paths, results);
  };
  // The user chose the local branch for every repo whose remote failed.
  const useLocal = (paths) => { for (const p of paths) { const r = results.get(p); if (r?.error) r.useLocal = true; paint(p); } };
  const reset = () => { results.clear(); list.hidden = true; };
  return { list, fetch, useLocal, reset, results };
}

// After a failed fetch: the explicit way on with the local branches.
function localChoice(progress, repos, failed, onChoose) {
  const names = failed.map((p) => {
    const r = repos.find((x) => x.path === p);
    return `${r ? repoName(r) : basename(p)}: ${progress.results.get(p)?.local || '当前分支'}`;
  }).join('、');
  return [h('span', { role: 'alert' }, `${failed.length} 个仓库没能获取远端（原因见上，修好后可再点一次重试）。`),
    h('button.btn.sm', { type: 'button', onclick: () => { progress.useLocal(failed); onChoose(); } }, `用本地分支继续（${names}）`)];
}

// WF-01/02: the optional 「为每个仓库启动 Agent」 fields. Profiles come from the
// cache the ＋ menu paints from (refreshed once when the box is ticked), so
// the dialog never waits for them. FT54-04: with repos {paths(), name(path)}
// (the new-task dialog) there is one CLI row per chosen repo, offering team
// roles and 「不启动」 too; the first row is #nt-cli and rows never changed by
// hand follow it. preset ({profile, leader, autonomy}, FT33-01: the ＋ menu's
// 「在新工作树里启动」) starts ticked with that CLI chosen.
function agentFields({ hostID, single = false, repos = null, preset = null }) {
  const hostApi = apiFor(hostID);
  const on = h('input', { type: 'checkbox', id: 'nt-agents', checked: !!preset });
  const prompt = h('textarea.text', { id: 'nt-prompt', rows: '3', placeholder: single ? '可选：发给这个 Agent 的需求，会附上任务其他仓库的 worktree 路径' : '可选：发给每个 Agent 的需求，会附上其他仓库的 worktree 路径', spellcheck: 'false' });
  let profiles = cachedProfiles(hostID), roles = [];
  const fill = (cli) => {
    const keep = cli.value;
    const recent = recentCLIs();
    const groups = groupProfiles((profiles || []).filter((p) => !p.hidden), recent);
    cli.replaceChildren(...groups.map((g) => h('optgroup', { label: g.header },
      g.items.map((p) => {
        const hint = webSearchHint(p, app.settings.webSearchHint);
        return h('option', { value: p.name, disabled: !p.available || undefined }, cliLabel(p.name) + (!p.available ? '（不可用）' : hint ? ' · ' + hint : ''));
      }))));
    if (!groups.length) cli.append(h('option', { value: '' }, profiles ? '没有可用的 Agent CLI' : '正在读取 Agent 列表…'));
    if (repos && roles.length) cli.append(h('optgroup', { label: '按团队角色' }, roles.map((r) => {
      const o = roleOption(r);
      return h('option', { value: o.value, disabled: o.disabled || undefined, title: o.title || undefined }, o.label + (o.disabled ? '（不可选）' : ''));
    })));
    if (repos) cli.append(h('option', { value: SKIP_PICK }, '不启动'));
    const usable = [...cli.options].filter((o) => o.value && !o.disabled).map((o) => o.value);
    // FT43-01: default to the last CLI started from any group, not the first row.
    const last = preset?.profile || lastCLI(profiles || [], recent)?.name;
    cli.value = usable.includes(keep) ? keep : usable.includes(last) ? last : usable[0] || '';
  };
  const cli = h('select.text', { id: 'nt-cli' });
  const rows = new Map(); // repos: path → {select, touched}
  const rowList = h('div.nt-cli-rows', { role: 'group', 'aria-labelledby': 'nt-cli-h' });
  const ordered = () => repos.paths().map((p) => ({ path: p, ...rows.get(p) })).filter((r) => r.select);
  // Followers show the first row's choice (launchProfiles decides the same way).
  const follow = () => {
    const [first, ...rest] = ordered();
    if (!first) return;
    for (const r of rest) if (!r.touched && [...r.select.options].some((o) => o.value === first.select.value && !o.disabled)) r.select.value = first.select.value;
  };
  const paintRows = () => {
    const paths = repos.paths();
    for (const p of [...rows.keys()]) if (!paths.includes(p)) rows.delete(p);
    const lead = ordered()[0]?.select.value;
    rowList.replaceChildren(...paths.map((p, i) => {
      let r = rows.get(p);
      if (!r) {
        const select = h('select.text', { 'aria-label': `${repos.name(p)} 的 CLI` });
        r = { select, touched: false };
        select.addEventListener('change', () => { if (ordered()[0]?.select !== select) r.touched = true; follow(); });
        fill(select);
        if (lead) select.value = lead;
        rows.set(p, r);
      }
      r.select.id = i ? '' : 'nt-cli';
      return h('div.nt-cli-row', h('label.nm', { for: i ? undefined : 'nt-cli', title: p }, icon('repo'), repos.name(p)), r.select);
    }));
    if (!paths.length) rowList.append(h('div.hint', '先选仓库'));
    follow();
  };
  const refill = () => { if (repos) { for (const r of rows.values()) fill(r.select); follow(); } else fill(cli); };
  if (repos) paintRows(); else fill(cli);
  let refreshed = false;
  const more = h('div.nt-agent-fields', { hidden: !preset },
    repos ? h('div.form-row', h('div.lbl', { id: 'nt-cli-h' }, '每个仓库的 CLI'), rowList,
      h('div.hint', '默认都跟第一行；单独改过的行不再跟着变。'))
      : h('div.form-row', h('label', { for: 'nt-cli' }, 'CLI'), cli),
    h('div.form-row', h('label', { for: 'nt-prompt' }, '给 Agent 的说明（可选）'), prompt));
  // Unchecked, the dialog makes no request it did not make before.
  const refresh = () => {
    more.hidden = !on.checked;
    if (on.checked && !refreshed) {
      refreshed = true;
      refreshProfiles(hostID).then((p) => { profiles = p; refill(); }, () => { if (!profiles) { profiles = []; refill(); } });
      if (repos) hostApi.roles().then((r) => { roles = r.roles || []; refill(); }, () => {}); // no table: no role options
    }
  };
  on.addEventListener('change', refresh);
  if (preset) refresh();
  const el = h('div.form-row', h('label.nt-check', on, single ? '同样启动一个 Agent' : '为每个仓库启动一个 Agent'), more);
  // Team mode comes only from the ＋ menu, for the CLI it was chosen with: it
  // is kept only while every Agent still starts that CLI. Its permission level
  // (FT8-03) holds for every Agent of the launch, whichever CLI: a lower
  // level never turns into full here; loomd refuses a CLI it cannot apply to.
  const keepsLead = (names) => !!preset?.leader && names.length > 0 && names.every((n) => n === preset.profile);
  const level = preset?.autonomy && preset.autonomy !== 'full' ? { autonomy: preset.autonomy } : {};
  // The budget chosen in the ＋ menu rides on the preset and is kept for
  // every Agent this dialog starts (a per-launch choice, like the level).
  const budget = preset?.budget && (preset.budget.minutes > 0 || preset.budget.tokens > 0 || preset.budget.cost > 0) ? preset.budget : null;
  const contextOptions = (lead) => lead && preset?.codexContext !== undefined ? { codexContext: preset.codexContext } : {};
  const chosen = () => {
    if (!on.checked) return null;
    if (!repos) return { profile: cli.value, text: prompt.value, leader: keepsLead([cli.value]), ...contextOptions(keepsLead([cli.value])), ...level, ...(budget ? { budget } : {}) };
    const picked = launchProfiles(ordered().map((r) => ({ path: r.path, value: r.select.value, touched: r.touched })), roles);
    return { ...picked, text: prompt.value, leader: keepsLead(Object.values(picked.profiles || {})), ...contextOptions(keepsLead(Object.values(picked.profiles || {}))), ...level, ...(budget ? { budget } : {}) };
  };
  return { el, chosen, repaint: repos ? paintRows : () => {}, focus: () => (repos ? ordered()[0]?.select : cli)?.focus() };
}

// One Agent per created worktree in the task context, staggered; each launch
// is the ＋ menu's own (a placeholder tab while the worktree initialises,
// toast). The first opens a tab, the others join it as equal columns side by
// side (WF-01) — a pending first's placeholder tab too; if the first could
// not start at all, each opens its own tab. profiles: by source repo
// (FT54-04); a repo without one starts nothing. skip: worktree paths that
// already have one (FT134-02: a reloaded page finishing). One batch per task:
// failed initialisations get one summary instead of one notice each (FT72-03).
// leader and autonomy come from the ＋ menu's 「在新工作树里启动」 (FT33-01, FT8-03).
export async function launchTaskAgents(task, repos, launch, { skip = new Set(), target = focusRef(), nonce, recheck } = {}) {
  const { profiles, text, requirement, leader = false, autonomy = 'full', budget = null, codexContext } = launch;
  const { all, starts: planned } = taskLaunches(repos.map((x) => ({ name: x.name || basename(x.root || x.path), root: x.root, path: x.path })), profiles);
  const valid = () => stillFocused(target);
  const ctx = taskKey(task);
  if (recheck) {
    const api = apiFor(target.hostID);
    try {
      const ws = (await api.workspaces()).find(w => w.id === target.wsID);
      const current = ws?.tasks?.find(t => t.name === task);
      if (!current || nonce && current.nonce !== nonce || planned.some(x => !current.roots.includes(x.path))) {
        toast(`任务「${task}」的工作树已变化，未继续启动 Agent`, 'warn');
        return [];
      }
      for (const path of await runningPaths(api, ws.id, current.roots)) skip.add(path);
    } catch (err) { toastError('检查工作树和已有 Agent 失败：', err); return []; }
  }
  const starts = planned.filter(x => !skip.has(x.path));
  if (!starts.length) return [];
  const batch = starts.length > 1 ? { task } : null;
  const paused = new Set();
  const start = async (x, tab) => {
    let accepted = false;
    const result = valid() && await newAgent(x.profile, x.path, {
      prompt: taskAgentPrompt({ task, repos: all, self: x.path, text, requirement }),
      ctx, tab, leader, autonomy, batch, budget, codexContext, valid, onAccepted: () => { accepted = true; },
    });
    if (!result && !accepted && !valid()) paused.add(x.path);
    return result;
  };
  const first = await start(starts[0], '');
  const tab = first?.pending ? 'tab-launch-' + first.pending : first?.id ? 'tab-' + first.id : '';
  const rest = await Promise.all(starts.slice(1).map((x, i) => new Promise((resolve) => setTimeout(resolve, i * AGENT_STAGGER_MS))
    .then(() => start(x, tab))));
  if (paused.size) {
    const done = new Set(planned.map(x => x.path).filter(path => !paused.has(path)));
    const resume = () => launchTaskAgents(task, repos, launch, { target, nonce, skip: done, recheck: true });
    toast(`「${task}」还有 ${paused.size} 个 Agent 没启动`, 'err', {
      action: { label: '切过去并启动', run: () => bus.emit('open-in-workspace', { hostID: target.hostID, ws: target.wsID, ctx, then: resume }) },
    });
  }
  return [first, ...rest];
}

async function runningPaths(api, ws, roots) {
  const [terminals, launches] = await Promise.all([api.terminals(ws), api.launches(ws)]);
  return startedPaths(terminals, launches, roots);
}

// WF-01: 「添加仓库…」 can start one Agent in the added worktree; its prompt
// names the task's other worktrees like the new-task dialog's do.
export function launchAddedRepoAgent(ws, task, added, { profile, text, budget = null }) {
  const roots = (ws?.tasks || []).find((t) => t.name === task)?.roots || added.map((x) => x.path);
  const all = taskWorktrees(ws, task, roots);
  const requirement = (ws?.tasks || []).find((t) => t.name === task)?.requirement || null;
  return Promise.all(added.map((x) => newAgent(profile, x.path, { prompt: taskAgentPrompt({ task, repos: all, self: x.path, text, requirement }), ctx: taskKey(task), budget })));
}

// ---------- 部分检出（2026-11） ----------
// One 「检出内容」 field shared by the new-task and add-repository dialogs:
// a full checkout (the default, unchanged behaviour), one of the selected
// repositories' common saved presets, or a temporary directory set typed
// here. Presets are per repository (managed in 「工作树初始化…」); a name
// that any selected repository lacks is not offered, so one choice always
// applies to the whole task. The daemon resolves and validates again.
const SPARSE_DIRS = '\u0000dirs';

function checkoutField(hostApi, repoPaths) {
  const select = h('select.text', { id: 'nt-checkout', 'aria-label': '检出内容' });
  const dirs = h('textarea.text.code', { id: 'nt-sparse-dirs', rows: '2', spellcheck: 'false', 'aria-label': '临时目录集',
    placeholder: 'src\ninternal/worktreesetup', text: '' });
  const dirBox = h('div', { hidden: true }, dirs, h('div.hint', '每行一个仓库相对目录；留空则完整检出。'));
  const hint = h('div.hint');
  const configs = new Map(); // repository path -> settings config ({} when unreadable)
  let seq = 0;
  const paint = () => {
    const keep = select.value;
    const names = commonPresetNames(repoPaths().map((p) => configs.get(p) || {}));
    select.replaceChildren(h('option', { value: '' }, '完整检出'),
      ...names.map((n) => h('option', { value: 'preset:' + n }, `预设：${n}`)),
      h('option', { value: SPARSE_DIRS }, '临时目录集…'));
    select.value = [...select.options].some((o) => o.value === keep) ? keep : '';
    dirBox.hidden = select.value !== SPARSE_DIRS;
    hint.textContent = names.length || !repoPaths().length ? '' : '这个仓库还没有稀疏检出预设；可以在「工作树初始化…」里添加，或直接填临时目录集。';
  };
  // Only the selected repositories are read, so a workspace with many
  // repositories costs nothing until one is picked.
  const load = async () => {
    const my = ++seq;
    const paths = repoPaths();
    const missing = paths.filter((p) => !configs.has(p));
    await Promise.all(missing.map(async (p) => {
      try { const view = await hostApi.worktreeSetup(p); configs.set(p, (view && view.config) || {}); }
      catch { configs.set(p, {}); }
    }));
    if (my === seq) paint();
  };
  select.addEventListener('change', () => { dirBox.hidden = select.value !== SPARSE_DIRS; });
  // body goes straight into the create request; error is the caller's to show.
  const chosen = () => {
    const v = select.value;
    if (v === '') return { body: {} };
    if (v.startsWith('preset:')) return { body: { sparse: { preset: v.slice('preset:'.length) } } };
    const list = parseDirs(dirs.value);
    if (!list.length) return { error: '临时目录集不能为空；不选目录请改用「完整检出」' };
    const bad = dirsError(list);
    if (bad) return { error: bad };
    return { body: { sparse: { dirs: list } } };
  };
  const el = h('div.form-row', h('label', { for: 'nt-checkout' }, '检出内容'), select, dirBox, hint);
  return { el, load, chosen, focus: () => select.focus() };
}

// FT116-01: a site entry (a task from a tracker's work item) opens this same
// dialog with `name` / `requirement` filled in and `after`: {label, run(task)},
// one more step once the task exists. If run throws, the task stays, the
// dialog says so and its button retries only that step; closing it then still
// finishes the created task (toast, switch, Agents). `agent` prefills the
// Agent fields (FT33-01: the ＋ menu's 「在新工作树里启动」 opens it for one
// repository with an automatic name and the chosen CLI).
export async function newTaskDialog(ws, { repos: pre = [], name: preName = '', requirement: preReq = '', after = null, agent: preAgent = null } = {}) {
  if (!ws) return false;
  const hostID = ws.hostID || activeHostID();
  const all = taskRepos(ws);
  const name = h('input.text.code', { id: 'nt-name', placeholder: '例如 feat-billing', spellcheck: 'false', autocomplete: 'off' });
  name.value = preName;
  const base = h('input.text.code', { id: 'nt-base', placeholder: '默认为 origin 的默认分支（创建前获取）', spellcheck: 'false', autocomplete: 'off' });
  // FT39-01: what the task is for, stored with it (not fetched from anywhere).
  const reqField = h('textarea.text', { id: 'nt-req', rows: '2', placeholder: '可选：一段文字或链接（需求文档、工作项、PRD），之后在任务右键里能看到', spellcheck: 'false' });
  reqField.value = preReq;
  const picker = repoPicker(all, { multi: true, chosen: new Set(pre), label: '仓库' });
  const checkout = checkoutField(wsApi(ws), () => picker.selected());
  const err = h('div.error-text', { role: 'alert' });
  const suggest = h('div.suggest', { hidden: true });
  const progress = baseProgress(all, wsApi(ws));
  const agents = agentFields({ hostID, repos: { paths: () => picker.selected(), name: (p) => repoName(all.find((r) => r.path === p) || { path: p }) }, preset: preAgent });
  const recentBases = baseChips(base, () => picker.selected(), hostID);
  let launch = null, created = null, nonce;
  const finish = async (btn) => {
    btn.disabled = true; btn.textContent = `正在${after.label}…`;
    try { await after.run(created); return created; }
    catch (e) {
      err.textContent = `任务「${created.name}」已创建，${after.label}失败：${errorLine(e)}。可以重试，也可以关闭后从任务继续工作。`;
      btn.disabled = false; btn.textContent = `重试${after.label}`;
      return false;
    }
  };
  // A different name or repo list decides every base again (an existing branch is per name).
  name.addEventListener('input', progress.reset);
  picker.el.addEventListener('change', progress.reset);
  picker.el.addEventListener('change', agents.repaint);
  picker.el.addEventListener('change', recentBases.paint);
  picker.el.addEventListener('change', () => { void checkout.load(); });
  recentBases.paint();
  void checkout.load();
  // The caller's own steps after a successful create; also run by onLate when
  // the user chose 「后台继续」 while it was being created (FT54-03). Once per
  // task: closing after a failed `after` step and its late retry both end here.
  let settled = false;
  const settle = async (result, { background = false } = {}) => {
    if (settled) return;
    settled = true;
    dropPending(nonce);
    if (hostFocused(hostID)) freshen(result.name, result.repos);
    const repos = result.repos || [];
    void hintSetup(repos, hostID);
    // WF-FF: one line about the local default branch, said only when a
    // repository attempted it; the create itself never waits for it.
    const ff = fastForwardLine(progress.results, repos.map((x) => x.root), (p) => repoName(all.find((r) => r.path === p) || { path: p }));
    await followUp(result, { hostID, text: `已建任务「${result.name}」：${bases(repos)}${ff ? `。${ff}` : ''}`, ctx: taskKey(result.name), background,
      agents: agentStarts(repos, launch).length, start: (target, recheck) => launchTaskAgents(result.name, repos, launch, { target, nonce, recheck }) });
  };
  let form, dlg = null;
  const result = await modal({
    title: '新建任务', draftKey: 'new-task', onLate: (r, late) => { if (r?.name) settle(r, late); }, init: (c) => { dlg = c; },
    body: form = h('div',
      h('div.form-row', h('label', { for: 'nt-name' }, '任务名'), name,
        h('div.hint', '只为选中的仓库创建同名 worktree，并加入项目共享目录；各需求工作区保留独立会话。')),
      h('div.form-row', h('label', { for: 'nt-req' }, '需求（可选）'), reqField),
      h('div.form-row', h('div.lbl', { id: 'nt-repos' }, '仓库'), picker.el),
      checkout.el,
      h('div.form-row', h('label', { for: 'nt-base' }, '基线（可选）'), base, recentBases.box,
        h('div.hint', '分支、标签或提交，填了就照用；不填时先从 origin 获取默认分支（只取这一个分支，每个仓库最多 15 秒），没有 origin 的仓库用当前分支。'),
        progress.list),
      agents.el,
      err, suggest),
    buttons: [
      { label: '取消', value: null },
      { label: '创建', primary: true, onClick: async (ctl) => {
        err.textContent = ''; suggest.hidden = true;
        if (created) return finish(ctl.box.querySelector('.btn.primary'));
        const n = name.value.trim(), b = base.value.trim(), repos = picker.selected();
        const bad = taskNameError(n);
        if (bad) { err.textContent = bad; name.focus(); return false; }
        if (!repos.length) { err.textContent = '至少选一个仓库'; picker.filter.focus(); return false; }
        if (b && (b.startsWith('-') || /\s/.test(b))) { err.textContent = '基线不合法'; base.focus(); return false; }
        const agent = agents.chosen();
        if (agent?.error) { err.textContent = agent.error; agents.focus(); return false; }
        const pick = checkout.chosen();
        if (pick.error) { err.textContent = pick.error; checkout.focus(); return false; }
        const btn = ctl.box.querySelector('.btn.primary');
        btn.disabled = true;
        ctl.what = `新建任务 ${n}`; // the status bar's name for it after 「后台继续」
        let chosen = {};
        if (!b) {
          btn.textContent = `正在获取 ${repos.length} 个仓库的远端…`;
          const got = await progress.fetch(ws.id, repos, { branch: n });
          if (got.failed.length) {
            suggest.hidden = false;
            suggest.replaceChildren(...localChoice(progress, all, got.failed, () => { suggest.hidden = true; btn.click(); }));
            suggest.scrollIntoView({ block: 'nearest' });
            btn.disabled = false; btn.textContent = '创建';
            return false;
          }
          chosen = got.bases;
        }
        btn.textContent = `正在创建 ${repos.length} 个 worktree…`;
        try {
          const requirement = parseRequirement(reqField.value);
          // getRandomValues, not randomUUID: the page may be served over plain http.
          nonce = [...crypto.getRandomValues(new Uint8Array(16))].map((b) => b.toString(16).padStart(2, '0')).join('');
          notePending({ hostID, ws: ws.id, name: n, nonce, launch: agent ? { ...agent, requirement } : null, after: after?.label || '', at: Date.now() });
          const res = await apiFor(hostID).createTask(ws.id, { name: n, repos, nonce, ...(b ? { base: b } : {}), ...(Object.keys(chosen).length ? { bases: chosen } : {}), ...(requirement ? { requirement } : {}), ...pick.body });
          launch = agent && { ...agent, requirement };
          if (b) rememberBase(repos, b, hostID);
          if (!after) return res;
          created = res;
          for (const x of form.querySelectorAll('input, textarea, select, button')) x.disabled = true;
          if (hostFocused(hostID)) bus.emit('workspace-updated', { ws: res.workspace });
          return finish(btn);
        }
        catch (e) {
          dropPending(nonce);
          showError(err, e);
          const sug = e instanceof ApiError && e.status === 409 && typeof e.body?.suggestion === 'string' ? e.body.suggestion : '';
          if (sug) { // retired or taken: offer the free name loomd suggests
            suggest.hidden = false;
            suggest.replaceChildren(h('button.btn.sm', { type: 'button', onclick: () => { name.value = sug; suggest.hidden = true; err.textContent = ''; name.focus(); } }, `改用 ${sug}`));
          }
          btn.disabled = false; btn.textContent = '创建';
          return false;
        }
      } },
    ],
  });
  // Closed once the task existed (`after` failed or still running): finish it,
  // in the background if that is how it was closed.
  if (result?.name) await settle(result);
  else if (created) await settle(created, { background: !!dlg?.background });
  return true;
}

export async function addRepoDialog(ws, task) {
  if (!ws) return false;
  const hostID = ws.hostID || activeHostID();
  const inTask = new Set((ws.tasks || []).find((t) => t.name === task)?.roots.map((p) => ws.roots.find((r) => r.path === p)?.repo).filter(Boolean));
  const free = taskRepos(ws).filter((r) => !inTask.has(r.repo));
  const picker = repoPicker(free, { multi: false, label: '要加入的仓库' });
  const checkout = checkoutField(wsApi(ws), () => picker.selected());
  const base = h('input.text.code', { id: 'ar-base', placeholder: '默认为 origin 的默认分支（添加前获取）', spellcheck: 'false', autocomplete: 'off' });
  const err = h('div.error-text', { role: 'alert' });
  const suggest = h('div.suggest', { hidden: true });
  const progress = baseProgress(free, wsApi(ws));
  const agents = agentFields({ hostID, single: true });
  const recentBases = baseChips(base, () => picker.selected(), hostID);
  let launch = null;
  picker.el.addEventListener('change', progress.reset);
  picker.el.addEventListener('change', recentBases.paint);
  picker.el.addEventListener('change', () => { void checkout.load(); });
  recentBases.paint();
  void checkout.load();
  const added = async (result, { background = false } = {}) => {
    if (hostFocused(hostID)) freshen(null, result.repos);
    const repos = result.repos || [];
    void hintSetup(repos, hostID);
    const ff = fastForwardLine(progress.results, repos.map((x) => x.root), (p) => repoName(free.find((r) => r.path === p) || { path: p }));
    await followUp(result, { hostID, text: `已把 ${bases(repos)} 加入任务「${task}」${ff ? `。${ff}` : ''}`, ctx: repos[0]?.path ? rootKey(repos[0].path) : taskKey(task), background,
      agents: launch ? repos.length : 0, start: target => stillFocused(target) && launchAddedRepoAgent(app.ws, task, repos, launch) });
  };
  const result = await modal({
    title: `给任务「${task}」添加仓库`, onLate: (r, late) => { if (r?.name) added(r, late); },
    body: h('div', h('div.form-row', h('div.lbl', '仓库'), picker.el),
      checkout.el,
      h('div.form-row', h('label', { for: 'ar-base' }, '基线（可选，任务分支已存在时直接检出）'), base, recentBases.box, progress.list), agents.el, err, suggest),
    buttons: [
      { label: '取消', value: null },
      { label: '添加', primary: true, onClick: async (ctl) => {
        err.textContent = '';
        const [repo] = picker.selected();
        if (!repo) { err.textContent = '请选择一个仓库'; picker.filter.focus(); return false; }
        const agent = agents.chosen();
        if (agent && !agent.profile) { err.textContent = '选择要启动的 Agent CLI'; agents.focus(); return false; }
        const pick = checkout.chosen();
        if (pick.error) { err.textContent = pick.error; checkout.focus(); return false; }
        let b = base.value.trim();
        const typed = b;
        const btn = ctl.box.querySelector('.btn.primary');
        btn.disabled = true;
        ctl.what = `给任务 ${task} 添加仓库`;
        if (!b) {
          btn.textContent = '正在获取远端…';
          const got = await progress.fetch(ws.id, [repo], { task });
          if (got.failed.length) {
            suggest.hidden = false;
            suggest.replaceChildren(...localChoice(progress, free, got.failed, () => { suggest.hidden = true; btn.click(); }));
            suggest.scrollIntoView({ block: 'nearest' });
            btn.disabled = false; btn.textContent = '添加';
            return false;
          }
          b = got.bases[repo] || '';
        }
        btn.textContent = '正在创建 worktree…';
        try { const res = await apiFor(hostID).addTaskRepo(ws.id, task, { repo, ...(b ? { base: b } : {}), ...pick.body }); launch = agent; if (typed) rememberBase([repo], typed, hostID); return res; }
        catch (e) { showError(err, e); btn.disabled = false; btn.textContent = '添加'; return false; }
      } },
    ],
  });
  if (result?.name) await added(result);
  return true;
}

// The read-only summary of what is not committed, then confirm.
export async function deleteTaskDialog(ws, task) {
  if (!ws) return false;
  const hostID = ws.hostID || activeHostID();
  const hostApi = apiFor(hostID);
  let ch;
  try { ch = await hostApi.taskChanges(ws.id, task); }
  catch (e) { if (hostFocused(hostID)) toastError('读取任务改动失败：', e); return false; }
  if (!hostFocused(hostID)) return false;
  const wts = ch?.worktrees || [];
  const dirty = wts.filter((w) => w.count > 0 || w.ahead > 0 || w.error);
  const list = h('ul.task-changes', { 'aria-label': '各 worktree 的未提交改动' }, wts.map((w) => h('li',
    h('div.tc-head', icon('repo'), h('b', w.name || basename(w.root)), w.branch ? h('span.br', w.branch) : null,
      h('span', { class: w.error ? 'err-text' : w.count ? 'warn-text' : 'muted' }, w.error ? `读取失败：${w.error}` : w.count ? `${w.count}${w.truncated ? '+' : ''} 个未提交改动` : '没有未提交改动'),
      w.ahead ? h('span.warn-text', `${w.ahead} 个提交未推送`) : null),
    w.files?.length ? h('ul.tc-files', w.files.slice(0, 6).map((f) => h('li', h('code', f.status || '?'), ' ', h('span', { title: f.path }, f.path.startsWith(w.root + '/') ? f.path.slice(w.root.length + 1) : f.path))),
      w.files.length > 6 || w.truncated ? h('li.muted', `…以及另外 ${Math.max(0, w.count - 6)}${w.truncated ? '+' : ''} 个`) : null) : null)));
  // FT144-01: retiring hides the task's rows, not what runs in it. Say what
  // still runs (page data, read at open), offer to look first or to end those
  // Agents; nothing is ended unless the user picks that.
  const ctxs = new Set([taskKey(task), ...((ws.tasks || []).find((t) => t.name === task)?.roots || []).map(rootKey)]);
  const focused = isFocusedWs(ws);
  const hostAgents = typeof app.agents?.bound === 'function' ? app.agents.bound(hostID) : app.agents;
  const hostAgentsByWs = typeof app.agentsByWs?.bound === 'function' ? app.agentsByWs.bound(hostID) : app.agentsByWs;
  const hostTerms = typeof app.terms?.bound === 'function' ? app.terms.bound(hostID) : app.terms;
  const cards = focused ? [...hostAgents.values()] : hostAgentsByWs.get(ws.id) || [];
  const run = retireRunning(ctxs, cards, focused ? hostTerms : new Map());
  const running = run.agents.length || run.shells ? h('div.retire-running', { role: 'note' },
    h('p', { class: run.busy ? 'warn-text' : 'muted' }, run.busy ? `还在运行：${run.agents.length} 个 Agent，其中 ${run.busy} 个在工作或等你确认。退役后它们继续运行，侧栏默认不再显示。` : '还在运行：'),
    h('ul.task-changes', { 'aria-label': '还在运行的 Agent' }, run.agents.map((a) => h('li', h('div.tc-head', icon('terminal'), h('b', a.title), h('span', { class: a.busy ? 'warn-text' : 'muted' }, a.state))))),
    run.shells ? h('p.muted', `另有 ${run.shells} 个终端。`) : null) : null;
  const ending = run.agents.length;
  const ok = await modal({
    title: `退役项目任务「${task}」？`, center: true,
    body: h('div', h('p', '退役整个项目中的任务分组。所有工作区保留目录授权、现有会话与编辑器，不删除 worktree、分支或文件。任务名保持已用，不可复用。之后可以在「显示已退役任务」里取消退役。'),
      running,
      dirty.length ? h('p.warn-text', { role: 'note' }, `${dirty.length} 个 worktree 还有未提交或未推送的内容，退役后它们仍在磁盘上。`) : h('p.muted', '所有 worktree 都没有未提交的改动。'),
      list),
    buttons: [{ label: '取消', value: false },
      ...(run.busy ? [{ label: '先去看看', value: 'look' }, { label: `先结束这 ${ending} 个 Agent 再退役`, value: 'end', danger: true }] : []),
      { label: run.busy ? '退役（保留 Agent）' : '退役任务分组', value: true, danger: true }],
  });
  if (ok === 'look') {
    if (isFocusedWs(ws)) bus.emit('want-context', taskKey(task));
    else bus.emit('open-in-workspace', { hostID, ws: ws.id, ctx: taskKey(task) });
    return true;
  }
  if (ok !== true && ok !== 'end') return true;
  if (ok === 'end') {
    const left = [];
    for (const a of run.agents) if (!(await endTerminal(a.terminal, { hostID }))) left.push(a.title);
    if (left.length) { toast(`没有退役：${left.join('、')} 没能结束`, 'err'); return true; }
  }
  try {
    const res = await hostApi.deleteTask(ws.id, task);
    const kept = ok === true && run.agents.length;
    const undo = { label: '撤销', run: () => undoRetire(ws, [task]) };
    const showRetired = {
      label: '显示已退役任务',
      run: () => bus.emit('open-in-workspace', {
        hostID,
        ws: ws.id,
        then: () => import('./sidebar.js').then((m) => m.openDirectories(app.ws, { retired: true })),
      }),
    };
    toast(kept ? `已退役项目任务「${task}」，${kept} 个 Agent 仍在运行` : `已退役项目任务「${task}」`, '',
      { action: kept ? [undo, showRetired] : undo });
    await applied(res, null, hostID);
  } catch (e) { toastError('退役任务失败：', e); }
  return true;
}

// ---------- FT39-02 任务进度 ----------
// One on-demand dialog: a row per repository, 「未提交 → 领先基线 → 未推送」
// from loomd's task changes, then the cells other modules add (复核, SCM, MR) and
// a 「还差：…」 line. Each cell opens where that work is done. Read once when
// opened, never polled, no write of its own.
//   progressExtras: fn(ws, root) → (Promise of) {key, text, tone, need, title?,
//     onClick?, unknown?: {what, why}} | null — unknown: the cell could not be
//     read; the summary says so apart from 「还差」 (FT103-01).
export const progressExtras = [];

const openCore = (cell, w, ws, hostID = ws?.hostID || activeHostID()) => {
  const key = rootKey(w.root);
  const target = { hostID, wsID: ws?.id };
  const runInWorkspace = () => {
    if (!stillFocused(target)) return null;
    if (cell.key === 'changes') return import('./review.js').then((m) => (stillFocused(target) ? m.reviewWorktree(key) : false));
    if (cell.key === 'base') return import('./review.js').then((m) => (stillFocused(target) ? m.reviewTask(key) : false));
    if (cell.key === 'push') {
      if (app.ui.ctx !== key) bus.emit('want-context', key);
      if (!stillFocused(target) || app.ui.ctx !== key) return false;
      return newTerminal(w.root);
    }
    if (cell.key === 'agent' && cell.terminal) {
      if (!focusTerminal(cell.terminal) && cell.context) bus.emit('want-context', cell.context);
      return null;
    }
    return null;
  };
  if (stillFocused(target)) return runInWorkspace();
  bus.emit('open-in-workspace', {
    hostID,
    ws: ws.id,
    ctx: cell.key === 'agent' ? (cell.context || key) : key,
    then: () => { if (stillFocused(target)) runInWorkspace(); },
  });
  return true;
};

export async function taskProgressDialog(ws, task) {
  if (!ws) return false;
  const hostID = ws.hostID || activeHostID();
  const hostApi = apiFor(hostID);
  let ch;
  try { ch = await hostApi.taskChanges(ws.id, task); }
  catch (e) { if (hostFocused(hostID)) toastError('读取任务进度失败：', e); return false; }
  if (!hostFocused(hostID)) return false;
  let ctl = null;
  // Added cells in the order work happens: check, build, then MR; unknown keys last.
  const rank = (c) => { const i = ['check', 'scm', 'mr'].indexOf(c.key); return i < 0 ? 9 : i; };
  // An extra may need one read first (FT103-01: badges never fetched yet).
  const extras = async (root) => (await Promise.all(progressExtras.map((fn) => fn(ws, root)))).filter(Boolean).sort((a, b) => rank(a) - rank(b));
  // FT103-02: first, what the checkout's Agent is doing (page data).
  const focused = isFocusedWs(ws);
  const hostAgents = typeof app.agents?.bound === 'function' ? app.agents.bound(hostID) : app.agents;
  const hostTerms = typeof app.terms?.bound === 'function' ? app.terms.bound(hostID) : app.terms;
  const cards = focused ? [...hostAgents.values()] : [];
  const rows = await Promise.all((ch?.worktrees || []).map(async (w) => ({ w, name: w.name || basename(w.root),
    cells: [...(focused ? [progressAgentCell(cards, w.root, hostTerms)] : []), ...progressCells(w), ...(await extras(w.root))] })));
  if (!hostFocused(hostID)) return false;
  const cell = (c, w) => {
    const act = c.onClick || ((['changes', 'base', 'push'].includes(c.key) && !w.error) || (c.key === 'agent' && c.terminal) ? () => openCore(c, w, ws, hostID) : null);
    const attrs = { dataset: { key: c.key, tone: c.tone || 'none' }, title: c.title || '' };
    return act ? h('button.tp-cell', { ...attrs, type: 'button', onclick: () => { ctl?.close(null, { restoreFocus: false }); act(); } }, c.text) : h('span.tp-cell', attrs, c.text);
  };
  const table = h('div.tp-rows', { role: 'list', 'aria-label': '各仓库进度' }, rows.map((r) => h('div.tp-row', { role: 'listitem' },
    h('span.tp-name', { title: r.w.root }, icon('repo'), r.name, r.w.branch ? h('small', r.w.branch) : null),
    h('span.tp-cells', ...r.cells.flatMap((c, i) => (i ? [h('span.tp-arrow', { 'aria-hidden': 'true' }, '→'), cell(c, r.w)] : [cell(c, r.w)]))))));
  await modal({
    title: `任务进度：${task}`,
    body: h('div.tp', h('p.tp-summary', { role: 'status' }, progressSummary(rows)), table,
      h('p.hint', '打开时读取一次；点格子去对应的地方处理（推送、建 MR 仍由你或 Agent 来做）。')),
    buttons: [{ label: '关闭', value: null }],
    init: (c) => { ctl = c; },
  });
  return true;
}

register('taskProgress', {
  title: '任务进度…', icon: 'layout', category: '上下文',
  enabled: () => !!currentTask(),
  run: () => taskProgressDialog(app.ws, currentTask()),
});
function currentTask() {
  const k = parseKey(app.ui.ctx);
  if (k?.type === 'task') return k.name;
  return k?.type === 'root' ? app.ws?.roots.find((r) => r.path === k.path)?.worktree || '' : '';
}

// FT39-03: retire several finished tasks at once. Each goes through the
// normal retire request; the ones that fail are listed, the rest stay
// retired. Unticked ones are left alone. BG72-01: like the single retire
// dialog, each task's worktrees are read first; one with uncommitted or
// unpushed work (or that could not be read) is marked and starts unticked.
export async function retireTasksDialog(ws, names) {
  const hostID = ws.hostID || activeHostID();
  const hostApi = apiFor(hostID);
  const changes = await Promise.all(names.map((n) => hostApi.taskChanges(ws.id, n).then((c) => ({ c }), (e) => ({ e }))));
  if (!hostFocused(hostID)) return false;
  const notes = changes.map(({ c, e }) => (e ? `读取改动失败：${errorLine(e)}` : leftoverText(c?.worktrees || [])));
  const boxes = names.map((n, i) => h('input', { type: 'checkbox', checked: !notes[i] || undefined, value: n, 'aria-label': `退役 ${n}` }));
  const ok = await modal({
    title: `退役 ${names.length} 个已全部合入的任务？`, center: true,
    body: h('div', h('p', '只隐藏任务分组：worktree、分支、会话和文件都保留，之后可以在「显示已退役任务」里取消退役。'),
      notes.some(Boolean) ? h('p.warn-text', { role: 'note' }, '标出的任务还有没提交或没推送的内容，默认不勾选。') : null,
      h('div.retire-list', boxes.map((b, i) => h('label.nt-check', b, names[i], notes[i] ? h('span.warn-text', { dataset: { leftover: '1' } }, ' · ' + notes[i]) : null)))),
    buttons: [{ label: '取消', value: false }, { label: '退役所选', value: true, danger: true }],
  });
  if (ok !== true) return false;
  const chosen = boxes.filter((b) => b.checked).map((b) => b.value);
  const failed = [], retired = [];
  let last = null;
  for (const n of chosen) {
    try { last = await hostApi.deleteTask(ws.id, n); retired.push(n); }
    catch (e) { failed.push(`${n}：${errorLine(e)}`); }
  }
  const done = retired.length;
  toast(failed.length ? `已退役 ${done} 个；${failed.length} 个失败：${failed.join('；')}` : `已退役 ${done} 个任务`, failed.length ? 'err' : '',
    done ? { action: { label: '撤销', run: () => undoRetire(ws, retired) } } : undefined);
  if (last) await applied(last, null, hostID);
  return true;
}

// FT136-02: 「撤销」 on a retire toast restores what that retire hid, each
// through the same request as 「取消退役」, and says so in one line.
async function undoRetire(ws, names) {
  const hostID = ws.hostID || activeHostID();
  const hostApi = apiFor(hostID);
  const back = [], partial = [], failed = [];
  let last = null;
  for (const n of names) {
    try {
      last = await hostApi.restoreTask(ws.id, n);
      back.push(n);
      if (last?.missing?.length) partial.push(n);
    } catch (e) { failed.push(`${n}：${e.message}`); }
  }
  const text = [names.length === 1 && back.length === 1 ? `已撤销退役「${names[0]}」` : `已恢复 ${back.length} 个`,
    partial.length ? `${partial.join('、')} 有仓库的 worktree 已不在，只恢复剩下的` : '',
    failed.length ? `${failed.length} 个没恢复：${failed.join('；')}` : ''].filter(Boolean).join('，');
  toast(text, failed.length ? 'err' : partial.length ? 'warn' : '');
  if (last) await applied(last, null, hostID);
}

// What a task still holds that is not on the remote, in words ('' = none).
function leftoverText(worktrees) {
  const dirty = worktrees.filter((w) => w.count > 0).length;
  const unpushed = worktrees.filter((w) => w.unpushed > 0 || (w.unpushed === undefined && w.ahead > 0)).length;
  const broken = worktrees.filter((w) => w.error).length;
  return [dirty && `${dirty} 个仓库有未提交改动`, unpushed && `${unpushed} 个仓库有未推送的提交`, broken && `${broken} 个仓库读取失败`].filter(Boolean).join('，');
}

// FT46-04: a retired task comes back where it was; worktrees that are gone
// are named, the rest return.
export async function restoreTask(ws, task) {
  const hostID = ws.hostID || activeHostID();
  const hostApi = apiFor(hostID);
  let res;
  try { res = await hostApi.restoreTask(ws.id, task); }
  catch (e) { toastError('取消退役失败：', e); return false; }
  const missing = res?.missing || [];
  // FT139-01: a missing worktree whose commit the confirmed prune saved can
  // be built again from that commit, at its old place.
  const { text, saved } = restoreNotice(task, missing, res?.rescued);
  const rebuild = saved.length ? { label: '从保存的提交重建', run: () => rebuildFromRescued(ws, task, saved) } : null;
  toast(text, missing.length ? 'warn' : '', rebuild ? { action: rebuild } : undefined);
  await applied(res, taskKey(task), hostID);
  return true;
}

async function rebuildFromRescued(ws, task, saved) {
  const hostID = ws.hostID || activeHostID();
  const hostApi = apiFor(hostID);
  let done = 0;
  for (const { path, r } of saved) {
    try {
      await hostApi.checkoutRescued(ws.projectId, { repo: r.repo, ref: r.ref, commit: r.commit, branch: r.worktree, path });
      done++;
    } catch (e) { toastError(`${r.repoName} 没有重建：`, e); }
  }
  if (done) {
    toast(`已从保存的提交重建 ${done} 个 worktree`);
    if (hostFocused(hostID)) {
      try {
        await refreshProjectViews();
        if (hostFocused(hostID) && app.wsId === ws.id) bus.emit('workspace-updated', { ws: app.ws, ctx: taskKey(task) });
      } catch { /* the next frame reads again */ }
    }
  }
}

// FT39-01: the requirement in the task's menu — its first line, the link
// (opened like any link: Argo's browser or the system one by the user's
// routing) and an edit dialog that can also clear it.
// FT116-01: a task with none stored shows the first requirementSources
// answer instead, read-only: it is not written back, 「填写需求…」 stays.
//   requirementSources: fn(ws, task) → {text?, url?} | null
export const requirementSources = [];
function requirementItems(ws, it) {
  const req = (ws.tasks || []).find((t) => t.name === it.name)?.requirement || null;
  const shown = req || requirementSources.map((fn) => fn(ws, it.name)).find(Boolean) || null;
  const items = [];
  if (shown) items.push({ header: '需求：' + requirementLine(shown, 60), title: requirementText(shown) });
  if (shown?.url) items.push({ label: '打开需求链接', icon: 'link', title: shown.url, onClick: () => bus.emit('open-url', { url: shown.url, force: 'primary', ctx: it.key, hostID: ws.hostID || activeHostID() }) });
  items.push({ label: req ? '编辑需求…' : '填写需求…', icon: 'edit', onClick: () => editRequirementDialog(ws, it.name, req) });
  return items;
}

export async function editRequirementDialog(ws, task, req) {
  const hostID = ws.hostID || activeHostID();
  const hostApi = apiFor(hostID);
  const field = h('textarea.text', { id: 'tr-req', rows: '4', spellcheck: 'false', placeholder: '一段文字或链接；清空后保存即删除' });
  field.value = requirementText(req);
  const err = h('div.error-text', { role: 'alert' });
  // After a save; also onLate when the user chose 「后台继续」 (FT54-03).
  const saved = async (res) => {
    if (!res?.workspace) return false;
    toast(parseRequirement(field.value) ? `已保存任务「${task}」的需求` : `已清除任务「${task}」的需求`);
    await applied(res, null, hostID);
    return true;
  };
  const res = await modal({
    title: `任务「${task}」的需求`, draftKey: `task-requirement:${task}`, onLate: saved,
    body: h('div', h('div.form-row', h('label', { for: 'tr-req' }, '需求'), field), err),
    init: () => setTimeout(() => field.focus(), 0),
    buttons: [
      { label: '取消', value: null },
      { label: '保存', primary: true, onClick: async () => {
        try { return await hostApi.setTaskRequirement(ws.id, task, parseRequirement(field.value) || {}); }
        catch (e) { showError(err, e); return false; }
      } },
    ],
  });
  return saved(res);
}

// 「归入任务…」 (FT105-01): put one worktree into another task; only the
// grouping changes, never a directory or a branch.
async function taskOfDialog(ws, path) {
  const hostID = ws.hostID || activeHostID();
  const hostApi = apiFor(hostID);
  const c = taskOfChoices(ws, path);
  if (!c?.targets.length) { toast('没有可以归入的其它任务', 'warn'); return; }
  const select = h('select.text', { id: 'task-of-target', 'aria-label': '归入的任务' }, c.targets.map((n) => h('option', { value: n }, n)));
  const err = h('div.error-text', { role: 'alert' });
  const res = await modal({
    title: '归入任务', center: true,
    body: h('div', h('p', h('code', path)), h('p.hint', '只改变任务分组：目录和分支都不变，之后可以「移出任务」。'),
      h('div.form-row', h('label', { for: 'task-of-target' }, '任务'), select), err),
    buttons: [{ label: '取消', value: null }, { label: '归入', primary: true, onClick: async () => {
      try { return await hostApi.setTaskOf(ws.id, { path, task: select.value }); } catch (e) { showError(err, e); return false; }
    } }],
  });
  if (res?.workspace) { toast(`已归入任务「${select.value}」`); await applied(res, taskKey(select.value), hostID); }
}
async function taskOfMoveOut(ws, path, task) {
  const hostID = ws.hostID || activeHostID();
  const hostApi = apiFor(hostID);
  try {
    const res = await hostApi.setTaskOf(ws.id, { path, task });
    toast('已移出任务');
    await applied(res, rootKey(path), hostID);
  } catch (e) { toastError('移出任务失败：', e); }
}

// sidebar context menu entries
function taskOfItems(ws, path) {
  const c = taskOfChoices(ws, path);
  if (!c) return [];
  const items = [];
  if (c.targets.length) items.push({ label: '归入任务…', icon: 'task', onClick: () => taskOfDialog(ws, path) });
  if (c.moveOut !== null) items.push({ label: '移出任务', icon: 'back', onClick: () => taskOfMoveOut(ws, path, c.moveOut) });
  return items;
}

export function taskMenuItems(ws, it) {
  if (it.kind === 'worktree') {
    const items = taskOfItems(ws, it.path);
    return items.length ? ['-', ...items] : [];
  }
  // A single-repository task is one row (W-04): its worktree's grouping
  // items come with the task's own.
  if (it.kind === 'task' && it.single) return [...taskMenuItems(ws, { ...it, single: null }), ...taskOfItems(ws, it.single.path)];
  if (it.kind === 'task' && it.retired) return ['-', ...requirementItems(ws, it), { label: '取消退役', icon: 'back', onClick: () => restoreTask(ws, it.name) }];
  if (it.kind === 'task' && !it.retired) return ['-', { label: '任务进度…', icon: 'layout', onClick: () => taskProgressDialog(ws, it.name) }, ...requirementItems(ws, it), withNew('cmd:taskAddRepo', { label: '添加仓库到任务…', icon: 'folderPlus', onClick: () => addRepoDialog(ws, it.name) }),
    withNew('cmd:retireTask', { label: '退役任务…', icon: 'trash', danger: true, onClick: () => deleteTaskDialog(ws, it.name) })];
  if ((it.kind === 'main' || it.kind === 'repo') && taskRepos(ws).some((r) => r.path === it.path)) return ['-', { label: '用这个仓库新建任务…', icon: 'branch', onClick: () => newTaskDialog(ws, { repos: [it.path] }) }];
  return [];
}
export const workspaceTaskItems = (w) => (taskRepos(w).length ? [{ label: '新建任务…', icon: 'branch', onClick: () => newTaskDialog(w) }] : []);
export const canCreateTask = () => taskRepos(app.ws).length > 0;

// The same two task actions from the command palette, for the selected task
// (or a worktree of it, as currentTask resolves), unless it is retired.
const liveTask = () => {
  const name = currentTask();
  const t = name ? (app.ws?.tasks || []).find((x) => x.name === name) : null;
  return t && !t.retired ? t.name : null;
};
register('taskAddRepo', { title: '添加仓库到任务…', icon: 'folderPlus', category: '任务', enabled: () => !!liveTask(), run: () => addRepoDialog(app.ws, liveTask()) });
register('retireTask', { title: '退役任务…', icon: 'trash', category: '任务', enabled: () => !!liveTask(), run: () => deleteTaskDialog(app.ws, liveTask()) });

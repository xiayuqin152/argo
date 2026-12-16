// Review & comments, web side (docs/api.md v1.9, v1.11, v1.12). The review
// itself (branch compare view, comments, MR) lives in the loom-bridge VS Code
// extension; the page only provides the entries and the glue:
//   - sidebar context menu 「审阅未提交改动」/「对比分支…」, the agent
//     pane-head's 「改动」, the agent drawer's 「审阅改动」 and palette commands:
//     switch to that context's VS Code, then bridge {type:"review", …} to it
//     (queued until its visible window is online);
//   - the 「问 Agent」 target picker the extension asks for (bridge pickAgent →
//     pickedAgent) and writing a note into the chosen agent terminal (sendNote).
// Message and data formats: review-format.js and web/docs/review.md.
// MR (v1.11) is site-specific: its 「打开 MR…」 entry lives in the optional
// site module (docs/api.md v1.16), which calls openReview(ctx, {mode:"mr", mr}).
import { h, icon, bus, cliLabel, store, asset, ensureStylesheet, stamp } from './util.js';
import { api, apiFor } from './api.js';
import { app, focusRef, stillFocused } from './state.js';
import { refreshProfiles as loadProfiles } from './profiles-cache.js';
import { storageSlot } from './host-storage.js';
import { noRepoToast } from './repo-hint.js';
import { register, run as runCommand, get as getCommand, commandSource } from './commands.js';
import { modal, toast, toastError, confirmDialog } from './ui.js';
import { showError } from './error-detail.js';
import { sendToCode, onBridge, sendBridge } from './vsbridge.js';
import { editorTab, prepareReview } from './vscode.js';
import { hasCap, CAP } from './caps.js';
import { extendSidebar } from './sidebar.js';
import { drawerExtras, drawerSections, endedExtras, effectiveCwd, contextOfRun } from './agents.js';
import { contextTerminals, focusTerminal, statusText, paneChips, allPanes } from './terminals.js';
import { deliverableAgents, targetKey } from './manual-agents.js';
import { sinceOf } from './agentstate.js';
import { deliver, draftInsert } from './delivery.js'; // v1.22 #6: terminal delivery and unsent composer drafts
import { contextRoots, contextLabel, contextOf, contextExists, parseKey, editorRoots } from './contexts.js';
import * as F from './review-format.js';

const enc = encodeURIComponent;
const rootOf = (path) => app.ws?.roots.find((r) => r.path === path) || null;
// git roots of a context (plain folders have git: null and are not reviewable)
const isGitRoot = (p) => !!rootOf(p)?.git;
const gitRoots = (ctx) => contextRoots(app.ws, ctx).filter(isGitRoot);
// RP-N: how a comment's repository is matched to Agents: its other names
// (loomd sends the symlinked workspace-root forms) and every git root of the
// workspace, so an Agent in a nested repository is not the outer one's.
const repoScope = (m) => ({
  aliases: Array.isArray(m.repoAliases) ? m.repoAliases.filter((p) => typeof p === 'string') : [],
  gitRoots: (app.ws?.roots || []).filter((r) => r.git).map((r) => r.path),
});
const rootName = (p) => { const r = rootOf(p); const l = contextLabel(app.ws, 'root:' + p); return r?.kind === 'worktree' ? `${l.name} · ${l.sub}` : l.name || p; };
const canReview = () => hasCap(CAP.editor) && !!app.ui.ctx && gitRoots(app.ui.ctx).length > 0;
const repoLabel = (p) => (p ? rootName(p) : '全部仓库');
// What the right-hand review bar names: explicit repo and comparison scope.
function reviewScope(fields) {
  const repo = repoLabel(fields.repo);
  switch (fields.mode) {
    case 'agent': return `Agent 改动 · ${repo} · 开始工作时的提交 → 当前工作区（含命令改动）`;
    case 'worktree': return `未提交改动 · ${repo} · HEAD → 工作区`;
    case 'branch': return `相对 ${fields.base || fields.baseLabel || (fields.taskBase ? '任务创建时的基线' : '默认基准')} · 当前分支 · ${repo}`;
    case 'refs': return `引用对比 · ${repo} · ${fields.base || '基准'} ↔ ${fields.head || 'HEAD'}`;
    case 'mr': return `MR 审阅 · ${repo}`;
    default: return `审阅 · ${repo}`;
  }
}

// ---------- entries → bridge {type:"review"} ----------
export async function openReview(ctx, fields) {
  ensureStylesheet('review', asset('/css/review.css'));
  if (!hasCap(CAP.editor)) return false;
  if (!ctx || !contextExists(app.ws, ctx)) { toast('先在左侧选一个仓库或任务', 'warn'); return false; }
  let msg;
  try { msg = F.reviewMessage({ context: ctx, ...fields }); } catch (e) { toastError('', e, { kind: 'warn' }); return false; }
  const scope = { ctx, repo: fields.repo || '', label: reviewScope(fields),
    tooltip: '共享工作区的未提交改动可能包含其他人的修改；Agent 范围是它开始工作时的提交到当前工作区：它编辑记录里的文件，加上它工作时段内用命令改动的文件（按修改时间推断，标「命令」）。' };
  if (ctx !== app.ui.ctx) bus.emit('want-context', ctx);
  try {
    const tab = await prepareReview(ctx, fields.repo, scope);
    bus.emit('review-open', scope);
    return sendToCode({ ...msg, context: tab.context }, (ok) => {
      if (!ok) toast('审阅没有送达：编辑器已关闭或切换，请在原工作区重试', 'warn');
    });
  } catch (e) { toastError('打开审阅失败：', e); return false; }
}
// a single-root context reviews that root; a task reviews all of its repos (repo omitted)
export const repoOf = (ctx) => { const r = gitRoots(ctx); return r.length === 1 ? r[0] : undefined; };
export const reviewWorktree = (ctx) => openReview(ctx, { mode: 'worktree', repo: repoOf(ctx) });
// WF-10: a task (or one of its worktrees) records the commit each branch
// started from; loomd compares against it when no base is given, and falls
// back to the default branch for branches it did not create.
const isTaskCtx = (ctx) => { const k = parseKey(ctx); return k?.type === 'task' || (k?.type === 'root' && rootOf(k.path)?.kind === 'worktree'); };
export const reviewTask = (ctx) => openReview(ctx, { mode: 'branch', repo: repoOf(ctx), taskBase: true });

// A workspace Agent has no implicit repository: an already chosen
// editor directory is reused, otherwise the user picks one from the actual
// git roots. The first root is never chosen silently.
function cwdRepo(cwd) {
  const byCwd = cwd ? parseKey(contextOf(app.ws, cwd)) : null;
  return byCwd?.type === 'root' && isGitRoot(byCwd.path) ? byCwd.path : null;
}
function agentRepo(ctx, cwd) {
  const own = cwdRepo(cwd);
  if (own) return own;
  const chosen = editorTab()?.roots.length === 1 ? editorTab().roots[0] : null;
  if (isGitRoot(chosen)) return chosen;
  const ctxRoots = gitRoots(ctx);
  return ctxRoots.length === 1 ? ctxRoots[0] : null;
}
// FT174-01: the repositories the Agent worked in (its edit records and its
// commits), most changed files first; null when loomd cannot say.
async function touchedRepos(run) {
  try { return (await api.reviewAgentRepos(app.wsId, run))?.repos || []; } catch { return null; }
}
async function chooseTouchedRepo(list) {
  ensureStylesheet('review', asset('/css/review.css'));
  const sel = h('select.text', { id: 'rv-agent-repo', 'aria-label': '审阅仓库' },
    list.map((r, i) => h('option', { value: r.repo, selected: i === 0 ? true : undefined }, F.agentRepoLabel(r))));
  const picked = await modal({
    title: '选择要审阅的仓库',
    body: h('div.rv-form',
      h('p.hint', `这个 Agent 改过 ${list.length} 个仓库，按改动的文件数排列。`),
      h('div.form-row', h('label', { for: 'rv-agent-repo' }, '仓库'), sel)),
    buttons: [
      { label: '取消', value: null },
      { label: '打开审阅', primary: true, onClick: () => sel.value },
    ],
  });
  return picked || null;
}
async function chooseReviewRepo(ctx) {
  ensureStylesheet('review', asset('/css/review.css'));
  const candidates = (editorRoots(app.ws, ctx) || []).filter(isGitRoot);
  if (!candidates.length) { toast('这个上下文没有 Git 仓库可以审阅', 'warn'); return null; }
  const sel = h('select.text', { id: 'rv-agent-repo', 'aria-label': '审阅仓库' },
    h('option', { value: '' }, candidates.length > 1 ? '选择 Git 仓库…' : '选择这个 Git 仓库'),
    candidates.map((p) => h('option', { value: p }, rootName(p))));
  const err = h('div.error-text', { role: 'alert' });
  const picked = await modal({
    title: '选择要审阅的仓库',
    body: h('div.rv-form',
      h('p.hint', '工作区级 Agent 没有唯一的仓库。请选择它要审阅的 Git 根目录；不会使用工作区容器目录。'),
      h('div.form-row', h('label', { for: 'rv-agent-repo' }, '仓库'), sel), err),
    buttons: [
      { label: '取消', value: null },
      { label: '打开审阅', primary: true, onClick: () => {
        if (!sel.value || !candidates.includes(sel.value)) { err.textContent = '请选择一个 Git 仓库'; sel.focus(); return false; }
        return sel.value;
      } },
    ],
  });
  return picked || null;
}
// opts {repo, filter, note} (FT71-03) pick the repository and open the
// view filtered, on one comment.
export async function reviewAgent(run, ctx = contextOfRun(run) || app.ui.ctx, opts = {}) {
  if (!hasCap(CAP.editor)) return false;
  if (!ctx || !contextExists(app.ws, ctx)) { toast('先在左侧选一个仓库或任务', 'warn'); return false; }
  const origin = focusRef(), ui = app.ui, context = ui.ctx;
  const current = () => stillFocused(origin) && app.ui === ui && app.ui.ctx === context;
  // RV-10: an Agent whose terminal is gone keeps its records, and loomd
  // computes its changes from them; only its cwd is no longer known here.
  const a = app.agents.get(run);
  const cwd = a ? effectiveCwd(a) : null;
  let repo = opts.repo || cwdRepo(cwd);
  if (!repo) {
    // FT174-01: an Agent working at a workspace root reaches repositories
    // by path; those it worked in are the candidates, whether or not they
    // are editor directories of the project (loomd checks they are inside).
    const list = await touchedRepos(run);
    if (!current()) { toast('工作区或上下文已切换，请重新打开审阅', 'warn'); return false; }
    if (list?.length === 1) repo = list[0].repo;
    else if (list?.length > 1) {
      repo = await chooseTouchedRepo(list);
      if (!repo) return false;
    }
  }
  if (!current()) { toast('工作区或上下文已切换，请重新打开审阅', 'warn'); return false; }
  if (!repo) repo = agentRepo(ctx, cwd);
  if (!repo) {
    repo = await chooseReviewRepo(ctx);
    if (!repo) return false;
  }
  if (!current()) { toast('工作区或上下文已切换，请重新打开审阅', 'warn'); return false; }
  // Keep the terminal/session context; only the right editor moves to the
  // Agent's repository so the review window has the actual Git folder.
  return openReview(ctx, { mode: 'agent', run, repo, filter: opts.filter, note: opts.note });
}
function agentOfContext(ctx, ended = false) {
  const t = ctx ? contextTerminals(ctx).find((x) => x.agent && (ended || x.alive !== false)) : null;
  return t ? reviewTargets().find((a) => a.terminal === t.id) || null : null;
}
// A hand-started CLI has a terminal target, never an Argo run. Keep that
// identity through the picker and the existing guarded delivery path.
export function reviewTargets() {
  return deliverableAgents(app.terms, app.agents.values(), app.wsId);
}
const reviewTargetCwd = (a) => a.run ? effectiveCwd(a) : a.cwd;
const reviewTargetContext = (a) => a.run ? contextOfRun(a.run) : a.context || contextOf(app.ws, a.cwd);

// Pane-head 「改动」 is an explicit bus event: it keeps the current session
// context and only moves the shared right-side editor into review.
bus.on('agent-review', ({ run } = {}) => {
  if (typeof run === 'string' && run) reviewAgent(run, app.ui.ctx);
});
bus.on('commit-review', ({ ctx, repo, base, head, dir, commit } = {}) => {
  // FT87-01: a commit of the drawer's 提交 list, refs mode against its parent,
  // in the run's checkout.
  if (ctx && typeof repo === 'string' && repo && !commit) {
    openReview(ctx, { mode: 'refs', repo, base, head });
    return;
  }
  // 「审阅这个提交」 from a commit link (FT80-01) or rescued worktree: refs mode
  // <sha>^ → <sha> in the context's git root holding dir, or commit.repo (FT175-01).
  if (commit && typeof commit === 'object') {
    const resolved = commit.repo || gitRoots(ctx).filter((r) => dir === r || dir?.startsWith(r.replace(/\/+$/, '') + '/')).sort((a, b) => b.length - a.length)[0];
    if (!resolved) { toast('这个提交所在的仓库不在当前上下文里', 'warn'); return; }
    openReview(ctx, { mode: 'refs', base: commit.base, head: commit.sha, repo: resolved });
    return;
  }
  // FT33-03: a pane-head commit notice opens that commit against its parent.
  if (typeof commit === 'string' && /^[0-9a-f]{7,40}$/.test(commit)) {
    openReview(app.ui.ctx, { mode: 'refs', base: `${commit}^`, head: commit, repo });
  }
});

const lastSlotOf = (hostID) => storageSlot('loom.review.last', hostID); // {mode, base, head}
function repoSelect(roots, nameOf, id) {
  if (roots.length < 2) return null;
  return h('select.text', { id, 'aria-label': '仓库' },
    h('option', { value: '' }, `全部 ${roots.length} 个仓库（按仓库分组）`),
    roots.map((p) => h('option', { value: p }, nameOf(p))));
}
export async function compareDialog(ctx = app.ui.ctx) {
  ensureStylesheet('review', asset('/css/review.css'));
  const origin = focusRef();
  const hostApi = apiFor(origin.hostID);
  const originRoots = gitRoots(ctx);
  if (!ctx || !originRoots.length) { noRepoToast('这个上下文没有 git 仓库'); return false; }
  const originNames = new Map(originRoots.map((p) => [p, rootName(p)]));
  const originRootName = (p) => originNames.get(p) || p;
  const taskCtx = isTaskCtx(ctx);
  const originSingleRepo = originRoots.length === 1 ? originRoots[0] : undefined;
  const lastSlot = lastSlotOf(origin.hostID);
  const last = store.get(lastSlot, {}) || {};
  let mode = last.mode === 'refs' ? 'refs' : 'branch';
  const defaultBase = taskCtx ? '默认任务创建时的基线提交' : '默认 origin/HEAD 指向的分支';
  const base = h('input.text.code', { id: 'rv-base', 'aria-describedby': 'rv-cmp-err', spellcheck: 'false', autocomplete: 'off', value: typeof last.base === 'string' ? last.base : '', placeholder: defaultBase });
  const head = h('input.text.code', { id: 'rv-head', 'aria-describedby': 'rv-cmp-err', spellcheck: 'false', autocomplete: 'off', value: typeof last.head === 'string' ? last.head : '', placeholder: '分支、提交或标签' });
  const headRow = h('div.form-row', h('label', { for: 'rv-head' }, '对比（head）'), head);
  const repo = repoSelect(originRoots, originRootName, 'rv-repo');
  // WF-13: optional fetch of the remote branches this comparison names.
  const fetchFirst = h('input', { type: 'checkbox', id: 'rv-fetch', checked: last.fetch === true ? true : undefined });
  const status = h('div.hint', { role: 'status', 'aria-live': 'polite' });
  let busy = false;
  const err = h('div.error-text', { role: 'alert', id: 'rv-cmp-err' });
  const radio = (v, title, desc) => h('label', h('input', { type: 'radio', name: 'rv-mode', value: v, checked: mode === v ? true : undefined, onchange: () => { mode = v; sync(); } }), h('div', h('b', title), h('small', desc)));
  // FT71-01: an empty base is each repository's default (a task worktree's
  // own base first); the placeholder names it once loomd answered.
  const defaults = new Map();
  const hint = () => F.baseHint((repo?.value ? [repo.value] : originRoots).map((p) => ({ name: originRootName(p), info: defaults.get(p) || null })), defaultBase);
  const sync = () => {
    headRow.hidden = mode !== 'refs'; err.textContent = '';
    const h1 = hint();
    base.placeholder = mode === 'refs' ? '分支、提交或标签' : h1.placeholder;
    base.title = mode === 'refs' ? '' : h1.title || '';
  };
  sync();
  repo?.addEventListener('change', sync);
  Promise.all(originRoots.map((p) => hostApi.reviewDefaultBase(origin.wsID, p).then((d) => defaults.set(p, d), () => {}))).then(() => { if (base.isConnected && stillFocused(origin)) sync(); });
  const { name, sub } = contextLabel(app.ws, ctx);
  const titleLabel = `${name}${sub ? ' · ' + sub : ''}`;
  let dlgCtl = null;
  const leave = () => { if (!stillFocused(origin) && (!busy || !dlgCtl?.background)) dlgCtl?.close(null); };
  const offHost = bus.on('host', leave), offWorkspace = bus.on('workspace', leave);
  let cleaned = false;
  const cleanup = () => { if (cleaned) return; cleaned = true; offHost?.(); offWorkspace?.(); };
  // After 「打开对比」; also onLate when the user chose 「后台继续」 during 「先 fetch」 (FT54-03).
  const open = (ok, { background = false } = {}) => {
    if (!ok) return;
    store.set(lastSlot, { mode: ok.mode, base: ok.base.trim(), head: ok.head.trim(), fetch: fetchFirst.checked });
    const reviewFields = ok.mode === 'branch' && !ok.base.trim() ? { ...ok, baseLabel: hint().label } : ok;
    if (!background && stillFocused(origin)) {
      openReview(ctx, reviewFields);
    } else {
      toast(`已完成 fetch：${titleLabel}`, '', {
        action: {
          label: '打开对比',
          run: () => bus.emit('open-in-workspace', { hostID: origin.hostID, ws: origin.wsID, ctx, then: () => openReview(ctx, reviewFields) }),
        },
      });
    }
  };
  const ok = await modal({
    title: `对比分支：${titleLabel}`, onLate: open,
    init: (ctl) => { dlgCtl = ctl; },
    onDispose: cleanup,
    body: h('div.rv-form',
      h('div.form-row.mode-pick', { role: 'radiogroup', 'aria-label': '对比对象' },
        radio('branch', '当前分支相对基准', 'merge-base(基准, HEAD) → 工作区，含未提交改动；视图里可勾选「只看已提交」'),
        radio('refs', '任意两个引用', '分支、提交或标签之间直接对比')),
      h('div.form-row', h('label', { for: 'rv-base' }, '基准（base）'), base),
      headRow,
      repo ? h('div.form-row', h('label', { for: 'rv-repo' }, '仓库'), repo) : null,
      h('div.form-row', h('label.nt-check', fetchFirst, '先 fetch 所比较的远端分支（origin/… 与默认基准）')),
      h('p.hint', '不 checkout、不改工作树和暂存区；勾选「先 fetch」时只更新所比较的远端跟踪分支。'),
      status, err),
    buttons: [
      { label: '取消', value: null },
      { label: '打开对比', primary: true, onClick: async (ctl) => {
        if (busy) return false;
        if (!stillFocused(origin)) return null;
        const fields = { mode, base: base.value, head: head.value, repo: repo ? repo.value : originSingleRepo, taskBase: taskCtx };
        try { F.reviewMessage({ context: ctx, ...fields }); } catch (e) {
          showError(err, e);
          const b = base.value.trim();
          const baseBad = mode === 'refs' ? !F.refOk(b) : b !== '' && !F.refOk(b);
          const bad = !baseBad && mode === 'refs' ? head : base;
          for (const i of [base, head]) i.toggleAttribute('aria-invalid', i === bad);
          bad.focus();
          return false;
        }
        if (fetchFirst.checked && !(await fetchRefs(ctx, fields, { status, err, ctl, set: (v) => { busy = v; }, hostApi, wsId: origin.wsID, originRoots, originNames }))) {
          if (ctl.background && !stillFocused(origin)) {
            const why = err.textContent.trim();
            ctl.close(null);
            if (why) toast(`「对比分支：${titleLabel}」没有完成：${why}`, 'err');
          }
          return false;
        }
        return fields;
      } },
    ],
  });
  if (!dlgCtl?.background) cleanup();
  open(ok);
  return true;
}

// fetchRefs runs 「先 fetch」 for every repository the comparison covers, in
// parallel; loomd fetches only remote-tracking refs it names (an empty base
// = origin's default branch unless the branch has a task base). A failure
// keeps the dialog open with git's message, so the user can retry or untick.
async function fetchRefs(ctx, fields, { status, err, ctl, set, hostApi = api, wsId = app.wsId, originRoots = null, originNames = null }) {
  const repos = fields.repo ? [fields.repo] : (originRoots || gitRoots(ctx));
  const refs = fields.mode === 'refs' ? [fields.base.trim(), fields.head.trim()] : [fields.base.trim()];
  const btn = ctl.box.querySelector('footer .btn.primary');
  set(true);
  if (btn) btn.disabled = true;
  err.textContent = '';
  status.textContent = repos.length > 1 ? `正在 fetch ${repos.length} 个仓库…` : '正在 fetch…';
  try {
    const res = await Promise.allSettled(repos.map((r) => hostApi.reviewFetch(wsId, { repo: r, refs })));
    const bad = res.map((x, i) => [x, repos[i]]).filter(([x]) => x.status === 'rejected');
    if (bad.length) {
      status.textContent = '';
      err.textContent = bad.map(([x, r]) => `${originNames?.get(r) || rootName(r)}：${x.reason?.message || x.reason}`).join('；');
      return false;
    }
    const got = [...new Set(res.flatMap((x) => x.value?.fetched || []))];
    status.textContent = got.length ? `已 fetch ${got.join('、')}` : '没有需要 fetch 的远端分支';
    return true;
  } finally {
    set(false);
    if (btn) btn.disabled = false;
  }
}

// ---------- sidebar: explicit review entries only ----------
// File-change counts, unread review dots and automatic "有新改动" reminders
// are intentionally not painted on the left navigation (v2 design). The
// context-menu review/compare entries stay.
extendSidebar({
  menu: (ws, it) => {
    if (!hasCap(CAP.editor) || ws.id !== app.wsId || !gitRoots(it.key).length) return [];
    return ['-',
      ...(isTaskCtx(it.key) ? [{ label: '审阅任务改动', icon: 'diff', title: '相对任务创建时记录的基线提交，含未提交改动', onClick: () => reviewTask(it.key) }] : []),
      { label: '审阅未提交改动', icon: 'diff', onClick: () => reviewWorktree(it.key) },
      { label: '对比分支…', icon: 'branch', onClick: () => compareDialog(it.key) }];
  },
});

// ---------- sendNote: write a note into the chosen agent terminal ----------
drawerExtras.push((a) => {
  if (!hasCap(CAP.editor)) return h('span', { hidden: true });
  ensureStylesheet('review', asset('/css/review.css'));
  return h('button.btn.sm.rv-agent', { type: 'button', title: '在 VS Code 里审阅这个 Agent 的改动（开始工作时的提交 → 工作区）', onclick: () => reviewAgent(a.run) }, icon('diff'), '审阅改动');
});
// FT71-03: once an Agent the user sent comments to fix is done, its session
// pane says how many of them had their code changed since; 「未改」 opens
// its review filtered to the others (is:untouched). The last answer per run
// is drawn at once, a newer one is asked for each time the pane draws.
const REVIEW_CACHE_TTL = 2000;
const reviewScopeKey = (scope, run) => `${scope.hostID}\0${scope.wsID}\0${run}`;

const sentSums = new Map(); // scopeKey -> {at, scope, sum}
const sentInFlight = new Map(); // scopeKey -> {promise}
function loadSent(scope, run) {
  const key = reviewScopeKey(scope, run);
  const existing = sentInFlight.get(key);
  if (existing) return existing.promise;
  const entry = { promise: null };
  sentInFlight.set(key, entry);
  const promise = apiFor(scope.hostID).reviewSent(scope.wsID, run).then((sum) => {
    if (sentInFlight.get(key) !== entry || !stillFocused(scope)) return;
    sentSums.set(key, { at: Date.now(), scope, sum });
    for (const b of document.querySelectorAll('.rv-sent')) if (b._rvKey === key) b._paint?.(sum);
  }, () => {
    if (sentInFlight.get(key) !== entry || !stillFocused(scope)) return;
    const prev = sentSums.get(key);
    sentSums.set(key, { at: Date.now(), scope, sum: prev && stillFocused(prev.scope) ? prev.sum : null });
  }).finally(() => {
    if (sentInFlight.get(key) === entry) sentInFlight.delete(key);
  });
  entry.promise = promise;
  return promise;
}
function sentSection(a) {
  if (!hasCap(CAP.editor) || a.state !== 'done') return null;
  ensureStylesheet('review', asset('/css/review.css'));
  const scope = focusRef();
  const key = reviewScopeKey(scope, a.run);
  const box = h('div.dr-now.rv-sent', { role: 'status' });
  const paint = (sum) => {
    const l = F.sentLine(sum);
    if (!l) {
      const renderSig = 'hidden';
      if (box._paintedSig === renderSig) return;
      box.hidden = true;
      box.replaceChildren();
      box._paintedSig = renderSig;
      stamp(box, 'rv-sent', scope.hostID, scope.wsID, a.run, null);
      return;
    }
    const repos = [...new Set(sum.untouched.map((u) => u.repo))];
    const repo = repos.length === 1 ? repos[0] : undefined;
    const note = sum.untouched.length === 1 ? sum.untouched[0].id : undefined;
    const renderSig = JSON.stringify([l.lead, l.changed || '', l.unchanged || '', l.unknown || '', repo || '', note || '']);
    if (box._paintedSig === renderSig) return;
    const open = () => reviewAgent(a.run, contextOfRun(a.run) || app.ui.ctx, {
      repo, filter: 'is:untouched', note,
    });
    const parts = [
      l.changed ? h('span', l.changed) : null,
      l.unchanged ? h('button.btn.sm.rv-sent-open', { type: 'button', title: '在 VS Code 审阅里只看发出后代码没动的评论', onclick: open }, l.unchanged) : null,
      l.unknown ? h('span', { title: '发出时没找到评论所在的代码，或发出时的快照已被 git 清理' }, l.unknown) : null,
    ].filter(Boolean);
    box.hidden = false;
    box.replaceChildren(icon('diff'), h('span', l.lead), ...parts.flatMap((x, i) => (i ? ['，', x] : [x])));
    box._paintedSig = renderSig;
    stamp(box, 'rv-sent', scope.hostID, scope.wsID, a.run, repo || '', note || '');
  };
  box._rvKey = key;
  box._paint = paint;
  const cached = sentSums.get(key);
  const last = stillFocused(cached?.scope) ? cached : null;
  paint(last?.sum);
  if (!last || Date.now() - last.at > REVIEW_CACHE_TTL) loadSent(scope, a.run);
  return box;
}
drawerSections.push(sentSection);

// FT174-02: files an Agent at a workspace root left at the root itself
// (loomd lists those created in its busy time and nobody else's). Each can
// be opened or deleted, one at a time after a confirmation; nothing is
// cleaned up on its own.
const looseLists = new Map(); // scopeKey -> {at, scope, list}
const looseInFlight = new Map(); // scopeKey -> {promise}
function loadLoose(scope, run, { force = false } = {}) {
  const key = reviewScopeKey(scope, run);
  if (!force && looseInFlight.has(key)) return looseInFlight.get(key).promise;
  const entry = { promise: null };
  looseInFlight.set(key, entry);
  const promise = apiFor(scope.hostID).reviewLoose(scope.wsID, run).then((list) => {
    if (looseInFlight.get(key) !== entry || !stillFocused(scope)) return;
    looseLists.set(key, { at: Date.now(), scope, list });
    for (const b of document.querySelectorAll('.rv-loose')) if (b._rvKey === key) b._paint?.(list);
  }, () => {
    if (looseInFlight.get(key) !== entry || !stillFocused(scope)) return;
    const prev = looseLists.get(key);
    looseLists.set(key, { at: Date.now(), scope, list: prev && stillFocused(prev.scope) ? prev.list : null });
  }).finally(() => {
    if (looseInFlight.get(key) === entry) looseInFlight.delete(key);
  });
  entry.promise = promise;
  return promise;
}
function looseSection(a) {
  const scope = focusRef();
  const key = reviewScopeKey(scope, a.run);
  const box = h('div.rv-loose', { hidden: true });
  const paint = (list) => {
    const files = list?.files || [];
    const editor = hasCap(CAP.editor);
    if (!files.length) {
      const renderSig = 'hidden';
      if (box._paintedSig === renderSig) return;
      box.hidden = true;
      box.replaceChildren();
      box._paintedSig = renderSig;
      stamp(box, 'rv-loose', scope.hostID, scope.wsID, a.run, editor, '', []);
      return;
    }
    const dir = list.dir || '';
    const baseDir = dir.replace(/\/+$/, '');
    const items = files.map((f) => ({ f, path: baseDir + '/' + f.name, label: F.looseLine(f) }));
    const tuples = items.map(({ f, label }) => [f.name, label, f.size ?? '', f.mtime ?? '']);
    const renderSig = JSON.stringify([editor, dir, tuples]);
    if (box._paintedSig === renderSig) return;
    box.hidden = false;
    box.replaceChildren(h('div.sec', '仓库外新建的文件', h('span.count-pill', String(files.length))),
      h('div.agent-list', { role: 'list', 'aria-label': '仓库外新建的文件' }, items.map(({ f, path, label }) =>
        h('div.list-row', { role: 'listitem', style: { cursor: 'default' } },
          h('span.nm', { title: path }, label),
          editor ? h('button.btn.sm', { type: 'button', title: '在 VS Code 中打开 ' + path, onclick: () => bus.emit('open-path', { ctx: contextOfRun(a.run) || app.ui.ctx, path }) }, '在 VS Code 中打开') : null,
          h('button.btn.sm', { type: 'button', title: '删除 ' + path, onclick: () => removeLoose(a, list, f) }, '删除…')))));
    box._paintedSig = renderSig;
    stamp(box, 'rv-loose', scope.hostID, scope.wsID, a.run, editor, dir, tuples);
  };
  box._rvKey = key;
  box._paint = paint;
  box._reload = () => loadLoose(scope, a.run, { force: true });
  const cached = looseLists.get(key);
  const last = stillFocused(cached?.scope) ? cached : null;
  paint(last?.list);
  if (!last || Date.now() - last.at > REVIEW_CACHE_TTL) loadLoose(scope, a.run);
  return box;
}
async function removeLoose(a, list, f) {
  const path = list.dir.replace(/\/+$/, '') + '/' + f.name;
  if (!(await confirmDialog('删除这个文件？', `${F.looseLine(f)}\n${path}\n\n只删除这一个文件，删除后不能恢复。`, { ok: '删除', danger: true }))) return;
  const scope = focusRef();
  try {
    await api.reviewLooseDelete(app.wsId, a.run, f.name);
    toast(`已删除 ${f.name}`);
  } catch (e) { toastError('删除失败：', e, { kind: 'warn' }); }
  looseLists.delete(reviewScopeKey(scope, a.run));
  const reloaded = new Set();
  for (const b of document.querySelectorAll('.rv-loose')) {
    const key = b._rvKey;
    if (key) {
      if (reloaded.has(key)) continue;
      reloaded.add(key);
    }
    b._reload?.();
  }
}
drawerSections.push(looseSection);
// RV-10: the session pane of an Agent whose terminal was closed still
// offers its changes (loomd reads them from the run's records).
endedExtras.push((p) => {
  if (!hasCap(CAP.editor)) return null;
  ensureStylesheet('review', asset('/css/review.css'));
  return h('p', h('button.btn.sm.rv-agent', { type: 'button', title: '在 VS Code 里审阅这个已结束 Agent 的改动（开始工作时的提交 → 工作区）', onclick: () => reviewAgent(p.run, p.ctx || app.ui.ctx) }, icon('diff'), '审阅改动'));
});

// ---------- WF-08: an Agent answered a review note ----------
// loomd posts {op:"review.replied"} once per answer (uievents.js). The Agent's
// pane head says so until the user clicks it, which opens the note's file at
// its line in VS Code (the thread is shown there) and clears the notice. No
// sidebar dot (removed in v2); nothing persists across a reload.
const replied = new Map(); // run -> {note, repo, path, line}
const repliedBtns = new WeakMap(); // pane -> button
const paintReplied = (pane) => {
  const b = repliedBtns.get(pane);
  if (b) b.hidden = !pane.agent || !replied.has(pane.agent.run);
};
paneChips.push((pane) => {
  if (!pane.agent) return null;
  const btn = h('button.pane-link.rv-replied', { type: 'button', hidden: !replied.has(pane.agent.run), title: '这个 Agent 回复了你在审阅里的评论；点击在编辑器里查看并清除提示',
    onclick: () => openReplied(pane) }, icon('bell'), h('span', '回复了你的评论 · 查看'));
  repliedBtns.set(pane, btn);
  pane.onHeadUpdate?.(() => paintReplied(pane));
  paintReplied(pane);
  return btn;
});
function openReplied(pane) {
  const run = pane.agent?.run;
  if (!run) return;
  const r = replied.get(run);
  replied.delete(run);
  for (const p of allPanes()) if (p.agent?.run === run) paintReplied(p);
  if (!r || !hasCap(CAP.editor)) return;
  const ctx = (r.path && contextOf(app.ws, r.path)) || contextOfRun(run) || app.ui.ctx;
  if (!ctx || !r.path) { reviewAgent(run); return; }
  // The same explicit open as a terminal file link: the editor shows the
  // file's own root, then the message goes to that window.
  bus.emit('open-path', { ctx, path: r.path, line: r.line });
}
bus.on('review-replied', ({ run, note, repo, path, line } = {}) => {
  replied.set(run, { note, repo, path, line });
  for (const p of allPanes()) if (p.agent?.run === run) paintReplied(p);
});
bus.on('terminals-changed', () => { for (const p of allPanes()) if (repliedBtns.has(p)) paintReplied(p); });

// ---------- 问 Agent: target picker (bridge pickAgent → pickedAgent) ----------
const cliSlotOf = (hostID) => storageSlot('loom.review.cli', hostID);
const bridgeOrigin = (meta) => {
  const current = focusRef();
  return {
    hostID: meta?.hostID || current.hostID,
    wsID: meta?.wsId ?? current.wsID,
  };
};
let picking = null; // {ctl}
onBridge('pickAgent', async (m, meta) => {
  if (!F.requestIdOk(m.requestId)) return;
  const origin = bridgeOrigin(meta);
  if (!stillFocused(origin)) return;
  if (m.purpose === 'handoff') return answerHandoff(m, origin);
  const prev = m.target && typeof m.target === 'object' ? m.target : null;
  const reply = (target) => {
    if (!stillFocused(origin)) return false;
    return sendBridge({ type: 'pickedAgent', context: m.context, requestId: m.requestId, window: m.window,
      folders: Array.isArray(m.folders) ? m.folders : undefined, target });
  };
  picking?.ctl?.close(null); // a newer request cancels the older picker even when answered directly
  if (m.purpose === 'followup') {
    // RV-04: the user replied in a thread that went to an Agent; while that
    // Agent is still there the reply goes to it without asking.
    const live = (id) => app.terms.has(id) && app.terms.get(id)?.alive !== false && !!app.terms.get(id)?.agent;
    const t = F.followAnswer(prev, { agents: app.agents, live });
    if (t) return reply(t);
  }
  const ctx = typeof m.context === 'string' && contextExists(app.ws, m.context) ? m.context : app.ui.ctx;
  if (m.purpose === 'ask' && !prev) {
    // A comment can come from an editor context different from the visible
    // terminal. Send directly only to that context's unambiguous Agent;
    // multiple matches and an earlier thread target keep the picker.
    const matches = m.repo ? F.repoAgents(reviewTargets(), m.repo, {
      cwdOf: reviewTargetCwd, alive: (a) => app.terms.has(a.terminal) && app.terms.get(a.terminal)?.alive !== false,
      since: sinceOf, ...repoScope(m),
    }) : null;
    const current = matches ? (matches.length === 1 ? matches[0] : null) : agentOfContext(ctx);
    if (current) {
      return reply(F.pickedTarget({ kind: 'agent', run: current.run, terminal: current.terminal }));
    }
  }
  const choice = await pickAgentDialog(ctx,
    { existingOnly: m.purpose === 'checklog' || m.purpose === 'diagnostics', repo: typeof m.repo === 'string' ? m.repo : '', purpose: m.purpose, prev, scope: repoScope(m), origin });
  reply(F.pickedTarget(choice));
});
async function pickAgentDialog(ctx, { existingOnly = false, repo = '', purpose = '', prev = null, scope = {}, origin = focusRef() } = {}) {
  ensureStylesheet('review', asset('/css/review.css'));
  const mine = {};
  picking = mine;
  const candidate = agentOfContext(ctx);
  const recent = purpose === 'compare' && !candidate?.run ? null : candidate;
  const liveAgent = (a) => app.terms.get(a.terminal)?.alive !== false && app.terms.has(a.terminal);
  let list = reviewTargets().filter((a) => (purpose !== 'compare' || a.run) && (!existingOnly || liveAgent(a)));
  // WF-07: a comment's repository picks its own Agent (the most recently
  // active one there), listed first; never another repository's by default.
  const inRepo = repo ? F.repoAgents(list, repo, { cwdOf: reviewTargetCwd, alive: liveAgent, since: sinceOf, ...scope }) : [];
  if (inRepo.length) list = [...inRepo, ...list.filter((a) => !inRepo.includes(a))];
  if (existingOnly && !list.length) { picking = null; toast('当前工作区没有可用的 Agent', 'warn'); return null; }
  let profiles = app.profiles;
  if (!profiles.length) { try { profiles = await loadProfiles(); } catch { profiles = []; } }
  // A task needs a claude or codex engine; other CLIs only run as terminals.
  const clis = profiles.filter((p) => p.available !== false && !p.hidden && (p.engine === 'claude' || p.engine === 'codex'));
  if (picking !== mine || !stillFocused(origin)) return null; // replaced, or the page moved to another host/workspace, while loading
  const cliSlot = cliSlotOf(origin.hostID);
  const savedCli = store.get(cliSlot, '');
  const who = (a) => [a.title && a.title !== cliLabel(a.profile) ? a.title : '', cliLabel(a.profile)].filter(Boolean).join(' · ');
  let kind = recent ? 'recent' : list.length ? 'agent' : 'new';
  let preset = recent && targetKey(recent);
  let hint = null;
  if (repo && inRepo.length) {
    kind = 'agent';
    preset = targetKey(inRepo[0]);
    hint = h('p.hint.rv-repo-hint', `已按评论所在仓库 ${rootName(repo)} 预选${inRepo.length > 1 ? `最近活跃的 Agent（共 ${inRepo.length} 个，可改）` : '它的 Agent'}`);
  } else if (repo && !existingOnly && purpose !== 'fix' && clis.length) {
    kind = 'new';
    hint = h('p.hint.rv-repo-hint', `评论所在仓库 ${rootName(repo)} 里没有 Agent，默认新开只读解答`);
  }
  // RV-04: the thread's previous target comes first while it is there.
  const prevName = typeof prev?.name === 'string' && prev.name ? prev.name : '';
  if (prev?.run && list.some((a) => a.run === prev.run && liveAgent(a))) {
    kind = 'agent';
    preset = prev.run;
    hint = h('p.hint.rv-repo-hint', `已预选这条评论上次发给的 ${prevName || 'Agent'}`);
  } else if (prev && !prev.run && !prev.terminal && prev.cli && !existingOnly && clis.some((p) => p.name === prev.cli)) {
    kind = 'new';
    hint = h('p.hint.rv-repo-hint', `这条评论上次用 ${cliLabel(prev.cli)} 新开了只读解答`);
  } else if (prev?.run) {
    hint = h('p.hint.rv-repo-hint', `这条评论上次发给的 ${prevName || 'Agent'} 已经不在了，请重新选择`);
  } else if (prev?.terminal) {
    // BG1-24: only a terminal was recorded; it may run another Agent now.
    hint = h('p.hint.rv-repo-hint', `这条评论上次发给了 ${prevName || '一个终端'}，那个终端现在可能是另一个 Agent，请确认要发给谁`);
  }
  const agentSel = h('select.text', { id: 'pa-agent', 'aria-label': '指定 Agent', disabled: list.length ? undefined : true },
    list.length ? list.map((a) => h('option', { value: targetKey(a), selected: targetKey(a) === preset ? true : undefined }, `${who(a)} · ${contextLabel(app.ws, reviewTargetContext(a)).name || '其他上下文'} · ${a.stateText || statusText(a.status)}`)) : h('option', '当前工作区还没有 Agent'));
  const presetCli = kind === 'new' && prev?.cli && !prev.run && !prev.terminal ? prev.cli : savedCli;
  const cliSel = h('select.text', { id: 'pa-cli', 'aria-label': '用哪个 CLI 解答', disabled: clis.length ? undefined : true },
    clis.length ? clis.map((p) => h('option', { value: p.name, selected: p.name === presetCli ? true : undefined }, cliLabel(p.name))) : h('option', '没有可用的 Agent CLI'));
  const err = h('div.error-text', { role: 'alert' });
  const radio = (v, title, desc, extra, disabled) => h('label' + (disabled ? '.disabled' : ''),
    h('input', { type: 'radio', name: 'pa-kind', value: v, checked: kind === v ? true : undefined, disabled: disabled ? true : undefined, onchange: () => { kind = v; err.textContent = ''; } }),
    h('div', h('b', title), h('small', desc), extra));
  const leave = () => { if (!stillFocused(origin)) mine.ctl?.close(null); };
  const offHost = bus.on('host', leave), offWorkspace = bus.on('workspace', leave);
  let cleaned = false;
  const cleanup = () => { if (cleaned) return; cleaned = true; offHost?.(); offWorkspace?.(); };
  const result = await modal({
    title: '问 Agent',
    body: h('div.rv-form',
      h('div.form-row.mode-pick.rv-pick', { role: 'radiogroup', 'aria-label': '发给谁' },
        radio('recent', '当前上下文最近聚焦的 Agent', recent ? `${who(recent)} · ${statusText(recent.status)}` : '这个上下文还没有 Agent', null, !recent),
        radio('agent', '指定 Agent', '同一讨论串里继续追问时也发给它', agentSel, !list.length),
        !existingOnly && radio('new', '新开一个只读解答', '后台起一个只读任务（argo task start），只回答、不改文件', cliSel, !clis.length)),
      hint, err),
    init: (ctl) => { mine.ctl = ctl; },
    onDispose: cleanup,
    buttons: [
      { label: '取消', value: null },
      { label: '发送', primary: true, onClick: () => {
        if (!stillFocused(origin)) return null;
        if (kind === 'recent' && recent) return { kind, terminal: recent.terminal, run: recent.run, name: who(recent) };
        const selected = reviewTargets().find((a) => targetKey(a) === agentSel.value);
        if (kind === 'agent' && selected) return { kind, run: selected.run, terminal: selected.terminal, name: who(selected) };
        if (kind === 'new' && clis.some((p) => p.name === cliSel.value)) { store.set(cliSlot, cliSel.value); return { kind, cli: cliSel.value, name: `只读解答（${cliLabel(cliSel.value)}）` }; }
        err.textContent = '请选一个可用的目标';
        return false;
      } },
    ],
  });
  cleanup();
  if (picking === mine) picking = null;
  return result || null;
}

// RV-02: one repository's share of 「把未解决评论交给 Agent」. Only that
// repository's live Agents are offered; with none there the user picks one
// explicitly (nothing preselected) or skips the repository.
async function answerHandoff(m, origin = focusRef()) {
  picking?.ctl?.close(null);
  const choice = await handoffDialog(typeof m.repo === 'string' ? m.repo : '', repoScope(m), origin);
  if (!stillFocused(origin)) return false;
  return sendBridge({ type: 'pickedAgent', context: m.context, requestId: m.requestId, window: m.window,
    folders: Array.isArray(m.folders) ? m.folders : undefined, target: F.handoffTarget(choice) });
}
async function handoffDialog(repo, scope, origin = focusRef()) {
  ensureStylesheet('review', asset('/css/review.css'));
  const mine = {};
  picking = mine;
  const live = (a) => app.terms.get(a.terminal)?.alive !== false && app.terms.has(a.terminal);
  const { own, others } = F.handoffAgents(reviewTargets(), repo, { cwdOf: reviewTargetCwd, alive: live, since: sinceOf, ...scope });
  const name = repo ? rootName(repo) : 'MR（没有本地仓库）';
  const who = (a) => [a.title && a.title !== cliLabel(a.profile) ? a.title : '', cliLabel(a.profile)].filter(Boolean).join(' · ');
  const opt = (a) => h('option', { value: targetKey(a) }, `${who(a)} · ${contextLabel(app.ws, reviewTargetContext(a)).name || '其他上下文'} · ${a.stateText || statusText(a.status)}`);
  const list = own.length ? own : others;
  const sel = list.length ? h('select.text', { id: 'ho-agent', 'aria-label': '发给哪个 Agent' },
    own.length ? own.map(opt) : [h('option', { value: '' }, '请选择一个 Agent…'), ...others.map(opt)]) : null;
  const err = h('div.error-text', { role: 'alert' });
  const leave = () => { if (!stillFocused(origin)) mine.ctl?.close(null); };
  const offHost = bus.on('host', leave), offWorkspace = bus.on('workspace', leave);
  let cleaned = false;
  const cleanup = () => { if (cleaned) return; cleaned = true; offHost?.(); offWorkspace?.(); };
  const result = await modal({
    title: `交给 Agent · ${name}`,
    body: h('div.rv-form',
      h('p.hint', own.length ? `这些评论在 ${name}，发给这个仓库的 Agent：`
        : list.length ? `${name} 里没有 Agent。可以指定一个其它仓库的 Agent，或者跳过这个仓库的评论。` : `${name} 里没有 Agent，当前工作区也没有其它 Agent，只能跳过。`),
      sel, err),
    init: (ctl) => { mine.ctl = ctl; },
    onDispose: cleanup,
    buttons: [
      { label: '取消', value: null },
      { label: '跳过这个仓库', value: 'skip' },
      { label: '发送', primary: true, onClick: () => {
        if (!stillFocused(origin)) return null;
        const selected = reviewTargets().find((a) => targetKey(a) === sel?.value);
        if (selected) return selected.run ? { run: selected.run } : { terminal: selected.terminal };
        err.textContent = list.length ? '请选一个 Agent' : '没有可用的 Agent，请跳过';
        return false;
      } },
    ],
  });
  cleanup();
  if (picking === mine) picking = null;
  return result || null;
}

export async function sendTextToAgent(text, ctx = app.ui.ctx, allowed = () => true) {
  const focus = focusRef();
  const choice = await pickAgentDialog(ctx, { existingOnly: true, origin: focus });
  if (!choice) return false;
  if (!allowed()) throw new Error('此功能已关闭');
  if (!stillFocused(focus)) throw new Error('工作区已改变，请重新选择 Agent');
  return deliverAgentText(F.pickedTarget(choice), text, { hostID: focus.hostID, valid: () => stillFocused(focus) });
}
function agentTerminal(target) {
  const t = F.resolveNoteTarget(target, { terms: app.terms, agents: app.agents });
  if (t.error) throw new Error(t.error);
  const term = app.terms.get(t.terminal);
  if (!(term?.agent?.run || term?.unmanaged?.engine) || term.alive === false) throw new Error('目标不是可用的 Agent 终端');
  return t.terminal;
}
// A regression investigation is prepared for the user's next send. Reuse
// delivery's draft insertion, preserving any draft and never queuing input.
export function draftTextToAgent(target, text) {
  const terminal = agentTerminal(target);
  if (!app.terms.get(terminal)?.agent?.run) throw new Error('请选择带消息输入框的 Argo Agent');
  focusTerminal(terminal);
  if (!draftInsert(terminal, text)) throw new Error('无法打开 Agent 输入框');
  return true;
}
async function deliverAgentText(target, text, opts = {}) {
  const terminal = agentTerminal(target);
  // Both the web picker and VS Code agentText arrive here. Pass the original
  // reference to the ordinary queue; delivery owns cleanup, paste and Enter.
  const result = await deliver({ terminal, text, source: 'reference', ...opts });
  if (!result.ok) throw new Error(result.error || '投递失败');
  return true;
}
onBridge('agentText', async (m, meta) => {
  const origin = bridgeOrigin(meta);
  if (!stillFocused(origin)) return;
  const reply = (r) => {
    if (!stillFocused(origin)) return false;
    return sendBridge({ type: 'agentTextResult', context: m.context, requestId: m.requestId,
      window: m.window, folders: Array.isArray(m.folders) ? m.folders : undefined, ...r });
  };
  try {
    await deliverAgentText(m.target, m.text, { hostID: origin.hostID, valid: () => stillFocused(origin) });
    reply({ ok: true });
  } catch (e) {
    if (!stillFocused(origin)) return;
    const error = String(e?.message || e || '投递失败');
    toastError('发给 Agent：', e);
    reply({ ok: false, error });
  }
});

// ---------- sendNote: write a note into the chosen agent terminal ----------
onBridge('sendNote', async (m, meta) => {
  const origin = bridgeOrigin(meta);
  if (!stillFocused(origin)) return;
  const reply = (r) => { if (m.id !== undefined && stillFocused(origin)) sendBridge({ type: 'sendNoteResult', id: m.id, ...r }); };
  const t = F.resolveNoteTarget(m.target, { terms: app.terms, agents: app.agents });
  if (t.error) { toast('问 Agent：' + t.error, 'warn'); reply({ error: t.error }); return; }
  if (!F.cleanNote(m.text)) { reply({ error: '评论内容为空' }); return; }
  // Queued while the Agent is working (v1.22 #6); the note is a paste, no Enter.
  const r = await deliver({ terminal: t.terminal, text: F.cleanNote(m.text), source: 'note', hostID: origin.hostID, valid: () => stillFocused(origin) });
  if (!stillFocused(origin)) return;
  if (r.ok) { focusTerminal(t.terminal); reply({ result: { terminal: t.terminal } }); }
  else reply({ error: r.error || '写入终端失败' });
});

// ---------- commands ----------
const C = (id, title, runFn, extra = {}) => register(id, { title, run: runFn, category: '审阅', hidden: () => !hasCap(CAP.editor), enabled: canReview, ...extra });
C('reviewChanges', '审阅未提交改动', () => reviewWorktree(app.ui.ctx), { icon: 'diff' });
C('compareBranches', '对比分支…', () => compareDialog(app.ui.ctx), { icon: 'branch' });
C('reviewAgent', '审阅 Agent 改动', () => {
  // Only the page keydown ⇧⌘R follows browser focus into hard reload.
  // The Mac menu and the command palette are explicit review requests.
  if (commandSource() === 'key' && runCommand('browserHardReload')) return true;
  const a = agentOfContext(app.ui.ctx) || agentOfContext(app.ui.ctx, true); // RV-10: an ended one still has changes
  if (!a) { toast('当前上下文还没有 Agent', 'warn'); return true; }
  if (!a.run) { toast('手动启动的 Agent 未记录起始提交，请使用「审阅未提交改动」', 'warn'); return true; }
  return reviewAgent(a.run, app.ui.ctx);
}, { icon: 'agents', key: 'Mod+Shift+R', enabled: () => !!getCommand('browserHardReload')?.enabled?.() || canReview(), keywords: '改动 diff 变更 审阅 review agent' }); // EX1-07: the pane head's 「改动」 from the keyboard

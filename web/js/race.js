// Same-task race (docs/api.md v1.36): several CLIs write their own version of
// one task, each in its own worktree; the user compares them and keeps one.
// No permanent panel: the team card groups the members of a race under one
// header with a 「对比」 button, the comparison is a dialog with one line per
// member, and 「同题对比…」 in the command palette starts a race. Every action
// calls the same API the CLI uses (POST/GET /api/tasks/race…).
import { h, icon, store, basename, cliLogo, asset, ensureStylesheet, debounce, morph, bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app, focusRef, stillFocused, hostFocused } from './state.js';
import { refreshProfiles as loadProfiles } from './profiles-cache.js';
import { storageSlot } from './host-storage.js';
import { webSearchHint } from './websearch-model.js';
import { register } from './commands.js';
import { modal, toast, toastError } from './ui.js';
import { showError } from './error-detail.js';
import { memberOrder, memberGroups, contextOfRun } from './agents.js';
import { AUTONOMY, AUTONOMY_FIELD, LAST_AUTONOMY_KEY, initialAutonomy, rememberAutonomy, validAutonomy } from './autonomy.js';
import * as R from './race-model.js';
import { errorLine } from './error-model.js';
import { rememberValue, recentFor } from './taskflow-model.js';
import { recentChips, recentBasesFor, rememberBase } from './tasks.js';
import { createVisiblePoller, bindPageVisibility } from './polling.js';

const recentKey = (hostID = activeHostID()) => storageSlot('loom.race.recent', hostID);
const rememberRace = (id, hostID = activeHostID()) => {
  const key = recentKey(hostID);
  const list = store.get(key, []).filter((x) => x !== id);
  store.set(key, [id, ...list].slice(0, 5));
};

// ---------- comparison ----------
function openRefs(view, fields, hostID = activeHostID()) {
  if (hostID !== activeHostID()) {
    toast('这个比较属于另一台主机，请先切到对应主机和工作区再打开改动', 'warn');
    return;
  }
  if (!app.ws?.roots?.some((r) => r.path === view.repo)) {
    toast('这个比较的仓库不在当前工作区，先在左侧把它加入项目', 'warn');
    return;
  }
  import('./review.js').then(({ openReview }) => openReview(app.ui.ctx, fields))
    .catch((err) => toastError('打开改动失败：', err));
}
const viewChanges = (view, m, hostID) => openRefs(view, { mode: 'refs', repo: view.repo, base: view.baseCommit || view.base, head: m.branch }, hostID);

function usageCell(u) {
  const c = R.usageCell(u);
  return h('td.num' + (c.dim ? '.dim' : ''), { title: c.title }, c.text);
}

function changeCell(c, removed) {
  if (removed) return h('td.num.dim', { title: '工作树已删除，没有未提交改动' }, '—');
  return h('td.num' + (c.files ? '' : '.dim'), { title: `${c.files} 个文件` }, R.changeText(c));
}

// ---------- share (FT56-05) ----------
// One member's committed changes (optionally some paths) sent to another
// member as a reference, through task send. The preview is what is sent: the
// server refuses if the source branch moved after it.
async function shareDialog(view, from, raceApi = apiFor(activeHostID())) {
  const hostApi = raceApi;
  const targets = R.shareTargets(view, from.name);
  const to = h('select.text', { id: 'race-share-to', 'aria-label': '发给' }, targets.list.map((x) =>
    h('option', { value: x.name, disabled: !!x.why || undefined, title: x.why }, x.name + (x.why ? '（' + x.why + '）' : ''))));
  to.value = targets.selected;
  const patterns = h('input.text', { id: 'race-share-paths', type: 'text', spellcheck: 'false', placeholder: '可选：只发这些路径，例如 *_test.go（逗号分隔，空 = 全部改动）' });
  const files = h('ul.race-plan.race-share-files');
  const note = h('div.race-share-note', { role: 'status', 'aria-live': 'polite' }, '正在读取改动…');
  const err = h('div.error-text', { role: 'alert' });
  let preview = null, seq = 0;
  const load = async () => {
    const my = ++seq;
    err.textContent = '';
    try {
      const p = await hostApi.shareRace(view.id, { from: from.name, to: to.value || targets.list[0]?.name, patterns: patterns.value });
      if (my !== seq) return;
      preview = p;
      files.replaceChildren(...p.files.slice(0, 50).map((f) => h('li', h('code', f))), ...(p.files.length > 50 ? [h('li.hint', `另有 ${p.files.length - 50} 个`)] : []));
      note.textContent = R.sharePreviewText(p);
    } catch (e) { if (my === seq) { preview = null; files.replaceChildren(); note.textContent = ''; showError(err, e); } }
  };
  const later = debounce(load, 300);
  patterns.addEventListener('input', () => { preview = null; later(); });
  to.addEventListener('change', load);
  load();
  const send = async () => {
    if (!to.value) { err.textContent = '没有可以接收的成员：其他成员都还在运行'; return false; }
    if (!preview?.files?.length) { err.textContent = preview ? '这个范围里没有改动' : '等预览读完再发送'; return false; }
    try {
      const r = await hostApi.shareRace(view.id, { from: from.name, to: to.value, patterns: patterns.value, head: preview.head, send: true });
      toast(`已把 ${from.name} 的改动发给 ${to.value} 作参考（任务 ${r.task}）`);
      return true;
    } catch (e) { err.textContent = '没有发送：' + e.message; if (e.status === 409) load(); return false; }
  };
  return modal({
    title: `把 ${from.name} 的改动发给另一个成员作参考`, center: true,
    body: h('div.race-share',
      h('p.hint', `发送的是分支 ${from.branch} 相对共同 base 的已提交改动，附「只作参考，按需取用」的说明，经 task send 交给对方，不合并任何代码。`),
      h('div.form-row', h('label', { for: 'race-share-to' }, '发给'), to),
      h('div.form-row', h('label', { for: 'race-share-paths' }, '范围'), patterns),
      files, note, err),
    buttons: [{ label: '取消', value: null }, { label: '发送', primary: true, onClick: send }],
    init: (ctl) => ctl.box.classList.add('race-share-dialog'),
  });
}

function raceRow(view, m, openPick, pair, hostID, raceApi) {
  const check = R.checkInfo(m.check);
  const blocker = R.pickBlocker(view);
  const pick = h('button.btn.sm', {
    type: 'button', disabled: !!blocker || undefined, title: blocker || `选 ${m.name} 为胜者`, 'aria-label': `选 ${m.name}`,
    onclick: () => openPick(m.name),
  }, '选它');
  return h('tr' + (m.winner ? '.winner' : ''), { key: 'member:' + m.name, dataset: { member: m.name } },
    pair ? h('td.pk', h('input', { type: 'checkbox', checked: pair.has(m.name) || undefined, 'aria-label': `勾选 ${m.name}，和另一个成员对比`, onchange: (e) => pair.toggle(m.name, e.currentTarget.checked) })) : null,
    h('td.nm', { title: `${m.name} · ${m.cli}\n分支 ${m.branch}${m.error ? '\n' + m.error : ''}` },
      m.winner ? h('span.race-star', { 'aria-label': '胜者' }, '★') : null, h('b', m.name), h('span.rc', m.cli)),
    h('td', h('span.tc-badge.' + R.stateTone(m), R.stateText(m))),
    h('td.num', R.durationText(m.durationSec)),
    usageCell(m.usage),
    h('td.num', String(m.commits)),
    h('td.num', String(m.total.files)),
    h('td.num', { title: '相对共同 base 的全部改动（含未提交）' }, R.changeText(m.total)),
    changeCell(m.committed),
    changeCell(m.uncommitted, m.worktreeRemoved),
    h('td', h('span.tc-badge.' + check.tone, { title: R.checkTitle(m.check) }, check.text)),
    h('td.sum', { title: m.error ? '出错：' + m.error : m.summary || '' }, m.error ? h('span.bad', '出错：' + m.error) : (m.summary || '—')),
    h('td', h('div.acts',
      h('button.btn.sm', { type: 'button', title: '对比基准提交和当前分支', 'aria-label': `查看 ${m.name} 的改动`, onclick: () => viewChanges(view, m, hostID) }, icon('diff'), '查看改动'),
      m.commits > 0 && view.members.length > 1 ? h('button.btn.sm', { type: 'button', title: '把它已提交的改动（可按路径筛选）发给另一个成员作参考', 'aria-label': `把 ${m.name} 的改动发给另一个成员作参考`, onclick: () => shareDialog(view, m, raceApi) }, '参考…') : null,
      pick)));
}

// `hostID`: the host the race runs on (the page's focused host by default); the
// dialog's reads and its pick go there even after the page shows another host (S9).
export function openRaceCompare(id, hostID = activeHostID()) {
  ensureStylesheet('race', asset('/css/race.css'));
  const raceApi = apiFor(hostID);
  rememberRace(id, hostID);
  let view = null, error = '', closed = false;
  // FT56-02: two ticked members compare with each other (kept across refreshes).
  let picked = [];
  const pairButton = () => {
    const f = R.pairReview(view, picked);
    return h('button.btn.sm.race-pair' + (f ? '' : '.off'), {
      key: 'pair', type: 'button', disabled: !f || undefined,
      title: f ? `对比 ${f.base} ↔ ${f.head}` : '', 'aria-label': f ? `对比 ${picked.join(' 和 ')}` : '对比这两个',
      onclick: () => { const g = R.pairReview(view, picked); if (g) openRefs(view, g, hostID); },
    }, icon('diff'), '对比这两个');
  };
  const pair = { has: (n) => picked.includes(n), toggle: (n, on) => { picked = R.pairToggle(picked, n, on, view); draw(); } };
  const body = h('div.race-body', h('div.team-msg', { key: 'msg' }, '正在读取…'));
  // The comparison refreshes itself while a race is unsettled. Rows are keyed
  // and updated in place (morph), so a pressed button, a focused checkbox and
  // the scroll position all survive the poll.
  const draw = () => {
    if (closed) return;
    if (!view) { morph(body, h('div.team-msg' + (error ? '.err' : ''), { key: 'msg' }, error || '正在读取…')); return; }
    const blocker = R.pickBlocker(view);
    picked = R.pairToggle(picked, '', false, view);
    const head = h('div.race-meta', { key: 'meta' },
      h('span', `base ${view.base}（${view.baseCommit.slice(0, 8)}）`), h('span', { title: view.repo }, view.repoName || basename(view.repo)),
      view.check ? h('span', { title: view.check }, '检查：' + view.check) : h('span', '未设置检查'),
      pairButton());
    const status = h('div.race-status', { key: 'status', role: 'status', 'aria-live': 'polite' },
      view.winner ? `已选择 ${view.winner}${view.merged ? `，已合并到 ${view.base}（${view.merged.commit.slice(0, 8)}）` : '；没有合并，你的仓库检出没动过'}` : blocker);
    const th = (t) => h('th', { scope: 'col' }, t);
    // The ticks steer which diff opens; they are not content to keep (FT54-01).
    const table = h('table.race-table', { key: 'table', dataset: { draft: 'off' } }, h('caption.sr-only', `同题对比 ${view.id}`),
      h('thead', h('tr', h('th', { scope: 'col', title: '勾两个成员，对比它们之间的差异' }, h('span.sr-only', '两两对比')), th('成员'), th('状态'), th('用时'), th('Token / 费用'), th('提交'), th('文件'), th('+/−'), th('已提交'), th('未提交'), th('检查'), th('汇报'), th('操作'))),
      h('tbody', view.members.map((m) => raceRow(view, m, openPick, pair, hostID, raceApi))));
    morph(body, [head, h('div.race-scroll', { key: 'scroll' }, table), status, error ? h('div.error-text', { key: 'error', role: 'alert' }, error) : null], { freeze: 'all' }); // a centred dialog
    // A ticked box is the user's state (morph never writes .checked): the
    // ticks follow `picked`, which may drop a member that is no longer there.
    for (const box of body.querySelectorAll('td.pk input')) box.checked = picked.includes(box.closest('tr').dataset.member);
  };
  const poller = createVisiblePoller({
    load: () => raceApi.race(id),
    onData: (data) => {
      view = data; error = ''; draw();
      return !view || !view.settled ? 2000 : null;
    },
    onError: (e) => { error = '读取失败：' + errorLine(e); draw(); return 2000; },
  });
  const load = () => poller.refresh();
  const openPick = async (member) => {
    const r = await R.pickSafely((v, m) => pickDialog(v, m, raceApi, () => !closed), view, member);
    if (r.error) { toast(`无法选择 ${member}：${r.error}`, 'err'); return; }
    if (r.done) { toast(`已选择 ${member}`); load(); }
  };
  const unbindVisibility = bindPageVisibility(poller);
  modal({
    title: `同题对比 ${id}`, center: true, body,
    buttons: [{ label: '关闭', value: null }],
    init: (ctl) => ctl.box.classList.add('race-dialog'),
    onDispose: () => { closed = true; unbindVisibility(); },
  }).then(() => { closed = true; unbindVisibility(); });
  return poller.start();
}

// ---------- pick ----------
// A pick refused only because loser worktrees hold .gitignore-matched files.
// The server's 409 carries the exact list; deleting those files is a separate,
// explicit decision, so it gets its own confirmation and a forced retry.
function ignoredConfirm(files) {
  return modal({
    title: '败者工作树含有被忽略的文件', center: true,
    body: h('div.race-ignored',
      h('p', '这些败者工作树含有被 .gitignore 忽略的文件：'),
      h('ul.race-plan', files.map((w) => h('li', R.ignoredLine(w))))),
    buttons: [{ label: '取消', value: false }, { label: '删除并选定', value: true, danger: true }],
    init: (ctl) => ctl.box.classList.add('race-ignored-dialog'),
  }).then((v) => v === true);
}

async function pickDialog(view, member, raceApi, parentOpen = () => true) {
  const openedHost = activeHostID();
  const plan = R.pickPlan(view, member);
  const merge = h('input', { type: 'checkbox', id: 'race-merge' }); // off: the user's checkout is not touched
  const mergeNote = h('div.race-merge-note', { role: 'status', 'aria-live': 'polite' });
  const showMerge = () => { mergeNote.textContent = merge.checked ? `会合并到 ${plan.base}（git merge --no-ff）` : '不合并：不会动你的仓库检出'; };
  merge.addEventListener('change', showMerge);
  showMerge();
  const err = h('div.error-text', { role: 'alert' });
  const note = h('div.race-pick-note', { role: 'status', 'aria-live': 'polite' });
  const removing = plan.remove.length
    ? h('ul.race-plan', plan.remove.map((r) => h('li', h('code', r.path), r.dirty ? h('span.bad', '（有未提交改动，会被拒绝）') : null)))
    : h('p.hint', '没有：其他成员的工作树都已删除。');
  let busy = false;
  let pickDisposed = false;
  let switchedHost = false;
  let pickCtl = null;
  const offHost = typeof bus?.on === 'function' ? bus.on('host', () => { switchedHost = true; }) : null;
  const canPrompt = (ctl) => !pickDisposed && !switchedHost && parentOpen() && hostFocused(openedHost) && !ctl?.background;
  const submit = async (force = false, ctl = pickCtl) => {
    if (busy) return false;
    busy = true; err.textContent = '正在处理…'; note.textContent = '';
    try {
      await raceApi.pickRace(view.id, { member, merge: merge.checked, force });
      return true;
    } catch (e) {
      busy = false;
      const files = R.ignoredRefusal(e);
      if (!files) {
        if (ctl?.background && (!parentOpen() || !hostFocused(openedHost) || switchedHost)) {
          ctl.close(null);
          toastError(`选择 ${member} 失败：`, e);
          return false;
        }
        showError(err, e);
        return false;
      }
      err.textContent = '';
      if (!canPrompt(ctl)) {
        ctl?.close(null);
        toast('败者工作树含有被忽略的文件，请回到同题对比窗口确认后再选定', 'warn');
        return false;
      }
      if (!await ignoredConfirm(files)) {
        note.textContent = R.ignoredCancelNote(view);
        return false;
      }
      if (!canPrompt(ctl)) {
        ctl?.close(null);
        return false;
      }
      return submit(true, ctl);
    }
  };
  return modal({
    title: `选 ${member}`, center: true,
    body: h('div.race-pick',
      h('p', `胜者 ${member}（${plan.winner.cli}）：分支 ${plan.winner.branch}，它的工作树保留。`),
      h('div.sec', '将删除这些工作树'), removing,
      h('p.hint', '所有分支都保留，不会被自动删除：' + plan.keep.join('、')),
      h('div.form-row.race-merge', h('label', { for: 'race-merge' }, merge, `同时合并到 ${plan.base}`)),
      mergeNote,
      h('p.hint', '合并只在仓库主检出干净、当前就在 base 分支、胜者的改动都已提交时执行；不满足会拒绝并给出手动合并命令；冲突会自动中止。'),
      plan.winnerDirty ? h('p.hint', '胜者工作树里还有未提交改动，要合并需要先提交。') : null,
      note, err),
    buttons: [{ label: '取消', value: null }, { label: '选它', primary: true, onClick: (ctl) => submit(false, ctl) }],
    init: (ctl) => { pickCtl = ctl; ctl.box.classList.add('race-pick-dialog'); },
    onDispose: () => { pickDisposed = true; offHost?.(); },
  });
}

// ---------- start ----------
const startedText = (v) => `已启动同题对比 ${v.id}：${v.members.length} 个成员`;
let starting = false;
const cachedRolesByHost = new Map(); // hostID -> GET /api/roles, refreshed at every open
export async function openRaceStart() {
  ensureStylesheet('race', asset('/css/race.css'));
  if (starting) return;
  if (!app.ws) { toast('先打开一个工作区', 'warn'); return; }
  const roots = (app.ws.roots || []).filter((r) => r.kind === 'main' || r.kind === 'repo');
  if (!roots.length) { toast('当前工作区没有 Git 仓库', 'warn'); return; }
  const focus = focusRef();
  const startApi = apiFor(focus.hostID);
  if (!app.profiles.length) { try { await loadProfiles(); } catch (e) { toastError('读取 Agent 配置失败：', e); return; } }
  if (!stillFocused(focus)) return; // the page moved to another host while the profiles loaded
  const openLeadRun = [...app.agents.values()].find((a) => a.leader && contextOfRun(a.run) === app.ui.ctx)?.run;
  const candidates = R.raceCandidates(app.profiles);
  starting = true;
  let disposed = false;
  try {
    const repo = h('select.text', { id: 'race-repo', 'aria-label': '仓库' }, roots.map((r) => h('option', { value: r.path, title: r.path }, `${r.name || basename(r.path)} · ${r.path}`)));
    const ctxRepo = roots.find((r) => app.ui.ctx && app.ui.ctx.includes(r.path));
    if (ctxRepo) repo.value = ctxRepo.path;
    const prompt = h('textarea.text.race-prompt', { id: 'race-prompt', rows: '4', spellcheck: 'false', placeholder: '同一个任务，每个成员各写一版；写清目标、范围、验收标准' });
    const count = h('div.hint.race-tally', { role: 'status', 'aria-live': 'polite' });
    // FT56-01: one member per CLI, or N members of one role.
    const modeBox = (value, label, checked) => h('label.race-mode-opt', h('input', { type: 'radio', name: 'race-mode', value, checked: checked || undefined }), label);
    const modes = h('div.race-modes', { role: 'radiogroup', 'aria-label': '成员' }, modeBox('clis', '不同 CLI 各一份', true), modeBox('role', '同一个角色跑 N 份'));
    const mode = () => modes.querySelector('input:checked').value;
    const boxes = candidates.map((p) => h('input', { type: 'checkbox', value: p.name, id: 'race-cli-' + p.name.replace(/\W+/g, '-'), 'aria-label': p.name }));
    const roleSel = h('select.text', { id: 'race-role', 'aria-label': '角色' });
    const copies = h('input.text', { id: 'race-count', type: 'number', min: String(R.MIN_MEMBERS), max: String(R.MAX_ROLE_COUNT), step: '1', value: '3', 'aria-label': '份数' });
    // FT43-03: the level picked for the last race is preselected and says so
    // while it is still the one shown.
    const start = initialAutonomy(store.get(LAST_AUTONOMY_KEY, {}), 'race', R.DEFAULT_AUTONOMY);
    const autonomy = h('select.text', { id: 'race-autonomy', 'aria-label': AUTONOMY_FIELD }, AUTONOMY.map((a) => h('option', { value: a.id, title: a.hint, selected: a.id === start.id }, a.label)));
    const lastNote = h('span.hint.autonomy-last', { hidden: !start.remembered }, '上次选的');
    const paintLast = () => { lastNote.hidden = !start.remembered || autonomy.value !== start.id; };
    autonomy.addEventListener('change', paintLast);
    const cached = cachedRolesByHost.get(focus.hostID) ?? null;
    let rolesLoaded = cached !== null;
    let roles = R.raceRoles(cached);
    // A role brings its own permission level, as `loomd task start --role`;
    // the select stays editable.
    const roleAutonomy = () => { const r = roles.find((x) => x.name === roleSel.value); if (r?.autonomy && validAutonomy(r.autonomy)) autonomy.value = r.autonomy; paintLast(); };
    const paintRoles = () => {
      const keep = roleSel.value;
      roleSel.replaceChildren(...(roles.length
        ? roles.map((r) => h('option', { value: r.name, title: r.desc || '' }, `${r.name} · ${r.cli}`))
        : [h('option', { value: '', disabled: true }, rolesLoaded ? '没有可用的 Claude/Codex 系角色' : '正在读取角色…')]));
      if (roles.some((r) => r.name === keep)) roleSel.value = keep;
      if (mode() === 'role' && roleSel.value !== keep) roleAutonomy();
    };
    const sync = () => {
      const role = mode() === 'role';
      clisRow.hidden = role; roleRow.hidden = !role;
      const n = role ? Number(copies.value) || 0 : boxes.filter((b) => b.checked).length;
      count.textContent = role ? `将启动 ${n} 份（${R.MIN_MEMBERS}–${R.MAX_ROLE_COUNT} 份，每份都会消耗额度）` : `已选 ${n} 个（至少 ${R.MIN_MEMBERS} 个，每个都会消耗额度）`;
    };
    boxes.forEach((b) => b.addEventListener('change', sync));
    copies.addEventListener('input', sync);
    roleSel.addEventListener('change', roleAutonomy);
    modes.addEventListener('change', () => { if (mode() === 'role') roleAutonomy(); else { autonomy.value = start.id; paintLast(); } sync(); });
    const clis = h('div.race-clis', { role: 'group', 'aria-label': 'CLI' }, candidates.length
      ? candidates.map((p, i) => {
        const hint = webSearchHint(p, app.settings.webSearchHint);
        return h('label.race-cli', { for: boxes[i].id }, boxes[i], cliLogo(p.command, p.engine), h('span.nm', p.name), h('span.cmd', p.command), hint ? h('span.warn-text', hint) : null);
      })
      : h('div.team-msg', '没有可用的 Claude/Codex 系 CLI（设置 › Agent › Agent CLI 里可以手动添加）'));
    const clisRow = h('div.form-row', h('label', '用哪些 CLI'), clis);
    const roleRow = h('div.form-row.race-role', { hidden: true }, h('label', { for: 'race-role' }, '角色和份数'), h('div.race-role-pick', roleSel, copies, h('span.hint', '份')));
    paintRoles();
    sync();
    startApi.roles().then((r) => {
      const next = r.roles || [];
      cachedRolesByHost.set(focus.hostID, next);
      rolesLoaded = true;
      roles = R.raceRoles(next);
      if (!disposed) paintRoles();
    }).catch(() => {
      if (!cachedRolesByHost.has(focus.hostID) && !disposed) {
        rolesLoaded = true;
        roles = [];
        paintRoles();
      }
    });
    // FT56-01: the base, with FT43-02's recent bases of this repository.
    const base = h('input.text', { id: 'race-base', type: 'text', spellcheck: 'false', placeholder: '可选：留空用仓库当前分支，例如 integrate/argo-next' });
    const baseRecent = h('div.recent-chips', { role: 'group', 'aria-label': '最近用过的基线', hidden: true });
    const paintBases = () => recentChips(baseRecent, recentBasesFor([repo.value], focus.hostID), (v) => { base.value = v; base.focus(); });
    repo.addEventListener('change', paintBases);
    paintBases();
    const check = h('input.text', { id: 'race-check', type: 'text', spellcheck: 'false', placeholder: '可选：每个成员汇报完成后在它的工作树里运行，例如 go test ./...' });
    // FT43-02: the last 3 check commands per repository, as fill buttons.
    const checkChips = h('div.recent-chips', { role: 'group', 'aria-label': '最近用过的检查命令', hidden: true });
    const checksKey = recentChecksKey(focus.hostID);
    const paintChecks = () => recentChips(checkChips, recentFor(store.get(checksKey, {}), [repo.value]), (v) => { check.value = v; check.focus(); });
    repo.addEventListener('change', paintChecks);
    paintChecks();
    const err = h('div.error-text', { role: 'alert' });
    const recent = store.get(recentKey(focus.hostID), []);
    const recents = recent.length ? h('div.race-recent', h('span.hint', '最近：'), recent.map((id) => h('button.btn.sm', { type: 'button', title: `打开 ${id} 的对比`, onclick: () => { startCtl?.close(null); openRaceCompare(id, focus.hostID); } }, id))) : null;
    let busy = false, startCtl = null;
    const submit = async () => {
      if (busy) return false;
      let body;
      try {
        const leadRun = stillFocused(focus)
          ? [...app.agents.values()].find((a) => a.leader && contextOfRun(a.run) === app.ui.ctx)?.run
          : openLeadRun;
        body = R.startBody({ workspace: focus.wsID, repo: repo.value, prompt: prompt.value, mode: mode(), clis: boxes.filter((b) => b.checked).map((b) => b.value), role: roleSel.value, count: copies.value, base: base.value, check: check.value, autonomy: autonomy.value, name: R.raceName(), run: leadRun });
      } catch (e) { showError(err, e); return false; }
      busy = true; err.textContent = '正在创建工作树并启动…';
      try {
        const v = await startApi.startRace(body);
        rememberRace(v.id, focus.hostID);
        store.set(LAST_AUTONOMY_KEY, rememberAutonomy(store.get(LAST_AUTONOMY_KEY, {}), 'race', body.autonomy));
        if (check.value.trim()) store.set(checksKey, rememberValue(store.get(checksKey, {}), [repo.value], check.value, 3));
        if (body.base) rememberBase([repo.value], body.base, focus.hostID);
        return v;
      } catch (e) { showError(err, e, '启动失败：'); busy = false; return false; }
    };
    const v = await modal({
      title: '同题对比', center: true, draftKey: 'race',
      // FT135-03: finished after 「后台继续」: the user went back to work and the
      // members only just started, so no dialog over the screen, only a toast.
      onLate: (late) => { if (late?.id) toast(startedText(late), '', { action: { label: '打开对比', run: () => openRaceCompare(late.id, focus.hostID) } }); },
      body: h('div.race-start',
        h('p.hint', '同一个任务交给几个成员（不同 CLI，或同一个角色跑几份），各自在独立工作树和分支（race/<名>/<成员>）里写一版，之后对比、选一个保留。'),
        h('div.form-row', h('label', { for: 'race-repo' }, '仓库'), repo),
        h('div.form-row', h('label', { for: 'race-prompt' }, '提示词'), prompt),
        h('div.form-row', h('label', '成员'), modes),
        clisRow, roleRow, count,
        h('div.form-row', h('label', { for: 'race-base' }, '基线（可选）'), base, baseRecent),
        h('div.race-cols',
          h('div.form-row', h('label', { for: 'race-check' }, '检查命令'), check, checkChips),
          h('div.form-row', h('label', { for: 'race-autonomy' }, AUTONOMY_FIELD), autonomy, lastNote)),
        recents, err),
      buttons: [{ label: '取消', value: null }, { label: '开始', primary: true, onClick: submit }],
      // 「最近」 leaves for another race: whatever was typed stays in the 'race' draft.
      init: (ctl) => { startCtl = ctl; ctl.box.classList.add('race-start-dialog'); setTimeout(() => prompt.focus(), 0); },
    });
    if (v?.id) { toast(startedText(v)); openRaceCompare(v.id, focus.hostID); }
  } finally { disposed = true; starting = false; }
}

const RECENT_CHECKS = 'loom.race.recentChecks';
const recentChecksKey = (hostID = activeHostID()) => storageSlot(RECENT_CHECKS, hostID);

register('raceStart', {
  title: '同题对比…', run: () => openRaceStart(), icon: 'branch', category: 'Agent',
  enabled: () => !!app.ws,
});

// ---------- team card grouping ----------
memberOrder.push((records) => R.groupRaceMembers(records));
memberGroups.push((m, records) => {
  const g = R.raceGroupOf(records, m);
  if (!g) return null;
  ensureStylesheet('race', asset('/css/race.css'));
  const header = h('div.race-group-head',
    h('span.race-title', icon('branch'), g.label), h('span.sub', `${g.count} 个成员`),
    h('button.btn.sm', { type: 'button', title: '对比这几个成员的结果', 'aria-label': `对比 ${g.id}`, onclick: (e) => { e.stopPropagation(); openRaceCompare(g.id); } }, '对比'));
  return { key: g.key, label: g.label, header };
});

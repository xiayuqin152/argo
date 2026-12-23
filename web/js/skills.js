import { h, icon, put } from './util.js';
import { apiFor } from './api.js';
import { app, focusRef, stillFocused } from './state.js';
import { hostView } from './hosts.js';
import { fullText } from './time-text.js';
import { registerPaneType, addPane, allPanes, revealPane, notePaneFocus, closePane } from './terminals.js';
import { createPaneCloseButton } from './pane-close.js';
import { openFileView } from './file-view.js';
import { cachedProfiles, refreshProfiles } from './profiles-cache.js';
import { skillSelection, skillQuery, skillRootLabel, runnableFiles, skillVersion } from './skills-model.js';
import { sessionHomeLabel } from './clis.js';

export function openSkills() {
  if (!app.wsId || !app.ui.ctx) return false;
  const key = `skills:${app.wsId}`;
  const pane = allPanes().find((p) => p.key === key) || addPane({ k: 'skills', id: app.wsId }, { ctx: app.ui.ctx });
  if (pane) revealPane(key, { focus: true });
  return !!pane;
}

function createSkills(leaf, ctx) {
  const at = { ...focusRef(), wsID: leaf.id }, api = apiFor(at.hostID), key = `skills:${leaf.id}`;
  let disposed = false, generation = 0, ctl, selected = '', busy = false, profiles = cachedProfiles() || [];
  let rows = [], target = { scope: 'builtin' };
  const safe = () => !disposed && stillFocused(at);
  const status = h('p.skills-status', { role: 'status', 'aria-live': 'polite' });
  const list = h('div.skills-list', { role: 'list', 'aria-label': '技能列表' });
  const details = h('section.skills-details', { 'aria-label': '技能详情' });
  const argoHint = h('div.skills-argo-hint'); argoHint.hidden = true;
  const select = (label, options) => h('select.text', { 'aria-label': label, onchange: () => load() }, options.map(([value, label]) => h('option', { value }, label)));
  const scope = select('技能范围', [['builtin', '内置'], ['global', '全局'], ['workspace', '工作区']]);
  const cli = select('技能 CLI', [['claude', 'Claude'], ['codex', 'Codex'], ['gemini', 'Gemini'], ['agents', '共享 .agents']]);
  const root = select('技能工作区目录', (app.ws?.roots || []).map((r) => [r.path, r.path]));
  const profile = select('技能 CLI 配置', [['', '默认 CLI 目录']]);
  const toolbar = h('div.skills-toolbar', h('strong', '技能中心'), scope, cli, root, profile,
    h('button.btn.sm', { type: 'button', onclick: () => load() }, '刷新'),
    h('button.btn.sm.primary', { type: 'button', onclick: () => installForm() }, '安装技能'),
    createPaneCloseButton(() => closePane(key)));
  const chosen = () => skillSelection(scope.value, cli.value, at.wsID, root.value, profile.value);
  const message = (e) => { if (safe()) status.textContent = e.message; };
  const selectionLabel = (t) => `${hostView(at.hostID)?.name || at.hostID} · ${t.cli || '内置'} · ${skillRootLabel(t)}`;
  const button = (label, action, className = '') => h(`button.btn.sm${className}`, { type: 'button', onclick: action }, label);

  function updateProfiles() {
    const before = profile.value;
    profile.replaceChildren(h('option', { value: '' }, '默认 CLI 目录'), ...profiles.filter((p) => (p.skillCLI || p.engine) === cli.value).map((p) => h('option', { value: p.name }, p.name)));
    if ([...profile.options].some((o) => o.value === before)) profile.value = before;
    profile.hidden = scope.value !== 'global' || cli.value === 'agents';
  }
  function showFile(p, f, review) {
    if (!safe()) return;
    const skill = { ...(review ? { review: review.id } : { target: chosen(), name: p.name }), file: f.path, binary: f.binary };
    const path = review ? `/skills-preview/${review.id}/${f.path}` : p.source.startsWith('/') ? `${p.source}/${f.path}` : `/skills-builtin/${p.name}/${f.path}`;
    openFileView({ ws: at.wsID, hostID: at.hostID, path, skill, ctx });
  }
  function fileList(p, files, review) {
    return h('ul.skills-files', ...files.map((f) => h('li', button(f.path, () => showFile(p, f, review)), h('span.sub', `${f.size} 字节${f.reason ? ` · ${f.reason}` : ''}`))));
  }
  function paintRows() {
    list.replaceChildren(h('div.skills-group', selectionLabel(target)), ...rows.map((p) => h('button.skills-row', {
      type: 'button', role: 'listitem', dataset: { skill: p.name }, class: p.name === selected ? 'selected' : '', onclick: () => detail(p),
    }, h('strong', p.name), h('span.sub', p.problem || `${skillVersion(p)} · ${runnableFiles(p).length} 个可执行相关文件`), h('span.sub', p.source))));
    if (!rows.length) list.append(h('p.hint', '所选目录暂无技能。'));
  }
  async function detail(p) {
    ctl?.abort(); ctl = new AbortController(); const seq = ++generation;
    selected = p.name; paintRows();
    if (p.problem) { details.replaceChildren(h('h3', p.name), h('p', p.problem)); return; }
    status.textContent = '读取技能详情…';
    try {
      const d = await api.skillShow(skillQuery(chosen(), p.name), ctl.signal);
      if (!safe() || seq !== generation) return;
      const skill = d.skill, homes = (d.profileHomes || []).filter((p) => p.visible);
      put(details, h('h3', skill.name), h('p.skills-location', skill.source), h('p', `版本：${skillVersion(skill)}`),
        h('p', `可见的 CLI 配置：${skill.profiles.join('、') || '无匹配的 CLI 配置'}`),
        ...homes.map((p) => h('p.hint', `${p.name}：${sessionHomeLabel(p.home, p.source)}`)),
        h('h4', '可执行相关文件'), h('p.hint', '脚本、二进制和 hooks 可能被 CLI 或技能指令调用。Argo 仅预览与复制文件。'),
        runnableFiles(skill).length ? fileList(skill, runnableFiles(skill)) : h('p.hint', '未发现脚本、二进制或 hooks。'),
        h('details', h('summary', `全部文件（${skill.files.length}）`), fileList(skill, skill.files)),
        target.scope === 'builtin' ? null : h('div.skills-actions', button('从来源更新', () => installForm(skill)), button('卸载技能', () => uninstallForm(skill), '.danger')),
        h('h4', '安装历史'),
        ...(d.history.length ? [...d.history].reverse().map((r) => h('div.skills-history', `${fullText(r.at)} · ${r.action === 'rollback' ? '回滚' : r.action === 'uninstall' ? '卸载' : '安装 / 更新'} · ${skillVersion(r)}`, h('div.sub', r.source.path || '内置'))) : [h('p.hint', '暂无 Argo 安装记录。')]),
        d.history.at(-1)?.previous ? button('预览回滚到上一版', () => prepareRollback(skill)) : null);
      status.textContent = '';
    } catch (e) { if (e.name !== 'AbortError' && seq === generation) message(e); }
  }
  function paintArgoHint(targets, problems = []) {
    argoHint.hidden = targets.length === 0 && problems.length === 0;
    put(argoHint,
      targets.length ? h('span', `${targets.length} 个 CLI 技能目录缺少 argo-cli`) : null,
      targets.length ? button('预览并安装', () => previewArgoCLI(), '.primary') : null,
      problems.length ? h('span.skills-argo-problems', `argo-cli 检查有 ${problems.length} 项问题：${problems.map((p) => `${p.profile}：${p.reason}`).join('；')}`) : null);
  }
  function paintArgoHintFailure(e) {
    argoHint.hidden = false;
    argoHint.replaceChildren(h('span.skills-argo-problems', `argo-cli 检查失败：${e.message}`));
  }
  async function loadArgoHint(signal, seq) {
    try {
      const hint = await api.skillArgoMissing(signal);
      if (safe() && seq === generation) paintArgoHint(hint.targets, hint.problems);
    } catch (e) { if (e.name !== 'AbortError' && safe() && seq === generation) paintArgoHintFailure(e); }
  }
  async function previewArgoCLI() {
    if (busy || !safe()) return;
    busy = true; const seq = ++generation; ctl?.abort(); ctl = new AbortController();
    toolbar.querySelectorAll('select,button').forEach((e) => { e.disabled = true; });
    argoHint.querySelectorAll('button').forEach((e) => { e.disabled = true; });
    status.textContent = '为所有缺失目录准备安全预览…';
    try {
      const d = await api.skillArgoPreview(ctl.signal);
      if (!safe() || seq !== generation) return;
      if (!d.reviews.length) { await load(); return; }
      status.textContent = ''; paintArgoCLIReviews(d.reviews);
    } catch (e) { if (e.name !== 'AbortError' && seq === generation) message(e); }
    finally {
      busy = false;
      if (!disposed) {
        toolbar.querySelectorAll('select,button').forEach((e) => { e.disabled = false; });
        argoHint.querySelectorAll('button').forEach((e) => { e.disabled = false; });
      }
    }
  }
  function paintArgoCLIReviews(reviews) {
    const first = reviews[0], run = runnableFiles(first.package);
    const accepted = h('input', { type: 'checkbox', 'aria-label': '确认批量技能安装目标与文件', onchange: () => { apply.disabled = !accepted.checked; } });
    const apply = button(`确认安装到 ${reviews.length} 个目录`, async () => {
      if (!accepted.checked || busy || !safe()) return;
      busy = true; apply.disabled = true; toolbar.querySelectorAll('select,button').forEach((e) => { e.disabled = true; });
      status.textContent = '逐个备份并写入已审查目标…';
      try {
        const result = await api.skillArgoInstall(reviews.map((r) => r.id));
        if (safe()) {
          await load();
          details.replaceChildren(h('h3', 'argo-cli 批量安装结果'),
            ...result.records.map((r) => h('p', `已安装：${r.target.root}`)),
            ...result.failures.map((f) => h('p', `未写入 ${f.root}：${f.error}`)));
          status.textContent = result.failures.length ? `已安装 ${result.records.length} 个，${result.failures.length} 个目标未写入。` : `已安装到 ${result.records.length} 个 CLI 技能目录。`;
        }
      } catch (e) { message(e); }
      finally { busy = false; if (!disposed) { apply.disabled = !accepted.checked; toolbar.querySelectorAll('select,button').forEach((e) => { e.disabled = false; }); } }
    }, '.primary'); apply.disabled = true;
    details.replaceChildren(h('h3', 'argo-cli 批量安装安全预览'),
      h('p', `以下 ${reviews.length} 个目标共用同一份内置技能快照；只有确认后才写入。`),
      h('ul.skills-uninstall-list', ...reviews.map((r) => h('li', h('code', selectionLabel(r.target))))),
      h('p', `版本：${skillVersion(first.package)}`),
      h('h4', `Review files that can run · ${run.length} 个文件`),
      run.length ? fileList(first.package, run, first) : h('p.hint', '未发现脚本、二进制或 hooks。'),
      h('details', h('summary', `全部文件（${first.package.files.length}）`), fileList(first.package, first.package.files, first)),
      h('p.hint', '点击文件在只读标签查看。每个目标沿用独立的冲突检查、备份与安装记录；失败目标会单独列出。'),
      h('label.skills-accept', accepted, `我已审查文件并确认这 ${reviews.length} 个安装目标`), apply);
  }
  function installForm(p) {
    if (!safe() || busy) return;
    ctl?.abort(); ++generation;
    if (scope.value === 'builtin') { details.replaceChildren(h('h3', '选择安装目标'), h('p', '先在上方选择全局或工作区，以及一个 CLI，再点击安装技能。')); return; }
    const t = chosen();
    const input = (label, value, placeholder) => h('label.skills-field', h('span', label), h('input.text', { 'aria-label': label, value, placeholder, spellcheck: 'false', dataset: { localEnter: '1' } }));
    const kind = h('select.text', { 'aria-label': '技能来源类型' }, [['local', '本地目录'], ['git', 'Git 地址'], ['builtin', '内置 argo-cli']].map(([value, text]) => h('option', { value }, text)));
    const nameLabel = input('技能目录名', p?.name || '', 'my-skill'), sourceLabel = input('技能来源', '', '/absolute/path 或 https://…/repo.git'), subdirLabel = input('Git 子目录', '', 'skills/my-skill（可选）');
    const name = nameLabel.querySelector('input'), source = sourceLabel.querySelector('input'), subdir = subdirLabel.querySelector('input');
    const reviewBox = h('div.skills-review');
    const form = h('form.skills-install', { onsubmit: async (e) => {
      e.preventDefault(); if (busy) return;
      busy = true; const seq = ++generation; ctl = new AbortController();
      setBusy(true); reviewBox.replaceChildren(); status.textContent = '准备安全预览…';
      try {
        const r = await api.skillPreview({ target: t, name: name.value.trim(), source: { kind: kind.value, path: source.value.trim(), subdir: subdir.value.trim() } }, ctl.signal);
        if (safe() && seq === generation) { status.textContent = ''; paintReview(r, reviewBox); }
      } catch (e) { if (e.name !== 'AbortError' && seq === generation) message(e); }
      finally { busy = false; setBusy(false); }
    } }, h('h3', p ? `更新 ${p.name}` : '安装技能'), h('p.hint', '只将选中技能复制到下方目标。Git 仓库含多个技能时，指定直接包含 SKILL.md 的子目录。'),
    h('label.skills-field', h('span', '来源类型'), kind), nameLabel, sourceLabel, subdirLabel,
    h('p.skills-location', `安装目标：${selectionLabel(target)} / ${p?.name || '技能目录名'}`), h('button.btn.primary', { type: 'submit' }, '预览安装文件'));
    function setBusy(on) {
      form.querySelectorAll('input,select,button').forEach((e) => { e.disabled = on; }); toolbar.querySelectorAll('select,button').forEach((e) => { e.disabled = on; });
      if (!on) { source.disabled = kind.value === 'builtin'; subdir.disabled = kind.value !== 'git'; }
    }
    form.addEventListener('input', () => reviewBox.replaceChildren());
    kind.addEventListener('change', () => {
      reviewBox.replaceChildren(); source.disabled = kind.value === 'builtin'; subdir.disabled = kind.value !== 'git';
      if (kind.value === 'builtin') name.value = 'argo-cli';
    });
    subdir.disabled = true;
    details.replaceChildren(form, reviewBox); name.focus();
  }
  async function prepareRollback(p) {
    if (busy || !safe()) return;
    busy = true; const seq = ++generation; ctl?.abort(); ctl = new AbortController(); status.textContent = '准备回滚预览…';
    try {
      const r = await api.skillRollback({ target: chosen(), name: p.name, source: { kind: 'local', path: '' } }, ctl.signal);
      if (safe() && seq === generation) { status.textContent = ''; details.replaceChildren(); paintReview(r, details); }
    } catch (e) { if (e.name !== 'AbortError') message(e); }
    finally { busy = false; }
  }
  function uninstallForm(p) {
    if (!safe() || busy) return;
    ctl?.abort(); ++generation;
    const t = chosen();
    const skillDir = p.source || `${t.root}/${p.name}`;
    const accepted = h('input', { type: 'checkbox', 'aria-label': '确认删除技能目录与备份' });
    const apply = button('确认卸载', async () => {
      if (!accepted.checked || busy || !safe()) return;
      busy = true; apply.disabled = true; toolbar.querySelectorAll('select,button').forEach((e) => { e.disabled = true; });
      status.textContent = '删除技能目录、版本备份和未应用预览…';
      try {
        await api.skillUninstall({ target: t, name: p.name });
        if (safe()) { await load(); status.textContent = '已卸载，技能目录与该技能的备份、预览均已删除。'; }
      } catch (e) { message(e); }
      finally { busy = false; if (!disposed) { apply.disabled = !accepted.checked; toolbar.querySelectorAll('select,button').forEach((e) => { e.disabled = false; }); } }
    }, '.danger'); apply.disabled = true;
    accepted.addEventListener('change', () => { apply.disabled = !accepted.checked; });
    details.replaceChildren(h('h3', `卸载 ${p.name}`),
      h('p.hint', '卸载是破坏性操作，会永久删除以下内容，且不进入回收站：'),
      h('ul.skills-uninstall-list',
        h('li', '技能目录：', h('code', skillDir)),
        h('li', '该技能在 Argo 状态目录下的最近 5 个版本备份（versions）'),
        h('li', '该技能尚未应用的安装预览（reviews）')),
      h('p.hint', '安装历史记录会保留一条「卸载」登记；回滚不是卸载，需要彻底删除时才用本操作。'),
      h('label.skills-accept', accepted, `我确认删除 ${p.name} 的目录、备份和预览`), apply);
  }
  function paintReview(r, box) {
    const run = runnableFiles(r.package);
    const accepted = h('input', { type: 'checkbox', 'aria-label': '确认技能安装目标与文件', onchange: () => { apply.disabled = !accepted.checked; } });
    const apply = button(r.action === 'rollback' ? '确认回滚' : '确认安装', async () => {
      if (!accepted.checked || busy || !safe()) return;
      busy = true; apply.disabled = true; toolbar.querySelectorAll('select,button').forEach((e) => { e.disabled = true; });
      status.textContent = '备份并写入选定目标…';
      try {
        await api.skillInstall(r.id);
        if (safe()) { await load(); status.textContent = '已写入选定目标，备份与安装记录已保存。'; }
      } catch (e) { message(e); }
      finally { busy = false; if (!disposed) { apply.disabled = !accepted.checked; toolbar.querySelectorAll('select,button').forEach((e) => { e.disabled = false; }); } }
    }, '.primary'); apply.disabled = true;
    box.replaceChildren(h('h3', r.action === 'rollback' ? '回滚安全预览' : '安装安全预览'),
      h('p.skills-location', `目标：${selectionLabel(r.target)} / ${r.name}`), h('p', `版本：${skillVersion(r.package)}`),
      h('h4', `Review files that can run · ${run.length} 个文件`),
      run.length ? fileList(r.package, run, r) : h('p.hint', '未发现脚本、二进制或 hooks。'),
      h('details', h('summary', `全部文件（${r.package.files.length}）`), fileList(r.package, r.package.files, r)),
      h('p.hint', '点击文件在只读标签查看。写入前备份现有版本；Argo 不运行技能代码。'),
      h('label.skills-accept', accepted, '我已审查文件并确认此安装目标'), apply);
  }
  async function load() {
    if (!safe()) return;
    ctl?.abort(); ctl = new AbortController(); const seq = ++generation;
    cli.disabled = scope.value === 'builtin'; root.hidden = scope.value !== 'workspace'; updateProfiles();
    selected = ''; details.replaceChildren(h('p.hint', '选择技能查看文件、版本和安装历史。'));
    status.textContent = '读取所选目录…';
    void loadArgoHint(ctl.signal, seq);
    try {
      const d = await api.skills(skillQuery(chosen()), ctl.signal);
      if (!safe() || seq !== generation) return;
      rows = d.skills; target = d.target; paintRows(); status.textContent = `已列出 ${rows.length} 个技能 · argo-cli 提示按已检测 CLI 检查`;
    } catch (e) { if (e.name !== 'AbortError' && seq === generation) { rows = []; list.replaceChildren(); message(e); } }
  }
  const el = h('div.pane.skills-pane', { dataset: { pane: key } }, toolbar, argoHint, status, h('div.skills-columns', list, details));
  el.addEventListener('focusin', () => notePaneFocus(key));
  refreshProfiles().then((p) => { if (safe()) { profiles = p; updateProfiles(); } }).catch(message);
  queueMicrotask(load);
  return { kind: 'skills', id: leaf.id, key, ctx, el, label: () => '技能中心', logo: () => icon('files'), status: () => null,
    update() {}, refit() {}, ensureOpen() {}, focus() { scope.focus({ preventScroll: true }); notePaneFocus(key); },
    dispose() { disposed = true; generation++; ctl?.abort(); } };
}
registerPaneType('skills', { create: (leaf, ctx) => leaf.id === app.wsId ? createSkills(leaf, ctx) : null });

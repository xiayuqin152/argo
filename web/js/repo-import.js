import { h } from './util.js';
import { RepoSelection, repoScanSummary } from './repo-import-model.js';

// The surrounding new-project dialog owns host selection and registration.
// This panel owns only cancellable filesystem work on that captured host.
export function repoImportPanel({ path, getApi, onMode }) {
  const selection = new RepoSelection();
  let ctl, clonedPath = '', busy = false;
  const mode = h('select.text', { id: 'np-source', 'aria-label': '仓库接入方式' },
    h('option', { value: 'existing' }, '现有目录'), h('option', { value: 'clone' }, '从 URL 克隆'), h('option', { value: 'scan' }, '从文件夹导入'));
  const url = h('input.text.code', { id: 'np-url', 'aria-label': 'Git URL', placeholder: 'https://…/repo.git 或 git@host:repo.git', autocomplete: 'off', spellcheck: 'false' });
  const depth = h('input.text', { id: 'np-depth', type: 'number', min: 1, max: 10, value: 3, 'aria-label': '扫描深度' });
  const limit = h('input.text', { id: 'np-limit', type: 'number', min: 1, max: 1000, value: 200, 'aria-label': '仓库数量上限' });
  const seconds = h('input.text', { id: 'np-seconds', type: 'number', min: 1, max: 30, value: 10, 'aria-label': '扫描时限（秒）' });
  const group = h('select.text', { id: 'np-group', 'aria-label': '仓库分组' }, h('option', { value: 'together' }, '加入同一个 Project'), h('option', { value: 'separate' }, '分别新建 Project'));
  const status = h('div.hint', { id: 'np-repo-status', role: 'status', 'aria-live': 'polite' });
  const warnings = h('details', { hidden: true }, h('summary', '跳过的目录'), h('pre'));
  const results = h('div.repo-import-results', { id: 'np-repositories', role: 'group', 'aria-label': '发现的仓库' });
  const all = h('button.btn.sm', { type: 'button', onclick: () => {
    for (const input of results.querySelectorAll('input')) { input.checked = true; selection.check(input.value, true); }
  } }, '全选');
  const stop = h('button.btn.sm', { type: 'button', hidden: true, onclick: () => ctl?.abort() }, '停止');
  const start = h('button.btn.sm', { id: 'np-repo-start', type: 'button', onclick: () => run() });
  const cloneFields = h('div.form-row', h('label', { for: 'np-url' }, 'Git / Codebase URL'), url,
    h('div.hint', '克隆到父目录/仓库名；不覆盖已有目录，不递归 submodule。'));
  const scanFields = h('div',
    h('div.repo-import-limits', h('label', '深度', depth), h('label', '数量', limit), h('label', '时限（秒）', seconds)),
    h('div.form-row', h('label', { for: 'np-group' }, '导入方式'), group), all, results, warnings);
  const operation = h('div', cloneFields, h('div.path-field', start, stop), status, scanFields,
    h('div.hint', '发现与克隆不会授予信任。加入项目后仍沿用现有信任提示，展示仓库脚本和 MCP 配置。'));
  const controls = [mode, path, url, depth, limit, seconds, group];
  const show = () => {
    operation.hidden = mode.value === 'existing';
    cloneFields.hidden = mode.value !== 'clone'; scanFields.hidden = mode.value !== 'scan';
    start.textContent = mode.value === 'clone' ? '克隆' : '扫描';
    onMode(mode.value);
  };
  const reset = () => {
    ctl?.abort(); ctl = null; busy = false; clonedPath = ''; selection.reset();
    results.replaceChildren(); status.textContent = ''; warnings.hidden = true;
    for (const field of controls) field.disabled = false;
    stop.hidden = true; start.disabled = false;
  };
  const add = (generation, repo) => {
    if (!selection.add(generation, repo)) return;
    const input = h('input', { type: 'checkbox', value: repo.path, 'aria-label': repo.path, onchange: () => selection.check(repo.path, input.checked) });
    results.append(h('label.repo-import-item', input, h('span.code', repo.path)));
  };
  async function run() {
    if (busy) return;
    reset();
    const generation = selection.generation, mine = ctl = new AbortController();
    const kind = mode.value, parent = path.value;
    busy = true; start.disabled = true; stop.hidden = false;
    for (const field of controls) field.disabled = true;
    status.textContent = kind === 'clone' ? '正在克隆…' : '正在扫描…';
    try {
      const api = getApi();
      if (kind === 'clone') {
        const result = await api.cloneRepository({ url: url.value, parent }, { signal: mine.signal,
          onEvent: (event) => { if (ctl === mine && event.type === 'progress') status.textContent = event.message; } });
        if (ctl !== mine) return;
        clonedPath = result.path; status.textContent = `已克隆：${result.path}。点击「创建」加入项目。`;
      } else {
        const result = await api.scanRepositories({ path: parent, depth: Number(depth.value), limit: Number(limit.value), timeoutMs: Number(seconds.value) * 1000 },
          { signal: mine.signal, onEvent: (event) => { if (ctl === mine && event.type === 'repository') add(generation, event.repository); } });
        if (ctl !== mine) return;
        result.repositories.forEach((repo) => add(generation, repo)); status.textContent = repoScanSummary(result);
        warnings.hidden = !result.warnings.length; warnings.querySelector('pre').textContent = result.warnings.join('\n');
      }
    } catch (error) {
      if (ctl !== mine) return;
      status.textContent = mine.signal.aborted ? (kind === 'clone' ? '已取消克隆，正在由服务端清理本次半成品。' : '扫描已停止，可勾选已经发现的仓库。') : error.message;
    } finally {
      if (ctl === mine) {
        busy = false; ctl = null; start.disabled = false; stop.hidden = true;
        for (const field of controls) field.disabled = false;
      }
    }
  }
  mode.addEventListener('change', () => { reset(); show(); });
  path.addEventListener('input', reset); url.addEventListener('input', reset);
  depth.addEventListener('input', reset); limit.addEventListener('input', reset); seconds.addEventListener('input', reset);
  show();
  return { source: h('div.form-row', h('label', { for: 'np-source' }, '接入方式'), mode), body: operation, reset,
    paths() {
      if (busy) throw new Error('请先等待操作完成或停止');
      if (mode.value === 'existing') return [path.value];
      if (mode.value === 'clone') { if (!clonedPath) throw new Error('请先克隆仓库'); return [clonedPath]; }
      const paths = selection.paths(); if (!paths.length) throw new Error('请勾选要导入的仓库'); return paths;
    },
    get separate() { return mode.value === 'scan' && group.value === 'separate'; },
    get mode() { return mode.value; },
    dispose() { reset(); path.removeEventListener('input', reset); },
  };
}

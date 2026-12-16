import { asset, basename, bus, ensureStylesheet, h, icon, joinPath } from './util.js';
import { activeHostID } from './host-client.js';
import { app } from './state.js';
import { apiFor } from './api.js';
import { modal } from './ui.js';
import { openLocalPath } from './file-links.js';
import { changeLines } from './change-lines.js';

const statusText = { A: '新增', M: '修改', D: '删除', R: '重命名', C: '复制', T: '类型变更', U: '冲突', '?': '未跟踪' };

function numbers(counts) {
  return counts && h('span.change-counts',
    h('span.added', `+${counts.added}`), h('span.removed', `−${counts.removed}`));
}

function patchView(edit, open) {
  const lines = changeLines(edit.patch);
  const numbered = /^@@ -\d+(?:,\d+)? \+\d+(?:,\d+)? @@/m.test(edit.patch);
  const code = h('div.change-code', { role: 'region', 'aria-label': '文件差异', tabIndex: 0,
    dataset: { numbered },
    onclick: e => {
      const line = e.target.closest('button[data-line]')?.dataset.line;
      if (line) open(Number(line));
    },
  });
  const next = h('button.btn.sm.change-more', { type: 'button', onclick: append }, '显示后续差异');
  let row = lines.next();
  function append() {
    const fragment = document.createDocumentFragment();
    const focused = document.activeElement === next;
    let first;
    for (let i = 0; !row.done && i < 350; i++, row = lines.next()) {
      const { text, oldLine, newLine, kind } = row.value;
      const line = newLine && open
        ? h('button.change-lineno', { type: 'button', dataset: { line: newLine }, title: `打开当前文件第 ${newLine} 行` }, String(newLine))
        : h('span.change-lineno', newLine || '');
      const node = h('div.change-line', { dataset: { kind } },
        h('span.change-lineno', oldLine || ''), line, h('span.change-text', text || ' '));
      fragment.append(node);
      first ??= node;
    }
    next.hidden = row.done;
    code.append(fragment);
    if (focused) {
      if (next.hidden) code.focus({ preventScroll: true });
      first?.scrollIntoView({ block: 'nearest' });
    }
  }
  append();
  return h('div.change-patch', code, next);
}

function fileRow(file, select) {
  const { path, status, counts } = file;
  const name = basename(path);
  const dir = path.slice(0, -name.length).replace(/\/$/, '');
  return h('button.change-file', { type: 'button', title: path, onclick: select, dataset: { status } },
    h('span.change-mark', { 'aria-label': statusText[status] || '修改' }, status),
    h('span.change-name', h('bdi', name), dir ? h('small', dir) : null), numbers(counts));
}

function status(message, retry = null) {
  return h('div.change-empty', { role: 'status' }, h('p', message),
    retry ? h('button.btn.sm', { type: 'button', onclick: retry }, '重试') : null);
}

// Both the immutable transcript and the live Git view select a single file.
// Opening a summary never builds the DOM for every patch in the turn.
class ChangeView {
  constructor(source) {
    this.source = source;
    this.bar = h('div.change-bar');
    this.summary = h('div.change-summary');
    this.notice = h('div.change-note', { role: 'status' });
    this.nav = h('div.change-nav', { role: 'group', 'aria-label': '改动文件' });
    this.detail = h('div.change-detail');
    this.content = h('div.change-content', this.nav, this.detail);
    this.body = h('div.change-body', this.bar, this.summary, this.notice, this.content);
  }
  current() {
    return this.source.hostID === activeHostID() && this.source.ws === app.wsId && this.source.ctx === app.ui.ctx;
  }
  show(title, load) {
    if (!this.current()) return;
    ensureStylesheet('change-view', asset('/css/change-view.css'));
    const closeOnSwitch = () => { if (!this.current()) this.dialog.close(null, { restoreFocus: false }); };
    const off = [];
    return modal({
      title, center: true, body: this.body,
      init: ctl => {
        this.dialog = ctl;
        ctl.box.classList.add('change-dialog');
        for (const event of ['host', 'workspace', 'context']) off.push(bus.on(event, closeOnSwitch));
        load();
      },
      onDispose: () => {
        for (const fn of off) fn();
        this.listRead?.abort();
        this.fileRead?.abort();
      },
    });
  }
  list({ files, counts }, description, empty) {
    this.fileRead?.abort();
    this.summary.replaceChildren(h('span', `${files.length} 个文件`), numbers(counts) || '', h('span.change-scope', description));
    this.nav.hidden = !files.length;
    this.nav.replaceChildren();
    if (!files.length) {
      this.detail.replaceChildren(status(empty));
      return;
    }
    const list = h('div.change-list');
    const choose = (i) => {
      this.selected?.removeAttribute('aria-current');
      this.selected = rows[i];
      this.selected.setAttribute('aria-current', 'true');
      this.select(files[i]);
    };
    const rows = files.map((file, i) => fileRow(file, () => choose(i)));
    list.append(...rows);
    list.addEventListener('keydown', event => {
      if (event.key !== 'ArrowDown' && event.key !== 'ArrowUp') return;
      event.preventDefault();
      const step = event.key === 'ArrowUp' ? -1 : 1;
      let i = rows.indexOf(event.target);
      do { i += step; } while (rows[i]?.hidden);
      if (rows[i]) { rows[i].focus(); choose(i); }
    });
    if (rows.length > 8) {
      const filter = h('input.text.change-search', { type: 'search', placeholder: '筛选文件', 'aria-label': '筛选改动文件' });
      const none = status('没有匹配的文件');
      none.hidden = true;
      filter.addEventListener('input', () => {
        const query = filter.value.trim().toLowerCase();
        for (const [i, row] of rows.entries()) row.hidden = !files[i].path.toLowerCase().includes(query);
        const match = rows.findIndex(row => !row.hidden);
        none.hidden = match >= 0;
        if (match >= 0 && this.selected.hidden) choose(match);
      });
      this.nav.append(filter, none);
    }
    this.nav.append(list);
    const match = this.source.path && files.findIndex(f => f.absolute === this.source.path || f.path === this.source.path);
    choose(match > 0 ? match : 0);
  }
  showStatus(message, retry) {
    this.fileRead?.abort();
    this.summary.replaceChildren();
    this.nav.hidden = true;
    this.nav.replaceChildren();
    this.detail.replaceChildren(status(message, retry));
  }
  select(file) {
    this.fileRead?.abort();
    const open = file.open && file.status !== 'D' ? (line = 0) => {
      if (!this.current()) return;
      this.dialog.close(null, { restoreFocus: false });
      void openLocalPath({ ...this.source, path: file.absolute || file.path, line });
    } : null;
    const header = h('div.change-file-head', h('div.change-path',
      h('bdi', file.oldPath ? `${file.oldPath} → ${file.path}` : file.path),
      h('small', [statusText[file.status], file.savedAt && '你也改过', file.alsoBy?.length && '其他会话也改过',
        file.source === 'shell' && '由命令修改'].filter(Boolean).join(' · '))),
      open ? h('button.btn.sm', { type: 'button', onclick: () => open() }, '打开文件') : null);
    const body = h('div.change-scroll');
    this.detail.replaceChildren(header, body);
    const render = (edits) => {
      body.replaceChildren();
      let index = 0;
      function appendEdits() {
        const end = Math.min(index + 4, edits.length);
        for (; index < end; index++) {
          const edit = edits[index];
          if (edits.length > 1) body.append(h('div.change-step', `第 ${index + 1} 次编辑`, numbers(edit.counts)));
          if (edit.truncated) body.append(h('div.change-note', '差异过长，仅展示已保留的部分。'));
          if (edit.write) body.append(h('div.change-note', '写入内容，未记录之前的版本。'));
          if (edit.binary) body.append(status('二进制文件没有文本差异'));
          else if (edit.patch) body.append(patchView(edit, open));
          else body.append(status(edit.message || '只记录了文件名，没有可显示的文本差异。'));
        }
        if (index < edits.length) body.append(h('button.btn.sm.change-more', { type: 'button',
          onclick: e => {
            const previous = e.currentTarget.previousElementSibling;
            e.currentTarget.remove();
            appendEdits();
            const first = previous.nextElementSibling;
            first.tabIndex = -1;
            first.focus({ preventScroll: true });
            first.scrollIntoView({ block: 'nearest' });
          },
        }, `继续查看，剩余 ${edits.length - index} 次编辑`));
      }
      appendEdits();
    };
    if (file.edits) render(file.edits);
    else this.loadPatch(file, body, render);
  }
}

// Snapshot previews must not consult disk: the proposed contents may not
// have been written yet, or the original path may already have changed.
export async function openSnapshot(source) {
  const { createPatch } = await import('../vendor/code-editor/dist/patch.mjs');
  const view = new ChangeView(source);
  if (!view.current()) return;
  const { before, after, path, title } = source;
  const patch = before !== after ? createPatch(basename(path), before, after, '', '', { timeout: 80, maxEditLength: 6000 }) : '';
  view.show(title || '改动预览', () => {
    if (patch === undefined) {
      // A large rewrite can be expensive to align. Keep both exact texts.
      view.nav.hidden = true;
      view.summary.append('改动范围较大，分栏显示原文与建议内容');
      view.detail.append(h('div.change-originals', ...[['改动前', before], ['改动后', after]].map(([label, text]) =>
        h('section', h('b', label), h('pre', { tabIndex: 0 }, text)))));
      return;
    }
    view.list({ files: [{ path: basename(path), edits: [{ patch, message: '两份内容相同' }] }] }, '建议内容与原文对比');
  });
}

export function openTurnChanges(changes, source) {
  const view = new ChangeView(source);
  return view.show(changes.partial ? '这段记录中的文件改动' : '本轮文件改动', () => {
    view.dialog.box.classList.add('turn-change-dialog');
    view.list(changes, changes.partial ? '仅含已加载的编辑记录' : '来自本轮已完成的编辑');
  });
}

function comparisonCaption(compare) {
  if (compare.kind === 'worktree') return '包含已暂存、未暂存和未跟踪的文件';
  if (compare.kind === 'refs') return [compare.baseRef, compare.headRef].filter(Boolean).join(' → ');
  if (compare.kind === 'branch') return (compare.baseRef || '共同祖先') + ' → 当前工作区';
  const base = { snapshot: '会话开始时', edit: '首次编辑前', start: '会话开始时的提交', head: '当前提交' }[compare.inferred];
  return `${base || compare.baseRef || '比较起点'} → 当前工作区，可能含其他会话的修改`;
}

class GitChanges extends ChangeView {
  constructor(source, roots, preferred) {
    super(source);
    this.api = apiFor(source.hostID);
    this.roots = roots;
    this.preferred = preferred;
    this.kind = source.review?.mode || (source.commit ? 'refs' : source.run ? 'agent' : 'worktree');
    this.picker = h('select.text.change-repo', { 'aria-label': '选择 Git 仓库', onchange: () => this.load() });
    this.modes = h('div.change-modes', { role: 'group', 'aria-label': '比较范围' });
    if (source.run) {
      for (const [kind, label] of [['agent','本会话涉及'], ['worktree','工作区未提交']]) {
        this.modes.append(h('button', { type: 'button', 'aria-pressed': String(this.kind === kind), dataset: { kind }, onclick: () => {
          if (this.kind === kind) return;
          this.kind = kind;
          this.load();
        } }, label));
      }
    }
    this.bar.append(this.modes, this.picker, h('button.icon-btn.change-refresh', {
      type: 'button', title: '刷新仓库和改动', 'aria-label': '刷新仓库和改动', onclick: () => this.discover(),
    }, icon('refresh')));
  }
  async discover() {
    this.listRead?.abort();
    const read = this.listRead = new AbortController();
    const { ws, run } = this.source;
    const previous = this.picker.value;
    this.picker.disabled = this.picker.hidden = true;
    this.notice.textContent = '';
    this.showStatus('正在查找仓库…');
    let touched = [];
    if (run) {
      try {
        const result = await this.api.reviewAgentRepos(ws, run, read.signal);
        touched = result.repos || [];
      } catch (error) {
        if (read.signal.aborted || !this.current()) return;
        if (!this.roots.length) {
          this.showStatus(error.message, () => this.discover());
          return;
        }
        this.notice.textContent = `会话仓库列表读取失败，仅显示当前目录中的仓库。${error.message}`;
      }
    }
    if (read.signal.aborted || !this.current()) return;
    const repos = new Map();
    for (const entry of [...touched, ...this.roots]) {
      if (!repos.has(entry.repo)) repos.set(entry.repo, entry);
    }
    this.picker.replaceChildren();
    if (!repos.size) {
      this.showStatus('当前目录和会话中没有可比较的 Git 仓库。', () => this.discover());
      return;
    }
    const names = new Set(), duplicate = new Set();
    for (const { name } of repos.values()) {
      if (names.has(name)) duplicate.add(name);
      names.add(name);
    }
    for (const { repo, name } of repos.values()) {
      this.picker.append(h('option', { value: repo, title: repo }, !name || duplicate.has(name) ? repo : name));
    }
    this.picker.hidden = false;
    this.picker.disabled = repos.size === 1;
    this.picker.value = repos.has(previous) ? previous
      : (touched.find(r => r.repo === this.preferred && r.files)?.repo || touched[0]?.repo || this.preferred || this.roots[0].repo);
    this.load();
  }
  async load() {
    for (const option of this.modes.children) option.setAttribute('aria-pressed', String(option.dataset.kind === this.kind));
    const repo = this.picker.value;
    if (!repo || this.picker.hidden) return;
    this.picker.title = repo;
    this.listRead?.abort();
    const read = this.listRead = new AbortController();
    this.showStatus('正在读取改动…');
    const { ws, run, commit } = this.source;
    this.params = { ws, repo, kind: this.kind };
    if (this.kind === 'agent') this.params.run = run;
    const { review } = this.source;
    if (review?.base) this.params.base = review.base;
    if (review?.head) this.params.head = review.head;
    if (commit) Object.assign(this.params, { base: `${commit}^`, head: commit });
    try {
      const data = await this.api.reviewFiles(this.params, read.signal);
      if (read.signal.aborted || !this.current()) return;
      const files = (data.files || []).map(f => ({
        ...f, open: this.kind !== 'refs' && this.kind !== 'mr', absolute: joinPath(repo, f.path),
        counts: f.binary ? null : { added: f.added, removed: f.removed },
      }));
      this.list({ files, counts: files.length ? data.totals : null }, commit ? `提交 ${commit.slice(0, 10)}` : comparisonCaption(data.compare),
        commit ? '这次提交没有文件改动。' : this.kind === 'agent' ? '这个仓库没有本会话涉及的文件改动。' : '工作区没有未提交的改动。');
    } catch (error) {
      if (read.signal.aborted || !this.current()) return;
      this.showStatus(error.message, () => this.load());
    }
  }
  async loadPatch(file, body, render) {
    if (file.binary) { render([file]); return; }
    const read = this.fileRead = new AbortController();
    body.append(status('正在读取差异…'));
    try {
      const data = await this.api.reviewPatch({ ...this.params, path: file.path, status: file.status }, read.signal);
      if (read.signal.aborted || !this.current()) return;
      render([{ ...data, message: '没有文本差异，文件名或权限可能已改变。' }]);
    } catch (error) {
      if (read.signal.aborted || !this.current()) return;
      // A separately updated remote host may predate the patch route.
      // Missing routes have no API error body. Preserve real file errors.
      if (error.status === 404 && !error.body) body.replaceChildren(status('此主机还不支持逐文件差异。升级 Argo 服务端后即可查看。'));
      else body.replaceChildren(status(error.message, () => this.select(file)));
    }
  }
}

export function openGitChanges(source, repos, preferred) {
  const view = new GitChanges(source, repos, preferred);
  return view.show(source.title || (source.commit ? '提交改动' : '文件改动'), () => view.discover());
}

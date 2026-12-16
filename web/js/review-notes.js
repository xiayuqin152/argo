import { h, basename } from './util.js';
import { confirmDialog, modal, toastError } from './ui.js';
import { sendReviewNotes } from './review.js';
import { patchSelection } from './change-lines.js';

const button = (text, onclick) => h('button.btn.sm', { type: 'button', onclick }, text);
const sideName = side => side === 'old' ? '原文件' : '新文件';
const position = ({ side, startLine, endLine }) =>
  `${sideName(side)} · 第 ${startLine}${endLine > startLine ? '–' + endLine : ''} 行`;

// One instance per selected Git file. Recorded turns are immutable excerpts
// and have no reliable comparison or line anchors for a persistent thread.
export class ReviewNotes {
  constructor(view, file, signal) {
    this.view = view;
    this.api = view.api;
    this.file = file;
    this.signal = signal;
    const { ws, repo } = view.params;
    this.scope = { ws, repo };
    this.compare = view.compare;
    this.notes = [];
    this.panel = h('section.change-threads', { hidden: true, 'aria-label': '文件批注' });
    this.toggle = button('批注', () => this.expand(this.panel.hidden));
    this.toggle.setAttribute('aria-expanded', 'false');
    this.toggle.classList.add('change-notes-toggle');
    this.toggle.title = '查看或添加行批注';
    this.feedback = h('div.change-feedback', { role: 'status' });
    this.load();
  }
  current() { return !this.signal.aborted && this.view.current(); }
  expand(open) {
    this.panel.hidden = !open;
    this.toggle.setAttribute('aria-expanded', String(open));
  }
  async load() {
    const { oldPath, path } = this.file;
    const paths = oldPath && oldPath !== path ? [path, oldPath] : [path];
    const read = this.read = {};
    try {
      const lists = await Promise.all(paths.map(path => this.api.reviewNotes({ ...this.scope, path }, this.signal)));
      if (this.read !== read || !this.current()) return;
      this.notes = lists.flatMap(list => list || []).filter(n => n.path === path || n.side === 'old' && n.ref === this.compare.base);
      this.paint();
      if (this.notes.some(n => n.id === this.view.source.review?.note)) this.expand(true);
    } catch (error) {
      if (this.read !== read || !this.current()) return;
      this.panel.replaceChildren(h('span', '批注读取失败，' + error.message), button('重试', () => this.load()));
    }
  }
  paint() {
    const pending = this.notes.filter(n => n.status !== 'resolved');
    const current = this.view.source.review?.note;
    this.toggle.textContent = this.notes.length ? `批注 ${this.notes.length}` : '批注';
    const top = h('div.change-notes-head', h('strong', pending.length ? `${pending.length} 条未解决` : '文件批注'),
      button('添加批注', () => this.write()),
      pending.length ? button('请 Agent 修改', () => this.send(pending, 'fix')) : null);
    this.panel.replaceChildren(top, this.feedback);
    if (!this.notes.length) {
      this.panel.append(h('p.hint', '选择差异行左侧的 +，或指定行号添加批注。'));
      return;
    }
    const threads = [...this.notes].sort((a, b) => Number(b.id === current) - Number(a.id === current)
      || Number(a.status === 'resolved') - Number(b.status === 'resolved') || a.startLine - b.startLine);
    for (const n of threads) this.panel.append(this.thread(n));
  }
  thread(note) {
    const resolved = note.status === 'resolved';
    const { ws } = this.scope;
    const at = position(note);
    const sameVersion = (note.ref || '') === (note.side === 'old' ? this.compare.base : this.compare.head);
    const location = h('span', at, note.outdated ? ' · 原文已变化' : !sameVersion ? ' · 其他版本' : '');
    const state = resolved ? '已解决' : note.status === 'answered' ? '已回答' : note.sentToAgent ? '已交给 Agent' : '';
    const head = h('div.change-thread-head', location, h('span', state));
    const thread = h('article.change-thread', { dataset: { note: note.id, resolved } }, head);
    if (note.anchor?.selected) thread.append(h('pre', note.anchor.selected));
    for (const m of note.messages) {
      const author = m.author === 'user' ? '你' : m.cliName || note.from || 'Agent';
      thread.append(h('p', h('b', author), m.body));
    }
    thread.append(h('div.change-note-actions',
      !resolved ? button('回复', () => this.write({ reply: note })) : null,
      !resolved ? button('问 Agent', () => this.send([note], 'ask')) : null,
      button(resolved ? '重新打开' : '解决', () => this.update(note, { resolved: !resolved })),
      button('删除', async () => {
        if (!await confirmDialog('删除整条批注？', at + ' 的批注和回复都会删除。', { ok: '删除', danger: true }) || !this.current()) return;
        await this.change(() => this.api.deleteReviewNote(ws, note.id));
      })));
    return thread;
  }
  async change(write, feedback) {
    if (this.busy || !this.current()) return false;
    this.busy = true;
    try {
      await write();
      if (this.current()) {
        this.feedback.textContent = '';
        await this.load();
        this.expand(true);
      }
      return true;
    } catch (error) {
      if (this.current()) {
        if (feedback) feedback.textContent = error.message;
        else toastError('保存批注失败：', error);
      }
      return false;
    } finally { this.busy = false; }
  }
  update(note, patch) {
    return this.change(() => this.api.updateReviewNote(note.id, { ws: this.scope.ws, ...patch }));
  }
  write({ side = this.file.status === 'D' ? 'old' : 'new', line = 1, reply } = {}) {
    const { file, compare, scope } = this;
    const body = h('textarea.text', { rows: 4, 'aria-label': '批注内容', placeholder: reply ? '写下回复…' : '写下这段代码需要注意的地方…' });
    const versions = h('select.text', { 'aria-label': '文件版本' });
    if (compare.base && !['A','?'].includes(file.status)) versions.append(h('option', { value: 'old' }, sideName('old')));
    if (file.status !== 'D') versions.append(h('option', { value: 'new' }, sideName('new')));
    versions.value = side;
    const input = name => h('input.text', { type: 'number', min: 1, value: line, 'aria-label': name });
    const start = input('起始行'), end = input('结束行');
    start.onchange = () => { if (end.valueAsNumber < start.valueAsNumber) end.value = start.value; };
    const error = h('span.change-feedback', { role: 'alert' });
    const address = reply ? h('p', position(reply)) : h('div.change-range', versions, start, '至', end, '行');
    return modal({
      title: (reply ? '回复批注' : '添加批注') + ' · ' + basename(file.path),
      body: h('div.change-write', address, body, error),
      init: ctl => {
        body.addEventListener('keydown', e => {
          if (e.key === 'Enter' && (e.metaKey || e.ctrlKey) && !e.isComposing) {
            e.preventDefault();
            ctl.box.querySelector('footer .primary').click();
          }
        });
        body.focus();
      },
      buttons: [{ label: '取消', value: null }, { label: reply ? '回复' : '保存批注', primary: true, onClick: async () => {
        if (!this.current()) return null;
        const text = body.value.trim(), startLine = start.valueAsNumber, endLine = end.valueAsNumber;
        if (!text) { error.textContent = '请输入批注内容'; body.focus(); return false; }
        if (reply) return this.change(() => this.api.replyReviewNote(reply.id, { ws: scope.ws, body: text }));
        if (!versions.value || !start.validity.valid || !end.validity.valid || !(endLine >= startLine)) {
          error.textContent = '请选择文件版本和有效的行号范围'; return false;
        }
        const old = versions.value === 'old';
        const path = old && file.oldPath || file.path;
        const ref = old ? compare.base : compare.head;
        const mr = this.view.source.review?.mr;
        const expectedText = this.patch ? patchSelection(this.patch, versions.value, startLine, endLine) : undefined;
        return this.change(() => this.api.addReviewNote({ ...scope, path, side: versions.value, startLine, endLine, ref,
          ...(mr ? { mr, mrHead: compare.head } : {}), expectedText, body: text }), error);
      } }],
    });
  }
  async send(notes, mode) {
    if (this.busy) return;
    this.busy = true;
    try {
      const result = await sendReviewNotes({
        ctx: this.view.source.ctx, repo: this.scope.repo, notes, mode, current: () => this.current(),
      });
      if (result && this.current()) {
        this.feedback.textContent = result;
        await this.load();
      }
    } catch (error) {
      if (this.current()) this.feedback.textContent = error.message;
    } finally { this.busy = false; }
  }
}

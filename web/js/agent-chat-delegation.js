import { h, bus, icon } from './util.js';
import { apiFor } from './api.js';
import { app } from './state.js';
import { activeHostID } from './host-client.js';
import { bgTasks, openBgTask } from './bgtasks.js';
import { projectDelegations } from './agent-chat-delegation-model.js';

function setText(el, text) {
  if (el.textContent !== text) el.textContent = text;
}

// A dispatch is one step inside the ordinary process disclosure. Opening
// the process shows the roster without fetching any prompts or reports.
class DelegateRow {
  constructor(chat) {
    this.chat = chat;
    this.title = h('span.delegate-title');
    this.state = h('span.delegate-state');
    this.el = h('details.delegate-row',
      h('summary.delegate-row-head', icon('agents'), this.title, this.state, icon('chevron')));
    this.el.entry = this;
    this.el.addEventListener('toggle', () => this.show());
  }
  cancel() {
    this.read?.abort();
    this.read = null;
  }
  update(row) {
    const old = this.row;
    if (old?.id !== row.id || old.tone !== row.tone || old.tool !== row.tool) {
      this.cancel();
      this.detail = this.error = null;
    }
    this.row = row;
    if (old?.title !== row.title) setText(this.title, row.title);
    if (old?.tone !== row.tone) {
      setText(this.state, row.state);
      this.el.dataset.tone = row.tone;
    }
    if (this.el.open) this.show();
  }
  build() {
    this.instructions = h('p');
    this.report = h('p');
    this.step = h('span');
    this.model = h('span.delegate-model');
    const task = h('section', { hidden: true }, h('span', '原任务'), this.instructions);
    this.compare = h('button.delegate-more.delegate-compare', { type: 'button', 'aria-pressed': 'false', onclick: () => {
      task.hidden = !task.hidden;
      this.compare.setAttribute('aria-pressed', String(!task.hidden));
      this.compare.textContent = task.hidden ? '对比任务' : '收起对比';
      this.show();
    } }, '对比任务');
    this.more = h('button.delegate-more', { type: 'button', onclick: () => {
      const { id, task } = this.row;
      if (!this.canRead()) return;
      if (task) openBgTask(task);
      else bus.emit('agent-session-view', { run: this.chat.p.agent.run, view: 'team', member: id });
    } }, '查看执行过程');
    this.retry = h('button.delegate-more', { type: 'button', onclick: () => { this.error = null; this.show(); } }, '重试');
    this.body = h('div.delegate-detail',
      h('div.delegate-text', task, h('section', this.step, this.report)),
      h('div.delegate-actions', this.model, this.retry, this.compare, this.more));
    this.el.append(this.body);
  }
  canRead() {
    const { p } = this.chat;
    return !!(this.row.id && p.agent?.run && this.chat.canPoll() && this.chat.mode === 'latest'
      && activeHostID() === p.hostID && app.wsId === p.ws);
  }
  show() {
    if (!this.el.open || !this.el.isConnected || !this.el.closest('.chat-process[open]')) { this.cancel(); return; }
    if (!this.body) this.build();
    const row = this.row, canRead = this.canRead();
    const prompt = row.prompt || this.detail?.dispatch || this.detail?.assigned;
    const reply = this.detail?.result?.text || this.detail?.task?.report?.summary || row.reply || this.detail?.said?.text || this.detail?.activity;
    const compare = this.compare.getAttribute('aria-pressed') === 'true';
    const pending = canRead && !this.detail && !this.error && (!reply || compare && !prompt || row.tone === 'done' && !row.tool.delegate.reply);
    setText(this.instructions, prompt || this.error || (pending ? '正在读取…' : '未记录任务内容'));
    setText(this.step, row.tone === 'done' ? '执行结果' : row.tone === 'error' ? '失败原因' : '当前进展');
    setText(this.report, reply || this.error || (pending ? '正在读取…' : row.tone === 'done' ? '未记录独立结果' : row.state));
    setText(this.model, row.model || '');
    this.retry.hidden = !this.error;
    this.compare.hidden = !prompt && !canRead;
    this.more.hidden = !canRead;
    if (this.raw?.chatItem !== row.tool) {
      const raw = this.chat.itemNode(row.tool, this.raw);
      if (this.raw) this.raw.replaceWith(raw); else this.body.append(raw);
      this.raw = raw;
    }
    if (pending && !this.read) this.load(row.id);
  }
  async load(id) {
    const context = this.chat.sessionContext();
    const request = this.read = new AbortController();
    try {
      const detail = await apiFor(context.hostID).member(context.run, id, { signal: request.signal });
      if (request !== this.read || !this.chat.sameSession(context)) return;
      if (detail.id !== id || detail.run !== context.run) throw new Error('执行记录与当前任务不符');
      this.detail = detail;
    } catch (err) {
      if (request !== this.read || !this.chat.sameSession(context)) return;
      this.error = '未能读取详情 · ' + err.message;
    } finally {
      if (request === this.read) this.read = null;
    }
    this.show();
  }
}

export class ChatDelegations {
  constructor(chat) {
    this.chat = chat;
    this.rows = [];
    this.off = bus.on('bgtasks', () => { if (this.hasTasks) this.sync(); });
  }
  makeRow() { return new DelegateRow(this.chat).el; }
  sync(card = this.chat.currentCard()) {
    const chat = this.chat;
    if (!chat.canPoll() || !chat.renderedProjection) return;
    const changed = this.projection !== chat.renderedProjection;
    if (changed) {
      this.projection = chat.renderedProjection;
      const rows = Array.from(chat.list.querySelectorAll('.delegate-row'), el => el.entry);
      const keep = new Set(rows);
      for (const row of this.rows) if (!keep.has(row)) row.cancel();
      this.rows = rows;
      this.hasTasks = rows.some(row => row.el.chatItem.delegate.task);
    }
    if (!this.rows.length) return;
    const run = chat.mode === 'latest' ? chat.p.agent?.run || '' : '';
    if (card?.run !== run || card.ws && card.ws !== chat.p.ws) card = null;
    const tasks = run && this.hasTasks && chat.p.hostID === app.hostId && chat.p.ws === app.wsId ? bgTasks(chat.p.ws) : null;
    if (!changed && this.run === run && this.members === card?.members && this.tasks === tasks) return;
    this.run = run;
    this.members = card?.members;
    this.tasks = tasks;
    const projected = projectDelegations(this.rows.map(row => row.el.chatItem), card, tasks || [], run);
    this.rows.forEach((row, i) => row.update(projected[i]));
  }
  pause() {
    this.projection = null;
    for (const row of this.rows) row.cancel();
  }
  reset() {
    this.pause();
    this.rows = [];
    this.members = this.tasks = null;
    this.hasTasks = false;
  }
  dispose() { this.off(); this.reset(); }
}

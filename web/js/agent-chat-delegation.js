import { h, bus, icon } from './util.js';
import { apiFor } from './api.js';
import { app } from './state.js';
import { activeHostID } from './host-client.js';
import { bgTasks, openBgTask } from './bgtasks.js';
import { chatElapsed } from './agent-chat-tools-model.js';
import { projectDelegations, delegationProgress, isOngoing } from './agent-chat-delegation-model.js';

function setText(el, text) {
  if (el.textContent !== text) el.textContent = text;
}

// Roster updates use the existing run summary. Only a reader opening a row
// should fetch its full result or the original instructions.
class DelegateRow {
  constructor(chat) {
    this.chat = chat;
    this.title = h('span.delegate-title');
    this.state = h('span.delegate-state');
    this.el = h('details.delegate-row',
      h('summary.delegate-row-head', this.title, this.state, icon('chevron')));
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
      const { task } = this.row;
      if (!this.canRead()) return;
      if (task) openBgTask(task);
      else bus.emit('show-delegates');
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
    if (!this.el.open || !this.el.isConnected || !this.el.closest('.delegate-group[open]')) { this.cancel(); return; }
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
    setText(this.more, row.task ? '查看执行过程' : '查看全部子代理');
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
    this.groups = new Set();
    this.off = bus.on('bgtasks', () => { if (this.hasTasks) this.sync(); });
    this.jumpText = h('span');
    this.time = h('time');
    this.jump = h('button.delegate-jump', { hidden: true, type: 'button', onclick: () => this.reveal() },
      this.jumpText, this.time, h('span', '定位', icon('arrowUp')));
    chat.runStatus.after(this.jump);
    this.observer = new IntersectionObserver(entries => {
      for (const { target, isIntersecting } of entries) {
        if (this.groups.has(target)) target.inView = isIntersecting;
      }
      this.updateJump();
    }, { root: chat.scroller });
  }
  makeGroup() {
    const title = h('span.delegate-heading');
    const count = h('span.delegate-count');
    const body = h('div.delegate-list');
    const group = h('details.delegate-group',
      h('summary', h('span.delegate-light', { 'aria-hidden': 'true' }), title, count, icon('chevron')), body);
    group.heading = title;
    group.count = count;
    group.roster = body;
    group.addEventListener('toggle', () => {
      for (const el of body.querySelectorAll('.delegate-row[open]')) el.entry.show();
    });
    return group;
  }
  updateGroup(group, children) {
    this.chat.syncNodes(group.roster, children, () => new DelegateRow(this.chat).el, () => true, true);
    return true;
  }
  updateJump() {
    let active = 0, since = '', target;
    for (const group of this.groups) {
      if (group.inView !== false || !group.progress.active) continue;
      target = group;
      active += group.progress.active;
      const start = group.progress.since;
      if (start && (!since || Date.parse(start) < Date.parse(since))) since = start;
    }
    this.target = target;
    this.jump.hidden = !target;
    this.timing = since;
    if (!target) return;
    setText(this.jumpText, active === 1 ? target.activeTitle + ' · 进行中' : `${active} 个协作任务进行中`);
    this.tick();
    if (since) this.chat.syncRunTick(true);
  }
  tick() {
    if (!this.jump.hidden) setText(this.time, this.timing ? chatElapsed(this.timing) : '');
  }
  reveal() {
    const group = this.target;
    if (!group?.isConnected) return;
    this.chat.stuck = false;
    this.chat.cancelLayoutPin();
    group.open = true;
    group.querySelector('summary').focus({ preventScroll: true });
    group.scrollIntoView({ block: 'center' });
  }
  sync(card = this.chat.currentCard()) {
    const chat = this.chat;
    if (!chat.canPoll() || !chat.renderedProjection) return;
    const changed = this.projection !== chat.renderedProjection;
    if (changed) {
      this.projection = chat.renderedProjection;
      const groups = new Set(chat.list.querySelectorAll('.delegate-group'));
      for (const group of this.groups) if (!groups.has(group)) this.observer.unobserve(group);
      for (const group of groups) if (!this.groups.has(group)) this.observer.observe(group);
      this.groups = groups;
      const rows = Array.from(chat.list.querySelectorAll('.delegate-row'), el => el.entry);
      const keep = new Set(rows);
      for (const row of this.rows) if (!keep.has(row)) row.cancel();
      this.rows = rows;
      this.hasTasks = rows.some(row => row.el.chatItem.delegate.task);
    }
    if (!this.rows.length) {
      if (changed) this.updateJump();
      return;
    }
    const run = chat.mode === 'latest' ? chat.p.agent?.run || '' : '';
    if (card?.run !== run || card.ws && card.ws !== chat.p.ws) card = null;
    const tasks = run && this.hasTasks && chat.p.hostID === app.hostId && chat.p.ws === app.wsId ? bgTasks(chat.p.ws) : null;
    if (!changed && this.run === run && this.members === card?.members && this.tasks === tasks) return;
    this.run = run;
    this.members = card?.members;
    this.tasks = tasks;
    const projected = projectDelegations(this.rows.map(row => row.el.chatItem), card, tasks || [], run);
    this.rows.forEach((row, i) => row.update(projected[i]));
    for (const group of this.groups) {
      const rows = Array.from(group.roster.children, el => el.entry.row);
      const progress = delegationProgress(rows);
      const { active, done, failed, total } = progress;
      group.progress = progress;
      group.dataset.tone = active ? 'active' : failed ? 'error' : 'idle';
      const current = rows.find(isOngoing);
      group.activeTitle = current?.title;
      setText(group.heading, total === 1 ? rows[0].title : '并行任务');
      setText(group.count, total === 1 ? rows[0].state
        : `${done}/${total} 已完成` + (failed ? ` · ${failed} 失败` : ''));
    }
    this.updateJump();
  }
  pause() {
    this.observer.disconnect();
    this.groups.clear();
    this.updateJump();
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

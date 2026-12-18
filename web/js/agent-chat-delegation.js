import { h, bus, icon } from './util.js';
import { apiFor } from './api.js';
import { app } from './state.js';
import { activeHostID } from './host-client.js';
import { bgTasks, openBgTask } from './bgtasks.js';
import { chatElapsed } from './agent-chat-tools-model.js';
import { delegationThreads, projectDelegations, delegationProgress, isOngoing, sessionDelegates, delegateBatches } from './agent-chat-delegation-model.js';

function setText(el, text) {
  if (el.textContent !== text) el.textContent = text;
}

function rowElapsed(row) {
  if (!row?.started) return '';
  if (row.ended && Date.parse(row.ended) >= Date.parse(row.started)) {
    return chatElapsed(row.started, Date.parse(row.ended));
  }
  return isOngoing(row) ? chatElapsed(row.started) : '';
}

function openDelegateSide(e, task = '') {
  e.preventDefault();
  e.stopPropagation();
  if (task) openBgTask(task);
  else bus.emit('show-delegates');
}

// Roster updates use the existing run summary. Only a reader opening a row
// should fetch its full result or the original instructions.
class DelegateRow {
  constructor(chat) {
    this.chat = chat;
    this.dot = h('span.delegate-dot', { 'aria-hidden': 'true' });
    this.phase = h('span.delegate-phase');
    this.title = h('span.delegate-title');
    this.preview = h('span.delegate-preview');
    this.steps = h('span.delegate-steps');
    this.elapsed = h('time.delegate-row-elapsed');
    this.state = h('span.delegate-state');
    this.label = h('span.delegate-model');
    this.openBtn = h('button.delegate-open-btn', {
      type: 'button', 'aria-label': '查看详情', title: '在侧栏或执行记录中打开',
      onclick: (e) => openDelegateSide(e, this.row?.task || ''),
    }, '↗');
    this.el = h('details.delegate-row',
      h('summary.delegate-row-head', this.dot, this.phase, h('span.delegate-copy', this.title, this.preview),
        this.label, this.steps, this.elapsed, this.state, this.openBtn, icon('chevron')));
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
    if (old?.phase !== row.phase) setText(this.phase, row.phase || '');
    if (old?.title !== row.title) { setText(this.title, row.title); this.title.title = row.title; }
    if (old?.preview !== row.preview) setText(this.preview, row.preview || '');
    if (old?.model !== row.model) setText(this.label, row.model || '');
    const stepsText = row.steps > 0 ? `${row.steps} 次工具` : '';
    setText(this.steps, stepsText);
    setText(this.elapsed, rowElapsed(row));
    if (old?.tone !== row.tone) {
      setText(this.state, row.tone === 'active' && row.started ? '' : row.state);
      this.el.dataset.tone = row.tone;
    } else if (row.tone === 'active' && row.started && this.state.textContent) {
      setText(this.state, '');
    }
    if (this.el.open) this.show();
  }
  build() {
    this.instructions = h('p');
    this.report = h('p');
    this.step = h('span');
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
    this.receipts = h('div.delegate-receipts');
    this.body = h('div.delegate-detail',
      h('div.delegate-text', task, h('section', this.step, this.report)),
      h('div.delegate-actions', this.retry, this.compare, this.more), this.receipts);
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
    const waiting = row.tone === 'waiting' || row.tone === 'blocked';
    const reply = waiting ? row.state : this.detail?.result?.text || this.detail?.task?.report?.summary || row.reply || this.detail?.said?.text || this.detail?.activity;
    const compare = this.compare.getAttribute('aria-pressed') === 'true';
    const pending = canRead && !this.detail && !this.error && (!reply || compare && !prompt || row.tone === 'done' && !row.tool.delegate.reply);
    setText(this.instructions, prompt || this.error || (pending ? '正在读取…' : '未记录任务内容'));
    setText(this.step, row.tone === 'done' ? '执行结果' : row.tone === 'error' ? '失败原因' : '当前进展');
    setText(this.report, reply || this.error || (pending ? '正在读取…' : row.tone === 'done' ? '未记录独立结果' : row.state));
    this.retry.hidden = !this.error;
    this.compare.hidden = !prompt && !canRead;
    this.more.hidden = !canRead;
    setText(this.more, row.task ? '查看执行过程' : '查看全部子代理');
    this.chat.syncNodes(this.receipts, waiting ? [] : this.el.chatItem.children,
      (tool, previous) => this.chat.itemNode(tool, previous), null, true);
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
    this.roster = [];
    this.groups = new Set();
    this.standalone = new Map();
    this.off = bus.on('bgtasks', () => this.sync());
    this.jumpText = h('span');
    this.time = h('time');
    this.jump = h('button.delegate-jump', { hidden: true, type: 'button', onclick: () => this.reveal() },
      this.jumpText, this.time, h('span', '定位', icon('arrowUp')));
    this.observer = new IntersectionObserver(entries => {
      for (const { target, isIntersecting } of entries) {
        if (this.groups.has(target)) target.inView = isIntersecting;
      }
      this.updateJump();
    }, { root: chat.scroller });
  }
  makeGroup() {
    const title = h('span.delegate-heading');
    const current = h('span.delegate-current');
    const duration = h('time.delegate-elapsed');
    const fraction = h('span.delegate-fraction');
    const count = h('span.delegate-count');
    const sideBtn = h('button.delegate-side-btn', {
      type: 'button', title: '在右侧面板查看全部子代理与历史轮次',
      onclick: (e) => openDelegateSide(e),
    }, '侧栏详情');
    const extra = h('div.delegate-extra', { hidden: true });
    const body = h('div.delegate-list');
    const group = h('details.delegate-group',
      h('summary', h('span.delegate-light', { 'aria-hidden': 'true' }),
        title, fraction, current, count, duration, sideBtn, icon('chevron')), body, extra);
    group.duration = duration;
    group.fraction = fraction;
    group.heading = title;
    group.count = count;
    group.sideBtn = sideBtn;
    group.roster = body;
    group.current = current;
    group.extra = extra;
    group.limit = 12;
    group.more = h('button.delegate-more', { type: 'button', onclick: () => {
      group.limit += 12;
      this.showExtra(group);
      if (group.more.hidden) group.querySelector('summary').focus({ preventScroll: true });
    } }, '显示更多任务');
    group.more.hidden = true;
    group.append(group.more);
    group.addEventListener('toggle', () => {
      if (group.open) this.showExtra(group);
      for (const el of body.querySelectorAll('.delegate-row[open]')) el.entry.show();
    });
    return group;
  }
  showExtra(group) {
    const rows = group.additional || [];
    group.extra.hidden = !rows.length;
    if (rows.length || group.extra.childElementCount) {
      this.chat.syncNodes(group.extra, rows.slice(0, group.limit), row => {
        const line = h('div.delegate-line', { dataset: { tone: row.tone } },
          h('span.delegate-dot', { 'aria-hidden': 'true' }),
          row.phase ? h('span.delegate-phase', row.phase) : null,
          h('span.delegate-copy', h('span.delegate-title', { title: row.title }, row.title),
            row.preview ? h('span.delegate-preview', { title: row.preview }, row.preview) : null),
          row.model ? h('span.delegate-model', row.model) : null,
          row.steps > 0 ? h('span.delegate-steps', `${row.steps} 次工具`) : null,
          rowElapsed(row) ? h('time.delegate-row-elapsed', rowElapsed(row)) : null,
          (row.tone === 'active' && row.started) ? null : h('span.delegate-state', row.state),
          h('button.delegate-open-btn', {
            type: 'button', 'aria-label': `查看 ${row.title}`, title: '查看执行详情',
            onclick: (e) => openDelegateSide(e, row.task || (row.id?.startsWith('task:') ? row.id.slice(5) : '')),
          }, '↗'));
        line._row = row;
        return line;
      });
    }
    const left = rows.length - group.limit;
    group.more.hidden = left <= 0;
    if (left > 0) setText(group.more, `再显示 ${Math.min(12, left)} 项`);
  }
  updateGroup(group, children) {
    this.chat.syncNodes(group.roster, delegationThreads(children), () => new DelegateRow(this.chat).el, () => true, true);
    return true;
  }
  updateJump() {
    let active = 0, since = '', target, timing = false;
    for (const group of this.groups) {
      if (!group.progress.active) continue;
      if (group.inView !== false) {
        if (group.progress.since) timing = true;
        continue;
      }
      target = group;
      active += group.progress.active;
      const start = group.progress.since;
      if (start && (!since || Date.parse(start) < Date.parse(since))) since = start;
    }
    this.target = target;
    this.jump.hidden = !target;
    this.jumpSince = since;
    this.timing = timing || !!since;
    if (target) setText(this.jumpText, active === 1 ? target.activeTitle + ' · 进行中' : `${active} 项进行中 · ${target.activeTitle}`);
    this.tick();
    if (this.timing) this.chat.syncRunTick(true);
  }
  tick() {
    for (const group of this.groups) {
      if (group.inView !== false && group.progress.since) setText(group.duration, chatElapsed(group.progress.since));
      if (group.open && group.inView !== false) {
        for (const el of group.roster.children) {
          const r = el.entry?.row;
          if (r && isOngoing(r) && r.started) setText(el.entry.elapsed, rowElapsed(r));
        }
        for (const el of group.extra.children) {
          const r = el._row;
          const timeEl = el.querySelector('.delegate-row-elapsed');
          if (r && timeEl && isOngoing(r) && r.started) setText(timeEl, rowElapsed(r));
        }
      }
    }
    if (!this.jump.hidden) setText(this.time, this.jumpSince ? chatElapsed(this.jumpSince) : '');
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
    const live = chat.mode === 'latest' && !chat.p.exited && chat.p.hostID === app.hostId && chat.p.ws === app.wsId;
    const run = live ? chat.p.agent?.run || '' : '';
    if (!live || card?.run !== chat.p.agent?.run || card?.ws && card.ws !== chat.p.ws) card = null;
    const tasks = run ? bgTasks(chat.p.ws) : null;
    const sameRoster = this.run === run && this.members === card?.members && this.tasks === tasks;
    if (!changed && sameRoster) return;
    if (!sameRoster) this.roster = sessionDelegates(card || (run ? { run } : null), tasks || []);
    this.run = run;
    this.members = card?.members;
    this.tasks = tasks;
    if (changed) {
      this.projection = chat.renderedProjection;
      const rows = Array.from(chat.list.querySelectorAll('.delegate-row'), el => el.entry);
      const keep = new Set(rows);
      for (const row of this.rows) if (!keep.has(row)) row.cancel();
      this.rows = rows;
      this.calls = Array.from(chat.list.querySelectorAll('.chat-turn-body > .delegate-group'));
    }
    const threads = this.rows.map(row => row.el.chatItem.children);
    const projected = projectDelegations(threads.map(calls => calls.at(-1)), card, tasks || [], run);
    this.rows.forEach((row, i) => {
      const entry = projected[i], first = threads[i][0].delegate;
      if (threads[i].length > 1) {
        entry.title = first.title;
        entry.model ||= first.model;
      }
      row.update(entry);
    });
    const linked = new Set(projected.filter(row => row.id).map(row => row.task ? row.id : 'native:' + row.id));
    const batches = delegateBatches(this.roster, linked, this.projection.groups);
    const groups = new Set(this.calls);
    for (const group of this.calls) group.additional = [];
    for (const [id, rows] of batches) {
      const turn = id && Array.from(chat.list.children).find(node => node.dataset.id === id);
      let group = turn && this.calls.find(g => turn.contains(g));
      if (!group) {
        group = this.standalone.get(id);
        if (!group) {
          group = this.makeGroup();
          group.classList.add('delegate-batch');
          this.standalone.set(id, group);
        }
        if (turn) {
          // Scripted work has no native call row. Give it the same position
          // as one, after the answer and before its change summary.
          const footer = turn._turnBody.querySelector('.chat-turn-footer');
          if (footer) {
            if (group.parentNode !== footer) footer.prepend(group);
          } else if (group.parentNode !== turn) turn._turnBody.after(group);
        } else if (!group.isConnected) chat.list.after(group);
        groups.add(group);
      }
      group.additional = rows;
    }
    for (const [id, group] of this.standalone) {
      if (groups.has(group)) continue;
      group.remove();
      this.standalone.delete(id);
    }
    for (const group of this.groups) if (!groups.has(group)) this.observer.unobserve(group);
    for (const group of groups) {
      if (!this.groups.has(group)) this.observer.observe(group);
      const rows = Array.from(group.roster.children, el => el.entry.row).concat(group.additional);
      const progress = delegationProgress(rows);
      const { active, done, failed, blocked, stopped, total } = progress;
      if (group.progress?.done !== done || group.progress?.total !== total) {
        group.style.setProperty('--delegate-progress', `${100 * done / total}%`);
      }
      group.progress = progress;
      const tone = active ? 'active' : failed ? 'error' : 'idle';
      if (group.dataset.tone !== tone) group.dataset.tone = tone;
      const focus = rows.find(row => row.preview) || rows.find(isOngoing);
      group.activeTitle = focus?.title;
      const sharedState = rows.every(row => row.tone === rows[0].tone) ? rows[0].state : '';
      setText(group.heading, total === 1 ? rows[0].title : active > 0 ? '运行中的子代理' : '子代理');
      setText(group.fraction, total === 1 ? '' : sharedState ? `${total} 项${sharedState}` : `${done}/${total} 完成`);
      const current = [total > 1 && focus?.title, focus?.preview].filter(Boolean).join(' · ');
      setText(group.current, current);
      if (!progress.since) setText(group.duration, '');
      const counts = [];
      if (!sharedState) {
        if (active) counts.push(`${active} 进行中`);
        if (blocked) counts.push(`${blocked} 受阻`);
        if (failed) counts.push(`${failed} 失败`);
        if (stopped) counts.push(`${stopped} 停止`);
      }
      setText(group.count, total === 1 ? sharedState : counts.join(' · '));
      // One model repeated on every row adds no distinction.
      const model = rows.find(row => row.model)?.model;
      group.classList.toggle('delegate-mixed', rows.some(row => row.model && row.model !== model));
      if (group.open) this.showExtra(group);
    }
    this.groups = groups;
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
    this.roster = [];
    this.members = this.tasks = this.run = null;
    for (const group of this.standalone.values()) group.remove();
    this.standalone.clear();
    this.calls = [];
  }
  dispose() { this.off(); this.reset(); }
}

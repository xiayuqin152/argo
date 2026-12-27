import { h, bus, icon } from './util.js';
import { apiFor } from './api.js';
import { app } from './state.js';
import { activeHostID } from './host-client.js';
import { bgTasks, openBgTask } from './bgtasks.js';
import { chatElapsed } from './agent-chat-tools-model.js';
import { renderMarkdown } from './session-markdown.js';
import { delegationThreads, projectDelegations, delegationProgress, isOngoing, sessionDelegates, delegateBatches } from './agent-chat-delegation-model.js';

function setText(el, text) {
  if (el.textContent !== text) el.textContent = text;
}

function setMarkdown(el, text, mdOpts) {
  const s = String(text ?? '');
  if (el._mdRaw === s) return;
  el._mdRaw = s;
  const rendered = typeof renderMarkdown === 'function' ? renderMarkdown(s, mdOpts || {}) : null;
  if (Array.isArray(rendered)) el.replaceChildren(...rendered);
  else el.textContent = s;
}

function rowElapsed(row) {
  if (!row?.started) return '';
  if (row.ended && Date.parse(row.ended) >= Date.parse(row.started)) {
    return chatElapsed(row.started, Date.parse(row.ended));
  }
  return isOngoing(row) ? chatElapsed(row.started) : '';
}

function openDelegateSide(e, pane = null, task = '') {
  e?.preventDefault?.();
  e?.stopPropagation?.();
  const hostID = pane?.hostID || activeHostID();
  const ws = pane?.ws || app.wsId;
  const dispatch = () => {
    if (task) openBgTask(task);
    else bus.emit('show-delegates', { hostID, ws, ctx: pane?.ctx || null, terminal: pane?.id });
  };
  if ((hostID && hostID !== activeHostID()) || (ws && ws !== app.wsId)) {
    if (!ws) return;
    bus.emit('open-in-workspace', {
      hostID, ws, ctx: pane?.ctx || null,
      then: () => { if (hostID === activeHostID() && ws === app.wsId) dispatch(); },
    });
    return;
  }
  dispatch();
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
      onclick: (e) => openDelegateSide(e, this.chat?.p, this.row?.task || ''),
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
    this.instructions = h('div.delegate-md.sv-text');
    this.report = h('div.delegate-md.sv-text');
    this.step = h('span');
    const task = h('section', { hidden: true }, h('span', '原任务'), this.instructions);
    this.compare = h('button.delegate-more.delegate-compare', { type: 'button', 'aria-pressed': 'false', onclick: () => {
      task.hidden = !task.hidden;
      this.compare.setAttribute('aria-pressed', String(!task.hidden));
      this.compare.textContent = task.hidden ? '对比任务' : '收起对比';
      this.show();
    } }, '对比任务');
    this.more = h('button.delegate-more', { type: 'button', onclick: (e) => {
      const { task } = this.row;
      if (!this.canRead()) return;
      openDelegateSide(e, this.chat?.p, task || '');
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
    const mdOpts = typeof this.chat?.markdownBaseOpts === 'function' ? this.chat.markdownBaseOpts() : {};
    setMarkdown(this.instructions, prompt || this.error || (pending ? '正在读取…' : '未记录任务内容'), mdOpts);
    setText(this.step, row.tone === 'done' ? '执行结果' : row.tone === 'error' ? '失败原因' : '当前进展');
    setMarkdown(this.report, reply || this.error || (pending ? '正在读取…' : row.tone === 'done' ? '未记录独立结果' : row.state), mdOpts);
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
    this.calls = [];
    this.activeCount = 0;
    this.isLatest = null;
    this.unsubPanel = null;
    this.timing = false;
    this.off = bus.on('bgtasks', () => this.sync());
    // Active delegations stay pinned at the bottom above the composer so the
    // user can inspect or expand running subagents/tasks in place without
    // jumping away from the current reading position.
    this.dock = h('div.chat-delegate-dock', { hidden: true });
  }
  makeSlot() {
    const slot = h('div.delegate-slot');
    const group = this.makeGroup();
    group._homeSlot = slot;
    slot.group = group;
    slot.append(group);
    return slot;
  }
  makeGroup() {
    const title = h('span.delegate-heading');
    const current = h('span.delegate-current');
    const duration = h('time.delegate-elapsed');
    const fraction = h('span.delegate-fraction');
    const count = h('span.delegate-count');
    const sideBtn = h('button.delegate-side-btn', {
      type: 'button', title: '在右侧面板查看全部子代理与历史轮次',
      onclick: (e) => openDelegateSide(e, this.chat?.p),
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
      const seenIds = new Set();
      const entries = rows.slice(0, group.limit).map((row, idx) => {
        const base = row.id || (row.tool?.id ? `tool:${row.tool.id}` : `row:${idx}`);
        let id = base;
        let dup = 1;
        while (seenIds.has(id)) id = `${base}#${++dup}`;
        seenIds.add(id);
        return { id, row };
      });
      this.chat.syncNodes(group.extra, entries, ({ row }) => {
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
            onclick: (e) => openDelegateSide(e, this.chat?.p, row.task || (row.id?.startsWith('task:') ? row.id.slice(5) : '')),
          }, '↗'));
        line._row = row;
        return line;
      }, null, false, ({ id, row }) => [
        id, row.tone, row.phase, row.title, row.preview, row.model,
        row.steps, row.state, row.started, row.ended, row.task,
      ]);
    }
    const left = rows.length - group.limit;
    group.more.hidden = left <= 0;
    if (left > 0) setText(group.more, `再显示 ${Math.min(12, left)} 项`);
  }
  updateGroup(group, children) {
    this.chat.syncNodes(group.roster, delegationThreads(children), () => new DelegateRow(this.chat).el, () => true, true);
    return true;
  }
  tick() {
    for (const group of this.groups) {
      if (group.progress?.since) setText(group.duration, chatElapsed(group.progress.since));
      if (group.open && group.progress?.active > 0) {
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
  }
  placeHome(group) {
    if (group._homeSlot) {
      if (group.parentNode !== group._homeSlot) group._homeSlot.append(group);
      return;
    }
    const id = group._homeTurnId;
    const turn = id && Array.from(this.chat.list.children).find(node => node.dataset.id === id);
    if (turn) {
      const footer = turn._turnBody.querySelector('.chat-turn-footer');
      if (footer) {
        if (group.parentNode !== footer) footer.prepend(group);
      } else if (group.parentNode !== turn) {
        if (turn._turnBody.after) turn._turnBody.after(group);
        else turn.append(group);
      }
    } else if (group.parentNode) {
      group.remove();
    }
  }
  sync(card = this.chat.currentCard()) {
    const chat = this.chat;
    if (!chat.canPoll() || !chat.renderedProjection) return;
    const changed = this.projection !== chat.renderedProjection;
    const isLatest = chat.mode === 'latest';
    const live = !chat.p.exited && chat.p.hostID === app.hostId && chat.p.ws === app.wsId;
    const run = live ? chat.p.agent?.run || '' : '';
    if (!live || card?.run !== chat.p.agent?.run || card?.ws && card.ws !== chat.p.ws) card = null;
    const tasks = run ? bgTasks(chat.p.ws) : null;
    const sameRoster = this.run === run && this.members === card?.members && this.tasks === tasks;
    const sameMode = this.isLatest === isLatest;
    if (!changed && sameRoster && sameMode) return;
    if (!sameRoster) this.roster = sessionDelegates(card || (run ? { run } : null), tasks || []);
    this.run = run;
    this.members = card?.members;
    this.tasks = tasks;
    this.isLatest = isLatest;
    if (changed) {
      this.projection = chat.renderedProjection;
      const slots = Array.from(chat.list.querySelectorAll('.delegate-slot'));
      this.calls = slots.map(s => s.group).filter(Boolean);
      const liveCallSet = new Set(this.calls);
      for (const child of [...this.dock.children]) {
        if (child._homeSlot && !liveCallSet.has(child)) child.remove();
      }
      const rows = this.calls.flatMap(g => Array.from(g.roster.querySelectorAll('.delegate-row'), el => el.entry));
      const keep = new Set(rows);
      for (const row of this.rows) if (!keep.has(row)) row.cancel();
      this.rows = rows;
    }
    const threads = this.rows.map(row => row.el.chatItem.children);
    const projected = isLatest
      ? projectDelegations(threads.map(calls => calls.at(-1)), card, tasks || [], run)
      : projectDelegations(threads.map(calls => calls.at(-1)), null, [], '');
    this.rows.forEach((row, i) => {
      const entry = projected[i], first = threads[i][0].delegate;
      if (threads[i].length > 1) {
        entry.title = first.title;
        entry.model ||= first.model;
      }
      row.update(entry);
    });
    const linked = isLatest
      ? new Set(projected.filter(row => row.id).map(row => row.task ? row.id : 'native:' + row.id))
      : new Set();
    const batches = delegateBatches(this.roster, linked, isLatest ? this.projection.groups : []);
    const orderedGroups = [...this.calls];
    const groups = new Set(this.calls);
    for (const group of this.calls) group.additional = [];
    for (const [id, rows] of batches) {
      const turn = id && Array.from(chat.list.children).find(node => node.dataset.id === id);
      let group = turn && turn.querySelector('.delegate-slot')?.group;
      if (!group) {
        group = this.standalone.get(id);
        if (!group) {
          group = this.makeGroup();
          group.classList.add('delegate-batch');
          this.standalone.set(id, group);
        }
        group._homeTurnId = id;
        if (!groups.has(group)) {
          groups.add(group);
          orderedGroups.push(group);
        }
      }
      group.additional = rows;
    }
    for (const [id, group] of this.standalone) {
      if (groups.has(group)) continue;
      group.remove();
      this.standalone.delete(id);
    }
    const activeGroups = [];
    for (const group of orderedGroups) {
      const rows = Array.from(group.roster.children, el => el.entry.row).concat(group.additional);
      const { active } = this.renderGroupSummary(group, rows);
      if (live && active > 0 && (isLatest || (!group._homeSlot && !group._homeTurnId))) activeGroups.push(group);
      else this.placeHome(group);
      if (group.open) this.showExtra(group);
    }
    let dockGroups = activeGroups;
    if (activeGroups.length > 1) {
      for (const g of activeGroups) {
        if (g.parentNode) g.remove();
      }
      const merged = this.mergedDockGroup ||= (() => {
        const g = this.makeGroup();
        g.classList.add('delegate-batch');
        return g;
      })();
      const mergedRows = activeGroups
        .flatMap(g => Array.from(g.roster.children, el => el.entry.row).concat(g.additional || []))
        .sort((a, b) => Number(isOngoing(b)) - Number(isOngoing(a)));
      merged.additional = mergedRows;
      this.renderGroupSummary(merged, mergedRows);
      if (merged.open) this.showExtra(merged);
      groups.add(merged);
      dockGroups = [merged];
    } else if (this.mergedDockGroup) {
      this.mergedDockGroup.remove();
      this.mergedDockGroup.additional = [];
      this.mergedDockGroup.extra?.replaceChildren?.();
      this.mergedDockGroup = null;
    }
    let sameDock = this.dock.children.length === dockGroups.length;
    if (sameDock) {
      for (let i = 0; i < dockGroups.length; i++) {
        if (this.dock.children[i] !== dockGroups[i]) { sameDock = false; break; }
      }
    }
    if (!sameDock) {
      for (const child of [...this.dock.children]) {
        if (!dockGroups.includes(child)) child.remove();
      }
      for (const group of dockGroups) this.dock.append(group);
    }
    const totalActive = activeGroups.reduce((sum, g) => sum + (g.progress?.active || 0), 0);
    const firstActiveTitle = activeGroups.find(g => g.activeTitle)?.activeTitle || '';
    this.activeCount = activeGroups.length;
    if (this.activeCount > 0) {
      if (!this.unsubPanel && typeof bus?.on === 'function') {
        this.unsubPanel = bus.on('right-panel', () => this.applyDockVisibility());
      }
      if (!this.unsubFloating && typeof bus?.on === 'function') {
        this.unsubFloating = bus.on('floating-terminal', () => this.applyDockVisibility());
      }
    } else {
      if (this.unsubPanel) { this.unsubPanel(); this.unsubPanel = null; }
      if (this.unsubFloating) { this.unsubFloating(); this.unsubFloating = null; }
    }
    this.chat.statusFloat?.update?.({ count: totalActive, currentTitle: firstActiveTitle });
    this.applyDockVisibility();
    this.groups = groups;
    this.timing = activeGroups.some(g => !!g.progress?.since);
    this.tick();
    if (this.timing) this.chat.syncRunTick(true);
  }
  renderGroupSummary(group, rows) {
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
    const sharedState = rows.length > 0 && rows.every(row => row.tone === rows[0].tone) ? rows[0].state : '';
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
    return progress;
  }
  applyDockVisibility() {
    if (!this.activeCount) {
      if (this.dock.hidden !== true) this.dock.hidden = true;
      return;
    }
    const rawPanel = app?.settings?.rightPanel;
    const owner = typeof this.chat?.statusFloat?.ownerMode === 'function'
      ? this.chat.statusFloat.ownerMode(this.activeCount)
      : (this.chat?.p?.floating || this.chat?.navigation?.focusReading || !rawPanel || rawPanel === 'none')
        ? 'dock'
        : rawPanel === 'delegates' ? 'panel' : 'float';
    const hide = owner === 'panel' || (owner === 'float' && !!this.chat?.statusFloat);
    if (this.dock.hidden !== hide) this.dock.hidden = hide;
  }
  pause() {
    this.timing = false;
    this.projection = null;
    for (const row of this.rows) row.cancel();
  }
  reset() {
    this.pause();
    this.groups.clear();
    this.rows = [];
    this.roster = [];
    this.members = this.tasks = this.run = this.isLatest = null;
    for (const group of this.standalone.values()) group.remove();
    this.standalone.clear();
    for (const child of [...this.dock.children]) {
      if (child._homeSlot?.isConnected) child._homeSlot.append(child);
      else child.remove();
    }
    this.dock.hidden = true;
    this.mergedDockGroup?.remove();
    this.mergedDockGroup = null;
    this.activeCount = 0;
    this.unsubPanel?.();
    this.unsubPanel = null;
    this.unsubFloating?.();
    this.unsubFloating = null;
    this.chat?.statusFloat?.update?.({ count: 0, currentTitle: '' });
    this.calls = [];
  }
  dispose() { this.off(); this.reset(); }
}

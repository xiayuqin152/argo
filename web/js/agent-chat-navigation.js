import { h, icon, bus } from './util.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { ChatWindow } from './agent-chat-window.js';
import { plainMarkdownExcerpt } from './agent-chat-rail.js';
import { rightPanel, setRightPanel } from './file-explorer.js';

import { app, saveSettings } from './state.js';

const liveNavs = new Set();
export function applyReadingSettings(settings) {
  const root = document.documentElement.dataset;
  const fold = String(settings.chatFoldPrompts);
  if (root.chatWidth === settings.chatWidth && root.chatTextSize === settings.chatTextSize && root.chatFoldPrompts === fold) return;
  // Read every pane's location before changing any widths. The user may be
  // reading an expanded step in a long answer, well away from the tail.
  const anchors = Array.from(liveNavs, nav => [nav, nav.chat.captureScrollState()]);
  root.chatWidth = settings.chatWidth;
  root.chatTextSize = settings.chatTextSize;
  root.chatFoldPrompts = fold;
  const full = settings.chatWidth === 'full';
  for (const nav of liveNavs) {
    if (nav.wide !== full) nav.applyWide(full);
    nav.chat.scheduleResizeInput();
  }
  for (const [nav, anchor] of anchors) nav.chat.restoreScrollState(anchor);
}

const sameItem = (a, b) => a?.id === b?.id && a?.offset === b?.offset;
function markedText(text, query, role) {
  if (role === 'assistant' && query) {
    // Keep the original when a link URL, formatting or literal code was
    // the match. The text used for navigation is never changed.
    const preview = plainMarkdownExcerpt(text);
    if (preview.toLowerCase().includes(query.toLowerCase())) text = preview;
  }
  if (!query) return [text];
  const pattern = new RegExp(query.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'), 'giu');
  const nodes = []; let at = 0;
  for (const match of text.matchAll(pattern)) {
    nodes.push(text.slice(at, match.index), h('mark', match[0])); at = match.index + match[0].length;
  }
  return [...nodes, text.slice(at)];
}

export class ChatNavigation {
  constructor(chat) {
    this.chat = chat; this.window = new ChatWindow(); this.seq = 0;
    const mac = typeof navigator !== 'undefined' && /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent || '');
    this.searchBtn = h('button.btn.sm', {
      type: 'button', disabled: true, 'aria-pressed': 'false', 'aria-label': '查找',
      title: `查找本会话消息 · ${mac ? '⌘F' : 'Ctrl+F'}`,
      onclick: () => (!this.panel.hidden && this.mode === 'search' ? this.close(true) : this.open('search')),
    }, icon('search'));
    this.outlineBtn = h('button.btn.sm.chat-outline-toggle', {
      type: 'button', disabled: true, 'aria-pressed': 'false', 'aria-label': '提问目录',
      title: '浏览本会话提问目录',
      onclick: () => (!this.panel.hidden && this.mode === 'questions' ? this.close(true) : this.open('questions')),
    }, icon('outline'));
    const wide = document.documentElement?.dataset?.chatWidth === 'full';
    this.wide = wide;
    this.wideIcon = icon(wide ? 'restore' : 'maximize');
    const wideTitle = wide ? '恢复自适应适中页宽' : '铺满当前窗格宽度';
    this.wideBtn = h('button.btn.sm.chat-wide-toggle', { type: 'button', 'aria-pressed': String(wide), 'aria-label': '铺满', title: wideTitle, onclick: () => this.toggleWide() }, this.wideIcon);
    this.wideBtn.title = wideTitle;
    this.focusReading = false;
    this.savedRightPanel = null;
    this.applyingFocusPanel = false;
    this.unsubRightPanel = null;
    this.query = h('input.text.chat-find-query', { type: 'search', 'aria-label': '查找本会话消息', placeholder: '查找本会话消息…', autocomplete: 'off' });
    this.prev = h('button.icon-btn.chat-find-prev', { type: 'button', 'aria-label': '上一条', onclick: () => this.step(-1) }, icon('chevronDown'));
    this.next = h('button.icon-btn', { type: 'button', 'aria-label': '下一条', onclick: () => this.step(1) }, icon('chevronDown'));
    this.status = h('span.chat-find-status', { role: 'status' });
    this.retry = h('div.chat-find-retry', { hidden: true });
    this.rows = h('div.chat-find-results', { role: 'group', 'aria-label': '会话导航结果' });
    this.older = h('button.btn.sm', { type: 'button', onclick: () => this.load('before') });
    this.newer = h('button.btn.sm', { type: 'button', onclick: () => this.load('after') });
    this.panel = h('div.chat-find-panel', { hidden: true },
      h('div.chat-find-controls', this.query, this.prev, this.next,
        h('button.icon-btn', { type: 'button', title: '关闭会话导航 · Esc', 'aria-label': '关闭会话导航', onclick: () => this.close(true) }, icon('x'))),
      this.status, this.retry, this.rows, h('div.chat-find-pages', this.older, this.newer));
    this.actions = h('div.chat-navigation-actions', { role: 'group', 'aria-label': '会话导航', hidden: true }, this.searchBtn, this.outlineBtn, this.wideBtn);
    this.el = h('div.chat-navigation', { hidden: true }, this.panel);
    liveNavs.add(this);
    this.chat?.el?.classList?.toggle?.('chat-wide', wide);
    for (const button of [this.searchBtn, this.outlineBtn]) button.addEventListener('pointerdown', () => { if (this.panel.hidden) this.rememberFocus(); });
    this.ime = createImeGuard(); this.unbindIme = bindImeGuard(this.query, this.ime);
    this.query.addEventListener('input', () => {
      this.cancel(); this.window.clear(); this.hasPage = false; this.selected = null; this.paint();
      this.timer = setTimeout(() => { this.timer = null; this.load('latest'); }, 200);
    });
    this.query.addEventListener('keydown', (e) => {
      e.stopPropagation();
      if (this.ime.ownsKeyDown(e)) return;
      if (e.key === 'Enter') { e.preventDefault(); this.step(e.shiftKey ? -1 : 1); }
      if (e.key === 'Escape') { e.preventDefault(); this.close(true); }
      if (e.key === 'ArrowDown' && !e.metaKey && !e.ctrlKey && !e.altKey && !e.shiftKey && this.rows.children.length > 0) {
        e.preventDefault();
        const target = [...this.rows.children].find((r) => r.getAttribute('aria-current') === 'true') || this.rows.children[0];
        target?.focus?.({ preventScroll: true });
        target?.scrollIntoView?.({ block: 'nearest' });
      }
    });
    this.rows.addEventListener('keydown', (e) => {
      if (e.metaKey || e.ctrlKey || e.altKey || e.shiftKey || e.isComposing || this.ime.composing) return;
      const items = [...this.rows.children];
      if (!items.length) return;
      const current = e.target?.closest?.('.chat-find-result');
      const idx = items.indexOf(current);
      if (idx < 0) return;
      let nextIdx = -1;
      if (e.key === 'ArrowDown') nextIdx = Math.min(items.length - 1, idx + 1);
      else if (e.key === 'ArrowUp') {
        if (idx === 0 && this.mode === 'search' && !this.query.hidden) {
          e.preventDefault();
          this.query.focus({ preventScroll: true });
          return;
        }
        nextIdx = Math.max(0, idx - 1);
      } else if (e.key === 'Home') nextIdx = 0;
      else if (e.key === 'End') nextIdx = items.length - 1;
      else return;
      e.preventDefault();
      if (nextIdx !== idx) {
        items[nextIdx].focus({ preventScroll: true });
        items[nextIdx].scrollIntoView?.({ block: 'nearest' });
      }
    });
    const onEscape = (e) => {
      if (!this.panel.hidden && e.key === 'Escape' && !e.isComposing && !this.ime.composing) {
        e.preventDefault(); e.stopPropagation(); this.close(true);
      }
    };
    this.el.addEventListener('keydown', onEscape);
    this.actions.addEventListener('keydown', onEscape);
  }
  updateReady(ready) {
    const disabled = !ready;
    if (this.searchBtn.disabled !== disabled) this.searchBtn.disabled = disabled;
    if (this.outlineBtn.disabled !== disabled) this.outlineBtn.disabled = disabled;
    if (ready) this.resume();
  }
  toggleFocusReading() {
    if (this.focusReading) this.exitFocusReading({ restorePanel: true });
    else this.enterFocusReading();
  }
  enterFocusReading() {
    if (this.focusReading) return;
    const prev = typeof rightPanel === 'function' ? rightPanel() : 'none';
    this.savedRightPanel = prev && prev !== 'none' ? prev : null;
    this.focusReading = true;
    this.chat?.el?.classList?.toggle?.('chat-focus-reading', true);
    if (!this.unsubRightPanel && typeof bus !== 'undefined' && typeof bus?.on === 'function') {
      this.unsubRightPanel = bus.on('right-panel', (mode) => {
        if (!this.applyingFocusPanel && this.focusReading && mode && mode !== 'none') {
          this.exitFocusReading({ restorePanel: false });
        }
      });
    }
    if (this.savedRightPanel && typeof setRightPanel === 'function') {
      this.applyingFocusPanel = true;
      try { setRightPanel('none'); } finally { this.applyingFocusPanel = false; }
    }
    this.chat?.statusFloat?.refresh?.();
    this.chat?.delegations?.applyDockVisibility?.();
    this.chat?.scheduleResizeInput?.();
  }
  exitFocusReading({ restorePanel = true } = {}) {
    if (!this.focusReading) return;
    this.focusReading = false;
    this.unsubRightPanel?.();
    this.unsubRightPanel = null;
    this.chat?.el?.classList?.toggle?.('chat-focus-reading', false);
    const saved = this.savedRightPanel;
    this.savedRightPanel = null;
    if (restorePanel && saved && typeof setRightPanel === 'function') {
      this.applyingFocusPanel = true;
      try { setRightPanel(saved); } finally { this.applyingFocusPanel = false; }
    }
    this.chat?.statusFloat?.refresh?.();
    this.chat?.delegations?.applyDockVisibility?.();
    this.chat?.scheduleResizeInput?.();
  }
  toggleWide() {
    if (this.focusReading) this.exitFocusReading({ restorePanel: false });
    app.settings.chatWidth = this.wide ? 'comfortable' : 'full';
    saveSettings();
  }
  applyWide(wide) {
    const next = !!wide;
    this.wide = next;
    this.chat?.el?.classList?.toggle?.('chat-wide', next);
    if (this.wideBtn) {
      const title = next ? '恢复自适应适中页宽' : '铺满当前窗格宽度';
      this.wideBtn.setAttribute?.('aria-pressed', String(next));
      this.wideBtn.title = title;
      this.wideBtn.setAttribute?.('title', title);
      const nextIcon = icon(next ? 'restore' : 'maximize');
      if (this.wideIcon && typeof this.wideIcon.replaceWith === 'function') {
        this.wideIcon.replaceWith(nextIcon);
        this.wideIcon = nextIcon;
      } else if (typeof this.wideBtn.replaceChildren === 'function') {
        this.wideIcon = nextIcon;
        this.wideBtn.replaceChildren(nextIcon);
      }
    }
  }
  rememberFocus() {
    const el = document.activeElement;
    this.returnFocus = el ? { el, start: el.selectionStart, end: el.selectionEnd } : null;
  }
  // In the reading view an empty search opens the recent questions.
  // The terminal's separate outline can retain an unrelated search draft.
  get showingQuestions() {
    return this.mode === 'questions' || (this.chat.sessionMode && !this.query.value.trim());
  }
  open(mode = 'search') {
    if (!this.chat.identity || this.chat.waiting) return;
    if (this.panel.hidden && !this.returnFocus) this.rememberFocus();
    this.cancel(); this.mode = mode; this.selected = null; this.hasPage = false; this.window.clear();
    if (this.el) this.el.hidden = false;
    this.panel.hidden = false; this.query.hidden = mode !== 'search';
    this.query.placeholder = this.chat.sessionMode ? '查找会话消息，留空浏览提问' : '查找本会话消息…';
    this.searchBtn.setAttribute('aria-pressed', String(mode === 'search'));
    this.outlineBtn.setAttribute('aria-pressed', String(mode === 'questions'));
    this.paint();
    if (mode === 'search') { this.query.focus({ preventScroll: true }); this.query.select(); }
    this.load('latest');
  }
  close(restore = false) {
    this.cancel(); this.panel.hidden = true;
    if (this.el) this.el.hidden = true;
    this.searchBtn.setAttribute('aria-pressed', 'false'); this.outlineBtn.setAttribute('aria-pressed', 'false');
    this.clearHighlights();
    this.window.clear();
    this.selected = null;
    this.hasPage = false;
    this.rows.replaceChildren();
    this.rowsKey = '';
    this.retry.replaceChildren();
    if (restore) {
      const saved = this.returnFocus;
      if (saved?.el?.isConnected && (this.chat.el.contains(saved.el) || this.actions?.contains?.(saved.el))) {
        saved.el.focus({ preventScroll: true });
        if (typeof saved.el.setSelectionRange === 'function' && saved.start !== null) saved.el.setSelectionRange(saved.start, saved.end);
      } else this.chat.focus();
    }
    this.returnFocus = null;
  }
  reset() {
    this.close(); this.window.clear(); this.query.value = ''; this.mode = null; this.selected = null; this.hasPage = false; this.error = '';
    this.rows.replaceChildren(); this.rowsKey = ''; this.status.textContent = ''; this.status.dataset.error = 'false';
  }
  cancel() { clearTimeout(this.timer); this.timer = null; this.controller?.abort(); this.controller = null; this.locateController?.abort(); this.locateController = null; this.seq++; this.loading = false; this.reading = this.paused = this.failedRead = null; this.error = ''; this.retryFocus?.(); this.retryFocus = null; }
  pause() {
    // A completed failure has no active read to pause; keep its manual recovery.
    if (this.failedRead) return;
    const reading = this.paused || this.reading || (this.timer ? { dir: 'latest', pick: false } : null);
    this.cancel(); this.paused = reading;
    if (!this.panel.hidden) this.paint();
  }
  resume() {
    const reading = this.paused;
    if (!reading || this.panel.hidden || !this.chat.identity || this.chat.waiting || !this.chat.canPoll()) return;
    this.paused = null; this.load(reading.dir, reading.pick, reading.keepSelection);
  }
  async retryRead(failed) {
    if (this.failedRead !== failed || this.loading || this.panel.hidden || !this.chat.canRender()
      || !this.chat.sameSession(failed.context) || this.mode !== failed.mode
      || (this.mode === 'search' ? this.query.value.trim() : '') !== failed.query) return;
    const restore = this.chat.holdControlFocus(failed.button);
    // Recover only the GET. A previous next/previous action must not also move
    // the transcript or replace the user's current reading selection.
    const pending = this.load(failed.dir, false, true), seq = this.seq;
    this.retryFocus = restore;
    try { await pending; }
    finally {
      if (this.retryFocus === restore) this.retryFocus = null;
      restore(seq === this.seq && !this.panel.hidden && this.chat.sameSession(failed.context)
        ? this.failedRead?.button || (this.mode === 'search' ? this.query : this.outlineBtn) : null);
    }
  }
  async load(dir, pick = false, keepSelection = false) {
    if (this.loading || this.panel.hidden || !this.chat.identity) return;
    const query = this.mode === 'search' ? this.query.value.trim() : '';
    if (!this.showingQuestions && !query) { this.paint(); return; }
    this.cancel();
    if (this.window.move(dir)) { this.paint(); if (pick) this.select(dir === 'before' ? this.window.visible.at(-1) : this.window.visible[0]); return; }
    const seq = this.seq, identity = this.chat.identity;
    const ctl = new AbortController(); this.controller = ctl; this.loading = true;
    const reading = this.reading = { dir, pick, keepSelection, context: this.chat.sessionContext(), mode: this.mode, query };
    this.paint();
    const q = { session: identity.session, ...(this.showingQuestions ? { role: 'user' } : { q: query }) };
    if (dir === 'before') q.before = this.window.start;
    if (dir === 'after') q.after = this.window.end;
    try {
      const page = await this.chat.api.terminalChatNavigation(this.chat.p.id, q, ctl.signal);
      if (ctl.signal.aborted || seq !== this.seq || this.chat.identity !== identity) return;
      if (page.waiting) { this.error = page.waiting; return; }
      if (JSON.stringify(page.identity) !== this.chat.identityKey
        || page.source !== undefined && (page.source || '') !== (this.chat.source || '')) {
        this.chat.invalidateSession('session'); this.chat.poll(); return;
      }
      this.window.read(page, dir); this.hasPage = true; this.skipped = page.skipped || 0;
      if (!keepSelection) this.selected = null;
      this.loading = false; this.paint(); if (pick) this.select(dir === 'before' ? this.window.visible.at(-1) : this.window.visible[0]);
    } catch (e) {
      if (ctl.signal.aborted || seq !== this.seq) return;
      if (e.status === 409) { this.chat.invalidateSession(e.code === 'session_changed' ? 'session' : 'cursor'); this.chat.poll(); }
      else { this.error = `导航读取失败：${e.message}`; this.failedRead = reading; }
    } finally { if (seq === this.seq) { this.loading = false; this.reading = null; this.paint(); } }
  }
  paint() {
    const items = this.window.visible, questions = this.showingQuestions;
    const before = this.window.older, after = this.window.later;
    const idle = !questions && !this.query.value.trim();
    this.status.textContent = this.error || (idle ? '输入文字查找本会话的用户与助手消息' : this.paused ? '读取已暂停，返回后继续' : this.loading ? '正在读取本会话…' : !this.hasPage ? '' :
      [`${questions ? '提问目录' : '匹配消息'} · ${items.length} 条`, before ? '更早还有内容' : '', after ? '后面还有内容' : '', this.skipped ? `略过 ${this.skipped} 条超大记录` : ''].filter(Boolean).join(' · '));
    this.status.title = this.status.textContent;
    this.status.dataset.error = String(!!this.error);
    const failed = this.failedRead;
    this.retry.hidden = !failed;
    if (failed) failed.button ||= h('button.btn.sm', { type: 'button', 'aria-label': '重试读取会话导航', onclick: () => this.retryRead(failed) }, '重试');
    if (this.retry.children[0] !== failed?.button) this.retry.replaceChildren(...(failed ? [failed.button] : []));
    this.prev.disabled = this.loading || idle || !items.length && !before;
    this.next.disabled = this.loading || idle || !items.length && !after;
    this.prev.title = questions ? '上一条提问' : '上一条匹配消息'; this.next.title = questions ? '下一条提问' : '下一条匹配消息';
    this.older.textContent = questions ? '更早提问' : '继续向前查找'; this.newer.textContent = questions ? '更新提问' : '查看后面的匹配';
    this.older.hidden = !this.hasPage || !before; this.newer.hidden = !this.hasPage || !after;
    this.older.disabled = this.newer.disabled = this.loading;
    const qText = this.mode === 'search' ? this.query.value.trim() : '';
    const key = `${this.window.rev}:${questions ? 1 : 0}:${this.chat.agentLabel || ''}:${qText}`;
    if (key !== this.rowsKey) {
      this.rowsKey = key;
      this.rows.replaceChildren(...[...items].reverse().map(it => h('button.chat-find-result', { type: 'button', dataset: { id: it.id, offset: String(it.offset) }, onclick: () => this.select(it) },
        questions ? null : h('span.chat-find-role', it.role === 'user' ? '你' : this.chat.agentLabel), h('span', ...markedText(it.text, qText, it.role)))));
    }
    for (const row of this.rows.children) row.setAttribute('aria-current', String(sameItem({ id: row.dataset.id, offset: Number(row.dataset.offset) }, this.selected)));
  }
  async select(item) {
    if (!item || this.loading) return;
    this.locateController?.abort();
    const ctl = new AbortController();
    this.locateController = ctl;
    const seq = this.seq;
    const query = this.mode === 'search' ? this.query.value.trim() : '';
    this.selected = item; this.paint();
    try {
      await this.chat.locateMessage(item, query, {
        signal: ctl.signal,
        valid: () => !ctl.signal.aborted && seq === this.seq && !this.panel.hidden && sameItem(this.selected, item),
      });
    } finally {
      if (this.locateController === ctl) this.locateController = null;
    }
  }
  step(delta) {
    if (this.loading || this.panel.hidden) return;
    const items = this.window.visible, at = items.findIndex(it => sameItem(it, this.selected));
    if (at < 0 && items.length) { this.select(delta < 0 ? items.at(-1) : items[0]); return; }
    if (at >= 0 && items[at + delta]) { this.select(items[at + delta]); return; }
    if (delta < 0 && this.window.older) this.load('before', true);
    else if (delta > 0 && this.window.later) this.load('after', true);
  }
  clearHighlights() {
    const list = this.chat?.list;
    if (!list?.querySelectorAll) return;
    list.querySelectorAll('.chat-location').forEach(el => el.classList.remove('chat-location'));
    list.querySelectorAll('.chat-math-hit').forEach(el => el.classList.remove('chat-math-hit'));
    const parents = new Set();
    list.querySelectorAll('mark[data-chat-find]').forEach((el) => {
      if (el.parentNode) parents.add(el.parentNode);
      el.replaceWith(el.textContent);
    });
    for (const parent of parents) parent.normalize?.();
  }
  highlight(node, query) {
    this.clearHighlights();
    node.classList.add('chat-location');
    if (!query) return;
    const root = node.querySelector('.sv-text');
    if (!root) return;
    const qLower = query.toLowerCase();
    const shouldSkipText = (t) => {
      for (let cur = t?.parentNode; cur && cur !== root; cur = cur.parentNode) {
        if (cur.hidden) return true;
        const tag = String(cur.tagName || cur.localName || '').toLowerCase();
        if (tag === 'svg' || tag === 'math' || tag === 'annotation' || tag === 'annotation-xml' || tag === 'style' || tag === 'script') return true;
        if (cur.classList?.contains?.('sv-mermaid-diagram')
          || cur.classList?.contains?.('sv-code-head')
          || cur.classList?.contains?.('sv-math-block')
          || cur.classList?.contains?.('sv-math-inline')
          || cur.classList?.contains?.('sv-math-inline-display')) return true;
      }
      return false;
    };
    const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT), texts = [];
    while (walker.nextNode()) {
      if (!shouldSkipText(walker.currentNode)) texts.push(walker.currentNode);
    }
    for (const text of texts) if (text.nodeValue.toLowerCase().includes(qLower)) {
      const nodes = markedText(text.nodeValue, query);
      for (const el of nodes) if (typeof el !== 'string') el.dataset.chatFind = '';
      text.replaceWith(...nodes);
    }
    root.querySelectorAll?.('[data-tex]').forEach((el) => {
      if (String(el.dataset?.tex || '').toLowerCase().includes(qLower)) el.classList.add('chat-math-hit');
    });
  }
  dispose() {
    liveNavs.delete(this);
    this.unsubRightPanel?.();
    this.unsubRightPanel = null;
    this.cancel();
    this.window.clear();
    this.rows.replaceChildren();
    this.retry.replaceChildren();
    this.selected = null;
    this.returnFocus = null;
    this.unbindIme();
    this.actions?.remove?.();
    this.el?.remove?.();
  }
}

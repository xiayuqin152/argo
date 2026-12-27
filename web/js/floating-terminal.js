// A global view of one existing TerminalPane. The terminal module owns its
// socket, parser, search, input, pool and original tab; this module only moves
// that pane's DOM and persists the view's placement.
import { h, icon } from './util.js';
import { floatingRect, sanitizeFloatingTerminal } from './layout-model.js';
import { trackPointer } from './pointer-drag.js';

export class FloatingTerminal {
  constructor(env) {
    this.env = env;
    this.state = null;
    this.pane = null;
    this.activity = false;
    this.serial = 0;
    this.title = h('span.floating-terminal-title');
    this.move = h('button.floating-terminal-move', { type: 'button', 'aria-label': '移动浮动终端',
      title: '拖动移动；方向键移动，Shift 加速，Enter 聚焦终端' }, icon('terminal'), this.title);
    this.search = h('button.icon-btn', { type: 'button', title: '搜索终端', 'aria-label': '搜索浮动终端', onclick: () => env.search(this.pane) }, icon('search'));
    this.minimize = h('button.icon-btn', { type: 'button', title: '收起（终端继续运行）', 'aria-label': '收起浮动终端', onclick: () => this.collapse() }, icon('chevronDown'));
    this.closeButton = h('button.icon-btn', { type: 'button', title: '放回原位置（终端继续运行）', 'aria-label': '关闭浮层并放回终端', onclick: () => this.close() }, icon('x'));
    this.body = h('div.floating-terminal-body');
    this.resize = h('button.floating-terminal-resize', { type: 'button', 'aria-label': '调整浮动终端大小', title: '拖动缩放；方向键调整大小，Shift 加速' }, icon('maximize'));
    this.el = h('section.floating-terminal', { 'data-native-overlay': true, hidden: true, role: 'region', 'aria-label': '浮动终端' },
      h('div.floating-terminal-head', this.move, this.search, this.minimize, this.closeButton), this.body, this.resize);
    this.trigger = h('button.btn.floating-terminal-trigger', { 'data-native-overlay': true, hidden: true, type: 'button', onclick: () => this.show() }, icon('terminal'), h('span', '浮动终端'), h('span.floating-terminal-dot', { 'aria-hidden': 'true' }));
    document.body.append(this.el, this.trigger);
    this.bindGeometry(this.move, false);
    this.bindGeometry(this.resize, true);
    this.el.addEventListener('keydown', e => {
      // Escape in the shell belongs to the shell (vim, readline). On the
      // frame's controls it minimizes and returns the keyboard to its trigger.
      if (e.key === 'Escape' && !e.target.closest('.pane')) { e.preventDefault(); this.collapse(); }
    });
    this.mainEl = document.getElementById('main');
    this.sideEl = document.getElementById('sidebar');
    this.layoutFrame = 0;
    this._layoutState = null;
    this._layoutCollapsed = null;
    this._layoutActivity = null;
    this._placedEl = null;
    this._placedTrigger = null;
    this.observer = new ResizeObserver(() => {
      if (this.layoutFrame) { cancelAnimationFrame(this.layoutFrame); this.layoutFrame = 0; }
      this.layout();
    });
    for (const el of [this.mainEl, this.sideEl]) if (el) this.observer.observe(el);
    window.addEventListener('resize', () => this.scheduleLayout());
  }
  scheduleLayout() {
    if (!this.state || this.dragging || this.layoutFrame) return;
    if (typeof requestAnimationFrame !== 'function') { this.layout(); return; }
    this.layoutFrame = requestAnimationFrame(() => {
      this.layoutFrame = 0;
      this.layout();
    });
  }
  bounds() {
    const mainEl = this.mainEl?.isConnected ? this.mainEl : (this.mainEl = document.getElementById('main'));
    const side = this.sideEl?.isConnected ? this.sideEl : (this.sideEl = document.getElementById('sidebar'));
    const main = mainEl.getBoundingClientRect();
    const compact = !!(mainEl.classList?.contains?.('compact-panels'));
    const left = !compact && side?.offsetWidth ? side.getBoundingClientRect().right : main.left;
    return { x: left + 8, y: main.top + 8, width: Math.max(1, main.right - left - 16), height: Math.max(1, main.height - 16) };
  }
  save() { this.env.save(this.state); }
  owns(pane) { return !!pane && pane === this.pane; }
  visible(pane) { return this.owns(pane) && !this.state.collapsed && !document.hidden; }
  hasFocus() { return this.el.contains(document.activeElement); }
  paint() {
    const collapsed = !!this.state?.collapsed;
    const elHidden = !this.state || collapsed;
    const triggerHidden = !this.state || !collapsed;
    if (this.el.hidden !== elHidden) this.el.hidden = elHidden;
    if (this.trigger.hidden !== triggerHidden) this.trigger.hidden = triggerHidden;
    this.trigger.classList.toggle('new-activity', this.activity);
    const name = this.pane?.label() || '终端';
    const titleText = `${name} · ${this.state?.ctx?.replace(/^root:/, '') || ''}`;
    if (this.title.textContent !== titleText) this.title.textContent = titleText;
    const label = `展开浮动终端${this.activity ? '，有新输出' : ''}：${name}`;
    if (this.trigger.title !== label) {
      this.trigger.setAttribute('aria-label', label);
      this.trigger.title = label;
    }
    const disabled = !this.pane;
    if (this.search.disabled !== disabled) this.search.disabled = disabled;
    if (this.state && (this._layoutState !== this.state || this._layoutCollapsed !== collapsed || (collapsed && this._layoutActivity !== this.activity))) {
      this.layout();
    }
  }
  layout() {
    if (!this.state || this.dragging) return;
    const r = floatingRect(this.state.rect, this.bounds());
    this.place(r);
    this._layoutState = this.state;
    this._layoutCollapsed = !!this.state.collapsed;
    this._layoutActivity = this.activity;
  }
  place(r) {
    if (this.state.collapsed) {
      const w = this.trigger.offsetWidth, h = this.trigger.offsetHeight;
      const left = Math.max(r.x, r.x + r.width - w);
      const top = Math.max(r.y, r.y + r.height - h);
      const prev = this._placedTrigger;
      if (!prev || prev.left !== left || prev.top !== top) {
        this._placedTrigger = { left, top };
        Object.assign(this.trigger.style, { left: `${left}px`, top: `${top}px` });
      }
      return;
    }
    const prev = this._placedEl;
    if (!prev || prev.x !== r.x || prev.y !== r.y || prev.width !== r.width || prev.height !== r.height) {
      this._placedEl = { x: r.x, y: r.y, width: r.width, height: r.height };
      Object.assign(this.el.style, { left: `${r.x}px`, top: `${r.y}px`, width: `${r.width}px`, height: `${r.height}px` });
    }
  }
  attach(pane, { focus = true } = {}) {
    const chatScroll = pane?.chat?.captureScrollState?.();
    this.pane = pane;
    this.env.pin(pane, true);
    // A replacement resolved off-workspace has no parent; retain the source
    // slot until its workspace renders the new terminal there.
    if (!this.placeholder?.isConnected) this.placeholder = this.slot();
    if (pane.el.isConnected) pane.el.replaceWith(this.placeholder);
    this.body.replaceChildren(pane.el);
    pane.el.classList.add('in-floating-terminal');
    this.env.layoutChanged?.();
    this.paint();
    if (!this.state.collapsed) { pane.ensureOpen(); pane.refit(); if (focus) pane.focus(); }
    else if (!pane.sock) pane.connect();
    if (chatScroll) pane.chat?.restoreScrollState?.(chatScroll);
    this.env.visibilityChanged?.();
  }
  open(pane) {
    if (!pane || pane.kind !== 'terminal') return false;
    if (this.owns(pane)) return this.show();
    this.close({ focus: false });
    this.serial++;
    this.state = { hostID: pane.hostID, ws: pane.ws, id: pane.id, ctx: pane.ctx,
      collapsed: false, rect: floatingRect(null, this.bounds()) };
    this.save();
    this.attach(pane);
    return true;
  }
  async restore(raw) {
    this.state = sanitizeFloatingTerminal(raw);
    if (!this.state) return;
    this.paint();
    await this.resolve();
  }
  replace(id) {
    this.endDrag?.();
    this.serial++; // invalidate a pending resolve of the old terminal
    this.pane = null; // dispose must not forget/close the floating view
    this.state.id = id;
    this.activity = false;
    this.save();
  }
  async resolve() {
    const state = this.state, serial = ++this.serial;
    this.body.replaceChildren(h('p.floating-terminal-message', { role: 'status' }, '正在连接原终端…'));
    try {
      const pane = await this.env.resolve(state);
      if (serial !== this.serial) return;
      this.attach(pane, { focus: false });
    } catch (e) {
      if (serial !== this.serial) return;
      // Retain the binding on offline/error so a retry uses the same PTY.
      this.body.replaceChildren(h('div.floating-terminal-message', { role: 'status' }, h('p', `连接终端失败：${e.message}`),
        h('button.btn', { type: 'button', onclick: () => this.resolve() }, '重新连接'),
        h('button.btn', { type: 'button', onclick: () => this.close() }, '关闭浮层')));
    }
  }
  slot() {
    const el = h('div.pane.floating-terminal-slot', h('div', h('p', '此终端已放入浮层'),
      h('button.btn', { type: 'button', onclick: () => this.show() }, '查看浮动终端'),
      h('button.btn', { type: 'button', onclick: () => this.close() }, '放回原位置')));
    this.placeholder = el;
    return el;
  }
  toggle(pane) { return this.state ? (this.state.collapsed ? this.show() : this.collapse()) : this.open(pane); }
  show() {
    if (!this.state) return false;
    const wasHidden = !!(this.state.collapsed || this.el?.hidden);
    this.state.collapsed = false;
    this.activity = false;
    this.paint();
    if (this.pane?._updateDirty) { this.pane._updateDirty = false; this.pane.update?.(); }
    if (wasHidden) this.pane?.chat?.onReveal?.();
    this.pane?.ensureOpen();
    this.pane?.focus();
    this.save();
    this.env.visibilityChanged?.();
    return true;
  }
  collapse() {
    if (!this.state) return false;
    this.pane?.chat?.parkScrollState?.();
    this.state.collapsed = true;
    this.paint();
    this.trigger.focus();
    this.save();
    this.env.visibilityChanged?.();
    return true;
  }
  noteOutput(pane) {
    if (!this.owns(pane) || !this.state.collapsed || this.activity) return;
    this.activity = true;
    this.paint();
  }
  close({ focus = true } = {}) {
    if (!this.state) return false;
    this.endDrag?.();
    if (this.layoutFrame) { cancelAnimationFrame(this.layoutFrame); this.layoutFrame = 0; }
    this._layoutState = null;
    this._layoutCollapsed = null;
    this._layoutActivity = null;
    this._placedEl = null;
    this._placedTrigger = null;
    const pane = this.pane, state = this.state;
    this.serial++;
    this.state = null;
    this.pane = null;
    this.activity = false;
    if (pane) {
      const chatScroll = pane.chat?.captureScrollState?.();
      pane.el.classList.remove('in-floating-terminal');
      if (this.placeholder?.isConnected) {
        this.placeholder.replaceWith(pane.el);
        if (chatScroll) pane.chat?.restoreScrollState?.(chatScroll);
      } else {
        pane.chat?.parkScrollState?.();
        pane.el.remove(); // parked; showWorkspace will reuse the pooled pane
      }
      this.env.returnPane(pane, state, focus);
      this.env.pin(pane, false);
      if (chatScroll && pane.el.isConnected) pane.chat?.restoreScrollState?.(chatScroll);
    }
    this.body.replaceChildren();
    this.paint();
    this.save();
    if (focus && (!pane || !pane.host.offsetWidth)) this.env.focus();
    this.env.visibilityChanged?.();
    return true;
  }
  forget(pane) { if (this.owns(pane)) this.close({ focus: false }); }
  bindGeometry(control, resizing) {
    const next = (start, dx, dy, bounds) => floatingRect(resizing ? { ...start, width: start.width + dx, height: start.height + dy } : { ...start, x: start.x + dx, y: start.y + dy }, bounds);
    const apply = (start, dx, dy, bounds) => {
      const r = this.state.rect = next(start, dx, dy, bounds);
      if (resizing) this.place(r);
      else this.el.style.transform = `translate(${r.x - start.x}px, ${r.y - start.y}px)`;
    };
    control.addEventListener('pointerdown', e => {
      if (e.button !== 0 || !this.state) return;
      e.preventDefault();
      control.focus();
      const bounds = this.bounds(), start = floatingRect(this.state.rect, bounds), x = e.clientX, y = e.clientY;
      let frame = 0, latest;
      this.dragging = true;
      this.resizing = resizing;
      document.body.classList.add('dragging');
      this.endDrag = trackPointer(control, e, {
        move: ev => {
          latest = { x: ev.clientX - x, y: ev.clientY - y };
          if (!frame) frame = requestAnimationFrame(() => { frame = 0; if (this.state) apply(start, latest.x, latest.y, bounds); });
        },
        end: () => {
          cancelAnimationFrame(frame);
          if (this.state && latest) apply(start, latest.x, latest.y, bounds);
          this.dragging = false;
          this.resizing = false;
          this.el.style.transform = '';
          this.layout();
          document.body.classList.remove('dragging');
          this.endDrag = null;
          this.pane?.refit();
          this.env.dragEnded();
          this.save();
        },
      });
    });
    control.addEventListener('keydown', e => {
      if (!this.state || this.dragging) return;
      const delta = { ArrowLeft: [-1, 0], ArrowRight: [1, 0], ArrowUp: [0, -1], ArrowDown: [0, 1] }[e.key];
      if (!delta) { if (e.key === 'Enter') { e.preventDefault(); this.pane?.focus(); } return; }
      e.preventDefault();
      const step = e.shiftKey ? 40 : 10;
      const bounds = this.bounds();
      const r = this.state.rect = next(floatingRect(this.state.rect, bounds), delta[0] * step, delta[1] * step, bounds);
      this.place(r);
      this._layoutState = this.state;
      this._layoutCollapsed = !!this.state.collapsed;
      this._layoutActivity = this.activity;
      this.save();
    });
  }
}

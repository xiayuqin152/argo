// Compact user-message side rail for Chat UI (agent-chat.js).
//
// Reuses agentrail-model.js windowing, preview and auto-turn helpers and the
// .agent-rail* chrome. Zero bus subscriptions, zero ResizeObserver, zero
// polling timers: lifecycle, visibility, resize and item updates are driven
// directly by AgentChat hooks.
import { h } from './util.js';
import { copyText } from './clipboard.js';
import { MAX_TICKS, compactWindow, previewText, autoLabel, normalizeUserTurns } from './agentrail-model.js';

const SLOT_PX = 12;
const RAIL_PAD = 8;
const PREVIEW_LEAVE_MS = 300;
const FIRST_TURN = '已经是第一条用户消息';
const TICK_KEYS = '；按 C 复制全文，I 放进输入框';

function setAttr(el, name, value) {
  if (el.getAttribute(name) !== value) el.setAttribute(name, value);
}

function baseNativeId(id) {
  if (typeof id !== 'string' || !id) return '';
  if (id.startsWith('record:')) return id;
  const colon = id.indexOf(':');
  return colon >= 0 ? id.slice(0, colon) : id;
}

function sameChatTurns(a, b) {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i].nativeId !== b[i].nativeId
      || a[i].id !== b[i].id
      || a[i].offset !== b[i].offset
      || a[i].text !== b[i].text
      || a[i].by !== b[i].by) return false;
  }
  return true;
}

export function normalizeChatTurns(list) {
  const meta = new Map();
  const raw = [];
  for (const t of Array.isArray(list) ? list : []) {
    const id = typeof t?.id === 'string' && t.id ? t.id : '';
    const nativeId = typeof t?.nativeId === 'string' && t.nativeId ? t.nativeId : baseNativeId(id);
    if (!nativeId || meta.has(nativeId)) continue;
    meta.set(nativeId, {
      id: id || nativeId,
      offset: Number.isFinite(t?.offset) ? t.offset : null,
      mergedIds: Array.isArray(t?.mergedIds) ? t.mergedIds : null,
    });
    raw.push({ ...t, nativeId });
  }
  return normalizeUserTurns(raw).map((turn) => {
    const m = meta.get(turn.nativeId);
    return {
      ...turn,
      id: m?.id || turn.nativeId,
      offset: m?.offset ?? null,
      ...(m?.mergedIds ? { mergedIds: m.mergedIds } : {}),
    };
  });
}

function turnWhat(turn) {
  if (turn.by === 'argo') return `${autoLabel(turn)}（不是你发的）`;
  return `用户消息：${previewText(turn.text, 60) || '（无文字内容）'}`;
}

export class ChatRail {
  constructor(chat) {
    this.chat = chat;
    this.turns = [];
    this.shown = [];
    this.cap = MAX_TICKS;
    this.windowStart = null;
    this.focusIndex = null;
    this.activeIndex = null;
    this.currentIndex = null;
    this.navIndex = null;
    this.visible = false;
    this.disposed = false;
    this.remoteLoaded = false;
    this.turnsStale = true;
    this.loading = false;
    this.reloadAfterLoad = false;
    this.loadSeq = 0;
    this.loadCtl = null;
    this.etag = '';
    this.cachedData = null;
    this.lastUserRev = '';
    this.lastEventRev = '';
    this.leaveTimer = 0;
    this.scrollFrame = 0;
    this.jumpLock = false;
    this.jumping = 0;
    this.jumpSeq = 0;
    this.jumpUnlockFrame = 0;
    this.lastJumpScrollTop = undefined;

    this.status = h('div.sr-only', { role: 'status', 'aria-live': 'polite' });
    this.preview = h('div.agent-rail-preview', { hidden: true });
    this.el = h('div.agent-rail.chat-rail', {
      role: 'group', tabindex: '0', 'aria-label': '用户消息', 'aria-orientation': 'vertical',
    }, this.preview, this.status);
    this.el.hidden = true;
    this.el.dataset.state = 'hidden';

    this.el.addEventListener('pointerleave', () => {
      clearTimeout(this.leaveTimer);
      this.leaveTimer = setTimeout(() => {
        this.leaveTimer = 0;
        if (!this.disposed && !this.el.contains(document.activeElement)) this.close();
      }, PREVIEW_LEAVE_MS);
    });
    this.el.addEventListener('pointerenter', () => {
      clearTimeout(this.leaveTimer);
      this.leaveTimer = 0;
    });
    this.el.addEventListener('focusout', (e) => {
      if (!this.el.contains(e.relatedTarget)) this.close();
    });
    this.el.addEventListener('keydown', (e) => this.onKeyDown(e));
    this.el.addEventListener('wheel', (e) => this.onWheel(e), { passive: false });

    this.onDocPointerDown = (e) => {
      if (!this.el.contains(e.target)) this.close();
    };
    this.onDocKeyDown = (e) => {
      if (e.key === 'Escape' && this.el.contains(document.activeElement) && !this.preview.hidden) {
        e.preventDefault();
        e.stopPropagation();
        this.close();
        this.el.focus();
      }
    };
    document.addEventListener('pointerdown', this.onDocPointerDown, true);
    document.addEventListener('keydown', this.onDocKeyDown, true);

    this.onScroll = () => {
      if (this.disposed || !this.visible || !this.turns.length) return;
      if (this.jumping > 0) {
        this.lastJumpScrollTop = this.chat.scroller?.scrollTop;
        return;
      }
      if (this.jumpLock) {
        this.jumpLock = false;
        if (this.jumpUnlockFrame && typeof cancelAnimationFrame === 'function') {
          cancelAnimationFrame(this.jumpUnlockFrame);
          this.jumpUnlockFrame = 0;
        }
      } else {
        this.navIndex = null;
      }
      if (typeof requestAnimationFrame !== 'function') {
        this.updateCurrentFromScroll();
        return;
      }
      if (this.scrollFrame) return;
      this.scrollFrame = requestAnimationFrame(() => {
        this.scrollFrame = 0;
        if (!this.disposed && this.visible) this.updateCurrentFromScroll();
      });
    };
    this.chat.scroller?.addEventListener?.('scroll', this.onScroll, { passive: true });
  }

  // ---- AgentChat lifecycle hooks ------------------------------------------

  shouldBeVisible() {
    return !this.disposed && !!this.chat.active && !!this.chat.visible
      && !document.hidden && !!this.chat.identity && !this.chat.waiting;
  }

  syncVisibility() {
    if (this.disposed) return;
    const next = this.shouldBeVisible();
    if (next === this.visible) {
      if (next && (!this.remoteLoaded || this.turnsStale) && !this.loading) {
        if (typeof this.chat.api?.terminalUserTurns === 'function') void this.loadTurns();
      }
      return;
    }
    this.visible = next;
    if (next) {
      this.cap = this.computeCap();
      if (!this.remoteLoaded) this.applyTurns(this.turnsFromChat(), false);
      this.renderTicks();
      this.updateCurrentFromScroll();
      if ((!this.remoteLoaded || this.turnsStale) && typeof this.chat.api?.terminalUserTurns === 'function') {
        void this.loadTurns();
      }
    } else {
      clearTimeout(this.leaveTimer);
      this.leaveTimer = 0;
      if (this.scrollFrame && typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(this.scrollFrame);
        this.scrollFrame = 0;
      }
      if (this.loadCtl) {
        this.loadCtl.abort();
        this.loadCtl = null;
        this.loading = false;
        this.turnsStale = true;
      }
      this.close();
      this.el.hidden = true;
      this.el.dataset.state = 'hidden';
    }
  }

  onResize() {
    if (this.disposed || !this.visible) return;
    const nextCap = this.computeCap();
    if (nextCap === this.cap) return;
    this.cap = nextCap;
    if (this.windowStart !== null) {
      this.windowStart = Math.min(this.windowStart, Math.max(0, this.turns.length - nextCap));
    }
    this.renderTicks();
  }

  onSessionReset() {
    clearTimeout(this.leaveTimer);
    this.leaveTimer = 0;
    if (this.scrollFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.scrollFrame);
      this.scrollFrame = 0;
    }
    if (this.jumpUnlockFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.jumpUnlockFrame);
      this.jumpUnlockFrame = 0;
    }
    this.jumpLock = false;
    this.loadCtl?.abort();
    this.loadCtl = null;
    this.loading = false;
    this.reloadAfterLoad = false;
    this.loadSeq++;
    this.etag = '';
    this.cachedData = null;
    this.remoteLoaded = false;
    this.turnsStale = true;
    this.lastUserRev = '';
    this.lastEventRev = '';
    this.turns = [];
    this.shown = [];
    this.windowStart = null;
    this.focusIndex = null;
    this.activeIndex = null;
    this.currentIndex = null;
    this.navIndex = null;
    this.close();
    this.visible = this.shouldBeVisible();
    this.renderTicks();
  }

  onItemsChanged() {
    if (this.disposed) return;
    const rev = this.userItemsRevision();
    const fallback = this.turnsFromChat();
    if (!this.remoteLoaded) {
      this.applyTurns(fallback, false);
    }
    if (rev !== this.lastUserRev) {
      this.lastUserRev = rev;
      this.turnsStale = true;
    }
    this.syncVisibility();
    if (this.visible) {
      if (this.turnsStale && typeof this.chat.api?.terminalUserTurns === 'function') {
        void this.loadTurns();
      } else {
        this.updateCurrentFromScroll();
      }
    }
  }

  onAgentActivity(m = null) {
    if (this.disposed) return;
    if (m?.revision && this.remoteLoaded && m.revision === this.lastEventRev) return;
    this.turnsStale = true;
    if (!this.visible) return;
    if (typeof this.chat.api?.terminalUserTurns !== 'function') return;
    if (this.loading) { this.reloadAfterLoad = true; return; }
    void this.loadTurns();
  }

  // ---- Turn data loading & fallback ---------------------------------------

  userItemsRevision() {
    const visible = this.chat.windowPage?.visible;
    const source = Array.isArray(visible) ? visible : [...(this.chat.items?.values?.() || [])];
    let count = 0;
    let last = null;
    for (const it of source) {
      if (it?.type === 'message' && it.role === 'user') {
        count++;
        last = it;
      }
    }
    if (!last) return '0';
    return `${count}:${last.id}:${last.offset ?? ''}:${(last.text || '').length}:${last.images?.length || 0}`;
  }

  turnsFromChat() {
    const groups = typeof this.chat.projection === 'function' ? this.chat.projection()?.groups : null;
    if (Array.isArray(groups)) {
      const users = [];
      for (const g of groups) {
        if (g?.kind !== 'user') continue;
        const imgCount = Array.isArray(g.images) ? g.images.length : 0;
        const text = g.text || (imgCount > 1 ? `[${imgCount} 张图片]` : imgCount === 1 ? '[图片]' : '');
        users.push({
          id: g.id,
          nativeId: baseNativeId(g.id),
          offset: Number.isFinite(g.offset) ? g.offset : null,
          text,
          at: g.at || '',
          mergedIds: g.mergedIds || [g.id],
        });
      }
      return normalizeChatTurns(users);
    }
    const visible = this.chat.windowPage?.visible;
    const rows = Array.isArray(visible) ? visible : [...(this.chat.items?.values?.() || [])];
    const users = rows
      .filter((it) => it?.type === 'message' && it.role === 'user')
      .map((it) => ({
        id: it.id,
        nativeId: baseNativeId(it.id),
        offset: Number.isFinite(it.offset) ? it.offset : null,
        text: it.text || '',
        at: it.at || '',
      }));
    return normalizeChatTurns(users);
  }

  applyTurns(next, remote) {
    if (remote) this.remoteLoaded = true;
    if (sameChatTurns(this.turns, next)) {
      if (this.visible) this.renderTicks();
      return;
    }
    const remap = (i) => {
      if (i === null || i === undefined) return null;
      const nid = this.turns[i]?.nativeId;
      if (!nid) return null;
      const idx = next.findIndex((t) => t.nativeId === nid);
      return idx < 0 ? null : idx;
    };
    this.focusIndex = remap(this.focusIndex);
    this.activeIndex = remap(this.activeIndex);
    this.currentIndex = remap(this.currentIndex);
    this.navIndex = remap(this.navIndex);
    this.turns = next;
    if (this.windowStart !== null) {
      this.windowStart = Math.min(this.windowStart, Math.max(0, next.length - this.cap));
    }
    if (this.visible) {
      this.renderTicks();
      this.updateCurrentFromScroll();
    }
  }

  async loadTurns() {
    if (this.disposed || !this.visible || !this.chat.identity || this.chat.waiting) return;
    if (typeof this.chat.api?.terminalUserTurns !== 'function') {
      this.applyTurns(this.turnsFromChat(), false);
      this.turnsStale = false;
      return;
    }
    if (this.loading) {
      this.turnsStale = true;
      this.reloadAfterLoad = true;
      return;
    }
    this.loading = true;
    this.turnsStale = false;
    this.reloadAfterLoad = false;
    const seq = ++this.loadSeq;
    const identity = this.chat.identity;
    const ctl = new AbortController();
    this.loadCtl = ctl;
    let d = null;
    let failed = false;
    try {
      const conditional = this.etag && this.cachedData ? { etag: this.etag, data: this.cachedData } : null;
      const q = identity?.session ? { session: identity.session } : {};
      const reply = await this.chat.api.terminalUserTurns(this.chat.p.id, q, { signal: ctl.signal, conditional });
      if (reply && typeof reply === 'object' && 'notModified' in reply) {
        if (reply.etag) this.etag = reply.etag;
        if (!reply.notModified && reply.data) this.cachedData = reply.data;
        d = reply.notModified ? this.cachedData : reply.data;
      } else {
        d = reply;
      }
    } catch (e) {
      failed = true;
      if (e?.status === 409 || e?.code === 'session_changed') {
        this.etag = '';
        this.cachedData = null;
      }
    }
    if (this.loadCtl === ctl) this.loadCtl = null;
    if (this.disposed || ctl.signal.aborted || seq !== this.loadSeq || this.chat.identity !== identity) return;
    this.loading = false;
    const dirty = this.reloadAfterLoad;
    this.reloadAfterLoad = false;
    if (!failed && d?.waiting) {
      this.turnsStale = true;
      this.applyTurns([], false);
    } else if (!failed && d && Array.isArray(d.userTurns)) {
      const next = normalizeChatTurns(d.userTurns);
      if (typeof d.revision === 'string') this.lastEventRev = d.revision;
      this.applyTurns(next, true);
    } else {
      this.turnsStale = true;
      if (!this.remoteLoaded) this.applyTurns(this.turnsFromChat(), false);
    }
    if (dirty && this.visible && !this.disposed) {
      this.turnsStale = true;
      void this.loadTurns();
    }
  }

  // ---- Compact ticks & rendering ------------------------------------------

  computeCap() {
    const height = this.chat.scroller?.clientHeight || this.chat.el?.clientHeight || 0;
    if (!height) return MAX_TICKS;
    const room = Math.max(SLOT_PX, Math.floor(height / 2) - 2 * RAIL_PAD);
    return Math.max(1, Math.min(MAX_TICKS, Math.floor(room / SLOT_PX)));
  }

  tickEl(index) {
    if (index === null || index === undefined) return undefined;
    const tag = String(index);
    for (const el of this.el.children) {
      if (el.dataset?.turn === tag && el.classList?.contains?.('agent-rail-tick')) return el;
    }
    return undefined;
  }

  tickLabel(turn) {
    return `${turnWhat(turn)}。点击跳到这条消息${TICK_KEYS}`;
  }

  renderTicks() {
    if (this.disposed) return;
    if (!this.visible) {
      this.el.hidden = true;
      this.el.dataset.state = 'hidden';
      this.shown = [];
      return;
    }
    this.cap = this.computeCap();
    this.shown = [];
    if (!this.turns.length) {
      for (const el of [...this.el.children]) {
        if (el !== this.preview && el !== this.status) el.remove();
      }
      this.close();
      this.el.hidden = true;
      this.el.dataset.state = 'empty';
      setAttr(this.el, 'aria-label', '没有用户消息');
      this.status.textContent = '没有用户消息';
      return;
    }
    const win = compactWindow(this.turns.length, this.cap, { start: this.windowStart, focus: this.focusIndex });
    const existing = new Map();
    for (const el of [...this.el.children]) {
      if (el === this.preview || el === this.status) continue;
      if (el.classList?.contains?.('agent-rail-tick') && el.dataset?.nativeId) {
        existing.set(el.dataset.nativeId, el);
      } else {
        el.remove();
      }
    }
    const ordered = [];
    for (let i = win.start; i < win.end; i++) {
      const turn = this.turns[i];
      let btn = existing.get(turn.nativeId);
      const isArgo = turn.by === 'argo';
      const isOn = i === this.activeIndex;
      const isCurrent = i === this.currentIndex;
      const label = this.tickLabel(turn);
      const title = isArgo ? autoLabel(turn) : (previewText(turn.text, 60) || '（无文字内容）');
      if (!btn) {
        btn = h('button.agent-rail-tick', {
          type: 'button',
          tabindex: '-1',
          dataset: { turn: String(i), nativeId: turn.nativeId },
          onmousedown: (e) => e.preventDefault(),
          onpointerenter: () => this.hover(Number(btn.dataset.turn), false),
          onfocus: () => this.hover(Number(btn.dataset.turn), true),
          onclick: (e) => { e.preventDefault(); void this.activate(Number(btn.dataset.turn)); },
        }, h('span.bar'));
      } else {
        existing.delete(turn.nativeId);
      }
      if (btn.dataset.turn !== String(i)) btn.dataset.turn = String(i);
      btn.classList.toggle('argo', isArgo);
      btn.classList.toggle('on', isOn);
      btn.classList.toggle('current', isCurrent);
      setAttr(btn, 'aria-label', label);
      setAttr(btn, 'title', title);
      ordered.push(btn);
      this.shown.push(i);
    }
    for (const stale of existing.values()) stale.remove();
    const desired = [this.preview, this.status, ...ordered];
    for (let i = 0; i < desired.length; i++) {
      const node = desired[i];
      if (this.el.children[i] !== node) {
        if (typeof this.el.insertBefore === 'function') this.el.insertBefore(node, this.el.children[i] || null);
        else this.el.append(node);
      }
    }
    this.el.hidden = false;
    setAttr(this.el, 'data-state', 'available');
    setAttr(this.el, 'tabindex', '0');
    const from = win.start + 1;
    const to = win.end;
    const n = this.turns.length;
    setAttr(this.el, 'aria-label', n > this.shown.length
      ? `用户消息 ${n} 条，当前显示第 ${from} 至 ${to} 条`
      : `用户消息 ${n} 条`);
    if (this.activeIndex !== null) this.renderPreview(this.activeIndex);
  }

  // ---- Scroll-based current turn tracking ---------------------------------

  setCurrentIndex(next) {
    if (next === this.currentIndex) return;
    const prev = this.currentIndex;
    this.currentIndex = next;
    if (prev !== null) this.tickEl(prev)?.classList?.toggle?.('current', false);
    if (next !== null) this.tickEl(next)?.classList?.toggle?.('current', true);
  }

  findTurnIndexForNode(node) {
    if (!node || !this.turns.length) return -1;
    const id = node.dataset?.id || '';
    const ids = Array.isArray(node._chatIds) ? node._chatIds : null;
    const hasOff = node.dataset?.offset !== undefined && node.dataset?.offset !== '';
    const off = hasOff ? Number(node.dataset.offset) : NaN;
    for (let i = 0; i < this.turns.length; i++) {
      const t = this.turns[i];
      if (id && t.id === id) return i;
      if (ids && ids.includes(t.id)) return i;
      if (Number.isFinite(off) && t.offset !== null && t.offset === off) return i;
    }
    return -1;
  }

  updateCurrentFromScroll() {
    if (this.disposed || !this.visible || !this.turns.length) {
      this.setCurrentIndex(null);
      return;
    }
    const list = this.chat.list;
    const scroller = this.chat.scroller;
    if (!list || !scroller || typeof scroller.getBoundingClientRect !== 'function') return;
    const userNodes = [...list.querySelectorAll('.chat-message')].filter((el) => el.dataset?.role === 'user');
    if (!userNodes.length) {
      this.setCurrentIndex(null);
      return;
    }
    const sRect = scroller.getBoundingClientRect();
    const threshold = sRect.top + 48;
    let best = null;
    for (const node of userNodes) {
      if (typeof node.getBoundingClientRect !== 'function') continue;
      const top = node.getBoundingClientRect().top;
      if (top <= threshold) best = node;
      else {
        if (!best) best = node;
        break;
      }
    }
    const idx = this.findTurnIndexForNode(best);
    this.setCurrentIndex(idx >= 0 ? idx : null);
  }

  // ---- Hover preview & actions --------------------------------------------

  hover(index, viaFocus = false) {
    const turn = this.turns[index];
    if (!turn) return;
    if (this.activeIndex !== null && this.activeIndex !== index) {
      this.tickEl(this.activeIndex)?.classList?.toggle?.('on', false);
    }
    this.activeIndex = index;
    if (viaFocus) this.focusIndex = index;
    this.tickEl(index)?.classList?.toggle?.('on', true);
    this.renderPreview(index);
  }

  renderPreview(index) {
    const turn = this.turns[index];
    const btn = this.tickEl(index);
    if (!turn || !btn) { this.close(); return; }
    const text = previewText(turn.text, 220) || '（这条用户消息没有文字）';
    const full = turn.text || '';
    const canDraft = !!full && !!this.chat.identity && !this.chat.waiting && !this.chat.input?.disabled && !this.chat.modelSwitching;
    const act = (label, run, { disabled = false } = {}) => h('button.agent-rail-act', {
      type: 'button',
      tabindex: '-1',
      disabled: !full || disabled,
      onpointerdown: (e) => e.preventDefault(),
      onclick: (e) => { e.stopPropagation(); run(full); },
    }, label);
    this.preview.replaceChildren(
      turn.by === 'argo'
        ? h('div.txt', h('span.argo-tag', { title: turn.error || '' }, autoLabel(turn)))
        : h('div.txt', text),
      h('div.act', '点击跳到这条消息'),
      h('div.btns',
        act('复制全文', (t) => this.copyTurn(t)),
        act('放进输入框', (t) => this.draftTurn(t), { disabled: !canDraft }),
      ),
    );
    this.preview.hidden = false;
    this.positionPreview(btn);
  }

  positionPreview(btn = this.tickEl(this.activeIndex)) {
    if (!btn || this.preview.hidden) return;
    const railHeight = this.el.clientHeight || 0;
    const y = (btn.offsetTop || 0) + (btn.offsetHeight || SLOT_PX) / 2;
    const pw = Math.max(100, Math.min(280, (this.chat.el?.clientWidth || 300) - 42));
    if (this.preview.style.width !== pw + 'px') this.preview.style.width = pw + 'px';
    const ph = this.preview.offsetHeight || 90;
    const top = Math.max(0, Math.min(Math.max(0, railHeight - ph), y - ph / 2)) + 'px';
    if (this.preview.style.top !== top) this.preview.style.top = top;
  }

  copyTurn(text) {
    if (text && typeof copyText === 'function') copyText(text, '已复制这条消息的全文');
  }

  draftTurn(text) {
    if (!text) return false;
    const ok = this.chat.insertDraft?.(text);
    if (ok) this.close();
    return !!ok;
  }

  close() {
    if (this.activeIndex !== null) {
      this.tickEl(this.activeIndex)?.classList?.toggle?.('on', false);
    }
    this.activeIndex = null;
    this.preview.hidden = true;
    this.preview.textContent = '';
  }

  announce(text) { this.status.textContent = text; }

  // ---- Jumping & ⌘↑ / ⌘↓ navigation --------------------------------------

  findMessageNode(turn) {
    if (!turn || !this.chat.list) return null;
    const nodes = [...this.chat.list.querySelectorAll('.chat-message')].filter((el) => el.dataset?.role === 'user');
    const byId = nodes.find((el) => el.dataset?.id === turn.id || el._chatIds?.includes?.(turn.id));
    if (byId) return byId;
    if (turn.offset === null) return null;
    const targetBase = baseNativeId(turn.id || turn.nativeId);
    return nodes.find((el) => {
      if (el.dataset?.offset === undefined || el.dataset?.offset === '' || Number(el.dataset.offset) !== turn.offset) return false;
      const elBase = baseNativeId(el.dataset?.id || '');
      return !targetBase || !elBase || elBase === targetBase;
    }) || null;
  }

  armPostJumpLock(scrollBefore) {
    const scroller = this.chat.scroller;
    const scrollAfter = scroller?.scrollTop;
    const pendingAsyncScroll = typeof requestAnimationFrame === 'function'
      && scroller
      && scrollAfter !== scrollBefore
      && scrollAfter !== this.lastJumpScrollTop;
    if (this.jumpUnlockFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.jumpUnlockFrame);
      this.jumpUnlockFrame = 0;
    }
    this.jumpLock = pendingAsyncScroll;
    if (pendingAsyncScroll) {
      this.jumpUnlockFrame = requestAnimationFrame(() => {
        this.jumpUnlockFrame = 0;
        this.jumpLock = false;
      });
    }
  }

  async activate(index) {
    const turn = this.turns[index];
    if (!turn || this.disposed) return false;
    const seq = ++this.jumpSeq;
    this.focusIndex = null;
    const fromKeyboard = this.el.contains(document.activeElement);
    const scroller = this.chat.scroller;
    const node = this.findMessageNode(turn);
    if (node) {
      const scrollBefore = scroller?.scrollTop;
      this.lastJumpScrollTop = undefined;
      this.jumping++;
      try {
        if (scroller && typeof node.getBoundingClientRect === 'function' && typeof scroller.getBoundingClientRect === 'function') {
          scroller.scrollTop += node.getBoundingClientRect().top - scroller.getBoundingClientRect().top - 16;
        }
      } finally {
        this.jumping = Math.max(0, this.jumping - 1);
      }
      this.armPostJumpLock(scrollBefore);
      this.chat.stuck = false;
      if (this.chat.jump) this.chat.jump.hidden = false;
      this.chat.navigation?.highlight?.(node, '');
      this.navIndex = index;
      this.setCurrentIndex(index);
      if (fromKeyboard) scroller?.focus?.({ preventScroll: true });
      this.announce('已跳到这条用户消息');
      return true;
    }
    if (turn.offset === null) return false;
    const scrollBefore = scroller?.scrollTop;
    this.lastJumpScrollTop = undefined;
    this.jumping++;
    try {
      await this.chat.locateMessage({ id: turn.id, offset: turn.offset }, '');
    } finally {
      this.jumping = Math.max(0, this.jumping - 1);
    }
    if (this.disposed || seq !== this.jumpSeq) return false;
    const landed = this.findMessageNode(turn);
    if (!landed) return false;
    this.armPostJumpLock(scrollBefore);
    this.navIndex = index;
    this.setCurrentIndex(index);
    if (fromKeyboard) scroller?.focus?.({ preventScroll: true });
    this.announce('已跳到这条用户消息');
    return true;
  }

  navigable() {
    return !this.disposed && this.el.dataset.state === 'available' && this.turns.length > 0;
  }

  step(dir) {
    if (!this.navigable()) return false;
    const n = this.turns.length;
    if (dir < 0) {
      let target;
      if (this.navIndex !== null) {
        if (this.navIndex <= 0) {
          this.announce(FIRST_TURN);
          return FIRST_TURN;
        }
        target = this.navIndex - 1;
      } else if (this.chat.stuck && this.chat.mode === 'latest') {
        const lastIdx = n - 1;
        const lastNode = this.findMessageNode(this.turns[lastIdx]);
        const scroller = this.chat.scroller;
        const lastAboveTop = lastNode && scroller && typeof lastNode.getBoundingClientRect === 'function' && typeof scroller.getBoundingClientRect === 'function'
          ? lastNode.getBoundingClientRect().top < scroller.getBoundingClientRect().top + 8
          : false;
        if (lastAboveTop || this.currentIndex === null || this.currentIndex !== lastIdx) {
          target = lastIdx;
        } else if (lastIdx === 0) {
          this.announce(FIRST_TURN);
          return FIRST_TURN;
        } else {
          target = lastIdx - 1;
        }
      } else {
        const ref = this.currentIndex ?? n;
        if (ref <= 0) {
          this.announce(FIRST_TURN);
          return FIRST_TURN;
        }
        target = ref - 1;
      }
      void this.activate(target);
      return true;
    }
    const ref = this.navIndex ?? this.currentIndex;
    if (ref === null || ref >= n - 1) {
      this.navIndex = null;
      if (this.chat.mode === 'history') void this.chat.latest();
      else this.chat.bottom?.();
      this.announce('已回到底部');
      return true;
    }
    void this.activate(ref + 1);
    return true;
  }

  // ---- Wheel & keyboard interaction ---------------------------------------

  onWheel(e) {
    if (!this.shown.length || this.turns.length <= this.cap) return;
    e.preventDefault();
    const win = compactWindow(this.turns.length, this.cap, { start: this.windowStart, focus: this.focusIndex });
    const dir = e.deltaY > 0 ? 1 : -1;
    const next = Math.max(0, Math.min(Math.max(0, this.turns.length - this.cap), win.start + dir * this.cap));
    this.windowStart = next;
    this.close();
    this.renderTicks();
    this.status.textContent = `显示第 ${next + 1} 至 ${Math.min(this.turns.length, next + this.cap)} 条用户消息`;
  }

  onKeyDown(e) {
    const n = this.turns.length;
    if (!n) return;
    const win = compactWindow(n, this.cap, { start: this.windowStart, focus: this.focusIndex });
    let next = null;
    if (e.key === 'ArrowDown') next = this.focusIndex === null ? win.start : Math.min(n - 1, this.focusIndex + 1);
    else if (e.key === 'ArrowUp') next = this.focusIndex === null ? win.end - 1 : Math.max(0, this.focusIndex - 1);
    else if (e.key === 'Home') next = 0;
    else if (e.key === 'End') next = n - 1;
    else if (e.key === 'PageDown') next = Math.min(n - 1, (this.focusIndex ?? win.start) + this.cap);
    else if (e.key === 'PageUp') next = Math.max(0, (this.focusIndex ?? win.end - 1) - this.cap);
    else if (e.key === 'Enter' && this.focusIndex !== null && this.turns[this.focusIndex]) {
      e.preventDefault();
      void this.activate(this.focusIndex);
      return;
    } else if ((e.key === 'c' || e.key === 'i') && !e.metaKey && !e.ctrlKey && !e.altKey && this.focusIndex !== null && this.turns[this.focusIndex]) {
      e.preventDefault();
      const full = this.turns[this.focusIndex].text || '';
      if (e.key === 'c') this.copyTurn(full); else this.draftTurn(full);
      return;
    } else if (e.key === 'Escape') {
      if (!this.preview.hidden) {
        e.preventDefault();
        e.stopPropagation();
        this.close();
        this.el.focus();
      }
      return;
    }
    if (next === null) return;
    e.preventDefault();
    this.focusIndex = next;
    this.windowStart = Math.max(0, Math.min(Math.max(0, n - this.cap), next - Math.floor(this.cap / 2)));
    if (next === 0) this.windowStart = 0;
    if (next === n - 1) this.windowStart = Math.max(0, n - this.cap);
    this.renderTicks();
    this.tickEl(next)?.focus?.({ preventScroll: true });
    this.hover(next, true);
  }

  dispose() {
    if (this.disposed) return;
    this.disposed = true;
    clearTimeout(this.leaveTimer);
    this.leaveTimer = 0;
    if (this.scrollFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.scrollFrame);
      this.scrollFrame = 0;
    }
    if (this.jumpUnlockFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.jumpUnlockFrame);
      this.jumpUnlockFrame = 0;
    }
    this.jumpLock = false;
    this.loadCtl?.abort();
    this.loadCtl = null;
    this.chat.scroller?.removeEventListener?.('scroll', this.onScroll);
    document.removeEventListener('pointerdown', this.onDocPointerDown, true);
    document.removeEventListener('keydown', this.onDocKeyDown, true);
    this.el.remove();
  }
}

// Persona-style left-gutter user-message navigator for Chat UI (agent-chat.js).
//
// Zero bus subscriptions, zero ResizeObserver, zero polling timers: lifecycle,
// visibility, resize and item updates are driven directly by AgentChat hooks.
import { h, icon } from './util.js';
import { copyText } from './clipboard.js';
import { previewText, autoLabel, normalizeUserTurns } from './agentrail-model.js';
import { nearChatBottom } from './agent-chat-model.js';
import { unwrapPastedContent, stripNativeImagePlaceholders } from './images-model.js';
import { plainMarkdownExcerpt as astPlainMarkdownExcerpt } from './markdown-model.js';

const TICK_PITCH = 9;
const MAX_CHAT_TICKS = 200;
const PAGE_STEP = 12;
const FETCH_MS = 400;
const STREAM_POLL_MS = 1200;
const STREAM_STATES = new Set(['working', 'busy', 'running', 'streaming', 'compacting']);
const PREVIEW_LEAVE_MS = 180;
const WHEEL_HOLD_MS = 1200;
const FIRST_TURN = '已经是第一条用户消息';
const TICK_KEYS = '；按 C 复制全文，I 放进输入框';

const ATTACHED_BLOCK_RE = /<attached_images>[\s\S]*?<\/attached_images>/gi;
const ATTACHMENT_LINE_PREFIXES = ['请用 Read查看图片：', '请用图片查看工具查看图片：'];
const RAIL_CODEX_IMAGE_TAG_RE = /<image(?:\s[^>]*)?>|<\/image>/gi;
const RAIL_STANDALONE_IMAGE_LINE_RE = /^(?:\[Image #\d+\][ \t]*)+$/i;
const MD_HTML_COMMENT_RE = /<!--[\s\S]*?-->/g;
const MD_IMAGE_RE = /!\[((?:\\.|[^\]\\\r\n])*)\]\([ \t]*(?:<[^>\r\n]*>|(?:[^\s()\r\n]|\([^\s()\r\n]*\))*)(?:[ \t]+(?:"[^"\r\n]*"|'[^'\r\n]*'))?[ \t]*\)/g;
const MD_LINK_RE = /\[((?:\\.|[^\]\\\r\n])*)\]\([ \t]*(?:<[^>\r\n]*>|(?:[^\s()\r\n]|\([^\s()\r\n]*\))*)(?:[ \t]+(?:"[^"\r\n]*"|'[^'\r\n]*'))?[ \t]*\)/g;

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
      || a[i].answer !== b[i].answer
      || a[i].by !== b[i].by) return false;
  }
  return true;
}

// Persona's Gaussian bell-curve mark geometry for left-gutter pill ticks.
export function navRailMark(posInShown, shownCount, currentPos, previewPos, { isArgo = false, maxPeak = null } = {}) {
  const isCurrent = currentPos !== null && currentPos !== undefined && posInShown === currentPos;
  const isPreview = previewPos !== null && previewPos !== undefined && posInShown === previewPos;
  let width;
  let height;
  let opacity;
  let state;
  if (previewPos === null || previewPos === undefined) {
    if (isCurrent) {
      width = 16;
      height = 2;
      opacity = 1;
      state = 'current';
    } else {
      width = 7;
      height = 1.5;
      opacity = 0.45;
      state = 'idle';
    }
  } else {
    const sigma = Math.min(1.5, Math.max(0.5, (Math.max(1, shownCount) - 1) / 2));
    const bell = Math.exp(-((posInShown - previewPos) ** 2) / (2 * sigma * sigma));
    const basePeak = previewPos === currentPos ? 28 : 22;
    const peak = Number.isFinite(maxPeak) ? Math.min(basePeak, maxPeak) : basePeak;
    width = 7 + (peak - 7) * bell;
    height = isPreview ? (isCurrent ? 2.5 : 2) : 1.5;
    opacity = isPreview ? 1 : (isCurrent ? Math.max(0.68, 0.45 + 0.22 * bell) : (0.45 + 0.22 * bell));
    state = isPreview ? 'preview' : 'wave';
  }
  if (isArgo) width *= 0.65;
  return {
    width: Number(width.toFixed(1)),
    height,
    opacity: Number(opacity.toFixed(2)),
    isCurrent,
    isPreview,
    state,
  };
}

function isMarkdownFenceLine(line) {
  if (line.startsWith('```')) return !line.replace(/^`+/, '').includes('`');
  if (line.startsWith('~~~')) return !line.replace(/^~+/, '').includes('~');
  return false;
}

function isMarkdownHorizRule(line) {
  const compact = line.replace(/[ \t]+/g, '');
  return compact.length >= 3 && (/^-+$/.test(compact) || /^\*+$/.test(compact) || /^_+$/.test(compact));
}

function isMarkdownTableSep(line) {
  if (!line.includes('|') || !line.includes('-')) return false;
  let dashes = 0;
  for (let i = 0; i < line.length; i++) {
    const c = line[i];
    if (c === '-') dashes++;
    else if (c !== '|' && c !== ':' && c !== ' ' && c !== '\t') return false;
  }
  return dashes >= 3;
}

export function plainMarkdownExcerpt(raw, max = 220) {
  if (typeof astPlainMarkdownExcerpt === 'function') return astPlainMarkdownExcerpt(raw, max);
  let s = String(raw || '');
  if (!s.trim()) return '';
  if (s.includes('<!--')) s = s.replace(MD_HTML_COMMENT_RE, ' ');
  s = s.replace(/\r\n?/g, '\n').replace(/<br\s*\/?>/gi, ' ');
  if (s.includes('[')) {
    if (s.includes('![')) s = s.replace(MD_IMAGE_RE, '$1');
    s = s.replace(MD_LINK_RE, '$1');
  }
  const kept = [];
  for (const rawLine of s.split('\n')) {
    let line = rawLine.trim();
    while (line) {
      const prev = line;
      while (line.startsWith('>')) line = line.slice(1).replace(/^[ \t]+/, '');
      if (!line || /^\[!(?:NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]$/i.test(line) || line === '$$' || line === '\\[' || line === '\\]' || isMarkdownFenceLine(line) || isMarkdownHorizRule(line) || isMarkdownTableSep(line)) {
        line = '';
        break;
      }
      line = line.replace(/^(?:[-*+]|\d{1,9}[.)])[ \t]+(?:\[[ xX]\][ \t]+)?/, '');
      line = line.replace(/^#{1,6}(?:[ \t]+|$)/, '');
      line = line.trim();
      if (line === prev) break;
    }
    if (line) kept.push(line);
  }
  if (!kept.length) return '';
  const joined = kept.join(' ').replace(/~~/g, '').replace(/[*`]/g, '').replace(/(^|[\s\p{P}])_+|_+($|[\s\p{P}])/gu, '$1$2').replace(/\s+/g, ' ').trim();
  return joined ? previewText(joined, max) : '';
}

export function cleanTurnText(raw) {
  let src = String(raw || '').replace(/\r\n?/g, '\n');
  if (typeof unwrapPastedContent === 'function') src = unwrapPastedContent(src);
  let hadImageBoilerplate = false;
  let noAttached = src.replace(ATTACHED_BLOCK_RE, () => {
    hadImageBoilerplate = true;
    return '';
  });
  if (typeof stripNativeImagePlaceholders === 'function') {
    const stripped = stripNativeImagePlaceholders(noAttached);
    if (stripped !== noAttached) {
      hadImageBoilerplate = true;
      noAttached = stripped;
    }
  } else {
    noAttached = noAttached.replace(RAIL_CODEX_IMAGE_TAG_RE, () => {
      hadImageBoilerplate = true;
      return '';
    });
  }
  const questionLines = [];
  const quoteLines = [];
  for (const rawLine of noAttached.split('\n')) {
    const trimmed = rawLine.trim();
    if (!trimmed) continue;
    if (ATTACHMENT_LINE_PREFIXES.some((p) => trimmed.startsWith(p)) || RAIL_STANDALONE_IMAGE_LINE_RE.test(trimmed)) {
      hadImageBoilerplate = true;
      continue;
    }
    if (trimmed.startsWith('>')) {
      const q = trimmed.replace(/^>+\s*/, '').trim();
      if (q) quoteLines.push(q);
      continue;
    }
    questionLines.push(trimmed);
  }
  const lines = questionLines.length ? questionLines : quoteLines;
  if (!lines.length) {
    if (hadImageBoilerplate) return { title: '[图片]', rest: '' };
    return { title: '', rest: '' };
  }
  return {
    title: previewText(lines[0], 140),
    rest: lines.length > 1 ? previewText(lines.slice(1).join(' '), 220) : '',
  };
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
      answer: typeof t?.answer === 'string' ? t.answer : '',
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
      answer: m?.answer || '',
      ...(m?.mergedIds ? { mergedIds: m.mergedIds } : {}),
    };
  });
}

function turnWhat(turn) {
  if (turn.by === 'argo') return `${autoLabel(turn)}（不是你发的）`;
  const cleaned = cleanTurnText(turn.text).title;
  return `用户消息：${previewText(cleaned || turn.text, 60) || '（无文字内容）'}`;
}

export class ChatRail {
  constructor(chat) {
    this.chat = chat;
    this.turns = [];
    this.shown = [];
    this.cap = MAX_CHAT_TICKS;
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
    this.loadTimer = 0;
    this.etag = '';
    this.lastUserRev = '';
    this.lastEventRev = '';
    this.pendingEventRev = '';
    this.lastActivitySig = '';
    this.lastActivityBusy = false;
    this.lastLoadAt = 0;
    this.maxTailEnd = 0;
    this.maxUserOffset = -1;
    this.leaveTimer = 0;
    this.scrollFrame = 0;
    this.dragFrame = 0;
    this.hovered = false;
    this.wheelUntil = 0;
    this.drag = null;
    this.suppressClick = false;
    this.jumpLock = false;
    this.jumping = 0;
    this.jumpSeq = 0;
    this.jumpUnlockFrame = 0;
    this.jumpScrollTop = undefined;
    this.lastJumpScrollTop = undefined;
    this._ticksRev = 0;
    this._railWidth = 0;
    this._markSig = '';
    this._markTurnsRef = null;
    this._markTurnsLen = -1;
    this._turnIndexSource = null;
    this._turnIndexLen = -1;
    this._turnById = null;
    this._turnByOffset = null;
    this._previewSig = '';
    this._previewFull = '';
    this._excerptCache = new Map();

    this.track = h('div.chat-rail-track');
    this.status = h('div.sr-only', { role: 'status', 'aria-live': 'polite' });
    this.preview = h('div.agent-rail-preview.chat-rail-preview', { hidden: true });
    this.el = h('div.agent-rail.chat-rail', {
      role: 'group', tabindex: '0', 'aria-label': '用户消息', 'aria-orientation': 'vertical',
      title: '提问导航 · 悬停预览 / 点击或拖拽跳转',
    }, this.track, this.preview, this.status);
    this.el.hidden = true;
    this.el.dataset.state = 'hidden';

    this.el.addEventListener('pointerleave', () => {
      this.hovered = false;
      clearTimeout(this.leaveTimer);
      this.leaveTimer = setTimeout(() => {
        this.leaveTimer = 0;
        if (!this.disposed && !this.drag && !this.el.contains(document.activeElement)) this.close();
      }, PREVIEW_LEAVE_MS);
    });
    this.el.addEventListener('pointerenter', () => {
      this.hovered = true;
      clearTimeout(this.leaveTimer);
      this.leaveTimer = 0;
    });
    this.el.addEventListener('focusout', (e) => {
      if (!this.drag && !this.el.contains(e.relatedTarget) && !this.hovered) this.close();
    });
    this.el.addEventListener('keydown', (e) => this.onKeyDown(e));

    this.track.addEventListener('scroll', () => {
      if (!this.disposed && !this.preview.hidden) this.positionPreview();
    }, { passive: true });
    this.track.addEventListener('wheel', (e) => this.onTrackWheel(e), { passive: false });
    // Ticks move as the history window advances. Resolve the current index
    // from the track instead of installing four listeners on every button.
    const tick = e => e.target.closest('.agent-rail-tick');
    this.track.addEventListener('mousedown', e => { if (tick(e)) e.preventDefault(); });
    this.track.addEventListener('pointerover', e => {
      const button = tick(e);
      if (button && !this.drag && !button.contains(e.relatedTarget)) this.hover(Number(button.dataset.turn));
    });
    this.track.addEventListener('focusin', e => {
      const button = tick(e);
      if (button) this.hover(Number(button.dataset.turn), true);
    });
    this.track.addEventListener('click', e => {
      const button = tick(e);
      if (!button) return;
      e.preventDefault();
      const skip = this.suppressClick && e.detail > 0;
      this.suppressClick = false;
      if (!skip) void this.activate(Number(button.dataset.turn));
    });
    this.track.addEventListener('pointerdown', (e) => this.onTrackPointerDown(e));
    this.track.addEventListener('pointermove', (e) => this.onTrackPointerMove(e));
    this.track.addEventListener('pointerup', (e) => this.onTrackPointerUp(e));
    this.track.addEventListener('pointercancel', () => this.onTrackPointerCancel());
    this.track.addEventListener('lostpointercapture', () => {
      if (this.drag) this.onTrackPointerCancel();
    });

    this.onDocPointerDown = (e) => {
      if (!this.drag && !this.el.contains(e.target)) this.close();
    };
    this.onDocKeyDown = (e) => {
      if (e.key === 'Escape' && this.el.contains(document.activeElement) && !this.preview.hidden) {
        e.preventDefault();
        e.stopPropagation();
        this.stopDrag();
        this.close();
        this.el.focus();
      }
    };
    this.docListenersBound = false;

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
        const jumpTop = this.jumpScrollTop;
        this.jumpScrollTop = undefined;
        if (jumpTop === undefined || Math.abs(this.chat.scroller?.scrollTop - jumpTop) <= 1) return;
        this.navIndex = null;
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

  clearLoadTimer() {
    if (this.loadTimer) {
      clearTimeout(this.loadTimer);
      this.loadTimer = 0;
    }
  }

  nextStreamLoadDelay() {
    if (!this.lastActivityBusy) return FETCH_MS;
    const since = this.lastLoadAt > 0 ? Date.now() - this.lastLoadAt : Infinity;
    return Math.max(FETCH_MS, STREAM_POLL_MS - since);
  }

  scheduleLoad(ms = FETCH_MS, reset = false) {
    if (this.disposed || !this.visible) return;
    if (typeof this.chat.api?.terminalUserTurns !== 'function') return;
    if (this.loading) {
      this.reloadAfterLoad = true;
      return;
    }
    if (!this.remoteLoaded || ms <= 0 || typeof setTimeout !== 'function') {
      this.clearLoadTimer();
      void this.loadTurns();
      return;
    }
    if (this.loadTimer) {
      if (!reset) return;
      clearTimeout(this.loadTimer);
      this.loadTimer = 0;
    }
    this.loadTimer = setTimeout(() => {
      this.loadTimer = 0;
      if (!this.disposed && this.visible && (this.turnsStale || !this.remoteLoaded)) {
        void this.loadTurns();
      }
    }, ms);
  }

  syncVisibility() {
    if (this.disposed) return;
    const next = this.shouldBeVisible();
    if (next === this.visible) {
      if (next && (!this.remoteLoaded || this.turnsStale) && !this.loading) {
        this.scheduleLoad(this.remoteLoaded ? FETCH_MS : 0, false);
      }
      return;
    }
    this.visible = next;
    if (next) {
      if (!this.remoteLoaded) this.applyTurns(this.turnsFromChat(), false);
      else this.syncTicksAndCurrent();
      if ((!this.remoteLoaded || this.turnsStale) && typeof this.chat.api?.terminalUserTurns === 'function') {
        this.clearLoadTimer();
        void this.loadTurns();
      }
    } else {
      clearTimeout(this.leaveTimer);
      this.leaveTimer = 0;
      this.clearLoadTimer();
      this.hovered = false;
      this.stopDrag();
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
      this._excerptCache?.clear?.();
      this._railWidth = 0;
      this.el.hidden = true;
      this.el.dataset.state = 'hidden';
    }
  }

  onResize() {
    if (this.disposed) return;
    if (!this.visible) {
      this._railWidth = 0;
      return;
    }
    this._railWidth = this.el?.clientWidth || 0;
    this.updateMarkStyles();
    if (!this.preview.hidden) this.positionPreview();
  }

  onSessionReset() {
    clearTimeout(this.leaveTimer);
    this.leaveTimer = 0;
    this.clearLoadTimer();
    this.hovered = false;
    this.wheelUntil = 0;
    this.stopDrag();
    this.suppressClick = false;
    if (this.scrollFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.scrollFrame);
      this.scrollFrame = 0;
    }
    if (this.jumpUnlockFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.jumpUnlockFrame);
      this.jumpUnlockFrame = 0;
    }
    this.jumpLock = false;
    this.jumpScrollTop = undefined;
    this.lastJumpScrollTop = undefined;
    this.loadCtl?.abort();
    this.loadCtl = null;
    this.loading = false;
    this.reloadAfterLoad = false;
    this.loadSeq++;
    this.etag = '';
    this.remoteLoaded = false;
    this.turnsStale = true;
    this.lastUserRev = '';
    this.lastEventRev = '';
    this.pendingEventRev = '';
    this.lastActivitySig = '';
    this.lastActivityBusy = false;
    this.lastLoadAt = 0;
    this.maxTailEnd = 0;
    this.maxUserOffset = -1;
    this.turns = [];
    this.shown = [];
    this.focusIndex = null;
    this.activeIndex = null;
    this.currentIndex = null;
    this.navIndex = null;
    this._railWidth = 0;
    this._markSig = '';
    this._markTurnsRef = null;
    this._markTurnsLen = -1;
    this._turnIndexSource = null;
    this._turnIndexLen = -1;
    this._turnById = null;
    this._turnByOffset = null;
    this._previewSig = '';
    this._previewFull = '';
    this._excerptCache?.clear?.();
    if (this.track) this.track.scrollTop = 0;
    this.close();
    this.visible = this.shouldBeVisible();
    this.renderTicks();
  }

  onItemsChanged(dir = '') {
    if (this.disposed) return;
    if (this.jumping === 0 && (dir === 'latest' || dir === 'around')) {
      this.navIndex = null;
      if (this.jumpLock) {
        this.jumpLock = false;
        this.jumpScrollTop = undefined;
        if (this.jumpUnlockFrame && typeof cancelAnimationFrame === 'function') {
          cancelAnimationFrame(this.jumpUnlockFrame);
          this.jumpUnlockFrame = 0;
        }
      }
    }
    const isHistory = dir === 'before' || dir === 'after' || dir === 'around'
      || this.chat.mode === 'history' || !!this.chat.windowPage?.later;
    let userTurnsChanged = false;
    if (!this.remoteLoaded) {
      this.applyTurns(this.turnsFromChat(), false);
      if (!isHistory) {
        const last = this.latestUserItem();
        const rev = this.userItemsRevision(last);
        if (rev !== this.lastUserRev) userTurnsChanged = true;
        this.lastUserRev = rev;
        if (Number.isFinite(last?.offset) && last.offset > this.maxUserOffset) {
          this.maxUserOffset = last.offset;
          userTurnsChanged = true;
        }
        const tailEnd = Number.isFinite(this.chat.windowPage?.end) ? this.chat.windowPage.end : this.chat.end;
        if (Number.isFinite(tailEnd) && tailEnd > this.maxTailEnd) this.maxTailEnd = tailEnd;
      }
      this.turnsStale = true;
    } else if (!isHistory) {
      const last = this.latestUserItem();
      const rev = this.userItemsRevision(last);
      const tailEnd = Number.isFinite(this.chat.windowPage?.end) ? this.chat.windowPage.end : this.chat.end;
      const offset = Number.isFinite(last?.offset) ? last.offset : -1;
      if (rev !== this.lastUserRev) {
        const tailAdvanced = (last && offset >= this.maxUserOffset)
          || (Number.isFinite(tailEnd) && tailEnd > this.maxTailEnd);
        if (tailAdvanced) {
          this.lastUserRev = rev;
          this.turnsStale = true;
          userTurnsChanged = true;
        }
      }
      if (offset > this.maxUserOffset) {
        this.maxUserOffset = offset;
        if (offset >= 0) userTurnsChanged = true;
      }
      if (Number.isFinite(tailEnd) && tailEnd > this.maxTailEnd) this.maxTailEnd = tailEnd;
    }
    this.syncVisibility();
    if (this.visible) {
      if (this.turnsStale && typeof this.chat.api?.terminalUserTurns === 'function') {
        this.scheduleLoad(FETCH_MS, userTurnsChanged);
      }
      this.updateCurrentFromScroll();
      if (this.activeIndex !== null && !this.preview.hidden) this.renderPreview(this.activeIndex);
    }
  }

  onAgentActivity(m = null) {
    if (this.disposed) return;
    if (m?.revision && this.remoteLoaded && m.revision === this.lastEventRev) return;
    if (typeof m?.revision === 'string' && m.revision) this.pendingEventRev = m.revision;
    const state = typeof m?.state === 'string' ? m.state : '';
    const busy = STREAM_STATES.has(state);
    const sig = [state, m?.unread ? 1 : 0, m?.attention ?? '', m?.stuck ? 1 : 0, m?.compacting ? 1 : 0].join('\0');
    const transition = !busy || sig !== this.lastActivitySig;
    this.lastActivitySig = sig;
    this.lastActivityBusy = busy;
    this.turnsStale = true;
    if (!this.visible) return;
    if (typeof this.chat.api?.terminalUserTurns !== 'function') return;
    if (transition) {
      this.scheduleLoad(FETCH_MS, true);
      return;
    }
    this.scheduleLoad(this.nextStreamLoadDelay(), false);
  }

  // ---- Turn data loading & fallback ---------------------------------------

  latestUserItem() {
    const visible = this.chat.windowPage?.visible;
    const source = Array.isArray(visible) ? visible : [...(this.chat.items?.values?.() || [])];
    for (let i = source.length - 1; i >= 0; i--) {
      const it = source[i];
      if (it?.type === 'message' && it.role === 'user') return it;
    }
    return null;
  }

  userItemsRevision(last = this.latestUserItem()) {
    if (!last) return '0';
    return `${last.id}:${last.offset ?? ''}:${(last.text || '').length}:${last.images?.length || 0}`;
  }

  turnsFromChat() {
    const groups = typeof this.chat.projection === 'function' ? this.chat.projection()?.groups : null;
    if (Array.isArray(groups)) {
      const users = [];
      for (let i = 0; i < groups.length; i++) {
        const g = groups[i];
        if (g?.kind !== 'user') continue;
        const imgCount = Array.isArray(g.images) ? g.images.length : 0;
        const text = g.text || (imgCount > 1 ? `[${imgCount} 张图片]` : imgCount === 1 ? '[图片]' : '');
        let answer = '';
        const next = groups[i + 1];
        if (next?.kind === 'assistant' && Array.isArray(next.children)) {
          for (let j = next.children.length - 1; j >= 0; j--) {
            const child = next.children[j];
            if (child?.type === 'message' && child.role === 'assistant' && typeof child.text === 'string' && child.text.trim()) {
              answer = plainMarkdownExcerpt(child.text, 220);
              if (answer) break;
            }
          }
        }
        users.push({
          id: g.id,
          nativeId: baseNativeId(g.id),
          offset: Number.isFinite(g.offset) ? g.offset : null,
          text,
          answer,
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
        answer: '',
        at: it.at || '',
      }));
    return normalizeChatTurns(users);
  }

  applyTurns(next, remote) {
    if (remote) this.remoteLoaded = true;
    const bounded = next.length > MAX_CHAT_TICKS ? next.slice(-MAX_CHAT_TICKS) : next;
    if (sameChatTurns(this.turns, bounded)) {
      if (this.visible) {
        const expectedState = this.turns.length ? 'available' : 'empty';
        const domReady = this.el.dataset.state === expectedState
          && this.el.hidden === !this.turns.length
          && this.shown.length === this.turns.length
          && this.track.children.length === this.turns.length;
        if (!domReady) this.syncTicksAndCurrent();
      }
      return;
    }
    const remap = (i) => {
      if (i === null || i === undefined) return null;
      const nid = this.turns[i]?.nativeId;
      if (!nid) return null;
      const idx = bounded.findIndex((t) => t.nativeId === nid);
      return idx < 0 ? null : idx;
    };
    this.focusIndex = remap(this.focusIndex);
    this.activeIndex = remap(this.activeIndex);
    this.currentIndex = remap(this.currentIndex);
    this.navIndex = remap(this.navIndex);
    this.turns = bounded;
    if (this.visible) this.syncTicksAndCurrent();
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
    this.clearLoadTimer();
    this.loading = true;
    this.turnsStale = false;
    this.reloadAfterLoad = false;
    const seq = ++this.loadSeq;
    const identity = this.chat.identity;
    const eventRev = this.pendingEventRev;
    const ctl = new AbortController();
    this.loadCtl = ctl;
    let reply, changed = false;
    try {
      const q = identity.session ? { session: identity.session } : {};
      reply = await this.chat.api.terminalUserTurns(this.chat.p.id, q, { signal: ctl.signal, conditional: { etag: this.etag } });
    } catch (e) {
      changed = e.status === 409 || e.code === 'session_changed';
    }
    if (this.loadCtl === ctl) this.loadCtl = null;
    if (this.disposed || ctl.signal.aborted || seq !== this.loadSeq || this.chat.identity !== identity) return;
    this.loading = false;
    const dirty = this.reloadAfterLoad;
    this.reloadAfterLoad = false;
    const d = reply?.data ?? reply;
    if (reply && !changed && !d?.waiting) this.lastLoadAt = Date.now();
    if (changed || d?.waiting) {
      this.etag = '';
      this.lastEventRev = '';
      this.turnsStale = true;
      this.applyTurns([], true);
    } else if (reply?.notModified || Array.isArray(d?.userTurns)) {
      if (!reply.notModified) {
        this.etag = reply.etag || '';
        this.applyTurns(normalizeChatTurns(d.userTurns), true);
      }
      this.lastEventRev = d.revision || eventRev || this.lastEventRev;
      if (this.pendingEventRev === eventRev || this.pendingEventRev === d.revision) this.pendingEventRev = '';
    } else {
      this.turnsStale = true;
      if (!this.remoteLoaded) this.applyTurns(this.turnsFromChat(), false);
    }
    if (dirty && this.visible && !this.disposed) {
      this.turnsStale = true;
      this.scheduleLoad(this.nextStreamLoadDelay(), false);
    }
  }

  // ---- Ticks & Gaussian wave rendering ------------------------------------

  tickEl(index) {
    if (index === null || index === undefined) return undefined;
    const tag = String(index);
    const direct = this.track.children[index];
    if (direct && direct.dataset?.turn === tag && direct.classList?.contains?.('agent-rail-tick')) return direct;
    for (const el of this.track.children) {
      if (el.dataset?.turn === tag && el.classList?.contains?.('agent-rail-tick')) return el;
    }
    return undefined;
  }

  tickLabel(turn) {
    return `${turnWhat(turn)}。点击跳到这条消息${TICK_KEYS}`;
  }

  updateMarkStyles(force = false) {
    const n = this.shown.length;
    if (!n) return;
    const currentPos = this.currentIndex !== null ? this.shown.indexOf(this.currentIndex) : -1;
    const previewPos = this.activeIndex !== null ? this.shown.indexOf(this.activeIndex) : -1;
    const cur = currentPos >= 0 ? currentPos : null;
    const prev = previewPos >= 0 ? previewPos : null;
    const railW = this._railWidth || (this.chat.el?.clientWidth > 0 && this.chat.el.clientWidth <= 560 ? 22 : 36);
    const maxPeak = railW > 0 && railW < 30 ? Math.max(12, railW - 4) : null;
    const sig = `${this._ticksRev}:${n}:${cur ?? ''}:${prev ?? ''}:${maxPeak ?? ''}`;
    if (!force && this._markSig === sig && this._markTurnsRef === this.turns && this._markTurnsLen === this.turns.length) return;
    this._markSig = sig;
    this._markTurnsRef = this.turns;
    this._markTurnsLen = this.turns.length;
    const children = this.track.children;
    for (let pos = 0; pos < children.length; pos++) {
      const btn = children[pos];
      const turn = this.turns[this.shown[pos]];
      const bar = btn.children?.[0];
      if (!bar) continue;
      const mark = navRailMark(pos, n, cur, prev, { isArgo: turn?.by === 'argo', maxPeak });
      const sx = Number((mark.width / 16).toFixed(4));
      const tf = `scaleX(${sx})`;
      const op = String(mark.opacity);
      if (bar.style.transform !== tf) bar.style.transform = tf;
      if (bar._barOpacity !== op) {
        bar._barOpacity = op;
        bar.style.setProperty?.('--bar-opacity', op);
      }
      if (bar.dataset.navMark !== mark.state) bar.dataset.navMark = mark.state;
    }
  }

  computeRevealScrollTop(index) {
    if (index === null || index === undefined || index < 0) return null;
    const track = this.track;
    if (!track) return null;
    const viewH = track.clientHeight || 0;
    const scrollH = track.scrollHeight || 0;
    if (!viewH || scrollH <= viewH + 1) return null;
    const btn = this.tickEl(index);
    let top;
    if (btn && Number.isFinite(btn.offsetTop) && (btn.offsetTop > 0 || (index === 0 && Number.isFinite(btn.offsetHeight) && btn.offsetHeight > 0))) {
      if (btn.offsetParent === track) top = btn.offsetTop;
      else if (btn.offsetParent && btn.offsetParent === track.offsetParent && Number.isFinite(track.offsetTop)) top = Math.max(0, btn.offsetTop - track.offsetTop);
      else top = index * TICK_PITCH;
    } else {
      top = index * TICK_PITCH;
    }
    const hPx = btn?.offsetHeight || TICK_PITCH;
    const bottom = top + hPx;
    const maxScroll = Math.max(0, scrollH - viewH);
    const targetTop = index === 0 ? 0 : top;
    const targetBottom = index === this.turns.length - 1 ? scrollH : bottom;
    if (targetTop < track.scrollTop) return Math.max(0, targetTop);
    if (targetBottom > track.scrollTop + viewH) return Math.min(maxScroll, targetBottom - viewH);
    return null;
  }

  revealTick(index) {
    const nextScrollTop = this.computeRevealScrollTop(index);
    if (nextScrollTop !== null) this.track.scrollTop = nextScrollTop;
  }

  syncTicksAndCurrent() {
    const res = this.resolveCurrentIndex();
    if (res.resolved) this.currentIndex = res.index;
    if (!this._railWidth && !this.el.hidden) this._railWidth = this.el?.clientWidth || 0;
    this.renderTicks();
    if (!this._railWidth && !this.el.hidden) {
      this._railWidth = this.el?.clientWidth || 0;
      if (this._railWidth && this.activeIndex !== null) this.updateMarkStyles();
    }
    if (res.resolved && this.currentIndex !== null
      && !this.hovered && !this.drag && this.focusIndex === null && Date.now() >= this.wheelUntil) {
      this.revealTick(this.currentIndex);
    }
  }

  renderTicks() {
    if (this.disposed) return;
    if (!this.visible) {
      this._railWidth = 0;
      this.el.hidden = true;
      this.el.dataset.state = 'hidden';
      this.shown = [];
      return;
    }
    this.shown = [];
    if (!this.turns.length) {
      this.track.replaceChildren();
      this.close();
      this._railWidth = 0;
      this.el.hidden = true;
      this.el.dataset.state = 'empty';
      setAttr(this.el, 'aria-label', '没有用户消息');
      this.status.textContent = '没有用户消息';
      return;
    }
    const existing = new Map();
    for (const el of [...this.track.children]) {
      if (el.classList?.contains?.('agent-rail-tick') && el.dataset?.nativeId) {
        existing.set(el.dataset.nativeId, el);
      } else {
        el.remove();
      }
    }
    const ordered = [];
    for (let i = 0; i < this.turns.length; i++) {
      const turn = this.turns[i];
      let btn = existing.get(turn.nativeId);
      const isArgo = turn.by === 'argo';
      const isOn = i === this.activeIndex;
      const isCurrent = i === this.currentIndex;
      const label = this.tickLabel(turn);
      if (!btn) {
        btn = h('button.agent-rail-tick', {
          type: 'button',
          tabindex: '-1',
          dataset: { turn: String(i), nativeId: turn.nativeId },
        }, h('span.bar'));
      } else {
        existing.delete(turn.nativeId);
      }
      if (btn.dataset.turn !== String(i)) btn.dataset.turn = String(i);
      btn.classList.toggle('argo', isArgo);
      btn.classList.toggle('on', isOn);
      btn.classList.toggle('current', isCurrent);
      setAttr(btn, 'aria-label', label);
      if (isCurrent) setAttr(btn, 'aria-current', 'true');
      else btn.removeAttribute?.('aria-current');
      ordered.push(btn);
      this.shown.push(i);
    }
    for (const stale of existing.values()) stale.remove();
    for (let i = 0; i < ordered.length; i++) {
      const node = ordered[i];
      if (this.track.children[i] !== node) {
        if (typeof this.track.insertBefore === 'function') this.track.insertBefore(node, this.track.children[i] || null);
        else this.track.append(node);
      }
    }
    this._ticksRev++;
    this.updateMarkStyles();
    this.el.hidden = false;
    setAttr(this.el, 'data-state', 'available');
    setAttr(this.el, 'tabindex', '0');
    setAttr(this.el, 'aria-label', `用户消息 ${this.turns.length} 条`);
    if (this.activeIndex !== null) this.renderPreview(this.activeIndex);
  }

  // ---- Scroll-based current turn tracking ---------------------------------

  setCurrentIndex(next) {
    if (next === this.currentIndex) return;
    const prev = this.currentIndex;
    const shouldReveal = next !== null && !this.hovered && !this.drag && this.focusIndex === null && Date.now() >= this.wheelUntil;
    const nextScrollTop = shouldReveal ? this.computeRevealScrollTop(next) : null;
    this.currentIndex = next;
    if (prev !== null) {
      const prevEl = this.tickEl(prev);
      prevEl?.classList?.toggle?.('current', false);
      prevEl?.removeAttribute?.('aria-current');
    }
    if (next !== null) {
      const nextEl = this.tickEl(next);
      nextEl?.classList?.toggle?.('current', true);
      if (nextEl) setAttr(nextEl, 'aria-current', 'true');
    }
    this.updateMarkStyles();
    if (nextScrollTop !== null) this.track.scrollTop = nextScrollTop;
  }

  _ensureTurnIndexes() {
    if (this._turnIndexSource === this.turns && this._turnIndexLen === this.turns.length) return;
    const byId = new Map();
    const byOffset = new Map();
    for (let i = 0; i < this.turns.length; i++) {
      const t = this.turns[i];
      if (t?.id && !byId.has(t.id)) byId.set(t.id, i);
      if (t?.offset !== null && t?.offset !== undefined && Number.isFinite(t.offset) && !byOffset.has(t.offset)) byOffset.set(t.offset, i);
    }
    this._turnById = byId;
    this._turnByOffset = byOffset;
    this._turnIndexSource = this.turns;
    this._turnIndexLen = this.turns.length;
  }

  findTurnIndexForNode(node) {
    if (!node || !this.turns.length) return -1;
    this._ensureTurnIndexes();
    const id = node.dataset?.id || '';
    if (id) {
      const idx = this._turnById.get(id);
      if (idx !== undefined) return idx;
    }
    const ids = Array.isArray(node._chatIds) ? node._chatIds : null;
    if (ids) {
      let best = -1;
      for (let i = 0; i < ids.length; i++) {
        const idx = this._turnById.get(ids[i]);
        if (idx !== undefined && (best < 0 || idx < best)) best = idx;
      }
      if (best >= 0) return best;
    }
    const hasOff = node.dataset?.offset !== undefined && node.dataset?.offset !== '';
    if (hasOff) {
      const off = Number(node.dataset.offset);
      if (Number.isFinite(off)) {
        const idx = this._turnByOffset.get(off);
        if (idx !== undefined) return idx;
      }
    }
    return -1;
  }

  resolveCurrentIndex() {
    if (this.disposed || !this.visible || !this.turns.length) {
      return { resolved: true, index: null };
    }
    if (this.jumping > 0 || this.jumpLock) {
      return { resolved: false, index: this.currentIndex };
    }
    if (this.navIndex !== null && this.navIndex >= 0 && this.navIndex < this.turns.length) {
      return { resolved: true, index: this.navIndex };
    }
    const list = this.chat.list;
    const scroller = this.chat.scroller;
    if (!list || !scroller || typeof scroller.getBoundingClientRect !== 'function') {
      return { resolved: false, index: this.currentIndex };
    }
    const kids = list.children;
    const userNodes = [];
    for (let i = 0; i < kids.length; i++) {
      const el = kids[i];
      if (el.dataset?.role === 'user' && el.classList?.contains?.('chat-message') && typeof el.getBoundingClientRect === 'function') {
        userNodes.push(el);
      }
    }
    if (!userNodes.length) {
      // When the visible window holds only assistant/process blocks of a long
      // turn whose user bubble is above `this.chat.start`, keep `current` on
      // the owning turn (latest turn within the visible slice upper bound).
      const vis = this.chat.windowPage?.visible;
      const visEnd = vis?.length ? vis[vis.length - 1]?.offset : null;
      const windowEnd = Number.isFinite(visEnd) ? visEnd : (Number.isFinite(this.chat.end) ? this.chat.end : -1);
      if (kids.length > 0 && windowEnd >= 0) {
        let bestIdx = -1;
        for (let i = this.turns.length - 1; i >= 0; i--) {
          const off = this.turns[i]?.offset;
          if (off !== null && off !== undefined && Number.isFinite(off) && off <= windowEnd) {
            bestIdx = i;
            break;
          }
        }
        if (bestIdx >= 0) {
          return { resolved: true, index: bestIdx };
        }
      }
      return { resolved: true, index: null };
    }
    const threshold = scroller.getBoundingClientRect().top + 48;
    const lastIdx = userNodes.length - 1;
    let best;
    if (userNodes[lastIdx].getBoundingClientRect().top <= threshold) {
      best = userNodes[lastIdx];
    } else if (lastIdx === 0 || userNodes[0].getBoundingClientRect().top > threshold) {
      const idx = this.findTurnIndexForNode(userNodes[0]);
      let hasPrevTurn = false;
      if (idx > 0) {
        for (let i = 0; i < kids.length && kids[i] !== userNodes[0]; i++) {
          if (kids[i].classList?.contains?.('chat-turn')) {
            hasPrevTurn = true;
            break;
          }
        }
      }
      return {
        resolved: true,
        index: hasPrevTurn ? idx - 1 : (idx >= 0 ? idx : null),
      };
    } else {
      let lo = 0, hi = lastIdx - 1;
      while (lo < hi) {
        const mid = (lo + hi + 1) >> 1;
        if (userNodes[mid].getBoundingClientRect().top <= threshold) lo = mid;
        else hi = mid - 1;
      }
      best = userNodes[lo];
    }
    const idx = this.findTurnIndexForNode(best);
    return { resolved: true, index: idx >= 0 ? idx : null };
  }

  updateCurrentFromScroll() {
    const res = this.resolveCurrentIndex();
    if (res.resolved) this.setCurrentIndex(res.index);
  }

  // ---- Hover preview, answer excerpt & actions ----------------------------

  cachedMarkdownExcerpt(text, slotKey = null) {
    const cache = this._excerptCache ||= new Map();
    const key = slotKey ? `slot:${slotKey}` : text;
    const hit = cache.get(key);
    if (slotKey ? (hit && hit.text === text) : hit !== undefined) {
      return slotKey ? hit.excerpt : hit;
    }
    const ex = plainMarkdownExcerpt(text, 220);
    if (!cache.has(key) && cache.size >= 128) cache.clear();
    cache.set(key, slotKey ? { text, excerpt: ex } : ex);
    return ex;
  }

  liveAnswerForTurn(turn, index) {
    const groups = typeof this.chat.projection === 'function' ? this.chat.projection()?.groups : null;
    if (Array.isArray(groups) && groups.length) {
      const uIdx = groups.findIndex((g) => {
        if (g?.kind !== 'user') return false;
        if (g.id === turn.id) return true;
        if (Array.isArray(g.mergedIds) && g.mergedIds.includes(turn.id)) return true;
        if (baseNativeId(g.id) === turn.nativeId) return true;
        return turn.offset !== null && Number.isFinite(g.offset) && g.offset === turn.offset;
      });
      if (uIdx >= 0) {
        const next = groups[uIdx + 1];
        if (next?.kind === 'assistant' && Array.isArray(next.children)) {
          const slot = turn.nativeId || turn.id || `idx:${index}`;
          for (let i = next.children.length - 1; i >= 0; i--) {
            const child = next.children[i];
            if (child?.type === 'message' && child.role === 'assistant' && typeof child.text === 'string' && child.text.trim()) {
              const ex = this.cachedMarkdownExcerpt(child.text, slot);
              if (ex) return ex;
            }
          }
        }
      }
    }
    if (index === this.turns.length - 1 && this.chat.currentCard?.()?.state === 'working') {
      return '正在回复…';
    }
    return '';
  }

  resolveTurnExcerpt(turn, index, cleaned) {
    const live = this.liveAnswerForTurn(turn, index);
    if (live) return live;
    if (typeof turn.answer === 'string' && turn.answer.trim()) {
      return this.cachedMarkdownExcerpt(turn.answer, `ans:${turn.nativeId || turn.id || index}`);
    }
    return cleaned.rest || '';
  }

  hover(index, viaFocus = false) {
    const turn = this.turns[index];
    if (!turn) return;
    if (this.activeIndex === index && !this.preview.hidden && (!viaFocus || this.focusIndex === index)) return;
    if (this.activeIndex !== null && this.activeIndex !== index) {
      this.tickEl(this.activeIndex)?.classList?.toggle?.('on', false);
    }
    this.activeIndex = index;
    if (viaFocus) this.focusIndex = index;
    this.tickEl(index)?.classList?.toggle?.('on', true);
    this.updateMarkStyles();
    this.renderPreview(index);
  }

  renderPreview(index) {
    const turn = this.turns[index];
    const btn = this.tickEl(index);
    if (!turn || !btn) { this.close(); return; }
    const full = turn.text || '';
    const cleaned = cleanTurnText(full);
    const titleText = cleaned.title || previewText(full, 140) || '（这条用户消息没有文字）';
    const excerpt = this.resolveTurnExcerpt(turn, index, cleaned);
    const canDraft = !!full && !!this.chat.identity && !this.chat.waiting && !this.chat.input?.disabled && !this.chat.modelSwitching;
    const sig = `${index}\0${turn.nativeId || ''}\0${turn.by || ''}\0${turn.reason || ''}\0${turn.error || ''}\0${titleText}\0${excerpt}\0${canDraft ? 1 : 0}`;
    if (!this.preview.hidden && this._previewSig === sig && this._previewFull === full) {
      this.positionPreview(btn);
      return;
    }
    this._previewSig = sig;
    this._previewFull = full;
    const act = (ico, label, title, run, { disabled = false } = {}) => h('button.icon-btn.agent-rail-act', {
      type: 'button',
      tabindex: '-1',
      'aria-label': label,
      title,
      disabled: !full || disabled,
      onpointerdown: (e) => e.preventDefault(),
      onmousedown: (e) => e.preventDefault(),
      onclick: (e) => { e.stopPropagation(); run(full); },
    }, icon(ico));
    const titleEl = turn.by === 'argo'
      ? h('div.txt.chat-rail-card-title', h('span.argo-tag', { title: turn.error || '' }, autoLabel(turn)))
      : h('div.txt.chat-rail-card-title', titleText);
    const card = h('div.chat-rail-card', {
      onmousedown: (e) => e.preventDefault(),
      onclick: (e) => {
        e.preventDefault();
        void this.activate(index);
      },
    },
    h('div.chat-rail-card-head',
      titleEl,
      h('div.btns.chat-rail-card-acts',
        act('copy', '复制全文', '复制全文 (C)', (t) => this.copyTurn(t)),
        act('paste', '放进输入框', '放进输入框 (I)', (t) => this.draftTurn(t), { disabled: !canDraft }),
      ),
    ),
    excerpt ? h('p.chat-rail-card-excerpt', excerpt) : null);
    this.preview.replaceChildren(card);
    this.preview.hidden = false;
    if (!this.docListenersBound && !this.disposed) {
      this.docListenersBound = true;
      document.addEventListener('pointerdown', this.onDocPointerDown, true);
      document.addEventListener('keydown', this.onDocKeyDown, true);
    }
    this.positionPreview(btn);
  }

  positionPreview(btn = this.tickEl(this.activeIndex)) {
    if (!btn || this.preview.hidden) return;
    const railHeight = this.el.clientHeight || 0;
    const elLeft = this.el.offsetLeft || 10;
    const elWidth = this.el.clientWidth || 36;
    const chatWidth = this.chat.el?.clientWidth || 360;
    let y;
    if (typeof btn.getBoundingClientRect === 'function' && typeof this.el.getBoundingClientRect === 'function') {
      const elRect = this.el.getBoundingClientRect();
      const btnRect = btn.getBoundingClientRect();
      if (elRect.height > 0 && btnRect.height > 0 && btnRect.height < elRect.height) {
        y = (btnRect.top - elRect.top) + btnRect.height / 2;
      }
    }
    if (!Number.isFinite(y)) {
      const btnTop = Number.isFinite(btn.offsetTop) ? btn.offsetTop : 0;
      const trackTop = (btn.offsetParent && btn.offsetParent === this.track.offsetParent) ? 0 : (this.track.offsetTop || 0);
      y = trackTop + btnTop - (this.track.scrollTop || 0) + (btn.offsetHeight || TICK_PITCH) / 2;
    }
    const maxW = Math.max(120, chatWidth - elLeft - elWidth - 14);
    const pw = Math.min(316, maxW);
    if (this.preview.style.width !== pw + 'px') this.preview.style.width = pw + 'px';
    const ph = this.preview.offsetHeight || 84;
    const minTop = railHeight > ph + 16 ? 8 : 0;
    const maxTop = Math.max(minTop, railHeight - ph - minTop);
    const top = Math.max(minTop, Math.min(maxTop, y - ph / 2)) + 'px';
    if (this.preview.style.top !== top) this.preview.style.top = top;
  }

  copyTurn(text) {
    const clean = typeof unwrapPastedContent === 'function' ? unwrapPastedContent(text) : text;
    if (clean && typeof copyText === 'function') copyText(clean, '已复制这条消息的全文');
  }

  draftTurn(text) {
    const clean = typeof unwrapPastedContent === 'function' ? unwrapPastedContent(text) : text;
    if (!clean) return false;
    const ok = this.chat.insertDraft?.(clean);
    if (ok) this.close();
    return !!ok;
  }

  close() {
    if (this.docListenersBound) {
      this.docListenersBound = false;
      document.removeEventListener('pointerdown', this.onDocPointerDown, true);
      document.removeEventListener('keydown', this.onDocKeyDown, true);
    }
    const hadActive = this.activeIndex !== null;
    if (!hadActive && this.focusIndex === null && this.preview.hidden && !this.preview.firstChild) return;
    if (hadActive) {
      this.tickEl(this.activeIndex)?.classList?.toggle?.('on', false);
    }
    this.activeIndex = null;
    this.focusIndex = null;
    this._previewSig = '';
    this._previewFull = '';
    this.preview.hidden = true;
    this.preview.textContent = '';
    if (hadActive) this.updateMarkStyles();
  }

  announce(text) { this.status.textContent = text; }

  // ---- Pointer drag-scrubbing & track wheel -------------------------------

  scrubAt(clientY, requireGeometry = false) {
    if (!this.shown.length || !this.track || typeof this.track.getBoundingClientRect !== 'function') return;
    const rect = this.track.getBoundingClientRect();
    if (!rect || rect.height <= 0) return;
    if (requireGeometry && (!Number.isFinite(clientY) || rect.height === 400 && rect.top === 0 && clientY === 0)) return;
    const localY = Math.max(0, Math.min(rect.height - 1, clientY - rect.top));
    const scrollTop = this.track.scrollTop || 0;
    const firstTick = this.track.children[0];
    const pitch = firstTick?.offsetHeight || TICK_PITCH;
    const padTop = firstTick?.offsetParent === this.track ? (firstTick.offsetTop || 0) : 0;
    const contentY = Math.max(0, localY - padTop + scrollTop);
    const pos = Math.max(0, Math.min(this.shown.length - 1, Math.floor(contentY / pitch)));
    const turnIdx = this.shown[pos];
    if (turnIdx !== undefined) this.hover(turnIdx, false);
  }

  glideDrag() {
    this.dragFrame = 0;
    if (!this.drag || this.disposed || !this.track) return;
    const rect = typeof this.track.getBoundingClientRect === 'function' ? this.track.getBoundingClientRect() : null;
    if (!rect || rect.height <= 0) return;
    const dir = this.drag.y < rect.top ? -1 : (this.drag.y >= rect.bottom ? 1 : 0);
    if (!dir) return;
    const before = this.track.scrollTop || 0;
    const maxScroll = Math.max(0, (this.track.scrollHeight || 0) - (this.track.clientHeight || 0));
    const next = Math.max(0, Math.min(maxScroll, before + dir * TICK_PITCH));
    if (next === before) return;
    this.track.scrollTop = next;
    this.scrubAt(this.drag.y);
    if (typeof requestAnimationFrame === 'function') {
      this.dragFrame = requestAnimationFrame(() => this.glideDrag());
    }
  }

  stopDrag() {
    const scrub = this.drag;
    this.drag = null;
    if (this.dragFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.dragFrame);
      this.dragFrame = 0;
    }
    if (scrub && this.track?.hasPointerCapture?.(scrub.pointerId)) {
      this.track.releasePointerCapture(scrub.pointerId);
    }
  }

  onTrackPointerDown(e) {
    if (e.button !== 0 || this.drag || !this.shown.length) return;
    e.preventDefault();
    this.drag = { pointerId: e.pointerId, startY: e.clientY, y: e.clientY, moved: false };
    this.suppressClick = true;
    this.track.setPointerCapture?.(e.pointerId);
    const hit = e.target?.closest?.('.agent-rail-tick');
    if (hit && hit.dataset?.turn !== undefined) this.hover(Number(hit.dataset.turn), false);
    else this.scrubAt(e.clientY);
  }

  onTrackPointerMove(e) {
    if (!this.drag || this.drag.pointerId !== e.pointerId) return;
    if (!this.drag.moved && Math.abs(e.clientY - this.drag.startY) >= 2) this.drag.moved = true;
    this.drag.y = e.clientY;
    if (this.drag.moved) this.scrubAt(e.clientY);
    if (!this.dragFrame && (this.track.scrollHeight || 0) > (this.track.clientHeight || 0) + 1 && typeof requestAnimationFrame === 'function') {
      const rect = typeof this.track.getBoundingClientRect === 'function' ? this.track.getBoundingClientRect() : null;
      if (rect && (e.clientY < rect.top || e.clientY >= rect.bottom)) {
        this.dragFrame = requestAnimationFrame(() => this.glideDrag());
      }
    }
  }

  onTrackPointerUp(e) {
    if (!this.drag || this.drag.pointerId !== e.pointerId) return;
    this.drag.y = e.clientY;
    if (this.drag.moved) this.scrubAt(e.clientY, true);
    const target = this.activeIndex;
    this.stopDrag();
    if (target !== null) void this.activate(target);
    if (!this.hovered) this.close();
  }

  onTrackPointerCancel() {
    this.stopDrag();
    this.suppressClick = false;
    if (!this.hovered) this.close();
  }

  onTrackWheel(e) {
    if (!e || e.ctrlKey) return;
    if (!e.deltaY && !e.deltaX) return;
    const overflow = (this.track.scrollHeight || 0) > (this.track.clientHeight || 0) + 1;
    if (overflow) {
      this.wheelUntil = Date.now() + WHEEL_HOLD_MS;
      e.stopPropagation();
      return;
    }
    const scroller = this.chat.scroller;
    if (!scroller) return;
    e.preventDefault();
    if (Number.isFinite(e.deltaY) && e.deltaY !== 0) {
      this.chat.markUserScrollIntent?.({ away: e.deltaY < 0 });
    }
    const unit = e.deltaMode === 1 ? 24 : (e.deltaMode === 2 ? (scroller.clientHeight || 300) : 1);
    const dx = Number.isFinite(e.deltaX) ? e.deltaX * unit : 0;
    const dy = Number.isFinite(e.deltaY) ? e.deltaY * unit : 0;
    if (typeof scroller.scrollBy === 'function') {
      scroller.scrollBy({ top: dy, left: dx });
    } else if (dy !== 0) {
      scroller.scrollTop = (scroller.scrollTop || 0) + dy;
    }
  }

  // ---- Jumping & ⌘↑ / ⌘↓ navigation --------------------------------------

  findMessageNode(turn) {
    if (!turn || !this.chat.list) return null;
    const kids = this.chat.list.children;
    let byOffset = null;
    const hasOffset = turn.offset !== null;
    const targetBase = hasOffset ? baseNativeId(turn.id || turn.nativeId) : '';
    for (let i = 0; i < kids.length; i++) {
      const el = kids[i];
      if (el.dataset?.role !== 'user' || !el.classList?.contains?.('chat-message')) continue;
      if (el.dataset?.id === turn.id || el._chatIds?.includes?.(turn.id)) return el;
      if (!byOffset && hasOffset && el.dataset?.offset !== undefined && el.dataset?.offset !== '' && Number(el.dataset.offset) === turn.offset) {
        const elBase = baseNativeId(el.dataset?.id || '');
        if (!targetBase || !elBase || elBase === targetBase) byOffset = el;
      }
    }
    return byOffset;
  }

  armPostJumpLock(scrollBefore) {
    if (this.scrollFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.scrollFrame);
      this.scrollFrame = 0;
    }
    const scroller = this.chat.scroller;
    const scrollAfter = scroller?.scrollTop;
    const pendingAsyncScroll = typeof requestAnimationFrame === 'function'
      && scroller
      && Number.isFinite(scrollAfter)
      && scrollAfter !== scrollBefore
      && scrollAfter !== this.lastJumpScrollTop;
    if (this.jumpUnlockFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.jumpUnlockFrame);
      this.jumpUnlockFrame = 0;
    }
    this.jumpLock = pendingAsyncScroll;
    this.jumpScrollTop = pendingAsyncScroll ? scrollAfter : undefined;
    if (pendingAsyncScroll) {
      this.jumpUnlockFrame = requestAnimationFrame(() => {
        this.jumpUnlockFrame = 0;
        this.jumpLock = false;
        this.jumpScrollTop = undefined;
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
      this.chat.cancelLayoutPin?.();
      this.chat.stuck = false;
      this.jumping++;
      try {
        if (scroller && typeof node.getBoundingClientRect === 'function' && typeof scroller.getBoundingClientRect === 'function') {
          scroller.scrollTop += node.getBoundingClientRect().top - scroller.getBoundingClientRect().top - 16;
        }
      } finally {
        this.jumping = Math.max(0, this.jumping - 1);
      }
      this.armPostJumpLock(scrollBefore);
      const hasGeom = !!scroller && Number.isFinite(scroller.scrollHeight) && Number.isFinite(scroller.clientHeight) && Number.isFinite(scroller.scrollTop) && scroller.clientHeight > 0;
      const atBottom = hasGeom && (typeof nearChatBottom === 'function' ? nearChatBottom(scroller) : (scroller.scrollHeight - scroller.clientHeight - scroller.scrollTop <= 48));
      this.chat.stuck = this.chat.mode === 'latest' && atBottom;
      if (this.chat.jump) this.chat.jump.hidden = this.chat.stuck && this.chat.mode === 'latest';
      this.chat.recordScrollGeom?.();
      if (this.chat.stuck && this.chat.mode === 'latest' && this.chat.tailEnd !== undefined && !this.chat.loading) {
        this.chat.schedulePoll?.(0);
      }
      this.chat.navigation?.highlight?.(node, '');
      this.navIndex = index;
      this.setCurrentIndex(index);
      if (fromKeyboard) scroller?.focus?.({ preventScroll: true });
      this.announce('已跳到这条用户消息');
      return true;
    }
    if (turn.offset === null) return false;
    this.chat.cancelLayoutPin?.();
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

  // ---- Keyboard interaction -----------------------------------------------

  onKeyDown(e) {
    const n = this.turns.length;
    if (!n) return;
    const ref = this.focusIndex ?? this.activeIndex ?? this.currentIndex;
    let next = null;
    if (e.key === 'ArrowDown' || e.key === 'ArrowRight') next = ref === null ? 0 : Math.min(n - 1, ref + 1);
    else if (e.key === 'ArrowUp' || e.key === 'ArrowLeft') next = ref === null ? n - 1 : Math.max(0, ref - 1);
    else if (e.key === 'Home') next = 0;
    else if (e.key === 'End') next = n - 1;
    else if (e.key === 'PageDown') next = Math.min(n - 1, (ref ?? 0) + PAGE_STEP);
    else if (e.key === 'PageUp') next = Math.max(0, (ref ?? n - 1) - PAGE_STEP);
    else if ((e.key === 'Enter' || e.key === ' ') && ref !== null && this.turns[ref]) {
      e.preventDefault();
      void this.activate(ref);
      return;
    } else if ((e.key === 'c' || e.key === 'i') && !e.metaKey && !e.ctrlKey && !e.altKey && ref !== null && this.turns[ref]) {
      e.preventDefault();
      const full = this.turns[ref].text || '';
      if (e.key === 'c') this.copyTurn(full); else this.draftTurn(full);
      return;
    } else if (e.key === 'Escape') {
      if (!this.preview.hidden) {
        e.preventDefault();
        e.stopPropagation();
        this.stopDrag();
        this.close();
        this.el.focus();
      }
      return;
    }
    if (next === null) return;
    e.preventDefault();
    this.stopDrag();
    this.focusIndex = next;
    this.revealTick(next);
    this.tickEl(next)?.focus?.({ preventScroll: true });
    this.hover(next, true);
  }

  dispose() {
    if (this.disposed) return;
    this.disposed = true;
    clearTimeout(this.leaveTimer);
    this.leaveTimer = 0;
    this.clearLoadTimer();
    this.hovered = false;
    this.stopDrag();
    if (this.scrollFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.scrollFrame);
      this.scrollFrame = 0;
    }
    if (this.jumpUnlockFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.jumpUnlockFrame);
      this.jumpUnlockFrame = 0;
    }
    this.jumpLock = false;
    this.jumpScrollTop = undefined;
    this.lastJumpScrollTop = undefined;
    this.loadCtl?.abort();
    this.loadCtl = null;
    this.chat.scroller?.removeEventListener?.('scroll', this.onScroll);
    if (this.docListenersBound) {
      this.docListenersBound = false;
      document.removeEventListener('pointerdown', this.onDocPointerDown, true);
      document.removeEventListener('keydown', this.onDocKeyDown, true);
    }
    this._excerptCache?.clear?.();
    this.turns = [];
    this.shown = [];
    this._turnById?.clear?.();
    this._turnByOffset?.clear?.();
    this._markTurnsRef = null;
    this._turnIndexSource = null;
    this._previewFull = '';
    this.el.remove();
  }
}

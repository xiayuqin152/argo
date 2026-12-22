// Persona-style floating inline selection comment bar & CSS Custom Highlight
// manager for Chat UI (`agent-chat.js`).
//
// Zero bus subscriptions, zero ResizeObserver/IntersectionObserver, zero
// setTimeout timers: visibility, resize, session resets and comment-anchor
// updates are driven directly by AgentChat hooks.
import { h, icon } from './util.js';
import { copyText } from './clipboard.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { selectionInChat } from './agent-chat-quote.js';
import { dialogOpen, menuOpen } from './ui.js';

const PENDING_HIGHLIGHT = 'chat-selection-pending';
const ANCHOR_HIGHLIGHT = 'chat-comment-anchor';
const INTERACTIVE_DRAG_IGNORE = 'button, input, textarea, select, a, summary, [role="button"]';
const liveSelectionBars = new Set();
const registeredHighlights = new Set();

function isLiveRange(range) {
  return !!range && range.collapsed !== true && !!range.startContainer?.isConnected && !!range.endContainer?.isConnected;
}

function applyHighlight(name, ranges) {
  if (!ranges.length) {
    if (!registeredHighlights.delete(name)) return;
    try { CSS.highlights.delete(name); } catch { /* unsupported */ }
    return;
  }
  try {
    CSS.highlights.set(name, new Highlight(...ranges));
    registeredHighlights.add(name);
  } catch {
    registeredHighlights.delete(name);
    try { CSS.highlights.delete(name); } catch { /* unsupported */ }
  }
}

function syncGlobalHighlights() {
  if (typeof CSS === 'undefined' || !CSS?.highlights || typeof Highlight !== 'function') return;
  const pendingRanges = [];
  const anchorRanges = [];
  for (const bar of liveSelectionBars) {
    if (bar.disposed || !bar.isVisibleContext()) continue;
    if (bar.open && bar.showPendingHighlight && isLiveRange(bar.pendingRange)) {
      pendingRanges.push(bar.pendingRange);
    }
    for (const range of bar.activeCommentAnchors) {
      if (isLiveRange(range)) anchorRanges.push(range);
    }
  }
  applyHighlight(PENDING_HIGHLIGHT, pendingRanges);
  applyHighlight(ANCHOR_HIGHLIGHT, anchorRanges);
}

function selectionRects(range) {
  const fullRect = typeof range?.getBoundingClientRect === 'function' ? range.getBoundingClientRect() : null;
  const rawList = typeof range?.getClientRects === 'function' ? range.getClientRects() : null;
  const list = rawList ? [...rawList] : [];
  let endRect = null;
  for (let i = list.length - 1; i >= 0; i--) {
    const r = list[i];
    if (r && (r.width > 0 || r.height > 0)) {
      endRect = r;
      break;
    }
  }
  return { endRect: endRect || fullRect, fullRect: fullRect || endRect };
}

// Pure geometry helper: computes stage-relative coordinates for the floating
// selection bar, flipping above when near the bottom and avoiding `.chat-rail`.
export function clampSelectionBarPosition({
  endRect,
  fullRect,
  stageRect,
  barWidth,
  barHeight,
  actionsRect,
  railRight = 12,
  padX = 12,
  padY = 8,
  gap = 8,
} = {}) {
  const full = fullRect || endRect;
  const end = endRect || fullRect;
  if (!stageRect || !full || !end) {
    return { visible: false, left: 0, top: 0, placement: 'hidden' };
  }
  const stageLeft = Number(stageRect.left) || 0;
  const stageTop = Number(stageRect.top) || 0;
  const stageWidth = Number(stageRect.width) || 0;
  const stageHeight = Number(stageRect.height) || 0;
  if (stageWidth <= 0 || stageHeight <= 0) {
    return { visible: false, left: 0, top: 0, placement: 'hidden' };
  }
  const fullTop = (Number(full.top) || 0) - stageTop;
  const fullBottom = (Number(full.bottom) || 0) - stageTop;
  if (fullBottom < 0 || fullTop > stageHeight) {
    return { visible: false, left: 0, top: 0, placement: 'hidden' };
  }
  const endLeft = (Number(end.left) || 0) - stageLeft;
  const endRight = (Number(end.right) || 0) - stageLeft;
  const endBottom = (Number(end.bottom) || 0) - stageTop;
  const bw = Math.max(0, Number(barWidth) || 0);
  const bh = Math.max(0, Number(barHeight) || 0);
  // A selection ending on the last line has its own copy/quote controls
  // directly below. Keep both click targets reachable without scrolling.
  let belowTop = endBottom + gap;
  if (actionsRect && belowTop + bh > actionsRect.top - stageTop && belowTop < actionsRect.bottom - stageTop) {
    belowTop = actionsRect.bottom - stageTop + gap;
  }
  let top;
  let placement;
  if (belowTop + bh <= stageHeight - padY) {
    top = belowTop;
    placement = 'below';
  } else {
    const aboveTop = fullTop - gap - bh;
    if (aboveTop >= padY) {
      top = aboveTop;
      placement = 'above';
    } else {
      top = Math.max(padY, Math.min(Math.max(padY, stageHeight - padY - bh), belowTop));
      placement = 'clamped';
    }
  }
  const minLeft = Math.max(padX, Number(railRight) || 0);
  const rawMaxLeft = stageWidth - padX - bw;
  let left;
  if (rawMaxLeft < minLeft) {
    // Ultra-narrow pane: keep the bar and its submit button inside the stage.
    left = Math.round(Math.max(padX, rawMaxLeft));
  } else {
    const idealLeft = endLeft + (endRight - endLeft) / 2 - bw / 2;
    left = Math.round(Math.max(minLeft, Math.min(rawMaxLeft, idealLeft)));
  }
  return { visible: true, left, top: Math.round(top), placement };
}

export class ChatSelectionBar {
  constructor(chat) {
    this.chat = chat;
    this.doc = chat.list?.ownerDocument || (typeof document !== 'undefined' ? document : null);
    this.disposed = false;
    this.open = false;
    this.selecting = false;
    this.interacting = false;
    this.inputFocused = false;
    this.showPendingHighlight = false;
    this.pendingTarget = null;
    this.pendingRange = null;
    this.evalFrame = 0;
    this.posFrame = 0;
    this.interactFrame = 0;
    this.pointerHost = chat.scroller || chat.list;
    this.rangeByComment = new WeakMap();
    this.activeCommentAnchors = [];

    this.badge = h('span.chat-selection-badge', { 'aria-hidden': 'true' }, '1');
    this.input = h('input.chat-selection-input', {
      type: 'text',
      placeholder: '添加可选评论…',
      'aria-label': '添加可选评论',
      autocomplete: 'off',
    });
    this.copyBtn = h('button.icon-btn.chat-selection-copy', {
      type: 'button',
      title: '复制选中文字',
      'aria-label': '复制选中文字',
    }, icon('copy', 'copy-glyph'), icon('check', 'copied-glyph'));
    this.submitBtn = h('button.icon-btn.chat-selection-submit', {
      type: 'button',
      title: '添加评论 · Enter',
      'aria-label': '添加评论',
    }, icon('check'));
    this.el = h('div.chat-selection-bar', {
      role: 'dialog',
      'aria-label': '划词加评论',
      hidden: true,
    }, this.badge, this.input, this.copyBtn, this.submitBtn);

    this.ime = createImeGuard();
    this.unbindIme = bindImeGuard(this.input, this.ime);

    this.onCopyAnimEnd = (e) => {
      if (e.target === this.copyBtn && (!e.animationName || e.animationName === 'chat-copy-hold')) {
        if (this.copyBtn.dataset) delete this.copyBtn.dataset.copied;
        this.copyBtn.removeEventListener?.('animationend', this.onCopyAnimEnd);
      }
    };

    const keepSelection = (e) => {
      if (e.button !== undefined && e.button !== 0) return;
      if (e.pointerType !== 'touch' && e.pointerType !== 'pen') e.preventDefault();
    };

    this.el.addEventListener('pointerdown', (e) => {
      if (e.button !== undefined && e.button !== 0) return;
      this.cancelInteract();
      this.interacting = true;
      if (e.target === this.input) {
        this.inputFocused = true;
        if (this.open) {
          this.showPendingHighlight = true;
          syncGlobalHighlights();
        }
        return;
      }
      keepSelection(e);
    });
    this.el.addEventListener('mousedown', (e) => {
      if (e.target === this.input) return;
      keepSelection(e);
    });

    const onInputFocus = () => {
      this.inputFocused = true;
      if (this.open) {
        this.showPendingHighlight = true;
        syncGlobalHighlights();
      }
    };
    this.input.addEventListener('focus', onInputFocus);
    this.input.addEventListener('focusin', onInputFocus);
    this.el.addEventListener('focusout', (e) => {
      if (this.interacting) return;
      if (!this.el.contains(e.relatedTarget)) this.inputFocused = false;
    });
    this.input.addEventListener('keydown', (e) => {
      e.stopPropagation();
      if (this.ime.ownsKeyDown(e)) return;
      if (e.key === 'Enter' && !e.shiftKey && !e.altKey && !e.ctrlKey && !e.metaKey) {
        e.preventDefault();
        this.submit();
        return;
      }
      if (e.key === 'Escape') {
        e.preventDefault();
        this.close({ restoreScrollFocus: true });
      }
    });

    this.copyBtn.addEventListener('click', () => {
      this.interacting = false;
      this.cancelInteract();
      this.copySelection();
    });
    this.submitBtn.addEventListener('click', () => {
      this.interacting = false;
      this.cancelInteract();
      this.submit();
    });

    this.onListPointerDown = (e) => {
      if (this.disposed) return;
      if (e.button !== undefined && e.button !== 0) return;
      if (e.isPrimary === false) return;
      if (e.target?.closest?.(INTERACTIVE_DRAG_IGNORE)) return;
      this.selecting = true;
      this.cancelEval();
    };
    this.onListKeyUp = (e) => {
      if (this.disposed || !this.isVisibleContext()) return;
      if (this.open && (this.inputFocused || this.interacting || this.el.contains(this.doc?.activeElement))) return;
      if (e.shiftKey || e.key === 'Shift' || e.key?.startsWith?.('Arrow') || e.key === 'Home' || e.key === 'End') {
        this.scheduleEval();
      }
    };
    this.onDocPointerDown = (e) => {
      if (this.disposed || !this.open) return;
      if (!this.el.contains(e.target)) {
        // Close WITHOUT calling getSelection().removeAllRanges(), so clicking
        // the existing `.chat-quote` button still reads the intact selection.
        this.close();
      }
    };
    this.onDocPointerUp = () => {
      if (this.disposed) return;
      if (this.interacting) this.scheduleInteractEnd();
      if (!this.selecting) return;
      this.selecting = false;
      this.scheduleEval();
    };
    this.onDocPointerCancel = () => {
      if (this.disposed) return;
      if (this.interacting) this.scheduleInteractEnd();
      if (!this.selecting) return;
      this.selecting = false;
      this.cancelEval();
    };
    this.onSelectionChange = () => {
      if (this.disposed || this.selecting) return;
      if (this.open && (this.inputFocused || this.interacting || this.el.contains(this.doc?.activeElement))) return;
      if (!this.isVisibleContext()) {
        if (this.open) this.close();
        return;
      }
      const sel = this.doc?.getSelection?.();
      if (!sel || sel.rangeCount !== 1 || sel.isCollapsed) {
        if (this.open) this.close();
        return;
      }
      const range = sel.getRangeAt?.(0);
      if (!range || !this.chat.list?.contains?.(range.startContainer)) {
        if (this.open) this.close();
        return;
      }
      this.scheduleEval();
    };
    this.onDocKeyDown = (e) => {
      if (this.disposed || !this.open || !this.isVisibleContext() || e.defaultPrevented) return;
      if (e.key !== 'Escape') return;
      if (e.isComposing || e.keyCode === 229 || this.ime.ownsKeyDown(e)) return;
      if ((typeof dialogOpen === 'function' && dialogOpen()) || (typeof menuOpen === 'function' && menuOpen())) return;
      const owned = (node) => !!node && (
        this.el.contains(node)
        || !!this.chat.scroller?.contains?.(node)
        || !!this.chat.list?.contains?.(node)
      );
      const isRoot = (node) => !node || node === this.doc || node === this.doc?.body || node === this.doc?.documentElement;
      const target = e.target;
      const active = this.doc?.activeElement;
      const targetOwned = owned(target);
      const activeOwned = owned(active);
      if (!isRoot(target) && !targetOwned) return;
      if (!isRoot(active) && !activeOwned) return;
      e.preventDefault();
      e.stopPropagation();
      e.stopImmediatePropagation?.();
      this.close({ restoreScrollFocus: this.el.contains(active) });
    };
    this.onScroll = () => {
      if (this.disposed || !this.open) return;
      this.schedulePosition();
    };

    this.pointerHost?.addEventListener?.('pointerdown', this.onListPointerDown);
    this.chat.list?.addEventListener?.('keyup', this.onListKeyUp);
    this.chat.scroller?.addEventListener?.('scroll', this.onScroll, { passive: true });
    this.doc?.addEventListener?.('selectionchange', this.onSelectionChange);
    this.doc?.addEventListener?.('pointerdown', this.onDocPointerDown, true);
    this.doc?.addEventListener?.('pointerup', this.onDocPointerUp, true);
    this.doc?.addEventListener?.('pointercancel', this.onDocPointerCancel, true);
    this.doc?.addEventListener?.('keydown', this.onDocKeyDown, true);

    liveSelectionBars.add(this);
  }

  isVisibleContext() {
    return !this.disposed && !!this.chat.active && !!this.chat.visible && !this.doc?.hidden;
  }

  canComment() {
    if (typeof this.chat.isComposerReady === 'function') return this.chat.isComposerReady();
    return (!!this.chat.identity || !!this.chat.unboundWritable)
      && !this.chat.waiting && !this.chat.isDead?.() && !this.chat.input?.disabled && !this.chat.modelSwitching;
  }

  cancelEval() {
    if (this.evalFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.evalFrame);
    }
    this.evalFrame = 0;
  }

  cancelPosition() {
    if (this.posFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.posFrame);
    }
    this.posFrame = 0;
  }

  cancelInteract() {
    if (this.interactFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.interactFrame);
    }
    this.interactFrame = 0;
  }

  scheduleInteractEnd() {
    this.cancelInteract();
    const finish = () => {
      this.interactFrame = 0;
      this.interacting = false;
      if (this.disposed || !this.open) return;
      if (!this.el.contains(this.doc?.activeElement)) this.inputFocused = false;
      if (!this.inputFocused) {
        const sel = this.doc?.getSelection?.();
        if (!sel || sel.rangeCount !== 1 || sel.isCollapsed) this.close();
      }
    };
    if (typeof requestAnimationFrame !== 'function') {
      finish();
      return;
    }
    this.interactFrame = requestAnimationFrame(finish);
  }

  scheduleEval() {
    this.cancelEval();
    if (typeof requestAnimationFrame !== 'function') {
      this.evaluateSelection();
      return;
    }
    this.evalFrame = requestAnimationFrame(() => {
      this.evalFrame = 0;
      if (!this.disposed) this.evaluateSelection();
    });
  }

  schedulePosition() {
    if (this.posFrame) return;
    if (typeof requestAnimationFrame !== 'function') {
      this.position();
      return;
    }
    this.posFrame = requestAnimationFrame(() => {
      this.posFrame = 0;
      if (!this.disposed && this.open) this.position();
    });
  }

  evaluateSelection() {
    if (this.disposed || this.selecting) return;
    if (!this.isVisibleContext()) {
      if (this.open) this.close();
      return;
    }
    const target = selectionInChat(this.chat.list);
    if (!target) {
      if (this.open && !this.inputFocused && !this.interacting && !this.el.contains(this.doc?.activeElement)) {
        this.close();
      }
      return;
    }
    this.openForTarget(target);
  }

  applyWritableState() {
    const writable = this.canComment();
    this.badge.hidden = !writable;
    this.input.hidden = !writable;
    this.submitBtn.hidden = !writable;
    this.submitBtn.disabled = !writable;
    if (this.el.dataset) this.el.dataset.readonly = String(!writable);
    if (!writable && this.inputFocused) {
      this.inputFocused = false;
      this.showPendingHighlight = false;
      syncGlobalHighlights();
    }
    return writable;
  }

  openForTarget(target) {
    const wasOpen = this.open;
    const prevText = this.pendingTarget?.text;
    const cloned = typeof target.range?.cloneRange === 'function' ? target.range.cloneRange() : target.range;
    this.pendingTarget = target;
    this.pendingRange = cloned;
    if (!wasOpen) {
      this.input.value = '';
      this.inputFocused = false;
      this.showPendingHighlight = false;
      if (this.copyBtn.dataset) delete this.copyBtn.dataset.copied;
    } else if (prevText !== target.text && this.copyBtn.dataset) {
      delete this.copyBtn.dataset.copied;
    }
    this.open = true;
    this.syncBadgeNumber();
    this.applyWritableState();
    this.el.hidden = false;
    if (!this.position()) {
      this.close();
      return;
    }
    syncGlobalHighlights();
  }

  railRight() {
    const railEl = this.chat.rail?.el;
    if (!railEl || railEl.hidden || railEl.dataset?.state === 'hidden') return 12;
    const left = Number(railEl.offsetLeft) || 10;
    const width = Number(railEl.clientWidth || railEl.offsetWidth) || 36;
    return left + width + 8;
  }

  position() {
    if (this.disposed || !this.open || !this.pendingRange) return false;
    if (!isLiveRange(this.pendingRange)) {
      this.close();
      return false;
    }
    const stageRect = typeof this.chat.stage?.getBoundingClientRect === 'function'
      ? this.chat.stage.getBoundingClientRect()
      : null;
    const { endRect, fullRect } = selectionRects(this.pendingRange);
    if (!stageRect || !fullRect || (fullRect.width <= 0 && fullRect.height <= 0)) {
      this.close();
      return false;
    }
    const readonly = this.el.dataset?.readonly === 'true';
    // Reset horizontal offset before measuring so shrink-to-fit near the right
    // edge never crushes barWidth on resize or re-open.
    if (this.el.style) this.el.style.left = '0px';
    const measured = typeof this.el.getBoundingClientRect === 'function' ? this.el.getBoundingClientRect() : null;
    const barWidth = (measured?.width > 0 ? measured.width : 0) || this.el.offsetWidth || (readonly ? 40 : 280);
    const barHeight = (measured?.height > 0 ? measured.height : 0) || this.el.offsetHeight || 36;
    const pos = clampSelectionBarPosition({
      endRect,
      fullRect,
      stageRect,
      barWidth,
      barHeight,
      actionsRect: this.pendingTarget?.article?._msgActions?.getBoundingClientRect(),
      railRight: this.railRight(),
    });
    if (!pos.visible) {
      this.close();
      return false;
    }
    this.el.style.left = `${pos.left}px`;
    this.el.style.top = `${pos.top}px`;
    if (this.el.dataset) this.el.dataset.placement = pos.placement;
    return true;
  }

  flashCopyButton() {
    if (!this.copyBtn?.dataset) return;
    if (this.copyBtn.dataset.copied === 'true') {
      delete this.copyBtn.dataset.copied;
      void this.copyBtn.offsetWidth;
    }
    this.copyBtn.dataset.copied = 'true';
    this.copyBtn.addEventListener?.('animationend', this.onCopyAnimEnd);
  }

  copySelection() {
    if (this.disposed || !this.open || !this.pendingTarget?.text) return false;
    Promise.resolve(copyText(this.pendingTarget.text, '已复制选中文字')).then((ok) => {
      if (!this.disposed && this.open && ok !== false) this.flashCopyButton();
    });
    return true;
  }

  submit() {
    if (this.disposed || !this.open || !this.pendingTarget) return false;
    if (!this.canComment()) return false;
    const target = this.pendingTarget;
    const speaker = target.role === 'user' ? '你' : this.chat.agentLabel;
    const accepted = this.chat.addMessageComment?.(
      target.text,
      {
        speaker,
        comment: this.input.value,
        messageId: target.messageId,
        offset: target.offset,
      },
      this.pendingRange,
    );
    if (!accepted) return false;
    try { this.doc?.getSelection?.()?.removeAllRanges?.(); } catch { /* ignore */ }
    this.close();
    return true;
  }

  close({ restoreScrollFocus = false } = {}) {
    this.cancelPosition();
    this.cancelInteract();
    const wasOpen = this.open;
    const hadHighlight = this.showPendingHighlight;
    this.open = false;
    this.interacting = false;
    this.inputFocused = false;
    this.showPendingHighlight = false;
    this.pendingTarget = null;
    this.pendingRange = null;
    this.input.value = '';
    this.ime.reset();
    if (this.copyBtn?.dataset) delete this.copyBtn.dataset.copied;
    this.copyBtn?.removeEventListener?.('animationend', this.onCopyAnimEnd);
    if (this.el.style) {
      this.el.style.left = '';
      this.el.style.top = '';
    }
    this.el.hidden = true;
    if (wasOpen || hadHighlight) syncGlobalHighlights();
    if (restoreScrollFocus && !this.disposed) {
      this.chat.scroller?.focus?.({ preventScroll: true });
    } else if (this.el.contains(this.doc?.activeElement)) {
      this.doc.activeElement?.blur?.();
    }
  }

  registerCommentAnchor(commentObj, range) {
    if (!commentObj || !range) return;
    const cloned = typeof range.cloneRange === 'function' ? range.cloneRange() : range;
    this.rangeByComment.set(commentObj, cloned);
  }

  remapCommentAnchor(oldObj, newObj) {
    if (!oldObj || !newObj) return;
    const range = this.rangeByComment.get(oldObj);
    if (!range) return;
    this.rangeByComment.delete(oldObj);
    this.rangeByComment.set(newObj, range);
  }

  syncCommentAnchors(attachments = this.chat.attachments) {
    if (this.disposed) return;
    const next = [];
    for (const a of Array.isArray(attachments) ? attachments : []) {
      if (a?.kind !== 'comment') continue;
      const range = this.rangeByComment.get(a);
      if (isLiveRange(range)) next.push(range);
    }
    const prevLen = this.activeCommentAnchors.length;
    this.activeCommentAnchors = next;
    if (prevLen === 0 && next.length === 0) return;
    syncGlobalHighlights();
  }

  syncBadgeNumber() {
    if (this.disposed) return;
    const count = (this.chat.attachments || []).filter((a) => a?.kind === 'comment').length;
    const label = String(count + 1);
    if (this.badge.textContent !== label) this.badge.textContent = label;
    if (this.open) this.applyWritableState();
  }

  syncVisibility() {
    if (this.disposed) return;
    if (!this.isVisibleContext()) {
      this.selecting = false;
      this.cancelEval();
      this.close();
      syncGlobalHighlights();
      return;
    }
    syncGlobalHighlights();
  }

  onResize() {
    if (this.disposed || !this.open) return;
    this.position();
  }

  onItemsChanged() {
    if (this.disposed) return;
    if (this.open) {
      if (!isLiveRange(this.pendingRange)) this.close();
      else this.position();
    }
    this.syncCommentAnchors(this.chat.attachments);
  }

  onSessionReset() {
    this.selecting = false;
    this.cancelEval();
    this.close();
    this.activeCommentAnchors = [];
    this.rangeByComment = new WeakMap();
    syncGlobalHighlights();
  }

  dispose() {
    if (this.disposed) return;
    this.disposed = true;
    this.selecting = false;
    this.interacting = false;
    this.cancelEval();
    this.cancelPosition();
    this.cancelInteract();
    this.close();
    this.unbindIme?.();
    this.unbindIme = null;
    this.pointerHost?.removeEventListener?.('pointerdown', this.onListPointerDown);
    this.chat.list?.removeEventListener?.('keyup', this.onListKeyUp);
    this.chat.scroller?.removeEventListener?.('scroll', this.onScroll);
    this.doc?.removeEventListener?.('selectionchange', this.onSelectionChange);
    this.doc?.removeEventListener?.('pointerdown', this.onDocPointerDown, true);
    this.doc?.removeEventListener?.('pointerup', this.onDocPointerUp, true);
    this.doc?.removeEventListener?.('pointercancel', this.onDocPointerCancel, true);
    this.doc?.removeEventListener?.('keydown', this.onDocKeyDown, true);
    this.activeCommentAnchors = [];
    this.rangeByComment = new WeakMap();
    liveSelectionBars.delete(this);
    syncGlobalHighlights();
    this.el.remove();
  }
}

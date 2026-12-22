// The searchable 「更多标签」 overlay.
//
// It is the strip's overflow list with a query input on top. The owning
// module (terminals.js) supplies the current rows on every read; this view
// owns only filtering (tabsearch-model.js), keyboard/IME behaviour and focus
// restoration. The palette (palette.js) is the in-repo pattern for the
// combobox/listbox ARIA shape; the context menu (ui.js) is the pattern for
// row Delete and anchor focus return.
import { h, icon, bus } from './util.js';
import { highlight } from './util.js';
import { createImeGuard, bindImeGuard, isImeOwned } from './ime.js';
import { captureFocusTarget, restoreFocus } from './focus.js';
import { registerDialog, menuOpen } from './ui.js';
import { filterTabRows } from './tabsearch-model.js';

let open = null;
export const tabSearchOpen = () => !!open;
export function closeTabSearch(restore = true) {
  open?.close(restore);
}

// rows(): fresh array of
//   { id, title, tag, words, active, logo, onActivate(), onDelete() }
// read from the live tab state at call time. The view never keeps row objects
// across a refresh, so a closed or renamed tab can never be reactivated.
export function openTabSearch(anchor, rows) {
  open?.close(false);
  const prev = document.activeElement;
  const prevTarget = captureFocusTarget(prev);
  const r = anchor.getBoundingClientRect();
  const listId = 'tbs-list';
  const input = h('input.tbs-input', {
    type: 'text', role: 'combobox', 'aria-expanded': 'true', 'aria-controls': listId,
    'aria-autocomplete': 'list', 'aria-label': '搜索标签', spellcheck: 'false',
    placeholder: 'type:agent、type:shell，或按标题、标记、状态搜索',
  });
  const ime = createImeGuard();
  bindImeGuard(input, ime);
  const status = h('span.tbs-status', { role: 'status', 'aria-live': 'polite' });
  const ul = h('ul', { id: listId, role: 'listbox', 'aria-label': '标签' });
  const box = h('div.tbs', { 'data-native-overlay': true, role: 'dialog', 'aria-label': '搜索标签', tabindex: '-1' },
    h('div.tbs-head', icon('search'), input, status),
    ul);

  let query = '';
  let sel = -1;            // index into the currently rendered items
  let items = [];          // filtered rows in render order
  let optionEls = [];      // live li[role="option"] nodes matching items
  let markedSel = -1;      // index currently marked aria-selected="true"
  let renderedSnap = null; // primitive row snapshots for last painted list, 'empty', or null
  let closed = false;
  const offEvents = [];

  const eventTargetEl = (target) => (typeof target?.closest === 'function' ? target : target?.parentElement || null);
  function logoKey(logo) {
    if (logo == null || logo === false) return '';
    if (typeof logo !== 'object') return 't:' + logo;
    if (logo._childrenSignature) {
      return 'sig:' + logo.tagName + '\0' + (logo.getAttribute?.('class') || '') + '\0' + logo._childrenSignature;
    }
    if (logo.tagName === 'IMG') {
      return 'img:' + (logo.getAttribute?.('class') || '') + '\0' + (logo.getAttribute?.('src') || '');
    }
    if (logo.tagName === 'SPAN' && logo.classList?.contains?.('st')) {
      const kids = logo.childNodes;
      let childSig = null;
      if (!kids || kids.length === 0) childSig = '';
      else if (kids.length === 1 && kids[0]?._childrenSignature) childSig = kids[0]._childrenSignature;
      if (childSig !== null) {
        return 'st:' + (logo.getAttribute?.('class') || '') + '\0' + (logo.getAttribute?.('aria-label') || '') + '\0' + childSig;
      }
    }
    if (typeof logo.outerHTML === 'string') return 'html:' + logo.outerHTML;
    return null;
  }
  function samePos(a, b) {
    if (a.length !== b.length) return false;
    for (let k = 0; k < a.length; k++) if (a[k] !== b[k]) return false;
    return true;
  }
  const currentRows = () => {
    try { return rows() || []; } catch { return []; }
  };
  // Where the keyboard was before a repaint replaced every row node.
  const focusWasRow = () => box.contains(document.activeElement) && document.activeElement !== input;

  function paint({ resetSel = false } = {}) {
    const restoreRowFocus = focusWasRowFocusId();
    // On a live refresh follow the same logical tab; a query change starts
    // the selection at the first result.
    const prevSelId = resetSel ? null : items[sel]?.row.id ?? null;
    const fresh = currentRows();
    if (!fresh.length) {
      // Every tab went away (the last one was closed): nothing to list.
      close(true);
      return;
    }
    const result = filterTabRows(fresh, query);
    const nextItems = result.items;
    const nextStatus = query ? (nextItems.length ? `${nextItems.length} 个匹配` : '没有匹配的标签') : `${fresh.length} 个标签`;
    if (!nextItems.length) {
      items = nextItems;
      sel = -1;
      optionEls = [];
      markedSel = -1;
      if (renderedSnap !== 'empty') {
        renderedSnap = 'empty';
        ul.replaceChildren(h('li.tbs-none', { role: 'presentation' }, '没有匹配的标签'));
      }
      input.removeAttribute('aria-activedescendant');
      // A live refresh removed the focused result. Keep the keyboard in the
      // overlay so the query can be edited or Escape can dismiss it.
      if (restoreRowFocus) input.focus({ preventScroll: true });
      if (status.textContent !== nextStatus) status.textContent = nextStatus;
      return;
    }
    // Follow the same logical tab across the rebuild; otherwise the first
    // row. A query change resets sel before paint() is called.
    const kept = prevSelId !== null ? nextItems.findIndex((it) => it.row.id === prevSelId) : -1;
    const nextSel = kept >= 0 ? kept : 0;
    let same = Array.isArray(renderedSnap) && renderedSnap.length === nextItems.length;
    let cacheable = true;
    const nextSnap = new Array(nextItems.length);
    for (let i = 0; i < nextItems.length; i++) {
      const { row, pos } = nextItems[i];
      const id = row.id, title = row.title, tag = row.tag || '', words = row.words || '', active = !!row.active;
      const logo = logoKey(row.logo);
      if (logo === null) {
        cacheable = false;
        same = false;
      } else if (same) {
        const prev = renderedSnap[i];
        if (prev.id !== id || prev.title !== title || prev.tag !== tag || prev.words !== words
          || prev.active !== active || prev.logo !== logo || !samePos(prev.pos, pos)) {
          same = false;
        }
      }
      if (cacheable) nextSnap[i] = { id, title, tag, words, active, pos, logo };
    }
    items = nextItems;
    if (same) {
      if (sel !== nextSel || markedSel !== nextSel) {
        sel = nextSel;
        mark();
      }
      if (status.textContent !== nextStatus) status.textContent = nextStatus;
      return;
    }
    sel = nextSel;
    renderedSnap = cacheable ? nextSnap : null;
    const frag = typeof document.createDocumentFragment === 'function' ? document.createDocumentFragment() : null;
    const nextOptions = new Array(items.length);
    for (let i = 0; i < items.length; i++) {
      const { row, pos } = items[i];
      const name = `${row.tag ? `${row.title} · ${row.tag}` : row.title}，标签 ${i + 1}`;
      const li = h('li', {
        role: 'option', id: 'tbs-opt-' + i, tabindex: '-1',
        'aria-selected': i === sel ? 'true' : 'false',
        dataset: { tab: row.id, index: String(i) },
        'aria-label': row.words ? `${name}，${row.words}${row.active ? '，当前' : ''}` : `${name}${row.active ? '，当前' : ''}`,
      },
        h('span.tbs-logo', row.logo || null),
        h('span.tbs-name', highlight(row.title, pos), row.tag ? h('span.tbs-tag', ' · ' + row.tag) : null),
        row.words ? h('span.tbs-words', row.words) : null,
        row.active ? h('span.tbs-cur', '当前') : null,
        h('button.tbs-close', {
          type: 'button', tabindex: '-1', 'aria-label': `关闭标签 ${name}`, title: '关闭标签（Delete）',
        }, icon('x')));
      nextOptions[i] = li;
      if (frag) frag.append(li);
    }
    if (frag) ul.replaceChildren(frag);
    else ul.replaceChildren(...nextOptions);
    optionEls = nextOptions;
    markedSel = sel;
    mark(restoreRowFocus);
    if (status.textContent !== nextStatus) status.textContent = nextStatus;
  }
  function focusWasRowFocusId() {
    if (!focusWasRow()) return null;
    return document.activeElement?.closest?.('li[role="option"]')?.dataset?.tab || null;
  }
  function mark(restoreRowFocusId = null) {
    if (markedSel !== sel) {
      optionEls[markedSel]?.setAttribute('aria-selected', 'false');
      optionEls[sel]?.setAttribute('aria-selected', 'true');
      markedSel = sel >= 0 && sel < optionEls.length ? sel : -1;
    }
    if (sel < 0) {
      input.removeAttribute('aria-activedescendant');
      if (restoreRowFocusId && dialog.isTop() && !menuOpen()) input.focus();
      return;
    }
    input.setAttribute('aria-activedescendant', 'tbs-opt-' + sel);
    optionEls[sel]?.scrollIntoView({ block: 'nearest' });
    // Rebuilds replace the focused row node: put the keyboard back on the
    // same logical tab (or the new selection when that tab is gone).
    if (restoreRowFocusId) {
      const target = optionEls[sel]?.dataset.tab === restoreRowFocusId
        ? optionEls[sel]
        : (optionEls.find((li) => li.dataset.tab === restoreRowFocusId) || optionEls[sel]);
      target?.focus({ preventScroll: true });
    }
  }
  // moveFocus: arrow navigation from the input also moves real focus into the
  // list, where Delete/Backspace become the row close gesture.
  function setSel(i, moveFocus = true) {
    if (i < 0 || i >= items.length) return;
    sel = i;
    mark();
    if (moveFocus) optionEls[i]?.focus({ preventScroll: true });
  }
  function choose(row) {
    if (!row) return;
    close(false);
    row.onActivate();
  }
  function close(restore) {
    if (closed) return;
    closed = true;
    open = null;
    optionEls = [];
    markedSel = -1;
    renderedSnap = null;
    items = [];
    while (offEvents.length) offEvents.pop()();
    box.remove();
    anchor?.setAttribute('aria-expanded', 'false');
    if (restore) restoreFocus(prev, prevTarget);
  }
  // Typing while a row has the keyboard returns the characters to the input.
  // An IME-owned keydown only moves the focus: the native IME then composes
  // into the input. A plain character is inserted explicitly.
  function redirectTyping(e) {
    if (e.target === input) return;
    if (isImeOwned(e)) {
      input.focus();
      return;
    }
    if (e.key && e.key.length === 1 && !e.ctrlKey && !e.metaKey && !e.altKey) {
      e.preventDefault();
      e.stopPropagation();
      input.focus();
      input.value += e.key;
      input.setSelectionRange(input.value.length, input.value.length);
      query = input.value.trim();
      paint({ resetSel: true });
    }
  }

  input.addEventListener('input', (e) => {
    if (e.isComposing || ime.composing) return;
    query = input.value.trim();
    paint({ resetSel: true });
  });
  input.addEventListener('compositionend', () => {
    query = input.value.trim();
    paint({ resetSel: true });
  });
  ul.addEventListener('mousemove', (e) => {
    if (!dialog.isTop() || menuOpen()) return;
    const target = eventTargetEl(e.target);
    const li = target?.closest?.('li[role="option"]');
    if (!li || target.closest?.('button') !== null) return;
    const i = Number(li.dataset.index);
    if (i >= 0 && i < optionEls.length && optionEls[i] === li && i !== sel) setSel(i, false);
  });
  ul.addEventListener('click', (e) => {
    if (!dialog.isTop() || menuOpen()) return;
    const target = eventTargetEl(e.target);
    const li = target?.closest?.('li[role="option"]');
    if (!li) return;
    const i = Number(li.dataset.index);
    if (i < 0 || i >= optionEls.length || optionEls[i] !== li) return;
    const row = items[i]?.row;
    if (!row) return;
    if (target.closest?.('button.tbs-close')) {
      e.stopPropagation();
      row.onDelete();
    } else {
      choose(row);
    }
  });
  ul.addEventListener('focusin', (e) => {
    const target = eventTargetEl(e.target);
    const li = target?.closest?.('li[role="option"]');
    if (!li) return;
    const i = Number(li.dataset.index);
    if (i >= 0 && i < optionEls.length && optionEls[i] === li && i !== sel) {
      sel = i;
      mark();
    }
  });
  box.addEventListener('mousedown', (e) => {
    const target = eventTargetEl(e.target);
    if (!target || target === input || target.closest?.('input, li[role="option"], button')) return;
    if (target === ul && typeof e.offsetX === 'number' && typeof ul.clientWidth === 'number' && ul.clientWidth > 0 && e.offsetX >= ul.clientWidth) return;
    e.preventDefault();
  });
  const onKey = (e) => {
    if (closed || !dialog.isTop() || menuOpen() || e.defaultPrevented) return;
    const inInput = e.target === input;
    // The guard tracks the input's composition only; a row is not editable.
    if (inInput ? ime.ownsKeyDown(e) : isImeOwned(e)) return;
    const targetEl = eventTargetEl(e.target);
    const inRow = !inInput && box.contains(targetEl) && !!targetEl?.closest?.('li[role="option"]');
    if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      close(true);
    } else if (e.key === 'ArrowDown') {
      e.preventDefault();
      e.stopPropagation();
      if (!items.length) return;
      setSel(Math.min((inInput ? -1 : sel) + 1, items.length - 1));
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      e.stopPropagation();
      if (!items.length) return;
      if (!inInput && sel === 0) { sel = 0; mark(); input.focus(); return; }
      setSel(Math.max((inInput ? 0 : sel) - 1, 0));
    } else if (e.key === 'Home' && !inInput) {
      e.preventDefault();
      e.stopPropagation();
      setSel(0);
    } else if (e.key === 'End' && !inInput) {
      e.preventDefault();
      e.stopPropagation();
      setSel(items.length - 1);
    } else if (e.key === 'Enter') {
      e.preventDefault();
      e.stopPropagation();
      choose(items[sel]?.row);
    } else if ((e.key === 'Delete' || e.key === 'Backspace') && inRow) {
      // The input owns these keys while it has focus: they only edit the
      // query and must never close a tab. On a focused row they keep the
      // context menu's delete gesture (ST-12).
      e.preventDefault();
      e.stopPropagation();
      items[sel]?.row.onDelete();
    } else if (e.key === 'Tab' && !e.metaKey && !e.ctrlKey && !e.altKey) {
      e.preventDefault();
      e.stopPropagation();
      if (!box.contains(document.activeElement)) input.focus();
    } else {
      redirectTyping(e);
    }
  };
  document.addEventListener('keydown', onKey, true);
  offEvents.push(() => document.removeEventListener('keydown', onKey, true));
  // A press outside the overlay (including another strip control) closes it
  // and hands the keyboard back to the anchor, mirroring contextMenu.
  const dialog = registerDialog({
    close: () => close(false),
    onShortcut: (id) => { if (id === 'closeTab') close(true); },
  });
  offEvents.push(() => dialog.remove());
  const onMouseDown = (e) => {
    if (!dialog.isTop() || menuOpen()) return;
    if (box.contains(e.target) || anchor?.contains?.(e.target)) return;
    close(true);
  };
  document.addEventListener('mousedown', onMouseDown, true);
  offEvents.push(() => document.removeEventListener('mousedown', onMouseDown, true));
  offEvents.push(bus.on('host', () => close(false)));

  // Live state: terminal lifecycle, Agent pushes and renames all flow through
  // these events. Repaint from the providers' current rows; the query and the
  // selected tab id survive, and gone tabs simply disappear.
  const repaint = () => { if (!closed) paint(); };
  for (const ev of ['terminals-changed', 'terminal-title', 'agents-changed', 'workspace']) {
    offEvents.push(bus.on(ev, repaint));
  }

  document.getElementById('overlays').append(box);
  anchor?.setAttribute('aria-expanded', 'true');
  const boxRect = box.getBoundingClientRect();
  box.style.left = Math.max(4, Math.min(r.left, innerWidth - boxRect.width - 6)) + 'px';
  box.style.top = Math.max(4, Math.min(r.bottom + 4, innerHeight - boxRect.height - 6)) + 'px';
  open = { close, box, input };
  paint();
  if (!closed) input.focus();
  return box;
}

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
  const box = h('div.tbs', { 'data-native-overlay': true, role: 'dialog', 'aria-label': '搜索标签' },
    h('div.tbs-head', icon('search'), input, status),
    ul);

  let query = '';
  let sel = -1;            // index into the currently rendered items
  let items = [];          // filtered rows in render order
  let closed = false;
  const offEvents = [];

  const options = () => [...ul.querySelectorAll('li[role="option"]')];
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
    const result = filterTabRows(fresh, query);
    items = result.items;
    ul.textContent = '';
    if (!fresh.length) {
      // Every tab went away (the last one was closed): nothing to list.
      close(true);
      return;
    }
    if (!items.length) {
      sel = -1;
      ul.append(h('li.tbs-none', { role: 'presentation' }, '没有匹配的标签'));
      input.removeAttribute('aria-activedescendant');
      // A live refresh removed the focused result. Keep the keyboard in the
      // overlay so the query can be edited or Escape can dismiss it.
      if (restoreRowFocus) input.focus({ preventScroll: true });
    } else {
      items.forEach((entry, i) => {
        const { row, pos } = entry;
        const name = `${row.tag ? `${row.title} · ${row.tag}` : row.title}，标签 ${i + 1}`;
        const li = h('li', {
          role: 'option', id: 'tbs-opt-' + i, tabindex: '-1',
          'aria-selected': i === sel ? 'true' : 'false',
          dataset: { tab: row.id },
          'aria-label': row.words ? `${name}，${row.words}${row.active ? '，当前' : ''}` : `${name}${row.active ? '，当前' : ''}`,
          onmousemove: (e) => { if (sel !== i && e.target.closest('button') === null) setSel(i, false); },
          onclick: (e) => { if (!e.target.closest('button.tbs-close')) choose(row); },
        },
          h('span.tbs-logo', row.logo || null),
          h('span.tbs-name', highlight(row.title, pos), row.tag ? h('span.tbs-tag', ' · ' + row.tag) : null),
          row.words ? h('span.tbs-words', row.words) : null,
          row.active ? h('span.tbs-cur', '当前') : null,
          h('button.tbs-close', {
            type: 'button', tabindex: '-1', 'aria-label': `关闭标签 ${name}`, title: '关闭标签（Delete）',
            onclick: (e) => { e.stopPropagation(); row.onDelete(); },
          }, icon('x')));
        ul.append(li);
      });
      // Follow the same logical tab across the rebuild; otherwise the first
      // row. A query change resets sel before paint() is called.
      const kept = prevSelId !== null ? items.findIndex((it) => it.row.id === prevSelId) : -1;
      sel = kept >= 0 ? kept : 0;
      mark(restoreRowFocus);
    }
    status.textContent = query ? (items.length ? `${items.length} 个匹配` : '没有匹配的标签') : `${fresh.length} 个标签`;
  }
  function focusWasRowFocusId() {
    if (!focusWasRow()) return null;
    return document.activeElement?.closest?.('li[role="option"]')?.dataset?.tab || null;
  }
  function mark(restoreRowFocusId = null) {
    const opts = options();
    opts.forEach((li, i) => li.setAttribute('aria-selected', i === sel ? 'true' : 'false'));
    if (sel < 0) {
      input.removeAttribute('aria-activedescendant');
      return;
    }
    input.setAttribute('aria-activedescendant', 'tbs-opt-' + sel);
    opts[sel]?.scrollIntoView({ block: 'nearest' });
    // Rebuilds replace the focused row node: put the keyboard back on the
    // same logical tab (or the new selection when that tab is gone).
    if (restoreRowFocusId) {
      const target = opts.find((li) => li.dataset.tab === restoreRowFocusId) || opts[sel];
      target?.focus({ preventScroll: true });
    }
  }
  // moveFocus: arrow navigation from the input also moves real focus into the
  // list, where Delete/Backspace become the row close gesture.
  function setSel(i, moveFocus = true) {
    if (i < 0 || i >= items.length) return;
    sel = i;
    mark();
    if (moveFocus) options()[i]?.focus({ preventScroll: true });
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
    while (offEvents.length) offEvents.pop()();
    box.remove();
    anchor?.setAttribute('aria-expanded', 'false');
    if (restore) restoreFocus(prev, prevTarget);
  }
  // Typing while a row has the keyboard returns the characters to the input.
  // An IME-owned keydown only moves the focus: the native IME then composes
  // into the input. A plain character is inserted explicitly.
  function redirectTyping(e) {
    if (e.target === input || isImeOwned(e)) {
      if (e.target !== input) input.focus();
      return;
    }
    if (e.key.length === 1 && !e.ctrlKey && !e.metaKey && !e.altKey) {
      e.preventDefault();
      input.focus();
      input.value += e.key;
      input.setSelectionRange(input.value.length, input.value.length);
      query = input.value.trim();
      paint({ resetSel: true });
    } else if (e.target !== input) input.focus();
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
  ul.addEventListener('focusin', (e) => {
    const li = e.target.closest?.('li[role="option"]');
    if (!li) return;
    const i = options().indexOf(li);
    if (i >= 0 && i !== sel) { sel = i; mark(); }
  });
  box.addEventListener('keydown', (e) => {
    // The guard tracks the input's composition only; a row is not editable.
    if (e.target === input && ime.ownsKeyDown(e)) return;
    const inInput = e.target === input;
    if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      close(true);
    } else if (e.key === 'ArrowDown') {
      e.preventDefault();
      if (!items.length) return;
      setSel(Math.min((inInput ? -1 : sel) + 1, items.length - 1));
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      if (!items.length) return;
      if (!inInput && sel === 0) { sel = 0; mark(); input.focus(); return; }
      setSel(Math.max((inInput ? 0 : sel) - 1, 0));
    } else if (e.key === 'Home' && !inInput) {
      e.preventDefault();
      setSel(0);
    } else if (e.key === 'End' && !inInput) {
      e.preventDefault();
      setSel(items.length - 1);
    } else if (e.key === 'Enter') {
      e.preventDefault();
      e.stopPropagation();
      choose(items[sel]?.row);
    } else if ((e.key === 'Delete' || e.key === 'Backspace') && !inInput) {
      // The input owns these keys while it has focus: they only edit the
      // query and must never close a tab. On a focused row they keep the
      // context menu's delete gesture (ST-12).
      e.preventDefault();
      items[sel]?.row.onDelete();
    } else if (e.key === 'Tab') {
      e.preventDefault();
    } else {
      redirectTyping(e);
    }
  });
  // A press outside the overlay (including another strip control) closes it
  // and hands the keyboard back to the anchor, mirroring contextMenu.
  const onMouseDown = (e) => { if (!box.contains(e.target)) close(true); };
  document.addEventListener('mousedown', onMouseDown, true);
  offEvents.push(() => document.removeEventListener('mousedown', onMouseDown, true));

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
  input.focus();
  return box;
}

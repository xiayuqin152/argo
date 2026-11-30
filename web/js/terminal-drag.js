// Tab drag, sidebar row drag, unsplit, and dock controller (D70, ST-07, FT31-03),
// extracted from terminals.js.
import { h, bus } from './util.js';
import { activeHostID } from './host-client.js';
import { app, saveUiNow, ctxUi } from './state.js';
import { dragStarted } from './press.js';
import { pastSlop, dropIndex, edgeAt, splitEdgeAt, edgeBox, dockTree, rowDraggable, movePane, unsplitPanes, unsplitAll } from './tabdrag-model.js';
import { sessionDropHostMatches } from './session-drop-model.js';
import { trackPointer } from './pointer-drag.js';
import { toast } from './ui.js';
import { removeEven } from './split-model.js';

const NOT_SPLIT = '当前标签只有一个窗格';
const DOCK_WHY = '先切到要拆进去的标签，再右键这个标签';

export function createDragController({
  getTabsEl, cur, T, activeTab, tabPanes, tabOf, panes, paneKey, termKey,
  leafKeys, focusedPane, reorderTab, renderContext, activate, focusActive,
  stopBroadcast, reconcileBroadcast, applyBroadcast,
}) {
  // ---------- tab drag (D70, ST-07) ----------
  // Pointer events, not HTML5 drag and drop: no WebKit drag image, and press.js
  // keeps the pressed tab's node for the whole drag. Past DRAG_SLOP the tab
  // follows the pointer: over the strip it moves between the other tabs; over a
  // pane of the tab on screen it docks there as a split (the dragged tab's
  // panes join that tab). The order lives in the context's tabs, so it is
  // saved with the layout.
  let tabDragEndAt = -Infinity;
  // The click after a drag's pointerup belongs to the drag, not to the tab.
  const tabDragEnded = () => performance.now() - tabDragEndAt < 400;
  let dropMark = null; // the pane-half preview

  function startTabDrag(e, el, tab) {
    if (e.button !== 0 || e.target.closest('button, .tab-rename')) return;
    const tabsEl = getTabsEl();
    const x0 = e.clientX, y0 = e.clientY;
    let drag = null;
    // A press on a tab never selects text; WebKit would otherwise extend a
    // selection into the neighbouring tabs and the pane head while it drags.
    const noSelect = (ev) => ev.preventDefault();
    document.addEventListener('selectstart', noSelect);
    trackPointer(el, e, {
      move: (ev) => {
        if (!drag) {
          if (!pastSlop(x0, y0, ev.clientX, ev.clientY)) return;
          drag = { target: null };
          dragStarted();
          // The press before the slop may have started a text selection.
          getSelection()?.removeAllRanges();
          el.classList.add('tab-dragging');
          document.body.classList.add('tab-drag');
        }
        const strip = tabsEl.getBoundingClientRect();
        if (ev.clientX < strip.left + 24) tabsEl.scrollLeft -= 12;
        else if (ev.clientX > strip.right - 24) tabsEl.scrollLeft += 12;
        drag.target = tabDropTarget(tab, ev.clientX, ev.clientY);
        showTabDrop(drag.target);
      },
      end: (ev) => {
        document.removeEventListener('selectstart', noSelect);
        if (!drag) return;
        tabDragEndAt = performance.now();
        el.classList.remove('tab-dragging');
        document.body.classList.remove('tab-drag');
        showTabDrop(null);
        // Only a release drops; a cancel, a lost capture or a blur abandons it.
        if (ev?.type === 'pointerup' && drag.target) dropTab(tab, drag.target);
      },
    });
  }

  function tabDropTarget(tab, x, y) {
    const tabsEl = getTabsEl();
    const strip = tabsEl.getBoundingClientRect();
    if (y >= strip.top - 8 && y <= strip.bottom + 8) {
      const others = [...tabsEl.querySelectorAll('.tab')].filter((n) => n.dataset.tab !== tab.id);
      const i = dropIndex(others.map((n) => n.getBoundingClientRect()), x);
      return { kind: 'strip', beforeId: others[i]?.dataset.tab || null };
    }
    const into = activeTab();
    if (!into || into === tab) return null;
    for (const p of tabPanes(into)) {
      const r = p.el.getBoundingClientRect();
      if (x >= r.left && x < r.right && y >= r.top && y < r.bottom) {
        const edge = edgeAt(r, x, y);
        return { kind: 'pane', key: p.key, edge, box: edgeBox(r, edge) };
      }
    }
    return null;
  }

  function showTabDrop(target) {
    const tabsEl = getTabsEl();
    for (const n of tabsEl.querySelectorAll('.drop-before, .drop-after')) n.classList.remove('drop-before', 'drop-after');
    if (target?.kind === 'strip') {
      const before = target.beforeId && tabsEl.querySelector(`.tab[data-tab="${CSS.escape(target.beforeId)}"]`);
      if (before) before.classList.add('drop-before');
      else [...tabsEl.querySelectorAll('.tab:not(.tab-dragging)')].pop()?.classList.add('drop-after');
    }
    if (target?.kind !== 'pane') { dropMark?.remove(); dropMark = null; return; }
    dropMark ||= document.body.appendChild(h('div.pane-drop', { 'data-native-overlay': true, 'aria-hidden': 'true' }));
    const b = target.box;
    Object.assign(dropMark.style, { left: b.left + 'px', top: b.top + 'px', width: b.width + 'px', height: b.height + 'px' });
  }

  // Native history rows use the same strip markers and pane-half overlay as a
  // dragged tab. A center drop opens a tab; the outer band docks on splitEdgeAt's
  // edge. Only the host that owns the transcript can receive the drop.
  function sessionDropTarget(hostID, x, y) {
    const tabsEl = getTabsEl();
    if (!tabsEl || !sessionDropHostMatches(hostID, activeHostID())) return null;
    const strip = tabsEl.getBoundingClientRect();
    if (x >= strip.left && x <= strip.right && y >= strip.top - 8 && y <= strip.bottom + 8) {
      const tabs = [...tabsEl.querySelectorAll('.tab:not(.tab-dragging)')];
      const i = dropIndex(tabs.map((n) => n.getBoundingClientRect()), x);
      return { kind: 'strip', beforeId: tabs[i]?.dataset.tab || null, context: cur() || '' };
    }
    const into = activeTab();
    for (const p of tabPanes(into)) {
      if (!sessionDropHostMatches(hostID, activeHostID(), p.hostID || activeHostID())) continue;
      const r = p.el.getBoundingClientRect();
      if (x >= r.left && x < r.right && y >= r.top && y < r.bottom) {
        const edge = splitEdgeAt(r, x, y);
        return { kind: 'pane', tabId: into.id, key: p.key, nextTo: p.key, edge, box: edge ? edgeBox(r, edge) : r, context: p.ctx || cur() || '' };
      }
    }
    return null;
  }

  function showSessionDrop(target) {
    if (!getTabsEl()) { dropMark?.remove(); dropMark = null; return; }
    showTabDrop(target);
  }

  function dropTab(tab, target) {
    const c = T();
    if (!c?.tabs.includes(tab)) return;
    if (target.kind === 'strip') {
      const rest = c.tabs.filter((t) => t !== tab);
      const at = target.beforeId ? rest.findIndex((t) => t.id === target.beforeId) : -1;
      reorderTab(tab, at < 0 ? rest.length : at);
      noteDetachedBrowsers([tab.tree], c.tabs);
      saveUiNow();
      return;
    }
    const into = activeTab(), intoTree = into?.tree;
    const tree = into && into !== tab ? dockTree(into.tree, target.key, tab.tree, target.edge, paneKey) : null;
    if (!tree) return;
    stopBroadcast(tab, { message: '标签已并入另一个标签，广播已停止' });
    c.tabs.splice(c.tabs.indexOf(tab), 1);
    into.tree = tree;
    into.focus = tab.focus || leafKeys(tab.tree)[0];
    noteDetachedBrowsers([tab.tree, intoTree], c.tabs);
    saveUiNow();
    renderContext(cur());
    applyBroadcast(into);
    activate(into.id);
    focusActive();
    bus.emit('terminals-changed');
  }

  // ---------- sidebar row drag (FT31-03) ----------
  // A sidebar Agent/terminal row drags its terminal's pane, with the tab drag's
  // slop, previews and press.js guard: over a pane of the tab on screen it docks
  // on the nearest edge (its own tab included), over the strip it becomes a tab
  // at that place. Every live terminal of the context already sits in one of
  // its tabs, so the pane moves there and is never copied. A row of another
  // workspace or context is not draggable (rowDraggable); its click stays.
  let rowDragEndAt = -Infinity;
  // The click after a row drag's pointerup belongs to the drag (sidebar.js).
  const rowDragEnded = () => performance.now() - rowDragEndAt < 400;

  function startRowDrag(e, el, termId, { onDrag } = {}) {
    if (e.button !== 0 || e.target.closest('button, input, a')) return false;
    const key = termKey(termId);
    if (!rowDraggable({ rowWs: el.dataset.ws, ws: app.wsId, paneCtx: panes.get(key)?.ctx, ctx: cur() })) return false;
    const tabsEl = getTabsEl();
    const x0 = e.clientX, y0 = e.clientY;
    let drag = null;
    const noSelect = (ev) => ev.preventDefault();
    document.addEventListener('selectstart', noSelect);
    trackPointer(el, e, {
      move: (ev) => {
        if (!drag) {
          if (!pastSlop(x0, y0, ev.clientX, ev.clientY)) return;
          onDrag?.(); // the press's own feedback (N7) is undone before any drop target
          drag = { target: null };
          dragStarted();
          getSelection()?.removeAllRanges();
          el.classList.add('row-dragging');
          document.body.classList.add('tab-drag');
          // A pane alone in its tab moves that tab: show it as the dragged one.
          const from = tabOf(cur(), key);
          if (from?.tree.k) tabsEl.querySelector(`.tab[data-tab="${CSS.escape(from.id)}"]`)?.classList.add('tab-dragging');
        }
        drag.target = rowDropTarget(key, ev.clientX, ev.clientY);
        if (drag.target?.kind === 'strip') {
          const strip = tabsEl.getBoundingClientRect();
          if (ev.clientX < strip.left + 24) tabsEl.scrollLeft -= 12;
          else if (ev.clientX > strip.right - 24) tabsEl.scrollLeft += 12;
        }
        showTabDrop(drag.target);
      },
      end: (ev) => {
        document.removeEventListener('selectstart', noSelect);
        if (!drag) return;
        rowDragEndAt = performance.now();
        el.classList.remove('row-dragging');
        document.body.classList.remove('tab-drag');
        for (const n of tabsEl.querySelectorAll('.tab.tab-dragging')) n.classList.remove('tab-dragging');
        showTabDrop(null);
        if (ev?.type === 'pointerup' && drag.target) dropRow(key, drag.target);
      },
    });
    return true;
  }

  function rowDropTarget(key, x, y) {
    const tabsEl = getTabsEl();
    const strip = tabsEl.getBoundingClientRect();
    if (x >= strip.left && x <= strip.right && y >= strip.top - 8 && y <= strip.bottom + 8) {
      const from = tabOf(cur(), key);
      const others = [...tabsEl.querySelectorAll('.tab')].filter((n) => !(from?.tree.k && n.dataset.tab === from.id));
      const i = dropIndex(others.map((n) => n.getBoundingClientRect()), x);
      return { kind: 'strip', beforeId: others[i]?.dataset.tab || null };
    }
    const into = activeTab();
    for (const p of tabPanes(into)) {
      const r = p.el.getBoundingClientRect();
      if (x >= r.left && x < r.right && y >= r.top && y < r.bottom) {
        if (p.key === key) return null; // onto itself
        const edge = edgeAt(r, x, y);
        return { kind: 'pane', tabId: into.id, key: p.key, edge, box: edgeBox(r, edge) };
      }
    }
    return null;
  }

  function freshTabId(c, id, taken = []) {
    let n = id, i = 2;
    while (c.tabs.some((t) => t.id === n) || taken.includes(n)) n = `${id}-${i++}`;
    return n;
  }

  // The tab a pane gets when it leaves a split for one of its own; `made` holds
  // the ids of tabs built in the same move (not in c.tabs yet).
  const newPaneTab = (c, made = []) => (leaf) => {
    const tab = { id: freshTabId(c, 'tab-' + leaf.id, made), tree: leaf, focus: paneKey(leaf) };
    made.push(tab.id);
    return tab;
  };

  // Record the explicit independent choices only for browsers associated with
  // the source tab of a user-driven separation. This includes both the browser
  // moved out and one left behind; automatic migration never calls this helper.
  function noteDetachedBrowsers(beforeTrees, tabs) {
    const keys = new Set(beforeTrees.filter(Boolean).flatMap((tree) => leafKeys(tree).filter((key) => key.startsWith('browser:'))));
    for (const tab of tabs) {
      if (tab.tree?.k !== 'browser' || !keys.has(paneKey(tab.tree))) continue;
      const p = panes.get(paneKey(tab.tree));
      if (p) p.st.detached = true;
    }
  }

  // Puts a movePane / unsplitPanes tab list in the context and shows `show`
  // (a tab of that list). Tabs keep their objects: broadcast state, views and
  // callers hold them. `from` is the tab the panes left; it re-checks its
  // broadcast.
  function applyTabs(c, tabs, from, show, { reveal = true, ctx = cur() } = {}) {
    const active = c.active, focused = new Map(c.tabs.map((t) => [t.id, t.focus])), movedFocus = show.focus;
    const byId = new Map(c.tabs.map((t) => [t.id, t]));
    const next = tabs.map((t) => (byId.has(t.id) ? Object.assign(byId.get(t.id), { tree: t.tree, focus: t.focus }) : t));
    for (const t of c.tabs) if (!next.includes(t)) stopBroadcast(t, { message: '标签已并入另一个标签，广播已停止' });
    const tab = byId.get(show.id) || show;
    if (!reveal) {
      // A background catalog/reload migration must not move the keyboard. If the
      // old independent browser was active, its merged tab takes over visibility.
      for (const t of next) if (focused.has(t.id)) t.focus = focused.get(t.id);
      c.active = active === from?.id && !next.some((t) => t.id === from.id) ? show.id : active;
      if (active === from?.id) tab.focus = movedFocus;
    }
    c.tabs.splice(0, c.tabs.length, ...next);
    saveUiNow();
    renderContext(ctx);
    if (next.includes(from)) reconcileBroadcast(from);
    applyBroadcast(tab);
    if (reveal) { activate(tab.id); focusActive(); }
    bus.emit('terminals-changed');
    return tab;
  }

  // Restore one legacy borrowed-default browser into its terminal's real tree.
  // The structural guards deliberately exclude explicit detached layouts, custom
  // multi-pane tabs, other hosts/workspaces and panes already in that tree.
  function restoreBorrowedBrowser(key, terminalKey) {
    const p = panes.get(key), tp = panes.get(terminalKey);
    if (!p || !tp || p.kind !== 'browser' || tp.kind !== 'terminal' || p.st.detached === true) return false;
    const ctx = p.ctx;
    if (tp.ctx !== ctx || p.hostID !== activeHostID() || tp.hostID !== activeHostID() || p.ws !== app.wsId) return false;
    const c = ctxUi(ctx), from = tabOf(ctx, key), into = tabOf(ctx, terminalKey);
    if (from?.tree?.k !== 'browser' || into?.tree?.k !== 'terminal' || from === into || leafKeys(into.tree).includes(key)) return false;
    const m = movePane(c.tabs, key, { kind: 'pane', tabId: into.id, key: terminalKey, edge: 'right' }, { keyOf: paneKey, remove: removeEven, newTab: null });
    if (!m) return false;
    const prev = document.activeElement;
    applyTabs(c, m.tabs, from, m.tab, { reveal: false, ctx });
    if (prev && prev !== document.activeElement && document.contains(prev)) prev.focus();
    return true;
  }

  function dropRow(key, target) {
    const c = T();
    const from = tabOf(cur(), key);
    const m = c && movePane(c.tabs, key, target, { keyOf: paneKey, remove: removeEven, newTab: newPaneTab(c) });
    if (!m) return false;
    noteDetachedBrowsers([from.tree], m.tabs);
    applyTabs(c, m.tabs, from, m.tab);
    return true;
  }

  // ---------- 取消拆分 ----------
  // A pane leaves its split for a tab of its own right after the tab it was in
  // (tabdrag-model unsplitPanes, the sidebar row drag to the strip): only the
  // layout changes, so the shell, the page or the Agent session keeps running
  // and the other panes close up (removeEven). Putting a pane back is the tab
  // drag onto a pane, or the tab menu's 「拆分到当前标签…」 (dockTabInto).
  const canUnsplit = (tab = activeTab()) => !!tab && !!cur() && leafKeys(tab.tree).length > 1;

  function unsplitPane(key) {
    const p = panes.get(key), ctx = cur();
    const c = p && p.ctx === ctx ? T() : null;
    const home = c && tabOf(ctx, key);
    if (!home) return false;
    if (leafKeys(home.tree).length < 2) { toast(NOT_SPLIT); return false; }
    const r = unsplitPanes(c.tabs, home.id, [key], { keyOf: paneKey, remove: removeEven, newTab: newPaneTab(c) });
    if (!r) return false;
    noteDetachedBrowsers([home.tree], r.tabs);
    applyTabs(c, r.tabs, home, r.moved[0]);
    return true;
  }

  function unsplitAllIn(tab) {
    const c = T();
    if (!c || !tab || !c.tabs.includes(tab)) return false;
    const keys = leafKeys(tab.tree);
    if (keys.length < 2) { toast(NOT_SPLIT); return false; }
    const r = unsplitAll(c.tabs, tab.id, { keyOf: paneKey, remove: removeEven, newTab: newPaneTab(c, []) });
    if (!r) return false;
    // The tab on screen stays the one that holds the pane the user was on.
    const focus = focusedPane()?.key || tab.focus;
    const src = r.tabs.find((t) => t.id === tab.id);
    noteDetachedBrowsers([tab.tree], r.tabs);
    applyTabs(c, r.tabs, tab, [src, ...r.moved].find((t) => leafKeys(t.tree).includes(focus)) || src);
    return true;
  }

  // The pane the commands and the layout menu act on: the focused one when it
  // is on screen, else the tab's.
  function layoutFocus() {
    const tab = activeTab();
    if (!tab) return null;
    const shown = leafKeys(tab.tree);
    const key = focusedPane()?.key;
    return shown.includes(key) ? key : tab.focus && shown.includes(tab.focus) ? tab.focus : shown[0] || null;
  }

  const unsplitFocused = () => { const key = layoutFocus(); return key ? unsplitPane(key) : false; };
  const unsplitAllFocused = () => unsplitAllIn(activeTab());

  // 拆分到当前标签右侧 / 下方: the tab `tab` joins the tab on screen next to
  // its focused pane, as dragging it onto that pane's edge does.
  function dockTabInto(tab, edge) {
    const into = activeTab();
    if (!into || into === tab) return false;
    const keys = leafKeys(into.tree), focus = layoutFocus();
    dropTab(tab, { kind: 'pane', key: keys.includes(focus) ? focus : keys.includes(into.focus) ? into.focus : keys[0], edge });
    return true;
  }

  const dockItems = (tab) => {
    const own = tab === activeTab();
    return [['拆分到当前标签右侧', 'splitH', 'right'], ['拆分到当前标签下方', 'splitV', 'bottom']].map(([label, ic, edge]) => ({
      label, icon: ic, disabled: own,
      title: own ? DOCK_WHY : '把这个标签的窗格并进当前标签，放在它聚焦窗格的' + (edge === 'right' ? '右侧' : '下方'),
      onClick: () => dockTabInto(tab, edge),
    }));
  };

  // The layout menu's and the tab menu's entries; `tab` and the pane are the
  // ones the menu stands for.
  const unsplitItems = (tab, key) => {
    const split = canUnsplit(tab);
    return [
      { label: '取消拆分', icon: 'restore', disabled: !split, title: split ? '把这个窗格移到紧挨着的新标签；终端、网页和 Agent 会话都不中断' : NOT_SPLIT, onClick: () => unsplitPane(key) },
      { label: '全部取消拆分', icon: 'restore', disabled: !split, title: split ? '这个标签的每个窗格各自成为一个标签，按从左到右、从上到下的顺序' : NOT_SPLIT, onClick: () => unsplitAllIn(tab) },
    ];
  };

  return {
    tabDragEnded, startTabDrag, showTabDrop,
    sessionDropTarget, showSessionDrop, dropTab,
    rowDragEnded, startRowDrag, freshTabId, newPaneTab,
    noteDetachedBrowsers, applyTabs, restoreBorrowedBrowser,
    canUnsplit, unsplitPane, unsplitAllIn, layoutFocus,
    unsplitFocused, unsplitAllFocused, dockTabInto, dockItems, unsplitItems,
  };
}

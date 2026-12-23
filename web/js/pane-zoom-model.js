// Pane zoom (临时放大): one pane of a split tab fills the whole tab until the
// user restores it. It is a view state of the tab, not a layout edit: the
// split tree, its ratios and the saved UI state are never touched, and no
// pane is rebuilt (the others are only hidden), so every terminal keeps its
// screen and its stream.

// The zoom a tab has when it starts: the pane and the panes shown with it. A
// pane that joins the tab afterwards would stay invisible until the user found
// the bar, so it ends the zoom; a hidden pane that closes does not.
export const startZoom = (key, leaves) => ({ key, leaves: [...leaves] });

// The zoom that still applies to the panes now on screen, else null.
export function liveZoom(zoom, leaves) {
  if (!zoom || leaves.length < 2 || !leaves.includes(zoom.key)) return null;
  return leaves.every((k) => zoom.leaves.includes(k)) ? zoom : null;
}

export const NOT_SPLIT = '当前标签只有一个窗格';

// The next zoom for 「放大/还原」 on `key`: a live zoom is restored, else the
// pane is zoomed when the tab shows more than one pane.
export function toggledZoom(zoom, key, leaves) {
  if (liveZoom(zoom, leaves)) return null;
  return leaves.length > 1 && leaves.includes(key) ? startZoom(key, leaves) : null;
}

export const paneZoomTitle = (zoomed) => (zoomed ? '还原窗格' : '放大窗格');
export const paneZoomHint = (zoomed) => (zoomed ? '还原窗格，恢复拆分布局' : '放大窗格占满整个标签（不改拆分布局）');

// Esc restores a zoom only where Esc has no other owner: a terminal's screen
// (the program inside reads Esc), text fields, editors, menus, dialogs and
// popovers keep it. `inside` says whether the key's target is in such a place.
export const escRestoresZoom = ({ key, zoomed, defaultPrevented, inside }) =>
  key === 'Escape' && !!zoomed && !defaultPrevented && !inside;
// Where Esc keeps its own meaning (Element.closest selector).
export const ESC_OWNERS = '.xterm, input, textarea, select, [contenteditable="true"], .cm-editor, #overlays, .floating-terminal, .floating-terminal-trigger, #overview, #settings, #activity-timeline, .usage-pop';

// The pane chrome a double-click zooms from: the pane head (terminal, Agent,
// browser with a tab strip), the file pane's bar and the browser's toolbar (the
// browser hides its head while it has a single tab).
export const ZOOM_HEADS = '.pane-head, .file-bar, .bw-bar';
// A double-click on a pane header zooms unless it hit something with its own
// meaning (a button, the pane's actions, a field).
export const HEAD_SKIP = 'button, a, input, textarea, select, label, [contenteditable="true"], [role="button"], .acts, .agent-chat-toggle, .chat-navigation-actions';

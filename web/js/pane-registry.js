// Pane type registry and terminal UI extension hooks shared between
// terminals.js and feature modules.
//
// A pane type creates panes from a tree leaf: def.create(leaf, ctx). Panes
// provide: kind, key, el, ctx, focus(), refit(), ensureOpen(), dispose(),
// label(), status(), logo(), update(); optionally attention() and unread()
// (agent state, v1.10). Optional def.addMenu {label, logo(), run()}
// adds an item to the ＋ menu.
export const PANE_TYPES = new Map();
export function registerPaneType(kind, def) { PANE_TYPES.set(kind, def); }

// Feature modules add buttons to a terminal pane's title bar: fn(pane) → Node | null.
export const paneActions = [];

// Notices shown in the visible part of an Agent pane's header (before 「改动」);
// paneActions sit in the hover-only action group.
export const paneChips = [];

// Optional headers above a tab's existing pane tree. Headers never own PTYs.
export const tabHeaders = [];

// Feature modules (v1.29 quick commands) add rows to the ＋ menu. A provider
// is called with {ws, ctx} before the menu opens and returns contextMenu
// items (or a promise of them); failures leave the terminal menu usable.
export const addMenuProviders = [];

// Feature modules see every text pasted into a terminal (⌘V and the menu's
// 「粘贴」) after it went in: fn(pane, text). FT59-07 (drop.js) offers to
// upload a pasted Mac path.
export const pasteWatchers = [];

// Feature modules (v1.29 quick commands) also register a synchronous snapshot
// for the menu's first frame. It returns their current rows, or null when that
// feature has never been read. Kept separate from addMenuProviders so the ＋
// menu does not need to import the feature module (which imports this one).
export const addMenuSnapshots = [];

// Feature modules extend terminal link detection here: a provider gets
// {text, pane, ctx} and returns [{text, start, end, activate, hover, leave,
// decorations?}] with character offsets into the logical (possibly wrapped)
// line. The terminal turns them into clickable ranges (underlined unless the
// link brings its own xterm decorations); offsets off the hovered row are
// ignored. v1.22 item 13 uses this for LogIDs.
export const linkProviders = [];
export function registerTerminalLinkProvider(fn) { linkProviders.push(fn); }

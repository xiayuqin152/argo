// Command registry, keyboard shortcuts and the Mac shell entry point
// `window.loom.command(id) → boolean` (true when the page handled it).
//
// Shortcut rules
// - "Mod" is Cmd on macOS and Ctrl elsewhere, so the same shortcuts work in a
//   plain browser.
// - On macOS, Cmd shortcuts are taken everywhere (terminal programs never see
//   Cmd anyway).
// - Elsewhere, while focus is inside a terminal, plain Ctrl+<key> always goes
//   to the terminal (Ctrl+C/D/L/R/P/W/S/B/J/... keep their shell meaning);
//   only Ctrl+Shift+<key> and Ctrl+Alt+<key> shortcuts are taken there. Use
//   Ctrl+Shift+P from a terminal to reach every command. Every plain Mod+<key>
//   shortcut therefore also answers to Ctrl+Alt+<key>, and that is the one
//   labels, tooltips and the palette show (keylabel.js).
// - Shared shortcuts are consumed while a dialog or palette is open. The top
//   surface owns them (the palette's closeTab closes only the palette), for
//   both page keys and native/bridge commands. Local keys and explicit
//   selections work as usual; their actions call run().
// - A key that also edits text (`textKey`: ⌘↑/⌘↓ move the caret to the
//   start/end, Ctrl+Shift+↑/↓ select to there) stays with a focused text
//   field. xterm's helper textarea is the terminal, not a text field.
// - Keys pressed inside the VS Code iframe never reach this page: VS Code's own
//   shortcuts win there, and the loom-bridge extension forwards Loom's
//   Ctrl+Cmd globals as bridge {type:"command"} messages (docs/api.md v1.5).
// - A handled shortcut is preventDefault()ed; anything else passes through, and
//   window.loom.command(id) returns false for ids the page did not handle so
//   the Mac shell keeps the native menu's default.
import { isMac } from './util.js';
import { dialogOpen, menuOpen, consumeDialogShortcut } from './ui.js';
import { keyName, withTerminalAlias, displaySpec } from './keylabel.js';
import { isImeOwned } from './ime.js';
import { codeKeyName as codeKey, parseSpec as parseKey } from './shortcuts-model.js';

const cmds = new Map();
// User shortcut overrides (feat/custom-shortcuts): id → spec string, or null
// for an explicitly cleared shortcut. Absent ids keep their registered
// defaults. setOverrides() rebuilds every command's effective `keys`, so the
// keydown path, the palette, tooltips and shortcutOf all read one source.
let overrides = new Map();
function buildKeys(id, defSpecs, takenSpecs = null) {
  let specs = [].concat(defSpecs || []);
  if (!isMac) {
    // During registration the table's already-built keys (aliases included)
    // are the collision set; a full rebuild passes the settled base specs.
    const taken = takenSpecs
      ? new Set(takenSpecs)
      : new Set([...cmds.values()].filter((c) => c.id !== id).flatMap((c) => c.keys.map((k) => k.spec)));
    specs = withTerminalAlias(specs, taken);
  }
  return specs.map(parseKey);
}
export function register(id, def) {
  const defSpecs = [].concat(def.key || []);
  // A command registered after setOverrides() (feature modules register on
  // first use) starts from the same override layer as the rest of the table.
  const o = overrides.get(id);
  const base = o === undefined ? defSpecs : o === null ? [] : [o];
  cmds.set(id, { id, ...def, defSpecs, baseSpecs: base, keys: buildKeys(id, base) });
}
// Replace the whole override layer (a normalized Map from shortcuts-model.js).
// Rebuilds effective keys for every command, non-Mac terminal aliases included.
export function setOverrides(next) {
  overrides = next instanceof Map ? next : new Map();
  // First settle every command's base (pre-alias) specs, then expand aliases
  // against the complete table so a two-command override pair cannot collide.
  const baseOf = new Map();
  for (const c of cmds.values()) {
    const o = overrides.get(c.id);
    const base = o === undefined ? c.defSpecs : o === null ? [] : [o];
    c.baseSpecs = base;
    baseOf.set(c.id, base);
  }
  for (const c of cmds.values()) {
    const taken = [...baseOf.entries()].filter(([id]) => id !== c.id).flatMap(([, specs]) => specs);
    c.keys = buildKeys(c.id, c.baseSpecs, taken);
  }
}
// The raw default specs every command registered with, for the settings page
// and conflict planning (shortcuts-model.js).
export const defaultSpecOf = (id) => [...(cmds.get(id)?.defSpecs || [])];
// The label shown for a command: a combo that also works while a terminal has focus.
export const displayKeyOf = (c) => (c?.keys.length ? keyLabel(displaySpec(c.keys.map((k) => k.spec), isMac)) : '');
export const all = () => [...cmds.values()];
export const get = (id) => cmds.get(id);

// Called with the id after a command ran from any entry (palette, key, menu,
// shell, button): IA-06 clears its 「新」 mark there.
const ran = [];
export const onCommandRun = (fn) => { ran.push(fn); };
// The command a run() is currently executing for. Only the page's own keydown
// is "key": a menu/palette/button run must not inherit the browser's ⇧⌘R
// focus rule (reviewAgent uses this to decide whether the key is its hard
// reload or the review command).
let runningSource = 'programmatic';
export const commandSource = () => runningSource;
function invoke(id, source, args) {
  const c = cmds.get(id);
  if (!c) return false;
  if (c.enabled && !c.enabled()) return false;
  const prev = runningSource;
  runningSource = source;
  try {
    const r = c.run(...args);
    if (r && typeof r.catch === 'function') r.catch((e) => console.warn(id, e));
    if (r === false) return false;
    for (const fn of ran) { try { fn(id); } catch (e) { console.warn('onCommandRun', e); } }
    return true;
  } catch (e) { console.warn(id, e); return false; }
  finally { runningSource = prev; }
}
export function run(id, ...args) { return invoke(id, 'programmatic', args); }
// A source-tagged entry point for the page keydown and the Mac shell command
// path; run() itself stays the programmatic entry (palette, buttons, bridge).
export function runFrom(id, source, ...args) { return invoke(id, source, args); }
// Shortcut entry points that bypass onKeyDown. True while a dialog is open so
// the Mac shell does not fall back to its default (⌘W would close the window).
export const runShortcut = (id, source = 'command', event) => (consumeDialogShortcut(id, event) || runFrom(id, source));

// On non-Mac, "Mod+Ctrl" (Ctrl+Cmd on Mac) becomes Ctrl+Alt.
function matches(k, e, eventKey = codeKey(e.code || '')) {
  if (eventKey !== k.key) return false;
  if (isMac) return e.metaKey === k.mod && e.ctrlKey === k.ctrl && e.shiftKey === k.shift && e.altKey === k.alt;
  const wantAlt = k.alt || (k.mod && k.ctrl);
  return e.ctrlKey === (k.mod || k.ctrl) && !e.metaKey && e.shiftKey === k.shift && e.altKey === wantAlt;
}
export function keyLabel(spec) {
  const k = parseKey(spec);
  if (isMac) return (k.ctrl ? '⌃' : '') + (k.alt ? '⌥' : '') + (k.shift ? '⇧' : '') + (k.mod ? '⌘' : '') + keyName(k.key);
  const mods = [];
  if (k.mod || k.ctrl) mods.push('Ctrl');
  if (k.alt || (k.mod && k.ctrl)) mods.push('Alt');
  if (k.shift) mods.push('Shift');
  return [...mods, keyName(k.key)].join('+');
}
export const shortcutOf = (id) => displayKeyOf(cmds.get(id));

export function registerFloatingTerminalCommands(view, focused) {
  register('floatingTerminal', { title: '切换浮动终端', category: '终端', icon: 'terminal', key: 'Mod+Shift+J',
    keywords: '浮层 悬浮 跨工作区 收起 展开 floating terminal', why: '先聚焦一个现有终端',
    enabled: () => !!view.state || focused()?.kind === 'terminal', run: () => view.toggle(focused()) });
  register('floatFocusedTerminal', { title: '将当前终端放入浮层', category: '终端', icon: 'terminal',
    keywords: '浮动 悬浮 跨工作区 floating terminal', why: '先聚焦一个现有终端',
    enabled: () => focused()?.kind === 'terminal', run: () => view.open(focused()) });
  register('returnFloatingTerminal', { title: '关闭浮层并放回终端', category: '终端', icon: 'restore',
    keywords: '浮动 floating restore', why: '当前没有浮动终端', enabled: () => !!view.state, run: () => view.close() });
  register('showFloatingTerminal', { title: '聚焦浮动终端', category: '终端', icon: 'terminal',
    keywords: '浮层 展开 floating', why: '当前没有浮动终端', enabled: () => !!view.state, run: () => view.show() });
}

const TEXT_FIELD = 'input, textarea, select, [contenteditable]:not([contenteditable="false"])';
// Settings installs its capture listener after installKeys(). Since both listen
// on window, stopPropagation() there cannot stop this earlier listener from
// running the old binding. Suspend only page-key dispatch during capture;
// programmatic, palette and native-menu command entry points keep their contract.
// After a capture, only the recorded key's own repeats stay guarded until keyup.
let capturingShortcut = false;
let captureRepeatCode = null;
export function setShortcutCapture(active, repeatCode = null) {
  capturingShortcut = !!active;
  captureRepeatCode = active ? repeatCode : null;
}
function onKeyDown(e) {
  const captureOwned = capturingShortcut && (!captureRepeatCode || (e.repeat && e.code === captureRepeatCode));
  if (isImeOwned(e) || captureOwned) return;
  if (!(e.metaKey || e.ctrlKey || e.altKey)) return;
  // CodeMirror handles editing and navigation in its own keymap. Keep app
  // shortcuts (open, close, switch tabs, sidebars) outside that set.
  const overlayOpen = dialogOpen() || menuOpen();
  if (e.target.closest?.('.cm-editor') && !overlayOpen) {
    const mod = isMac ? e.metaKey && !e.ctrlKey : e.ctrlKey && !e.metaKey;
    if (mod && !e.altKey && (e.shiftKey ? ['KeyO', 'KeyF'] : ['KeyT', 'KeyS', 'KeyL', 'KeyF', 'KeyH', 'KeyD']).includes(e.code)) return;
    if (e.ctrlKey && !e.metaKey && (e.code === 'KeyG' || isMac && e.code === 'Minus')) return;
    if (!isMac && e.altKey && (e.code === 'ArrowLeft' || e.code === 'ArrowRight')) return;
  }
  const eventKey = codeKey(e.code || '');
  if (!eventKey) return;
  const inTerminal = !!e.target.closest?.('.xterm');
  const inText = !inTerminal && !!e.target.closest?.(TEXT_FIELD);
  for (const c of cmds.values()) {
    for (const k of c.keys) {
      if (!matches(k, e, eventKey)) continue;
      if (!isMac && inTerminal && !(e.shiftKey || e.altKey)) return; // leave plain Ctrl+X to the shell
      if (c.textKey && inText) continue;
      if (!overlayOpen && c.enabled && !c.enabled()) continue;
      e.preventDefault();
      e.stopPropagation();
      runShortcut(c.id, 'key', e);
      return;
    }
  }
}

// `entries`: more native entry points on window.loom (e.g. browser(event) for the Mac shell, v1.8)
export function installKeys(entries = {}, paneCommand) {
  window.addEventListener('keydown', onKeyDown, true);
  // The Mac shell injects `window.loom.shell` before page scripts (D49); keep
  // it when this replaces window.loom, or every capability check would turn
  // into a false "old shell".
  const shell = window.loom && typeof window.loom === 'object' ? window.loom.shell : null;
  window.loom = Object.freeze({
    ...(shell ? { shell } : {}),
    ...entries,
    command: (id, source) => typeof id === 'string' &&
      (consumeDialogShortcut(id) || paneCommand?.(id, source) || runFrom(id, source || 'command')),
    commands: () => [...cmds.keys()],
  });
}

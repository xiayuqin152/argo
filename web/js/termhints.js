// EX1-08 link hints (kitty hints, WezTerm QuickSelect): ⌘⇧U labels the links
// the focused terminal shows right now with a/s/d/f…; the letter does what a
// plain click on that link does, ⇧+letter copies it, Esc leaves.
//
// - The links are the ones the hover already recognises (URL, OSC 8, file:
//   line, LogID, MR, PSM, commit), read from the visible rows only
//   (TerminalPane.visibleLinks); termhints-model.js picks and labels them.
// - Labels are xterm decorations on markers, so they stay on their text while
//   output keeps coming and the screen scrolls. A resize (reflow) or a switch
//   to the other screen buffer ends the hints.
// - While shown, the keyboard belongs to a small bar in the pane, not to the
//   xterm: no key reaches the shell, and an input method cannot compose there.
import { bus, h } from './util.js';
import { dialogOpen, menuOpen } from './ui.js';
import { writeClipboard } from './clipboard.js';
import { focusRef, stillFocused } from './state.js';
import { pickHints, hintKey } from './termhints-model.js';

let env = null;
let session = null; // the hints on screen: {pane, term, hints, typed, bar, typedEl, offs}
let opening = null; // {pane} while its links are being read
let listenersBound = false;

const centerOccluded = () => typeof document !== 'undefined' && (
  !!document.getElementById?.('main')?.classList?.contains?.('settings-active')
  || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden)
);

const paneReady = (pane) => !!pane?.term && !pane.released && !pane.chat?.active
  && (pane.floating || !centerOccluded())
  && (typeof pane.isOnScreen !== 'function' || pane.isOnScreen())
  && pane.el?.isConnected !== false;

export function installTermHints(e) {
  env = e;
  if (!listenersBound && typeof bus?.on === 'function') {
    listenersBound = true;
    for (const ev of ['host', 'workspace', 'context', 'settings-visibility', 'overview-visibility']) {
      bus.on(ev, () => closeTermHints());
    }
    bus.on('floating-terminal', (st) => {
      if (session && (session.wasFloating || session.pane?.floating || !paneReady(session.pane)) && (!st || st.collapsed || st.id !== session.pane.id)) {
        closeTermHints(session.pane);
      }
    });
    bus.on('pane-zoom', () => {
      if (session && !paneReady(session.pane)) closeTermHints(session.pane);
    });
  }
  e.register('terminalHints', {
    title: '链接提示：用键盘打开终端里的链接', icon: 'link', category: '终端', key: 'Mod+Shift+U',
    keywords: 'hint hints 链接 快速选择 quick select 打开 复制 键盘 url 文件 logid',
    enabled: () => paneReady(e.focusedPane()),
    run: () => toggleTermHints(e.focusedPane()),
  });
}

export function toggleTermHints(pane) {
  if (!pane?.term) return false;
  if (session?.pane === pane) { closeTermHints(pane, true); return true; }
  if (!paneReady(pane) || dialogOpen() || menuOpen()) return false;
  void openTermHints(pane);
  return true;
}

export async function openTermHints(pane) {
  closeTermHints();
  if (!paneReady(pane) || dialogOpen() || menuOpen()) return false;
  pane.ensureOpen?.();
  const term = pane.term;
  if (!term) return false;
  const focus = focusRef();
  const token = { pane };
  opening = token;
  // A full scrollback drops lines from the top while the path/commit checks
  // run; the cursor line's marker says by how much every row moved.
  const buffer = term.buffer.active;
  const cols = term.cols;
  const anchor = term.registerMarker(0);
  const from = anchor?.line;
  const { links, view } = await pane.visibleLinks();
  const moved = anchor && !anchor.isDisposed ? anchor.line - from : null;
  anchor?.dispose();
  if (opening !== token) return false; // closed or replaced meanwhile
  opening = null;
  if (!stillFocused(focus) || !paneReady(pane) || dialogOpen() || menuOpen()) return false;
  if (pane.term !== term || term.buffer.active !== buffer || term.cols !== cols || moved === null || !view) {
    env.toast('终端画面变了，链接提示没有打开', 'warn');
    return false;
  }
  const picked = pickHints(links, view);
  if (!picked.length) { env.toast('可见区域里没有可打开的链接'); return false; }
  const buf = term.buffer.active;
  const hints = [];
  for (const p of picked) {
    const row = p.at.y - 1 + moved;
    if (row < 0) continue; // dropped off the top meanwhile
    const marker = term.registerMarker(row - (buf.baseY + buf.cursorY));
    if (!marker) continue;
    const width = p.label.length;
    const deco = term.registerDecoration({ marker, x: Math.min(p.at.x - 1, term.cols - width), width, layer: 'top' });
    if (!deco) { marker.dispose(); continue; }
    const item = { ...p, marker, deco, el: null };
    deco.onRender((el) => { item.el = el; paint(item); });
    hints.push(item);
  }
  if (!hints.length) { env.toast('可见区域里没有可打开的链接'); return false; }

  const typedEl = h('span.th-typed');
  const bar = h('div.term-hints', { tabindex: '-1', role: 'group', 'aria-label': `链接提示：${hints.length} 个链接，按字母打开，⇧+字母复制，Esc 退出` },
    h('span.th-keys', `${hints.length} 个链接 · 字母打开 · ⇧+字母复制 · Esc 退出`), typedEl);
  session = { pane, term, hints, typed: '', bar, typedEl, offs: [], wasFloating: !!pane.floating };
  const s = session;
  bar.addEventListener('keydown', (e) => onKey(s, e));
  bar.addEventListener('focusout', (e) => { if (!bar.contains(e.relatedTarget)) closeTermHints(pane); });
  s.offs.push(term.onResize(() => closeTermHints(pane, true)), term.buffer.onBufferChange(() => closeTermHints(pane, true)));
  pane.el.append(bar);
  bar.focus();
  if (typeof document !== 'undefined' && document.activeElement && document.activeElement !== bar && !bar.contains?.(document.activeElement)) {
    closeTermHints(pane, false);
    return false;
  }
  return true;
}

// pane: only that pane's hints (null: any). restore: the keyboard goes back
// to the terminal (Esc, an action, the screen changing under the labels).
export function closeTermHints(pane = null, restore = false) {
  if (opening && (!pane || opening.pane === pane)) opening = null;
  if (!session || (pane && session.pane !== pane)) return;
  const s = session;
  session = null;
  for (const x of s.hints) {
    try { x.deco.dispose(); } catch { /* terminal disposed */ }
    try { x.marker.dispose(); } catch { /* terminal disposed */ }
  }
  for (const off of s.offs) off.dispose();
  s.bar.remove();
  if (restore && s.pane.term === s.term && paneReady(s.pane) && !dialogOpen() && !menuOpen()) s.pane.focus();
}

function paint(item) {
  const el = item.el;
  if (!el) return;
  el.classList.add('xterm-decoration', 'term-hint');
  el.classList.toggle('dim', !!session?.typed && !item.label.startsWith(session.typed));
  el.textContent = item.label;
  el.title = item.link.copy || item.link.text || '';
  el.dataset.hint = item.label;
}

function onKey(s, e) {
  if (session !== s) return;
  const usable = s.hints.filter((x) => !x.marker.isDisposed);
  const r = hintKey(e, usable, s.typed);
  if (r.type === 'pass') { closeTermHints(s.pane, true); return; } // no page shortcut took it: the key keeps its default
  e.preventDefault();
  e.stopPropagation();
  if (r.type === 'exit' || !usable.length) { closeTermHints(s.pane, true); return; } // nothing left to pick: the lines were cleared
  if (r.type === 'ignore') return;
  if (r.type === 'typed') {
    s.typed = r.typed;
    s.typedEl.textContent = s.typed;
    for (const x of s.hints) paint(x);
    return;
  }
  const at = clickPoint(r.hint, s.pane);
  closeTermHints(s.pane, true);
  if (r.copy) void copyLink(r.hint.link.copy);
  else r.hint.link.press(at);
}

// The click the letter stands for: a plain primary click at the label, so
// the link's menu opens where the link is.
function clickPoint(item, pane) {
  const r = (item.el?.isConnected ? item.el : pane.host).getBoundingClientRect();
  return {
    clientX: r.left, clientY: r.bottom, button: 0,
    altKey: false, ctrlKey: false, metaKey: false, shiftKey: false,
    preventDefault() {}, stopPropagation() {},
  };
}

async function copyLink(text) {
  try {
    await (typeof writeClipboard === 'function' ? writeClipboard(text) : navigator.clipboard.writeText(text));
    env.toast('已复制 ' + (text.length > 60 ? text.slice(0, 59) + '…' : text));
  } catch { env.toast('复制失败：浏览器不允许访问剪贴板', 'err'); }
}

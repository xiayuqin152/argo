// 「引用给 Agent」 for terminal output (U158): select part of an Agent's
// answer, then the pane menu, ⇧⌘L or the ⌘K command puts it into that
// Agent's composer as one reference chip (the AG-05 chips). The chip folds a
// long quote; the message carries the full plain text with where it came
// from: the Agent and the turn it answered (or when it was quoted). The
// chip's 「改发给」 moves it to another Agent. Web selections (B-05) use the
// same chips through browser.js.
import { cliLabel } from './util.js';
import { apiFor } from './api.js';
import { app, focusRef, stillFocused } from './state.js';
import { activeHostID } from './host-client.js';
import { navigationIntent } from './navigation.js';
import { toast, toastError } from './ui.js';
import { register, shortcutOf } from './commands.js';
import { focusedPane, paneOf, terminalMenuExtras } from './terminals.js';
import { addQuote, codeReferenceTarget } from './code-context.js';
import { logicalLines, locateTurns, normalizeUserTurns, turnReadSource, sameTurnSource, turnReadQuery, turnResponseMatches } from './agentrail-model.js';
import { terminalQuote, turnOf, pathQuote } from './quote-model.js';
import { pathMenuExtras } from './path-menu.js';
import { readRange, lines } from './file-read.js';
import { peekWindow } from './path-menu-model.js';
import { chooseQuoteTarget } from './quote-to.js';

const sourceName = (p) => {
  const label = p.label();
  if (!p.agent) return `终端「${label}」`;
  const cli = cliLabel(p.agent.profile);
  return label && label !== cli ? `${cli}「${label}」` : cli;
};

// The user turn the selected output belongs to: the rail's native prompts
// located in this buffer, the last one at or above the selection. When the
// rail has not loaded yet, read the same light /user-turns sidecar instead of
// the full Agent detail (which carries team members and history images).
async function turnFor(p, term, buffer, row) {
  if (buffer.type !== 'normal') return null; // a full-screen program: no prompt rows to anchor to
  let turns = p.rail?.turnsLoaded ? p.rail.turns : null;
  if (!turns) {
    const src = turnReadSource(p);
    if (!src) return null;
    const hostID = p.hostID || activeHostID();
    const terminal = p.id;
    let reply;
    try {
      reply = await apiFor(hostID).terminalUserTurns(terminal, turnReadQuery(src));
    } catch { return null; }
    if (p.released || p.term !== term || term.buffer?.active !== buffer
      || p.id !== terminal || (p.hostID || activeHostID()) !== hostID
      || !sameTurnSource(turnReadSource(p), src)) return null;
    const d = reply?.data ?? reply;
    if (!d || d.waiting || !Array.isArray(d.userTurns) || !turnResponseMatches(src, d)) return null;
    turns = normalizeUserTurns(d.userTurns);
  }
  if (!turns.length) return null;
  const rows = locateTurns(turns, logicalLines(buffer), { cursorRow: buffer.baseY + buffer.cursorY });
  return turnOf(turns, rows, row);
}

export async function quoteSelection(p) {
  const term = p?.term;
  if (!term?.hasSelection()) { toast('先在终端里选中一段输出', 'warn'); return false; }
  const range = term.getSelectionPosition();
  if (!range) { toast('先在终端里选中一段输出', 'warn'); return false; }
  const buffer = term.buffer.active;
  // Read the text before any await: the selection may change meanwhile.
  // xterm's own selection text already joins the rows it wrapped and skips
  // the continuation cell of a wide character and the empty cell a wide
  // character left at a row end (measured in e2e-input, U158).
  const raw = term.getSelection();
  const focus = focusRef();
  const intent = navigationIntent();
  const ctx = app.ui.ctx;
  const target = p.agent && p.info.alive !== false ? p : codeReferenceTarget();
  if (!target) { toast('当前上下文没有可见的 Agent；先打开一个 Agent 再引用', 'warn'); return false; }
  if ((target.hostID && target.hostID !== focus.hostID) || (target.ws && target.ws !== focus.wsID)) {
    toast('引用要放进当前主机和工作区可见的 Agent 输入框', 'warn');
    return false;
  }
  const agent = sourceName(p);
  const turn = (p.agent || p.info?.unmanaged?.engine) ? await turnFor(p, term, buffer, Math.min(range.start.y, range.end.y)) : null;
  if (!intent() || !stillFocused(focus) || app.ui.ctx !== ctx || p.released || p.term !== term || target.released || target.info?.alive === false || !target.agent || paneOf(target.id, focus.hostID) !== target) {
    return false;
  }
  const r = terminalQuote(raw, { agent, turn });
  if (r.error) { toast(r.error, 'warn'); return false; }
  return addQuote(target.id, r.quote);
}

const focusedTerminal = () => {
  const p = focusedPane();
  if (typeof document !== 'undefined' && (
    !!document.getElementById?.('main')?.classList?.contains?.('settings-active')
    || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden)
  ) && !(p?.floating && document.activeElement?.closest?.('.floating-terminal'))) return null;
  return p?.kind === 'terminal' ? p : null;
};

// FT42-02: the same key and command quote from whatever holds the keyboard.
// A module whose pane can quote (browser.js: the page's selection) adds
// {active() → bool, run()}; the first active one takes it, else the terminal.
export const quoteRoutes = [];

register('quoteSelection', {
  restoreFocus: true,
  title: '引用给 Agent（选中的终端输出或网页文字）', category: 'Agent', icon: 'send', key: 'Mod+Shift+L',
  enabled: () => quoteRoutes.some((r) => r.active()) || !!focusedTerminal()?.term?.hasSelection(),
  run: () => {
    const route = quoteRoutes.find((r) => r.active());
    if (route) return route.run() !== false;
    const p = focusedTerminal(); if (!p?.term?.hasSelection()) return false; void quoteSelection(p); return true;
  },
});
terminalMenuExtras.push((p, selection) => (selection ? { label: '引用给 Agent', icon: 'send', key: shortcutOf('quoteSelection'), onClick: () => quoteSelection(p) } : null));

// FT131-01: 「引用给 Agent…」 on a path:line link (its menu and its code peek):
// the path with the peek's lines (no line numbers), from the Agent whose
// reply named it; that Agent is the default target, any other one of the
// workspace can be picked. Only the composer gets it.
const PEEK_BYTES = 1 << 20; // the peek's own bound
export async function quotePath(file) {
  const focus = focusRef();
  const intent = navigationIntent();
  if ((file?.hostID && file.hostID !== focus.hostID) || (file?.ws && file.ws !== focus.wsID)) {
    toast('引用要放进当前主机和工作区可见的 Agent 输入框', 'warn');
    return false;
  }
  const current = () => intent() && stillFocused(focus);
  let w;
  try {
    const r = await readRange(file, PEEK_BYTES);
    if (!current()) return false;
    if (r.binary) { toast('二进制文件不能引用', 'warn'); return false; }
    w = peekWindow(lines(r), file.line, r.complete);
  } catch (e) {
    if (!current()) return false;
    toastError('读取文件失败：', e);
    return false;
  }
  if (!current()) return false;
  if (w.problem) { toast(w.problem, 'warn'); return false; }
  const src = file.terminal ? paneOf(file.terminal, focus.hostID) : null;
  const q = pathQuote({ path: file.path, line: file.line, lines: w.lines, agent: src?.agent ? sourceName(src) : '' });
  if (q.error) { toast(q.error, 'warn'); return false; }
  return chooseQuoteTarget(q.quote, { ctx: file.ctx || app.ui.ctx, prefer: src?.agent ? src.id : '' }).length > 0;
}
pathMenuExtras.push((file) => (file.line ? { label: '引用给 Agent…', icon: 'send', title: '路径和这几行代码作为引用放进 Agent 的输入框；不会自动发送', onClick: () => quotePath(file) } : null));

// Shift+Enter in an Agent terminal (TM-02). xterm sends a bare CR for
// Shift+Enter, which Agent CLIs take as "submit". Agent panes send the CLI's
// newline sequence instead; plain shells keep xterm's CR.
//
// ESC CR (Meta+Enter, what Option+Enter already sends) was measured against
// the real CLIs (term_tm report, newline_probe.py: "alpha" ESC CR "beta" CR
// reaches the model as "alpha\nbeta"): Claude Code 2.1.289, Codex
// 0.163.0-alpha.5. Gemini CLI 0.59 by source: its key parser maps ESC CR to
// alt+enter, which is bound to input.newline. Other CLIs: no evidence, unchanged.
//
// No DOM access here, so the rules run under `node --test`.
import { isImeOwned } from './ime.js';

export const ESC_CR = '\x1b\r';
// CSI-u encoding for Ctrl+Enter (codepoint 13, modifier 5 = 1 + 4 ctrl).
// xterm.js otherwise sends a bare CR for Ctrl+Enter, which prevents Claude Code's
// "ctrl+enter to send now" (chat:sendNow) and Codex's Ctrl+Enter bindings from working.
export const CTRL_ENTER = '\x1b[13;5u';

// agent: the managed agent ({engine, profile}); unmanaged: a manually started
// CLI ({engine, name}). Returns the bytes for Shift+Enter, or null.
export function agentNewline(agent, unmanaged) {
  const engine = agent?.engine || unmanaged?.engine || '';
  if (engine === 'claude' || engine === 'codex') return ESC_CR;
  // Gemini is engine "other": known by its profile/display name (util.js LABELS)
  const gemini = (n) => n === 'gemini' || n === 'Gemini CLI';
  if (gemini(agent?.profile) || gemini(unmanaged?.name)) return ESC_CR;
  return null;
}

// Returns the CSI-u sequence for Ctrl+Enter in Agent CLIs that understand it
// (Claude Code `chat:sendNow`, Codex), or null for plain shells.
export function agentCtrlEnter(agent, unmanaged) {
  const engine = agent?.engine || unmanaged?.engine || '';
  if (engine === 'claude' || engine === 'codex') return CTRL_ENTER;
  return null;
}

// true for a bare Shift+Enter key event (keydown or keypress) that the
// terminal must not hand to xterm. IME-owned events are never taken.
export const isShiftEnter = (e) => !!e && e.key === 'Enter' && e.shiftKey && !e.altKey && !e.ctrlKey && !e.metaKey && !isImeOwned(e);

// true for a bare Ctrl+Enter key event (keydown or keypress). IME-owned events
// are never taken.
export const isCtrlEnter = (e) => !!e && e.key === 'Enter' && e.ctrlKey && !e.shiftKey && !e.altKey && !e.metaKey && !isImeOwned(e);

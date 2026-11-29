// FT91-01 in terminals: a zoned ISO time gets a hover hint in the user's zone,
// with no underline and no pointer (a log screen is full of them) and the
// screen text untouched.
import { registerTerminalLinkProvider } from './terminals.js';
import { hintedTimes, timeHint } from './time-hints.js';

registerTerminalLinkProvider(({ text, pane }) => hintedTimes(text).map((t) => ({
  text: t.text, start: t.start, end: t.end,
  decorations: { underline: false, pointerCursor: false },
  hover: () => { pane.host.title = timeHint(t); },
  leave: () => { pane.host.title = ''; },
})));

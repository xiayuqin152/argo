// MAC-04 / N11: what the top reconnect strip says. The Mac shell used to cover
// a loaded page with a full-window overlay while it reconnected; it now keeps
// the page readable and copyable and sends its status text here instead
// ({type:"shellStatus", text, busy, retry}). The strip uses the same sentence
// the overlay showed, and the same colours as the status bar's link item
// (reconnecting = warn, stopped = bad).

// The link item's own wording for "writes are refused until live" (api.js).
export const INPUT_HINT = '恢复前输入和操作不会发送';

// shellStrip returns null (no strip) or {kind, text, title, retry, immediate}.
// `unknown` is the native link state: while it is not live, writes are refused,
// and the strip says so.
export function shellStrip(shell, { unknown = false } = {}) {
  const raw = typeof shell?.text === 'string' ? shell.text.trim() : '';
  if (!raw) return null;
  const lines = raw.split('\n').map((s) => s.trim()).filter(Boolean);
  const retry = !!shell.retry;
  const text = unknown ? `${lines[0]} · ${INPUT_HINT}` : lines[0];
  return {
    kind: retry ? 'stopped' : 'busy',
    text,
    title: unknown ? `${lines.join('\n')}\n${INPUT_HINT}` : lines.join('\n'),
    retry,
    // A stopped link needs the user; a transient step waits like the pane
    // marker so a one-second reconnect does not flash a strip.
    immediate: retry,
  };
}

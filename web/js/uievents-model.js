// Which workspace a `loomd ui` event runs in (internal/uibus/EVENTS.md). Pure
// so the choice can be tested without a page.
//   {ws}      run there, switching first when it is not the current one
//   {ask}     several workspaces contain the path and none is current: the
//             user picks one (ids the page knows, in loomd's order)
//   {error}   the page does not know the workspace(s)
// An event without ws and candidates (notify) runs in the current workspace.
export function eventWorkspace(ev, current, known) {
  if (typeof ev.ws === 'string' && ev.ws) return known.includes(ev.ws) ? { ws: ev.ws } : { error: '页面里没有这个工作区' };
  if (!Array.isArray(ev.candidates) || !ev.candidates.length) return { ws: current };
  const c = ev.candidates.filter((id) => known.includes(id));
  if (!c.length) return { error: '页面里没有这些工作区' };
  if (c.includes(current)) return { ws: current };
  if (c.length === 1) return { ws: c[0] };
  return { ask: c };
}

// Whether running an event in ws first switches the window there (BG481-01).
// Only what acts on that workspace's screen does: file actions and
// preview, and terminal.new when it asks for focus. Otherwise terminal.new is
// made in ws in the background, so a background Agent starting a server does
// not pull the window away from what the user is typing in.
const SHOWN = new Set(['open', 'diff', 'editor.diff', 'changed', 'review.open', 'preview', 'terminal.split', 'terminal.focus', 'terminal.set-title']);
export function switchesWorkspace(ev, ws, current) {
  if (ws === current) return false;
  return SHOWN.has(ev.op) || (ev.op === 'terminal.new' && ev.focus === true);
}

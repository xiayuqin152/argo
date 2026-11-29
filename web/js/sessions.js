// Native session launch is shared by history, handoffs and daily review.
import { apiFor } from './api.js';
import { app, focusRef, stillFocused } from './state.js';
import { adoptTerminal, revealPane, openTerminal, placePaneTabBefore, codexContextDialog } from './terminals.js';
import { sessionDropPlacement } from './session-drop-model.js';
import { openSessionVault } from './session-vault.js';
import { openAgentHistory } from './agent-history.js';
import { beginNavigation } from './navigation.js';

export async function launchNativeSession(s, mode, ws = app.wsId, extra = {}) {
  const focus = { ...focusRef(), wsID: ws };
  const { profile, drop = null, intent = beginNavigation(), ...rest } = extra;
  // Equal scope values after a round trip must not revive an older launch.
  const current = () => intent() && stillFocused(focus);
  // A drop names the context it landed in; the server resolves the launch cwd
  // from it so the new tab and the CLI start in that context, not ws.Path.
  const body = { ws, engine: s.engine, ...(s.source ? { source: s.source } : {}), context: drop?.context || s.context, ...(profile ? { profile } : {}), ...rest };
  try {
    const hostApi = apiFor(focus.hostID);
    if (!current()) return 'stale';
    if (mode === 'resume' && s.engine === 'codex' && body.codexContext === undefined) {
      const check = await hostApi.resumeCheck(s.id, body);
      if (!current()) return 'stale';
      if (check.leader) {
        const picked = await codexContextDialog({ initial: check.codexContext, action: '恢复', title: '恢复 Codex LD', navigationIntent: intent });
        if (!picked || !current()) return 'stale';
        Object.assign(body, picked);
      }
    }
    const info = mode === 'resume' ? await hostApi.resumeSession(s.id, body) : await hostApi.forkSession(s.id, body);
    if (!current()) return 'stale';
    const pane = drop ? adoptTerminal(info, sessionDropPlacement(drop)) : adoptTerminal(info);
    if (pane && drop?.kind === 'strip') placePaneTabBefore(pane.key, drop.beforeId, drop.context);
    if (pane) revealPane(pane.key, { focus: true, intent });
    return 'done';
  } catch (e) {
    if (!current()) return 'stale';
    if (e.status === 409 && e.body?.terminal && await openTerminal(e.body.terminal, { hostID: focus.hostID, ws, intent })) return 'running';
    throw e;
  }
}

// History is the right sidebar's panel by default; the full page is its
// 「在整页中管理」 view (trash, batch cleanup) and stays reachable by command.
export function openSessions(options = {}) {
  return openAgentHistory(options);
}

export function openSessionsPage(options = {}) {
  return openSessionVault(options);
}

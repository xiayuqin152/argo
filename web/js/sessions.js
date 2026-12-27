// Native session launch is shared by history, handoffs and daily review.
import { bus } from './util.js';
import { apiFor } from './api.js';
import { app, focusRef, stillFocused } from './state.js';
import { adoptTerminal, revealPane, openTerminal, paneOf, placePaneTabBefore, codexContextDialog } from './terminals.js';
import { sessionDropPlacement } from './session-drop-model.js';
import { openSessionVault } from './session-vault.js';
import { openAgentHistory } from './agent-history.js';
import { beginNavigation, navigationIntent } from './navigation.js';

export async function launchNativeSession(s, mode, ws = app.wsId, extra = {}) {
  const focus = { ...focusRef(), wsID: ws };
  const { profile, drop = null, intent = beginNavigation(), ...rest } = extra;
  // Equal scope values after a round trip must not revive an older launch.
  const current = () => intent() && stillFocused(focus);
  // A drop names the context it landed in; the server resolves the launch cwd
  // from it so the new tab and the CLI start in that context, not ws.Path.
  const body = { ws, engine: s.engine, ...(s.source ? { source: s.source } : {}), context: drop?.context || s.context, ...(profile ? { profile } : {}), ...rest };
  const hostApi = apiFor(focus.hostID);
  try {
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
    if (e.status === 409 && e.body?.terminal) {
      const termId = e.body.terminal;
      let termWS = typeof e.body.terminalWS === 'string' && e.body.terminalWS ? e.body.terminalWS : '';
      let termCtx = null;
      let termInfo = null;
      let termLookupFailed = false;
      if (!termWS && typeof paneOf === 'function') {
        const existing = paneOf(termId, focus.hostID);
        if (existing?.ws) { termWS = existing.ws; termCtx = existing.ctx || null; }
      }
      if (!termWS && app.agentsByWs) {
        const byWs = typeof app.agentsByWs.bound === 'function' ? app.agentsByWs.bound(focus.hostID) : app.agentsByWs;
        if (typeof byWs?.entries === 'function') {
          for (const [wsKey, list] of byWs.entries()) {
            const hit = Array.isArray(list) ? list.find((a) => a?.terminal === termId) : null;
            if (hit) { termWS = hit.ws || wsKey; termCtx = hit.context || null; break; }
          }
        }
      }
      if (!termWS && typeof hostApi.terminal === 'function') {
        try { termInfo = await hostApi.terminal(termId); }
        catch { termLookupFailed = true; }
        if (!current()) return 'stale';
        if (termInfo?.id === termId && typeof termInfo.ws === 'string' && termInfo.ws) {
          termWS = termInfo.ws;
          termCtx = termInfo.context || null;
        }
      }
      if (termLookupFailed) throw e;
      if (termInfo && (termInfo.id !== termId || termInfo.alive !== true || (termInfo.hostID && termInfo.hostID !== focus.hostID))) {
        throw e;
      }
      if (!termWS || termWS === ws) {
        if (termInfo) {
          if (termInfo.ws !== ws) throw e;
          adoptTerminal({ ...termInfo, hostID: focus.hostID }, { placement: 'tab' });
        }
        if (await openTerminal(termId, { hostID: focus.hostID, ws, intent })) return 'running';
        if (!intent()) return 'stale';
        throw e;
      }
      // The session is already running in another workspace on this host:
      // switch there cleanly before opening its pane so openTerminal never
      // raises a cross-workspace mismatch toast.
      if (!Array.isArray(app.workspaces) || !app.workspaces.some((w) => w.id === termWS)) throw e;
      if (typeof bus === 'undefined' || typeof bus?.emit !== 'function') throw e;
      let settled = false;
      let resolveSwitch;
      const switched = new Promise((r) => { resolveSwitch = r; });
      const finishSwitch = (value) => {
        if (settled) return;
        settled = true;
        offWs?.();
        offHost?.();
        resolveSwitch(value);
      };
      let switchIntent = null;
      const onLeave = () => {
        if (switchIntent && (!switchIntent() || !stillFocused({ hostID: focus.hostID, wsID: termWS }))) {
          finishSwitch('stale');
        }
      };
      const offWs = typeof bus.on === 'function' ? bus.on('workspace', onLeave) : null;
      const offHost = typeof bus.on === 'function' ? bus.on('host', onLeave) : null;
      bus.emit('open-in-workspace', {
        hostID: focus.hostID,
        ws: termWS,
        ctx: termCtx,
        onCancel: ({ stale } = {}) => finishSwitch(stale ? 'stale' : 'failed'),
        then: async () => {
          try {
            if (switchIntent && !switchIntent()) { finishSwitch('stale'); return; }
            if (!stillFocused({ hostID: focus.hostID, wsID: termWS })) { finishSwitch('stale'); return; }
            const ok = await openTerminal(termId, {
              hostID: focus.hostID,
              ws: termWS,
              ...(switchIntent ? { intent: switchIntent } : {}),
            });
            if (ok) finishSwitch('running');
            else if (switchIntent && !switchIntent()) finishSwitch('stale');
            else finishSwitch('failed');
          } catch {
            finishSwitch('failed');
          }
        },
      });
      switchIntent = typeof navigationIntent === 'function' ? navigationIntent() : null;
      if (!settled && app.wsId !== termWS) {
        await Promise.resolve();
        if (!settled && !stillFocused({ hostID: focus.hostID, wsID: termWS })) {
          finishSwitch(intent() ? 'failed' : 'stale');
        }
      }
      const outcome = await switched;
      if (outcome === 'running') return 'running';
      if (outcome === 'stale') return 'stale';
      throw e;
    }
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

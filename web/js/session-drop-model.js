// Native session history drag/drop's DOM-free contract. The dragged payload
// stays identical to the Vault's original application/x-argo-session record.
export const SESSION_DRAG_TYPE = 'application/x-argo-session';

export function sessionDragEnabled(session, hoverNone = false) {
  return !!session && !session.empty && !hoverNone;
}

export function sessionDragPayload(session) {
  return JSON.stringify({ engine: session.engine, id: session.id, ...(session.source ? { source: session.source } : {}) });
}

// A remote panel may browse another host while the center stays on this one.
// Such a row never targets a pane of the host that does not own its transcript.
export function sessionDropHostMatches(sourceHost, activeHost, paneHost = activeHost) {
  return !!sourceHost && sourceHost === activeHost && sourceHost === paneHost;
}

// Center/strip drops open a tab in the target's context. Edge drops carry the
// target pane's full key (terminal or another pane kind) through the existing
// native-resume path. The context is what the server resolves the launch cwd
// from, so a drop never falls back to the workspace root.
export function sessionDropPlacement(target) {
  const context = target?.context || '';
  if (target?.kind === 'pane' && target.edge) return { nextTo: target.nextTo, placement: target.edge, context };
  return { placement: 'tab', context };
}

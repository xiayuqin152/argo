// FT137-02: the one name an Agent has everywhere. Same-titled Agents get the
// sidebar's suffix (name-tags.js, computed by sidebar.js for every workspace
// on each render); the multi-send menu and results, the answer title and the
// team view read it here by run instead of the bare title.
import { app } from './state.js';
import { cliLabel } from './util.js';
import { taggedName, unmanagedTitle } from './sidebar-model.js';
import { keyTerminal } from './manual-agents.js';

const byWs = new Map(); // workspace id → Map run → suffix

export const setRunTags = (wsId, tags) => { byWs.set(wsId, tags); };

function tagOf(run) {
  for (const tags of byWs.values()) { const t = tags.get(run); if (t) return t; }
  return '';
}
function cardOf(run) {
  if (app.agents.has(run)) return app.agents.get(run);
  for (const list of app.agentsByWs.values()) { const a = list.find((x) => x.run === run); if (a) return a; }
  return null;
}

// The sidebar row's words for run: title (or CLI), then its suffix if any.
// run may also be a hand-started CLI's key ('terminal:<id>', no run): its
// title is the sidebar's.
export function displayName(run) {
  const id = keyTerminal(run);
  if (id) return taggedName(unmanagedTitle(app.terms.get(id)), tagOf(run));
  const a = cardOf(run);
  return taggedName(a ? (a.title || cliLabel(a.profile) || 'Agent') : 'Agent', tagOf(run));
}

// Current-host Agents for the status bar's live region and the capacity
// item's overview landing target. No visible Agent counts or tooltip.
import { attention } from './agentstate.js';
import { unmanagedAgents } from './manual-agents.js';

// Both inputs are the selected host's existing caches. Changing workspace
// does not change this list; HostScopedMap selects another slot on host moves.
export function hostAgentSummary(byWs, terminals = [], now = Date.now()) {
  const rawCards = [...byWs.values()].flat();
  const manual = unmanagedAgents(terminals, rawCards);
  const manualTerms = manual.length ? new Set(manual.map((a) => a.terminal)) : null;
  const cards = manualTerms ? rawCards.filter((a) => !manualTerms.has(a?.terminal)) : rawCards;
  return { ...agentSummary(cards, manual, now), cards, manual };
}

// cards: managed Agent cards; manual: hand-started CLIs (manual-agents.js),
// with managed cards first when attention is tied.
export function agentSummary(cards = [], manual = [], now = Date.now()) {
  const list = cards || [];
  const hand = manual || [];
  const ranked = [
    ...list.map((a, i) => ({ rank: attention(a, now), order: i, key: a.run })),
    ...hand.map((a, i) => ({ rank: a.attention || attention(a, now), order: list.length + i, key: 'unmanaged:' + a.terminal })),
  ].sort((a, b) => b.rank - a.rank || a.order - b.order);
  return { top: ranked[0]?.key || null };
}

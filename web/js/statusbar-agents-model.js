// Current-host Agents for the status bar's live region and the capacity
// item's overview landing target. No visible Agent counts or tooltip.
import { attention } from './agentstate.js';
import { unmanagedAgents } from './manual-agents.js';

// Both inputs are the selected host's existing caches. Changing workspace
// does not change this list; HostScopedMap selects another slot on host moves.
export function hostAgentCards(byWs, terminals = []) {
  const rawCards = [...byWs.values()].flat();
  const manual = unmanagedAgents(terminals, rawCards);
  const manualTerms = manual.length ? new Set(manual.map((a) => a.terminal)) : null;
  const cards = manualTerms ? rawCards.filter((a) => !manualTerms.has(a?.terminal)) : rawCards;
  return { cards, manual };
}

export function hostAgentSummary(byWs, terminals = [], now = Date.now()) {
  const { cards, manual } = hostAgentCards(byWs, terminals);
  return { ...agentSummary(cards, manual, now), cards, manual };
}

// cards: managed Agent cards; manual: hand-started CLIs (manual-agents.js),
// with managed cards first when attention is tied.
export function agentSummary(cards = [], manual = [], now = Date.now()) {
  const list = cards || [];
  const hand = manual || [];
  let bestKey = null, bestRank = -Infinity;
  for (let i = 0; i < list.length; i++) {
    const a = list[i];
    const rank = attention(a, now);
    if (rank > bestRank) { bestRank = rank; bestKey = a.run; }
  }
  for (let i = 0; i < hand.length; i++) {
    const a = hand[i];
    const rank = a.attention || attention(a, now);
    if (rank > bestRank) { bestRank = rank; bestKey = 'unmanaged:' + a.terminal; }
  }
  return { top: bestKey };
}

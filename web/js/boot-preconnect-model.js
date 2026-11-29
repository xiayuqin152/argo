// N2: which terminals the first screen will show, read from the saved layout
// before any list arrives. The list still decides; a guess that is not in it
// is closed unused (main.js closeBootEarly).
import { terminalLeaves } from './revisit-model.js';

export function visibleTerminalIds(ui) {
  const c = ui?.contexts?.[ui?.ctx];
  const tab = Array.isArray(c?.tabs) ? c.tabs.find((t) => t?.id === c.active) : null;
  return [...new Set(terminalLeaves(tab?.tree))].filter((id) => typeof id === 'string' && id);
}

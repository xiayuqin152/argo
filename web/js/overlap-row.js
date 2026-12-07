// FT10-03: the 「同改 N」 chip on an Agent's navigation row and activity-list
// row, through the sidebar's Agent row extras (its label joins the row's
// name and the row's repaint key). Loaded from main.js, not from overlap.js:
// sidebar.js → agents.js → overlap.js would make this registration run while
// sidebar.js is still loading.
import { addAgentRowExtra } from './sidebar.js';
import { overlapChip } from './overlap.js';
import { overlapSummary } from './overlap-model.js';

addAgentRowExtra((a) => {
  if (!a?.run) return null;
  const s = overlapSummary(a);
  return s ? { node: overlapChip(a), label: s.label } : null;
}, { nav: true });

// WF-18: 「未推送 N」 on directory rows (task rows sum their repositories), from
// the unpushed count GET /api/git/status already returns. A reminder before
// opening an MR; there is no commit or push UI.
import { h } from './util.js';
import { app } from './state.js';
import { extendSidebar } from './sidebar.js';
import { unpushedBadge } from './git-status.js';

extendSidebar({
  badge: (ws, it) => {
    if (ws.id !== app.wsId) return null;
    const b = unpushedBadge(app.git, it);
    return b ? { label: b.label, el: h('span.count-pill.unpushed', { title: b.label, 'aria-hidden': 'true' }, b.text) } : null;
  },
});

import { activeClient } from './host-client.js';
// While an Agent operates the user's Mac or phone, its sidebar row and its
// terminal's pane head show a busy badge (PM-03), the same badge the browser
// shows for 「正在用浏览器」. It stays through a 30 s quiet period between
// commands, then goes away. One window-level socket on /api/mac/events.
import { h, icon, bus, soon } from './util.js';
import { app } from './state.js';
import { LiveSocket } from './api.js';
import { onCapsReady } from './caps.js';
import { addAgentRowExtra, refreshAgentExtras, renderSoon as renderSidebar } from './sidebar.js';
import { allPanes, paneOf, refreshPaneHead } from './terminals.js';
import { MacActivity, badgeText } from './macactivity-model.js';
import { noteMacControl, resetPhoneControl } from './control-activity.js';

const state = new MacActivity();
let sock = null;

function badge(run, b) {
  const { text, label } = badgeText(b);
  const name = app.agents.get(run)?.title || 'Agent';
  return h('span.mc-busy', { dataset: { run }, role: 'status', title: label, 'aria-label': `${name} ${label}` }, icon(b.phone ? 'phone' : 'agents'), text);
}

addAgentRowExtra((a) => {
  if (!a?.run) return null;
  const b = state.busy(a.run);
  if (!b) return null;
  return { node: Object.assign(badge(a.run, b), { tabIndex: -1 }), label: badgeText(b).label };
}, { nav: true });

// heads puts the badge into the head of each busy Agent's terminal pane and
// takes it away from the others.
function heads() {
  const want = new Map();
  for (const run of state.runs()) {
    const tp = paneOf(app.agents.get(run)?.terminal);
    if (tp) want.set(tp.key, { run, b: state.busy(run) });
  }
  for (const p of allPanes()) {
    if (p.kind !== 'terminal') continue;
    const head = p.el.querySelector('.pane-head');
    const have = head?.querySelector('.mc-busy');
    const w = want.get(p.key);
    if (!w) {
      if (have) {
        have.remove();
        if (typeof refreshPaneHead === 'function') refreshPaneHead(p.key);
      }
      continue;
    }
    const sig = `${w.run}:${w.b.mac}:${w.b.phone}`;
    if (have?.dataset.sig === sig) continue;
    have?.remove();
    const node = badge(w.run, w.b);
    node.dataset.sig = sig;
    if (head) {
      head.insertBefore(node, head.querySelector('.acts'));
      if (typeof refreshPaneHead === 'function') refreshPaneHead(p.key);
    }
  }
}

// A burst of start/done (a tap is ~100 ms) repaints once; a lingering badge
// repaints again when its hold runs out.
let expiry = 0;
const repaint = soon(() => {
  heads();
  renderSidebar();
  refreshAgentExtras();
  clearTimeout(expiry);
  const next = state.nextExpiry();
  if (next) expiry = setTimeout(repaint, Math.max(0, next - Date.now()) + 20);
});

function start() {
  if (sock) return;
  sock = new LiveSocket('/api/mac/events', { client: activeClient(),
    onText: (m) => { noteMacControl(m); if (state.apply(m)) repaint(); },
    // Every new socket resends what is still running; drop what the old one said.
    onState: (s) => { if (s !== 'open') { resetPhoneControl(); if (state.reset()) repaint(); } },
  });
}

if (typeof window !== 'undefined') {
  onCapsReady(start); // once boot has its first screen, not in the cold-start burst
  bus.on('agents', repaint);
  bus.on('terminals-changed', repaint);
  window.addEventListener('pagehide', () => { sock?.close(); sock = null; resetPhoneControl(); if (state.reset()) repaint(); });
  window.addEventListener('pageshow', (e) => { if (e.persisted) start(); });
}

export const _debug = { state };

bus.on('host', () => { sock?.close(); sock = null; resetPhoneControl(); state.reset(); start(); });

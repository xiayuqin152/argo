// UX-C02: the ⌘K switcher also finds Agents and plain terminals by name or cwd,
// grouped by workspace (the current one first) and showing each Agent's
// status. Pure: the rows come from the summaries and the all-workspace
// terminal list the sidebar already holds; nothing is requested per keystroke.
//
// Order inside a workspace is the sidebar's (sidebar-model.js agentRows:
// waiting, then error, then newest), Agents before plain terminals. `rank`
// re-orders one workspace's rows: main.js passes attentionRank (below) over
// OR-026's attentionQueue, so ⌘K and ⌃⌘J agree.
import { agentRows, agentPreview, latestTaskHint, EMPTY_PREVIEW } from './sidebar-model.js';
import { fuzzy } from './fuzzy.js';

const base = (p) => String(p || '').split('/').filter(Boolean).pop() || '';
const shellTitle = (t) => t.title || base(t.cwdNow || t.cwd) || '终端';

// → [{group, ws, kind: 'agent'|'terminal', terminal, run, title, pos, status, stateText, context, cwd, preview}]
export function switcherAgentRows({ q, workspaces = [], wsId = null, agentsByWs = new Map(), terminals = [], hostID = '', rank = (rows) => rows, limit = 40, now = Date.now() }) {
  const query = String(q || '').trim();
  if (!query) return [];
  const needle = query.toLocaleLowerCase();
  const match = (title, names) => {
    const m = fuzzy(query, title);
    if (m) return m.pos;
    return names.some((s) => s && String(s).toLocaleLowerCase().includes(needle)) ? [] : null;
  };
  const ordered = [...workspaces.filter((w) => w.id === wsId), ...workspaces.filter((w) => w.id !== wsId)];
  const byTerminal = new Map();
  for (const t of terminals) {
    if (t?.id && t.ws) byTerminal.set(`${t.ws}\0${t.hostID || ''}\0${t.id}`, t);
  }
  const hostFor = (ws) => ws.hostID || hostID || '';
  const trusted = (value, ws) => {
    if (hostID && ws.hostID && ws.hostID !== hostID) return false;
    const host = hostFor(ws);
    return host ? !value?.hostID || value.hostID === host : !value?.hostID;
  };
  const terminalFor = (r, ws) => {
    const host = hostFor(ws);
    return byTerminal.get(`${ws.id}\0${host}\0${r.terminalId}`) || (host ? byTerminal.get(`${ws.id}\0\0${r.terminalId}`) : null);
  };
  const agentCwd = (r, ws) => {
    if (!trusted(r.agent, ws)) return '';
    const t = terminalFor(r, ws);
    // 只用目标自己的可信目录；缺失或 host 冲突时不猜路径。
    return t?.cwdNow || t?.cwd || r.agent?.cwd || '';
  };
  const out = [];
  for (const ws of ordered) {
    const group = [];
    for (const r of agentRows(ws.id, agentsByWs.get(ws.id) || [], terminals)) {
      const cwd = agentCwd(r, ws);
      const term = terminalFor(r, ws) || terminals.find((t) => t && t.ws === ws.id && t.id === r.terminalId);
      // A same-id card or terminal belonging to another host is not this row's
      // evidence: its reply/ask/hint must not become a preview here.
      const rowTrusted = trusted(r.agent, ws) && (!term || trusted(term, ws));
      const pos = match(r.titleSource, [r.profile, r.engine, r.stateText, r.status, r.run, r.terminalId, cwd, latestTaskHint(r, rowTrusted)]);
      if (!pos) continue;
      const preview = agentPreview(r, { trusted: rowTrusted, now });
      group.push({ group: ws.name, ws: ws.id, kind: 'agent', terminal: r.terminalId, run: r.run, title: r.titleSource, pos, status: r.status, stateText: r.stateText, context: r.context, cwd, preview });
    }
    for (const t of terminals) {
      if (!t || t.ws !== ws.id || !t.alive || t.agent?.run || t.unmanaged?.engine) continue;
      const title = shellTitle(t);
      const cwd = trusted(t, ws) ? t.cwdNow || t.cwd || '' : '';
      const pos = match(title, [t.id, cwd]);
      if (pos) group.push({ group: ws.name, ws: ws.id, kind: 'terminal', terminal: t.id, run: '', title, pos, status: null, stateText: '', context: t.context || '', cwd, preview: EMPTY_PREVIEW });
    }
    out.push(...rank(group));
  }
  return out.slice(0, limit);
}

// Empty-query shortcuts to the terminals the user focused, across workspaces.
// Join the host-bound MRU to live metadata on each paint: a closed terminal,
// removed workspace or same-id record from another host cannot become a row.
export function recentTerminalRows({ recent = [], hostID, workspaces = [], agentsByWs = new Map(), terminals = [], current = null, now = Date.now() }) {
  const spaces = new Map(workspaces.filter((w) => !w.hostID || w.hostID === hostID).map((w) => [w.id, w]));
  const wanted = new Set(recent.filter((t) => t.hostID === hostID && t.id !== current).map((t) => t.id));
  const live = terminals.filter((t) => wanted.has(t?.id) && t.hostID === hostID && t.alive && spaces.has(t.ws));
  const byId = new Map(live.map((t) => [t.id, t]));
  const agents = new Map();
  for (const ws of new Set(live.map((t) => t.ws))) {
    const cards = (agentsByWs.get(ws) || []).filter((a) => (!a.hostID || a.hostID === hostID) && byId.get(a.terminal)?.ws === ws);
    for (const r of agentRows(ws, cards, live)) agents.set(r.terminalId, r);
  }
  const rows = [], seen = new Set();
  for (const entry of recent) {
    if (entry.hostID !== hostID || entry.id === current || seen.has(entry.id)) continue;
    const t = byId.get(entry.id);
    if (!t || t.ws !== entry.ws) continue;
    seen.add(t.id);
    const agent = agents.get(t.id);
    rows.push({ hostID, ws: t.ws, group: spaces.get(t.ws).name, terminal: t.id,
      context: t.context || agent?.context || '', kind: agent ? 'agent' : 'terminal',
      title: agent?.titleSource || shellTitle(t), pos: [], run: agent?.run || '',
      status: agent?.status || null, stateText: agent?.stateText || '',
      preview: agent ? agentPreview(agent, { trusted: true, now }) : EMPTY_PREVIEW });
    if (rows.length === 6) break;
  }
  return rows;
}

// OR-026 + UX-C02: the `rank` that gives ⌘K ⌃⌘J's order. `queue` is
// attentionQueue's list (the Agents that need the user, longest waiting
// first); those rows lead their group in that order, the others keep theirs.
export function attentionRank(queue) {
  const at = new Map((queue || []).map((a, i) => [a.run, i]));
  return (rows) => {
    const first = rows.filter((r) => r.run && at.has(r.run)).sort((a, b) => at.get(a.run) - at.get(b.run));
    return [...first, ...rows.filter((r) => !(r.run && at.has(r.run)))];
  };
}

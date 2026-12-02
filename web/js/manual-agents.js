// Unmanaged agent CLIs typed by hand in an ordinary terminal (loomd:
// terminal.unmanaged). Pure helpers shared by the pane, the status bar and the
// sidebar; no DOM and no imports, so the terminalID merge is directly testable.
//
// A managed card owns its terminal: the same terminal is never counted twice.
// Unmanaged entries have no run and no team. Their state comes from loomd's
// generic terminal signals (api.md v1.21) and is 'unknown' until one exists.

// A managed card whose CLI already exited into a released shell must never
// shadow a live unmanaged CLI later started inside that same PTY.
export function isSupersededByUnmanaged(card, term) {
  if (!card || !term || !term.alive || term.agent?.run || !term.unmanaged?.engine) return false;
  return card.released === true || Boolean(card.endReason) || card.exitCode != null;
}

export function unmanagedAgents(terminals, managedCards = [], ws = '') {
  const terminalById = new Map();
  for (const t of terminals?.values?.() || []) {
    if (t?.id) terminalById.set(t.id, t);
  }
  const managed = new Set();
  for (const a of managedCards || []) {
    if (a && a.terminal && !isSupersededByUnmanaged(a, terminalById.get(a.terminal))) {
      managed.add(a.terminal);
    }
  }
  const out = [];
  for (const t of terminalById.values()) {
    if (!t || !t.alive || t.agent || !t.unmanaged?.engine || managed.has(t.id)) continue;
    // Never carry another workspace's CLI into the current one while a
    // workspace switch is still loading its terminal list.
    if (ws && t.ws && t.ws !== ws) continue;
    const u = t.unmanaged;
    out.push({
      terminal: t.id,
      ws: t.ws || '',
      context: t.context || '',
      cwd: u.cwd || t.cwdNow || t.cwd || '',
      engine: u.engine,
      name: u.name || '',
      process: u.process || '',
      title: t.pinned && t.title ? t.title : u.title || t.title || '',
      session: u.session || null,
      usage: u.usage || null,
      state: u.state || 'unknown',
      stateText: u.stateText || '未托管，状态未知',
      stateAt: u.stateAt || '',
      attention: u.attention || 0,
      unread: u.unread,
      waitingIDs: u.waitingIDs,
      ask: u.ask || null,
      // loomd reads the same tool results as for a managed Agent: 「疑似原地打转」
      // and 「巡视」 (a hand-started CLI gets no other kind of stuck).
      stuck: u.stuck || null,
      patrol: u.patrol || null,
      terminalContinue: u.continue || null,
      backgroundCommands: u.backgroundCommands || 0,
      workflows: Array.isArray(u.workflows) ? u.workflows : null,
      members: Array.isArray(u.members) ? u.members : null,
    });
  }
  return out;
}

// The key a delivery target is picked and remembered by: a managed Agent's
// run, a hand-started CLI's terminal ('terminal:<id>', it has no run).
const TERMINAL_KEY = 'terminal:';
export const targetKey = (a) => a?.run || TERMINAL_KEY + a?.terminal;
// The terminal a hand-started CLI's key names; '' for a run.
export const keyTerminal = (key) => (typeof key === 'string' && key.startsWith(TERMINAL_KEY) ? key.slice(TERMINAL_KEY.length) : '');

// Every Agent a message can be delivered to in workspace ws: the managed cards
// and the hand-started CLIs as cards of the same shape, run '' and profile the
// CLI's name. The menus that pick Agents
// (multi-send, 让 Agent 解决, the reviewer) read this one list instead of each
// filtering app.agents; a manual entry is delivered to by its terminal.
export function deliverableAgents(terminals, managedCards = [], ws = '') {
  const managed = [...(managedCards || [])]; // may be an iterator: read it once
  const manual = unmanagedAgents(terminals, managed, ws).map((a) => ({ ...a, run: '', profile: a.name || a.engine }));
  const manualTerms = manual.length ? new Set(manual.map((a) => a.terminal)) : null;
  const activeManaged = manualTerms ? managed.filter((a) => !manualTerms.has(a?.terminal)) : managed;
  return [...activeManaged, ...manual];
}

// askText is a hand-started CLI's open question as one readable block: the
// question, its options, and where to answer (cli_more 缺口 3). Loom never
// answers for a CLI it did not launch. '' without a question.
export function askText(ask) {
  if (!ask || (!ask.text && !(ask.options || []).length)) return '';
  const what = ask.kind === 'permission' ? '权限请求' : '问题';
  const options = (ask.options || []).filter(Boolean);
  return [`${what}：${ask.text || '问题内容见终端'}`, options.length ? `选项：${options.join(' / ')}` : '', '在终端里回答'].filter(Boolean).join('\n');
}


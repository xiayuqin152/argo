// Pure helpers for quick commands (docs/api.md v1.30). No DOM access, so
// they run under `node --test`.
import { fuzzy } from './fuzzy.js';
import { directPayload } from './delivery-model.js';

// How many Project presets the terminal ＋ menu shows before 更多….
export const MENU_MAX = 4;

// Merge the two server lists for display. The current Project's own commands
// come first, then the global ones; the order inside each list is the user's
// explicit order.
export function mergeCommands(global, project) {
  return [
    ...(Array.isArray(project) ? project : []).map((it) => ({ ...it, scope: 'project' })),
    ...(Array.isArray(global) ? global : []).map((it) => ({ ...it, scope: 'global' })),
  ];
}

// Match one command against a query. The name is preferred; the shell line or
// CLI is matched only when the name does not. → {score, pos} | null.
export function matchCommand(item, q) {
  if (!q) return { score: 0, pos: [] };
  const byName = fuzzy(q, item.name || '');
  if (byName) return byName;
  const detail = item.kind === 'shell' ? item.command || '' : item.kind === 'message' ? item.text || '' : item.cli || '';
  return fuzzy(q, detail);
}

// Search results keep the merged input order; a non-empty query is ranked by
// score, equal scores by the last use (recent: Map id → time), then stable.
export function searchCommandMatches(items, q, recent = null) {
  const query = String(q || '').trim();
  if (!query) return items.map((item) => ({ item, m: { score: 0, pos: [] } }));
  const used = (it) => recent?.get(it.id) || 0;
  return items
    .map((item) => ({ item, m: matchCommand(item, query) }))
    .filter((x) => x.m)
    .map((x, i) => ({ ...x, i }))
    .sort((a, b) => b.m.score - a.m.score || used(b.item) - used(a.item) || a.i - b.i)
    .map(({ item, m }) => ({ item, m }));
}

export function searchCommands(items, q, recent = null) {
  const query = String(q || '').trim();
  if (!query) return items.slice();
  return searchCommandMatches(items, query, recent).map((x) => x.item);
}

// ---------- recently used (FT43-04) ----------
// Page storage keeps only id → last use time, newest first.
export const RECENT_KEY = 'loom.quickCommands.recent';
export const RECENT_MAX = 50;
export const RECENT_SHOWN = 3;

// The stored object as a Map; null for a value of another shape.
export function parseRecent(v) {
  if (!v || typeof v !== 'object' || Array.isArray(v)) return null;
  return new Map(Object.entries(v).filter(([id, at]) => id && Number.isFinite(at)).sort((a, b) => b[1] - a[1]));
}

export function recordUse(recent, id, at) {
  const next = new Map([[id, at], ...[...recent].filter(([k]) => k !== id)]);
  while (next.size > RECENT_MAX) next.delete([...next.keys()].at(-1));
  return next;
}

// The palette's rows: with no query, up to three recently used commands on
// top (still existing ones only), then every command in the user's order.
// → [{item, recent, pos?}]
export function paletteRows(items, q, recent = new Map()) {
  const query = String(q || '').trim();
  if (query) return searchCommandMatches(items, query, recent).map(({ item, m }) => ({ item, recent: false, pos: m.pos }));
  const byId = new Map(items.map((it) => [it.id, it]));
  const top = [...recent.keys()].filter((id) => byId.has(id)).slice(0, RECENT_SHOWN).map((id) => ({ item: byId.get(id), recent: true }));
  return [...top, ...items.map((item) => ({ item, recent: false }))];
}

// ---------- suggestions (FT32-04) ----------
// Commands the user keeps typing in this Project's terminals, from the shell
// integration's command blocks: run at least `min` times in the last `days`
// days with exit 0, not already a quick command. Block text is untrusted
// evidence (internal/ptyd/blocks.go): it only ever fills a form.
export const SUGGEST = { days: 7, min: 3, max: 5, few: 3 };

export function suggestCommands(blocks, { now = Date.now(), existing = [], days = SUGGEST.days, min = SUGGEST.min, max = SUGGEST.max } = {}) {
  const have = new Set(existing.filter((it) => it.kind === 'shell').map((it) => String(it.command || '').trim()));
  const since = now - days * 86400e3;
  const seen = new Map();
  for (const b of blocks) {
    const command = typeof b?.command === 'string' ? b.command.trim() : '';
    const at = Date.parse(b?.started || '');
    if (b?.state !== 'done' || b.exit !== 0 || !command || !(at >= since) || have.has(command)) continue;
    const s = seen.get(command) || { command, count: 0, last: 0, cwd: '', cwds: [] };
    s.count += 1;
    if (at >= s.last) { s.last = at; s.cwd = b.cwd || ''; }
    if (b.cwd && !s.cwds.includes(b.cwd)) s.cwds.push(b.cwd);
    seen.set(command, s);
  }
  return [...seen.values()].filter((s) => s.count >= min).sort((a, b) => b.count - a.count || b.last - a.last).slice(0, max);
}

// Suggestions show while the Project has fewer than three commands to start.
export const wantsSuggestions = (items) => launchCommands(items).length < SUGGEST.few;

// The new-command form's prefill for one suggestion. The name is the
// command cut at 40 code points. The directory (FT144-02): one directory
// outside every task worktree is kept; a command seen in several
// directories, or in a task worktree (which goes away with its task), runs
// in the current terminal's directory, and note says where it ran.
// taskRoots: the worktree directories of the workspace's tasks.
export function suggestionDraft(s, projectPath = '', { taskRoots = [] } = {}) {
  const chars = Array.from(s.command);
  const name = chars.length > 40 ? chars.slice(0, 40).join('') + '…' : s.command;
  const cwds = s.cwds?.length ? s.cwds : s.cwd ? [s.cwd] : [];
  const under = (p, root) => p === root || p.startsWith(root.replace(/\/+$/, '') + '/');
  const taskOf = (p) => taskRoots.find((r) => r && under(p, r)) || '';
  const inTask = cwds.some((p) => taskOf(p));
  let cwd = { kind: 'project' }, note = '';
  if (cwds.length > 1 || inTask) {
    cwd = { kind: 'current' };
    const names = [...new Set(cwds.map((p) => (taskOf(p) || p).replace(/\/+$/, '').split('/').pop()))];
    note = `这条命令在 ${names.length} 个目录里跑过：${names.slice(0, 3).join('、')}${names.length > 3 ? ' 等' : ''}`;
  } else if (cwds[0] && cwds[0] !== projectPath) cwd = { kind: 'path', path: cwds[0] };
  return { name, kind: 'shell', command: s.command, appendEnter: true, target: 'current', cwd, note };
}

// Where a command runs. projectPath is the Project default directory,
// terminalCwd the focused terminal's current directory. An empty result means
// the caller has nothing to use and must fail visibly.
export function resolveCwd(item, { projectPath = '', terminalCwd = '' } = {}) {
  const cwd = item?.cwd || { kind: 'project' };
  if (cwd.kind === 'current') return terminalCwd || '';
  if (cwd.kind === 'path') return cwd.path || '';
  return projectPath || '';
}

// A shell command aimed at the current terminal must ask first when that
// terminal runs an Agent TUI: the text would otherwise be interpreted by the
// Agent instead of the shell. Managed and manually started agent CLIs both
// count. target: {agent?: boolean, unmanagedEngine?: string}.
export function needsAgentConfirm(item, target) {
  if (!item || item.kind !== 'shell' || (item.target || 'current') !== 'current') return false;
  return !!(target && (target.agent || target.unmanagedEngine));
}

// The newest shell integration block is local and works with older ptyd.
export function runningCommand(blocks) {
  let latest = null;
  for (const [seq, rec] of blocks?.recs || []) {
    if (!latest || seq > latest.seq) latest = { seq, block: rec.b };
  }
  if (latest?.block?.state !== 'running') return null;
  return String(latest.block.command || '命令').replace(/\s+/g, ' ').trim().slice(0, 80) || '命令';
}

// What to type into a terminal for a shell command: the same paste rules and
// control-character cleaning as the existing delivery path. A shell takes the
// Enter in the same write. An Agent TUI gets the paste alone, always
// bracketed, and submit asks loomd to press Enter after the wait that CLI
// needs (ED-1: Gemini CLI turns an Enter that comes with the paste into a
// newline). → {data, submit}
export function shellInput(item, { agent = false, bracketedMode = false } = {}) {
  const enter = item?.appendEnter !== false;
  const data = directPayload(item?.command || '', { agent, bracketedMode, submit: enter && !agent });
  return { data, submit: agent && enter };
}

// A message (FT6-01) is sent to the Agent already running; the ＋ menu only
// starts things, so it lists the other two kinds.
// The button for a quick command loomd's guard refused (FT142-02); the text
// is loomd's own (blockedText, BG205-01). code "dialog": a dialog kept
// everything back; the run's queue may carry the command on, but only while
// the Agent works or waits on the user: the queue holds it then and delivers
// once the Agent is done, while for an idle or unknown state it would deliver
// now, into the dialog on screen. "dialog_enter": the paste is in the box,
// only its Enter is missing, so no second send. "guard": no dialog seen (the
// screen unreadable, the CLI off its input box). ctx: {run, state} of the
// target. → {action: 'queue'|'focus', label} | null
export function blockedNotice(code, { run = '', state = '' } = {}) {
  if (code === 'dialog' && run && (state === 'waiting' || state === 'working')) return { action: 'queue', label: '答完后自动发' };
  if (code === 'dialog' || code === 'dialog_enter' || code === 'guard') return { action: 'focus', label: '去处理' };
  return null;
}

// The toast text: which command, then loomd's reason as it is.
export function blockedText(item, message) {
  const one = String(item?.command || '').replace(/\s+/g, ' ').trim();
  return `常用命令「${one.length > 40 ? one.slice(0, 39) + '…' : one}」：${message}`;
}

export const isMessage = (item) => item?.kind === 'message';
export const launchCommands = (items) => items.filter((it) => !isMessage(it));

// The ＋ menu's visible slice and the rest behind 更多….
export function menuSlice(items, max = MENU_MAX) {
  return { visible: items.slice(0, Math.max(0, max)), more: items.slice(Math.max(0, max)) };
}

// A short second line for menus and lists.
export function commandDetail(item) {
  if (isMessage(item)) return String(item.text || '').replace(/\s+/g, ' ').trim();
  if (item.kind === 'agent') {
    const vars = recipeVarNames(item.prompt);
    return item.cli + (item.prompt ? ' · 带开场 prompt' : '') + (vars.length ? ' · 配方 ' + vars.map((n) => `{${n}}`).join(' ') : '');
  }
  return String(item.command || '').replace(/\s+/g, ' ').trim();
}

// recipeVarNames returns the distinct {var} names of an agent prompt, or []
// for a plain prompt. Inlined here so quickcommands-model stays dependency
// free (recipe-model's token grammar is the same regex).
const RECIPE_TOKEN = /\{([a-z]+)\}/g;
export function recipeVarNames(prompt) {
  const out = [];
  let m;
  RECIPE_TOKEN.lastIndex = 0;
  while ((m = RECIPE_TOKEN.exec(String(prompt || '')))) {
    if (!out.includes(m[1])) out.push(m[1]);
  }
  return out;
}

export const isRecipe = (item) => item?.kind === 'agent' && recipeVarNames(item.prompt).length > 0;

// First-screen boot snapshot (N1 step 1): the structure of the last workspace
// this page showed, kept so a later step can paint the first frame from it.
// Pure module (node --test). The rules that matter live here:
//   * only structure is stored: Projects, Workspaces, the workspace's terminal
//     list and Agent rows, and titles the user typed (`pinned`). Nothing that
//     says what is happening (Agent state, counts, usage, git, alive/exit) and
//     no text a program produced (terminal output, automatic titles: an OSC
//     title is the running command line and can carry `-p<password>`);
//   * every field is copied from a whitelist; unknown fields never pass;
//   * one record per host (`loom.boot.<hostID>`), at most 64 KiB serialized.
//     A record that does not fit is not written in part: the old one is
//     removed instead;
//   * a record of another version, host or workspace is discarded, never
//     migrated (U082);
//   * only data confirmed by a live read is written, coalesced into one write
//     per 2 s, pushed back while the user is typing, and flushed with the
//     layout on unload.
import { terminalLeaves } from './revisit-model.js';

export const BOOT_SNAPSHOT_VERSION = 1;
export const BOOT_SNAPSHOT_PREFIX = 'loom.boot.';
export const BOOT_SNAPSHOT_MAX = 64 << 10; // serialized length (UTF-16 code units, what localStorage counts)
export const BOOT_SNAPSHOT_DELAY_MS = 2000;
export const BOOT_SNAPSHOT_TYPING_MS = 500;
const MAX_TITLE = 256;

// The record's complete shape. A change here is a change of the stored
// format and must come with a new BOOT_SNAPSHOT_VERSION (a test pins both).
export const BOOT_SNAPSHOT_FIELDS = Object.freeze({
  record: ['v', 'hostID', 'wsId', 'savedAt', 'projects', 'workspaces', 'terminals', 'agents'],
  project: ['id', 'name', 'path', 'roots', 'hiddenTasks'],
  workspace: ['id', 'projectId', 'name', 'path', 'focus', 'roots', 'tasks'],
  root: ['path', 'name', 'repo', 'kind', 'worktree'],
  task: ['name', 'roots', 'retired'],
  terminal: ['id', 'context', 'cwd', 'pinned', 'title', 'agent', 'engine'],
  terminalAgent: ['run', 'profile', 'engine'],
  agent: ['run', 'terminal', 'context', 'profile', 'engine', 'created'],
});

export const bootSnapshotKey = (hostID) => (typeof hostID === 'string' && hostID ? BOOT_SNAPSHOT_PREFIX + hostID : null);

const str = (v) => (typeof v === 'string' ? v : '');
const strs = (v) => (Array.isArray(v) ? v.filter((x) => typeof x === 'string') : []);
const opt = (o, k, v) => { if (v) o[k] = v; return o; };
const isObj = (v) => !!v && typeof v === 'object' && !Array.isArray(v);

function root(r) {
  const o = { path: str(r.path), name: str(r.name), repo: str(r.repo), kind: str(r.kind) };
  return opt(o, 'worktree', str(r.worktree));
}
const roots = (list) => (Array.isArray(list) ? list.filter((r) => isObj(r) && typeof r.path === 'string' && r.path).map(root) : []);

function project(p) {
  return opt({ id: p.id, name: str(p.name), path: str(p.path), roots: roots(p.roots) }, 'hiddenTasks', strs(p.hiddenTasks).length ? strs(p.hiddenTasks) : null);
}
function workspace(w) {
  return {
    id: w.id, projectId: str(w.projectId), name: str(w.name), path: str(w.path), focus: strs(w.focus), roots: roots(w.roots),
    tasks: (Array.isArray(w.tasks) ? w.tasks : []).filter(isObj).map((t) => ({ name: str(t.name), roots: strs(t.roots), retired: t.retired === true })),
  };
}
function terminal(t) {
  const o = { id: t.id, context: str(t.context), cwd: str(t.cwd) };
  // Only a title the user typed; an automatic one comes from the program.
  if (t.pinned === true && typeof t.title === 'string' && t.title) { o.pinned = true; o.title = t.title.slice(0, MAX_TITLE); }
  if (isObj(t.agent) && typeof t.agent.run === 'string' && t.agent.run) o.agent = { run: t.agent.run, profile: str(t.agent.profile), engine: str(t.agent.engine) };
  // A hand-started CLI's engine name (its logo), never its title or process.
  if (isObj(t.unmanaged) && typeof t.unmanaged.engine === 'string' && t.unmanaged.engine) o.engine = t.unmanaged.engine;
  return o;
}
// The Agent card's title is the user's rename or, without one, the native
// session title / first prompt. The card does not say which, so no Agent
// title is stored.
function agent(a) {
  return opt({ run: a.run, terminal: str(a.terminal), context: str(a.context), profile: str(a.profile), engine: str(a.engine) }, 'created', str(a.created));
}
const ided = (list) => (Array.isArray(list) ? list.filter((x) => isObj(x) && typeof x.id === 'string' && x.id) : null);

// The serialized record, or null when the input is not usable or the record
// would exceed `max`. The caller removes the stored record on null.
export function makeBootSnapshot({ hostID, wsId, projects, workspaces, terminals, agents, savedAt }, { max = BOOT_SNAPSHOT_MAX } = {}) {
  if (!bootSnapshotKey(hostID) || typeof wsId !== 'string' || !wsId) return null;
  const ps = ided(projects), ws = ided(workspaces), ts = ided(terminals);
  if (!ps || !ws || !ts || !Array.isArray(agents) || !ws.some((w) => w.id === wsId)) return null;
  const record = {
    v: BOOT_SNAPSHOT_VERSION, hostID, wsId, savedAt: Number.isFinite(savedAt) ? savedAt : 0,
    projects: ps.map(project),
    workspaces: ws.map(workspace),
    terminals: ts.filter((t) => t.ws === undefined || t.ws === wsId).map(terminal),
    agents: agents.filter((a) => isObj(a) && typeof a.run === 'string' && a.run && (a.ws === undefined || a.ws === wsId)).map(agent),
  };
  const json = JSON.stringify(record);
  return json.length <= max ? json : null;
}

// The stored record if it is this version, this host and this workspace with
// the expected shape; null otherwise (the caller deletes it).
export function parseBootSnapshot(raw, { hostID, wsId } = {}) {
  let r;
  try { r = typeof raw === 'string' ? JSON.parse(raw) : null; } catch { return null; }
  if (!isObj(r) || r.v !== BOOT_SNAPSHOT_VERSION) return null;
  if (typeof r.hostID !== 'string' || !r.hostID || (hostID && r.hostID !== hostID)) return null;
  if (typeof r.wsId !== 'string' || !r.wsId || (wsId && r.wsId !== wsId)) return null;
  if (Object.keys(r).some((k) => !BOOT_SNAPSHOT_FIELDS.record.includes(k))) return null;
  for (const k of ['projects', 'workspaces', 'terminals', 'agents']) if (!Array.isArray(r[k]) || !r[k].every(isObj)) return null;
  if (!r.workspaces.some((w) => w.id === r.wsId)) return null;
  return r;
}

// Convert a parsed boot snapshot's terminal entries into live-shaped terminal
// descriptors for showPrefetched({ save: false }), only when every terminal
// leaf referenced by the saved layout `ui.contexts` is present in the snapshot.
export function bootSnapshotTerminals(snapshot, ui) {
  if (!snapshot || !Array.isArray(snapshot.terminals) || !snapshot.terminals.length || !snapshot.wsId) return null;
  const list = snapshot.terminals.filter((t) => isObj(t) && typeof t.id === 'string' && t.id);
  if (!list.length) return null;
  const ids = new Set(list.map((t) => t.id));
  for (const c of Object.values(ui?.contexts || {})) {
    for (const tab of Array.isArray(c?.tabs) ? c.tabs : []) {
      if (terminalLeaves(tab?.tree).some((id) => !ids.has(id))) return null;
    }
  }
  return list.map((t) => ({
    id: t.id,
    ws: snapshot.wsId,
    context: t.context || '',
    cwd: t.cwd || '',
    alive: true,
    ...(t.pinned === true && t.title ? { pinned: true, title: t.title } : {}),
    ...(t.agent ? { agent: { ...t.agent } } : {}),
    ...(t.engine && !t.agent ? { unmanaged: { engine: t.engine } } : {}),
  }));
}

// Lightweight structural signature of the Agent rows stored in a boot snapshot
// (the 6 whitelisted fields only). Streaming status/usage/unread/plan ticks
// produce the same signature, avoiding unnecessary 2 s timer wakeups and 64 KiB
// JSON.stringify churn in boot-snapshot.js.
export function agentStructureSig(list, wsId) {
  if (!Array.isArray(list) || !list.length) return '';
  let sig = '';
  for (let i = 0; i < list.length; i++) {
    const a = list[i];
    if (!isObj(a) || typeof a.run !== 'string' || !a.run) continue;
    if (a.ws !== undefined && a.ws !== wsId) continue;
    sig += `${a.run}\x1f${str(a.terminal)}\x1f${str(a.context)}\x1f${str(a.profile)}\x1f${str(a.engine)}\x1f${str(a.created)}\x1e`;
  }
  return sig;
}

// What may be written now: the page's data for workspace `wsId`, or null
// while a section has not been confirmed by a live read for that workspace
// (or the layout record is blocked, or the host is unknown). `confirmed`
// holds the workspace id each section was last confirmed for (`lists` is a
// boolean or host id; `terminals`/`agents` may be a workspace id or `{hostID, wsId}`).
export function confirmedSnapshotInput({ hostID, wsId, blocked = false, confirmed = {}, projects, workspaces, terms, agentsByWs }) {
  if (!bootSnapshotKey(hostID) || !wsId || blocked) return null;
  if (confirmed.hostID !== undefined && confirmed.hostID !== hostID) return null;
  const listsOk = confirmed.lists === true || confirmed.lists === hostID;
  const matchWs = (v) => v === wsId || (isObj(v) && v.hostID === hostID && v.wsId === wsId);
  if (!listsOk || !matchWs(confirmed.terminals) || !matchWs(confirmed.agents)) return null;
  return { hostID, wsId, projects, workspaces, terminals: [...terms.values()], agents: agentsByWs.get(wsId) || [] };
}

// The write-behind store. `collect()` returns the confirmed sections for the
// current workspace, or null while any of them is unconfirmed; `storage` is a
// localStorage-like object. Times come from `now()`, timers from `timers`, so
// node tests drive it without a clock.
export function createBootSnapshotWriter({ storage, collect, now = () => Date.now(), timers = globalThis, lastInputAt = () => 0, measure = () => 0 }) {
  let timer = 0;
  let dirty = false;
  const durations = [];
  const stats = { writes: 0, removed: 0, skipped: 0, unchanged: 0 };
  let lastBody = null; // the last record written, with savedAt 0
  const schedule = (ms) => { timers.clearTimeout(timer); timer = timers.setTimeout(run, ms); };
  function run() {
    timer = 0;
    // Typing gets the main thread: wait until the keys have paused.
    const idle = now() - lastInputAt();
    if (idle < BOOT_SNAPSHOT_TYPING_MS) { schedule(BOOT_SNAPSHOT_TYPING_MS - idle); return; }
    flush();
  }
  function flush() {
    if (timer) { timers.clearTimeout(timer); timer = 0; }
    if (!dirty) return false;
    const t0 = measure();
    const data = collect();
    if (!data) { stats.skipped++; return false; } // stays dirty: the next confirmed change writes
    dirty = false;
    const key = bootSnapshotKey(data.hostID);
    // Agent events mark the record dirty on every state change, but the
    // stored structure rarely moves: an identical record is not rewritten.
    const body = makeBootSnapshot({ ...data, savedAt: 0 });
    try {
      if (body && body === lastBody && storage.getItem(key) !== null) stats.unchanged++;
      else if (body) {
        // savedAt is the record's fourth key; a string value cannot contain
        // this unescaped text, so the first match is the field itself.
        storage.setItem(key, body.replace('"savedAt":0,', `"savedAt":${Math.round(now())},`));
        lastBody = body;
        stats.writes++;
      } else if (key) { storage.removeItem(key); lastBody = null; stats.removed++; }
    } catch {
      lastBody = null;
      // Quota or disabled storage: a half-written record is impossible
      // (setItem is atomic); drop the old one so it cannot go stale.
      try { storage.removeItem(key); } catch { /* storage unusable */ }
      stats.removed++;
    }
    durations.push(measure() - t0);
    if (durations.length > 200) durations.shift();
    return true;
  }
  return {
    // Confirmed data changed. Coalesced: the first change starts the 2 s window.
    mark() { dirty = true; if (!timer) schedule(BOOT_SNAPSHOT_DELAY_MS); },
    flush,
    // Read a stored record for this host/workspace; remove an invalid one.
    read(hostID, wsId) {
      const key = bootSnapshotKey(hostID);
      if (!key) return null;
      let raw = null;
      try { raw = storage.getItem(key); } catch { return null; }
      if (raw === null) return null;
      const parsed = parseBootSnapshot(raw, { hostID, wsId });
      if (parsed) return parsed;
      try { storage.removeItem(key); } catch { /* storage unusable */ }
      stats.removed++;
      return null;
    },
    // Remove a stored record that is not usable for this host/workspace.
    prune(hostID, wsId) {
      const key = bootSnapshotKey(hostID);
      if (!key) return false;
      let raw = null;
      try { raw = storage.getItem(key); } catch { return false; }
      if (raw === null || parseBootSnapshot(raw, { hostID, wsId })) return false;
      try { storage.removeItem(key); } catch { /* storage unusable */ }
      stats.removed++;
      return true;
    },
    stats: () => ({ ...stats, pending: dirty, ms: durations.slice() }),
  };
}

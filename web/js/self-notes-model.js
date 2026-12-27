// FT44-04 「给自己留一句」: one line the user leaves on an Agent (by run) or a
// task (by workspace + task name) for later. Page user state only (D68:
// mirrored to the Mac shell); never sent to an Agent, never a notification.
// Pure module (node-testable).
//
// Stored value (loom.selfNotes): {v: 1, agents: {<run>: {text, at, title}},
// tasks: {<ws id>: {<task name>: {text, at}}}}. `title` is the Agent's name
// when the note was written, for the review's rows outside its window.

export const NOTES_KEY = 'loom.selfNotes';
export const NOTES_VERSION = 1;
export const NOTE_MAX = 200;

export const emptyNotes = () => ({ v: NOTES_VERSION, agents: {}, tasks: {} });

const isObj = (x) => !!x && typeof x === 'object' && !Array.isArray(x);
const isNote = (n) => isObj(n) && typeof n.text === 'string' && n.text !== '';

// parseNotes checks a stored value: {ok: true, notes} or {ok: false, why}
// with why 'newer' (a newer page wrote it) or 'shape'. Absent is empty.
export function parseNotes(raw) {
  if (raw === undefined || raw === null) return { ok: true, notes: emptyNotes() };
  if (!isObj(raw) || !Number.isInteger(raw.v)) return { ok: false, why: 'shape' };
  if (raw.v > NOTES_VERSION) return { ok: false, why: 'newer' };
  if (!isObj(raw.agents) || !isObj(raw.tasks)) return { ok: false, why: 'shape' };
  const notes = emptyNotes();
  for (const [run, n] of Object.entries(raw.agents)) if (isNote(n)) notes.agents[run] = n;
  for (const [ws, names] of Object.entries(raw.tasks)) {
    if (!isObj(names)) continue;
    for (const [name, n] of Object.entries(names)) if (isNote(n)) (notes.tasks[ws] ||= {})[name] = n;
  }
  return { ok: true, notes };
}

// One line, at most NOTE_MAX characters (code points, so a clipped emoji or
// CJK character stays whole).
export function cleanNote(text) {
  const line = String(text ?? '').replace(/[\u0000-\u001f\u007f]+/g, ' ').replace(/\s+/g, ' ').trim();
  return [...line].slice(0, NOTE_MAX).join('');
}

// The stored notes through util.js `store`, read fresh (another tab may have
// written since). A newer or broken value is kept as is and read-only (D68)
// until backed up; the page then runs with none.
export function readNotes(store, key = NOTES_KEY) {
  const got = parseNotes(store.get(key, null));
  if (got.ok) return got.notes;
  store.reject(key, got.why);
  return emptyNotes();
}

export const agentNote = (notes, run) => (run && notes?.agents?.[run]) || null;
export const taskNote = (notes, ws, name) => (ws && name && notes?.tasks?.[ws]?.[name]) || null;

// setAgentNote / setTaskNote return a new value; empty text removes the note.
export function setAgentNote(notes, run, text, { at = Date.now(), title = '' } = {}) {
  const next = { ...notes, agents: { ...notes.agents } };
  const line = cleanNote(text);
  if (line) next.agents[run] = { text: line, at, ...(title ? { title } : {}) };
  else delete next.agents[run];
  return next;
}
export function setTaskNote(notes, ws, name, text, { at = Date.now() } = {}) {
  const names = { ...(notes.tasks[ws] || {}) };
  const line = cleanNote(text);
  if (line) names[name] = { text: line, at };
  else delete names[name];
  const tasks = { ...notes.tasks, [ws]: names };
  if (!Object.keys(names).length) delete tasks[ws];
  return { ...notes, tasks };
}

// An Agent retires with its terminal: given a complete terminal listing
// (GET /api/terminals), notes on runs no terminal carries go. null when
// nothing changed.
export function pruneAgents(notes, terminals) {
  if (!Array.isArray(terminals)) return null;
  const live = new Set(terminals.map((t) => t?.agent?.run).filter(Boolean));
  const gone = Object.keys(notes.agents).filter((run) => !live.has(run));
  if (!gone.length) return null;
  const agents = { ...notes.agents };
  for (const run of gone) delete agents[run];
  return { ...notes, agents };
}

// A task retires (or disappears) from its workspace record: given one
// workspace as loomd returned it, notes on tasks it no longer has as active
// go. null when nothing changed.
export function pruneTasks(notes, ws) {
  const names = notes.tasks[ws?.id];
  if (!names || !Array.isArray(ws.tasks)) return null;
  const active = new Set(ws.tasks.filter((t) => t && !t.retired).map((t) => t.name));
  const gone = Object.keys(names).filter((name) => !active.has(name));
  if (!gone.length) return null;
  let next = notes;
  for (const name of gone) next = setTaskNote(next, ws.id, name, '');
  return next;
}

// Every note as a list, newest first: {kind: 'agent', run, ...note} or
// {kind: 'task', ws, name, ...note}.
export function noteList(notes) {
  const out = [];
  for (const [run, n] of Object.entries(notes?.agents || {})) out.push({ kind: 'agent', run, ...n });
  for (const [ws, names] of Object.entries(notes?.tasks || {})) for (const [name, n] of Object.entries(names)) out.push({ kind: 'task', ws, name, ...n });
  return out.sort((a, b) => (b.at || 0) - (a.at || 0));
}

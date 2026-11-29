// The one-time 「新」 marks (IA-06, FT45-02 ②), pure and node-testable;
// whats-new.js wires them to the page. An id is `cmd:<command id>` or
// `set:<settings category>`. A mark comes from a built-in feature list
// (`add`, with the day it shipped) or from the update notes of the build the
// user just got (`fromNotes`, `[cmd:<id>]` tags). It shows until the user uses
// the feature, or SHOW_DAYS after it was first shown; a feature older than
// FEATURE_DAYS never shows, so a later install is not covered in dots.
// State lives in localStorage `loom.seen` under {used, shown, noted} (id → ms);
// the record's other keys belong to other notices.

export const SHOW_DAYS = 14;
export const FEATURE_DAYS = 30;
export const SEEN_KEY = 'loom.seen';
const DAY = 86400000;
const TAG = /\[cmd:([A-Za-z][A-Za-z0-9_]{0,63})\]/g;

// The command ids an update's notes point at, each once, in order.
export function notesCommands(text) {
  const out = [];
  for (const m of String(text || '').matchAll(TAG)) if (!out.includes(m[1])) out.push(m[1]);
  return out;
}
// The notes as a user reads them: tags removed, one line per line.
export const stripNoteTags = (text) => String(text || '').split('\n')
  .map((line) => line.replace(new RegExp(`\\s*${TAG.source}\\s*`, 'g'), ' ').trim()).join('\n');

const asMap = (v) => (v && typeof v === 'object' && !Array.isArray(v) ? Object.fromEntries(Object.entries(v).filter(([, t]) => Number.isFinite(t))) : {});

// store: {get(key, fallback), set(key, value)}; now(): ms; known(id): whether
// the id still names something on this page (a removed command never shows).
export function createNewMarks({ store, now = Date.now, known = () => true }) {
  let saved = {};
  try { saved = store.get(SEEN_KEY, {}) || {}; } catch { saved = {}; }
  const state = { used: asMap(saved.used), shown: asMap(saved.shown), noted: asMap(saved.noted) };
  const features = new Map(); // id → shipped at (ms)
  // The record is shared with other one-time notices (FT8-03 writes its own
  // key), so a save puts these three maps into what is stored now.
  const save = () => {
    try {
      const cur = store.get(SEEN_KEY, {});
      store.set(SEEN_KEY, { ...(cur && typeof cur === 'object' && !Array.isArray(cur) ? cur : {}), ...state });
    } catch { /* the in-memory state still applies */ }
  };

  function isNew(id) {
    if (state.used[id] || !known(id)) return false;
    const base = state.noted[id] ?? features.get(id);
    const t = now();
    if (base === undefined || t - base > FEATURE_DAYS * DAY) return false;
    if (!state.shown[id]) { state.shown[id] = t; save(); }
    return t - state.shown[id] <= SHOW_DAYS * DAY;
  }
  return {
    isNew,
    add(list) {
      for (const f of list || []) {
        const at = Date.parse(f?.since || '');
        if (typeof f?.id === 'string' && Number.isFinite(at)) features.set(f.id, at);
      }
    },
    used(id) {
      if (state.used[id]) return;
      state.used[id] = now();
      save();
    },
    // Marks the notes' commands; returns the ids it marked.
    fromNotes(text) {
      const ids = notesCommands(text).map((c) => 'cmd:' + c).filter((id) => known(id));
      for (const id of ids) if (!(id in state.noted)) state.noted[id] = now();
      if (ids.length) save();
      return ids;
    },
  };
}

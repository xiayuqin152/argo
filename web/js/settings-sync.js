// The settings record shared by every window of one origin (`loom.settings`).
// A window writes only the fields it changed, merged into the record it reads
// at save time, and a storage event from another window updates the rest
// without dropping this window's pending edits. A page therefore never writes
// its whole stale object over another window's settings.

const same = (a, b) => Object.is(a, b)
  || (typeof a === 'object' && a !== null && typeof b === 'object' && b !== null && JSON.stringify(a) === JSON.stringify(b));

// The fields whose current value differs from the record this page last saw
// (used at boot for the migration and normalizations the page applied then).
export function changedFields(current, base) {
  const keys = new Set([...Object.keys(current || {}), ...Object.keys(base || {})]);
  const out = [];
  for (const key of keys) if (!same(current?.[key], base?.[key])) out.push(key);
  return out;
}

// The record to persist: what is stored now (which may carry fields another
// window wrote meanwhile) with this page's changed fields on top. A changed
// field this page removed is dropped from the record.
export function mergeSettings(stored, current, changed) {
  const merged = { ...stored };
  for (const key of changed) {
    if (current[key] === undefined) delete merged[key];
    else merged[key] = current[key];
  }
  return merged;
}

// Apply another window's record to this page. Fields this page set and has not
// saved yet keep the local value; every other field takes the record's value.
// Returns the applied keys.
export function applyExternalSettings(current, incoming, pending = new Set()) {
  const applied = [];
  for (const [key, value] of Object.entries(incoming)) {
    if (pending.has(key)) continue;
    if (!same(current[key], value)) {
      current[key] = value;
      applied.push(key);
    }
  }
  return applied;
}

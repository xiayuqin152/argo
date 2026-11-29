// One requested pane, no traversal, restoration, layout reads or state writes.
// terminalBufferSnapshot is the unchanged PR12 public-xterm projection.
import { terminalBufferSnapshot } from './perfdiag-model.js';
import { switchTimings } from './terminal-switch-timing.js';

export const DIAGNOSTICS_SOURCE = 'page-localStorage+xterm-public-api';
const count = (n) => Number.isSafeInteger(n) && n >= 0 ? n : null;

// Read only this origin's settings record. Bound parsing independently of N;
// do not use store.get/peek, which can hydrate/mirror storage on first use.
export function savedScrollback(read = () => localStorage.getItem('loom.settings')) {
  let raw;
  try { raw = read(); } catch { return { value: null, reason: 'storage-unavailable' }; }
  if (raw === null) return { value: null, reason: 'not-saved' };
  if (typeof raw !== 'string' || raw.length > 65536) return { value: null, reason: 'settings-too-large' };
  let record;
  try { record = JSON.parse(raw); } catch { return { value: null, reason: 'invalid-settings' }; }
  if (!record || typeof record !== 'object' || Array.isArray(record)) return { value: null, reason: 'invalid-settings' };
  if (!Object.hasOwn(record, 'termScrollback')) return { value: null, reason: 'not-saved' };
  const value = count(record.termScrollback);
  return { value, reason: value === null ? 'invalid-settings' : '' };
}

export function terminalDiagnostics({ hostID, ws, id, pane, settingsScrollback, saved, moduleVersion = null }) {
  // Never inspect a pane from another workspace/host, even when IDs collide.
  const scoped = pane?.hostID === hostID && pane?.ws === ws && pane?.id === id;
  const sample = terminalBufferSnapshot(scoped ? pane : {}, settingsScrollback);
  const unavailableReason = scoped ? sample.unavailableReason : 'pane-not-present';
  return {
    schemaVersion: 1, source: DIAGNOSTICS_SOURCE, hostID, ws, id, moduleVersion,
    savedScrollback: saved.value, savedReason: saved.reason,
    settingsScrollback: sample.settingsScrollback,
    scrollback: sample.scrollback, rows: sample.rows, normal: sample.normal,
    activeBuffer: sample.activeBuffer, opened: sample.opened, released: sample.released,
    unavailableReason: unavailableReason || '',
    switchTiming: scoped ? switchTimings.read({ hostID, ws, id }) : null,
  };
}

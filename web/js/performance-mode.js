// 「性能模式」 on the page: keeps Web resource budgets (editor unload, TermPool,
// WebGL pool, editor tab/frame caps, quick-open cache) aligned with
// app.settings.performanceMode, hydrates from the Mac shell on a fresh origin
// when local storage had no explicit choice, and publishes updates back to Mac.
import { app, saveSettings, performanceModeStoredAtBoot } from './state.js';
import { bus, store } from './util.js';
import { inNativeShell, publishPerformanceMode } from './bridge.js';
import { normalizePerformanceMode, validPerformanceMode } from './performance-model.js';

export const currentPerformanceMode = () => normalizePerformanceMode(app.settings.performanceMode);

let applied = null;
let lastPublished = '';
let localChosen = false;
let lastSeenMode = null;

function publishToShell(mode, persist = !store.unreadable('loom.settings')) {
  if (!inNativeShell() || !validPerformanceMode(mode)) return false;
  const sig = `${mode}|${persist ? 1 : 0}`;
  if (sig === lastPublished) return true;
  if (publishPerformanceMode(mode, persist)) {
    lastPublished = sig;
    return true;
  }
  return false;
}

export function applyPerformanceMode({ persist = !store.unreadable('loom.settings'), publish = true } = {}) {
  const next = currentPerformanceMode();
  if (next !== applied) {
    applied = next;
    bus.emit('performance-mode', next);
  }
  if (publish) publishToShell(next, persist);
  return next;
}

function hydrateFromNative(rawMode) {
  if (!validPerformanceMode(rawMode)) return false;
  // Once the page already owns a stored or user-chosen mode, it stays the
  // authority (just like uiAppearance and browserDarkMode). Only an unstored
  // fresh origin hydrates from the Mac shell's UserDefaults copy.
  if (localChosen || performanceModeStoredAtBoot()) return false;
  const current = currentPerformanceMode();
  lastSeenMode = rawMode;
  if (rawMode === current) {
    lastPublished = `${rawMode}|${!store.unreadable('loom.settings') ? 1 : 0}`;
    return false;
  }
  // Record signature before saveSettings so we don't bounce the hydrated value
  // right back to the shell.
  lastPublished = `${rawMode}|${!store.unreadable('loom.settings') ? 1 : 0}`;
  app.settings.performanceMode = rawMode;
  saveSettings();
  return true;
}

let unbind = null;
export function initPerformanceMode() {
  if (unbind) return unbind;
  const storedAtBoot = performanceModeStoredAtBoot();
  lastSeenMode = currentPerformanceMode();
  const nativeBoot = typeof window !== 'undefined' ? window.loomNative?.performanceMode?.mode : null;
  if (!storedAtBoot && validPerformanceMode(nativeBoot)) {
    hydrateFromNative(nativeBoot);
  }
  // If localStorage already has an explicit choice, publish it to Mac right
  // away; otherwise wait for didFinish's native push (or an explicit mode edit)
  // so an unrelated boot settings save never clobbers Mac's saved 'eco'.
  applyPerformanceMode({ publish: storedAtBoot });

  const onNative = (e) => {
    if (e?.detail?.type !== 'performanceMode') return;
    hydrateFromNative(e.detail.mode);
  };
  const offSettings = bus.on('settings', (_s, meta) => {
    const next = currentPerformanceMode();
    if (next !== lastSeenMode) {
      lastSeenMode = next;
      localChosen = true;
    }
    applyPerformanceMode({ persist: meta?.persisted !== false, publish: storedAtBoot || localChosen });
  });
  if (typeof window !== 'undefined') window.addEventListener('loom:native', onNative);

  const dispose = () => {
    if (unbind !== dispose) return;
    if (typeof window !== 'undefined') window.removeEventListener('loom:native', onNative);
    offSettings();
    applied = null;
    lastPublished = '';
    localChosen = false;
    lastSeenMode = null;
    unbind = null;
  };
  return (unbind = dispose);
}

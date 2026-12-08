// E-02 / FT65-01 / WEB-01: which hidden editor iframes to unload. A live iframe
// is one running workbench in the page and one extension host on the dev
// machine. Timed idle eviction is controlled by performanceMode (high default:
// {idleMs: Infinity, maxHidden: 16}; eco: {idleMs: 10m, maxHidden: 3}), while
// manual 「释放后台的」 remains available on demand. The shown frame, frames
// with a review open, and frames whose window reports unsaved changes or cannot
// say are never unloaded and do not count. E-01 makes a reopened frame restore
// its editors. Pure so node --test can cover it.
import { DEFAULT_PERFORMANCE_MODE, performanceProfile } from './performance-model.js';

export const EDITOR_UNLOAD = performanceProfile(DEFAULT_PERFORMANCE_MODE).editorUnload;
export const editorUnloadPolicy = (mode = DEFAULT_PERFORMANCE_MODE) => performanceProfile(mode).editorUnload;

const hiddenLive = (frames) => frames.filter((f) => f.live && !f.shown && !f.review);

// frames: [{key, live, shown, review, hiddenAt, lastShown}]
// isDirty(key) resolves true, false, or null when unknown (kept).
export async function planUnload(frames, now, { idleMs, maxHidden } = EDITOR_UNLOAD, isDirty = async () => null) {
  const hidden = hiddenLive(frames);
  const timed = Number.isFinite(idleMs);
  if (hidden.length <= maxHidden && !(timed && hidden.some((f) => now - f.hiddenAt >= idleMs))) return [];
  const clean = [];
  for (const f of hidden) if ((await isDirty(f.key)) === false) clean.push(f);
  clean.sort((a, b) => b.lastShown - a.lastShown); // most recently shown first
  return clean.filter((f, i) => i >= maxHidden || (timed && now - f.hiddenAt >= idleMs)).map((f) => f.key);
}

// When the next check is due: the earliest moment a hidden frame turns idle,
// or Infinity when timed idle eviction is disabled.
export function nextUnloadAt(frames, { idleMs } = EDITOR_UNLOAD) {
  if (!Number.isFinite(idleMs)) return Infinity;
  let at = Infinity;
  for (const f of hiddenLive(frames)) at = Math.min(at, f.hiddenAt + idleMs);
  return at;
}

// FT65-01 / BG103-01: at a cap, the candidates to release, least recently
// shown first: loaded ones (the caller still asks their window) and
// unloaded ones this page unloaded after their window said clean
// (cleanUnloaded). Any other unloaded tab, e.g. after a page reload, may
// hold VS Code's backup of unsaved edits: unknown, never released.
// items: [{key, live, cleanUnloaded, shown, review, lastShown}]
export function releaseOrder(items) {
  return items.filter((x) => !x.shown && !x.review && (x.live || x.cleanUnloaded))
    .sort((a, b) => a.lastShown - b.lastShown).map((x) => x.key);
}

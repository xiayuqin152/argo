// 「界面外观」 on the page: html[data-theme] follows the setting, 「跟随系统」
// follows prefers-color-scheme live, and the Mac shell is told the setting so
// its window, title bar and native controls match (NSAppearance). Other
// modules read effectiveAppearance() and listen to bus 'appearance'.
import { app } from './state.js';
import { bus, store } from './util.js';
import { inNativeShell, post, shellHas, SHELL_CAP } from './bridge.js';
import { resolveAppearance, validAppearance } from './appearance-model.js';

const darkQuery = typeof matchMedia === 'function' ? matchMedia('(prefers-color-scheme: dark)') : null;
export const effectiveAppearance = () => resolveAppearance(app.settings.uiAppearance, darkQuery ? darkQuery.matches : false);

let shown = null;
let lastPublished = '';
// The Mac shell keeps its own copy for the next launch's first window; a page
// that could not read its settings must not overwrite it with defaults.
function publishAppearance(persist = !store.unreadable('loom.settings')) {
  if (!inNativeShell() || !shellHas(SHELL_CAP.appearance) || !validAppearance(app.settings.uiAppearance)) return;
  const message = { type: 'appearance', mode: app.settings.uiAppearance, persist };
  const signature = JSON.stringify(message);
  if (signature === lastPublished) return;
  if (post(message)) lastPublished = signature;
}

// Idempotent: a settings event that did not change the appearance repaints nothing.
export function applyAppearance(persist) {
  const next = effectiveAppearance();
  if (next !== shown) {
    const root = document.documentElement;
    const switching = shown !== null;
    // Hover transitions must not interpolate an old surface under the new
    // text color. Resolve the entire palette before restoring transitions.
    if (switching) root.classList.add('appearance-changing');
    shown = next;
    root.setAttribute('data-theme', next);
    document.querySelector('meta[name="color-scheme"]')?.setAttribute('content', next);
    bus.emit('appearance', next);
    if (switching) {
      void root.offsetWidth;
      root.classList.remove('appearance-changing');
    }
  }
  publishAppearance(persist);
}

let unbind = null;
export function initAppearance() {
  if (unbind) return unbind;
  applyAppearance();
  const systemChanged = () => applyAppearance();
  darkQuery?.addEventListener('change', systemChanged);
  const offSettings = bus.on('settings', (_s, meta) => applyAppearance(meta?.persisted !== false));
  const dispose = () => {
    if (unbind !== dispose) return;
    darkQuery?.removeEventListener('change', systemChanged);
    offSettings();
    shown = null;
    unbind = null;
  };
  return unbind = dispose;
}

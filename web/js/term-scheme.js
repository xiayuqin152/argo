// The terminal color scheme on screen: the dark slot's scheme while Argo is
// dark, the light slot's while it is light (terminal-themes.js owns the
// catalog and the choice). Publishes the canvas to the stylesheets
// (--term-bg, data-term-mode) and tells live xterms through bus 'term-scheme'.
import { app } from './state.js';
import { bus } from './util.js';
import { effectiveAppearance } from './appearance.js';
import { termThemeFor, xtermTheme } from './terminal-themes.js';

let shown = null;
export const currentScheme = () => termThemeFor(app.settings, effectiveAppearance());
// HC uses device pixels when answering a program's cell-size query.
export function terminalDisplay(term) {
  const { foreground: fg, background: bg, cursor } = currentScheme();
  const cell = term._core?._renderService?.dimensions?.device?.cell;
  const display = { fg, bg, cursor };
  if (cell?.width && cell.height) display.cell = [Math.round(cell.width), Math.round(cell.height)];
  return display;
}

// Process output uses the same palette, including ANSI and selection colors;
// its read-only cursor stays hidden against the canvas.
export const transcriptTheme = (scheme = currentScheme()) => ({ ...xtermTheme(scheme), cursor: scheme.background });

// Bind to the xterm's lifetime, not the currently selected host's pane map:
// parked and floating terminals keep their renderer when focus moves away.
// The owner unsubscribes before releasing or disposing the instance.
export function bindXtermTheme(term, { transcript = false } = {}) {
  const apply = (scheme) => { term.options.theme = transcript ? transcriptTheme(scheme) : xtermTheme(scheme); };
  apply(currentScheme());
  return bus.on('term-scheme', apply);
}

// Idempotent: an event that did not change the scheme repaints nothing.
export function applyTermScheme() {
  const scheme = currentScheme();
  if (scheme === shown) return;
  shown = scheme;
  const root = document.documentElement;
  root.style.setProperty('--term-bg', scheme.background);
  root.setAttribute('data-term-mode', scheme.mode);
  bus.emit('term-scheme', scheme);
}

let unbind = null;
export function initTermScheme() {
  if (unbind) return unbind;
  applyTermScheme();
  const offAppearance = bus.on('appearance', applyTermScheme);
  const offSettings = bus.on('settings', applyTermScheme);
  const dispose = () => {
    if (unbind !== dispose) return;
    offAppearance();
    offSettings();
    shown = null;
    unbind = null;
  };
  return unbind = dispose;
}

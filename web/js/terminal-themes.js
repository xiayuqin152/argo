// Terminal color schemes: which one a pane shows and the xterm theme object
// built from it. Pure; terminals.js applies the result, settings.js lists the
// catalog. The data and where each scheme comes from are in
// terminal-theme-data.js and web/vendor/terminal-themes/NOTICE.md.
import { BUILTIN_THEMES } from './terminal-theme-data.js';

export { BUILTIN_THEMES, THEME_SOURCES } from './terminal-theme-data.js';

// The scheme in use is picked per appearance: the dark one while Argo is dark,
// the light one while it is light. A slot only takes a scheme of its own mode.
export const TERM_THEME_KEYS = Object.freeze({ dark: 'termThemeDark', light: 'termThemeLight' });
export const TERM_THEME_DEFAULTS = Object.freeze({ dark: 'argo-dark', light: 'argo-light' });

const byId = new Map(BUILTIN_THEMES.map((t) => [t.id, t]));
export const themesFor = (mode) => BUILTIN_THEMES.filter((t) => t.mode === mode);
export const themeById = (id) => byId.get(id) || null;
export const validTermTheme = (id, mode) => byId.get(id)?.mode === mode;

// The scheme a slot holds; an id this page does not know (a hand-edited store,
// a newer build's setting) shows the slot's default rather than nothing.
export const termThemeFor = (settings, mode) => {
  const id = settings?.[TERM_THEME_KEYS[mode]];
  return validTermTheme(id, mode) ? byId.get(id) : byId.get(TERM_THEME_DEFAULTS[mode]);
};

// xterm paints the selection of an unfocused terminal with its own grey
// unless the theme says otherwise: use the selection color, half as strong.
const inactiveSelection = (t) => t.selectionInactiveBackground
  || (/^#[0-9a-f]{6}$/i.test(t.selectionBackground) ? t.selectionBackground + '80' : t.selectionBackground);

export function xtermTheme(t) {
  const [black, red, green, yellow, blue, magenta, cyan, white, brightBlack, brightRed, brightGreen, brightYellow, brightBlue, brightMagenta, brightCyan, brightWhite] = t.ansi;
  return {
    background: t.background, foreground: t.foreground, cursor: t.cursor, cursorAccent: t.cursorAccent,
    selectionBackground: t.selectionBackground,
    ...(t.selectionForeground ? { selectionForeground: t.selectionForeground } : {}),
    selectionInactiveBackground: inactiveSelection(t),
    // TM-11: the overview ruler's own outline would be a new line along every scrollbar
    overviewRulerBorder: '#00000000',
    black, red, green, yellow, blue, magenta, cyan, white, brightBlack, brightRed, brightGreen, brightYellow, brightBlue, brightMagenta, brightCyan, brightWhite,
  };
}

const channel = (hex, i) => parseInt(hex.slice(1 + 2 * i, 3 + 2 * i), 16) / 255;
const linear = (c) => (c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4);
// Relative luminance of a #rrggbb color (WCAG).
export const luminance = (hex) => 0.2126 * linear(channel(hex, 0)) + 0.7152 * linear(channel(hex, 1)) + 0.0722 * linear(channel(hex, 2));
export const contrastRatio = (a, b) => {
  const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x);
  return (hi + 0.05) / (lo + 0.05);
};

// The command-block marks, the Agent rail flash and the search highlights are
// tuned to the terminal's own canvas (the scheme's `mode`), not to Argo's
// appearance, so a scheme still reads when the two differ. terminals.js
// publishes the mode as `data-term-mode`. What the search addon draws over
// matches is below (xterm wants plain #rrggbb).
const SEARCH_DECORATIONS = Object.freeze({
  dark: Object.freeze({
    matchBackground: '#3f5f2f', matchBorder: '#7aa2f7', matchOverviewRuler: '#7aa2f7',
    activeMatchBackground: '#5a7898', activeMatchBorder: '#7aa2f7', activeMatchColorOverviewRuler: '#7aa2f7',
  }),
  light: Object.freeze({
    matchBackground: '#e3efc0', matchBorder: '#2b5fb3', matchOverviewRuler: '#2b5fb3',
    activeMatchBackground: '#a9c7ee', activeMatchBorder: '#2b5fb3', activeMatchColorOverviewRuler: '#2b5fb3',
  }),
});
export const searchDecorations = (t) => ({ ...SEARCH_DECORATIONS[t.mode] });

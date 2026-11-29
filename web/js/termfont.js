// Terminal font family (FT18-02) and the window's temporary font zoom
// (FT38-03). No DOM access here, so the rules run under `node --test`.

// Orca's list plus the Nerd Font symbols-only face: a prompt's icons
// (powerlevel10k, starship) fall back to it when it is installed, before the
// generic family.
export const DEFAULT_FONT = '"SF Mono", SFMono-Regular, ui-monospace, Menlo, "JetBrains Mono", "DejaVu Sans Mono", Consolas, "Symbols Nerd Font Mono", monospace';
export const FONT_CHOICES = ['SF Mono', 'JetBrains Mono', 'MesloLGS NF', 'FiraCode Nerd Font', 'Menlo'];
export const FONT_MIN = 10, FONT_MAX = 24;
const MAX_LEN = 200;

// The user's font-family text, cleaned: '' for the default, null when it is
// not a font-family list (CSS punctuation that could end the declaration,
// control characters, an over-long value).
export function normalizeFontFamily(text) {
  const s = String(text ?? '').trim();
  if (!s) return '';
  if (s.length > MAX_LEN || /[;{}<>\\\u0000-\u001f\u007f]/.test(s)) return null;
  const parts = s.split(',').map((p) => p.trim()).filter(Boolean);
  if (!parts.length) return null;
  // A bare name with spaces is quoted, so "MesloLGS NF" and MesloLGS NF are one family.
  return parts.map((p) => (/^["'].*["']$/.test(p) || !/\s/.test(p) ? p : `"${p.replace(/"/g, '')}"`)).join(', ');
}

// What xterm gets: the user's families first, the default list behind them
// so missing glyphs (CJK, Nerd icons) still have a face.
export function fontFamilyFor(setting) {
  const own = normalizeFontFamily(setting);
  return own ? `${own}, ${DEFAULT_FONT}` : DEFAULT_FONT;
}

export const clampFont = (n) => Math.min(FONT_MAX, Math.max(FONT_MIN, Math.round(n)));
// ⌘= / ⌘-: one pixel per press on top of the setting, within 10–24. → new delta
export function zoomStep(setting, delta, dir) {
  if (dir === 0) return 0;
  return clampFont(setting + delta + dir) - setting;
}
// A pinch scales the size it started from; xterm gets whole pixels.
export const pinchSize = (start, scale) => clampFont(start * (Number.isFinite(scale) && scale > 0 ? scale : 1));
// The pane's short notice after a change.
export function zoomHint(setting, delta) {
  const n = clampFont(setting + delta);
  return n === setting ? `字号 ${n}（设置值）` : `字号 ${n}（设置值 ${setting}）· ⌘0 还原`;
}

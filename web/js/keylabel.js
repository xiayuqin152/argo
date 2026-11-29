// Display names for non-letter keys in shortcut labels (palette, tooltips).
// `key` is the lower-cased name parsed from a shortcut spec ("arrowup", "enter").
const NAMES = { arrowup: '↑', arrowdown: '↓', arrowleft: '←', arrowright: '→', enter: '↵', escape: 'Esc', backspace: '⌫', delete: 'Del', tab: 'Tab', space: 'Space', end: 'End', home: 'Home' };
export const keyName = (key) => NAMES[key] || (key.length === 1 || /^f\d+$/.test(key) ? key.toUpperCase() : key);

// Outside macOS, plain Ctrl+<key> belongs to the shell while a terminal has
// focus (commands.js), so a plain "Mod+<key>" shortcut also answers to
// "Mod+Ctrl+<key>" (Ctrl+Alt+<key>), which works from every place. `taken`
// holds the specs other commands already use.
const isPlainMod = (spec) => /^Mod\+[^+]+$/.test(spec);
export function withTerminalAlias(specs, taken = new Set()) {
  const out = [...specs];
  for (const s of specs) {
    const alias = isPlainMod(s) ? 'Mod+Ctrl+' + s.slice(4) : null;
    if (alias && !out.includes(alias) && !taken.has(alias)) out.push(alias);
  }
  return out;
}
// The shortcut to show: on non-Mac the first one that also works inside a terminal.
export function displaySpec(specs, mac) {
  if (mac) return specs[0];
  return specs.find((s) => !isPlainMod(s)) ?? specs[0];
}

// EX1-08 link hints, the pure half: which links get a label, the labels, and
// what a key does. termhints.js draws the labels and runs the actions.
//
// A link here is what the terminal's link providers already draw for the
// hover (terminals.js visibleLinks): {range: {start: {x, y}, end: {x, y}}
// (1-based buffer cells, end inclusive), press(ev)?, copy}. Nothing is
// recognised again here.

// Home row first, then the rows above and below (kitty / WezTerm order).
export const HINT_ALPHABET = 'asdfghjklqwertyuiopzxcvbnm';

// n labels, none a prefix of another: one letter each while they fit, else
// two letters for every link (a single letter would shadow its own pairs).
export function hintLabels(n, alphabet = HINT_ALPHABET) {
  const a = [...alphabet];
  if (n <= a.length) return a.slice(0, n);
  const out = [];
  for (const x of a) for (const y of a) { if (out.length === n) return out; out.push(x + y); }
  return out;
}

// A cell as one number in reading order (x never reaches the multiplier).
const lin = (c) => c.y * 100000 + c.x;

// links: in the order a click resolves them (OSC 8 first, then each row's
// provider list); the first link over a cell is the one a click on it opens,
// so a later link over the same cells (a wrapped link reported by each of
// its rows, two providers matching one word) gets no label of its own.
// view: {top, bottom}, the visible buffer rows (1-based). → [{label, link,
// at}] in reading order; `at` is the link's first visible cell.
export function pickHints(links, view) {
  const kept = [];
  for (const l of links || []) {
    if (typeof l?.press !== 'function' || !l.range?.start || !l.range?.end) continue; // no action: a hover-only hint (zoned times)
    const a = lin(l.range.start), z = lin(l.range.end);
    if (l.range.end.y < view.top || l.range.start.y > view.bottom) continue;
    if (kept.some((k) => a <= k.z && k.a <= z)) continue;
    kept.push({ link: l, a, z });
  }
  kept.sort((p, q) => p.a - q.a);
  const labels = hintLabels(kept.length);
  return kept.slice(0, labels.length).map((k, i) => ({
    label: labels[i],
    link: k.link,
    at: k.link.range.start.y < view.top ? { x: 1, y: view.top } : { ...k.link.range.start },
  }));
}

// The letter a key names on any layout: the typed letter, else the physical
// key (a Cyrillic or Greek layout types no a–z).
export function keyLetter(e) {
  const k = typeof e?.key === 'string' && e.key.length === 1 ? e.key.toLowerCase() : '';
  if (/^[a-z]$/.test(k)) return k;
  const m = /^Key([A-Z])$/.exec(e?.code || '');
  return m ? m[1].toLowerCase() : '';
}

const MODIFIERS = new Set(['Shift', 'Meta', 'Control', 'Alt', 'CapsLock', 'Fn', 'OS']);

// What one keydown does while hints are shown. hints: the labels still
// usable (their line is still in the terminal); typed: the letters so far.
// → {type: 'ignore'} (a modifier on its own, a letter no label starts with)
//   {type: 'exit'} Esc or any other plain key; the key goes nowhere
//   {type: 'pass'} a ⌘ / Ctrl / ⌥ chord: leave, the page's shortcuts take it
//   {type: 'typed', typed} part of a two-letter label, or Backspace
//   {type: 'run', hint, copy} a whole label; ⇧ copies instead of clicking
export function hintKey(e, hints, typed = '') {
  if (MODIFIERS.has(e.key)) return { type: 'ignore' };
  if (e.metaKey || e.ctrlKey || e.altKey) return { type: 'pass' };
  if (e.key === 'Backspace') return { type: 'typed', typed: typed.slice(0, -1) };
  const ch = keyLetter(e);
  if (!ch) return { type: 'exit' };
  const next = typed + ch;
  const hit = hints.find((x) => x.label === next);
  if (hit) return { type: 'run', hint: hit, copy: !!e.shiftKey };
  if (hints.some((x) => x.label.startsWith(next))) return { type: 'typed', typed: next };
  return { type: 'ignore' };
}

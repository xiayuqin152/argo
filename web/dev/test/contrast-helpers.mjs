// Color math and token lookup shared by contrast.test.mjs (dark set) and
// contrast-light.test.mjs. Not a test file: the node:test glob skips it.
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const CSS = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'css');
export const appCss = fs.readFileSync(path.join(CSS, 'app.css'), 'utf8');
export const lightCss = fs.readFileSync(path.join(CSS, 'theme-light.css'), 'utf8');
const block = (css, open) => css.slice(css.indexOf(open), css.indexOf('}', css.indexOf(open)));
export const darkRoot = block(appCss, ':root {');
export const lightRoot = block(lightCss, ":root[data-theme='light'] {");

export const tokenTable = (root) => new Map([...root.replace(/\/\*[\s\S]*?\*\//g, '').matchAll(/--([\w-]+):\s*([^;]+);/g)].map((m) => [m[1], m[2].trim()]));
// A token reader over one block; `fallback` answers what the block does not set.
export const reader = (root, fallback = null) => (name) => {
  const m = root.match(new RegExp(`--${name}:\\s*(#[0-9a-f]{6,8})`, 'i'));
  if (m) return m[1];
  if (fallback) return fallback(name);
  throw new Error('missing --' + name);
};

const rules = fs.readdirSync(CSS).filter((f) => f.endsWith('.css')).flatMap((file) => {
  const css = fs.readFileSync(path.join(CSS, file), 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
  return [...css.matchAll(/([^{}]+)\{([^{}]*)\}/g)].map(([, selector, body]) => ({ file, selector, body }));
});

// The layer section is the palette's surface contract. Border/input/ring are
// control decoration, not surfaces for state text. The surface-* aliases name
// the opaque parents over which transparent hover/selection washes are drawn.
// Read both the token table and the CSS rules: neither colors nor state mixes
// are copied into a second list that can drift from the UI.
export function stateSurfaces(tok) {
  const table = new Map([...tokenTable(darkRoot), ...tokenTable(lightRoot)]);
  const resolve = (name) => {
    const alias = table.get(name)?.match(/^var\(--([\w-]+)\)$/);
    return alias ? resolve(alias[1]) : tok(name);
  };
  const layers = darkRoot.slice(darkRoot.indexOf('/* layers'), darkRoot.indexOf('/* text'));
  const names = new Set([...tokenTable(layers).keys()].filter((n) => !/(?:border|input|ring)$/.test(n)));
  const parents = [...table.keys()].filter((n) => n.startsWith('surface-'));
  for (const name of parents) names.add(name);
  const backgrounds = new Map([...names].map((n) => [`--${n}`, resolve(n)]));
  // accent-half is the precomposited menu/selection surface, declared outside
  // the layer section. Resolve all neutral-derived color tokens of this kind.
  for (const name of table.keys()) {
    if (name.endsWith('-half') && [...names].some((base) => name.startsWith(base + '-'))) {
      if (/^#[0-9a-f]{6,8}$/i.test(table.get(name))) { names.add(name); backgrounds.set('--' + name, tok(name)); }
    }
  }
  const colors = new Set([...names, ...table.keys()].filter((n) => names.has(n) || /^(?:muted-)?foreground$/.test(n)));
  for (const { file, selector, body } of rules) {
    // The state must belong to the painted container, not an ancestor of
    // a decorative child (for example `.agent-rail-tick:hover .bar`).
    const state = /:(?:hover|focus)|\[(?:aria-selected|aria-pressed|aria-expanded|data-active)/;
    if (!selector.split(',').some((s) => state.test(s.trim().split(/\s+/).at(-1)))) continue;
    for (const [, value] of body.matchAll(/(?:^|;)\s*background(?:-color)?:\s*(color-mix\([^;]+)\s*(?=;|$)/g)) {
      const refs = [...value.matchAll(/var\(--([\w-]+)/g)].map((m) => m[1]);
      if (!refs.length || !refs.every((n) => colors.has(n))) continue; // colored status chips have their own text tokens/tests
      const m = value.trim().match(/^color-mix\(in (srgb|oklab), var\(--([\w-]+)\) ([\d.]+)%, (transparent|var\(--([\w-]+)\))\)$/);
      if (!m || (m[1] !== 'srgb' && m[4] !== 'transparent')) throw new Error(`unsupported surface in ${file}: ${value}`);
      const under = m[4] === 'transparent' ? parents : [m[5]];
      for (const base of under) backgrounds.set(`${value.trim()} over --${base}`, mix(resolve(m[2]), Number(m[3]) / 100, resolve(base)));
    }
  }
  return backgrounds;
}

// A state's own colored chip is another text background. Resolve the color
// declared on that selector (including its hover/expanded override) and read
// the wash from CSS, rather than copying badge percentages into the test.
export function stateWashes(tok, roles, surfaces) {
  const baseSelector = (s) => s.trim().replace(/:(?:hover|focus(?:-visible|-within)?)|\[aria-expanded=[^\]]+\]/g, '');
  const foregrounds = new Map();
  for (const { selector, body } of rules) {
    const fg = body.match(/(?:^|;)\s*color:\s*var\(--([\w-]+)\)/)?.[1];
    if (fg) for (const s of selector.split(',')) foregrounds.set(baseSelector(s), fg);
  }
  const pairs = [];
  for (const { file, selector, body } of rules) {
    const bg = body.match(/(?:^|;)\s*background(?:-color)?:\s*(color-mix\([^;]+)\s*(?=;|$)/)?.[1].trim();
    if (!bg) continue;
    const m = bg.match(/^color-mix\(in (srgb|oklab), var\(--([\w-]+)\) ([\d.]+)%, (transparent|var\(--([\w-]+)\))\)$/);
    if (!m || !roles.includes(m[2])) continue;
    if (m[1] !== 'srgb' && m[4] !== 'transparent') throw new Error(`unsupported state wash in ${file}: ${bg}`);
    for (const s of selector.split(',')) {
      const fg = foregrounds.get(baseSelector(s));
      if (!roles.includes(fg)) continue;
      const under = m[4] === 'transparent' ? surfaces : new Map([['--' + m[5], surfaces.get('--' + m[5]) ?? tok(m[5])]]);
      for (const [base, hex] of under) pairs.push([fg, `${s.trim()} / ${bg} over ${base}`, mix(tok(m[2]), Number(m[3]) / 100, hex)]);
    }
  }
  return pairs;
}

export const rgb = (hex) => [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16));
// alpha colors (#rrggbbaa) are composited over `under`
export const solid = (hex, under = '#000000') => {
  if (hex.length === 7) return hex;
  const a = parseInt(hex.slice(7, 9), 16) / 255;
  const top = rgb(hex), bot = rgb(under);
  return '#' + top.map((c, i) => Math.round(c * a + bot[i] * (1 - a)).toString(16).padStart(2, '0')).join('');
};
export const mix = (a, pct, b) => { const x = rgb(a), y = rgb(b); return '#' + x.map((c, i) => Math.round(c * pct + y[i] * (1 - pct)).toString(16).padStart(2, '0')).join(''); };
export const lum = (hex) => {
  const [r, g, b] = rgb(hex).map((c) => c / 255).map((c) => (c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4));
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
};
export const ratio = (a, b) => { const [x, y] = [lum(a), lum(b)].sort((p, q) => q - p); return (x + 0.05) / (y + 0.05); };

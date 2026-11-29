// node --test web/dev/test/ — keyboard regions (A-01, regions.js) and the
// sidebar focus ring contrast (R-05, css/app.css :root).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { nextRegion, REGIONS } from '../../js/regions.js';
import { statusShape } from '../../js/status-words.js';

test('F6 order is sidebar → tabs → pane → status bar, both ways, wrapping', () => {
  const all = () => true;
  assert.deepEqual(REGIONS, ['sidebar', 'tabs', 'pane', 'statusbar']);
  assert.equal(nextRegion('sidebar', 1, all), 'tabs');
  assert.equal(nextRegion('tabs', 1, all), 'pane');
  assert.equal(nextRegion('pane', 1, all), 'statusbar');
  assert.equal(nextRegion('statusbar', 1, all), 'sidebar');
  assert.equal(nextRegion('sidebar', -1, all), 'statusbar');
  assert.equal(nextRegion('pane', -1, all), 'tabs');
  // Outside every region (body, an overlay): F6 starts at the first, ⇧F6 at the last.
  assert.equal(nextRegion(null, 1, all), 'sidebar');
  assert.equal(nextRegion(null, -1, all), 'statusbar');
});

test('hidden or empty regions are skipped; a lone region stays put', () => {
  const only = (...names) => (n) => names.includes(n);
  assert.equal(nextRegion('pane', 1, only('pane', 'sidebar')), 'sidebar', 'no status bar: wraps to the sidebar');
  assert.equal(nextRegion('statusbar', 1, only('pane', 'statusbar')), 'pane', 'collapsed sidebar and no tabs');
  assert.equal(nextRegion('pane', -1, only('pane', 'statusbar')), 'statusbar');
  assert.equal(nextRegion('pane', 1, only('pane')), null);
  assert.equal(nextRegion(null, 1, only()), null);
});

// WCAG 2.2 non-text contrast for a focus indicator: 3:1 against what it sits on.
const CSS = fs.readFileSync(path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'css', 'app.css'), 'utf8');
const root = CSS.slice(CSS.indexOf(':root {'), CSS.indexOf('}', CSS.indexOf(':root {')));
function token(name, seen = new Set()) {
  const m = root.match(new RegExp(`--${name}:\\s*([^;]+);`));
  assert.ok(m, `--${name} in :root`);
  const v = m[1].trim();
  const ref = v.match(/^var\(--([\w-]+)\)$/);
  if (ref) { assert.ok(!seen.has(ref[1])); seen.add(ref[1]); return token(ref[1], seen); }
  assert.match(v, /^#[0-9a-f]{6}$/i, `--${name} is an opaque hex color`);
  return [1, 3, 5].map((i) => parseInt(v.slice(i, i + 2), 16));
}
// color-mix(in srgb, X p%, transparent) painted over `under`.
const over = (x, p, under) => x.map((c, i) => c * p + under[i] * (1 - p));
const lum = (rgb) => {
  const [r, g, b] = rgb.map((c) => { c /= 255; return c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4; });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
};
const ratio = (a, b) => { const [x, y] = [lum(a), lum(b)].sort((p, q) => q - p); return (x + 0.05) / (y + 0.05); };

test('the focus ring keeps 3:1 on the selected and hovered sidebar rows (R-05)', () => {
  const ring = token('ring'), side = token('surface-raised');
  // R3b 选中态对标 Orca：worktree-sidebar-accent(#353535) 70% over the sidebar surface
  const selected = over(token('worktree-sidebar-accent'), 0.70, side); // .t-row[aria-selected="true"]
  const hover = over(token('secondary'), 0.40, side);     // .t-row:hover
  for (const [name, bg] of [['sidebar', side], ['selected row', selected], ['hovered row', hover], ['pane', token('pane')]]) {
    assert.ok(ratio(ring, bg) >= 3, `--ring on ${name}: ${ratio(ring, bg).toFixed(2)}:1`);
  }
  // The rules the arithmetic above models.
  assert.match(CSS, /\.t-row\[aria-selected="true"\] \{\s*background: color-mix\(in oklab, var\(--worktree-sidebar-accent\) 70%, transparent\);/);
  assert.match(CSS, /\.t-row:hover \{ background: color-mix\(in srgb, var\(--secondary\) 40%, transparent\); \}/);
  // FT38-01: the width is --ring-w (2 px, 3 px under 「增加对比度」).
  assert.match(CSS, /\.t-row:focus-visible \{ outline: var\(--ring-w\) solid var\(--ring\);/);
  assert.match(CSS, /:root \{[^}]*--ring-w:\s*2px/);
});

test('an error indicator is a glyph, not a dot that differs from idle only by color (R-04)', () => {
  assert.doesNotMatch(CSS, /\.st\.error::before/, 'no red dot for error');
  assert.match(CSS, /\.st\.error \{ color: var\(--agent-error\); \}/);
  // The glyph comes from the shared shape table (status-words.js, FT112-02).
  assert.equal(statusShape('error'), 'warn');
  const js = fs.readFileSync(path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'js', 'terminals.js'), 'utf8');
  assert.match(js, /const shape = statusShape\(stClass\(s\), s\);/);
  assert.ok(ratio(token('agent-error'), token('surface-raised')) >= 3, 'error glyph on the sidebar ≥ 3:1');
});

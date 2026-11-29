// A color written straight into a rule shows the same on every appearance, so
// it is the one thing the light set cannot repair. Colors live in tokens
// (:root in app.css, overridden in theme-light.css); a rule uses var(--...).
// What may still be spelled out is transparency in a mask or a transparent
// border, which carries no hue; the fallback of a var() whose token exists
// (image-diff.css is shared with the VS Code webview, which has no tokens);
// and the ink of marks drawn on top of an image, which is the image's, not the
// appearance's.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { appCss, darkRoot, lightRoot, tokenTable, reader, stateSurfaces, stateWashes, mix, ratio } from './contrast-helpers.mjs';

const CSS = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'css');
const LITERAL = /#[0-9a-fA-F]{3,8}\b|\brgba?\(|\bhsla?\(/;
const HUELESS = /^(?:#0{3,4}|#000|#00000000)$/;
// Divider, handle and caption chips sit on the user's picture in image-diff.css.
const ON_IMAGE = { 'image-diff.css': /^\.imgdiff-(?:divider|divider-handle|tag)$/ };

const tokenNames = (css, root) => {
  const block = css.replace(/\/\*[\s\S]*?\*\//g, '').match(new RegExp(`${root.replace(/[[\]'.]/g, '\\$&')}\\s*\\{([^}]*)\\}`));
  return new Set([...block[1].matchAll(/(--[\w-]+)\s*:/g)].map((m) => m[1]));
};
const DARK_TOKENS = tokenNames(fs.readFileSync(path.join(CSS, 'app.css'), 'utf8'), ':root');
// var(--known, fallback) reads the token on every page that defines it.
const withoutFallbacks = (value) => value.replace(/var\((--[\w-]+),\s*[^()]*\)/g, (all, name) => (DARK_TOKENS.has(name) ? `var(${name})` : all));

// [selector, property, value] of every declaration outside a token block.
function declarations(css) {
  const out = [];
  const text = css.replace(/\/\*[\s\S]*?\*\//g, '');
  for (const m of text.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    const selector = m[1].trim();
    if (/^(?::root|html\[)/.test(selector)) continue;
    for (const d of m[2].split(';')) {
      const i = d.indexOf(':');
      if (i > 0) out.push([selector, d.slice(0, i).trim(), d.slice(i + 1).trim()]);
    }
  }
  return out;
}

test('no stylesheet spells a color outside the token blocks', () => {
  const offenders = [];
  for (const file of fs.readdirSync(CSS).filter((f) => f.endsWith('.css'))) {
    for (const [selector, prop, value] of declarations(fs.readFileSync(path.join(CSS, file), 'utf8'))) {
      const spelled = withoutFallbacks(value);
      if (!LITERAL.test(spelled)) continue;
      if (/mask-image$/.test(prop)) continue;
      if (ON_IMAGE[file]?.test(selector)) continue;
      const literals = spelled.match(new RegExp(LITERAL.source, 'g'));
      if (literals.every((l) => HUELESS.test(l))) continue;
      offenders.push(`${file}: ${selector} { ${prop}: ${value} }`);
    }
  }
  assert.deepEqual(offenders, []);
});

test('every token the light set overrides exists in the dark set', () => {
  const dark = DARK_TOKENS;
  const light = tokenNames(fs.readFileSync(path.join(CSS, 'theme-light.css'), 'utf8'), ":root[data-theme='light']");
  assert.deepEqual([...light].filter((t) => !dark.has(t)), []);
});

const table = tokenTable(darkRoot);
const light = reader(lightRoot, reader(darkRoot));
const surfaces = stateSurfaces(light);
// Token families define the role. Waiting and idle hues color status glyphs;
// waiting labels use the dedicated -text token. Error also colors small text.
// Add/del color small diff counts. Categorical chart colors have their own
// surface and glyph checks in contrast-light.test.mjs.
const roles = [...table.keys()].filter((n) => /^(?:agent-|status-|destructive$|data-(?:add|del)$)/.test(n));
const washes = stateWashes(light, roles, surfaces);
for (const name of roles) {
  const glyph = /^agent-(?:question|idle)$/.test(name);
  const min = glyph ? 3 : 4.5;
  test(`light: --${name} on token-derived surfaces ≥ ${min}:1`, () => {
    const gaps = [];
    const backgrounds = [...surfaces, ...washes.filter(([fg]) => fg === name).map(([, label, bg]) => [label, bg])];
    for (const [surface, bg] of backgrounds) {
      const actual = ratio(light(name), bg);
      if (actual < min) gaps.push(`${surface} ${bg} = ${actual.toFixed(3)} < ${min}`);
    }
    assert.deepEqual(gaps, [], `--${name} ${light(name)}:\n${gaps.join('\n')}`);
  });
}

test('light: the idle dot fill keeps 3:1 after its opacity is applied', () => {
  const fill = appCss.match(/\.st\.idle::before\s*\{[^}]*background:\s*color-mix\(in srgb, var\(--([\w-]+)\) (var\(--([\w-]+)\)|[\d.]+%), transparent\)/);
  assert.ok(fill, 'missing idle fill');
  const alpha = parseFloat(tokenTable(lightRoot).get(fill[3]) ?? table.get(fill[3]) ?? fill[2]) / 100;
  for (const [surface, bg] of surfaces) {
    const actual = ratio(mix(light(fill[1]), alpha, bg), bg);
    assert.ok(actual >= 3, `${surface}: idle ${actual.toFixed(3)} < 3`);
  }
});

// UN-L:or_color: every custom property a stylesheet reads is defined somewhere:
// in a stylesheet (`--x:`) or set by page code (style.setProperty('--x') or a
// `style: { '--x': … }` object). An undefined one silently paints nothing
// (images.css --panel-background, browser.css --shadow-lg).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const WEB = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..');
const read = (dir, ext) => fs.readdirSync(path.join(WEB, dir), { recursive: true }).filter((f) => f.endsWith(ext)).map((f) => fs.readFileSync(path.join(WEB, dir, f), 'utf8'));
const css = read('css', '.css').map((t) => t.replace(/\/\*[\s\S]*?\*\//g, '')).join('\n');
const js = read('js', '.js').join('\n');

test('no stylesheet reads an undefined custom property', () => {
  const defined = new Set([
    ...[...css.matchAll(/(--[\w-]+)\s*:/g)].map((m) => m[1]),
    ...[...js.matchAll(/setProperty\(\s*['"`](--[\w-]+)/g)].map((m) => m[1]),
    ...[...js.matchAll(/['"](--[\w-]+)['"]\s*:/g)].map((m) => m[1]),
  ]);
  const used = new Set([...css.matchAll(/var\(\s*(--[\w-]+)/g)].map((m) => m[1]));
  assert.deepEqual([...used].filter((v) => !defined.has(v)).sort(), []);
});

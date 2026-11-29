// A button that starts hidden must have its name from the moment it is
// created (HIDDEN-BTN-SCAN). Four times a hidden button got its aria-label or
// text only in its first paint (trust-notice, tile-join, bw-problems,
// bw-demo-steps-btn); until then the page held a nameless button, which only
// the e2e scripts' 「所有按钮都有可读名称」 caught, after a merge.
//
// Scanned: every `h('button…', {…})` in web/js whose attributes say
// `hidden: <anything but false>`, or that is assigned and hidden by the very
// next statement (`x = h('button…', …); x.hidden = …`). Its name is an
// 'aria-label' / 'aria-labelledby' / title / text attribute, or a child that
// carries text (see hasText): what the e2e check reads (aria-label, text,
// title).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { parenBody, splitArgs } from './support/page-commands.mjs';

const JS = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../js');

// Comments blanked to spaces (same offsets), so an apostrophe in one does
// not open a string for the call readers.
function blankComments(src) {
  let out = '';
  let quote = null;
  for (let i = 0; i < src.length; i++) {
    const c = src[i];
    if (quote) {
      out += c;
      if (c === '\\') { out += src[++i] ?? ''; continue; }
      if (c === quote) quote = null;
      continue;
    }
    if (c === "'" || c === '"' || c === '`') { quote = c; out += c; continue; }
    if (c === '/' && src[i + 1] === '/') {
      while (i < src.length && src[i] !== '\n') { out += ' '; i++; }
      out += src[i] ?? '';
      continue;
    }
    if (c === '/' && src[i + 1] === '*') {
      const end = src.indexOf('*/', i + 2);
      const stop = end < 0 ? src.length : end + 2;
      out += src.slice(i, stop).replace(/[^\n]/g, ' ');
      i = stop - 1;
      continue;
    }
    out += c;
  }
  return out;
}
// The top-level `key: value` pairs of an object literal's inner text; quoted
// keys ('aria-label') unquoted. Shorthand and spread entries are left out.
function props(inner) {
  const out = new Map();
  for (const part of splitArgs(inner)) {
    const m = part.match(/^(['"]?)([\w$-]+)\1\s*:\s*([\s\S]*)$/);
    if (m) out.set(m[2], m[3].trim());
  }
  return out;
}

const isLiteral = (expr) => /^(['"`])[\s\S]*\1$/.test(expr);
const emptyLiteral = (expr) => /^(['"`])\s*\1$/.test(expr);
// A name expression that cannot be empty when it is written as one.
const naming = (expr) => expr !== null && expr !== '' && !emptyLiteral(expr) && !/^(null|undefined|false)$/.test(expr);

// Whether a child expression puts text into the button: a non-empty literal,
// an h(…) call with text (its text attribute or a child, recursively), or a
// variable/property this file assigns such a call to (`this.label = h('span',
// '…')` passed as `this.label`).
function hasText(expr, src, depth = 0) {
  expr = expr.trim();
  if (isLiteral(expr)) return !emptyLiteral(expr);
  if (depth > 4) return false;
  if (/^h\(/.test(expr)) {
    const [, attrs = '', ...kids] = splitArgs(parenBody(expr, 1));
    const obj = attrs.startsWith('{') && attrs.endsWith('}') ? props(attrs.slice(1, -1)) : null;
    if (obj && naming(obj.get('text') ?? null)) return true;
    return (obj ? kids : [attrs, ...kids]).some((k) => hasText(k, src, depth + 1));
  }
  if (/^[\w$]+(\.[\w$]+)*$/.test(expr)) {
    const name = expr.replace(/[.$]/g, '\\$&');
    for (const m of src.matchAll(new RegExp(`(?:^|[^\\w$.])${name}\\s*=\\s*h\\(`, 'g'))) {
      const open = m.index + m[0].length - 1;
      if (hasText('h(' + parenBody(src, open) + ')', src, depth + 1)) return true;
    }
  }
  return false;
}

// Hidden buttons in `src` created without a name: [{ line, call }].
export function unnamedHiddenButtons(src) {
  src = blankComments(src);
  const out = [];
  for (const m of src.matchAll(/(?:^|[^\w$.])h\(\s*(['"])button(?:[.#][\w-]+)*\1/g)) {
    const open = m.index + m[0].indexOf('h(') + 1;
    const body = parenBody(src, open);
    const [, attrs = '', ...kids] = splitArgs(body);
    const obj = attrs.startsWith('{') && attrs.endsWith('}') ? props(attrs.slice(1, -1)) : null;
    const hiddenAttr = obj?.get('hidden') ?? null;
    let hidden = hiddenAttr !== null && hiddenAttr !== 'false';
    if (!hidden) {
      // `x = h('button…', …);` hidden by the statement right after it.
      const target = src.slice(0, m.index + 1).match(/([\w$.]+)\s*=\s*$/)?.[1];
      const after = src.slice(open + body.length + 2).match(/^\s*;?\s*([\w$.]+)\.hidden\s*=\s*([^;\n]+)/);
      hidden = !!target && !!after && after[1] === target && after[2].trim() !== 'false';
    }
    if (!hidden) continue;
    const children = obj === null ? [attrs, ...kids] : kids;
    const named = (obj !== null && ['aria-label', 'aria-labelledby', 'title', 'text'].some((k) => naming(obj.get(k) ?? null)))
      || children.some((k) => hasText(k, src));
    if (!named) out.push({ line: src.slice(0, open).split('\n').length, call: ('h(' + body + ')').replace(/\s+/g, ' ').slice(0, 160) });
  }
  return out;
}

test('every hidden button in web/js is named when it is created', () => {
  const offenders = [];
  let scanned = 0;
  const walk = (dir) => {
    for (const e of fs.readdirSync(dir, { withFileTypes: true })) {
      const p = path.join(dir, e.name);
      if (e.isDirectory()) walk(p);
      else if (e.name.endsWith('.js')) {
        const src = fs.readFileSync(p, 'utf8');
        scanned += (src.match(/h\(\s*['"]button/g) || []).length;
        for (const o of unnamedHiddenButtons(src)) offenders.push(`${path.relative(JS, p)}:${o.line} ${o.call}`);
      }
    }
  };
  walk(JS);
  assert.ok(scanned > 100, `scanned ${scanned} button calls`);
  assert.deepEqual(offenders, [], 'hidden buttons without an aria-label or text at creation:\n' + offenders.join('\n'));
});

test('the scan tells named from unnamed hidden buttons', () => {
  const cases = [
    // hidden by its attributes
    [`h('button.x', { type: 'button', hidden: true, onclick: f }, icon('a'), h('span'))`, 1],
    [`h('button.x', { hidden: !ready, onclick: f })`, 1],
    [`h('button', { hidden: true, 'aria-label': '' })`, 1],
    [`h('button.x', { hidden: true, 'aria-label': '加入平铺' }, icon('a'))`, 0],
    [`h('button.x', { hidden: true, 'aria-label': label(n) })`, 0],
    [`h('button.x', { hidden: true, 'aria-labelledby': 'lbl' })`, 0],
    [`h('button.x', { hidden: true, text: name })`, 0],
    [`h('button.x', { hidden: true, title: '审阅这个 Agent 的改动' }, icon('a'))`, 0],
    [`h('button.x', { hidden: true, title: '' }, icon('a'))`, 1],
    [`h('button.x', { hidden: true }, '网页报错')`, 0],
    [`h('button.x', { hidden: true }, \`查看 \${n} 步\`)`, 0],
    [`h('button.x', { hidden: false })`, 0],
    // hidden right after it is created
    [`const b = h('button.x', { onclick: f }, icon('a'));\nb.hidden = true;`, 1],
    [`this.btn = h('button.x', { onclick: f }); this.btn.hidden = !open;`, 1],
    [`const b = h('button.x', { 'aria-label': '更多' });\nb.hidden = true;`, 0],
    [`const b = h('button.x', { onclick: f });\nother.hidden = true;`, 0],
    // text from an element child: inline, or a variable/property made with text
    [`h('button.x', { hidden: true }, h('span', '更多'))`, 0],
    [`const t = h('span', '正在操作');\nh('button.x', { hidden: true }, h('span.dot'), t)`, 0],
    [`this.t = h('span', 'Agent 正在操作');\nthis.b = h('button.x', { hidden: true }, h('span.dot'), this.t);`, 0],
    [`h('button.x', { hidden: true }, h('span.dot'))`, 1],
    [`const t = h('span');\nh('button.x', { hidden: true }, t)`, 1],
    [`h('button.x', { hidden: true }, unknown)`, 1],
    // not hidden: a visible nameless button is the e2e scripts' job
    [`h('button.x', { onclick: f }, icon('a'))`, 0],
  ];
  for (const [src, n] of cases) assert.equal(unnamedHiddenButtons(src).length, n, src);
});

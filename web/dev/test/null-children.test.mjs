// node --test web/dev/test/  — WOW-01: native append/replaceChildren write a
// null child as the text "null". A child that may be empty goes through
// util.js put() (h()'s skip rule); this scan keeps it that way in web/js.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
const walk = (dir) => fs.readdirSync(path.join(ROOT, dir), { withFileTypes: true }).flatMap((e) => {
  const p = path.join(dir, e.name);
  return e.isDirectory() ? walk(p) : p.endsWith('.js') ? [p] : [];
});

// The top-level arguments of the call whose '(' is at i: strings, templates
// and comments are skipped, a nested call or literal counts as its brackets.
function topArgs(s, i) {
  const args = [];
  let depth = 0, cur = '';
  for (let j = i + 1; j < s.length; j++) {
    const c = s[j];
    if (c === "'" || c === '"' || c === '`') {
      let k = j + 1;
      while (k < s.length && s[k] !== c) k += s[k] === '\\' ? 2 : 1;
      if (!depth) cur += c + c; // the literal's text never matters here
      j = k; continue;
    }
    if (c === '/' && s[j + 1] === '/') { j = s.indexOf('\n', j); continue; }
    if (c === '/' && s[j + 1] === '*') { j = s.indexOf('*/', j) + 1; continue; }
    if ('([{'.includes(c)) { if (!depth) cur += c; depth++; continue; }
    if (')]}'.includes(c)) {
      if (!depth) { args.push(cur); return args; }
      if (!--depth) cur += c;
      continue;
    }
    if (depth) continue; // inside a nested call or literal: opaque
    if (c === ',') { args.push(cur); cur = ''; } else cur += c;
  }
  return args;
}

// An argument that can be null/undefined/false: `c ? x : null` or `c && x`.
const emptyable = (arg) => /:\s*(null|undefined|false)\s*$/.test(arg.trim()) || (/&&/.test(arg) && !/(^|[^?])\?(?![.?])/.test(arg));

function nullChildren(src) {
  const out = [];
  for (const m of src.matchAll(/\.(append|prepend|replaceChildren|after|before)\(/g)) {
    if (topArgs(src, m.index + m[0].length - 1).some(emptyable)) out.push(src.slice(0, m.index).split('\n').length);
  }
  return out;
}

test('no native append-family call in web/js gets a child that can be null', () => {
  const bad = walk('web/js').flatMap((f) => nullChildren(fs.readFileSync(path.join(ROOT, f), 'utf8')).map((l) => `${f}:${l}`));
  assert.deepEqual(bad, [], 'use put(el, ...kids) from util.js for these');
});

test('the scan flags what renders "null" and passes what does not', () => {
  for (const [src, n] of [
    ["el.append(h('a'), ok ? h('b') : null);", 1],
    ['el.replaceChildren(\n  x,\n  y ? z : undefined);', 1],
    ['el.before(on && node);', 1],
    ["el.append(a ? b : '', c && d ? e : '');", 0], // '' renders nothing
    ["el.append(h('p', x ? y : null), f(a, b ? c : null));", 0], // inside h()/a call
    ["el.append('a, b ? c : null', `${x ? y : null}`);", 0], // literal text
    ['put(el, ok ? x : null);', 0],
  ]) assert.equal(nullChildren(src).length, n, src);
});

test('put() replaces the children and skips null, undefined and false', async () => {
  globalThis.navigator ??= { platform: 'Linux' };
  class Node {}
  globalThis.Node = Node;
  globalThis.document = { createTextNode: (t) => Object.assign(new Node(), { text: t }) };
  const { put } = await import('../../js/util.js');
  const kids = [];
  const el = { replaceChildren: () => { kids.length = 0; }, append: (k) => kids.push(k) };
  kids.push('old');
  const b = new Node();
  assert.equal(put(el, 'a', null, undefined, false, [b, null, 0]), el);
  assert.deepEqual(kids.map((k) => k.text ?? k), ['a', b, '0']);
});

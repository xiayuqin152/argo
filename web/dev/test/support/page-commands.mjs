// Every page command registration, read from the web/js sources: id, file,
// line and its Mac key specs. Shared by shortcut-conflicts.test.mjs and
// guide.test.mjs (the 使用说明 must only name commands that exist). The
// small call/argument readers are shared by hidden-button-names.test.mjs.
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../../..');

// Text inside the parentheses that start at `open`.
export function parenBody(src, open) {
  let depth = 0;
  let quote = null;
  for (let i = open; i < src.length; i++) {
    const c = src[i];
    if (quote) {
      if (c === '\\') { i++; continue; }
      if (c === quote) quote = null;
      continue;
    }
    if (c === "'" || c === '"' || c === '`') { quote = c; continue; }
    if (c === '(') depth++;
    else if (c === ')') {
      depth--;
      if (depth === 0) return src.slice(open + 1, i);
    }
  }
  throw new Error('unbalanced parentheses');
}

// Split top-level arguments. Template literals count as one quoted string
// (none of the scanned ones nest a backtick or an unbalanced brace).
export function splitArgs(text) {
  const args = [];
  let depth = 0;
  let quote = null;
  let start = 0;
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (quote) {
      if (c === '\\') { i++; continue; }
      if (c === quote) quote = null;
      continue;
    }
    if (c === "'" || c === '"' || c === '`') { quote = c; continue; }
    if (c === '(' || c === '[' || c === '{') depth++;
    else if (c === ')' || c === ']' || c === '}') depth--;
    else if (c === ',' && depth === 0) { args.push(text.slice(start, i)); start = i + 1; }
  }
  args.push(text.slice(start));
  return args.map((s) => s.trim());
}

// The value expression of a top-level property inside an object literal's
// inner text ("key: …" up to the next top-level comma).
export function propValue(inner, prop) {
  let depth = 0;
  let quote = null;
  for (let i = 0; i < inner.length; i++) {
    const c = inner[i];
    if (quote) {
      if (c === '\\') { i++; continue; }
      if (c === quote) quote = null;
      continue;
    }
    if (c === "'" || c === '"' || c === '`') { quote = c; continue; }
    if (c === '(' || c === '[' || c === '{') { depth++; continue; }
    if (c === ')' || c === ']' || c === '}') { depth--; continue; }
    if (depth !== 0 || !inner.startsWith(prop + ':', i)) continue;
    if (/[\w$]/.test(inner[i - 1] || '')) continue;
    let j = i + prop.length + 1;
    let d = 0;
    let q = null;
    for (; j < inner.length; j++) {
      const ch = inner[j];
      if (q) {
        if (ch === '\\') { j++; continue; }
        if (ch === q) q = null;
        continue;
      }
      if (ch === "'" || ch === '"' || ch === '`') { q = ch; continue; }
      if (ch === '(' || ch === '[' || ch === '{') d++;
      else if (ch === ')' || ch === ']' || ch === '}') d--;
      else if (ch === ',' && d === 0) break;
    }
    return inner.slice(i + prop.length + 1, j).trim();
  }
  return null;
}

// A key expression on the Mac: literal, array of literals, isMac ternary
// (Mac branch) or cmdblocks' `key('ArrowUp')` helper. `Mod+${n}` expands over
// the 1…9 tab loop in main.js.
function keySpecs(expr) {
  if (!expr) return [];
  expr = expr.trim();
  if (!expr || expr === 'undefined') return [];
  const tern = expr.match(/^isMac\s*\?\s*(['"`])([^'"`]*)\1\s*:\s*(['"`])([^'"`]*)\3$/s);
  if (tern) return [tern[2]];
  if (expr.startsWith('[')) {
    return [...expr.matchAll(/(['"`])((?:\\.|(?!\1)[^\\])*)\1/g)].flatMap((m) => expand(unescape(m[2])));
  }
  // A literal may hold the other quote kinds ('Mod+Ctrl+`' is focusTerminal).
  const lit = expr.match(/^(['"`])((?:\\.|(?!\1)[^\\])*)\1$/s);
  if (lit) return expand(unescape(lit[2]));
  const helper = expr.match(/^key\(\s*(['"])([^'"]+)\1\s*(,\s*true\s*)?\)$/);
  if (helper) return [(helper[3] ? 'Mod+Shift+' : 'Mod+') + helper[2]]; // cmdblocks: Mod (⇧ with shift) on the Mac
  return []; // an object, a variable, a function call: no shortcut here
}
// A JS or Swift string literal's value for the keys used here: 'Mod+Ctrl+\\'
// and "\\" in the source are the key \ (⌃⌘\, ⌘\).
export const unescape = (text) => text.replace(/\\(.)/g, '$1');
function expand(spec) {
  if (/^Mod\+\$\{n\}$/.test(spec)) return Array.from({ length: 9 }, (_, i) => 'Mod+' + (i + 1));
  return [spec];
}

// Page registrations ({file, line, id, specs, title}; title null when
// computed): `register('id', {… key: …})` (also `env.register`) and
// the `C(id, title, run, key, extra)` helper used by main.js / review.js.
export function pageRegistrations() {
  const out = [];
  const walk = (dir) => {
    for (const e of fs.readdirSync(dir, { withFileTypes: true })) {
      const p = path.join(dir, e.name);
      if (e.isDirectory()) walk(p);
      else if (e.name.endsWith('.js')) scan(p);
    }
  };
  const lineOf = (src, idx) => src.slice(0, idx).split('\n').length;
  const add = (file, src, idx, id, specs, title) => out.push({ file, line: lineOf(src, idx), id, specs, title });

  const scan = (full) => {
    const src = fs.readFileSync(full, 'utf8');
    const file = path.relative(REPO, full);
    for (const m of src.matchAll(/(?:^|[^\w$])(?:env\.)?register\(\s*'([^']+)'/g)) {
      const open = m.index + m[0].indexOf('register') + 'register'.length;
      const args = splitArgs(parenBody(src, open));
      const obj = args[1] || '';
      if (!obj.startsWith('{') || !obj.endsWith('}')) continue;
      add(file, src, m.index, m[1], keySpecs(propValue(obj.slice(1, -1), 'key')), literal(propValue(obj.slice(1, -1), 'title')));
    }
    for (const m of src.matchAll(/(?:^|[^\w$.])C\(/g)) {
      const open = m.index + m[0].length - 1;
      const args = splitArgs(parenBody(src, open));
      const idText = (args[0] || '').trim();
      // main.js's C takes the key as its 4th argument; review.js's C takes
      // an options object there, with the key inside it.
      const fourth = args[3] || '';
      const keyText = fourth.startsWith('{') && fourth.endsWith('}') ? propValue(fourth.slice(1, -1), 'key') || '' : fourth;
      // main.js's `for (let n = 1; n <= 9; n++) C(`focusTab${n}`, …)`:
      // walk the loop so each tab id pairs with its own digit.
      if (idText.includes('${n}')) {
        for (let n = 1; n <= 9; n++) {
          const id = idText.replace(/\$\{n\}/g, String(n)).replace(/^['"`]|['"`]$/g, '');
          add(file, src, m.index, id, keySpecs(keyText.replace(/\$\{n\}/g, String(n))), literal(loopTitle(args[1] || '', n)));
        }
        continue;
      }
      const ids = idExpr(idText);
      if (!ids.length) continue;
      const specs = keySpecs(keyText);
      for (const id of ids) add(file, src, m.index, id, specs, literal(args[1]));
    }
  };
  walk(path.join(REPO, 'web/js'));
  return out;
}
// The loop's title for tab n: the expression with ${n} filled in, or the
// chosen side of an `n < K ? a : b` (⌘9 is 「最后一个」, FT58-04).
function loopTitle(expr, n) {
  const t = expr.trim().match(/^n\s*<\s*(\d+)\s*\?\s*((['"`]).*?\3)\s*:\s*((['"`]).*?\5)$/s);
  const pick = t ? (n < Number(t[1]) ? t[2] : t[4]) : expr;
  return pick.replace(/\$\{n\}/g, String(n));
}
// A plain string literal's text, else null (a computed title).
function literal(expr) {
  const m = String(expr || '').trim().match(/^(['"`])([^'"`\\$]*)\1$/s);
  return m ? m[2] : null;
}
function idExpr(expr) {
  const lit = expr.match(/^'([^']+)'$/);
  return lit ? [lit[1]] : [];
}


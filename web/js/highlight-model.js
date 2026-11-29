// Small syntax tokenizer for fenced code in file previews. Pure and
// node-testable: highlight(code, lang) returns [{t, c}] where c is a CSS class
// ('' for plain text) and joining `t` reproduces the input byte for byte.
// Only a handful of languages a document's fences actually use; an unknown
// language stays one plain run.

const JS = new Set('await break case catch class const continue debugger default delete do else export extends finally for from function get if import in instanceof let new of return set static super switch this throw try typeof var void while with yield async true false null undefined'.split(' '));
const GO = new Set('break case chan const continue default defer else fallthrough for func go goto if import interface map package range return select struct switch type var true false nil iota'.split(' '));
const PY = new Set('and as assert async await break class continue def del elif else except finally for from global if import in is lambda nonlocal not or pass raise return try while with yield True False None'.split(' '));
const SH = new Set('case do done elif else esac fi for function if in select then time until while export local readonly declare source alias unset true false'.split(' '));
const JSON_WORDS = new Set(['true', 'false', 'null']);

const FAMILY = {
  js: 'js', javascript: 'js', ts: 'js', typescript: 'js', jsx: 'js', tsx: 'js', mjs: 'js', cjs: 'js', node: 'js',
  json: 'json', jsonc: 'json',
  go: 'go', golang: 'go',
  py: 'py', python: 'py',
  sh: 'sh', bash: 'sh', zsh: 'sh', shell: 'sh', console: 'sh',
  html: 'html', htm: 'html', xml: 'html', svg: 'html', vue: 'html',
  css: 'css', scss: 'css', less: 'css',
};

export function highlight(code, lang) {
  const src = String(code ?? '');
  const family = FAMILY[String(lang || '').toLowerCase()];
  if (!family) return src ? [{ t: src, c: '' }] : [];
  if (family === 'html') return scanHTML(src);
  if (family === 'py') return scanCLike(src, PY, { hash: true, triple: true });
  if (family === 'sh') return scanCLike(src, SH, { hash: true, backtick: true });
  if (family === 'css') return scanCSS(src);
  return scanCLike(src, family === 'json' ? JSON_WORDS : family === 'go' ? GO : JS, { backtick: true });
}

function scanner(src) {
  const out = [];
  let buf = '';
  const flush = () => { if (buf) { out.push({ t: buf, c: '' }); buf = ''; } };
  return {
    out, src,
    plain: (ch) => { buf += ch; },
    take: (text, c = '') => { flush(); if (text) out.push({ t: text, c }); },
    done: () => { flush(); return out; },
  };
}

const isWord = (c) => /[\w$]/.test(c || '');

// The C-like family: JS/TS, Go, JSON, Python and shell. Python adds # comments
// and triple-quoted strings; shell adds # comments when the # starts a word.
function scanCLike(src, words, { hash = false, triple = false, backtick = false } = {}) {
  const s = scanner(src);
  const n = src.length;
  let i = 0;
  while (i < n) {
    const c = src[i], next = src[i + 1];
    if (c === '/' && next === '/') {
      const end = src.indexOf('\n', i);
      const j = end < 0 ? n : end;
      s.take(src.slice(i, j), 'com'); i = j; continue;
    }
    if (c === '/' && next === '*') {
      const end = src.indexOf('*/', i + 2);
      const j = end < 0 ? n : end + 2;
      s.take(src.slice(i, j), 'com'); i = j; continue;
    }
    if (hash && c === '#' && (i === 0 || /\s/.test(src[i - 1]))) {
      const end = src.indexOf('\n', i);
      const j = end < 0 ? n : end;
      s.take(src.slice(i, j), 'com'); i = j; continue;
    }
    if (triple && (src.startsWith("'''", i) || src.startsWith('"""', i))) {
      const mark = src.slice(i, i + 3);
      const end = src.indexOf(mark, i + 3);
      const j = end < 0 ? n : end + 3;
      s.take(src.slice(i, j), 'str'); i = j; continue;
    }
    if (c === '"' || c === "'" || (backtick && c === '`')) {
      let j = i + 1;
      while (j < n) {
        if (src[j] === '\\') { j += 2; continue; }
        if (src[j] === c) { j++; break; }
        j++;
      }
      s.take(src.slice(i, j), 'str'); i = j; continue;
    }
    if (c >= '0' && c <= '9' && !isWord(src[i - 1])) {
      let j = i + 1;
      while (j < n && /[0-9a-fA-FxXoObB_.eE+-]/.test(src[j])) {
        if ((src[j] === '+' || src[j] === '-') && !/[eE]/.test(src[j - 1])) break;
        j++;
      }
      s.take(src.slice(i, j), 'num'); i = j; continue;
    }
    if (/[A-Za-z_$]/.test(c)) {
      let j = i + 1;
      while (j < n && isWord(src[j])) j++;
      const w = src.slice(i, j);
      s.take(w, words.has(w) ? 'kw' : ''); i = j; continue;
    }
    s.plain(c); i++;
  }
  return s.done();
}

// HTML/XML/SVG tags, attribute names, quoted values and comments. Text between
// tags stays plain (the renderer never injects markup from a document).
function scanHTML(src) {
  const s = scanner(src);
  const n = src.length;
  let i = 0;
  while (i < n) {
    if (src.startsWith('<!--', i)) {
      const end = src.indexOf('-->', i + 4);
      const j = end < 0 ? n : end + 3;
      s.take(src.slice(i, j), 'com'); i = j; continue;
    }
    if (src[i] === '<' && /[A-Za-z/!]/.test(src[i + 1] || '')) {
      let j = i + 1;
      if (src[j] === '/') j++;
      const start = j;
      while (j < n && /[\w:.-]/.test(src[j])) j++;
      s.take(src.slice(i, j), 'tag'); i = j;
      while (i < n && src[i] !== '>') {
        if (src.startsWith('/>', i)) break;
        const c = src[i];
        if (c === '"' || c === "'") {
          let k = i + 1;
          while (k < n && src[k] !== c) k++;
          const end = k < n ? k + 1 : n;
          s.take(src.slice(i, end), 'str'); i = end; continue;
        }
        if (/[\w:@.-]/.test(c)) {
          let k = i + 1;
          while (k < n && /[\w:@.-]/.test(src[k])) k++;
          s.take(src.slice(i, k), 'attr'); i = k; continue;
        }
        s.plain(c); i++;
      }
      if (src.startsWith('/>', i)) { s.take('/>', 'tag'); i += 2; }
      else if (src[i] === '>') { s.take('>', 'tag'); i++; }
      continue;
    }
    s.plain(src[i]); i++;
  }
  return s.done();
}

// CSS: comments, strings, numbers, at-rules and property names (an identifier
// followed by a colon inside a declaration).
function scanCSS(src) {
  const s = scanner(src);
  const n = src.length;
  let i = 0;
  while (i < n) {
    const c = src[i], next = src[i + 1];
    if (c === '/' && next === '*') {
      const end = src.indexOf('*/', i + 2);
      const j = end < 0 ? n : end + 2;
      s.take(src.slice(i, j), 'com'); i = j; continue;
    }
    if (c === '"' || c === "'") {
      let j = i + 1;
      while (j < n && src[j] !== c) j++;
      const end = j < n ? j + 1 : n;
      s.take(src.slice(i, end), 'str'); i = end; continue;
    }
    if (c === '@' && /[A-Za-z-]/.test(next || '')) {
      let j = i + 1;
      while (j < n && /[\w-]/.test(src[j])) j++;
      s.take(src.slice(i, j), 'kw'); i = j; continue;
    }
    if (c === '#' && /[0-9a-fA-F]/.test(next || '')) {
      let j = i + 1;
      while (j < n && /[0-9a-fA-F]/.test(src[j])) j++;
      s.take(src.slice(i, j), 'num'); i = j; continue;
    }
    if (c >= '0' && c <= '9' && !isWord(src[i - 1])) {
      let j = i + 1;
      while (j < n && /[\d.%a-zA-Z]/.test(src[j])) j++;
      s.take(src.slice(i, j), 'num'); i = j; continue;
    }
    if (/[A-Za-z-]/.test(c)) {
      let j = i + 1;
      while (j < n && /[\w-]/.test(src[j])) j++;
      if (src[j] === ':' && src[j + 1] !== ':') s.take(src.slice(i, j), 'attr');
      else s.take(src.slice(i, j), '');
      i = j; continue;
    }
    s.plain(c); i++;
  }
  return s.done();
}

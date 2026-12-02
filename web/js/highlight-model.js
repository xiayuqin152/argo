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

let MIN_KW_LEN = Infinity;
let MAX_KW_LEN = 0;
for (const set of [JS, GO, PY, SH, JSON_WORDS]) {
  for (const w of set) {
    if (w.length < MIN_KW_LEN) MIN_KW_LEN = w.length;
    if (w.length > MAX_KW_LEN) MAX_KW_LEN = w.length;
  }
}

const F_WORD = 1 << 0;
const F_IDENT_S = 1 << 1;
const F_NUM_CONT = 1 << 2;
const F_SPACE = 1 << 3;
const F_HTML_START = 1 << 4;
const F_HTML_TAG = 1 << 5;
const F_HTML_ATTR = 1 << 6;
const F_CSS_START = 1 << 7;
const F_CSS_IDENT = 1 << 8;
const F_HEX = 1 << 9;
const F_CSS_NUM = 1 << 10;

const CHAR = new Uint16Array(128);
for (let cc = 0; cc < 128; cc++) {
  const ch = String.fromCharCode(cc);
  let f = 0;
  if (/[\w$]/.test(ch)) f |= F_WORD;
  if (/[A-Za-z_$]/.test(ch)) f |= F_IDENT_S;
  if (/[0-9a-fA-FxXoObB_.eE+-]/.test(ch)) f |= F_NUM_CONT;
  if (/\s/.test(ch)) f |= F_SPACE;
  if (/[A-Za-z/!]/.test(ch)) f |= F_HTML_START;
  if (/[\w:.-]/.test(ch)) f |= F_HTML_TAG;
  if (/[\w:@.-]/.test(ch)) f |= F_HTML_ATTR;
  if (/[A-Za-z-]/.test(ch)) f |= F_CSS_START;
  if (/[\w-]/.test(ch)) f |= F_CSS_IDENT;
  if (/[0-9a-fA-F]/.test(ch)) f |= F_HEX;
  if (/[\d.%a-zA-Z]/.test(ch)) f |= F_CSS_NUM;
  CHAR[cc] = f;
}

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

function isWordAt(src, idx) {
  if (idx < 0 || idx >= src.length) return false;
  const cc = src.charCodeAt(idx);
  return cc < 128 && (CHAR[cc] & F_WORD) !== 0;
}

function isSpaceAt(src, idx) {
  const cc = src.charCodeAt(idx);
  return cc < 128 ? (CHAR[cc] & F_SPACE) !== 0 : /\s/.test(src[idx]);
}

// The C-like family: JS/TS, Go, JSON, Python and shell. Python adds # comments
// and triple-quoted strings; shell adds # comments when the # starts a word.
function scanCLike(src, words, { hash = false, triple = false, backtick = false } = {}) {
  const out = [];
  const n = src.length;
  let plainStart = 0;
  const emit = (start, end, c) => {
    if (start > plainStart) out.push({ t: src.slice(plainStart, start), c: '' });
    if (end > start) out.push({ t: src.slice(start, end), c });
    plainStart = end;
  };
  let i = 0;
  while (i < n) {
    const cc = src.charCodeAt(i);
    const next = src.charCodeAt(i + 1);
    if (cc === 47 && next === 47) {
      const end = src.indexOf('\n', i);
      const j = end < 0 ? n : end;
      emit(i, j, 'com'); i = j; continue;
    }
    if (cc === 47 && next === 42) {
      const end = src.indexOf('*/', i + 2);
      const j = end < 0 ? n : end + 2;
      emit(i, j, 'com'); i = j; continue;
    }
    if (hash && cc === 35 && (i === 0 || isSpaceAt(src, i - 1))) {
      const end = src.indexOf('\n', i);
      const j = end < 0 ? n : end;
      emit(i, j, 'com'); i = j; continue;
    }
    if (triple && ((cc === 39 && next === 39 && src.charCodeAt(i + 2) === 39) || (cc === 34 && next === 34 && src.charCodeAt(i + 2) === 34))) {
      const mark = cc === 39 ? "'''" : '"""';
      const end = src.indexOf(mark, i + 3);
      const j = end < 0 ? n : end + 3;
      emit(i, j, 'str'); i = j; continue;
    }
    if (cc === 34 || cc === 39 || (backtick && cc === 96)) {
      let j = i + 1;
      while (j < n) {
        const cj = src.charCodeAt(j);
        if (cj === 92) { j += 2; continue; }
        if (cj === cc) { j++; break; }
        j++;
      }
      const end = j > n ? n : j;
      emit(i, end, 'str'); i = end; continue;
    }
    if (cc >= 48 && cc <= 57 && !isWordAt(src, i - 1)) {
      let j = i + 1;
      while (j < n) {
        const cj = src.charCodeAt(j);
        if (cj >= 128 || (CHAR[cj] & F_NUM_CONT) === 0) break;
        if (cj === 43 || cj === 45) {
          const prev = src.charCodeAt(j - 1);
          if (prev !== 101 && prev !== 69) break;
        }
        j++;
      }
      emit(i, j, 'num'); i = j; continue;
    }
    if (cc < 128 && (CHAR[cc] & F_IDENT_S) !== 0) {
      let j = i + 1;
      while (j < n) {
        const cj = src.charCodeAt(j);
        if (cj >= 128 || (CHAR[cj] & F_WORD) === 0) break;
        j++;
      }
      const len = j - i;
      if (len >= MIN_KW_LEN && len <= MAX_KW_LEN) {
        const w = src.slice(i, j);
        if (words.has(w)) {
          if (i > plainStart) out.push({ t: src.slice(plainStart, i), c: '' });
          out.push({ t: w, c: 'kw' });
          plainStart = j;
        }
      }
      i = j; continue;
    }
    i++;
  }
  if (plainStart < n) out.push({ t: src.slice(plainStart, n), c: '' });
  return out;
}

// HTML/XML/SVG tags, attribute names, quoted values and comments. Text between
// tags stays plain (the renderer never injects markup from a document).
function scanHTML(src) {
  const out = [];
  const n = src.length;
  let plainStart = 0;
  const emit = (start, end, c) => {
    if (start > plainStart) out.push({ t: src.slice(plainStart, start), c: '' });
    if (end > start) out.push({ t: src.slice(start, end), c });
    plainStart = end;
  };
  let i = 0;
  while (i < n) {
    if (src.charCodeAt(i) === 60) {
      const next = src.charCodeAt(i + 1);
      if (next === 33 && src.charCodeAt(i + 2) === 45 && src.charCodeAt(i + 3) === 45) {
        const end = src.indexOf('-->', i + 4);
        const j = end < 0 ? n : end + 3;
        emit(i, j, 'com'); i = j; continue;
      }
      if (next < 128 && (CHAR[next] & F_HTML_START) !== 0) {
        let j = i + 1;
        if (next === 47) j++;
        while (j < n) {
          const cj = src.charCodeAt(j);
          if (cj >= 128 || (CHAR[cj] & F_HTML_TAG) === 0) break;
          j++;
        }
        emit(i, j, 'tag'); i = j;
        while (i < n) {
          const ci = src.charCodeAt(i);
          if (ci === 62) break;
          if (ci === 47 && src.charCodeAt(i + 1) === 62) break;
          if (ci === 34 || ci === 39) {
            let k = i + 1;
            while (k < n && src.charCodeAt(k) !== ci) k++;
            const end = k < n ? k + 1 : n;
            emit(i, end, 'str'); i = end; continue;
          }
          if (ci < 128 && (CHAR[ci] & F_HTML_ATTR) !== 0) {
            let k = i + 1;
            while (k < n) {
              const ck = src.charCodeAt(k);
              if (ck >= 128 || (CHAR[ck] & F_HTML_ATTR) === 0) break;
              k++;
            }
            emit(i, k, 'attr'); i = k; continue;
          }
          i++;
        }
        if (i < n && src.charCodeAt(i) === 47 && src.charCodeAt(i + 1) === 62) {
          emit(i, i + 2, 'tag'); i += 2;
        } else if (i < n && src.charCodeAt(i) === 62) {
          emit(i, i + 1, 'tag'); i++;
        }
        continue;
      }
    }
    i++;
  }
  if (plainStart < n) out.push({ t: src.slice(plainStart, n), c: '' });
  return out;
}

// CSS: comments, strings, numbers, at-rules and property names (an identifier
// followed by a colon inside a declaration).
function scanCSS(src) {
  const out = [];
  const n = src.length;
  let plainStart = 0;
  const emit = (start, end, c) => {
    if (start > plainStart) out.push({ t: src.slice(plainStart, start), c: '' });
    if (end > start) out.push({ t: src.slice(start, end), c });
    plainStart = end;
  };
  let i = 0;
  while (i < n) {
    const cc = src.charCodeAt(i);
    const next = src.charCodeAt(i + 1);
    if (cc === 47 && next === 42) {
      const end = src.indexOf('*/', i + 2);
      const j = end < 0 ? n : end + 2;
      emit(i, j, 'com'); i = j; continue;
    }
    if (cc === 34 || cc === 39) {
      let j = i + 1;
      while (j < n && src.charCodeAt(j) !== cc) j++;
      const end = j < n ? j + 1 : n;
      emit(i, end, 'str'); i = end; continue;
    }
    if (cc === 64 && next < 128 && (CHAR[next] & F_CSS_START) !== 0) {
      let j = i + 1;
      while (j < n) {
        const cj = src.charCodeAt(j);
        if (cj >= 128 || (CHAR[cj] & F_CSS_IDENT) === 0) break;
        j++;
      }
      emit(i, j, 'kw'); i = j; continue;
    }
    if (cc === 35 && next < 128 && (CHAR[next] & F_HEX) !== 0) {
      let j = i + 1;
      while (j < n) {
        const cj = src.charCodeAt(j);
        if (cj >= 128 || (CHAR[cj] & F_HEX) === 0) break;
        j++;
      }
      emit(i, j, 'num'); i = j; continue;
    }
    if (cc >= 48 && cc <= 57 && !isWordAt(src, i - 1)) {
      let j = i + 1;
      while (j < n) {
        const cj = src.charCodeAt(j);
        if (cj >= 128 || (CHAR[cj] & F_CSS_NUM) === 0) break;
        j++;
      }
      emit(i, j, 'num'); i = j; continue;
    }
    if (cc < 128 && (CHAR[cc] & F_CSS_START) !== 0) {
      let j = i + 1;
      while (j < n) {
        const cj = src.charCodeAt(j);
        if (cj >= 128 || (CHAR[cj] & F_CSS_IDENT) === 0) break;
        j++;
      }
      if (src.charCodeAt(j) === 58 && src.charCodeAt(j + 1) !== 58) emit(i, j, 'attr');
      i = j; continue;
    }
    i++;
  }
  if (plainStart < n) out.push({ t: src.slice(plainStart, n), c: '' });
  return out;
}

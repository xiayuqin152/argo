// Safe Markdown + LaTeX + GFM subset for read-only Agent text, historical
// sessions, file previews, notes, consult, and summaries. Callers build DOM
// nodes from these AST tokens and never inject raw HTML from transcripts.
import { codePath } from './path-tokens.js';
import {
  hasHttpSchemeAt,
  isAsciiUrlCharCode,
  safeAutoHref,
  safeCodeHttpUrl,
  safeHref,
  scanUrlBoundary,
  trimBareUrl,
} from './url-tokens.js';

export { safeHref, safeCodeHttpUrl };

const FENCE_RUN = /^ {0,3}(`{3,}|~{3,})(.*)$/;
const HEADING = /^ {0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
const ITEM = /^([ \t]*)([-*+]|\d{1,9}[.)])(?:([ \t]+)(.*)|[ \t]*)$/;
const RULE = /^ {0,3}([-*_])(\s*\1){2,}\s*$/;
const QUOTE = /^ {0,3}>\s?(.*)$/;
const CALLOUT_TAG_RE = /^\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]$/i;
const ORDERED_INTRO_COLON_RE = /[:：][*_`~"')）\]]*\s*$/;
const ESCAPABLE = /[\\`*_~[\]()#|<>@$\-]/;
const DEST_ESCAPABLE = /[ !"#$%&'()*+,\-./:;<=>?@[\\\]^_`{|}~]/;
const URL_BEFORE = /[^\x21-\x7e]|[([{<>=:'"|,;*_~]/;
const ANGLE_URL_RE = /<(https?:\/\/[^\s<>\x00-\x1f\x7f]+)>/iy;
const BR_TAG_RE = /<br[ \t]*\/?>/iy;
const INLINE_TRIGGER = /[\\`*_~\[\$<]|https?:\/\//gi;
const INLINE_TRIGGER_IMG = /[\\`*_~\[\$<]|!\[|https?:\/\//gi;

const MAX_CONTAINER_DEPTH = 16;

// Exact 33 KaTeX 0.19.1 supported math environments (excludes unsupported
// wrappers like subequations/multline/eqnarray/flalign so nested valid
// environments inside them still render, and excludes document/tabular/verbatim).
export const KATEX_MATH_ENV_NAMES = new Set([
  'equation', 'equation*',
  'align', 'align*', 'aligned',
  'alignat', 'alignat*', 'alignedat',
  'gather', 'gather*', 'gathered',
  'split',
  'cases', 'dcases', 'rcases', 'drcases',
  'matrix', 'matrix*',
  'pmatrix', 'pmatrix*',
  'bmatrix', 'bmatrix*',
  'Bmatrix', 'Bmatrix*',
  'vmatrix', 'vmatrix*',
  'Vmatrix', 'Vmatrix*',
  'smallmatrix',
  'array', 'darray', 'subarray',
  'CD',
]);

const MATH_UNIT_OR_OP_WORDS = new Set([
  'mod', 'sin', 'cos', 'tan', 'cot', 'sec', 'csc', 'sinh', 'cosh', 'tanh',
  'arcsin', 'arccos', 'arctan', 'asin', 'acos', 'atan',
  'log', 'ln', 'lg', 'exp', 'lim', 'min', 'max', 'sup', 'inf',
  'det', 'dim', 'ker', 'hom', 'deg', 'gcd', 'lcm', 'arg', 'erf', 'sgn',
  'ms', 'ns', 'us', 'ps', 'fs', 'px', 'em', 'rem', 'pt', 'cm', 'mm', 'km',
  'kg', 'mg', 'mol', 'rad', 'sr', 'Hz', 'kHz', 'MHz', 'GHz', 'THz',
  'Pa', 'kPa', 'MPa', 'eV', 'keV', 'MeV', 'GeV', 'dB',
  'KB', 'MB', 'GB', 'TB', 'KiB', 'MiB', 'GiB', 'bps',
]);

function hasOddPrecedingBackslashes(s, idx) {
  let bs = 0;
  for (let k = idx - 1; k >= 0 && s[k] === '\\'; k--) bs++;
  return (bs & 1) === 1;
}

export function parseFenceRun(line) {
  const m = FENCE_RUN.exec(line);
  if (!m) return null;
  const marker = m[1][0];
  const rest = m[2];
  if (marker === '`' && rest.includes('`')) return null;
  const trimmed = rest.trim();
  return {
    marker,
    length: m[1].length,
    lang: trimmed ? trimmed.split(/\s+/, 1)[0] : '',
  };
}

export function closesFence(open, line) {
  const m = FENCE_RUN.exec(line);
  if (!m) return false;
  return m[1][0] === open.marker && m[1].length >= open.length && /^[ \t]*$/.test(m[2]);
}

function makeInlineScanState() {
  return {
    noAnyTickFrom: Infinity,
    noTickFromByLen: new Map(),
    noDoubleDollarFrom: Infinity,
    noSingleDollarFrom: Infinity,
    noParenFrom: Infinity,
    noBracketFrom: Infinity,
    deadSingleStart: -1,
    deadSingleEnd: -1,
    deadDoubleStart: -1,
    deadDoubleEnd: -1,
    deadDoubleLimit: -1,
    deadParenStart: -1,
    deadParenEnd: -1,
    deadParenLimit: -1,
    deadBracketStart: -1,
    deadBracketEnd: -1,
    deadBracketLimit: -1,
    latexEnvCloseMap: undefined,
  };
}

// CommonMark exact backtick run-length matcher (linear-time cached).
function findCodeSpanEnd(s, pos, len, state, limit = s.length) {
  if (pos >= state.noAnyTickFrom) return -1;
  const missAt = state.noTickFromByLen.get(len);
  if (missAt !== undefined && pos >= missAt) return -1;
  const n = s.length;
  let k = pos + len;
  while (k < n) {
    const idx = s.indexOf('`', k);
    if (idx === -1) {
      if (limit === n) {
        state.noTickFromByLen.set(len, missAt === undefined ? pos : Math.min(missAt, pos));
        const noFrom = k === pos + len ? pos : k;
        if (noFrom < state.noAnyTickFrom) state.noAnyTickFrom = noFrom;
      }
      return -1;
    }
    if (idx >= limit) return -1;
    let r = 1;
    while (idx + r < n && s[idx + r] === '`') r++;
    if (r === len) return idx + r <= limit ? idx + r : -1;
    k = idx + r;
  }
  if (limit === n) {
    state.noTickFromByLen.set(len, missAt === undefined ? pos : Math.min(missAt, pos));
    if (k === pos + len && pos < state.noAnyTickFrom) state.noAnyTickFrom = pos;
  }
  return -1;
}

const LATEX_ENV_TOKEN_RE = /\\(begin|end)[ \t]*\{([A-Za-z]+\*?)\}/y;

// Single-pass O(N) LIFO close-map for bare \begin{env}...\end{env} in inline text.
function getLatexEnvCloseMap(s, state) {
  if (state.latexEnvCloseMap !== undefined) return state.latexEnvCloseMap;
  if (!s.includes('\\begin')) {
    state.latexEnvCloseMap = null;
    return null;
  }
  const map = new Map();
  const stacks = new Map(); // env -> number[]
  const localTickState = makeInlineScanState();
  const n = s.length;
  let i = 0;
  while (i < n) {
    const ch = s[i];
    if (ch === '`') {
      let len = 1;
      while (i + len < n && s[i + len] === '`') len++;
      const end = findCodeSpanEnd(s, i, len, localTickState, n);
      if (end !== -1) {
        stacks.clear();
        i = end;
        continue;
      }
      i += len;
      continue;
    }
    if (ch === '\\') {
      if (hasOddPrecedingBackslashes(s, i)) {
        i++;
        continue;
      }
      if (s[i + 1] === 'b' || s[i + 1] === 'e') {
        LATEX_ENV_TOKEN_RE.lastIndex = i;
        const m = LATEX_ENV_TOKEN_RE.exec(s);
        if (m && m.index === i && KATEX_MATH_ENV_NAMES.has(m[2])) {
          const kind = m[1];
          const env = m[2];
          if (kind === 'begin') {
            let st = stacks.get(env);
            if (!st) { st = []; stacks.set(env, st); }
            st.push(i);
          } else {
            const st = stacks.get(env);
            if (st && st.length > 0) {
              const openPos = st.pop();
              map.set(openPos, i + m[0].length);
            }
          }
          i += m[0].length;
          continue;
        }
      }
      i += (i + 1 < n && s[i + 1] === '\\') ? 2 : 1;
      continue;
    }
    i++;
  }
  state.latexEnvCloseMap = map.size ? map : null;
  return state.latexEnvCloseMap;
}

function scanBackslashMath(s, start, closeChar, state, limit = s.length) {
  const isBracket = closeChar === ']';
  const noFrom = isBracket ? state.noBracketFrom : state.noParenFrom;
  if (start >= noFrom) return null;
  const deadStart = isBracket ? state.deadBracketStart : state.deadParenStart;
  const deadEnd = isBracket ? state.deadBracketEnd : state.deadParenEnd;
  const deadLimit = isBracket ? state.deadBracketLimit : state.deadParenLimit;
  if (start >= deadStart && start < deadEnd && limit <= deadLimit) return null;

  const n = s.length;
  let j = start + 2;
  let stoppedEarly = false;
  while (j < limit) {
    const ch = s[j];
    if (ch === '`') {
      let runLen = 1;
      while (j + runLen < n && s[j + runLen] === '`') runLen++;
      if (findCodeSpanEnd(s, j, runLen, state, limit) !== -1) {
        stoppedEarly = true;
        break;
      }
      j += runLen;
      continue;
    }
    if (!isBracket && ch === '\n' && j + 1 < limit && s[j + 1] === '\n') {
      stoppedEarly = true;
      break;
    }
    if (ch === '\\') {
      if (j + 1 < limit && s[j + 1] === closeChar) {
        const body = s.slice(start + 2, j);
        const trimmed = body.trim();
        return { text: isBracket ? trimmed : body, empty: !trimmed, end: j + 2, display: isBracket };
      }
      if (j + 1 < limit && s[j + 1] !== '\n' && s[j + 1] !== '\r') j += 2;
      else j += 1;
      continue;
    }
    j++;
  }
  if (!stoppedEarly && limit === n) {
    if (isBracket) state.noBracketFrom = Math.min(state.noBracketFrom, start);
    else state.noParenFrom = Math.min(state.noParenFrom, start);
  } else if (j > start) {
    const deadLim = stoppedEarly ? Infinity : limit;
    if (isBracket) { state.deadBracketStart = start; state.deadBracketEnd = j; state.deadBracketLimit = deadLim; }
    else { state.deadParenStart = start; state.deadParenEnd = j; state.deadParenLimit = deadLim; }
  }
  return null;
}

function scanDoubleDollarMath(s, start, state, limit = s.length) {
  if (start >= state.noDoubleDollarFrom) return null;
  if (start >= state.deadDoubleStart && start < state.deadDoubleEnd && limit <= state.deadDoubleLimit) return null;
  const n = s.length;
  let j = start + 2;
  let stoppedEarly = false;
  while (j < limit) {
    const ch = s[j];
    if (ch === '`') {
      let runLen = 1;
      while (j + runLen < n && s[j + runLen] === '`') runLen++;
      if (findCodeSpanEnd(s, j, runLen, state, limit) !== -1) {
        stoppedEarly = true;
        break;
      }
      j += runLen;
      continue;
    }
    if (ch === '\\') {
      if (j + 1 < limit && s[j + 1] !== '\n' && s[j + 1] !== '\r') j += 2;
      else j += 1;
      continue;
    }
    if (ch === '$') {
      let r = 1;
      while (j + r < n && s[j + r] === '$') r++;
      if (r === 2 && j + 2 <= limit) {
        const body = s.slice(start + 2, j);
        const trimmed = body.trim();
        return { text: trimmed, empty: !trimmed, end: j + 2 };
      }
      j += r;
      continue;
    }
    j++;
  }
  if (!stoppedEarly && limit === n) {
    state.noDoubleDollarFrom = Math.min(state.noDoubleDollarFrom, start);
  } else if (j > start) {
    state.deadDoubleStart = start;
    state.deadDoubleEnd = j;
    state.deadDoubleLimit = stoppedEarly ? Infinity : limit;
  }
  return null;
}

// Combined ()/[] group balance (permits mathematical half-open intervals like $[0, 1)$).
function hasBalancedGroupDelims(s) {
  let depth = 0;
  for (let i = 0; i < s.length; i++) {
    if (s[i] === '\\') { i++; continue; }
    const c = s[i];
    if (c === '(' || c === '[') depth++;
    else if (c === ')' || c === ']') {
      if (--depth < 0) return false;
    }
  }
  return depth === 0;
}

const TEXT_MACRO_OPEN_RE = /\\(?:text(?:bf|it|rm|sf|tt|normal)?|math(?:rm|bf|it|sf|tt)|mbox|hbox|operatorname\*?)\s*\{/g;

function stripTextLikeMacroArgs(body) {
  if (!body.includes('\\')) return body;
  let out = '';
  let last = 0;
  TEXT_MACRO_OPEN_RE.lastIndex = 0;
  let m;
  while ((m = TEXT_MACRO_OPEN_RE.exec(body)) !== null) {
    const start = m.index;
    if (hasOddPrecedingBackslashes(body, start)) continue;
    out += body.slice(last, start);
    let depth = 1;
    let k = start + m[0].length;
    while (k < body.length && depth > 0) {
      if (body[k] === '\\') { k += 2; continue; }
      if (body[k] === '{') depth++;
      else if (body[k] === '}') depth--;
      k++;
    }
    last = k;
    TEXT_MACRO_OPEN_RE.lastIndex = k;
  }
  if (last === 0) return body;
  return out + body.slice(last);
}

export function isCurrencyProseBody(body) {
  const m = /^\d+(?:,\d{3})*(?:\.\d+)?(.*)$/.exec(body);
  if (!m) return false;
  const stripped = stripTextLikeMacroArgs(body);
  if (!hasBalancedGroupDelims(stripped)) return true;
  const rest = m[1];
  if (!rest) return false;
  if (/^[\u3000-\u303f\uff00-\uffef\u4e00-\u9fff;?—~–]/.test(rest)) return true;
  // Allow factorial ($5!$, $0! = 1$) and numeric ratios ($1:2$, $16:9$), reject prose ($50! Buy, $50: the price).
  if (rest[0] === '!' && rest.length > 1 && !/^\s*[=<>+\-*/^|)\]},]/.test(rest.slice(1))) return true;
  if (rest[0] === ':' && /^\s*[A-Za-z\u4e00-\u9fff]{2,}/.test(rest.slice(1))) return true;
  if (/^,\s*[A-Za-z(\u4e00-\u9fff]/.test(rest)) return true;
  if (/^[kKmMbB]\b\s+[A-Za-z\u4e00-\u9fff]{2,}/.test(rest)) return true;
  const wordMatch = /^\s+([A-Za-z]{2,})\b/.exec(rest);
  if (wordMatch && !MATH_UNIT_OR_OP_WORDS.has(wordMatch[1])) return true;
  return false;
}

export function looksLikeNonMathSpan(body, afterCloseChar = '') {
  const stripped = stripTextLikeMacroArgs(body);
  if (/[，。；：！？、（）【】《》「」『』]/.test(stripped)) return true;
  if (!hasBalancedGroupDelims(stripped)) return true;

  // Shell ${VAR} expansion followed by prose/path.
  const braceMatch = /^\{([A-Za-z_][A-Za-z0-9_]*)(?::[-=?+%#/][^}]*)?\}(.*)$/.exec(body);
  if (braceMatch) {
    if (afterCloseChar === '{' || body.indexOf(':', 1) < body.indexOf('}')) {
      if (afterCloseChar === '{' || /^\{[A-Za-z_][A-Za-z0-9_]*:[-=?+%#/]/.test(body)) return true;
    }
    const rest = braceMatch[2];
    if (rest && !/[\\=<>^_+*]| - /.test(rest) && /^(?:\/|[:,;]|[\u4e00-\u9fff]|\s+[A-Za-z\u4e00-\u9fff])/.test(rest)) {
      return true;
    }
  }

  // Shell $UPPER_VAR path/prose (preserving ratios like $CPU/GPU$, $MAX/n$, $ABC_总$).
  const shellHead = /^[A-Z_][A-Z0-9_]{2,}/.exec(body);
  if (shellHead) {
    const rest = body.slice(shellHead[0].length);
    if (rest && !/[\\=<>^+*]| - /.test(rest)) {
      const isPathLike = rest[0] === '/' && (
        rest.length === 1
        || rest.indexOf('/', 1) !== -1
        || /^\/(?:\.[A-Za-z0-9_-]|[a-z][a-z0-9._-]+)|\s/.test(rest)
      );
      const isProseLike = /^\s+[A-Za-z\u4e00-\u9fff]/.test(rest)
        || (!shellHead[0].endsWith('_') && /^[\u4e00-\u9fff]/.test(rest));
      if (isPathLike || isProseLike) return true;
    }
  }

  return isCurrencyProseBody(body);
}

function countUnescapedPipes(s) {
  let count = 0;
  for (let i = 0; i < s.length; i++) {
    if (s[i] === '\\') { i++; continue; }
    if (s[i] === '|') count++;
  }
  return count;
}

function isDanglingMathEnd(body) {
  if (!body) return false;
  const lastIdx = body.length - 1;
  if (hasOddPrecedingBackslashes(body, lastIdx)) return false;
  const last = body[lastIdx];
  if (last === '|') return (countUnescapedPipes(body) & 1) === 1;
  if (/^[(\[+\-*~\/,:;=—–]$/.test(last)) {
    const prev = lastIdx >= 1 ? body[lastIdx - 1] : '';
    if ((last === '+' || last === '-') && (prev === '^' || prev === '_')) return false;
    return true;
  }
  return false;
}

function isCrossCellTableHijack(body, afterCloseChar) {
  if (!body.includes('|')) return false;
  const unescapedPipes = countUnescapedPipes(body);
  if (unescapedPipes === 0) return false;
  const lastIdx = body.length - 1;
  const endsWithUnescapedPipe = body[lastIdx] === '|' && !hasOddPrecedingBackslashes(body, lastIdx);
  if (endsWithUnescapedPipe && ((unescapedPipes & 1) === 1 || (lastIdx >= 1 && /\s/.test(body[lastIdx - 1])))) {
    return true;
  }
  const currPrefix = /^\d+(?:,\d{3})*(?:\.\d+)?(.*)$/.exec(body);
  if (currPrefix) {
    const rest = currPrefix[1];
    const pipeWithSpace = /^\s+\|\s*(.*)$/.exec(rest);
    if (pipeWithSpace) {
      const afterPipe = pipeWithSpace[1];
      if (!afterPipe || /^[\d\u4e00-\u9fff\u3000-\u303f\uff00-\uffef]/.test(afterPipe)) return true;
      const w = /^([A-Za-z]{2,})\b/.exec(afterPipe);
      if (w && !MATH_UNIT_OR_OP_WORDS.has(w[1])) return true;
    }
    if (afterCloseChar && /^[-+([<>!]$/.test(afterCloseChar)) return true;
  }
  return false;
}

function scanSingleDollarMath(s, start, state, limit = s.length, depth = 0, inTable = false) {
  const n = s.length;
  if (start >= state.noSingleDollarFrom) return null;
  if (start >= state.deadSingleStart && start < state.deadSingleEnd) return null;
  if (start > 0) {
    const before = s[start - 1];
    if (/[A-Za-z0-9]/.test(before)) return null;
    if (before === '_') {
      let p = start - 2;
      while (p >= 0 && s[p] === '_') p--;
      if (p >= 0 && /[A-Za-z0-9]/.test(s[p])) return null;
    }
  }
  if (start + 1 >= limit || /\s/.test(s[start + 1])) return null;

  let j = start + 1;
  let braceDepth = 0;
  while (j < limit) {
    const ch = s[j];
    if (ch === '\n' || ch === '\r') {
      if (depth === 0) {
        state.deadSingleStart = start;
        state.deadSingleEnd = j;
      }
      return null;
    }
    if (ch === '`') {
      let runLen = 1;
      while (j + runLen < n && s[j + runLen] === '`') runLen++;
      if (findCodeSpanEnd(s, j, runLen, state, limit) !== -1) {
        if (depth === 0) {
          state.deadSingleStart = start;
          state.deadSingleEnd = j;
        }
        return null;
      }
      j += runLen;
      continue;
    }
    if (ch === '\\') {
      if (j + 1 < limit && s[j + 1] !== '\n' && s[j + 1] !== '\r') j += 2;
      else j += 1;
      continue;
    }
    if (ch === '{') { braceDepth++; j++; continue; }
    if (ch === '}') {
      braceDepth--;
      if (braceDepth < 0) return null;
      j++;
      continue;
    }
    if (ch === '$') break;
    j++;
  }
  if (j >= limit) {
    if (depth === 0) {
      if (limit === n) state.noSingleDollarFrom = Math.min(state.noSingleDollarFrom, start);
      else { state.deadSingleStart = start; state.deadSingleEnd = limit; }
    }
    return null;
  }
  if (j + 1 < n && s[j + 1] === '$') return null;
  if (braceDepth !== 0 || /\s/.test(s[j - 1])) return null;

  const after = j + 1 < n ? s[j + 1] : '';
  if (after) {
    if (after === '{') return null;
    if (/[A-Za-z0-9]/.test(after)) {
      if (!(/^(?:st|nd|rd|th|s)(?![A-Za-z0-9_$])/.test(s.slice(j + 1, j + 4)) && /[A-Za-z0-9})\]]/.test(s[j - 1]))) {
        return null;
      }
    } else if (after === '\\') {
      if (/^[A-Za-z{|$,;!:]/.test(s[j + 2] || '')) return null;
    } else if (after === '_') {
      let q = j + 2;
      while (q < n && s[q] === '_') q++;
      if (q < n && /[A-Za-z0-9]/.test(s[q])) return null;
    }
  }
  if (s[start + 1] === '(' && after === '(') return null;

  const body = s.slice(start + 1, j);
  if (!body || looksLikeNonMathSpan(body, after)) return null;
  if (inTable && isCrossCellTableHijack(body, after)) return null;

  if (depth < 2 && after && /^[(\[|+\-]/.test(after)) {
    if (isDanglingMathEnd(body) || /^\{[A-Z_][A-Z0-9_]{2,}\}$/.test(body)) {
      if (scanSingleDollarMath(s, j, state, limit, depth + 1, inTable)) return null;
    }
  }

  return { text: body, end: j + 1 };
}

// Returns the end index if a closed inline code or math span starts at `pos`, else -1.
function skipClosedInlineAtomicSpan(s, pos, state, limit = s.length, inTable = false) {
  const n = s.length;
  const c = s[pos];
  if (c === '`') {
    let len = 1;
    while (pos + len < n && s[pos + len] === '`') len++;
    return findCodeSpanEnd(s, pos, len, state, limit);
  }
  if (c === '\\' && pos + 1 < limit) {
    const next = s[pos + 1];
    if (next === '(') {
      const m = scanBackslashMath(s, pos, ')', state, limit);
      return m && !m.empty ? m.end : -1;
    }
    if (next === '[') {
      const m = scanBackslashMath(s, pos, ']', state, limit);
      return m && !m.empty ? m.end : -1;
    }
    if (next === 'b') {
      const envMap = getLatexEnvCloseMap(s, state);
      const end = envMap?.get(pos);
      return end !== undefined && end <= limit ? end : -1;
    }
    return -1;
  }
  if (c === '$') {
    let run = 1;
    while (pos + run < n && s[pos + run] === '$') run++;
    if (run >= 3) return -1;
    if (run === 2) {
      const m = scanDoubleDollarMath(s, pos, state, limit);
      return m && !m.empty ? m.end : -1;
    }
    const m = scanSingleDollarMath(s, pos, state, limit, 0, inTable);
    return m ? m.end : -1;
  }
  return -1;
}

function hasTrailingUnescapedPipe(s) {
  if (!s.endsWith('|')) return false;
  return !hasOddPrecedingBackslashes(s, s.length - 1);
}

function hasUnescapedTablePipe(line) {
  if (!line.includes('|')) return false;
  const state = makeInlineScanState();
  const n = line.length;
  let i = 0;
  while (i < n) {
    const c = line[i];
    if (c === '<' && (line[i + 1] === 'h' || line[i + 1] === 'H')) {
      ANGLE_URL_RE.lastIndex = i;
      const m = ANGLE_URL_RE.exec(line);
      if (m) { i += m[0].length; continue; }
    }
    if ((c === 'h' || c === 'H') && (i === 0 || URL_BEFORE.test(line[i - 1])) && hasHttpSchemeAt(line, i)) {
      const { end, rawValid } = scanUrlBoundary(line, i, isAsciiUrlCharCode);
      if (rawValid && end > i) { i = end; continue; }
    }
    if (c === '\\' && i + 1 < n) {
      const nx = line[i + 1];
      if (nx === '(' || nx === '[' || nx === 'b') {
        const end = skipClosedInlineAtomicSpan(line, i, state, n, true);
        if (end !== -1) { i = end; continue; }
      }
      i += 2;
      continue;
    }
    if (c === '`') {
      let len = 1;
      while (i + len < n && line[i + len] === '`') len++;
      const end = skipClosedInlineAtomicSpan(line, i, state, n, true);
      i = end !== -1 ? end : i + len;
      continue;
    }
    if (c === '$') {
      let run = 1;
      while (i + run < n && line[i + run] === '$') run++;
      const end = skipClosedInlineAtomicSpan(line, i, state, n, true);
      i = end !== -1 ? end : i + run;
      continue;
    }
    if (c === '|') return true;
    i++;
  }
  return false;
}

function parseTableDivider(line) {
  let s = String(line || '').trim();
  if (!s.includes('|') || !s.includes('-')) return 0;
  if (s.startsWith('|')) s = s.slice(1);
  if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1);
  const parts = s.split('|');
  if (!parts.length) return 0;
  for (let i = 0; i < parts.length; i++) {
    if (!/^[ \t]*:?-+:?[ \t]*$/.test(parts[i])) return 0;
  }
  return parts.length;
}

function splitTableRow(line) {
  let s = line.trim();
  if (s.startsWith('|')) s = s.slice(1);
  if (hasTrailingUnescapedPipe(s)) s = s.slice(0, -1);
  const state = makeInlineScanState();
  const cells = [];
  let cur = '';
  const n = s.length;
  let i = 0;
  while (i < n) {
    const c = s[i];
    if (c === '<' && (s[i + 1] === 'h' || s[i + 1] === 'H')) {
      ANGLE_URL_RE.lastIndex = i;
      const m = ANGLE_URL_RE.exec(s);
      if (m) {
        cur += m[0];
        i += m[0].length;
        continue;
      }
    }
    if ((c === 'h' || c === 'H') && (i === 0 || URL_BEFORE.test(s[i - 1])) && hasHttpSchemeAt(s, i)) {
      const { end, rawValid } = scanUrlBoundary(s, i, isAsciiUrlCharCode);
      if (rawValid && end > i) {
        cur += s.slice(i, end);
        i = end;
        continue;
      }
    }
    if (c === '\\' && i + 1 < n) {
      const nx = s[i + 1];
      if (nx === '(' || nx === '[' || nx === 'b') {
        const end = skipClosedInlineAtomicSpan(s, i, state, n, true);
        if (end !== -1) {
          cur += s.slice(i, end);
          i = end;
          continue;
        }
      }
      if (nx === '|') {
        cur += '|';
        i += 2;
        continue;
      }
      cur += s.slice(i, i + 2);
      i += 2;
      continue;
    }
    if (c === '`') {
      let len = 1;
      while (i + len < n && s[i + len] === '`') len++;
      const end = skipClosedInlineAtomicSpan(s, i, state, n, true);
      if (end !== -1) {
        // GFM §6.5: escaped `\|` inside table inline-code unescapes to `|`.
        cur += s.slice(i, i + len) + s.slice(i + len, end - len).replace(/\\\|/g, '|') + s.slice(end - len, end);
        i = end;
      } else {
        cur += s.slice(i, i + len);
        i += len;
      }
      continue;
    }
    if (c === '$') {
      let run = 1;
      while (i + run < n && s[i + run] === '$') run++;
      const end = skipClosedInlineAtomicSpan(s, i, state, n, true);
      const next = end !== -1 ? end : i + run;
      cur += s.slice(i, next);
      i = next;
      continue;
    }
    if (c === '|') {
      cells.push(cur.trim());
      cur = '';
      i++;
      continue;
    }
    cur += c;
    i++;
  }
  cells.push(cur.trim());
  return cells;
}

const tableCells = (line, options) => splitTableRow(line).map((c) => parseInline(c, options));

// Left-to-right display-math closer scanner on one line (respecting closed backtick code spans).
function findUnescapedDisplayCloser(rawLine, closer) {
  const s = String(rawLine || '');
  const n = s.length;
  const localTick = makeInlineScanState();
  let i = 0;
  while (i < n) {
    const ch = s[i];
    if (ch === '`') {
      let len = 1;
      while (i + len < n && s[i + len] === '`') len++;
      if (findCodeSpanEnd(s, i, len, localTick, n) !== -1) {
        return { abortedByCode: true };
      }
      i += len;
      continue;
    }
    if (ch === '\\') {
      if (closer === '\\]' && i + 1 < n && s[i + 1] === ']') {
        return { before: s.slice(0, i), after: s.slice(i + 2), endOffset: i + 2 };
      }
      i += 2;
      continue;
    }
    if (closer === '$$' && ch === '$') {
      let r = 1;
      while (i + r < n && s[i + r] === '$') r++;
      if (r === 2) {
        return { before: s.slice(0, i), after: s.slice(i + 2), endOffset: i + 2 };
      }
      i += r;
      continue;
    }
    i++;
  }
  return null;
}

// Advance open display-math state ('' | '$$' | '\\]') across a single line.
function advanceDisplayMathState(rawLine, openCloser) {
  const s = String(rawLine || '');
  const n = s.length;
  const localTick = makeInlineScanState();
  let closer = openCloser || '';
  let i = 0;
  while (i < n) {
    const ch = s[i];
    if (closer) {
      if (ch === '`') {
        let len = 1;
        while (i + len < n && s[i + len] === '`') len++;
        const end = findCodeSpanEnd(s, i, len, localTick, n);
        if (end !== -1) {
          closer = '';
          i = end;
          continue;
        }
        i += len;
        continue;
      }
      if (ch === '\\') {
        if (closer === '\\]' && i + 1 < n && s[i + 1] === ']') {
          closer = '';
          i += 2;
          continue;
        }
        i += 2;
        continue;
      }
      if (closer === '$$' && ch === '$') {
        let r = 1;
        while (i + r < n && s[i + r] === '$') r++;
        if (r === 2) closer = '';
        i += r;
        continue;
      }
      i++;
      continue;
    }

    // Outside display math
    if (ch === '`') {
      let len = 1;
      while (i + len < n && s[i + len] === '`') len++;
      const end = findCodeSpanEnd(s, i, len, localTick, n);
      i = end !== -1 ? end : i + len;
      continue;
    }
    if (ch === '\\') {
      if (i + 1 < n && s[i + 1] === '[') {
        closer = '\\]';
        i += 2;
        continue;
      }
      i += 2;
      continue;
    }
    if (ch === '$') {
      let r = 1;
      while (i + r < n && s[i + r] === '$') r++;
      if (r === 2) closer = '$$';
      i += r;
      continue;
    }
    i++;
  }
  return closer;
}

// Single-pass O(N) block-level bare \begin{env}...\end{env} close-map.
function buildBlockLatexEnvInfo(lines) {
  const openMap = new Map(); // `${line}:${col}` -> { endLine, endCol, env }
  const firstOpenOnLine = new Map(); // line -> { col, env }
  const stacks = new Map(); // env -> Array<{ line, col }>
  let openFence = null;

  for (let li = 0; li < lines.length; li++) {
    const line = lines[li];
    if (openFence) {
      if (closesFence(openFence, line)) openFence = null;
      continue;
    }
    const f = parseFenceRun(line);
    if (f) {
      stacks.clear();
      openFence = f;
      continue;
    }
    if (HEADING.test(line)) {
      stacks.clear();
      continue;
    }
    if (!line.includes('\\') && !(stacks.size > 0 && line.includes('`'))) continue;
    const localTick = makeInlineScanState();
    const n = line.length;
    let i = 0;
    while (i < n) {
      const ch = line[i];
      if (ch === '`') {
        let len = 1;
        while (i + len < n && line[i + len] === '`') len++;
        const end = findCodeSpanEnd(line, i, len, localTick, n);
        if (end !== -1) {
          stacks.clear();
          i = end;
          continue;
        }
        i += len;
        continue;
      }
      if (ch === '\\') {
        if (hasOddPrecedingBackslashes(line, i)) { i++; continue; }
        if (line[i + 1] === 'b' || line[i + 1] === 'e') {
          LATEX_ENV_TOKEN_RE.lastIndex = i;
          const m = LATEX_ENV_TOKEN_RE.exec(line);
          if (m && m.index === i && KATEX_MATH_ENV_NAMES.has(m[2])) {
            const kind = m[1];
            const env = m[2];
            if (kind === 'begin') {
              let st = stacks.get(env);
              if (!st) { st = []; stacks.set(env, st); }
              st.push({ line: li, col: i });
              if (!firstOpenOnLine.has(li)) firstOpenOnLine.set(li, { col: i, env });
            } else {
              const st = stacks.get(env);
              if (st && st.length > 0) {
                const op = st.pop();
                openMap.set(`${op.line}:${op.col}`, { endLine: li, endCol: i + m[0].length, env });
              }
            }
            i += m[0].length;
            continue;
          }
        }
        i += (i + 1 < n && line[i + 1] === '\\') ? 2 : 1;
        continue;
      }
      i++;
    }
  }

  let minUnclosedLine = Infinity;
  const unclosedAtEOF = new Set();
  if (!openFence) {
    for (const st of stacks.values()) {
      for (const op of st) {
        if (op.line < minUnclosedLine) minUnclosedLine = op.line;
        unclosedAtEOF.add(`${op.line}:${op.col}`);
      }
    }
  }
  return { openMap, firstOpenOnLine, minUnclosedLine, unclosedAtEOF };
}

function tryParseDisplayMathBlock(lines, startLine, blockMiss, envInfo, streaming = false) {
  const first = lines[startLine];
  let opener = '';
  let afterOpen = '';
  let envOpenCol = -1;

  const mDollar = /^[ \t]{0,8}\$\$(?!\$)(.*)$/.exec(first);
  if (mDollar) {
    opener = '$$';
    afterOpen = mDollar[1];
  } else {
    const mBracket = /^[ \t]{0,8}\\\[(.*)$/.exec(first);
    if (mBracket) {
      opener = '\\[';
      afterOpen = mBracket[1];
    } else if (envInfo) {
      const mEnv = /^([ \t]{0,8})\\begin[ \t]*\{([A-Za-z]+\*?)\}(.*)$/.exec(first);
      if (mEnv && KATEX_MATH_ENV_NAMES.has(mEnv[2])) {
        opener = 'env';
        envOpenCol = mEnv[1].length;
        afterOpen = mEnv[3];
      }
    }
  }
  if (!opener) return null;

  if (opener === 'env') {
    const key = `${startLine}:${envOpenCol}`;
    const hit = envInfo.openMap.get(key);
    if (hit) {
      const after = lines[hit.endLine].slice(hit.endCol);
      const hasTrailing = Boolean(after.trim());
      if (hit.endLine === startLine && hasTrailing) return null;
      const bodyLines = hit.endLine === startLine
        ? [first.slice(envOpenCol, hit.endCol)]
        : [
          first.slice(envOpenCol),
          ...lines.slice(startLine + 1, hit.endLine),
          lines[hit.endLine].slice(0, hit.endCol),
        ];
      const text = bodyLines.join('\n').trim();
      if (!text) return null;
      return {
        endLine: hit.endLine,
        text,
        closed: true,
        after: hasTrailing ? after : '',
        closeEndOffset: hasTrailing ? hit.endCol : lines[hit.endLine].length,
      };
    }
    const standaloneEnv = /^(?:[ \t]*(?:\{[^}\n]*\}|\[[^\]\n]*\]))*[ \t]*$/.test(afterOpen);
    if (standaloneEnv && envInfo.unclosedAtEOF.has(key)) {
      return {
        endLine: lines.length - 1,
        text: lines.slice(startLine).join('\n').trim(),
        closed: false,
        after: '',
        closeEndOffset: lines[lines.length - 1].length,
      };
    }
    return null;
  }

  const closer = opener === '$$' ? '$$' : '\\]';
  const st = blockMiss ? blockMiss[closer] : null;
  const trimmedAfter = afterOpen.trim();

  // 1. Single-line closed display math: `$$ ... $$` or `\[ ... \]`.
  if (trimmedAfter) {
    const single = findUnescapedDisplayCloser(afterOpen, closer);
    if (single && !single.abortedByCode) {
      if (single.after.trim()) return null;
      const text = single.before.trim();
      return text ? { endLine: startLine, text, closed: true, after: '', closeEndOffset: first.length } : null;
    }
    if (single?.abortedByCode) return null;
  }

  // 2. Multi-line display math (`$$\n...\n$$` or `$$ first\n...\n$$`).
  const standaloneOpener = !trimmedAfter;
  if (st && startLine >= st.deadStart && startLine < st.deadEnd) return null;
  if (!standaloneOpener && st && startLine >= st.missFrom) return null;

  for (let k = startLine + 1; k < lines.length; k++) {
    if (parseFenceRun(lines[k])) {
      if (st) { st.deadStart = startLine; st.deadEnd = k; }
      return null;
    }
    const hit = findUnescapedDisplayCloser(lines[k], closer);
    if (hit?.abortedByCode) {
      if (st) { st.deadStart = startLine; st.deadEnd = k; }
      return null;
    }
    if (hit) {
      const parts = [];
      if (!standaloneOpener) parts.push(afterOpen);
      for (let m = startLine + 1; m < k; m++) parts.push(lines[m]);
      if (hit.before.trim()) parts.push(hit.before);
      const text = parts.join('\n').trim();
      if (!text) return null;
      const hasTrailing = Boolean(hit.after.trim());
      return {
        endLine: k,
        text,
        closed: true,
        after: hasTrailing ? hit.after : '',
        closeEndOffset: hasTrailing ? hit.endOffset : lines[k].length,
      };
    }
  }

  if (standaloneOpener) {
    return {
      endLine: lines.length - 1,
      text: lines.slice(startLine + 1).join('\n'),
      closed: false,
      after: '',
      closeEndOffset: lines[lines.length - 1].length,
    };
  }
  if (st) st.missFrom = Math.min(st.missFrom, startLine);
  if (streaming && !(opener === '$$' && /\${3,}/.test(afterOpen))) {
    return {
      endLine: lines.length - 1,
      text: [afterOpen, ...lines.slice(startLine + 1)].join('\n').trimStart(),
      closed: false,
      after: '',
      closeEndOffset: lines[lines.length - 1].length,
    };
  }
  return null;
}

function leadingColumns(line) {
  let cols = 0;
  for (let i = 0; i < line.length; i++) {
    if (line[i] === ' ') cols += 1;
    else if (line[i] === '\t') cols += 4 - (cols % 4);
    else break;
  }
  return cols;
}

function stripColumns(line, maxCols) {
  let cols = 0;
  let i = 0;
  while (i < line.length && cols < maxCols) {
    if (line[i] === ' ') { cols += 1; i += 1; }
    else if (line[i] === '\t') {
      const nextCols = cols + (4 - (cols % 4));
      if (nextCols > maxCols) {
        return ' '.repeat(nextCols - maxCols) + line.slice(i + 1);
      }
      cols = nextCols;
      i += 1;
    } else {
      break;
    }
  }
  return line.slice(i);
}

function parseListItemLine(line) {
  if (RULE.test(line)) return null;
  const m = ITEM.exec(line);
  if (!m) return null;
  const markerIndent = leadingColumns(m[1]);
  const marker = m[2];
  const ordered = /^\d/.test(marker);
  const start = ordered ? parseInt(marker, 10) : 1;
  const spaceStr = m[3] || '';
  const rest = m[4] ?? '';
  let spaceCols = 0;
  let curCol = markerIndent + marker.length;
  for (let i = 0; i < spaceStr.length; i++) {
    if (spaceStr[i] === ' ') { spaceCols += 1; curCol += 1; }
    else if (spaceStr[i] === '\t') {
      const step = 4 - (curCol % 4);
      spaceCols += step;
      curCol += step;
    }
  }
  const itemIndent = markerIndent + marker.length + (spaceCols === 0 || spaceCols >= 5 || !rest.trim() ? 1 : spaceCols);
  const contentLine = spaceCols >= 5 && rest.trim() ? ' '.repeat(spaceCols - 1) + rest : rest;
  return { markerIndent, marker, ordered, start, itemIndent, rest: contentLine };
}

function canOrderedItemInterruptParagraph(parsedItem, para, lines, idx) {
  if (parsedItem.markerIndent > 3 || !parsedItem.rest.trim()) return false;
  if (/^1[.)]$/.test(parsedItem.marker)) return true;
  if (parsedItem.start < 1000 && ORDERED_INTRO_COLON_RE.test(para[para.length - 1])) return true;
  const delim = parsedItem.marker.at(-1);
  for (let k = idx + 1; k < lines.length; k++) {
    const ln = lines[k];
    if (!ln.trim()) return false;
    const next = parseListItemLine(ln);
    if (next && next.markerIndent <= parsedItem.markerIndent) {
      return next.ordered
        && next.marker.at(-1) === delim
        && next.start === parsedItem.start + 1
        && Boolean(next.rest.trim());
    }
    if (next || leadingColumns(ln) >= 2) continue;
    return false;
  }
  return false;
}

// Opt-in streaming tail repair (active only when `options.streaming === true`).
export function repairStreamingTail(suffix) {
  const s = String(suffix || '');
  if (!s) return { text: s, mutated: false, firstMutatedLine: Infinity };
  const lines = s.split('\n');
  const nLines = lines.length;

  // Guard 0: never touch content inside an unclosed code fence or unclosed multi-line display math.
  let openFence = null;
  let openMath = '';
  for (let i = 0; i < nLines; i++) {
    const ln = lines[i];
    if (openFence) {
      if (closesFence(openFence, ln)) openFence = null;
      continue;
    }
    if (!openMath) {
      const f = parseFenceRun(ln);
      if (f) { openFence = f; continue; }
    }
    openMath = advanceDisplayMathState(ln, openMath);
  }
  if (openFence || openMath || (s.includes('\\begin') && buildBlockLatexEnvInfo(lines).unclosedAtEOF.size > 0)) {
    return { text: s, mutated: false, firstMutatedLine: Infinity, openBlock: true };
  }

  let workingLines = lines;
  let mutated = false;
  let firstMutatedLine = Infinity;

  // Step 1: hold back an incomplete trailing table divider or incomplete trailing body row (no trailing \n yet).
  let truncatedTableTail = false;
  if (!s.endsWith('\n') && nLines >= 2) {
    const lastIdx = nLines - 1;
    const lastLine = workingLines[lastIdx];
    const prevLine = workingLines[lastIdx - 1];
    const inProgressDivider = /^[ \t]*\|[ \t:\-|]*$/.test(lastLine)
      || /^[ \t]*:?-+:?[ \t]*(?:\|[ \t]*:?-+:?[ \t]*)*\|?[ \t]*$/.test(lastLine);
    if (inProgressDivider && hasUnescapedTablePipe(prevLine) && parseTableDivider(prevLine) === 0) {
      workingLines = workingLines.slice(0, lastIdx);
      truncatedTableTail = true;
      mutated = true;
      firstMutatedLine = Math.min(firstMutatedLine, lastIdx - 1);
    } else if (/^[ \t]*\|/.test(lastLine) || hasUnescapedTablePipe(lastLine)) {
      let k = lastIdx - 1;
      while (k >= 1 && workingLines[k].trim() && hasUnescapedTablePipe(workingLines[k]) && parseTableDivider(workingLines[k]) === 0) {
        k--;
      }
      if (k >= 1 && parseTableDivider(workingLines[k]) > 0 && hasUnescapedTablePipe(workingLines[k - 1])) {
        workingLines = workingLines.slice(0, lastIdx);
        truncatedTableTail = true;
        mutated = true;
        firstMutatedLine = Math.min(firstMutatedLine, k - 1);
      }
    }
  }

  if (!workingLines.length) {
    return { text: '', mutated: true, firstMutatedLine: 0 };
  }

  // Step 2: repair the final line's trailing half-written link/image or unclosed emphasis (outside code/math).
  // When Step 1 rolled back an incomplete trailing table row, the new final line is a completed table
  // row: appending a closing marker after its trailing `|` would corrupt the table's right boundary.
  // Ordinary prose lines that merely contain `|` still converge through Step 2.
  const tailIdx = workingLines.length - 1;
  let tail = workingLines[tailIdx];
  const tailIsCompletedTableRow = truncatedTableTail && hasUnescapedTablePipe(tail) && (
    /^[ \t]*\|/.test(tail)
    || (hasTrailingUnescapedPipe(tail) && splitTableRow(tail).length >= 2)
    || (tailIdx >= 1 && parseTableDivider(workingLines[tailIdx - 1]) > 0)
  );
  if (tail && !tailIsCompletedTableRow) {
    const st = makeInlineScanState();
    const len = tail.length;
    let masked = '';
    let hasUnclosedMath = false;
    let unclosedCodePos = -1;
    let unclosedCodeTicks = 0;
    let i = 0;
    while (i < len) {
      const ch = tail[i];
      if (ch === '\\' && i + 1 < len) {
        const nx = tail[i + 1];
        if (nx === '(' || nx === '[' || nx === 'b') {
          const end = skipClosedInlineAtomicSpan(tail, i, st, len);
          if (end !== -1) {
            masked += ' '.repeat(end - i);
            i = end;
            continue;
          }
          if (nx === '(' || nx === '[') {
            hasUnclosedMath = true;
            break;
          }
        }
        masked += '  ';
        i += 2;
        continue;
      }
      if (ch === '`') {
        let r = 1;
        while (i + r < len && tail[i + r] === '`') r++;
        const end = findCodeSpanEnd(tail, i, r, st, len);
        if (end !== -1) {
          masked += ' '.repeat(end - i);
          i = end;
          continue;
        }
        unclosedCodePos = i;
        unclosedCodeTicks = r;
        break;
      }
      if (ch === '$') {
        let r = 1;
        while (i + r < len && tail[i + r] === '$') r++;
        const end = skipClosedInlineAtomicSpan(tail, i, st, len);
        if (end !== -1) {
          masked += ' '.repeat(end - i);
          i = end;
          continue;
        }
        const after = tail[i + r] || '';
        if (r === 2 || (r === 1 && after && !/\s/.test(after) && !/^(?:\d+(?:\b|[.,]\d)|\s|[{(])/.test(tail.slice(i + 1)))) {
          hasUnclosedMath = true;
          break;
        }
        masked += ' '.repeat(r);
        i += r;
        continue;
      }
      masked += ch;
      i++;
    }

    if (!hasUnclosedMath) {
      const codeTailSuffix = unclosedCodePos >= 0 ? tail.slice(unclosedCodePos) : '';
      let nextTail = unclosedCodePos >= 0 ? tail.slice(0, unclosedCodePos) : tail;
      // Strip trailing half-written ![alt](dest... or ![alt... or [label](dest...
      const halfImgDest = /!\[([^\[\]]*)\]\([^)]*$/.exec(masked);
      const halfImgLabel = !halfImgDest ? /!\[([^\[\]]*)$/.exec(masked) : null;
      const halfLinkDest = !halfImgDest && !halfImgLabel ? /\[([^\[\]]*)\]\([^)]*$/.exec(masked) : null;
      const match = halfImgDest || halfImgLabel || halfLinkDest;
      if (match) {
        const mIdx = match.index;
        const labelLen = match[1].length;
        const labelOffset = nextTail[mIdx] === '!' ? mIdx + 2 : mIdx + 1;
        nextTail = nextTail.slice(0, mIdx) + nextTail.slice(labelOffset, labelOffset + labelLen);
        masked = masked.slice(0, mIdx) + masked.slice(labelOffset, labelOffset + labelLen);
      }

      // Balance odd unclosed `**` or `*` on the final line (or prefix before unclosed inline code).
      if (!/^[ \t]*(?:[-*_][ \t]*){3,}$/.test(masked)) {
        const listPrefixLen = (/^[ \t]*(?:>[ \t]*)*\*[ \t]+/.exec(masked)?.[0] || '').length;
        const scanSlice = masked.slice(listPrefixLen);
        let doubleCount = 0;
        let lastDouble = -1;
        let singleCount = 0;
        let lastSingle = -1;
        let mixedStars = false;
        for (let p = 0; p < scanSlice.length;) {
          if (scanSlice[p] !== '*') { p++; continue; }
          let r = 1;
          while (p + r < scanSlice.length && scanSlice[p + r] === '*') r++;
          if (r >= 3) mixedStars = true;
          else if (r === 2) { doubleCount++; lastDouble = listPrefixLen + p; }
          else { singleCount++; lastSingle = listPrefixLen + p; }
          p += r;
        }
        if (!mixedStars) {
          const trimEndLen = nextTail.replace(/[ \t]+$/, '').length;
          if ((doubleCount & 1) === 1 && lastDouble >= 0) {
            const inner = nextTail.slice(lastDouble + 2, trimEndLen);
            if (inner && !/^\s/.test(inner)) {
              nextTail = nextTail.slice(0, trimEndLen) + '**' + nextTail.slice(trimEndLen);
            }
          } else if ((singleCount & 1) === 1 && lastSingle >= 0) {
            const inner = nextTail.slice(lastSingle + 1, trimEndLen);
            if (inner && !/^\s/.test(inner)) {
              nextTail = nextTail.slice(0, trimEndLen) + '*' + nextTail.slice(trimEndLen);
            }
          }
        }
      }

      if (unclosedCodePos >= 0) {
        const codeInner = codeTailSuffix.slice(unclosedCodeTicks);
        if (codeInner) {
          nextTail += codeTailSuffix + '`'.repeat(unclosedCodeTicks);
        } else {
          // Strip lone trailing opening backticks (`foo \``) while streaming so literal backticks don't flash.
          nextTail += '';
        }
      }

      if (nextTail !== tail) {
        workingLines = workingLines.slice();
        workingLines[tailIdx] = nextTail;
        mutated = true;
        firstMutatedLine = Math.min(firstMutatedLine, tailIdx);
      }
    }
  }

  return {
    text: mutated ? workingLines.join('\n') : s,
    mutated,
    firstMutatedLine,
  };
}

export function parseMarkdown(text, options = {}) {
  return parseMarkdownInternal(text, options, 0);
}

function parseMarkdownInternal(text, options = {}, depth = 0) {
  const raw = String(text || '');
  const norm = raw.includes('\r') ? raw.replace(/\r\n?/g, '\n') : raw;
  const reuse = depth === 0 && Array.isArray(options?.reuse) && options.reuse.length ? options.reuse : null;
  const includeRaw = depth === 0 && Boolean(options?.includeRaw || reuse);
  const streaming = Boolean(options?.streaming);
  const streamingOut = options?.streamingOut && typeof options.streamingOut === 'object' ? options.streamingOut : null;
  const innerOptions = {
    relativeLinks: Boolean(options?.relativeLinks),
    images: Boolean(options?.images),
    allowAttachments: Boolean(options?.allowAttachments),
    ...(options?.safeURL ? { safeURL: options.safeURL } : {}),
  };

  const blocks = [];
  let startOffset = 0;
  let reuseIdx = 0;

  if (reuse && typeof options?.prevText === 'string' && options.prevText) {
    const prevNorm = options.prevText.includes('\r') ? options.prevText.replace(/\r\n?/g, '\n') : options.prevText;
    let k = 0;
    let maxSealed = 0;
    while (k < reuse.length) {
      const se = reuse[k]?.sealedEnd;
      if (!Number.isInteger(se) || se <= maxSealed || se > norm.length || se > prevNorm.length) break;
      maxSealed = se;
      k++;
    }
    if (k > 0) {
      if (norm.slice(0, maxSealed) !== prevNorm.slice(0, maxSealed)) {
        let lo = 0;
        let hi = k;
        while (lo < hi) {
          const mid = (lo + hi + 1) >> 1;
          const se = reuse[mid - 1].sealedEnd;
          if (norm.slice(0, se) === prevNorm.slice(0, se)) lo = mid;
          else hi = mid - 1;
        }
        k = lo;
        maxSealed = k > 0 ? reuse[k - 1].sealedEnd : 0;
      }
      for (let j = 0; j < k; j++) {
        const entry = reuse[j];
        blocks.push({
          type: 'reused',
          index: j,
          raw: entry.raw,
          blockType: entry.type,
          sealedEnd: entry.sealedEnd,
        });
      }
      startOffset = maxSealed;
      reuseIdx = k;
    }
  }

  const rawSuffix = startOffset ? norm.slice(startOffset) : norm;
  const repair = streaming ? repairStreamingTail(rawSuffix) : { text: rawSuffix, mutated: false, firstMutatedLine: Infinity, openBlock: false };
  if ((repair.mutated || repair.openBlock) && streamingOut) streamingOut.repaired = true;

  const suffix = repair.text;
  const rawLines = repair.mutated ? rawSuffix.split('\n') : null;
  const lines = suffix.split('\n');
  const envInfo = suffix.includes('\\begin') ? buildBlockLatexEnvInfo(lines) : null;

  let lineStarts = null;
  let lineEnds = null;
  if (includeRaw) {
    const srcLines = rawLines || lines;
    lineStarts = new Array(lines.length);
    lineEnds = new Array(lines.length);
    let pos = startOffset;
    for (let li = 0; li < lines.length; li++) {
      lineStarts[li] = pos;
      const len = li < repair.firstMutatedLine && li < srcLines.length ? srcLines[li].length : lines[li].length;
      pos += len;
      lineEnds[li] = pos;
      pos += 1;
    }
  }

  let canReuseSuffix = Boolean(reuse);
  const attachMetaRange = (block, startOff, endOff, endLine, sealable, tainted = false) => {
    block.raw = tainted ? null : norm.slice(startOff, endOff);
    block._startOff = startOff;
    block._endOff = endOff;
    block._endLine = endLine;
    block._sealable = tainted ? false : sealable;
    if (tainted) block._tainted = true;
  };
  const attachMeta = (block, startLine, endLine, sealable, tainted = false) => {
    const isTainted = tainted || endLine >= repair.firstMutatedLine;
    attachMetaRange(block, lineStarts[startLine], lineEnds[endLine], endLine, sealable, isTainted);
  };
  const tryReuseRange = (blockType, startOff, endOff, endLine, sealable) => {
    if (!canReuseSuffix || endLine >= repair.firstMutatedLine) return false;
    const rawBlock = norm.slice(startOff, endOff);
    const prev = reuse[reuseIdx];
    if (prev && prev.type === blockType && typeof prev.raw === 'string' && prev.raw === rawBlock) {
      blocks.push({
        type: 'reused',
        index: reuseIdx++,
        raw: rawBlock,
        blockType,
        _startOff: startOff,
        _endOff: endOff,
        _endLine: endLine,
        _sealable: sealable,
      });
      return true;
    }
    canReuseSuffix = false;
    return false;
  };
  const tryReuse = (blockType, startLine, endLine, sealable) => {
    if (!canReuseSuffix) return false;
    if (endLine >= repair.firstMutatedLine) {
      canReuseSuffix = false;
      return false;
    }
    return tryReuseRange(blockType, lineStarts[startLine], lineEnds[endLine], endLine, sealable);
  };

  // O(N) memoized forward closer lookup for mid-line `$$` / `\[` inside paragraphs/lists.
  const nextCloserCache = { '$$': null, '\\]': null };
  const findNextDisplayCloser = (fromLine, closer) => {
    const start = fromLine + 1;
    if (start >= lines.length) return { closeLine: -1, hitEOF: true };
    const cached = nextCloserCache[closer];
    if (cached && start >= cached.validFrom && start <= cached.hitLine) {
      return cached.hitType === 'close'
        ? { closeLine: cached.hitLine, hitEOF: false }
        : { closeLine: -1, hitEOF: cached.hitLine === lines.length };
    }
    for (let k = start; k < lines.length; k++) {
      if (parseFenceRun(lines[k])) {
        nextCloserCache[closer] = { validFrom: start, hitLine: k, hitType: 'stop' };
        return { closeLine: -1, hitEOF: false };
      }
      const hit = findUnescapedDisplayCloser(lines[k], closer);
      if (hit?.abortedByCode) {
        nextCloserCache[closer] = { validFrom: start, hitLine: k, hitType: 'stop' };
        return { closeLine: -1, hitEOF: false };
      }
      if (hit) {
        nextCloserCache[closer] = { validFrom: start, hitLine: k, hitType: 'close' };
        return { closeLine: k, hitEOF: false };
      }
    }
    nextCloserCache[closer] = { validFrom: start, hitLine: lines.length, hitType: 'stop' };
    return { closeLine: -1, hitEOF: true };
  };

  let para = [];
  let paraStart = 0;
  let paraStartOff = -1;
  let paraEnd = 0;
  let paraMathCloser = '';
  let paraMathCloseLine = -1;
  let paraHasUnclosedMath = false;

  const blockMathMiss = {
    '$$': { missFrom: Infinity, deadStart: -1, deadEnd: -1 },
    '\\]': { missFrom: Infinity, deadStart: -1, deadEnd: -1 },
  };

  const flush = (atEOF = false) => {
    if (para.length) {
      const startOff = includeRaw ? (paraStartOff >= 0 ? paraStartOff : lineStarts[paraStart]) : 0;
      const endOff = includeRaw ? lineEnds[paraEnd] : 0;
      const hasPendingEnv = envInfo ? para.some((_, idx) => (paraStart + idx) >= envInfo.minUnclosedLine) : false;
      const pendingMathOpener = paraHasUnclosedMath || hasPendingEnv || /^[ \t]{0,8}(?:\$\$(?!\$)|\\\[)/.test(para[0]);
      const useStreamingInline = streaming && atEOF;
      const inlineState = useStreamingInline ? { repaired: false } : null;
      if (!(includeRaw && !pendingMathOpener && !useStreamingInline && tryReuseRange('para', startOff, endOff, paraEnd, false))) {
        const block = {
          type: 'para',
          inline: parseInline(para.join('\n'), useStreamingInline ? { ...innerOptions, streaming: true, _streamingState: inlineState } : innerOptions),
        };
        if (inlineState?.repaired && streamingOut) streamingOut.repaired = true;
        if (includeRaw) {
          attachMetaRange(block, startOff, endOff, paraEnd, false, Boolean(inlineState?.repaired || paraEnd >= repair.firstMutatedLine));
          if (pendingMathOpener || inlineState?.repaired) block._unclosedMathCandidate = true;
        }
        blocks.push(block);
      }
    }
    para = [];
    paraStartOff = -1;
    paraMathCloser = '';
    paraMathCloseLine = -1;
    paraHasUnclosedMath = false;
  };

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];

    // Active mid-line display math inside `para` continues across blank/block-looking lines up to its verified closer.
    if (paraMathCloser) {
      paraEnd = i;
      para.push(line);
      if (i >= paraMathCloseLine) {
        paraMathCloser = advanceDisplayMathState(line, paraMathCloser);
        if (paraMathCloser) {
          const r = findNextDisplayCloser(i, paraMathCloser);
          if (r.closeLine !== -1) paraMathCloseLine = r.closeLine;
          else {
            paraMathCloser = '';
            paraMathCloseLine = -1;
            if (r.hitEOF) paraHasUnclosedMath = true;
          }
        } else {
          paraMathCloseLine = -1;
        }
      }
      continue;
    }

    const fence = parseFenceRun(line);
    if (fence) {
      flush();
      const startLine = i;
      const body = [];
      i++;
      while (i < lines.length && !closesFence(fence, lines[i])) body.push(lines[i++]);
      const closed = i < lines.length;
      const endLine = closed ? i : lines.length - 1;
      if (includeRaw && tryReuse('code', startLine, endLine, closed)) continue;
      const block = { type: 'code', lang: fence.lang, text: body.join('\n') };
      if (!closed) block.unclosed = true;
      if (includeRaw) attachMeta(block, startLine, endLine, closed);
      blocks.push(block);
      continue;
    }

    if (!line.trim()) { flush(); continue; }

    const mathBlk = (line.includes('$$') || line.includes('\\[') || (envInfo && line.includes('\\begin')))
      ? tryParseDisplayMathBlock(lines, i, blockMathMiss, envInfo, streaming)
      : null;
    if (mathBlk) {
      flush();
      const startLine = i;
      const endLine = mathBlk.endLine;
      i = endLine;
      const hasTrailing = Boolean(mathBlk.after);
      const mathStartOff = includeRaw ? lineStarts[startLine] : 0;
      const mathEndOff = includeRaw ? (hasTrailing ? lineStarts[endLine] + mathBlk.closeEndOffset : lineEnds[endLine]) : 0;
      const mathSealable = mathBlk.closed && !hasTrailing;
      if (!(includeRaw && tryReuseRange('math', mathStartOff, mathEndOff, endLine, mathSealable))) {
        const block = { type: 'math', text: mathBlk.text };
        if (!mathBlk.closed) block.unclosed = true;
        if (!mathBlk.closed && streaming && streamingOut) streamingOut.repaired = true;
        if (includeRaw) {
          attachMetaRange(block, mathStartOff, mathEndOff, endLine, mathSealable, endLine >= repair.firstMutatedLine);
          if (!mathBlk.closed && streaming) block._unclosedMathCandidate = true;
        }
        blocks.push(block);
      }
      if (hasTrailing) {
        paraStart = endLine;
        paraStartOff = mathEndOff;
        paraEnd = endLine;
        const trailingText = mathBlk.after.trimStart();
        para.push(trailingText);
        if (trailingText.includes('$$') || trailingText.includes('\\[')) {
          const nextCloser = advanceDisplayMathState(trailingText, '');
          if (nextCloser) {
            const r = findNextDisplayCloser(endLine, nextCloser);
            if (r.closeLine !== -1) { paraMathCloser = nextCloser; paraMathCloseLine = r.closeLine; }
            else if (r.hitEOF) paraHasUnclosedMath = true;
          }
        }
      }
      continue;
    }

    // CommonMark §4.4: 4-space or tab indented code block (cannot interrupt a paragraph).
    if (!para.length && /^(?: {4}|\t)/.test(line)) {
      const startLine = i;
      const rawCodeLines = [line.replace(/^(?: {0,3}\t| {4})/, '')];
      let lastNonBlankOffset = 0;
      let k = i + 1;
      while (k < lines.length) {
        const ln = lines[k];
        if (/^(?: {4}|\t)/.test(ln)) {
          rawCodeLines.push(ln.replace(/^(?: {0,3}\t| {4})/, ''));
          if (ln.trim()) lastNonBlankOffset = rawCodeLines.length - 1;
          k++;
        } else if (!ln.trim()) {
          rawCodeLines.push('');
          k++;
        } else {
          break;
        }
      }
      const keptCount = lastNonBlankOffset + 1;
      const endLine = startLine + keptCount - 1;
      i = endLine;
      if (includeRaw && tryReuse('code', startLine, endLine, false)) continue;
      const block = { type: 'code', lang: '', text: rawCodeLines.slice(0, keptCount).join('\n') };
      if (includeRaw) attachMeta(block, startLine, endLine, false);
      blocks.push(block);
      continue;
    }

    const heading = HEADING.exec(line);
    if (heading) {
      flush();
      if (includeRaw && tryReuse('heading', i, i, true)) continue;
      const block = { type: 'heading', level: heading[1].length, inline: parseInline(heading[2], innerOptions) };
      if (includeRaw) attachMeta(block, i, i, true);
      blocks.push(block);
      continue;
    }

    if (RULE.test(line)) {
      flush();
      if (includeRaw && tryReuse('rule', i, i, true)) continue;
      const block = { type: 'rule' };
      if (includeRaw) attachMeta(block, i, i, true);
      blocks.push(block);
      continue;
    }

    let quote = QUOTE.exec(line);
    if (quote && depth < MAX_CONTAINER_DEPTH) {
      flush();
      const startLine = i;
      const body = [quote[1]];
      i++;
      while (i < lines.length && (quote = QUOTE.exec(lines[i]))) { body.push(quote[1]); i++; }
      i--;
      const calloutMatch = body.length >= 2 ? CALLOUT_TAG_RE.exec(body[0].trim()) : null;
      const blockType = calloutMatch ? 'callout' : 'quote';
      const isAtEOF = i === lines.length - 1;
      if (includeRaw && !(streaming && isAtEOF) && tryReuse(blockType, startLine, i, false)) continue;
      const childStreamingOut = streaming && isAtEOF ? { repaired: false } : null;
      const childOpts = childStreamingOut ? { ...innerOptions, streaming: true, streamingOut: childStreamingOut } : innerOptions;
      const block = calloutMatch
        ? { type: 'callout', kind: calloutMatch[1].toLowerCase(), blocks: parseMarkdownInternal(body.slice(1).join('\n'), childOpts, depth + 1) }
        : { type: 'quote', blocks: parseMarkdownInternal(body.join('\n'), childOpts, depth + 1) };
      if (childStreamingOut?.repaired && streamingOut) streamingOut.repaired = true;
      if (includeRaw) attachMeta(block, startLine, i, false, Boolean(childStreamingOut?.repaired));
      blocks.push(block);
      continue;
    }

    if (hasUnescapedTablePipe(line) && i + 1 < lines.length) {
      const dividerCols = parseTableDivider(lines[i + 1]);
      if (dividerCols > 0) {
        const headRaw = splitTableRow(line);
        if (headRaw.length === dividerCols) {
          flush();
          const start = i;
          i += 2;
          while (i < lines.length && lines[i].trim() && hasUnescapedTablePipe(lines[i])) i++;
          const endLine = i - 1;
          i = endLine;
          if (includeRaw && tryReuse('table', start, endLine, false)) continue;
          const head = headRaw.map((c) => parseInline(c, innerOptions));
          const rows = [];
          for (let r = start + 2; r <= endLine; r++) {
            const row = tableCells(lines[r], innerOptions);
            if (row.length > head.length) row.length = head.length;
            else while (row.length < head.length) row.push([]);
            rows.push(row);
          }
          const block = { type: 'table', head, rows, source: lines.slice(start, endLine + 1).join('\n') };
          if (includeRaw) attachMeta(block, start, endLine, false);
          blocks.push(block);
          continue;
        }
      }
    }

    const firstItem = depth < MAX_CONTAINER_DEPTH ? parseListItemLine(line) : null;
    if (firstItem && (!para.length || !firstItem.ordered || canOrderedItemInterruptParagraph(firstItem, para, lines, i))) {
      flush();
      const startLine = i;
      const ordered = firstItem.ordered;
      const listStart = firstItem.start;
      const rawItems = [];
      let curLines = [firstItem.rest];
      let curMarkerIndent = firstItem.markerIndent;
      let curItemIndent = firstItem.itemIndent;
      let curHasBlank = false;
      let openItemFence = null;
      let listMathCloser = '';
      let listMathCloseLine = -1;
      let listEnvEndLine = -1;
      let listHasUnclosedMath = false;
      let barrierCache = null;

      const findListDisplayCloser = (fromLine, closer, baseIndent) => {
        const r = findNextDisplayCloser(fromLine, closer);
        if (r.closeLine === -1) return r;
        if (
          !barrierCache
          || baseIndent !== barrierCache.baseIndent
          || fromLine < barrierCache.validFrom
          || fromLine >= barrierCache.barrierLine
          || (barrierCache.barrierLine > r.closeLine && r.closeLine > barrierCache.checkedTo)
        ) {
          let barrierLine = Infinity;
          for (let bk = fromLine + 1; bk <= r.closeLine; bk++) {
            if (HEADING.test(lines[bk])) { barrierLine = bk; break; }
            const maybeSib = parseListItemLine(lines[bk]);
            if (maybeSib && maybeSib.markerIndent <= baseIndent) { barrierLine = bk; break; }
          }
          barrierCache = { validFrom: fromLine, checkedTo: r.closeLine, barrierLine, baseIndent };
        }
        if (barrierCache.barrierLine > fromLine && barrierCache.barrierLine <= r.closeLine) {
          return { closeLine: -1, hitEOF: false };
        }
        return r;
      };

      const syncItemLineState = (stripped, lineIdx, baseIndent) => {
        if (openItemFence) {
          if (closesFence(openItemFence, stripped)) openItemFence = null;
          return;
        }
        const f = parseFenceRun(stripped);
        if (f) {
          openItemFence = f;
          return;
        }
        if (envInfo) {
          const op = envInfo.firstOpenOnLine.get(lineIdx);
          if (op) {
            const hit = envInfo.openMap.get(`${lineIdx}:${op.col}`);
            if (hit && hit.endLine > lineIdx) listEnvEndLine = Math.max(listEnvEndLine, hit.endLine);
            else if (!hit) listHasUnclosedMath = true;
          }
        }
        if (listMathCloser) {
          if (lineIdx >= listMathCloseLine) {
            listMathCloser = advanceDisplayMathState(stripped, listMathCloser);
            if (listMathCloser) {
              const r = findListDisplayCloser(lineIdx, listMathCloser, baseIndent);
              if (r.closeLine !== -1) listMathCloseLine = r.closeLine;
              else {
                listMathCloser = '';
                listMathCloseLine = -1;
                if (r.hitEOF) listHasUnclosedMath = true;
              }
            } else {
              listMathCloseLine = -1;
            }
          }
        } else if (stripped.includes('$$') || stripped.includes('\\[')) {
          const nextCloser = advanceDisplayMathState(stripped, '');
          if (nextCloser) {
            const r = findListDisplayCloser(lineIdx, nextCloser, baseIndent);
            if (r.closeLine !== -1) {
              listMathCloser = nextCloser;
              listMathCloseLine = r.closeLine;
            } else if (r.hitEOF) {
              listHasUnclosedMath = true;
            }
          }
        }
      };

      syncItemLineState(firstItem.rest, i, curMarkerIndent);
      let lastItemLine = i;
      i++;
      while (i < lines.length) {
        const ln = lines[i];
        if (openItemFence) {
          const stripped = stripColumns(ln, curItemIndent);
          curLines.push(stripped);
          syncItemLineState(stripped, i, curMarkerIndent);
          lastItemLine = i;
          i++;
          continue;
        }
        if (listMathCloser || i <= listEnvEndLine) {
          if (parseFenceRun(ln)) break;
          const stripped = stripColumns(ln, curItemIndent);
          curLines.push(stripped);
          syncItemLineState(stripped, i, curMarkerIndent);
          lastItemLine = i;
          i++;
          continue;
        }
        if (!ln.trim()) {
          let k = i + 1;
          while (k < lines.length && !lines[k].trim()) k++;
          if (k >= lines.length) break;
          const nextCols = leadingColumns(lines[k]);
          if (nextCols >= curItemIndent) {
            while (i < k) { curLines.push(''); i++; }
            curHasBlank = true;
            continue;
          }
          const nextItem = parseListItemLine(lines[k]);
          if (nextItem && nextItem.markerIndent <= curMarkerIndent && nextItem.ordered === ordered) {
            rawItems.push({ lines: curLines, hasBlank: curHasBlank });
            curLines = [nextItem.rest];
            curMarkerIndent = nextItem.markerIndent;
            curItemIndent = nextItem.itemIndent;
            curHasBlank = true;
            openItemFence = null;
            listMathCloser = '';
            listMathCloseLine = -1;
            listEnvEndLine = -1;
            syncItemLineState(nextItem.rest, k, curMarkerIndent);
            lastItemLine = k;
            i = k + 1;
            continue;
          }
          break;
        }

        const cols = leadingColumns(ln);
        const nextItem = parseListItemLine(ln);
        if (nextItem && nextItem.markerIndent <= curMarkerIndent) {
          if (nextItem.ordered !== ordered) break;
          rawItems.push({ lines: curLines, hasBlank: curHasBlank });
          curLines = [nextItem.rest];
          curMarkerIndent = nextItem.markerIndent;
          curItemIndent = nextItem.itemIndent;
          curHasBlank = false;
          openItemFence = null;
          listMathCloser = '';
          listMathCloseLine = -1;
          listEnvEndLine = -1;
          syncItemLineState(nextItem.rest, i, curMarkerIndent);
          lastItemLine = i;
          i++;
          continue;
        }
        if (cols >= curItemIndent) {
          const stripped = stripColumns(ln, curItemIndent);
          curLines.push(stripped);
          syncItemLineState(stripped, i, curMarkerIndent);
          lastItemLine = i;
          i++;
          continue;
        }
        if (nextItem || cols >= 2) {
          const stripped = cols >= 2 ? stripColumns(ln, Math.min(cols, curItemIndent)) : ln.trimStart();
          curLines.push(stripped);
          syncItemLineState(stripped, i, curMarkerIndent);
          lastItemLine = i;
          i++;
          continue;
        }
        break;
      }

      rawItems.push({ lines: curLines, hasBlank: curHasBlank });
      i = lastItemLine;
      const isAtEOF = lastItemLine === lines.length - 1;
      if (includeRaw && !listHasUnclosedMath && !(streaming && isAtEOF) && tryReuse('list', startLine, lastItemLine, false)) {
        continue;
      }

      let listRepaired = false;
      const parsedItems = rawItems.map((entry, idx) => {
        const itemLines = entry.lines;
        let needsBlockParse = entry.hasBlank;
        if (!needsBlockParse) {
          for (let li = 0; li < itemLines.length; li++) {
            const il = itemLines[li];
            if (parseFenceRun(il) || QUOTE.test(il) || HEADING.test(il) || RULE.test(il)) {
              needsBlockParse = true;
              break;
            }
            if (li > 0 && parseListItemLine(il)) {
              needsBlockParse = true;
              break;
            }
            if (hasUnescapedTablePipe(il) && li + 1 < itemLines.length && parseTableDivider(itemLines[li + 1]) > 0) {
              needsBlockParse = true;
              break;
            }
          }
        }
        const isLastItemAtEOF = streaming && isAtEOF && idx === rawItems.length - 1;
        if (needsBlockParse) {
          const childStreamingOut = isLastItemAtEOF ? { repaired: false } : null;
          const itemOpts = childStreamingOut ? { ...innerOptions, streaming: true, streamingOut: childStreamingOut } : innerOptions;
          const blocks = parseMarkdownInternal(itemLines.join('\n'), itemOpts, depth + 1);
          if (childStreamingOut?.repaired) listRepaired = true;
          return { type: 'item', blocks };
        }
        // Tight single-block item: preserve flat InlineNode[] AST contract (trimming continuation indent).
        const normalizedLines = itemLines.map((ln, li) => (li === 0 ? ln : ln.trim()));
        const inlineState = isLastItemAtEOF ? { repaired: false } : null;
        const tokens = parseInline(
          normalizedLines.join('\n'),
          isLastItemAtEOF ? { ...innerOptions, streaming: true, _streamingState: inlineState } : innerOptions,
        );
        if (inlineState?.repaired) listRepaired = true;
        return tokens;
      });
      if (listRepaired && streamingOut) streamingOut.repaired = true;

      const block = { type: 'list', ordered, start: listStart, items: parsedItems };
      if (includeRaw) {
        attachMeta(block, startLine, lastItemLine, false, listRepaired);
        if (listHasUnclosedMath) block._unclosedMathCandidate = true;
      }
      blocks.push(block);
      continue;
    }

    if (!para.length) {
      paraStart = i;
      paraStartOff = -1;
    }
    paraEnd = i;
    para.push(line);
    if (line.includes('$$') || line.includes('\\[')) {
      const nextCloser = advanceDisplayMathState(line, '');
      if (nextCloser) {
        const r = findNextDisplayCloser(i, nextCloser);
        if (r.closeLine !== -1) {
          paraMathCloser = nextCloser;
          paraMathCloseLine = r.closeLine;
        } else if (r.hitEOF) {
          paraHasUnclosedMath = true;
        }
      }
    }
  }
  flush(true);

  if (includeRaw) {
    const minMathMiss = Math.min(
      blockMathMiss['$$'].missFrom,
      blockMathMiss['\\]'].missFrom,
      envInfo ? envInfo.minUnclosedLine : Infinity,
    );
    let freezeSealing = false;
    for (let j = 0; j < blocks.length; j++) {
      const b = blocks[j];
      if (b._unclosedMathCandidate || b._tainted || (b._endLine !== undefined && b._endLine >= minMathMiss)) {
        freezeSealing = true;
      }
      if (b._startOff === undefined) continue;
      if (!freezeSealing && j + 1 < blocks.length) {
        const nextStart = blocks[j + 1]._startOff;
        const hasBlankLine = nextStart > b._endOff + 1;
        b.sealedEnd = (b._sealable || hasBlankLine) ? nextStart : 0;
      } else {
        b.sealedEnd = 0;
      }
      delete b._startOff;
      delete b._endOff;
      delete b._endLine;
      delete b._sealable;
      delete b._tainted;
      delete b._unclosedMathCandidate;
    }
  }
  return blocks;
}

// relativeDest is a document destination a file preview may resolve itself:
// no scheme (javascript:, data:, file:), no protocol-relative //host, no
// control characters, at most 2 KiB.
export function relativeDest(dest) {
  const s = String(dest || '');
  if (!s || s.length > 2048 || /[\x00-\x1f]/.test(s)) return '';
  if (/^[a-z][\w+.-]*:/i.test(s)) {
    const file = codePath(s);
    if (!file || /^[a-z][\w+.-]*:/i.test(file.path)) return '';
  }
  if (s.startsWith('//')) return '';
  return s;
}

function attachmentDest(dest) {
  const s = String(dest || '');
  if (!s || s.length > 2048 || /[\x00-\x1f]/.test(s)) return '';
  if (!s.startsWith('attachment:') || s.length <= 'attachment:'.length) return '';
  return s;
}

function scanMarkdownLink(s, start, scanState) {
  const n = s.length;
  const st = scanState || makeInlineScanState();
  const nl = s.indexOf('\n', start + 1);
  const limit = nl === -1 ? n : nl;
  let j = start + 1;
  while (j < limit) {
    const c = s[j];
    if (c === ']') break;
    if (c === '`') {
      let run = 1;
      while (j + run < limit && s[j + run] === '`') run++;
      const spanEnd = skipClosedInlineAtomicSpan(s, j, st, limit);
      j = spanEnd !== -1 ? spanEnd : j + run;
      continue;
    }
    if (c === '$') {
      let run = 1;
      while (j + run < limit && s[j + run] === '$') run++;
      const spanEnd = skipClosedInlineAtomicSpan(s, j, st, limit);
      j = spanEnd !== -1 ? spanEnd : j + run;
      continue;
    }
    if (c === '\\') {
      if (j + 1 >= limit) return { failUntil: limit };
      const nx = s[j + 1];
      if (nx === '(' || nx === '[' || nx === 'b') {
        const spanEnd = skipClosedInlineAtomicSpan(s, j, st, limit);
        if (spanEnd !== -1) {
          j = spanEnd;
          continue;
        }
      }
      const cc = s.charCodeAt(j + 1);
      if (cc === 10 || cc === 13 || cc === 0x2028 || cc === 0x2029) return { failUntil: j };
      j += 2;
      continue;
    }
    j++;
  }
  if (j >= limit) return { failUntil: limit };
  const closeBracket = j;
  if (s[closeBracket + 1] !== '(') return { failUntil: closeBracket };
  let i = closeBracket + 2;
  while (i < n && (s[i] === ' ' || s[i] === '\t')) i++;
  const angle = s[i] === '<';
  if (angle) i++;
  let destination = '';
  let segStart = i;
  let depth = 0;
  for (; i < n; i++) {
    const c = s[i];
    if (c === '\n' || c === '\r') return { failUntil: closeBracket };
    if (c === '\\' && i + 1 < n && DEST_ESCAPABLE.test(s[i + 1])) {
      if (i > segStart) destination += s.slice(segStart, i);
      destination += s[++i];
      segStart = i + 1;
      continue;
    }
    if (angle && c === '>') {
      if (i > segStart) destination += s.slice(segStart, i);
      segStart = ++i;
      break;
    }
    if (!angle) {
      if (c === '(') depth++;
      if (c === ')') {
        if (!depth) {
          if (i > segStart) destination += s.slice(segStart, i);
          segStart = i;
          break;
        }
        depth--;
      }
      if (/\s/.test(c)) {
        if (i > segStart) destination += s.slice(segStart, i);
        segStart = i;
        break;
      }
    }
  }
  if (i > segStart) destination += s.slice(segStart, i);
  while (i < n && (s[i] === ' ' || s[i] === '\t')) i++;
  // Optional link title `"..."` or `'...'`
  if (i < n && (s[i] === '"' || s[i] === "'")) {
    const quote = s[i++];
    while (i < n && s[i] !== quote && s[i] !== '\n' && s[i] !== '\r') {
      if (s[i] === '\\' && i + 1 < n) i += 2;
      else i += 1;
    }
    if (i >= n || s[i] !== quote) return { failUntil: closeBracket };
    i++;
    while (i < n && (s[i] === ' ' || s[i] === '\t')) i++;
  }
  if (s[i] !== ')' || !destination) return { failUntil: closeBracket };
  return { from: start, closeBracket, destination, end: i + 1 };
}

const WS_CHAR_RE = /\s/;
const PUNCT_CHAR_RE = /[\p{P}\p{S}]/u;
const CJK_CHAR_RE = /[\u2e80-\u9fff\uf900-\ufaff\uac00-\ud7af\uff00-\uffef]/;

function classifyBoundaryChar(ch) {
  if (!ch) return { ws: true, punct: false, cjk: false };
  if (WS_CHAR_RE.test(ch)) return { ws: true, punct: false, cjk: false };
  const punct = PUNCT_CHAR_RE.test(ch);
  const cjk = !punct && CJK_CHAR_RE.test(ch);
  return { ws: false, punct, cjk };
}

function coalesceTextNodes(nodes) {
  if (nodes.length <= 1) return nodes;
  const out = [];
  for (let i = 0; i < nodes.length; i++) {
    const cur = nodes[i];
    const prev = out.length > 0 ? out[out.length - 1] : null;
    if (cur.type === 'text' && prev?.type === 'text') {
      prev.text += cur.text;
    } else if (cur.type !== 'text' || cur.text) {
      out.push(cur);
    }
  }
  return out;
}

// Two-pass inline parser: Pass 1 tokenizes atomic constructs (`code`, `math`,
// `br`, `image`, `link`, autolinks, bare URLs) and delimiter runs (`*`, `_`,
// `~~`); Pass 2 resolves emphasis/strikethrough in strict O(N) time with
// CJK flanking relaxation, intraword `_` protection, and glob `*` safety.
export function parseInline(text, options = {}) {
  const s = String(text || '');
  const n = s.length;
  if (!n) return [];

  const tokens = []; // items: AST node OR { type: 'delim', char, len, origLen, canOpen, canClose, start, end }
  let buf = '';
  let textStart = 0;
  const flushText = (end) => {
    if (end > textStart) {
      const slice = textStart === 0 && end === n ? s : s.slice(textStart, end);
      buf = buf ? buf + slice : slice;
    }
    textStart = end;
  };
  const pushToken = (tok, at) => {
    flushText(at);
    if (buf) { tokens.push({ type: 'text', text: buf }); buf = ''; }
    tokens.push(tok);
  };

  const inLink = Boolean(options._inLink);
  const streaming = Boolean(options.streaming);
  const streamingState = options._streamingState || null;
  const trigger = options.images ? INLINE_TRIGGER_IMG : INLINE_TRIGGER;
  const scanState = makeInlineScanState();
  let badBracketEnd = -1;
  let linkSpan = null;
  let rejectedLinkClose = -1;
  let rejectedImgClose = -1;

  const getLinkSpan = (pos) => {
    if (pos < badBracketEnd) return null;
    if (linkSpan && pos >= linkSpan.from && pos < linkSpan.closeBracket) return linkSpan;
    const m = scanMarkdownLink(s, pos, scanState);
    if (m.failUntil !== undefined) {
      if (m.failUntil > badBracketEnd) badBracketEnd = m.failUntil;
      return null;
    }
    return (linkSpan = m);
  };

  const prevBoundaryState = (pos) => {
    if (pos <= textStart && !buf && tokens.length > 0) {
      const lastTok = tokens[tokens.length - 1];
      if (lastTok.type === 'br') return { ws: true, punct: false, cjk: false, char: '\n' };
      if (lastTok.type !== 'text' && lastTok.type !== 'delim') {
        // Atomic token (`code`, `math`, `link`, `image`) counts as non-ws, non-punct content.
        return { ws: false, punct: false, cjk: false, char: 'a' };
      }
    }
    const ch = pos > 0 ? s[pos - 1] : '';
    return { ...classifyBoundaryChar(ch), char: ch };
  };

  const nextBoundaryState = (endPos) => {
    if (endPos >= n) return { ws: true, punct: false, cjk: false, char: '' };
    const ch = s[endPos];
    if (ch === '`' || ch === '$' || (ch === '\\' && (s[endPos + 1] === '(' || s[endPos + 1] === '[' || s[endPos + 1] === 'b'))) {
      if (skipClosedInlineAtomicSpan(s, endPos, scanState, n) !== -1) {
        return { ws: false, punct: false, cjk: false, char: 'a' };
      }
    }
    return { ...classifyBoundaryChar(ch), char: ch };
  };

  let i = 0;
  while (i < n) {
    trigger.lastIndex = i;
    const hit = trigger.exec(s);
    if (!hit) break;
    i = hit.index;
    const c = s[i];

    if (c === '\\') {
      if (i + 1 < n) {
        const nx = s[i + 1];
        if (nx === '(' || nx === '[') {
          const isDisplay = nx === '[';
          const m = scanBackslashMath(s, i, isDisplay ? ']' : ')', scanState);
          if (m) {
            if (!m.empty) {
              pushToken({ type: 'math', text: m.text, display: m.display }, i);
              i = textStart = m.end;
            } else {
              i = m.end;
            }
            continue;
          }
          if (streaming && s.indexOf('\n', i) === -1) {
            if (streamingState) streamingState.repaired = true;
            break;
          }
        } else if (nx === 'b') {
          const envMap = getLatexEnvCloseMap(s, scanState);
          const end = envMap?.get(i);
          if (end !== undefined) {
            pushToken({ type: 'math', text: s.slice(i, end), display: true }, i);
            i = textStart = end;
            continue;
          }
        }
        if (ESCAPABLE.test(nx)) {
          flushText(i);
          buf += nx;
          i += 2;
          textStart = i;
          continue;
        }
      }
      i++;
      continue;
    }

    if (c === '$') {
      let runLen = 1;
      while (i + runLen < n && s[i + runLen] === '$') runLen++;
      if (runLen >= 3) {
        i += runLen;
        continue;
      }
      if (runLen === 2) {
        const m = scanDoubleDollarMath(s, i, scanState);
        if (m) {
          if (!m.empty) {
            pushToken({ type: 'math', text: m.text, display: true }, i);
            i = textStart = m.end;
          } else {
            i = m.end;
          }
          continue;
        }
        if (streaming && s.indexOf('\n', i) === -1) {
          if (streamingState) streamingState.repaired = true;
          break;
        }
        i += 2;
        continue;
      }
      const m = scanSingleDollarMath(s, i, scanState);
      if (m) {
        pushToken({ type: 'math', text: m.text, display: false }, i);
        i = textStart = m.end;
        continue;
      }
      if (streaming && s.indexOf('\n', i) === -1) {
        const after = s[i + 1] || '';
        const before = i > 0 ? s[i - 1] : '';
        if (after && !/\s/.test(after) && !/[A-Za-z0-9]/.test(before) && !/^(?:\d+(?:\b|[.,]\d)|[{(])/.test(s.slice(i + 1))) {
          if (streamingState) streamingState.repaired = true;
          break;
        }
      }
      i++;
      continue;
    }

    if (c === '`') {
      let len = 1;
      while (i + len < n && s[i + len] === '`') len++;
      const end = findCodeSpanEnd(s, i, len, scanState);
      if (end !== -1) {
        pushToken({ type: 'code', text: s.slice(i + len, end - len).replace(/^ (.*) $/, '$1') }, i);
        i = textStart = end;
        continue;
      }
      if (streaming && s.indexOf('\n', i) === -1) {
        if (streamingState) streamingState.repaired = true;
        break;
      }
      i += len;
      continue;
    }

    if (c === '<') {
      if (i + 3 < n && (s[i + 1] === 'b' || s[i + 1] === 'B') && (s[i + 2] === 'r' || s[i + 2] === 'R')) {
        BR_TAG_RE.lastIndex = i;
        const brMatch = BR_TAG_RE.exec(s);
        if (brMatch) {
          pushToken({ type: 'br' }, i);
          i = textStart = i + brMatch[0].length;
          continue;
        }
      }
      if (!inLink && i + 1 < n && (s[i + 1] === 'h' || s[i + 1] === 'H')) {
        ANGLE_URL_RE.lastIndex = i;
        const autoMatch = ANGLE_URL_RE.exec(s);
        if (autoMatch) {
          const href = safeAutoHref(autoMatch[1]);
          if (href) {
            pushToken({ type: 'link', href, relative: false, children: [{ type: 'text', text: autoMatch[1] }] }, i);
            i = textStart = i + autoMatch[0].length;
            continue;
          }
          // Shield rejected/credentialed `<https://...>` so inner `$` or `?u=https://...` never leaks.
          i += autoMatch[0].length;
          continue;
        }
      }
      i++;
      continue;
    }

    if (c === '!' && i + 1 < n && s[i + 1] === '[' && options.images) {
      const pos = i + 1;
      if (pos >= rejectedImgClose) {
        const m = getLinkSpan(pos);
        if (m) {
          const src = relativeDest(m.destination) || (options.allowAttachments ? attachmentDest(m.destination) : '');
          if (src) {
            pushToken({ type: 'image', alt: s.slice(pos + 1, m.closeBracket), src }, i);
            i = textStart = m.end;
            continue;
          }
          if (m.closeBracket > rejectedImgClose) rejectedImgClose = m.closeBracket;
        }
      }
      i++;
      continue;
    }

    if (c === '[') {
      if (!inLink && i >= rejectedLinkClose) {
        const m = getLinkSpan(i);
        if (m) {
          if (m.closeBracket > i + 1) {
            const href = safeHref(m.destination);
            const relative = href ? '' : (options.relativeLinks ? relativeDest(m.destination) : '');
            if (href || relative) {
              pushToken({
                type: 'link',
                href: href || relative,
                relative: Boolean(relative),
                children: parseInline(s.slice(i + 1, m.closeBracket), { ...options, _inLink: true, streaming: false }),
              }, i);
              i = textStart = m.end;
              continue;
            }
            // Shield rejected link destination `(dest)` containing `$` when this `[` is innermost (no unescaped `[` in label).
            const labelRaw = s.slice(i + 1, m.closeBracket);
            if (m.destination.includes('$') && !/(?<!\\)\[/.test(labelRaw)) {
              const labelNodes = parseInline(labelRaw, { ...options, streaming: false });
              if (labelNodes.length === 1 && labelNodes[0].type === 'text' && labelNodes[0].text === labelRaw) {
                i = m.end;
                continue;
              }
              flushText(i + 1);
              if (buf) { tokens.push({ type: 'text', text: buf }); buf = ''; }
              for (const ln of labelNodes) tokens.push(ln);
              textStart = m.closeBracket;
              i = m.end;
              continue;
            }
            if (m.closeBracket > rejectedLinkClose) rejectedLinkClose = m.closeBracket;
          } else if (m.destination.includes('$') && !safeHref(m.destination)) {
            // Empty label `[](dest)`: shield relative/unsafe destinations containing `$`.
            i = m.end;
            continue;
          }
        }
      }
      i++;
      continue;
    }

    if ((c === 'h' || c === 'H') && !inLink && hasHttpSchemeAt(s, i)) {
      const prevWasBr = i === textStart && !buf && tokens.length > 0 && tokens[tokens.length - 1].type === 'br';
      if (i === 0 || prevWasBr || URL_BEFORE.test(s[i - 1])) {
        const { end, rawValid } = scanUrlBoundary(s, i, isAsciiUrlCharCode);
        if (rawValid && end > i) {
          const rawUrl = trimBareUrl(s.slice(i, end));
          const href = safeAutoHref(rawUrl);
          if (href) {
            pushToken({ type: 'link', href, relative: false, children: [{ type: 'text', text: rawUrl }] }, i);
            i = textStart = i + rawUrl.length;
            continue;
          }
          i = Math.max(i + 1, end);
          continue;
        }
      }
      i++;
      continue;
    }

    if (c === '*' || c === '_' || c === '~') {
      let runLen = 1;
      while (i + runLen < n && s[i + runLen] === c) runLen++;
      if (c === '~' && runLen !== 2) {
        i += runLen;
        continue;
      }
      const prev = prevBoundaryState(i);
      const next = nextBoundaryState(i + runLen);
      let canOpen = false;
      let canClose = false;

      if (c === '*') {
        canOpen = !next.ws && (!next.punct || prev.ws || prev.punct || prev.cjk);
        canClose = !prev.ws && (!prev.punct || next.ws || next.punct || next.cjk);
        // Guard wildcard globs like `*.js、*.ts`
        if (runLen === 1 && prev.punct && s[i + runLen] === '.' && /[A-Za-z0-9]/.test(s[i + runLen + 1] || '')) {
          canClose = false;
        } else if (runLen === 2 && prev.punct && !/[)）\]】}」』"”'’%‰]/.test(prev.char) && s[i + runLen] === '/' && s[i + runLen + 1] === '*') {
          canClose = false;
        }
      } else if (c === '_') {
        const leftFlanking = !next.ws && (!next.punct || prev.ws || prev.punct);
        const rightFlanking = !prev.ws && (!prev.punct || next.ws || next.punct);
        canOpen = leftFlanking && (!rightFlanking || prev.punct);
        canClose = rightFlanking && (!leftFlanking || next.punct);
      } else {
        // `~~` strikethrough
        canOpen = !next.ws && (!next.punct || prev.ws || prev.punct || prev.cjk);
        canClose = !prev.ws && (!prev.punct || next.ws || next.punct || next.cjk);
      }

      if (canOpen || canClose) {
        pushToken({
          type: 'delim',
          char: c,
          len: runLen,
          origLen: runLen,
          canOpen,
          canClose,
        }, i);
        i = textStart = i + runLen;
        continue;
      }
      i += runLen;
      continue;
    }

    i++;
  }

  flushText(n);
  if (buf) tokens.push({ type: 'text', text: buf });

  // Pass 2: strict O(N) doubly-linked delimiter stack resolution (CommonMark cmark algorithm + `openersBottom`).
  const tokHead = { tok: null, prev: null, next: null };
  const tokTail = { tok: null, prev: tokHead, next: null };
  tokHead.next = tokTail;
  const delimHead = { tok: null, prevDelim: null, nextDelim: null, order: -1 };
  const delimTail = { tok: null, prevDelim: delimHead, nextDelim: null, order: Infinity };
  delimHead.nextDelim = delimTail;

  let delimOrder = 0;
  for (let idx = 0; idx < tokens.length; idx++) {
    const tok = tokens[idx];
    const node = { tok, prev: tokTail.prev, next: tokTail, prevDelim: null, nextDelim: null, order: -1 };
    tokTail.prev.next = node;
    tokTail.prev = node;
    if (tok.type === 'delim') {
      node.order = delimOrder++;
      node.prevDelim = delimTail.prevDelim;
      node.nextDelim = delimTail;
      delimTail.prevDelim.nextDelim = node;
      delimTail.prevDelim = node;
    }
  }
  if (delimOrder === 0) return coalesceTextNodes(tokens);

  const unlinkDelim = (d) => {
    if (!d.prevDelim || !d.nextDelim) return;
    d.prevDelim.nextDelim = d.nextDelim;
    d.nextDelim.prevDelim = d.prevDelim;
    d.prevDelim = null;
    d.nextDelim = null;
  };
  const unlinkTok = (t) => {
    if (!t.prev || !t.next) return;
    t.prev.next = t.next;
    t.next.prev = t.prev;
    t.prev = null;
    t.next = null;
  };

  const openersBottom = new Map(); // key `${char}:${origLen%3}:${canOpen?1:0}` -> min order
  let closer = delimHead.nextDelim;
  while (closer !== delimTail) {
    const cTok = closer.tok;
    if (!cTok || cTok.type !== 'delim' || !cTok.canClose || cTok.len <= 0) {
      closer = closer.nextDelim;
      continue;
    }
    const bottomKey = `${cTok.char}:${cTok.origLen % 3}:${cTok.canOpen ? 1 : 0}`;
    const bottom = openersBottom.get(bottomKey) ?? -1;

    let found = null;
    for (let cand = closer.prevDelim; cand !== delimHead && cand.order > bottom; cand = cand.prevDelim) {
      const oTok = cand.tok;
      if (!oTok || oTok.type !== 'delim' || !oTok.canOpen || oTok.len <= 0 || oTok.char !== cTok.char) {
        continue;
      }
      if (cTok.char !== '~') {
        const oddMatch = (oTok.canClose || cTok.canOpen)
          && cTok.origLen % 3 !== 0
          && (oTok.origLen + cTok.origLen) % 3 === 0;
        if (oddMatch) continue;
      }
      found = cand;
      break;
    }

    if (!found) {
      openersBottom.set(bottomKey, closer.order - 1);
      const nextCloser = closer.nextDelim;
      if (!cTok.canOpen) {
        closer.tok = { type: 'text', text: cTok.char.repeat(cTok.len) };
        unlinkDelim(closer);
      }
      closer = nextCloser;
      continue;
    }

    const opener = found;
    const oTok = opener.tok;
    const use = cTok.char === '~' ? 2 : (oTok.len >= 2 && cTok.len >= 2 ? 2 : 1);
    const nodeType = cTok.char === '~' ? 'del' : (use === 2 ? 'strong' : 'em');

    const innerSlice = [];
    for (let cur = opener.next; cur !== closer; cur = cur.next) {
      const item = cur.tok;
      if (item.type === 'delim') {
        if (item.len > 0) innerSlice.push({ type: 'text', text: item.char.repeat(item.len) });
      } else {
        innerSlice.push(item);
      }
    }
    // Unlink all interior token nodes and deactivate all interior delimiters in O(1).
    opener.next = closer;
    closer.prev = opener;
    opener.nextDelim = closer;
    closer.prevDelim = opener;

    oTok.len -= use;
    cTok.len -= use;
    const wrapped = { type: nodeType, children: coalesceTextNodes(innerSlice) };

    if (oTok.len === 0) {
      opener.tok = wrapped;
      unlinkDelim(opener);
    } else {
      const wrappedNode = { tok: wrapped, prev: opener, next: closer, prevDelim: null, nextDelim: null, order: -1 };
      opener.next = wrappedNode;
      closer.prev = wrappedNode;
    }

    if (cTok.len === 0) {
      const nextCloser = closer.nextDelim;
      unlinkDelim(closer);
      unlinkTok(closer);
      closer = nextCloser;
    }
  }

  const finalNodes = [];
  for (let cur = tokHead.next; cur !== tokTail; cur = cur.next) {
    const item = cur.tok;
    if (!item) continue;
    if (item.type === 'delim') {
      if (item.len > 0) finalNodes.push({ type: 'text', text: item.char.repeat(item.len) });
    } else {
      finalNodes.push(item);
    }
  }
  return coalesceTextNodes(finalNodes);
}

// ---------- Plain-text Markdown & LaTeX excerpt helper ----------

function flattenInlineForExcerpt(nodes) {
  let out = '';
  for (let i = 0; i < nodes.length; i++) {
    const n = nodes[i];
    if (!n) continue;
    if (n.type === 'br') out += ' ';
    else if (n.type === 'text' || n.type === 'code' || n.type === 'math') out += n.text || '';
    else if (n.type === 'image') out += n.alt || '';
    else if (Array.isArray(n.children)) out += flattenInlineForExcerpt(n.children);
  }
  return out;
}

// Pure zero-DOM Markdown & LaTeX stripper for navigation, rail, delegation,
// and conclusion previews (preserves currency `$50`, `snake_case`, and code).
export function plainMarkdownExcerpt(raw, max = 220) {
  const s = String(raw || '').replace(/<!--[\s\S]*?-->/g, ' ');
  if (!s) return '';
  const lines = (s.includes('\r') ? s.replace(/\r\n?/g, '\n') : s).split('\n');
  const cleanedLines = [];
  let openFence = null;

  for (let i = 0; i < lines.length; i++) {
    let ln = lines[i];
    if (openFence) {
      if (closesFence(openFence, ln)) {
        openFence = null;
      } else if (ln.trim()) {
        cleanedLines.push(ln.trim());
      }
      continue;
    }
    const f = parseFenceRun(ln);
    if (f) {
      openFence = f;
      continue;
    }
    let cur = ln.trim();
    if (!cur) continue;
    if (cur === '$$' || cur === '\\[' || cur === '\\]') continue;
    if (RULE.test(cur) || parseTableDivider(cur) > 0) continue;
    cur = cur.replace(/^(?:>[ \t]?)+/, '');
    if (CALLOUT_TAG_RE.test(cur.trim())) continue;
    cur = cur
      .replace(/^#{1,6}[ \t]+/, '').replace(/[ \t]+#+[ \t]*$/, '')
      .replace(/^(?:[-*+][ \t]+(?:\[[ xX]\][ \t]+)?|\d{1,9}[.)][ \t]+)/, '');
    if (!cur.trim()) continue;
    if (cur.includes('|') && hasUnescapedTablePipe(cur)) {
      cur = splitTableRow(cur).map((cell) => flattenInlineForExcerpt(parseInline(cell, { images: true }))).join(' ');
    } else {
      cur = flattenInlineForExcerpt(parseInline(cur, { images: true }));
    }
    if (cur.trim()) cleanedLines.push(cur.trim());
  }

  const collapsed = cleanedLines.join(' ').replace(/\s+/g, ' ').trim();
  if (!collapsed || !Number.isFinite(max)) return collapsed;
  const cps = Array.from(collapsed);
  if (cps.length <= max) return collapsed;
  return cps.slice(0, Math.max(1, max)).join('').trimEnd() + '…';
}

// ---------- file previews: frontmatter and heading anchors ----------

const FRONTMATTER = /^(---|\+\+\+)[ \t]*\r?\n([\s\S]*?)\r?\n\1[ \t]*(?:\r?\n|$)/;

export function extractFrontmatter(text) {
  const raw = String(text || '');
  const m = FRONTMATTER.exec(raw);
  if (!m) return { data: null, body: raw };
  return { data: m[2], body: raw.slice(m[0].length) };
}

export function frontmatterRows(raw) {
  const rows = [];
  for (const line of String(raw || '').split('\n')) {
    if (!line.trim() || /^\s*#/.test(line)) continue;
    const kv = /^([^\s:#][^:]*):\s*(.*)$/.exec(line);
    if (kv) { rows.push({ key: kv[1].trim(), value: kv[2].trim() }); continue; }
    const item = /^\s*-\s+(.*)$/.exec(line);
    if (item && rows.length) rows[rows.length - 1].value += (rows[rows.length - 1].value ? '、' : '') + item[1].trim();
  }
  return rows;
}

export function headingSlug(text) {
  const plain = String(text || '').replace(/`/g, '');
  return plain.trim().toLowerCase()
    .replace(/[*_~]/g, '')
    .replace(/[^\p{L}\p{N}\s-]/gu, '')
    .replace(/\s+/g, '-')
    .replace(/-+/g, '-')
    .replace(/^-|-$/g, '');
}

export function createHeadingSlugger() {
  const used = new Map();
  return (inline) => {
    const base = headingSlug(flattenInlineForExcerpt(inline || [])) || 'section';
    const n = used.get(base) || 0;
    used.set(base, n + 1);
    return n ? `${base}-${n}` : base;
  };
}

export function extractMarkdownHeadings(text) {
  const { body } = extractFrontmatter(text);
  const blocks = parseMarkdown(body, { relativeLinks: true, images: true });
  const nextId = createHeadingSlugger();
  const headings = [];
  const walk = (list) => {
    for (const b of list || []) {
      if (!b) continue;
      if (b.type === 'heading') {
        const id = nextId(b.inline);
        const label = flattenInlineForExcerpt(b.inline || []).trim();
        if (!label) continue;
        headings.push({
          id,
          level: Math.max(1, Math.min(6, b.level || 1)),
          text: label,
          inline: b.inline,
        });
      } else if (b.type === 'quote' || b.type === 'callout') {
        walk(b.blocks);
      } else if (b.type === 'list') {
        for (const it of b.items || []) {
          if (!Array.isArray(it) && Array.isArray(it?.blocks)) walk(it.blocks);
        }
      }
    }
  };
  walk(blocks);
  return headings;
}


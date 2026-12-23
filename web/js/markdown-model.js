// Safe Markdown subset for read-only Agent text: the 「本轮回答」 layer
// (FT2-01) and the read-only session page (sessions_ux S1, which defined it;
// moved here unchanged so both share one parser). Callers build text nodes
// from these tokens and never inject HTML from a transcript.
import { codePath } from './path-tokens.js';

const FENCE = /^ {0,3}(`{3,}|~{3,})\s*([^\s`]*)/;
const HEADING = /^ {0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
const ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;
const RULE = /^ {0,3}([-*_])(\s*\1){2,}\s*$/;
const QUOTE = /^ {0,3}>\s?(.*)$/;
const TABLE_RULE = /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$/;
const ESCAPABLE = /[\\`*_[\]()#|>$\-]/;
const DEST_ESCAPABLE = /[ !"#$%&'()*+,\-./:;<=>?@[\\\]^_`{|}~]/;
const URL_BEFORE = /[\s(（:：,，]/;
const BARE_URL = /https?:\/\/[^\s<>"'`）)，。]+/y;
const TRAILING_PUNCT = /[.,;:!?]+$/;
const INLINE_TRIGGER = /[\\`*\[\$]|https?:\/\//g;
const INLINE_TRIGGER_IMG = /[\\`*\[\$]|!\[|https?:\/\//g;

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
    deadParenStart: -1,
    deadParenEnd: -1,
    deadBracketStart: -1,
    deadBracketEnd: -1,
  };
}

function findCodeSpanEnd(s, pos, len, state, limit = s.length) {
  if (pos >= state.noAnyTickFrom) return -1;
  const missAt = state.noTickFromByLen.get(len);
  if (missAt !== undefined && pos >= missAt) return -1;
  const tick = len === 1 ? '`' : '`'.repeat(len);
  const end = s.indexOf(tick, pos + len);
  if (end === -1) {
    state.noTickFromByLen.set(len, missAt === undefined ? pos : Math.min(missAt, pos));
    if (len === 1 && pos < state.noAnyTickFrom) state.noAnyTickFrom = pos;
    return -1;
  }
  if (end + len > limit) return -1;
  return end + len;
}

function scanBackslashMath(s, start, closeChar, state, limit = s.length) {
  const isBracket = closeChar === ']';
  const noFrom = isBracket ? state.noBracketFrom : state.noParenFrom;
  if (start >= noFrom) return null;
  const deadStart = isBracket ? state.deadBracketStart : state.deadParenStart;
  const deadEnd = isBracket ? state.deadBracketEnd : state.deadParenEnd;
  if (start >= deadStart && start < deadEnd) return null;

  let j = start + 2;
  let stoppedEarly = false;
  while (j < limit) {
    const ch = s[j];
    if (ch === '`') {
      stoppedEarly = true;
      break;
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
      j += 2;
      continue;
    }
    j++;
  }
  if (!stoppedEarly && limit === s.length) {
    if (isBracket) state.noBracketFrom = Math.min(state.noBracketFrom, start);
    else state.noParenFrom = Math.min(state.noParenFrom, start);
  } else if (j > start) {
    if (isBracket) { state.deadBracketStart = start; state.deadBracketEnd = j; }
    else { state.deadParenStart = start; state.deadParenEnd = j; }
  }
  return null;
}

function scanDoubleDollarMath(s, start, state, limit = s.length) {
  if (start >= state.noDoubleDollarFrom) return null;
  if (start >= state.deadDoubleStart && start < state.deadDoubleEnd) return null;
  let j = start + 2;
  let stoppedEarly = false;
  while (j < limit) {
    const ch = s[j];
    if (ch === '`') {
      stoppedEarly = true;
      break;
    }
    if (ch === '\\') { j += 2; continue; }
    if (ch === '$') {
      let r = 1;
      while (j + r < s.length && s[j + r] === '$') r++;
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
  if (!stoppedEarly && limit === s.length) {
    state.noDoubleDollarFrom = Math.min(state.noDoubleDollarFrom, start);
  } else if (j > start) {
    state.deadDoubleStart = start;
    state.deadDoubleEnd = j;
  }
  return null;
}

function hasBalancedDelims(s) {
  let p = 0;
  let b = 0;
  for (let i = 0; i < s.length; i++) {
    if (s[i] === '\\') { i++; continue; }
    const c = s[i];
    if (c === '(') p++;
    else if (c === ')') { if (--p < 0) return false; }
    else if (c === '[') b++;
    else if (c === ']') { if (--b < 0) return false; }
  }
  return p === 0 && b === 0;
}

function isCurrencyProseBody(body) {
  const m = /^\d+(?:,\d{3})*(?:\.\d+)?(.*)$/.exec(body);
  if (!m) return false;
  if (!hasBalancedDelims(body)) return true;
  const rest = m[1];
  if (!rest) return false;
  // Immediate CJK punctuation/prose or currency words after digits (e.g. "50，", "50（", "100万")
  if (/^[　-〿＀-￯一-鿿;:!?—~]/.test(rest)) return true;
  if (/^,\s*[A-Za-z(一-鿿]/.test(rest)) return true;
  if (/^[kKmMbB]\b\s+[A-Za-z一-鿿]{2,}/.test(rest)) return true;
  const wordMatch = /^\s+([A-Za-z]{2,})\b/.exec(rest);
  if (wordMatch && !MATH_UNIT_OR_OP_WORDS.has(wordMatch[1])) return true;
  return false;
}

function scanSingleDollarMath(s, start, state, limit = s.length) {
  const n = s.length;
  if (start >= state.noSingleDollarFrom) return null;
  if (start >= state.deadSingleStart && start < state.deadSingleEnd) return null;
  if (start > 0 && /[A-Za-z0-9_]/.test(s[start - 1])) return null;
  if (start + 1 >= limit || /\s/.test(s[start + 1])) return null;
  let j = start + 1;
  let braceDepth = 0;
  while (j < limit) {
    const ch = s[j];
    if (ch === '\n' || ch === '\r' || ch === '`') {
      state.deadSingleStart = start;
      state.deadSingleEnd = j;
      return null;
    }
    if (ch === '\\') { j += 2; continue; }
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
    if (limit === n) state.noSingleDollarFrom = Math.min(state.noSingleDollarFrom, start);
    else { state.deadSingleStart = start; state.deadSingleEnd = limit; }
    return null;
  }
  if (j + 1 < n && s[j + 1] === '$') return null;
  if (braceDepth !== 0 || /\s/.test(s[j - 1])) return null;
  if (j + 1 < n && /[A-Za-z0-9_{\\$]/.test(s[j + 1])) return null;
  if (s[start + 1] === '(' && j + 1 < n && s[j + 1] === '(') return null;
  const body = s.slice(start + 1, j);
  if (!body || isCurrencyProseBody(body)) return null;
  return { text: body, end: j + 1 };
}

// Returns the end index if a closed inline code or math span starts at `pos`, else -1.
function skipClosedInlineAtomicSpan(s, pos, state, limit = s.length) {
  const n = s.length;
  const c = s[pos];
  if (c === '`') {
    let len = 1;
    while (pos + len < n && s[pos + len] === '`') len++;
    return findCodeSpanEnd(s, pos, len, state, limit);
  }
  if (c === '\\' && pos + 1 < limit) {
    if (s[pos + 1] === '(') {
      const m = scanBackslashMath(s, pos, ')', state, limit);
      return m && !m.empty ? m.end : -1;
    }
    if (s[pos + 1] === '[') {
      const m = scanBackslashMath(s, pos, ']', state, limit);
      return m && !m.empty ? m.end : -1;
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
    const m = scanSingleDollarMath(s, pos, state, limit);
    return m ? m.end : -1;
  }
  return -1;
}

function hasTrailingUnescapedPipe(s) {
  if (!s.endsWith('|')) return false;
  let bs = 0;
  for (let i = s.length - 2; i >= 0 && s[i] === '\\'; i--) bs++;
  return (bs & 1) === 0;
}

function hasUnescapedTablePipe(line) {
  if (!line.includes('|')) return false;
  const state = makeInlineScanState();
  const n = line.length;
  let i = 0;
  while (i < n) {
    const c = line[i];
    if (c === '\\' && i + 1 < n) {
      if (line[i + 1] === '(' || line[i + 1] === '[') {
        const end = skipClosedInlineAtomicSpan(line, i, state);
        if (end !== -1) { i = end; continue; }
      }
      i += 2;
      continue;
    }
    if (c === '`') {
      let len = 1;
      while (i + len < n && line[i + len] === '`') len++;
      const end = skipClosedInlineAtomicSpan(line, i, state);
      i = end !== -1 ? end : i + len;
      continue;
    }
    if (c === '$') {
      let run = 1;
      while (i + run < n && line[i + run] === '$') run++;
      const end = skipClosedInlineAtomicSpan(line, i, state);
      i = end !== -1 ? end : i + run;
      continue;
    }
    if (c === '|') return true;
    i++;
  }
  return false;
}

const tableCells = (line, options) => {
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
    if (c === '\\' && i + 1 < n) {
      if (s[i + 1] === '(' || s[i + 1] === '[') {
        const end = skipClosedInlineAtomicSpan(s, i, state);
        if (end !== -1) {
          cur += s.slice(i, end);
          i = end;
          continue;
        }
      }
      if (s[i + 1] === '|') {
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
      const end = skipClosedInlineAtomicSpan(s, i, state);
      const next = end !== -1 ? end : i + len;
      cur += s.slice(i, next);
      i = next;
      continue;
    }
    if (c === '$') {
      let run = 1;
      while (i + run < n && s[i + run] === '$') run++;
      const end = skipClosedInlineAtomicSpan(s, i, state);
      const next = end !== -1 ? end : i + run;
      cur += s.slice(i, next);
      i = next;
      continue;
    }
    if (c === '|') {
      cells.push(parseInline(cur.trim(), options));
      cur = '';
      i++;
      continue;
    }
    cur += c;
    i++;
  }
  cells.push(parseInline(cur.trim(), options));
  return cells;
};

function hasInternalUnescapedCloser(s, closer) {
  const n = s.length;
  for (let i = 0; i < n; i++) {
    if (s[i] === '\\') {
      if (closer === '\\]' && i + 1 < n && s[i + 1] === ']') return true;
      i++;
      continue;
    }
    if (closer === '$$' && s[i] === '$') {
      let r = 1;
      while (i + r < n && s[i + r] === '$') r++;
      if (r === 2) return true;
      i += r - 1;
    }
  }
  return false;
}

// Returns the prefix before the closing delimiter if `rawLine` ends with an
// unescaped `$$` (exact 2-$ run, even preceding backslashes) or `\]` (odd
// preceding backslashes) with no internal unescaped closer; else null.
function matchDisplayMathCloseLine(rawLine, closer) {
  const s = String(rawLine || '').replace(/[ \t]+$/, '');
  if (!s) return null;
  if (closer === '$$') {
    let d = 0;
    while (d < s.length && s[s.length - 1 - d] === '$') d++;
    if (d !== 2) return null;
    let bs = 0;
    while (bs < s.length - 2 && s[s.length - 3 - bs] === '\\') bs++;
    if ((bs & 1) === 1) return null;
    const prefix = s.slice(0, s.length - 2);
    return hasInternalUnescapedCloser(prefix, '$$') ? null : prefix;
  }
  if (!s.endsWith(']')) return null;
  let bs = 0;
  while (bs < s.length - 1 && s[s.length - 2 - bs] === '\\') bs++;
  if ((bs & 1) === 0) return null;
  const prefix = s.slice(0, s.length - 2);
  return hasInternalUnescapedCloser(prefix, '\\]') ? null : prefix;
}

function tryParseDisplayMathBlock(lines, startLine, blockMiss) {
  const first = lines[startLine];
  let opener = '';
  let afterOpen = '';
  const mDollar = /^ {0,3}\$\$(?!\$)(.*)$/.exec(first);
  if (mDollar) {
    opener = '$$';
    afterOpen = mDollar[1];
  } else {
    const mBracket = /^ {0,3}\\\[(.*)$/.exec(first);
    if (mBracket) {
      opener = '\\[';
      afterOpen = mBracket[1];
    }
  }
  if (!opener) return null;
  const closer = opener === '$$' ? '$$' : '\\]';
  const trimmedAfter = afterOpen.trim();

  // 1. Single-line closed display math: `$$ ... $$` or `\[ ... \]` with only trailing whitespace.
  if (trimmedAfter) {
    const singlePrefix = matchDisplayMathCloseLine(afterOpen, closer);
    if (singlePrefix !== null) {
      const text = singlePrefix.trim();
      return text ? { endLine: startLine, text, closed: true } : null;
    }
  }

  // 2. Multi-line display math (`$$\n...\n$$` or `$$ first\n...\n$$`).
  const standaloneOpener = !trimmedAfter;
  if (!standaloneOpener) {
    if (blockMiss && startLine >= blockMiss[closer]) return null;
    if (hasInternalUnescapedCloser(afterOpen, closer)) return null;
  }

  let closeIdx = -1;
  let closePrefix = '';
  for (let k = startLine + 1; k < lines.length; k++) {
    const prefix = matchDisplayMathCloseLine(lines[k], closer);
    if (prefix !== null) {
      closeIdx = k;
      closePrefix = prefix;
      break;
    }
  }

  if (closeIdx !== -1) {
    const parts = [];
    if (!standaloneOpener) parts.push(afterOpen);
    for (let k = startLine + 1; k < closeIdx; k++) parts.push(lines[k]);
    if (closePrefix.trim()) parts.push(closePrefix);
    const text = parts.join('\n').trim();
    return text ? { endLine: closeIdx, text, closed: true } : null;
  }

  if (standaloneOpener) {
    return { endLine: lines.length - 1, text: lines.slice(startLine + 1).join('\n'), closed: false };
  }
  if (blockMiss) blockMiss[closer] = Math.min(blockMiss[closer], startLine);
  return null;
}

// parseMarkdown returns blocks: code {lang,text}, heading {level,inline},
// para {inline}, list {ordered,items:[inline]}, quote {blocks}, table
// {head,rows,source} (source: its original lines, FT41-01), rule. Unknown
// syntax stays text.
//
// options (file previews only; a transcript keeps the safe defaults):
//   relativeLinks: a [text](docs/a.md) destination is kept as a relative link
//                  node the file viewer resolves inside the workspace;
//   images:        ![alt](img/a.png) becomes an image node, never a link;
//   safeURL:       an optional filter for remote image/link destinations.
export function parseMarkdown(text, options = {}) {
  const raw = String(text || '');
  const norm = raw.includes('\r') ? raw.replace(/\r\n?/g, '\n') : raw;
  const reuse = Array.isArray(options?.reuse) && options.reuse.length ? options.reuse : null;
  const includeRaw = !!(options?.includeRaw || reuse);
  const innerOptions = includeRaw || options?.prevText !== undefined
    ? { relativeLinks: !!options.relativeLinks, images: !!options.images, ...(options.safeURL ? { safeURL: options.safeURL } : {}) }
    : options;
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
        let lo = 0, hi = k;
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
  const suffix = startOffset ? norm.slice(startOffset) : norm;
  const lines = suffix.split('\n');
  let lineStarts = null;
  let lineEnds = null;
  if (includeRaw) {
    lineStarts = new Array(lines.length);
    lineEnds = new Array(lines.length);
    let pos = startOffset;
    for (let li = 0; li < lines.length; li++) {
      lineStarts[li] = pos;
      pos += lines[li].length;
      lineEnds[li] = pos;
      pos += 1;
    }
  }
  let canReuseSuffix = !!reuse;
  const attachMeta = (block, startLine, endLine, sealable) => {
    block.raw = norm.slice(lineStarts[startLine], lineEnds[endLine]);
    block._startOff = lineStarts[startLine];
    block._endOff = lineEnds[endLine];
    block._sealable = sealable;
  };
  const tryReuse = (blockType, startLine, endLine, sealable) => {
    if (!canReuseSuffix) return false;
    const rawBlock = norm.slice(lineStarts[startLine], lineEnds[endLine]);
    const prev = reuse[reuseIdx];
    if (prev && prev.type === blockType && prev.raw === rawBlock) {
      blocks.push({
        type: 'reused',
        index: reuseIdx++,
        raw: rawBlock,
        blockType,
        _startOff: lineStarts[startLine],
        _endOff: lineEnds[endLine],
        _sealable: sealable,
      });
      return true;
    }
    canReuseSuffix = false;
    return false;
  };
  let para = [];
  let paraStart = 0;
  let paraEnd = 0;
  const blockMathMiss = { '$$': Infinity, '\\]': Infinity };
  const flush = () => {
    if (para.length) {
      const pendingMathOpener = /^ {0,3}(?:\$\$(?!\$)|\\\[)/.test(para[0]);
      if (!(includeRaw && !pendingMathOpener && tryReuse('para', paraStart, paraEnd, false))) {
        const block = { type: 'para', inline: parseInline(para.join('\n'), innerOptions) };
        if (includeRaw) {
          attachMeta(block, paraStart, paraEnd, false);
          if (pendingMathOpener) block._unclosedMathCandidate = true;
        }
        blocks.push(block);
      }
    }
    para = [];
  };
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    const fence = FENCE.exec(line);
    if (fence) {
      flush();
      const startLine = i;
      const mark = fence[1];
      const body = [];
      i++;
      while (i < lines.length && !lines[i].trimStart().startsWith(mark)) body.push(lines[i++]);
      const closed = i < lines.length;
      const endLine = closed ? i : lines.length - 1;
      if (includeRaw && tryReuse('code', startLine, endLine, closed)) continue;
      const block = { type: 'code', lang: fence[2] || '', text: body.join('\n') };
      if (!closed) block.unclosed = true;
      if (includeRaw) attachMeta(block, startLine, endLine, closed);
      blocks.push(block);
      continue;
    }
    if (!line.trim()) { flush(); continue; }
    const mathBlk = (line.includes('$$') || line.includes('\\[')) ? tryParseDisplayMathBlock(lines, i, blockMathMiss) : null;
    if (mathBlk) {
      flush();
      const startLine = i;
      const endLine = mathBlk.endLine;
      i = endLine;
      if (includeRaw && tryReuse('math', startLine, endLine, mathBlk.closed)) continue;
      const block = { type: 'math', text: mathBlk.text };
      if (!mathBlk.closed) block.unclosed = true;
      if (includeRaw) attachMeta(block, startLine, endLine, mathBlk.closed);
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
    if (quote) {
      flush();
      const startLine = i;
      const body = [quote[1]];
      i++;
      while (i < lines.length && (quote = QUOTE.exec(lines[i]))) { body.push(quote[1]); i++; }
      i--;
      if (includeRaw && tryReuse('quote', startLine, i, false)) continue;
      const block = { type: 'quote', blocks: parseMarkdown(body.join('\n'), innerOptions) };
      if (includeRaw) attachMeta(block, startLine, i, false);
      blocks.push(block);
      continue;
    }
    if (hasUnescapedTablePipe(line) && i + 1 < lines.length && TABLE_RULE.test(lines[i + 1]) && lines[i + 1].includes('-')) {
      flush();
      const start = i;
      i += 2;
      while (i < lines.length && lines[i].trim() && hasUnescapedTablePipe(lines[i])) i++;
      const endLine = i - 1;
      i = endLine;
      if (includeRaw && tryReuse('table', start, endLine, false)) continue;
      const head = tableCells(lines[start], innerOptions);
      const rows = [];
      for (let r = start + 2; r <= endLine; r++) rows.push(tableCells(lines[r], innerOptions));
      const block = { type: 'table', head, rows, source: lines.slice(start, endLine + 1).join('\n') };
      if (includeRaw) attachMeta(block, start, endLine, false);
      blocks.push(block);
      continue;
    }
    const item = ITEM.exec(line);
    if (item && !(para.length && /^\d/.test(item[2]))) {
      flush();
      const startLine = i;
      const ordered = /^\d/.test(item[2]);
      const items = [];
      let cur = [item[3]];
      let listMathCloser = '';
      const updateListMath = (ln) => {
        const t = ln.trim();
        if (!listMathCloser) {
          if (t === '$$') listMathCloser = '$$';
          else if (t === '\\[') listMathCloser = '\\]';
        } else if (matchDisplayMathCloseLine(t, listMathCloser) !== null) {
          listMathCloser = '';
        }
      };
      updateListMath(item[3]);
      i++;
      for (; i < lines.length; i++) {
        if (listMathCloser) {
          cur.push(lines[i].trim());
          updateListMath(lines[i]);
          continue;
        }
        const next = ITEM.exec(lines[i]);
        if (next && next[1].length <= item[1].length) {
          if (/^\d/.test(next[2]) !== ordered) break; // the other kind of list starts
          items.push(cur);
          cur = [next[3]];
          updateListMath(next[3]);
        } else if (next || (lines[i].trim() && /^\s{2,}/.test(lines[i]))) {
          cur.push(lines[i].trim()); // a nested item or a continuation line stays in this item
          updateListMath(lines[i]);
        } else break;
      }
      i--;
      items.push(cur);
      if (includeRaw && tryReuse('list', startLine, i, false)) continue;
      const block = { type: 'list', ordered, start: ordered ? parseInt(item[2], 10) : 1, items: items.map((p) => parseInline(p.join('\n'), innerOptions)) };
      if (includeRaw) attachMeta(block, startLine, i, false);
      blocks.push(block);
      continue;
    }
    if (!para.length) paraStart = i;
    paraEnd = i;
    para.push(line);
  }
  flush();
  if (includeRaw) {
    let freezeSealing = false;
    for (let j = 0; j < blocks.length; j++) {
      const b = blocks[j];
      if (b._unclosedMathCandidate) freezeSealing = true;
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
      delete b._sealable;
      delete b._unclosedMathCandidate;
    }
  }
  return blocks;
}

// safeHref accepts http(s) links only: a transcript must not be able to put a
// javascript: or file: link into the page.
export function safeHref(url) {
  try {
    const u = new URL(url);
    return u.protocol === 'http:' || u.protocol === 'https:' ? u.href : '';
  } catch { return ''; }
}

// safeCodeHttpUrl validates a pure http(s) URL inside an inline code span
// (e.g. `https://docs.example.com/page`). Rejects whitespace, control chars,
// URI-template placeholders like `{id}` / `<id>` / `https://...` / `*.host`
// so API templates and snippets stay copyable code pills without mutation.
export function safeCodeHttpUrl(text) {
  const raw = String(text || '').trim();
  if (!raw || /[\s\x00-\x1f\x7f{}<>\\"`]/.test(raw) || !/^https?:\/\//i.test(raw)) return '';
  try {
    const u = new URL(raw);
    if (u.protocol !== 'http:' && u.protocol !== 'https:') return '';
    const host = u.hostname;
    if (!host) return '';
    if (!/^\[[0-9a-f:.]+\]$/i.test(host)) {
      const trimmed = host.endsWith('.') && host.length > 1 ? host.slice(0, -1) : host;
      if (!trimmed || !/^[a-z0-9_-]+(?:\.[a-z0-9_-]+)*$/i.test(trimmed)) return '';
    }
    return u.href;
  } catch { return ''; }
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

// Read a Markdown destination without treating an escaped ')' as its end.
// Angle brackets preserve spaces; backslash escapes also preserve a space
// or punctuation in a bare destination. No HTML or URI scheme is enabled.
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
      if (s[j + 1] === '(' || s[j + 1] === '[') {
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
  if (s[i] !== ')' || !destination) return { failUntil: closeBracket };
  return { from: start, closeBracket, destination, end: i + 1 };
}

function findClosingEmphasis(s, from, doubleStar, state) {
  const n = s.length;
  let k = from;
  while (k < n) {
    const c = s[k];
    if (c === '\\') {
      if (k + 1 < n && (s[k + 1] === '(' || s[k + 1] === '[')) {
        const end = skipClosedInlineAtomicSpan(s, k, state);
        if (end !== -1) { k = end; continue; }
      }
      k += 2;
      continue;
    }
    if (c === '`') {
      let len = 1;
      while (k + len < n && s[k + len] === '`') len++;
      const end = skipClosedInlineAtomicSpan(s, k, state);
      k = end !== -1 ? end : k + len;
      continue;
    }
    if (c === '$') {
      let run = 1;
      while (k + run < n && s[k + run] === '$') run++;
      const end = skipClosedInlineAtomicSpan(s, k, state);
      k = end !== -1 ? end : k + run;
      continue;
    }
    if (c === '*') {
      if (doubleStar) {
        if (s[k + 1] === '*') return k;
      } else {
        return k;
      }
    }
    k++;
  }
  return -1;
}

// parseInline: text, code, math, strong, em, link, and (file previews only) image
// nodes. A marker without its closing half is text.
export function parseInline(text, options = {}) {
  const s = String(text || '');
  const n = s.length;
  if (!n) return [];
  const out = [];
  let buf = '';
  let textStart = 0;
  const flushText = (end) => {
    if (end > textStart) {
      const slice = textStart === 0 && end === n ? s : s.slice(textStart, end);
      buf = buf ? buf + slice : slice;
    }
    textStart = end;
  };
  const push = (node, at) => {
    flushText(at);
    if (buf) { out.push({ type: 'text', text: buf }); buf = ''; }
    out.push(node);
  };
  const trigger = options.images ? INLINE_TRIGGER_IMG : INLINE_TRIGGER;
  const scanState = makeInlineScanState();
  let noDoubleStar = false;
  let noSingleStar = false;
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
    return linkSpan = m;
  };
  let i = 0;
  while (i < n) {
    trigger.lastIndex = i;
    const hit = trigger.exec(s);
    if (!hit) break;
    i = hit.index;
    const c = s[i];
    if (c === '\\') {
      if (i + 1 < n && (s[i + 1] === '(' || s[i + 1] === '[')) {
        const isDisplay = s[i + 1] === '[';
        const m = scanBackslashMath(s, i, isDisplay ? ']' : ')', scanState);
        if (m) {
          if (!m.empty) {
            push({ type: 'math', text: m.text, display: m.display }, i);
            i = textStart = m.end;
          } else {
            i = m.end;
          }
          continue;
        }
      }
      if (i + 1 < n && ESCAPABLE.test(s[i + 1])) {
        flushText(i);
        buf += s[i + 1];
        i += 2;
        textStart = i;
        continue;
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
            push({ type: 'math', text: m.text, display: true }, i);
            i = textStart = m.end;
          } else {
            i = m.end;
          }
          continue;
        }
        i += 2;
        continue;
      }
      const m = scanSingleDollarMath(s, i, scanState);
      if (m) {
        push({ type: 'math', text: m.text, display: false }, i);
        i = textStart = m.end;
        continue;
      }
      i++;
      continue;
    }
    if (c === '`') {
      let len = 1;
      while (i + len < n && s[i + len] === '`') len++;
      const end = findCodeSpanEnd(s, i, len, scanState);
      if (end !== -1) {
        push({ type: 'code', text: s.slice(i + len, end - len).replace(/^ (.*) $/, '$1') }, i);
        i = textStart = end;
        continue;
      }
      i += len;
      continue;
    }
    if (c === '!' && i + 1 < n && s[i + 1] === '[' && options.images) {
      const pos = i + 1;
      if (pos >= rejectedImgClose) {
        const m = getLinkSpan(pos);
        if (m) {
          const src = relativeDest(m.destination);
          if (src) {
            push({ type: 'image', alt: s.slice(pos + 1, m.closeBracket), src }, i);
            i = textStart = m.end;
            continue;
          }
          if (m.closeBracket > rejectedImgClose) rejectedImgClose = m.closeBracket;
        }
      }
      i++;
      continue;
    }
    if (c === '*') {
      if (s[i + 1] === '*') {
        if (!noDoubleStar) {
          const end = findClosingEmphasis(s, i + 2, true, scanState);
          if (end > i + 2) {
            push({ type: 'strong', children: parseInline(s.slice(i + 2, end), options) }, i);
            i = textStart = end + 2;
            continue;
          }
          if (end === -1) noDoubleStar = true;
        }
      } else if (!noSingleStar && i + 1 < n && s[i + 1] !== ' ') {
        const end = findClosingEmphasis(s, i + 1, false, scanState);
        if (end === -1) {
          noSingleStar = true;
        } else if (end > i + 1 && s[end - 1] !== ' ') {
          push({ type: 'em', children: parseInline(s.slice(i + 1, end), options) }, i);
          i = textStart = end + 1;
          continue;
        }
      }
      i++;
      continue;
    }
    if (c === '[') {
      if (i >= rejectedLinkClose) {
        const m = getLinkSpan(i);
        if (m && m.closeBracket > i + 1) {
          const href = safeHref(m.destination);
          const relative = href ? '' : (options.relativeLinks ? relativeDest(m.destination) : '');
          if (href || relative) {
            push({ type: 'link', href: href || relative, relative: !!relative, children: parseInline(s.slice(i + 1, m.closeBracket), options) }, i);
            i = textStart = m.end;
            continue;
          }
          if (m.closeBracket > rejectedLinkClose) rejectedLinkClose = m.closeBracket;
        }
      }
      i++;
      continue;
    }
    if (c === 'h' && (i === 0 || URL_BEFORE.test(s[i - 1]))) {
      BARE_URL.lastIndex = i;
      const m = BARE_URL.exec(s);
      if (m) {
        const raw = m[0].replace(TRAILING_PUNCT, '');
        const href = safeHref(raw);
        if (href) {
          push({ type: 'link', href, children: [{ type: 'text', text: raw }] }, i);
          i = textStart = i + raw.length;
          continue;
        }
      }
    }
    i++;
  }
  flushText(n);
  if (buf) out.push({ type: 'text', text: buf });
  return out;
}

// ---------- file previews: frontmatter and heading anchors ----------

const FRONTMATTER = /^(---|\+\+\+)[ \t]*\r?\n([\s\S]*?)\r?\n\1[ \t]*(?:\r?\n|$)/;

// extractFrontmatter splits a document's leading YAML/TOML frontmatter from
// its body. No frontmatter returns data:null and the text unchanged.
export function extractFrontmatter(text) {
  const raw = String(text || '');
  const m = FRONTMATTER.exec(raw);
  if (!m) return { data: null, body: raw };
  return { data: m[2], body: raw.slice(m[0].length) };
}

// frontmatterRows reads the simple key: value (and "- item") shape a document
// header uses; anything else is ignored rather than shown as body text.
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

// headingSlug is the link target of a heading: lowercase words, spaces as
// dashes, punctuation dropped, Unicode letters kept (AGENTS.md → agentsmd).
export function headingSlug(text) {
  const plain = String(text || '').replace(/`/g, '');
  return plain.trim().toLowerCase()
    .replace(/[*_~]/g, '')
    .replace(/[^\p{L}\p{N}\s-]/gu, '')
    .replace(/\s+/g, '-')
    .replace(/-+/g, '-')
    .replace(/^-|-$/g, '');
}

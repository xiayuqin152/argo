// Ordinary tokens use the same ranges as xterm links. Explicit Markdown
// destinations and quoted paths retain spaces.
const SEG_CHAR = '(?:[A-Za-z0-9_@+\\-.]|(?![A-Za-z0-9])(?<!\\.[A-Za-z][A-Za-z0-9]{0,7})[\\p{L}\\p{M}\\p{N}])';
const LINE_ANCHOR_SRC = '(?::(\\d{1,7})(?::(\\d{1,5}))?(?:[-–](\\d{1,7}))?|#[Ll](\\d{1,7})(?:[Cc](\\d{1,5}))?(?:[-–][Ll]?(\\d{1,7})(?:[Cc]\\d{1,5})?)?)';
const TOKEN = new RegExp(`(?:~|\\.{1,2})?\\/?${SEG_CHAR}+(?:\\/${SEG_CHAR}+)*${LINE_ANCHOR_SRC}?`, 'gu');
const LINE_ANCHOR_END = new RegExp(`^(.*?)${LINE_ANCHOR_SRC}?$`);
const URI = /\b[a-z][\w+.-]*:(?!\d)[^\s"'`<>]+|\/\/[^\s"'`<>]+/gi;
const CONSTRUCT = /!?\[[^\[\]\r\n]*\]\([ \t]*(?:<([^><\r\n]+)>|([^\s()<>\r\n]+))(?:[ \t]+"[^"\r\n]*")?[ \t]*\)|"([^"\r\n]+)"|`([^`\r\n]+)`|(?<![\p{sc=Latin}\p{N}])'([^'\r\n]+)'(?![\p{sc=Latin}\p{N}])/gu;
const NON_ASCII_PREFIX_SPLIT_RE = /^([^\x00-\x7f]+)((?:\.{1,2}\/|~\/|\.[A-Za-z0-9_]|[A-Za-z0-9]).*)$/;

// pathOf splits "path[:line[:col][-endLine] | #Lline[Ccol][-LendLine]]" and
// applies the file-like rules; null when the value is a URI, a bare dot/tilde,
// an inverted range, or a word without an extension.
function pathOf(value) {
  if (/^[a-z][\w+.-]*:(?!\d)/i.test(value) || value.startsWith('//') || /[\x00-\x1f]/.test(value)) return null;
  const m = LINE_ANCHOR_END.exec(value);
  if (!m) return null;
  const path = m[1];
  const base = path.split('/').pop();
  if (!path || /^[.~]+\/?$/.test(path) || !/\p{L}/u.test(base)) return null;
  if (!path.includes('/') && !/[^\s./]\.[\p{L}][\p{L}\p{N}_]{0,9}$/u.test(base)) return null;

  const hasColonAnchor = m[2] !== undefined;
  const hasHashAnchor = m[5] !== undefined;
  const line = hasColonAnchor ? Number(m[2]) : hasHashAnchor ? Number(m[5]) : 0;
  const col = hasColonAnchor ? (m[3] !== undefined ? Number(m[3]) : 0) : (m[6] !== undefined ? Number(m[6]) : 0);
  const colonHasCol = hasColonAnchor && m[3] !== undefined;
  const hasEnd = m[4] !== undefined || m[7] !== undefined;
  const endVal = m[4] !== undefined ? Number(m[4]) : m[7] !== undefined ? Number(m[7]) : 0;

  if ((hasColonAnchor || hasHashAnchor) && !(line > 0)) return null;
  let endLine = line;
  if (hasEnd) {
    if (colonHasCol) {
      if (endVal >= line) endLine = endVal;
      else if (endVal >= col) endLine = line;
      else return null;
    } else if (endVal >= line) {
      endLine = endVal;
    } else {
      return null;
    }
  }

  return { path, line, col, endLine };
}

export function findPathTokens(text) {
  const uris = [];
  for (const m of text.matchAll(URI)) uris.push(m.index, m.index + m[0].length);
  const constructs = [];
  const out = [];
  let ui = 0, ci = 0;
  const overlapsURI = (start, end) => {
    while (ui < uris.length && uris[ui + 1] <= start) ui += 2;
    return ui < uris.length && uris[ui] < end;
  };
  const overlapsConstruct = (start, end) => {
    while (ci < constructs.length && constructs[ci + 1] <= start) ci += 2;
    return ci < constructs.length && constructs[ci] < end;
  };
  const add = (raw, start, end, markdown = false, rawEnd = end, checkConstructs = false) => {
    if (overlapsURI(start, end) || (checkConstructs && overlapsConstruct(start, end))) return;
    let value = raw;
    if (markdown) { try { value = decodeURIComponent(raw); } catch { return; } }
    const p = pathOf(value);
    if (p) {
      const tok = { text: raw, start, end, rawEnd, path: p.path, line: p.line, col: p.col };
      if (p.endLine > p.line) tok.endLine = p.endLine;
      out.push(tok);
    }
  };
  // Mask the whole construct after visiting its target. Labels and URL
  // fragments must never become additional file operations.
  for (const m of text.matchAll(CONSTRUCT)) {
    const quoted = m[3] || m[4] || m[5];
    const raw = m[1] || m[2] || quoted;
    const start = m.index + (quoted ? 1 : m[0].indexOf(raw, m[0].indexOf('](') + 2));
    add(raw, start, start + raw.length, !quoted, start + raw.length, false);
    constructs.push(m.index, m.index + m[0].length);
  }
  ui = 0;
  for (const m of text.matchAll(TOKEN)) {
    if (m.index > 0 && m[0].charCodeAt(0) <= 0x7f && /[\p{sc=Latin}\p{N}_@~/%]/u.test(text[m.index - 1])) continue;
    const raw = m[0].replace(/[.,;:)。，、；：！？）】》」』]+$/u, '');
    if (!raw) continue;
    const rawEnd = m.index + m[0].length;
    // Keep the match boundary for bounded collectors; display/path fields
    // still use the token after trailing punctuation has been trimmed.
    if (raw.charCodeAt(0) > 0x7f) {
      const split = NON_ASCII_PREFIX_SPLIT_RE.exec(raw);
      if (split && pathOf(split[2])) {
        const innerStart = m.index + split[1].length;
        const innerRaw = split[2];
        add(innerRaw, innerStart, innerStart + innerRaw.length, false, rawEnd, true);
        continue;
      }
    }
    add(raw, m.index, m.index + raw.length, false, rawEnd, true);
  }
  return out.sort((a, b) => a.start - b.start);
}

// codePath reads an inline code span that is, as a whole, a path with an
// optional line or line range ("a/b.go:57-67" → line 57, endLine 67), by
// the rules of a quoted token above; null for anything else (FT85-01).
export function codePath(text) {
  const p = pathOf(String(text));
  if (!p) return null;
  return { path: p.path, line: p.line, col: p.col, endLine: p.endLine || p.line };
}

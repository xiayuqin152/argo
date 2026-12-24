import { findPathTokens, resolveTermPath } from './linkage.js';
import { clientFor } from './host-client.js';
import { mention, safeForTerminal } from './drop-format.js';
import { skillFilePath } from './skills-model.js';

export const isImage = (path) => /\.(png|jpe?g|gif|webp|svg)$/i.test(path || '');
export function imagePathTokens(text) {
  const out = [], blocked = [];
  for (const m of text.matchAll(/\b[a-z][\w+.-]*:\/\/[^\s"'`]+|\b(?:data|javascript):[^\s"'`]+|\/\/[^\s"'`]+/gi)) blocked.push([m.index, m.index + m[0].length]);
  const add = (raw, start, end) => {
    if (blocked.some(([a, b]) => start < b && end > a) || out.some((t) => start < t.end && end > t.start)) return;
    const m = /^(.*?)(?::(\d+))?(?::(\d+))?$/.exec(raw);
    if (!/[*?]/.test(m[1]) && isImage(m[1])) out.push({ text: raw, path: m[1], start, end, line: +(m[2] || 0), col: +(m[3] || 0) });
  };
  for (const m of text.matchAll(/["'`]([^"'`\r\n]+\.(?:png|jpe?g|gif|webp|svg))["'`]/gi)) {
    const raw = m[1];
    if (raw.startsWith('@') && raw.length > 1) add(raw.slice(1), m.index + 2, m.index + 1 + raw.length);
    else add(raw, m.index + 1, m.index + 1 + raw.length);
  }
  for (const m of text.matchAll(/[~\/.@\p{L}\p{N}_+%-]+\.(?:png|jpe?g|gif|webp|svg)(?::\d+(?::\d+)?)?(?![\p{L}\p{N}_.])/giu)) {
    const raw = m[0];
    if (raw.startsWith('@') && raw.length > 1) add(raw.slice(1), m.index + 1, m.index + raw.length);
    else add(raw, m.index, m.index + raw.length);
  }
  return out.sort((a, b) => a.start - b.start);
}
export function previewKind(path) {
  if (isImage(path)) return 'image';
  if (/\.(md|markdown|mdx)$/i.test(path)) return 'markdown';
  if (/\.ipynb$/i.test(path)) return 'notebook';
  if (/\.(mmd|mermaid)$/i.test(path)) return 'mermaid';
  if (/\.(pdf|html?)$/i.test(path)) return 'browser';
  if (/\.(docx?|xlsx?|pptx?)$/i.test(path)) return 'office';
  // FT3-04: tables and logs read by range; a rotated log keeps its number.
  if (/\.(csv|tsv|txt|json|jsonl|ndjson)$|\.log(?:\.\d+)?$/i.test(path)) return 'data';
  return null;
}
// A local path link previews whatever the viewer can show here (FT3-01).
// Office needs the Mac client's Quick Look. HTML too stays with the editor in
// plain Web: its frame of /api/artifact is refused (X-Frame-Options DENY).
export function previewsPath(path, native) {
  const kind = previewKind(path);
  return !!kind && (!!native || kind !== 'office' && !/\.html?$/i.test(path));
}
// route: true /api/image, false /api/artifact, 'download' /api/download
// (any regular file, read by range for data previews and code peeks).
export function fileURL({ ws, path, terminal, hostID, session, engine, source, skill }, route = true, { leaf = false } = {}) {
  const q = new URLSearchParams({ ws, path });
  if (terminal) q.set('terminal', terminal);
  const client = clientFor(hostID);
  const pathURL = skill ? skillFilePath(skill) : session && route === 'download' ? `/api/sessions/${encodeURIComponent(session)}/log?${new URLSearchParams({ engine: engine || '', ...(source ? { source } : {}) })}` : `/api/${route === 'download' ? 'download' : route ? 'image' : 'artifact'}?${q}`;
  return leaf ? client.leafPath(pathURL) : client.path(pathURL);
}

// Markdown destinations retain spaces and Unicode and URI-decode once. Quoted
// and plain terminal-style tokens are literal filesystem names, including `%`.
export function referencedFiles(text, cwd, home) {
  const paths = new Set();
  const add = (raw, uriEncoded = false) => {
    if (!raw || /^[a-z][\w+.-]*:/i.test(raw) || raw.startsWith('//') || /[\x00-\x1f]/.test(raw)) return;
    let p = raw;
    if (uriEncoded) { try { p = decodeURIComponent(raw); } catch { return; } }
    if (/^[a-z][\w+.-]*:/i.test(p) || p.startsWith('//') || /[\x00-\x1f]/.test(p)) return;
    if (!previewKind(p)) return;
    if (!p.startsWith('/') && !cwd && !p.startsWith('~/')) return;
    const abs = resolveTermPath(p, cwd || '', home);
    if (abs) paths.add(abs);
  };
  const rest = String(text || '').replace(/!?\[[^\]]*\]\(\s*(?:<([^>]+)>|([^\s)]+))(?:\s+"[^"]*")?\s*\)|["'`]([^"'`\n]+)["'`]/g,
    (all, angle, dest, quote) => { add(angle || dest || quote, angle !== undefined || dest !== undefined); return ' '.repeat(all.length); });
  const images = imagePathTokens(rest);
  for (const t of images) add(t.path);
  for (const t of findPathTokens(rest)) if (rest[t.start - 1] !== '/' && !images.some((i) => t.start < i.end && t.end > i.start)) add(t.path);
  return [...paths];
}
export function inlineURL(image) {
  if (!image || !/^image\/(png|jpeg|gif|webp)$/.test(image.type) || typeof image.data !== 'string' || image.data.length > 4 * Math.ceil(20 * 1024 * 1024 / 3) || !/^[A-Za-z0-9+/]+={0,2}$/.test(image.data)) return null;
  return `data:${image.type};base64,${image.data}`;
}
export const zoomTo = (zoom) => Math.max(0.1, Math.min(8, zoom));

const CHAT_IMAGE_PREFIXES = ['请用 Read查看图片：', '请用图片查看工具查看图片：'];
const ATTACHED_IMAGES_RE = /<attached_images>([\s\S]*?)<\/attached_images>/gi;
const MARKDOWN_DEST_RE = /!?\[(?:\\.|[^\]\\])*\]\(\s*(?:<([^>\r\n]+)>|((?:[^\s()\r\n]|\([^\s()\r\n]*\))+))(?:\s+"[^"\r\n]*")?\s*\)/g;
const URI_SCHEME_RE = /^[a-z][\w+.-]*:/i;

function resolveChatImagePath(raw, cwd = '', home = '', { decodeURI = false } = {}) {
  if (typeof raw !== 'string') return null;
  let p = raw.trim();
  if (!p || p.startsWith('//') || /[\x00-\x1f\x7f�*?]/.test(p)) return null;
  if (URI_SCHEME_RE.test(p)) {
    if (!/^file:/i.test(p)) return null;
    let u;
    try { u = new URL(p); } catch { return null; }
    if (u.protocol !== 'file:' || u.username || u.password || u.search || u.hash) return null;
    if (u.hostname && u.hostname.toLowerCase() !== 'localhost') return null;
    if (!u.pathname.startsWith('/') || u.pathname.startsWith('//')) return null;
    try { p = decodeURIComponent(u.pathname); } catch { return null; }
    if (!p || p.startsWith('//') || /[\x00-\x1f\x7f�*?]/.test(p) || URI_SCHEME_RE.test(p)) return null;
  } else if (decodeURI) {
    if (/[?#]/.test(p)) return null;
    try { p = decodeURIComponent(p); } catch { return null; }
    if (!p || p.startsWith('//') || /[\x00-\x1f\x7f�*?]/.test(p) || URI_SCHEME_RE.test(p)) return null;
  }
  if (!isImage(p)) return null;
  if (!p.startsWith('/') && !p.startsWith('~/') && (!cwd || !cwd.startsWith('/'))) return null;
  return resolveTermPath(p, cwd || '', home || '');
}

function maskInlineBackticks(raw) {
  if (!raw.includes('`')) return raw;
  let out = '';
  let pos = 0;
  const unmatched = new Set();
  while (pos < raw.length) {
    const start = raw.indexOf('`', pos);
    if (start < 0) { out += raw.slice(pos); break; }
    let tickEnd = start;
    while (tickEnd < raw.length && raw[tickEnd] === '`') tickEnd++;
    const ticks = tickEnd - start;
    let closeEnd = -1;
    if (!unmatched.has(ticks)) {
      let search = tickEnd;
      while (search < raw.length) {
        const next = raw.indexOf('`', search);
        if (next < 0) break;
        let runEnd = next;
        while (runEnd < raw.length && raw[runEnd] === '`') runEnd++;
        if (runEnd - next === ticks) { closeEnd = runEnd; break; }
        search = runEnd;
      }
      if (closeEnd < 0) unmatched.add(ticks);
    }
    if (closeEnd > 0) {
      out += raw.slice(pos, start) + ' '.repeat(closeEnd - start);
      pos = closeEnd;
    } else {
      out += raw.slice(pos, tickEnd);
      pos = tickEnd;
    }
  }
  return out;
}

function maskMarkdownCode(text) {
  const lines = text.split('\n');
  let fenceChar = '';
  let fenceLen = 0;
  for (let i = 0; i < lines.length; i++) {
    const raw = lines[i];
    const stripped = raw.replace(/\r$/, '');
    if (fenceChar) {
      const closeMatch = /^[ \t]*(`{3,}|~{3,})[ \t]*$/.exec(stripped);
      if (closeMatch && closeMatch[1][0] === fenceChar && closeMatch[1].length >= fenceLen) {
        fenceChar = '';
        fenceLen = 0;
      }
      lines[i] = ' '.repeat(raw.length);
      continue;
    }
    const openMatch = /^[ \t]*(`{3,}|~{3,})(.*)$/.exec(stripped);
    if (openMatch) {
      const ch = openMatch[1][0];
      const rest = openMatch[2];
      if (ch === '~' || !rest.includes('`')) {
        fenceChar = ch;
        fenceLen = openMatch[1].length;
        lines[i] = ' '.repeat(raw.length);
        continue;
      }
    }
    lines[i] = maskInlineBackticks(raw);
  }
  return lines.join('\n');
}

const PASTED_OPEN_PREFIX = '<pasted_content';
const PASTED_CLOSE_PREFIX = '</pasted_content';
const NATIVE_IMAGE_FAST_RE = /<\/?image(?:\b|(?=>))|\[Image #\d+\]/i;
const CODEX_IMAGE_TAG_RE = /<image(?:\s[^>]*)?>|<\/image>/gi;
const STANDALONE_IMAGE_PLACEHOLDER_LINE_RE = /^(?:\[Image #\d+\][ \t]*)+$/i;
const LEADING_IMAGE_PLACEHOLDER_PREFIX_RE = /^((?:\[Image #\d+\][ \t]+)+)([\s\S]+)$/i;
const IMAGE_PLACEHOLDER_TOKEN_RE = /\[Image #\d+\]/i;
const IMAGE_PROSE_CONT_RE = /^(?:和|与|跟|及|或|对比|相比|比较|vs\b|and\b|or\b|[,，、:：])/i;

function isAsciiSpace(ch) {
  return ch === ' ' || ch === '\t' || ch === '\r' || ch === '\n' || ch === '\f' || ch === '\v';
}

function parseFenceOpenAt(text, lineStart) {
  let p = lineStart;
  for (let spaces = 0; spaces < 3 && p < text.length && text[p] === ' '; spaces++) p++;
  if (p >= text.length) return null;
  const ch = text[p];
  if (ch !== '`' && ch !== '~') return null;
  let q = p;
  while (q < text.length && text[q] === ch) q++;
  const length = q - p;
  if (length < 3) return null;
  const nl = text.indexOf('\n', q);
  const lineEnd = nl < 0 ? text.length : nl + 1;
  if (ch === '`') {
    const infoEnd = nl < 0 ? lineEnd : nl;
    const bt = text.indexOf('`', q);
    if (bt >= 0 && bt < infoEnd) return null;
  }
  return { ch, length, lineEnd };
}

function isFenceCloseAt(text, lineStart, ch, minLen) {
  let p = lineStart;
  for (let spaces = 0; spaces < 3 && p < text.length && text[p] === ' '; spaces++) p++;
  let q = p;
  while (q < text.length && text[q] === ch) q++;
  if (q - p < minLen) return -1;
  const nl = text.indexOf('\n', q);
  const end = nl < 0 ? text.length : nl;
  const lineEnd = nl < 0 ? text.length : nl + 1;
  for (let k = q; k < end; k++) {
    const c = text[k];
    if (c !== ' ' && c !== '\t' && c !== '\r') return -1;
  }
  return lineEnd;
}

function matchInlineCodeSpanAt(text, pos, unmatched) {
  let q = pos;
  while (q < text.length && text[q] === '`') q++;
  const n = q - pos;
  if (pos >= (unmatched.get(n) ?? Infinity)) return q;
  for (let j = q; j < text.length;) {
    const next = text.indexOf('`', j);
    if (next < 0) break;
    let k = next;
    while (k < text.length && text[k] === '`') k++;
    if (k - next === n) return k;
    j = k;
  }
  unmatched.set(n, Math.min(unmatched.get(n) ?? Infinity, pos));
  return q;
}

function parsePastedOpenTagAt(text, pos) {
  const after = pos + PASTED_OPEN_PREFIX.length;
  if (after >= text.length) return null;
  if (text[after] === '>') return { attrs: '', tagEnd: after + 1 };
  if (!isAsciiSpace(text[after])) return null;
  for (let k = after; k < text.length; k++) {
    const c = text[k];
    if (c === '<' || c === '\n' || c === '\r') return null;
    if (c === '>') return { attrs: text.slice(after, k), tagEnd: k + 1 };
  }
  return null;
}

function indexPastedCloseMaxPos(text) {
  const maxPos = new Map();
  let pos = text.indexOf(PASTED_CLOSE_PREFIX);
  while (pos >= 0) {
    const gt = text.indexOf('>', pos + PASTED_CLOSE_PREFIX.length);
    if (gt < 0) break;
    let valid = true;
    for (let k = pos + PASTED_CLOSE_PREFIX.length; k < gt; k++) {
      const c = text[k];
      if (c === '<' || c === '\n' || c === '\r') { valid = false; break; }
    }
    if (valid) {
      maxPos.set(text.slice(pos, gt + 1), pos);
      pos = text.indexOf(PASTED_CLOSE_PREFIX, gt + 1);
    } else {
      pos = text.indexOf(PASTED_CLOSE_PREFIX, pos + 1);
    }
  }
  return maxPos;
}

function findPastedCloseTagAt(text, start, closeTag, memo) {
  const lastClose = memo?.maxPos.get(closeTag);
  if (lastClose === undefined || lastClose < start) return -1;
  let failedTrue = memo?.failedTrue.get(closeTag);
  let failedFalse = memo?.failedFalse.get(closeTag);
  const visitedTrue = [];
  const visitedFalse = [];
  const markFail = () => {
    if (memo) {
      if (visitedTrue.length) {
        if (!failedTrue) { failedTrue = new Set(); memo.failedTrue.set(closeTag, failedTrue); }
        for (let k = 0; k < visitedTrue.length; k++) failedTrue.add(visitedTrue[k]);
      }
      if (visitedFalse.length) {
        if (!failedFalse) { failedFalse = new Set(); memo.failedFalse.set(closeTag, failedFalse); }
        for (let k = 0; k < visitedFalse.length; k++) failedFalse.add(visitedFalse[k]);
      }
    }
    return -1;
  };

  let inFence = false;
  let fenceCh = '';
  let fenceLen = 0;
  let atLineStart = true;
  let unclosedFenceClose = -1;
  const unmatched = memo?.unmatched || new Map();
  for (let i = start; i < text.length;) {
    if (inFence) {
      if (atLineStart) {
        const end = isFenceCloseAt(text, i, fenceCh, fenceLen);
        if (end >= 0) {
          i = end;
          inFence = false;
          atLineStart = true;
          unclosedFenceClose = -1;
          continue;
        }
      }
      const nl = text.indexOf('\n', i);
      const lineEnd = nl < 0 ? text.length : nl + 1;
      const idx = text.slice(i, lineEnd).lastIndexOf(closeTag);
      if (idx >= 0) unclosedFenceClose = i + idx;
      if (nl < 0) break;
      i = lineEnd;
      atLineStart = true;
      continue;
    }
    if (atLineStart) {
      if (failedTrue?.has(i)) return markFail();
      visitedTrue.push(i);
      const open = parseFenceOpenAt(text, i);
      if (open) {
        i = open.lineEnd;
        inFence = true;
        fenceCh = open.ch;
        fenceLen = open.length;
        atLineStart = true;
        unclosedFenceClose = -1;
        continue;
      }
    } else {
      if (failedFalse?.has(i)) return markFail();
      visitedFalse.push(i);
    }
    if (text[i] === '`') {
      i = matchInlineCodeSpanAt(text, i, unmatched);
      atLineStart = false;
      continue;
    }
    if (text[i] === '<' && text.startsWith(closeTag, i)) return i;
    const ch = text[i];
    i++;
    atLineStart = ch === '\n';
  }
  if (inFence && unclosedFenceClose >= 0) return unclosedFenceClose;
  return markFail();
}

export function unwrapPastedContent(text) {
  if (typeof text !== 'string') return '';
  if (!text.includes(PASTED_OPEN_PREFIX) || !text.includes(PASTED_CLOSE_PREFIX)) return text;
  const maxPos = indexPastedCloseMaxPos(text);
  if (!maxPos.size) return text;
  const memo = { maxPos, failedTrue: new Map(), failedFalse: new Map(), unmatched: new Map() };
  let out = '';
  let unwrapped = false;
  let inFence = false;
  let fenceCh = '';
  let fenceLen = 0;
  let atLineStart = true;
  const unmatched = memo.unmatched;
  for (let i = 0; i < text.length;) {
    if (inFence) {
      if (atLineStart) {
        const end = isFenceCloseAt(text, i, fenceCh, fenceLen);
        if (end >= 0) {
          out += text.slice(i, end);
          i = end;
          inFence = false;
          atLineStart = true;
          continue;
        }
      }
      const nl = text.indexOf('\n', i);
      if (nl < 0) {
        out += text.slice(i);
        break;
      }
      const end = nl + 1;
      out += text.slice(i, end);
      i = end;
      atLineStart = true;
      continue;
    }
    if (atLineStart) {
      const open = parseFenceOpenAt(text, i);
      if (open) {
        out += text.slice(i, open.lineEnd);
        i = open.lineEnd;
        inFence = true;
        fenceCh = open.ch;
        fenceLen = open.length;
        atLineStart = true;
        continue;
      }
    }
    if (text[i] === '`') {
      const end = matchInlineCodeSpanAt(text, i, unmatched);
      out += text.slice(i, end);
      i = end;
      atLineStart = false;
      continue;
    }
    if (text[i] === '<' && text.startsWith(PASTED_OPEN_PREFIX, i)) {
      const open = parsePastedOpenTagAt(text, i);
      if (open) {
        let closeTag = `${PASTED_CLOSE_PREFIX}${open.attrs}>`;
        let closePos = findPastedCloseTagAt(text, open.tagEnd, closeTag, memo);
        if (closePos < 0 && open.attrs && !open.attrs.trim()) {
          closeTag = `${PASTED_CLOSE_PREFIX}>`;
          closePos = findPastedCloseTagAt(text, open.tagEnd, closeTag, memo);
        }
        if (closePos >= 0) {
          let inner = text.slice(open.tagEnd, closePos);
          if (inner.startsWith('\r\n')) inner = inner.slice(2);
          else if (inner.startsWith('\n')) inner = inner.slice(1);
          if (inner.endsWith('\r\n')) inner = inner.slice(0, -2);
          else if (inner.endsWith('\n')) inner = inner.slice(0, -1);
          out += inner;
          i = closePos + closeTag.length;
          unwrapped = true;
          atLineStart = false;
          continue;
        }
      }
    }
    const ch = text[i];
    out += ch;
    i++;
    atLineStart = ch === '\n';
  }
  if (!unwrapped) return text;
  out = out.replace(/^(?:[ \t]*\r?\n)+|(?:\r?\n[ \t]*)+$/g, '');
  return out.trim() ? out : '';
}

function stripCodexImageTagsOnLine(line) {
  const masked = maskInlineBackticks(line);
  CODEX_IMAGE_TAG_RE.lastIndex = 0;
  let match = CODEX_IMAGE_TAG_RE.exec(masked);
  if (!match) return { text: line, stripped: false };
  let out = '';
  let pos = 0;
  while (match) {
    out += line.slice(pos, match.index);
    pos = match.index + match[0].length;
    match = CODEX_IMAGE_TAG_RE.exec(masked);
  }
  out += line.slice(pos);
  return { text: out, stripped: true };
}

export function stripNativeImagePlaceholders(text) {
  if (typeof text !== 'string') return '';
  if (!NATIVE_IMAGE_FAST_RE.test(text)) return text;
  const lines = text.split('\n');
  const kept = [];
  let fenceChar = '';
  let fenceLen = 0;
  let changed = false;
  let seenContent = false;
  for (const rawLine of lines) {
    const hasCR = rawLine.endsWith('\r');
    const line = hasCR ? rawLine.slice(0, -1) : rawLine;
    if (fenceChar) {
      const closeMatch = /^[ \t]*(`{3,}|~{3,})[ \t]*$/.exec(line);
      if (closeMatch && closeMatch[1][0] === fenceChar && closeMatch[1].length >= fenceLen) {
        fenceChar = '';
        fenceLen = 0;
      }
      kept.push(rawLine);
      seenContent = true;
      continue;
    }
    const openMatch = /^[ \t]*(`{3,}|~{3,})(.*)$/.exec(line);
    if (openMatch && (openMatch[1][0] === '~' || !openMatch[2].includes('`'))) {
      fenceChar = openMatch[1][0];
      fenceLen = openMatch[1].length;
      kept.push(rawLine);
      seenContent = true;
      continue;
    }
    const wasNonBlank = line.trim().length > 0;
    const tagRes = stripCodexImageTagsOnLine(line);
    let cur = tagRes.text;
    if (tagRes.stripped) {
      changed = true;
      if (wasNonBlank && !cur.trim()) continue;
    }
    const trimmed = cur.trim();
    if (trimmed && STANDALONE_IMAGE_PLACEHOLDER_LINE_RE.test(trimmed)) {
      changed = true;
      continue;
    }
    if (!seenContent && trimmed) {
      const lead = LEADING_IMAGE_PLACEHOLDER_PREFIX_RE.exec(trimmed);
      if (lead) {
        const rest = lead[2].trim();
        if (rest && !IMAGE_PLACEHOLDER_TOKEN_RE.test(rest) && !IMAGE_PROSE_CONT_RE.test(rest)) {
          cur = rest;
          changed = true;
        }
      }
    }
    if (cur.trim()) seenContent = true;
    kept.push(hasCR ? `${cur}\r` : cur);
  }
  if (!changed) return text;
  const out = kept.join('\n').replace(/^(?:[ \t]*\r?\n)+|(?:\r?\n[ \t]*)+$/g, '');
  return out.trim() ? out : '';
}

function parseExplicitAttachmentPath(rest) {
  let v = rest.trim();
  if (!v) return null;
  if (v.startsWith('@')) v = v.slice(1);
  if (!v) return null;
  if (v.startsWith('"')) {
    try {
      const parsed = JSON.parse(v);
      return typeof parsed === 'string' ? parsed : null;
    } catch { return null; }
  }
  if (v.startsWith("'") && v.endsWith("'") && v.length > 2) return v.slice(1, -1);
  if (/\s|"/.test(v)) return null;
  return v;
}

function replaceOutsideFences(text, fn) {
  const lines = text.split('\n');
  const out = [];
  let buf = [];
  let fenceChar = '';
  let fenceLen = 0;
  const flush = () => {
    if (!buf.length) return;
    out.push(fn(buf.join('\n')));
    buf = [];
  };
  for (const line of lines) {
    const stripped = line.replace(/\r$/, '');
    if (fenceChar) {
      out.push(line);
      const closeMatch = /^[ \t]*(`{3,}|~{3,})[ \t]*$/.exec(stripped);
      if (closeMatch && closeMatch[1][0] === fenceChar && closeMatch[1].length >= fenceLen) {
        fenceChar = '';
        fenceLen = 0;
      }
      continue;
    }
    const openMatch = /^[ \t]*(`{3,}|~{3,})(.*)$/.exec(stripped);
    if (openMatch && (openMatch[1][0] === '~' || !openMatch[2].includes('`'))) {
      flush();
      fenceChar = openMatch[1][0];
      fenceLen = openMatch[1].length;
      out.push(line);
      continue;
    }
    buf.push(line);
  }
  flush();
  return out.join('\n');
}

export function extractChatImagePaths(text, cwd = '', home = '') {
  const rawText = String(text || '');
  const paths = [], attachedPaths = [], files = [];
  const seen = new Set();
  const seenAttached = new Set();
  const addPath = (abs, isAttached = false) => {
    if (abs && !seen.has(abs)) { seen.add(abs); paths.push(abs); }
    if (isAttached && abs && !seenAttached.has(abs)) { seenAttached.add(abs); attachedPaths.push(abs); }
  };
  let strippedAny = false;
  const afterBlocks = replaceOutsideFences(rawText, (chunk) => chunk.replace(ATTACHED_IMAGES_RE, (full, inner) => {
    const lines = String(inner || '').split(/\r?\n/);
    const kept = [];
    let blockExtracted = 0;
    for (const line of lines) {
      const t = line.trim();
      if (!t) continue;
      let cand = t.replace(/^path:\s*/i, '').trim();
      if (cand.startsWith('@')) cand = cand.slice(1);
      if (cand.startsWith('"') && cand.endsWith('"') && cand.length >= 2) {
        try {
          const parsed = JSON.parse(cand);
          cand = typeof parsed === 'string' ? parsed : cand.slice(1, -1);
        } catch {
          cand = cand.slice(1, -1);
        }
      } else if (cand.startsWith("'") && cand.endsWith("'") && cand.length >= 2) {
        cand = cand.slice(1, -1);
      }
      const abs = resolveChatImagePath(cand, cwd, home);
      if (abs) { addPath(abs, true); blockExtracted++; }
      else kept.push(line);
    }
    if (!blockExtracted) return full;
    strippedAny = true;
    if (!kept.length) return '';
    return `<attached_images>\n${kept.join('\n')}\n</attached_images>`;
  }));
  const keptLines = [];
  let fenceChar = '';
  let fenceLen = 0;
  for (const line of afterBlocks.split('\n')) {
    const stripped = line.replace(/\r$/, '');
    if (fenceChar) {
      const closeMatch = /^[ \t]*(`{3,}|~{3,})[ \t]*$/.exec(stripped);
      if (closeMatch && closeMatch[1][0] === fenceChar && closeMatch[1].length >= fenceLen) {
        fenceChar = '';
        fenceLen = 0;
      }
      keptLines.push(line);
      continue;
    }
    const openMatch = /^[ \t]*(`{3,}|~{3,})(.*)$/.exec(stripped);
    if (openMatch && (openMatch[1][0] === '~' || !openMatch[2].includes('`'))) {
      fenceChar = openMatch[1][0];
      fenceLen = openMatch[1].length;
      keptLines.push(line);
      continue;
    }
    const trimmed = stripped.trim();
    // Only collapse the exact attachment lines emitted by the composer.
    // Examples inside code fences and ordinary mentions stay in the prose.
    if (stripped.startsWith('文件引用：')) {
      const ref = stripped.slice('文件引用：'.length);
      const path = parseExplicitAttachmentPath(ref);
      if (path?.startsWith('/') && !path.endsWith('/') && safeForTerminal(path)
        && (ref === mention(path) || ref === JSON.stringify(path))) {
        files.push(path);
        strippedAny = true;
        continue;
      }
    }
    const prefix = CHAT_IMAGE_PREFIXES.find((p) => trimmed.startsWith(p));
    if (prefix) {
      const cand = parseExplicitAttachmentPath(trimmed.slice(prefix.length));
      const abs = cand ? resolveChatImagePath(cand, cwd, home) : null;
      if (abs) {
        addPath(abs);
        strippedAny = true;
        continue;
      }
    }
    keptLines.push(line);
  }
  const remainingText = keptLines.join('\n');
  const scanText = maskMarkdownCode(remainingText);
  const masked = scanText.replace(MARKDOWN_DEST_RE, (all, angle, dest) => {
    const abs = resolveChatImagePath(angle || dest || '', cwd, home, { decodeURI: true });
    if (abs) addPath(abs);
    return ' '.repeat(all.length);
  });
  for (const tok of imagePathTokens(masked)) {
    const abs = resolveChatImagePath(tok.path, cwd, home);
    if (abs) addPath(abs);
  }
  let displayText = remainingText;
  if (strippedAny) {
    displayText = displayText
      .replace(/\r\n/g, '\n')
      .replace(/\n{3,}/g, '\n\n')
      .replace(/^\s*\n+|\n+\s*$/g, '');
    if (!displayText.trim()) displayText = '';
  }
  const result = files.length ? { paths, displayText, files } : { paths, displayText };
  Object.defineProperty(result, 'attachedPaths', { value: attachedPaths, enumerable: false });
  return result;
}

export function chatImageURL({ hostID, terminal, session, offset, item, index, path } = {}, { leaf = false } = {}) {
  const client = clientFor(hostID);
  if (typeof terminal !== 'string' || !terminal) throw new Error('缺少终端标识');
  if (!Number.isInteger(offset) || offset < 0) throw new Error('无效的记录偏移量');
  const q = new URLSearchParams();
  if (typeof session === 'string' && session) q.set('session', session);
  q.set('offset', String(offset));
  const hasItem = typeof item === 'string' && item !== '';
  const hasIndex = Number.isInteger(index) && index >= 0;
  const hasPath = typeof path === 'string' && path !== '';
  if (hasPath && !hasItem && !hasIndex) {
    q.set('path', path);
  } else if (hasItem && hasIndex && !hasPath) {
    q.set('item', item);
    q.set('index', String(index));
  } else {
    throw new Error('必须提供 item+index 或 path 参数');
  }
  const pathURL = `/api/terminals/${encodeURIComponent(terminal)}/chat/image?${q}`;
  return leaf ? client.leafPath(pathURL) : client.path(pathURL);
}

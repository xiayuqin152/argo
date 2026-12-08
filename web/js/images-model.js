import { findPathTokens, resolveTermPath } from './linkage.js';
import { clientFor } from './host-client.js';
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
  for (const m of text.matchAll(/[~\/.@\p{L}\p{N}_+-]+\.(?:png|jpe?g|gif|webp|svg)(?::\d+(?::\d+)?)?(?![\p{L}\p{N}_.])/giu)) {
    const raw = m[0];
    if (raw.startsWith('@') && raw.length > 1) add(raw.slice(1), m.index + 1, m.index + raw.length);
    else add(raw, m.index, m.index + raw.length);
  }
  return out.sort((a, b) => a.start - b.start);
}
export function previewKind(path) {
  if (isImage(path)) return 'image';
  if (/\.(md|markdown)$/i.test(path)) return 'markdown';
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

// Markdown destinations and quoted paths retain spaces and Unicode; plain
// terminal-style tokens share the existing path parser. Never load web URLs.
export function referencedFiles(text, cwd, home) {
  const paths = new Set();
  const add = (raw) => {
    if (!raw || /^[a-z][\w+.-]*:/i.test(raw) || raw.startsWith('//') || /[\x00-\x1f]/.test(raw)) return;
    let p; try { p = decodeURIComponent(raw); } catch { return; }
    if (/^[a-z][\w+.-]*:/i.test(p) || p.startsWith('//') || /[\x00-\x1f]/.test(p)) return;
    if (!previewKind(p)) return;
    if (!p.startsWith('/') && !cwd && !p.startsWith('~/')) return;
    const abs = resolveTermPath(p, cwd || '', home);
    if (abs) paths.add(abs);
  };
  const rest = String(text || '').replace(/!?\[[^\]]*\]\(\s*(?:<([^>]+)>|([^\s)]+))(?:\s+"[^"]*")?\s*\)|["'`]([^"'`\n]+)["'`]/g,
    (all, angle, dest, quote) => { add(angle || dest || quote); return ' '.repeat(all.length); });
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
    if (raw.includes('`')) {
      let out = '';
      let pos = 0;
      while (pos < raw.length) {
        const start = raw.indexOf('`', pos);
        if (start < 0) { out += raw.slice(pos); break; }
        let tickEnd = start;
        while (tickEnd < raw.length && raw[tickEnd] === '`') tickEnd++;
        const ticks = tickEnd - start;
        let search = tickEnd;
        let closeEnd = -1;
        while (search < raw.length) {
          const next = raw.indexOf('`', search);
          if (next < 0) break;
          let runEnd = next;
          while (runEnd < raw.length && raw[runEnd] === '`') runEnd++;
          if (runEnd - next === ticks) { closeEnd = runEnd; break; }
          search = runEnd;
        }
        if (closeEnd > 0) {
          out += raw.slice(pos, start) + ' '.repeat(closeEnd - start);
          pos = closeEnd;
        } else {
          out += raw.slice(pos, tickEnd);
          pos = tickEnd;
        }
      }
      lines[i] = out;
    }
  }
  return lines.join('\n');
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
  const paths = [];
  const seen = new Set();
  const addPath = (abs) => {
    if (abs && !seen.has(abs)) { seen.add(abs); paths.push(abs); }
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
      if (abs) { addPath(abs); blockExtracted++; }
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
  return { paths, displayText };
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

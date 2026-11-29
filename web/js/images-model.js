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
    if (isImage(m[1])) out.push({ text: raw, path: m[1], start, end, line: +(m[2] || 0), col: +(m[3] || 0) });
  };
  for (const m of text.matchAll(/["'`]([^"'`\r\n]+\.(?:png|jpe?g|gif|webp|svg))["'`]/gi)) add(m[1], m.index + 1, m.index + 1 + m[1].length);
  for (const m of text.matchAll(/[~\/.@\p{L}\p{N}_+-]+\.(?:png|jpe?g|gif|webp|svg)(?::\d+(?::\d+)?)?(?![\p{L}\p{N}_.])/giu)) add(m[0], m.index, m.index + m[0].length);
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

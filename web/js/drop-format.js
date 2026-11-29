// Pure helpers for dropping files on terminals (docs/api.md v1.17). No DOM
// access, so they run under `node --test`.
//
// What a drag from the embedded VS Code carries (measured in openvscode-server
// v1.109.5, explorer → Loom page, headless Chromium): string items only, no
// File objects —
//   text/plain                     /abs/path
//   text/uri-list                  vscode-remote://<host:port>/abs/path
//   application/vnd.code.uri-list  vscode-remote://<host:port>/abs/path
//   resourceurls                   ["vscode-remote://<host:port>/abs/path"]
//   codeeditors                    [{"resource":{"scheme":"vscode-remote","path":"/abs/path",…},…}]
// Older builds also send `codefiles` (["/abs/path"]). A drag from the Mac
// (Finder, screenshots, other apps) carries File objects (type "Files").
import { refPath, bracketed } from './linkage.js';

export const MAX_FILES = 20;
export const MAX_FILE_BYTES = 50 << 20;

// Types that only VS Code puts on a drag; they make file:// URIs trustworthy
// as dev-machine paths (a Mac app's file:// would name a Mac path).
const VSCODE_MARKERS = ['resourceurls', 'codefiles', 'codeeditors', 'application/vnd.code.uri-list'];
const lower = (types) => [...(types || [])].map((t) => String(t).toLowerCase());
export const hasFiles = (types) => lower(types).includes('files');
export const isVscodeDrag = (types) => lower(types).some((t) => VSCODE_MARKERS.includes(t));

// vscode-remote://authority/path and file:///path → /path; anything else null.
export function uriToPath(uri) {
  if (typeof uri !== 'string') return null;
  const m = uri.trim().match(/^(vscode-remote|file):\/\/[^/]*(\/[^?#]*)/i);
  if (!m) return null;
  let p;
  try { p = decodeURIComponent(m[2]); } catch { return null; }
  return normalize(p);
}
function normalize(p) {
  if (typeof p !== 'string' || !p.startsWith('/')) return null;
  const segs = [];
  for (const s of p.split('/')) { if (!s || s === '.') continue; if (s === '..') segs.pop(); else segs.push(s); }
  return '/' + segs.join('/');
}
const parseJSON = (s) => { try { return JSON.parse(s); } catch { return null; } };

// Dev-machine paths of a VS Code drag. `get(type)` reads DataTransfer data;
// `types` is DataTransfer.types. Empty when the drag is not from VS Code.
export function vscodePaths(get, types) {
  if (!isVscodeDrag(types)) return [];
  const have = new Set(lower(types));
  const read = (t) => (have.has(t) ? get(t) || '' : '');
  let out = [];
  const urls = parseJSON(read('resourceurls'));
  if (Array.isArray(urls)) out = urls.map(uriToPath);
  if (!out.some(Boolean)) {
    const list = read('application/vnd.code.uri-list') || read('text/uri-list');
    out = list.split(/\r?\n/).filter((l) => l && !l.startsWith('#')).map(uriToPath);
  }
  if (!out.some(Boolean)) {
    const files = parseJSON(read('codefiles'));
    if (Array.isArray(files)) out = files.map(normalize);
  }
  if (!out.some(Boolean)) {
    const eds = parseJSON(read('codeeditors'));
    if (Array.isArray(eds)) out = eds.map((e) => (/^(vscode-remote|file)$/i.test(e?.resource?.scheme || '') ? normalize(e.resource.path) : null));
  }
  return [...new Set(out.filter(Boolean))];
}

// A path is typed into a terminal: control characters (newline, ESC — which
// could end a bracketed paste early and run the rest) are never allowed.
export const safeForTerminal = (p) => typeof p === 'string' && p !== '' && !/[\x00-\x1f\x7f-\x9f]/.test(p);

// @<path>, quoted when it has whitespace or a quote (agent CLIs read @"a b").
export function mention(p) {
  if (!/[\s"]/.test(p)) return '@' + p;
  return '@"' + p.replace(/["\\]/g, '\\$&') + '"';
}
// A path for a shell prompt: single quotes when it has anything special.
export function shellWord(p) {
  return /^[\w@%+=:,./-]+$/.test(p) ? p : `'${p.replace(/'/g, `'\\''`)}'`;
}

// The text for a terminal whose cwd is `cwd`: VS Code paths as @<relative>
// (any terminal, docs/api.md v1.17); uploaded files (absolute dev-machine
// paths) as @<path> for an agent, a shell word otherwise. Space separated,
// one trailing space, never a newline.
export function dropText(paths, { cwd, agent = false, uploaded = false } = {}) {
  const words = paths.map((p) => (uploaded && !agent ? shellWord(p) : mention(uploaded ? p : refPath(p, cwd))));
  return words.length ? words.join(' ') + ' ' : '';
}
// Agent terminals always get a bracketed paste (v1.10); shells only in 2004 mode.
export const dropPaste = (text, { agent = false, bracketedMode = false } = {}) => (agent || bracketedMode ? bracketed(text) : text);

// The words for a drop target: an Agent, managed or a hand-started CLI, is its
// CLI's name (with its title when that differs); a plain terminal 终端「title」.
// agent {profile} | unmanaged {engine, name} | title: the pane's label; cli
// maps a profile to its label.
export function targetName({ agent = null, unmanaged = null, title = '' } = {}, cli = (s) => s) {
  const profile = agent ? agent.profile : unmanaged?.engine ? unmanaged.name || unmanaged.engine : null;
  if (profile === null) return `终端「${title}」`;
  const label = cli(profile);
  return title && title !== label ? `${label}「${title}」` : label;
}

export function overlayText(name, files = 0) {
  return `松开发送给 ${name}${files ? `（上传 ${files} 个文件）` : ''}`;
}

// Client-side check before uploading (the server enforces the same limits).
export function checkFiles(files) {
  const list = [...files];
  if (!list.length) return '没有文件';
  if (list.length > MAX_FILES) return `一次最多上传 ${MAX_FILES} 个文件（拖入了 ${list.length} 个）`;
  const big = list.find((f) => f.size > MAX_FILE_BYTES);
  if (big) return `「${big.name}」超过 50 MiB`;
  return '';
}
export const fmtBytes = (n) => (n >= 1 << 20 ? (n / 1048576).toFixed(1) + ' MiB' : n >= 1024 ? Math.round(n / 1024) + ' KiB' : n + ' B');

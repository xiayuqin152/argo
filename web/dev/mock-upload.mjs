// Mock of POST /api/upload and its alias /api/paste-image (docs/api.md v1.17,
// internal/server/upload.go): multipart, ≤ 20 files of ≤ 50 MiB, names cleaned,
// raster images checked by magic number, files under
// <home>/.local/state/loom/uploads/<date>/<random>/<name> (0700 / 0600; the
// real default for <state>/uploads, under the mock's private home). All or nothing. Also records every
// request for the e2e driver: GET /__mock/uploads.
import fs from 'node:fs';
import path from 'node:path';
import { randomBytes } from 'node:crypto';

const MAX_FILES = 20, MAX_FILE = 50 << 20;
const IMAGE_EXT = { '.png': 'image/png', '.jpg': 'image/jpeg', '.jpeg': 'image/jpeg', '.gif': 'image/gif', '.webp': 'image/webp' };
export const IMAGE_TYPE = { 'image/png': '.png', 'image/jpeg': '.jpg', 'image/gif': '.gif', 'image/webp': '.webp' };

// Magic-number check of internal/server/upload.go sniffImage (also the raw
// /api/paste-image in mock-misc.mjs).
export function sniff(b) {
  if (b.subarray(0, 8).equals(Buffer.from('89504e470d0a1a0a', 'hex'))) return 'image/png';
  if (b.subarray(0, 3).equals(Buffer.from('ffd8ff', 'hex'))) return 'image/jpeg';
  const s = b.subarray(0, 12).toString('latin1');
  if (s.startsWith('GIF87a') || s.startsWith('GIF89a')) return 'image/gif';
  if (s.startsWith('RIFF') && s.slice(8, 12) === 'WEBP') return 'image/webp';
  return '';
}
function cleanName(raw) {
  let n = String(raw).split(/[/\\]/).pop();
  n = [...n].filter((c) => !/[\p{Cc}\p{Cf}�]/u.test(c)).join('').trim();
  if (Buffer.byteLength(n) > 200) {
    const ext = path.extname(n).length <= 16 ? path.extname(n) : '';
    let stem = n.slice(0, n.length - ext.length);
    while (Buffer.byteLength(stem) > 200 - Buffer.byteLength(ext)) stem = [...stem].slice(0, -1).join('');
    n = stem.trim() + ext;
  }
  return !n || n === '.' || n === '..' ? 'file' : n;
}
// Minimal multipart/form-data parser (whole body in memory; the mock only).
function parseMultipart(body, boundary) {
  const sep = Buffer.from('--' + boundary);
  const parts = [];
  let i = body.indexOf(sep);
  while (i >= 0) {
    let start = i + sep.length;
    if (body.subarray(start, start + 2).toString() === '--') break;
    start += 2; // CRLF
    const headEnd = body.indexOf('\r\n\r\n', start);
    if (headEnd < 0) return null;
    const next = body.indexOf(sep, headEnd + 4);
    if (next < 0) return null;
    const headers = Object.fromEntries(body.subarray(start, headEnd).toString('utf8').split('\r\n').map((l) => { const k = l.indexOf(':'); return [l.slice(0, k).trim().toLowerCase(), l.slice(k + 1).trim()]; }));
    const disp = headers['content-disposition'] || '';
    const fn = disp.match(/filename="((?:[^"\\]|\\.)*)"/);
    parts.push({ filename: fn ? fn[1].replace(/\\(.)/g, '$1') : null, type: headers['content-type'] || '', data: body.subarray(headEnd + 4, next - 2) });
    i = next;
  }
  return parts;
}

export function createUploadMock({ home, sendJSON, fail }) {
  const root = path.join(home, '.local', 'state', 'loom', 'uploads');
  const log = [];
  function store(files) {
    const day = new Date().toISOString().slice(0, 10);
    const made = [];
    try {
      return files.map((f) => {
        let name = cleanName(f.filename);
        const kind = sniff(f.data);
        const claims = IMAGE_TYPE[f.type.split(';')[0].trim()] || IMAGE_EXT[path.extname(name).toLowerCase()];
        if (claims && !kind) fail(400, `「${name}」不是有效的图片（文件内容与图片类型不符）`);
        if (f.data.length > MAX_FILE) fail(413, `「${name}」超过 50 MiB`);
        if (kind && IMAGE_EXT[path.extname(name).toLowerCase()] !== kind) name = (IMAGE_EXT[path.extname(name).toLowerCase()] ? name.slice(0, -path.extname(name).length) || 'image' : name) + IMAGE_TYPE[kind];
        const dir = path.join(root, day, randomBytes(8).toString('hex'));
        fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
        made.push(dir);
        const p = path.join(dir, name);
        fs.writeFileSync(p, f.data, { mode: 0o600, flag: 'wx' });
        return { path: p, name, size: f.data.length };
      });
    } catch (e) { for (const d of made) fs.rmSync(d, { recursive: true, force: true }); throw e; }
  }
  async function readAll(req, limit) {
    const chunks = []; let size = 0;
    for await (const c of req) { size += c.length; if (size > limit) fail(413, `请求过大：一次最多 ${MAX_FILES} 个文件，每个不超过 50 MiB`); chunks.push(c); }
    return Buffer.concat(chunks);
  }
  return async function http(req, res, url) {
    const p = url.pathname;
    if (p === '/__mock/uploads' && req.method === 'GET') { sendJSON(res, 200, { log }); return true; }
    if ((p !== '/api/upload' && p !== '/api/paste-image') || req.method !== 'POST') return false;
    const ctype = req.headers['content-type'] || '';
    const m = ctype.match(/^multipart\/form-data;.*boundary="?([^";]+)"?/i);
    if (!m) {
      if (p === '/api/upload') fail(400, '请求无效：需要 multipart/form-data 请求');
      const body = await readAll(req, MAX_FILE);
      const kind = sniff(body);
      if (!kind) fail(400, '请求无效：只支持 PNG、JPEG、GIF 或 WebP 图片');
      const [f] = store([{ filename: 'paste-' + Date.now() + IMAGE_TYPE[kind], type: kind, data: body }]);
      log.push({ at: Date.now(), path: p, files: [f] });
      sendJSON(res, 200, { ...f, type: kind });
      return true;
    }
    const parts = parseMultipart(await readAll(req, MAX_FILES * (MAX_FILE + (1 << 20))), m[1]);
    if (!parts) fail(400, 'multipart 格式错误');
    const files = parts.filter((x) => x.filename !== null);
    if (!files.length) fail(400, '没有文件');
    if (files.length > MAX_FILES) fail(413, `一次最多上传 ${MAX_FILES} 个文件`);
    const out = store(files);
    log.push({ at: Date.now(), path: p, files: out });
    sendJSON(res, 200, out);
    return true;
  };
}

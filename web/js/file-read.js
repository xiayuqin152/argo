import { activeHostID, clientFor } from './host-client.js';
// Bounded reads of a dev-machine file for read-only views (FT3-04 data
// previews, FT31-02 code peeks). They go through /api/download, the one
// route that serves any regular file in the workspace or the terminal's
// authorized scope (200 MiB cap), and ask for one byte range: a head for a
// table or a code peek, a tail for a log. Nothing is written or cached.
import { fileURL } from './images-model.js';
import { skillHex } from './skills-model.js';

// rangeText turns the bytes of one range into text. start is the range's
// first byte, total the file size. A NUL byte marks a binary file. Edges
// that cut a line are left to the caller: lines(…) drops them. An incomplete
// head omits a cut UTF-8 character instead of displaying it as U+FFFD.
export function rangeText(bytes, start, total) {
  const binary = bytes.includes(0), complete = start === 0 && bytes.length >= total;
  return {
    binary, start, total,
    text: binary ? '' : new TextDecoder('utf-8').decode(bytes, { stream: start === 0 && !complete }),
    complete,
  };
}

// lines splits a range into whole lines: a tail drops the line it starts
// inside, a head the line it ends inside. first is the first line's number
// (known for a head only).
export function lines(r) {
  let parts = r.text.split('\n');
  if (r.start > 0) parts = parts.slice(1);
  if (!r.complete && r.start === 0) parts = parts.slice(0, -1);
  else if (parts.at(-1) === '') parts.pop(); // the file's final line break
  return parts.map((l) => (l.endsWith('\r') ? l.slice(0, -1) : l));
}

// readRange fetches the head (bytes > 0) or tail (bytes < 0) of file.
// A larger document can keep a smaller, UTF-8 aligned prefix for source view
// without a second download or a round trip through TextEncoder.
export async function readRange(file, bytes, { signal, prefixBytes } = {}) {
  const range = bytes > 0 ? `bytes=0-${bytes - 1}` : `bytes=${bytes}`;
  const res = await clientFor(file.hostID || activeHostID()).fetch(fileURL({ ...file, hostID: file.hostID || activeHostID() }, 'download', { leaf: true }), { headers: { Range: range }, credentials: 'same-origin', signal });
  if (res.status === 416) return rangeText(new Uint8Array(), 0, 0); // an empty file
  if (!res.ok) {
    let msg = '';
    try { msg = (await res.json()).error; } catch { /* not JSON */ }
    throw new Error(msg || (res.status === 404 ? '文件已不在' : res.status === 403 ? '没有权限读取这个文件' : `读取失败（HTTP ${res.status}）`));
  }
  const body = new Uint8Array(await res.arrayBuffer());
  const m = /bytes (\d+)-\d+\/(\d+)/.exec(res.headers.get('Content-Range') || '');
  const result = m ? rangeText(body, +m[1], +m[2]) : rangeText(body, 0, body.length);
  if (prefixBytes && body.length > prefixBytes && !result.binary) {
    result.prefix = new TextDecoder().decode(body.subarray(0, prefixBytes), { stream: true });
  }
  if (file.skill && (result.binary || file.skill.binary)) { result.binary = true; result.hex = skillHex(body); }
  return result;
}

// Pure parts of the page's own script-error record (FT27-02, pageerrors.js):
// what one uncaught error or unhandled rejection becomes, the 50-entry ring
// with its one-minute repeat folding, and the text 体检 / 「页面脚本错误」 show.
// No DOM, so node tests cover it.
//
// A record never carries what the user typed or a credential. Messages and
// stack lines go through `redact`: script URLs lose their origin, query and
// fragment (a `?t=<token>` included); `token=…`, `Bearer …` and long
// digit-and-letter runs become [已隐去]; double-quoted text (V8 and WebKit put
// the offending input of JSON.parse there), regex literals of 「Invalid regular
// expression」 and single-quoted text that is not a code name become ….
import { whenText } from './time-text.js';

export const RING_MAX = 50;
export const REPEAT_MS = 60_000;
export const HOUR_MS = 3_600_000;
export const STACK_LINES = 20;
const MESSAGE_CHARS = 500;
const LINE_CHARS = 300;
const HIDDEN = '[已隐去]';

// Cuts at a code point, never inside a surrogate pair.
export function clip(text, max) {
  const chars = Array.from(String(text ?? ''));
  return chars.length <= max ? chars.join('') : chars.slice(0, max).join('') + '…';
}

const URL_RE = /\b(?:blob:)?[a-z][a-z0-9+.-]*:\/\/[^\s/)'"]*(\/[^\s?#)'"]*)?(?:[?#][^\s)'"]*?)?((?::\d+){0,2})(?=[\s)'"]|$)/gi;
const SECRET_RE = /\b(token|t|key|secret|password|passwd|auth|authorization|cookie|session)(\s*[=:]\s*)(?!Bearer\b|Basic\b|\[已隐去\])[^\s&;,)'"]+/gi;
const BEARER_RE = /\b(Bearer|Basic)\s+[^\s,;)'"]+/gi;
const LONG_RE = /(?=[A-Za-z0-9_+=-]*\d)(?=[A-Za-z0-9_+=-]*[A-Za-z])\b[A-Za-z0-9_+=-]{24,}/g;
const REGEX_RE = /(Invalid regular expression: )\/.*\/([a-z]*)(?=:)/g;
const DOUBLE_RE = /"[^"]*"|“[^”]*”/g;
const SINGLE_RE = /'([^']*)'|`([^`]*)`/g;
const CODE_NAME = /^[\w$.[\]]{1,80}$/;

export function redact(text) {
  return String(text ?? '')
    .replace(URL_RE, (_, path = '', pos = '') => `${path || '/'}${pos}`)
    .replace(BEARER_RE, `$1 ${HIDDEN}`)
    .replace(SECRET_RE, `$1$2${HIDDEN}`)
    .replace(REGEX_RE, '$1/…/$2')
    .replace(DOUBLE_RE, '"…"')
    .replace(SINGLE_RE, (all, a, b) => (CODE_NAME.test(a ?? b) ? all : (a !== undefined ? "'…'" : '`…`')))
    .replace(LONG_RE, HIDDEN);
}

// {name, message, stack[]} of an ErrorEvent's error or a rejection's reason.
// A thrown or rejected value that is not an Error keeps only its type: it can
// be anything the code passed to throw/reject(), including user text (V8 also
// copies a thrown string into the event's message, so that is dropped too).
// Only an event without any value (a cross-origin 「Script error.」) keeps the
// browser's message.
export function describe(value, eventMessage = '') {
  if (!value || typeof value !== 'object' || typeof value.message !== 'string') {
    if (value == null) return { name: 'Error', message: clip(redact(eventMessage), MESSAGE_CHARS), stack: [] };
    const type = typeof value === 'object' ? (value.constructor?.name || 'Object') : typeof value;
    return { name: `非 Error（${type}）`, message: '', stack: [] };
  }
  const name = typeof value.name === 'string' && value.name ? clip(value.name, 80) : 'Error';
  const lines = String(value.stack || '').split('\n').map((l) => l.trim()).filter(Boolean);
  // V8 puts "Name: message" (as many lines as the message has) above "at …"
  // frames; WebKit's stack is frames only ("fn@url:line:col").
  const v8 = lines.some((l) => l.startsWith('at '));
  const frames = v8 ? lines.filter((l) => l.startsWith('at ')) : lines;
  return {
    name,
    message: clip(redact(value.message), MESSAGE_CHARS),
    stack: frames.slice(0, STACK_LINES).map((l) => clip(redact(l), LINE_CHARS)),
  };
}

// Two errors are "the same" when their name, message with numbers folded and
// first frame agree: an index or id in the message must not defeat folding.
export const keyOf = (e) => `${e.kind}|${e.name}|${e.message.replace(/\d+/g, '#')}|${e.stack[0] || ''}`;

export class ErrorRing {
  constructor(max = RING_MAX) { this.max = max; this.items = []; this.seq = 0; }

  // `e` is {kind, name, message, stack, build, view}. Returns {record, isNew}:
  // a repeat within REPEAT_MS of the record's first time only counts.
  add(e, now) {
    const key = keyOf(e);
    const last = this.items.findLast((r) => r.key === key);
    if (last && now - last.at < REPEAT_MS) {
      last.count++; last.lastAt = now;
      return { record: last, isNew: false };
    }
    const record = { id: `${now.toString(36)}-${++this.seq}`, key, ...e, at: now, lastAt: now, count: 1 };
    this.items.push(record);
    if (this.items.length > this.max) this.items.splice(0, this.items.length - this.max);
    return { record, isNew: true };
  }

  list() { return this.items.slice(); }
}

// The wire/record form (no folding key).
export const plain = ({ key, ...r }) => r;

// Newest first, only those seen within `ms` of `now`.
export function recent(records, now, ms = HOUR_MS) {
  return records.filter((r) => now - r.lastAt <= ms).sort((a, b) => b.lastAt - a.lastAt);
}

const hhmmss = (ms) => whenText(ms, new Date(), { seconds: true });

// 「最近 1 小时 3 条（共 7 次）」
export function headline(records, now) {
  const hour = recent(records, now);
  if (!hour.length) return '最近 1 小时没有';
  const times = hour.reduce((a, r) => a + r.count, 0);
  return `最近 1 小时 ${hour.length} 条${times > hour.length ? `（共 ${times} 次）` : ''}`;
}

// One entry as copyable text: time, count, name: message, where, then frames.
export function entryText(r, { frames = STACK_LINES } = {}) {
  const head = `${hhmmss(r.at)}${r.count > 1 ? ` ×${r.count}（至 ${hhmmss(r.lastAt)}）` : ''} ${r.kind === 'rejection' ? '未处理的 Promise 拒绝 ' : ''}${r.name}: ${r.message}`;
  const where = [r.view && `视图 ${r.view}`, r.build && `build ${r.build}`].filter(Boolean).join(' · ');
  return [head, where && `  ${where}`, ...r.stack.slice(0, frames).map((l) => `    ${l}`)].filter(Boolean).join('\n');
}

export function reportText(records, now) {
  const hour = recent(records, now);
  return [`页面脚本错误：${headline(records, now)}`, ...hour.map((r) => entryText(r))].join('\n');
}

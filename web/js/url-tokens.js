// Shared zero-DOM URL boundary scanner, balanced delimiter trimmer, and strict
// HTTP(S) validator (rejecting embedded credentials, control/template chars,
// and invalid hostnames) across Markdown prose, inline code, and terminal links.

const TRAILING_URL_PUNCT_RE = /[.,;:!?'"*_~]/;
const IPV6_HOST_RE = /^\[[0-9a-f:.]+\]$/i;
const DNS_HOST_RE = /^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*$/i;

export function hasHttpSchemeAt(s, pos) {
  const n = s.length;
  if (pos < 0 || pos + 7 >= n) return false;
  const c0 = s.charCodeAt(pos) | 32;
  if (c0 !== 104) return false; // 'h'
  if ((s.charCodeAt(pos + 1) | 32) !== 116 || (s.charCodeAt(pos + 2) | 32) !== 116 || (s.charCodeAt(pos + 3) | 32) !== 112) return false;
  let k = pos + 4;
  if ((s.charCodeAt(k) | 32) === 115) k++; // 's'
  return k + 2 < n && s.charCodeAt(k) === 58 && s.charCodeAt(k + 1) === 47 && s.charCodeAt(k + 2) === 47;
}

export function isAsciiUrlCharCode(cc) {
  if (cc < 0x21 || cc > 0x7e) return false;
  // Exclude " (0x22), ' (0x27), < (0x3c), > (0x3e), \ (0x5c), ` (0x60), | (0x7c)
  return cc !== 0x22 && cc !== 0x27 && cc !== 0x3c && cc !== 0x3e && cc !== 0x5c && cc !== 0x60 && cc !== 0x7c;
}

export function isValidHttpHost(host) {
  if (!host) return false;
  if (IPV6_HOST_RE.test(host)) return true;
  const trimmed = host.endsWith('.') && host.length > 1 ? host.slice(0, -1) : host;
  if (!trimmed || !/[a-z0-9]/i.test(trimmed)) return false;
  return DNS_HOST_RE.test(trimmed);
}

function parseHttpUrlFallback(raw) {
  const m = /^(https?):\/\/([^/?#\s]+)(?:[/?#][^\s]*)?$/i.exec(raw);
  if (!m || m[2].includes('@')) return null;
  let host = m[2];
  if (host.startsWith('[')) {
    const close = host.indexOf(']');
    if (close < 0) return null;
    host = host.slice(0, close + 1);
  } else {
    const colon = host.indexOf(':');
    if (colon >= 0) {
      if (!/^\d+$/.test(host.slice(colon + 1))) return null;
      host = host.slice(0, colon);
    }
  }
  return host ? { protocol: m[1].toLowerCase() + ':', hostname: host, href: raw } : null;
}

// safeHref accepts http(s) links without embedded credentials; transcripts and
// previews must never emit javascript:, file:, data:, or user:pass@ links.
export function safeHref(url) {
  if (typeof URL !== 'function') {
    return parseHttpUrlFallback(String(url || ''))?.href || '';
  }
  try {
    const u = new URL(url);
    if (u.protocol !== 'http:' && u.protocol !== 'https:') return '';
    if (u.username !== '' || u.password !== '') return '';
    return u.href;
  } catch {
    return '';
  }
}

export function safeAutoHref(url) {
  if (typeof URL !== 'function') {
    const fb = parseHttpUrlFallback(String(url || ''));
    return fb && isValidHttpHost(fb.hostname) ? fb.href : '';
  }
  try {
    const u = new URL(url);
    if (u.protocol !== 'http:' && u.protocol !== 'https:') return '';
    if (u.username !== '' || u.password !== '') return '';
    if (!isValidHttpHost(u.hostname)) return '';
    return u.href;
  } catch {
    return '';
  }
}

// Single-pass O(matched-length) URL boundary scan from `start` (where http(s):// begins).
export function scanUrlBoundary(s, start, allowCharCode = isAsciiUrlCharCode) {
  const n = s.length;
  const schemeLen = (s.charCodeAt(start + 4) | 32) === 115 ? 8 : 7;
  const authStart = start + schemeLen;
  let paren = 0;
  let bracket = 0;
  let brace = 0;
  let checkedAuth = false;
  let splitBeforeNextUrl = false;
  let j = authStart;

  while (j < n) {
    const cc = s.charCodeAt(j);
    if (!allowCharCode(cc)) break;
    const ch = s[j];
    if (!checkedAuth && (ch === '/' || ch === '?' || ch === '#')) {
      checkedAuth = true;
      if (j === authStart || !safeAutoHref(s.slice(start, j))) {
        return { end: j, rawValid: false, splitBeforeNextUrl: false };
      }
    }
    if ((ch === ',' || ch === ';') && hasHttpSchemeAt(s, j + 1)) {
      splitBeforeNextUrl = true;
      break;
    }
    if (ch === '(') paren++;
    else if (ch === ')') {
      if (paren === 0) break;
      paren--;
    } else if (ch === '[') bracket++;
    else if (ch === ']') {
      if (bracket === 0) break;
      bracket--;
    } else if (ch === '{') brace++;
    else if (ch === '}') {
      if (brace === 0) break;
      brace--;
    }
    j++;
  }

  if (!checkedAuth) {
    const trimmed = j > authStart ? trimBareUrl(s.slice(start, j)) : '';
    if (trimmed.length <= schemeLen || !safeAutoHref(trimmed)) {
      return { end: j, rawValid: false, splitBeforeNextUrl: false };
    }
  }
  return { end: j, rawValid: true, splitBeforeNextUrl };
}

// Strip trailing sentence/emphasis punctuation and any unbalanced delimiters.
export function trimBareUrl(raw) {
  if (!raw) return '';
  let paren = 0;
  let bracket = 0;
  let brace = 0;
  for (let i = 0; i < raw.length; i++) {
    const ch = raw[i];
    if (ch === '(') paren++;
    else if (ch === ')') paren--;
    else if (ch === '[') bracket++;
    else if (ch === ']') bracket--;
    else if (ch === '{') brace++;
    else if (ch === '}') brace--;
  }
  let end = raw.length;
  while (end > 0) {
    const ch = raw[end - 1];
    if (TRAILING_URL_PUNCT_RE.test(ch)) {
      end--;
      continue;
    }
    if (ch === '(' && paren > 0) { paren--; end--; continue; }
    if (ch === '[' && bracket > 0) { bracket--; end--; continue; }
    if (ch === '{' && brace > 0) { brace--; end--; continue; }
    if (ch === ')' && paren < 0) { paren++; end--; continue; }
    if (ch === ']' && bracket < 0) { bracket++; end--; continue; }
    if (ch === '}' && brace < 0) { brace++; end--; continue; }
    break;
  }
  return end === raw.length ? raw : raw.slice(0, end);
}

// safeCodeHttpUrl validates a pure http(s) URL inside an inline code span
// (e.g. `https://docs.example.com/page`). Rejects whitespace, control chars,
// non-ASCII chars, credentials, trailing sentence punctuation / unbalanced
// brackets, and URI-template placeholders like `{id}` / `<id>` / `https://...` / `*.host`.
export function safeCodeHttpUrl(text) {
  const raw = String(text || '').trim();
  if (!raw || !/^https?:\/\/[\x21-\x7e]+$/i.test(raw)) return '';
  if (/["'<>\\`{}]/.test(raw)) return '';
  if (trimBareUrl(raw) !== raw) return '';
  return safeAutoHref(raw);
}

// The page's copy of internal/redact (D79) for text the page itself keeps
// beyond a reload: 「最近的提示」 in sessionStorage (FT134-03). It has to work
// with loomd unreachable, which is exactly when those notices matter, so it
// cannot ask loomd. Same rules, same order, same mask, held to the same
// cases: mac/Tests/LoomKitTests/Fixtures/redact.json, which Go and the Mac
// shell read too. Callers mask before they shorten.
//
// A line-for-line port of redact.go: positions are UTF-16 indexes where Go
// has byte offsets, which changes nothing for the ASCII tests; secretLike
// counts UTF-8 bytes as Go's len does.
export const MASK = '***';

// Go's \s is [\t\n\f\r ] only; JS \s also matches U+3000 and NBSP, which
// would end a value early (the probe in the FT134-03 report found it).
const S = '[\\t\\n\\f\\r ]';
const NS = '\\t\\n\\f\\r ';
// Go's (?i:mysql): JS has no scoped flag, and -p must stay case-sensitive (-P is a port).
const ci = (w) => w.replace(/[a-z]/g, (c) => `[${c}${c.toUpperCase()}]`);

export function redactText(s) {
  if (!s) return s;
  s = maskStructural(maskPEM(s));
  // One-time codes last (FT104-01, BG216-01), as redact.Text does.
  return maskOneTimeCodes(highEntropy(keywordWindow(s)));
}

// ---------- rule 1: the keyword window ----------

const KEYWORD = /(密码|口令|密钥|秘钥|私钥|令牌|凭证|凭据|验证码)|(password|passwd|passphrase|token|secret|credentials?|apikey|authorization|signature|cookie|bearer|sessionid|session_id|(?:verification|one-time|device|user)[ \t]+code)|(pwd|pass|key|auth|ak|sk|sign|jwt|ticket|sid|[?&]t(?==))/gi;
const CONNECTORS = ['设置为', '就是', '改成', '改为', '设为', '换成', '=>', '->', '→', '是', '为', '：', '＝', ':', '='];
const STOPS = '\n\r，。；！？、）】」』';
const MAX_WORDS = 4;
const COUNT_WORDS = ['用量', '输入', '输出', '消耗', '累计', '上下文', 'usage', 'context', 'input', 'output'];

const code = (s, i) => s.charCodeAt(i);
const isAlnum = (c) => (c >= 48 && c <= 57) || (c >= 97 && c <= 122) || (c >= 65 && c <= 90);
const runeAt = (s, i) => String.fromCodePoint(s.codePointAt(i));
const runeSize = (s, i) => (s.codePointAt(i) > 0xffff ? 2 : 1);
const utf8Len = (v) => { let n = 0; for (const ch of v) { const c = ch.codePointAt(0); n += c < 0x80 ? 1 : c < 0x800 ? 2 : c < 0x10000 ? 3 : 4; } return n; };
const indexAny = (s, chars) => { for (let i = 0; i < s.length; i++) if (chars.includes(s[i])) return i; return -1; };
const lineEnd = (s, from) => {
  for (let i = from; i < s.length; i++) {
    const c = s.charCodeAt(i);
    if (c === 10 || c === 13) return i;
  }
  return s.length;
};
const indexOfBefore = (s, needle, from, end) => {
  const i = s.indexOf(needle, from);
  return i >= 0 && i + needle.length <= end ? i : -1;
};

function keywordWindow(s) {
  const spans = [];
  let cursor = 0, pos = 0;
  while (pos < s.length) {
    KEYWORD.lastIndex = pos;
    const m = KEYWORD.exec(s);
    if (!m) break;
    let a = m.index;
    const b = a + m[0].length;
    if (code(s, a) === 63 || code(s, a) === 38) a++;
    if (a < cursor || !isKeyword(s, m, a, b)) {
      // A rejected match must not swallow the start of the next one:
      // "accessKey" first matches "sK".
      pos = a + runeSize(s, a);
      continue;
    }
    const found = valueAfter(s, s.slice(a, b).toLowerCase(), a, b);
    spans.push(...found);
    pos = b;
    if (found.length) { cursor = found[found.length - 1].b; pos = cursor; }
  }
  return maskSpans(s, spans);
}

function maskSpans(s, spans) {
  if (!spans.length) return s;
  let out = '', cursor = 0;
  for (const sp of spans) {
    if (sp.a < cursor) continue;
    out += s.slice(cursor, sp.a) + MASK;
    cursor = sp.b;
  }
  return out + s.slice(cursor);
}

// internal/redact keyAssign: "=" (either width), or ":" before a
// secret-looking value ("PASS: TestName", "pass: 3" are test output).
function keyAssign(s, b) {
  const p = skipSpaces(s, b);
  if (p >= s.length) return false;
  const r = s[p];
  if (r === '=' || r === '＝') return true;
  if (r !== ':' && r !== '：') return false;
  const [start, end] = valueSpan(s, skipSpaces(s, p + 1));
  return secretLike(s.slice(start, end));
}

function isKeyword(s, m, a, b) {
  if (m[1] !== undefined) return true; // Chinese
  if (continuesWord(s, b)) return false;
  if (m[2] !== undefined) return true; // long English word or code label
  const kw = s.slice(a, b).toLowerCase();
  const prev = a > 0 ? code(s, a - 1) : 0;
  const camel = prev >= 97 && prev <= 122 && code(s, a) >= 65 && code(s, a) <= 90;
  // Also as a config key of its own: pass=x, sk = x (BG440-01).
  if (kw === 'pass' || kw === 'ak' || kw === 'sk') return prev === 95 || prev === 45 || camel || (!isAlnum(prev) && keyAssign(s, b));
  if (kw === 't') return (prev === 63 || prev === 38) && b < s.length && s[b] === '=';
  return !isAlnum(prev) || camel;
}

function continuesWord(s, i) {
  if (i >= s.length) return false;
  if (isAlnum(code(s, i))) return true;
  return (s[i] === '-' || s[i] === '_') && i + 1 < s.length && isAlnum(code(s, i + 1));
}

function valueAfter(s, kw, a, b) {
  let pos = b;
  if (pos < s.length && (s[pos] === '"' || s[pos] === "'")) pos++;
  if (kw === 'authorization' || kw === 'cookie') {
    const p = skipSpaces(s, pos);
    if (p < s.length && s[p] === ':') {
      const found = headerValue(s, a, skipSpaces(s, p + 1));
      if (found.length) return found;
    }
  }
  const flag = startsWithDash(s, a) || kw === 'bearer';
  const found = [];
  let explicit = false;
  let counting = kw.endsWith('token') && countContext(s, a);
  for (let words = 0; words < MAX_WORDS; words++) {
    [pos, explicit] = skipConnectors(s, pos, flag, explicit);
    if (pos >= s.length || STOPS.includes(runeAt(s, pos))) break;
    const r = runeAt(s, pos);
    if (r === '(' || r === '（') {
      const p = paren(s, pos);
      if (!p) break;
      if (connectorAt(s, skipSpaces(s, p.after))) {
        const rest = valueAfter(s, kw, a, p.after);
        if (rest.length) return found.concat(rest);
      }
      const v = s.slice(p.inner.a, p.inner.b);
      if (secretLike(v) || (explicit && hasASCIIAlnum(v) && words === 0)) found.push(p.inner);
      return found;
    }
    const [start, end, nextPos] = valueSpan(s, pos);
    let next = nextPos;
    const v = s.slice(start, end);
    if (countWord(v)) {
      counting = true; // "token 用量：4096"
    } else if (v === '' || !hasASCIIAlnum(v)) {
      // A Chinese word ("密码后继续", "令牌为空") or a lone symbol.
    } else if (kw.endsWith('token') && isNumber(v) && (counting || isCount(v))) {
      return found; // a count: Token：12,345, token 用量 4096, token: 300
    } else if (explicit && (words === 0 || secretLike(v))) {
      return found.concat({ a: start, b: end });
    } else if (secretLike(v)) {
      found.push({ a: start, b: end });
    }
    if (next === pos) next = pos + runeSize(s, pos);
    pos = next; explicit = false;
  }
  return found;
}

function paren(s, pos) {
  const open = runeAt(s, pos);
  const closer = open === '（' ? '）' : ')';
  const from = pos + open.length;
  const end = lineEnd(s, from);
  const e = indexOfBefore(s, closer, from, end);
  if (e < 0) return null;
  const inner = { a: from, b: e };
  return { inner, after: e + closer.length };
}

const isCount = (v) => v.includes(',') || v.length <= 3;

function countContext(s, a) {
  let start = a;
  while (start > 0) {
    const c = s.charCodeAt(start - 1);
    if (c === 10 || c === 13) break;
    start--;
  }
  const line = s.slice(start, a).toLowerCase();
  return COUNT_WORDS.some((w) => line.includes(w));
}

const countWord = (v) => COUNT_WORDS.some((w) => w.toLowerCase() === v.toLowerCase());

function skipSpaces(s, i) {
  while (i < s.length && (s[i] === ' ' || s[i] === '\t')) i++;
  return i;
}

function skipConnectors(s, pos, flag, explicit) {
  while (pos < s.length) {
    if (s[pos] === ' ' || s[pos] === '\t') {
      pos++;
      if (flag) explicit = true;
      continue;
    }
    const c = CONNECTORS.find((x) => s.startsWith(x, pos));
    if (c) { pos += c.length; explicit = true; continue; }
    if (hasWord(s, pos, 'is')) { pos += 2; explicit = true; continue; }
    return [pos, explicit];
  }
  return [pos, explicit];
}

const connectorAt = (s, pos) => CONNECTORS.some((c) => s.startsWith(c, pos)) || hasWord(s, pos, 'is');

const hasWord = (s, pos, w) => s.length > pos + w.length && s.slice(pos, pos + w.length).toLowerCase() === w && (s[pos + w.length] === ' ' || s[pos + w.length] === '\t');

const CLOSERS = { '`': '`', "'": "'", '"': '"', '「': '」', '『': '』', '“': '”', '‘': '’' };

// internal/redact headerValue (BG434-01): a known scheme word stays and one
// token68 credential after it is masked alone; anything else up to the
// value's end, which is the quote it is written in or the end of the line.
const AUTH_SCHEME = /^(?:bearer|basic|digest|negotiate|ntlm|token|apikey|aws4-hmac-sha256)[ \t]+/i;
const TOKEN68 = /^[A-Za-z0-9._~+/-]+=*/;
function headerValue(s, a, p) {
  let end = lineEnd(s, p);
  let n = a;
  while (n > 0 && (isAlnum(code(s, n - 1)) || s[n - 1] === '-')) n--;
  let q = '';
  if (p < end && (s[p] === '"' || s[p] === "'")) q = s[p++];
  else if (n > 0 && (s[n - 1] === '"' || s[n - 1] === "'")) q = s[n - 1];
  const i = q ? indexOfBefore(s, q, p, end) : -1;
  if (i >= 0) end = i;
  const slice = s.slice(p, end);
  const m = AUTH_SCHEME.exec(slice);
  if (m && m[0].length < end - p) {
    p += m[0].length;
    const t = p + (TOKEN68.exec(slice.slice(m[0].length))?.[0].length ?? 0);
    if (t > p && (t === end || s[t] === ' ' || s[t] === '\t' || code(s, t) >= 0x80)) return [{ a: p, b: t }];
  }
  return p < end ? [{ a: p, b: end }] : [];
}

const VALUE_STOP_ASCII = new Uint8Array(128);
for (const ch of ' \t"\'`<>)\n\r') VALUE_STOP_ASCII[ch.charCodeAt(0)] = 1;
const VALUE_OPEN_NON_ASCII = '：＝（【「『“‘';

function valueSpan(s, pos) {
  if (pos >= s.length) return [pos, pos, pos];
  const r = runeAt(s, pos);
  const closer = CLOSERS[r];
  if (closer) {
    const inner = pos + r.length;
    const lineLimit = lineEnd(s, inner);
    const e = indexOfBefore(s, closer, inner, lineLimit);
    if (e >= 0) return [inner, e, e + closer.length];
    pos = inner;
  }
  let end = pos;
  while (end < s.length) {
    const c = s.charCodeAt(end);
    if (c < 0x80) {
      if (VALUE_STOP_ASCII[c]) break;
      end++;
      continue;
    }
    const ch = runeAt(s, end);
    if (STOPS.includes(ch) || VALUE_OPEN_NON_ASCII.includes(ch)) break;
    end += ch.length;
  }
  const next = end;
  while (end > pos && '.,;:!?]}'.includes(s[end - 1])) end--; // sentence punctuation after the value stays
  return [pos, end, next];
}

function secretLike(v) {
  if (utf8Len(v) < 6) return false;
  for (let i = 0; i < v.length; i++) {
    const c = code(v, i);
    if ((c >= 48 && c <= 57) || (c >= 0x21 && c <= 0x7e && !isAlnum(c) && !'-_.()[]{}'.includes(v[i]))) return true;
  }
  return false;
}

const isNumber = (v) => /^[0-9]/.test(v) && /^[0-9,._]*$/.test(v);

const hasASCIIAlnum = (v) => /[A-Za-z0-9]/.test(v);

function startsWithDash(s, a) {
  let i = a;
  while (i > 0 && (isAlnum(code(s, i - 1)) || s[i - 1] === '-' || s[i - 1] === '_')) i--;
  return i < a && s[i] === '-';
}

// ---------- rule 2: high-entropy strings ----------

const ENTROPY_CHAR = new Uint8Array(128);
for (let c = 48; c <= 57; c++) ENTROPY_CHAR[c] = 1;
for (let c = 65; c <= 90; c++) ENTROPY_CHAR[c] = 1;
for (let c = 97; c <= 122; c++) ENTROPY_CHAR[c] = 1;
for (const ch of '_+=./-') ENTROPY_CHAR[ch.charCodeAt(0)] = 1;
// internal/redact assignment (BG427-01): a key-length value after a leading
// NAME= is judged alone.
const ASSIGNMENT = /^[A-Za-z_][A-Za-z0-9_.-]*=/;
const NAME_SEGMENT = /^(?:[a-z0-9._-]+|[A-Z]?[a-z][a-z0-9]*(?:[A-Z][a-z0-9]+)*[A-Z]{0,4}(?:\.[a-z0-9]+)?|[A-Z0-9_]{1,12}(?:\.[A-Za-z0-9]+)?|)$/;
const HUMP = /[A-Z]?[a-z0-9]+|[A-Z]+/g;
const UUID = /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/;

function nameLike(seg) {
  if (UUID.test(seg)) return true;
  if (!NAME_SEGMENT.test(seg)) return false;
  const humps = seg.split('.')[0].match(HUMP) || [];
  const short = humps.filter((h) => h.length <= 2).length;
  return humps.length < 3 || short * 3 <= humps.length;
}

function highEntropy(s) {
  const len = s.length;
  if (len < 20) return s;
  const spans = [];
  let p = 0;
  while (p < len) {
    while (p < len) {
      const c = s.charCodeAt(p);
      if (c < 128 && ENTROPY_CHAR[c]) break;
      p++;
    }
    const start = p;
    while (p < len) {
      const c = s.charCodeAt(p);
      if (c >= 128 || !ENTROPY_CHAR[c]) break;
      p++;
    }
    if (p - start < 20) continue;
    let [a, b] = trimRun(s, start, p);
    if (b - a < 20) continue;
    let run = s.slice(a, b);
    if (run.includes('=')) {
      const n = ASSIGNMENT.exec(run);
      if (n) {
        const [va, vb] = trimRun(s, a + n[0].length, b);
        if (vb - va >= 20) {
          a = va;
          b = vb;
          run = s.slice(a, b);
        }
      }
    }
    const firstSlash = s.indexOf('/', a);
    if (firstSlash < 0 || firstSlash >= b) {
      if (random(run)) spans.push({ a, b });
      continue;
    }
    const segs = [];
    // long: a segment of 20+ characters that is not random (a long name)
    // makes the run a path, never one base64 key.
    let names = true, long = false;
    for (let i = a; i <= b;) {
      const slash = s.indexOf('/', i);
      const segEnd = (slash < 0 || slash >= b) ? b : slash;
      const seg = s.slice(i, segEnd);
      const name = nameLike(seg);
      if (seg.length >= 20 && !name) {
        if (random(seg)) segs.push({ a: i, b: segEnd });
        else long = true;
      }
      if (!name) names = false;
      i = segEnd + 1;
    }
    const url = a >= 3 && s.charCodeAt(a - 3) === 58 && s.charCodeAt(a - 2) === 47 && s.charCodeAt(a - 1) === 47;
    if (segs.length) spans.push(...segs);
    else if (!names && !url && !long && random(run)) spans.push({ a, b });
  }
  return maskSpans(s, spans);
}

function trimRun(s, a, b) {
  while (a < b && '._-/'.includes(s[a])) a++;
  while (b > a && '._-/'.includes(s[b - 1])) b--;
  return [a, b];
}

const SHORT_PREFIX = /^[A-Za-z]{1,4}-/;
const PADDED_BASE64 = /^[A-Za-z0-9+/_-]+={1,2}$/;
const ENV_NAME = /^(?:[A-Z][A-Z0-9_]*|[a-z][a-z0-9_]*)=$/;
const HEX = /^[0-9a-fA-F]*$/;

function random(c) {
  const p = c.match(SHORT_PREFIX);
  if (p) {
    const rest = c.slice(p[0].length);
    if (rest.length >= 32 && HEX.test(rest)) return true;
  }
  let upper = 0, lower = 0, digit = 0, other = 0;
  for (let i = 0; i < c.length; i++) {
    const ch = code(c, i);
    if (ch >= 65 && ch <= 90) upper++;
    else if (ch >= 97 && ch <= 122) lower++;
    else if (ch >= 48 && ch <= 57) digit++;
    else other++;
  }
  if (HEX.test(c)) return c.length > 40; // a commit hash is at most 40 hex digits
  if (upper > 0 && lower > 0 && digit > 0) return true;
  if (lower === 0 && other === 0 && upper > 0 && digit > 0) return true; // base32 / AWS-style keys
  // Padded base64 or base64url; a one-case name before a single = is an
  // assignment (NAME_TOKEN=***), not padding (BG403-01).
  return upper + lower > 0 && PADDED_BASE64.test(c) && !ENV_NAME.test(c);
}

// ---------- structural forms ----------

const VALUE = `('[^']*'|"[^"]*"|[^${NS}'"]+)`;
const quoted = (v) => v.length >= 2 && (v[0] === "'" || v[0] === '"') && v[v.length - 1] === v[0];
// Where a bare value's secret ends (BG416-01): at a clause stop, a closing
// curly quote or a Chinese character (「curl -u admin:hunter2，然后重启」);
// the sentence after stays. A secret that starts with a Chinese character
// (-p密码1234) is Chinese itself and runs to the stop (BG446-01).
const HAN = /\p{Script=Han}/u;
function secretEnd(v) {
  const han = !HAN.test(String.fromCodePoint(v.codePointAt(0) ?? 32));
  let i = 0;
  for (const ch of v) {
    if (STOPS.includes(ch) || '”’'.includes(ch) || (han && HAN.test(ch))) return i;
    i += ch.length;
  }
  return i;
}

function maskValue(v) {
  if (quoted(v)) return v[0] + MASK + v[0];
  const i = secretEnd(v);
  return i > 0 ? MASK + v.slice(i) : v;
}

function maskUserPass(v) {
  let q = '', inner = v;
  if (quoted(v)) { q = v[0]; inner = v.slice(1, -1); }
  const i = inner.indexOf(':');
  const pass = inner.slice(i + 1);
  const end = q ? pass.length : secretEnd(pass);
  if (i < 0 || end === 0) return v; // a name only, or no password after the colon
  return q + inner.slice(0, i) + ':' + MASK + pass.slice(end) + q;
}

function maskURLPassword(whole, scheme, rest) {
  let limit = rest.length;
  for (let i = 0; i < rest.length; i++) {
    const c = rest.charCodeAt(i);
    if (c === 63 || c === 35) { limit = i; break; }
  }
  const at = rest.lastIndexOf('@', limit - 1);
  if (at < 0 || limit === 0) return whole;
  const userinfo = rest.slice(0, at);
  const c = userinfo.indexOf(':');
  if (c < 0) return whole;
  const name = userinfo.slice(0, c), pass = userinfo.slice(c + 1);
  if (!pass || name.includes('/')) return whole; // the name may be empty: redis://:pw@host (BG433-01)
  const slash = pass.indexOf('/');
  if (slash >= 0 && /^[0-9]*$/.test(pass.slice(0, slash))) return whole;
  return scheme + name + ':' + MASK + rest.slice(at);
}

const keepPrefix = (whole, prefix, v) => prefix + maskValue(v);
const keepUserPass = (whole, prefix, v) => prefix + maskUserPass(v);
const tool = (names, flag) => new RegExp(`(\\b(?:${names.map(ci).join('|')})\\b[^\\n|&;]*?${S}${flag})${VALUE}`, 'g');

const RE_URL = new RegExp(`\\b([a-z][a-z0-9+.-]*://)([^${NS}'"<>]+)`, 'gi');
const RE_HOOK = /(\/open-apis\/bot\/v2\/hook\/)[\w-]+/g;
const RE_SK = /\bsk-[A-Za-z0-9_-]{16,}/g;
const RE_SLACK = /\bxox[abprs]-[\w-]{10,}/g;
const RE_GIT = /\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_\w{20,}|glpat-[\w-]{20,})/g;
const RE_AKLT = /\bAKLT[A-Za-z0-9_-]{16,}/g;
const RE_AWS = /\b(?:AKIA|ASIA)[0-9A-Z]{16}\b/g;
const RE_JWT = /\beyJ[\w-]{8,}\.[\w-]{8,}\.[\w-]{8,}/g;
const RE_USER = new RegExp(`(${S}(?:-u${S}*|--user(?:${S}+|=)))${VALUE}`, 'g');
const RE_MYSQL = tool(['mysql', 'mysqldump', 'mysqladmin', 'mariadb'], '-p');
const RE_SSHPASS = tool(['sshpass'], `-p${S}*`);
const RE_REDIS = tool(['redis-cli'], `-a${S}*`);
const RE_DOCKER = new RegExp(`(\\b${ci('docker')}${S}+${ci('login')}\\b[^\\n|&;]*?${S}-p${S}*)${VALUE}`, 'g');

function maskStructural(s) {
  if (s.includes('://') && s.includes('@')) s = s.replace(RE_URL, maskURLPassword);
  if (s.includes('/open-apis/bot/v2/hook/')) s = s.replace(RE_HOOK, '$1' + MASK);
  if (s.includes('sk-')) s = s.replace(RE_SK, MASK);
  if (s.includes('xox')) s = s.replace(RE_SLACK, MASK);
  if ((s.includes('gh') && s.includes('_')) || s.includes('github_pat_') || s.includes('glpat-')) s = s.replace(RE_GIT, MASK);
  if (s.includes('AKLT')) s = s.replace(RE_AKLT, MASK);
  if (s.includes('AKIA') || s.includes('ASIA')) s = s.replace(RE_AWS, MASK);
  if (s.includes('eyJ')) s = s.replace(RE_JWT, MASK);
  if (s.includes(':') && (s.includes('-u') || s.includes('--user'))) s = s.replace(RE_USER, keepUserPass);
  const hasDashP = s.includes('-p');
  if (hasDashP) s = s.replace(RE_MYSQL, keepPrefix);
  if (hasDashP) s = s.replace(RE_SSHPASS, keepPrefix);
  if (s.includes('-a')) s = s.replace(RE_REDIS, keepPrefix);
  if (hasDashP) s = s.replace(RE_DOCKER, keepPrefix);
  return s;
}

// A labelled one-time code (otp.go): up to three joiners after the label
// ("验证码是：", BG216-01), then 4–12 letters or digits in up to three "-"
// groups, with a digit or no lower-case letter.
const ONE_TIME_CODE = /code\b/i;
const ONE_TIME = /(验证码|\b(?:verification|one-time|device|user)[ \t]+code\b)((?:[ \t]*(?:[:=：＝]|\bis\b|[是为])){0,3}[ \t]*[「“"']?)([A-Za-z0-9_]+(?:-[A-Za-z0-9_]+){0,2})(-?)/gi;

function maskOneTimeCodes(s) {
  if (!s.includes('验证码') && !ONE_TIME_CODE.test(s)) return s;
  return s.replace(ONE_TIME, (m, label, sep, v, tail) => {
    const n = v.length - (v.match(/[-_]/g) || []).length;
    if (tail || n < 4 || n > 12 || (!/\d/.test(v) && v.toUpperCase() !== v)) return m;
    return label + sep + MASK + tail;
  });
}

// A PEM private key block (maskPEM in redact.go, BG263-01): BEGIN to its
// END, or with no END after it BEGIN and the key lines that follow it.
const PEM_BEGIN = /-----BEGIN [A-Z ]*PRIVATE KEY-----/g;
const PEM_END = /-----END [A-Z ]*PRIVATE KEY-----/g;
const PEM_MASK = '-----BEGIN PRIVATE KEY----- ' + MASK;
const PEM_LINE = 16;
const BASE64 = /^[A-Za-z0-9+/=]*$/;

function maskPEM(s) {
  if (!s.includes('PRIVATE KEY-----')) return s;
  const begins = [...s.matchAll(PEM_BEGIN)];
  if (!begins.length) return s;
  const ends = [...s.matchAll(PEM_END)];
  let out = '', last = 0, e = 0;
  for (const b of begins) {
    if (b.index < last) continue;
    const after = b.index + b[0].length;
    while (e < ends.length && ends[e].index < after) e++;
    out += s.slice(last, b.index) + PEM_MASK;
    last = e < ends.length ? ends[e].index + ends[e][0].length : after + pemBody(s, after);
    if (last === after && s.startsWith(' ' + MASK, last)) last += 1 + MASK.length;
  }
  return out + s.slice(last);
}

// pemBody in redact.go, without the open answer only the terminal reader needs.
function pemBody(s, start = 0) {
  let n = start, body = false, short = false;
  for (let i = start; ;) {
    const br = ['\r\n', '\n', '\\r\\n', '\\n'].find((x) => s.startsWith(x, i));
    if (!br) return n - start;
    const j = i + br.length;
    let end = j;
    while (end < s.length) {
      const c = s.charCodeAt(end);
      if (c === 13 || c === 10 || c === 92) break;
      end++;
    }
    const line = s.slice(j, end);
    const final = end === s.length || (end + 1 === s.length && s.charCodeAt(end) === 13);
    if (line === '') { /* blank */ }
    else if (short) return n - start;
    else if (line.startsWith('Proc-Type:') || line.startsWith('DEK-Info:')) n = end;
    else if (line.length >= PEM_LINE && BASE64.test(line)) { n = end; body = true; }
    else if (BASE64.test(line) && (final || body)) short = !final;
    else return n - start;
    if (final) return n - start;
    i = end;
  }
}

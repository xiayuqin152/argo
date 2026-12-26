import { codePath } from './path-tokens.js';
import { resolveTermPath } from './linkage.js';
import { splitDest, parseLineFragment } from './file-markdown-model.js';

const GIT_REF_NAMESPACE_RE = /^(?:origin|upstream|refs\/heads|refs\/tags)\/[A-Za-z0-9._/-]+$/;
const MIME_TYPE_RE = /^(?:text|application|image|audio|video|multipart|font)\/[a-z0-9.+-]+$/i;
const NPM_SCOPED_PKG_RE = /^@[a-z0-9][a-z0-9._-]*\/[a-z0-9][a-z0-9._-]*$/i;
const JS_REGEX_LITERAL_RE = /^\/(?:[^/\\]|\\.)+\/([dgimsuvy]{1,6})$/;
const INLINE_FORBIDDEN_CHARS_RE = /["'<>|`^$*?\\{};!&,=:\r\n\t]/;
const CLI_CMD_PREFIX_RE = /^(?:git|gh|cat|head|tail|less|more|ls|ll|cd|pwd|cp|mv|rm|mkdir|rmdir|touch|chmod|chown|ln|find|grep|egrep|fgrep|rg|fd|sed|awk|cut|tr|sort|uniq|wc|xargs|curl|wget|ssh|scp|rsync|tar|zip|unzip|gzip|gunzip|npm|npx|pnpm|yarn|bun|node|deno|python\d*|pip\d*|uv|poetry|pytest|go|gofmt|rustc|cargo|swift|swiftc|xcodebuild|clang|gcc|g\+\+|make|cmake|ninja|bazel|gradle|mvn|java|javac|ruby|bundle|gem|php|composer|perl|lua|Rscript|julia|docker|podman|kubectl|helm|terraform|ansible|systemctl|journalctl|brew|apt|apt-get|yum|dnf|pacman|apk|sudo|env|export|source|bash|zsh|sh|fish|echo|printf|test|open|code|vim|nvim|nano)\s/;
const DOMAIN_STRICT_TLD_RE = /^(?:[a-z0-9-]+\.)+(?:com|net|edu|gov|gg|xyz|uk|cn|jp|de|fr)(?:\/|$)/i;
const DOMAIN_PATH_OR_SUB_RE = /^(?:(?:[a-z0-9-]+\.){2,}(?:org|io|dev|ai|app|co|me)(?:\/|$)|(?:[a-z0-9-]+\.)+(?:org|io|dev|ai|app|co|me)\/)/i;
const DYNAMIC_ROUTE_BRACKET_SEG_RE = /^\[(?:\[\.\.\.|\.\.\.|\[)?[A-Za-z0-9_-]+\]?\]$/;

const KNOWN_EXTENSIONLESS_BASENAMES = new Set([
  'Makefile', 'GNUmakefile', 'Dockerfile', 'Containerfile', 'Jenkinsfile',
  'Vagrantfile', 'Procfile', 'Justfile', 'Rakefile', 'Gemfile', 'Brewfile',
  'Podfile', 'Fastfile', 'Caddyfile', 'Tiltfile', 'LICENSE', 'LICENCE',
  'NOTICE', 'README', 'CHANGELOG', 'CONTRIBUTING', 'AUTHORS', 'OWNERS',
  'CODEOWNERS', 'SECURITY', 'COPYING', 'INSTALL', 'NEWS', 'TODO',
]);

function isRegexLiteral(p) {
  const m = JS_REGEX_LITERAL_RE.exec(p);
  if (!m) return false;
  return !(/(.).*\1/.test(m[1]));
}

function isUnderKnownRoot(absPath, source) {
  const roots = [
    source?.cwd,
    source?.home,
    typeof source?.ctx === 'string' && source.ctx.startsWith('root:') ? source.ctx.slice(5) : '',
  ].filter((r) => typeof r === 'string' && r.startsWith('/'));
  for (const r of roots) {
    const clean = r.length > 1 ? r.replace(/\/+$/, '') : r;
    if (absPath === clean || absPath.startsWith(clean === '/' ? '/' : clean + '/')) return true;
  }
  return false;
}

// A transcript's paths belong to the source captured for that message.
// Relative paths need its recorded cwd; the live terminal cwd is unrelated.
export function chatSourceFile(text, source, markdown = false) {
  if (!source?.hostID || !source.ws || !source.ctx) return null;
  let value = String(text);
  let frag = null;
  const hash = value.indexOf('#');
  if (hash >= 0) {
    frag = parseLineFragment(value.slice(hash + 1));
    if (!frag) return null;
    value = value.slice(0, hash);
  }
  if (markdown) {
    const split = splitDest(value);
    if (split) value = split.path;
    else { try { value = decodeURIComponent(value); } catch { return null; } }
  }
  const token = codePath(value);
  if (!token || /^[a-z][\w+.-]*:/i.test(token.path) || token.path.includes('://')) return null;

  const effectiveLine = frag?.line || token.line;
  const effectiveCol = frag?.col || token.col;
  const effectiveEndLine = frag ? frag.endLine : token.endLine;
  const isRelative = !token.path.startsWith('/') && !token.path.startsWith('~/');

  if (!markdown) {
    const p = token.path;
    if (INLINE_FORBIDDEN_CHARS_RE.test(p)) return null;
    if (/\s--?[A-Za-z0-9]/.test(p) || CLI_CMD_PREFIX_RE.test(p) || /^\/(?:usr\/)?s?bin\/\S+\s/.test(p)) return null;
    if (isRegexLiteral(p)) return null;
    if (/[\[\]]/.test(p)) {
      if (!p.includes('/')) return null;
      const badBracket = p.split('/').some((seg) => /[\[\]]/.test(seg) && !DYNAMIC_ROUTE_BRACKET_SEG_RE.test(seg));
      if (badBracket) return null;
    }

    const base = p.split('/').pop() || '';
    const hasFileExt = /[^\s./]\.[A-Za-z][A-Za-z0-9]{0,9}$/.test(base);
    const isDotfile = /^\.[A-Za-z][A-Za-z0-9._-]*$/.test(base);
    const isKnownExtensionless = KNOWN_EXTENSIONLESS_BASENAMES.has(base);
    const hasExplicitRelPrefix = p.startsWith('./') || p.startsWith('../');

    if (/[()]/.test(p) && !hasFileExt && !effectiveLine) return null;
    if (/\s/.test(p) && !hasFileExt && !effectiveLine) return null;

    if (!isRelative) {
      if (p.startsWith('/')) {
        if (!hasFileExt && !isDotfile && !isKnownExtensionless && !effectiveLine) {
          if (!/^\/[^/]+\/.+/.test(p) || !isUnderKnownRoot(p, source)) return null;
        }
      }
    } else {
      if (MIME_TYPE_RE.test(p) || GIT_REF_NAMESPACE_RE.test(p) || NPM_SCOPED_PKG_RE.test(p)) return null;
      if (!hasExplicitRelPrefix && (DOMAIN_STRICT_TLD_RE.test(p) || DOMAIN_PATH_OR_SUB_RE.test(p))) return null;
      if (!hasFileExt && !isDotfile && !isKnownExtensionless && !hasExplicitRelPrefix && !effectiveLine) {
        return null;
      }
    }
  }

  const path = resolveTermPath(token.path, source.cwd, source.home || '');
  if (!path && !isRelative) return null;
  const result = {
    hostID: source.hostID,
    ws: source.ws,
    ctx: source.ctx,
    terminal: source.terminal,
    path: path || '',
    line: effectiveLine,
    column: effectiveCol,
  };
  if (isRelative) result.relPath = token.path;
  if (effectiveEndLine > effectiveLine) result.endLine = effectiveEndLine;
  return result;
}

const PROSE_PATH_TOKEN_RE = /(?:~|\.{1,2})?\/?[A-Za-z0-9_@+\-.]+(?:\/[A-Za-z0-9_@+\-.[\]]+)*(?::\d{1,7}(?::\d{1,5})?(?:[-–]\d{1,7})?|#[Ll]\d{1,7}(?:[Cc]\d{1,5})?(?:[-–][Ll]?\d{1,7}(?:[Cc]\d{1,5})?)?)?/g;
const PROSE_PATH_TAIL_CHAR_RE = /[~./A-Za-z0-9_@+\-[\]:#–]/;

// Hold back a still-growing path-like token at the very end of a streaming text node.
export function settledPathScanText(text) {
  const s = String(text || '');
  let end = s.length;
  while (end > 0 && PROSE_PATH_TAIL_CHAR_RE.test(s[end - 1])) end--;
  return end < s.length ? s.slice(0, end) : s;
}

// Extract verified-only file path candidates from plain prose (excluding calls like `foo.bar()`
// and slash-free bare `a.b` identifiers without a line number unless common doc/config files).
const PROSE_BARE_EXT_ALLOW = new Set([
  'go', 'js', 'mjs', 'cjs', 'ts', 'tsx', 'jsx', 'py', 'rb', 'rs', 'swift', 'kt', 'java', 'c', 'cc', 'cpp', 'h', 'hpp',
  'cs', 'php', 'lua', 'sh', 'bash', 'zsh', 'sql', 'md', 'markdown', 'mdx', 'ipynb', 'json', 'jsonl', 'yaml', 'yml',
  'toml', 'ini', 'cfg', 'conf', 'xml', 'html', 'htm', 'css', 'scss', 'less', 'vue', 'svelte', 'proto', 'graphql',
  'csv', 'tsv', 'txt', 'pdf', 'png', 'jpg', 'jpeg', 'gif', 'webp', 'svg', 'dmg', 'zip', 'wasm',
]);

export function findProsePathCandidates(text, source) {
  const s = String(text || '');
  if (!s || !source?.hostID || !source.ws || !source.ctx) return [];
  const out = [];
  PROSE_PATH_TOKEN_RE.lastIndex = 0;
  let m;
  while ((m = PROSE_PATH_TOKEN_RE.exec(s)) !== null) {
    const start = m.index;
    if (start > 0 && /[A-Za-z0-9_@~/%:]/.test(s[start - 1])) continue;
    let raw = m[0].replace(/[.,;:!?)]+$/, '');
    while (raw.endsWith(']')) {
      const lastSeg = raw.slice(raw.lastIndexOf('/') + 1);
      const opens = (lastSeg.match(/\[/g) || []).length;
      const closes = (lastSeg.match(/\]/g) || []).length;
      if (closes <= opens) break;
      raw = raw.slice(0, -1).replace(/[.,;:!?)]+$/, '');
    }
    if (!raw) continue;
    const end = start + raw.length;
    // Skip function/method calls such as `console.log(` or `path.join(`
    if (s[end] === '(') continue;
    const file = chatSourceFile(raw, source, false);
    if (!file) continue;
    // For bare slash-free tokens without :line/#L (e.g. `console.log`, `v1.0.162`), require a real file extension or dotfile.
    if (!raw.includes('/') && !file.line) {
      const base = (file.relPath || file.path).split('/').pop() || '';
      if (!base.startsWith('.')) {
        const dot = base.lastIndexOf('.');
        const ext = dot > 0 ? base.slice(dot + 1).toLowerCase() : '';
        if (!PROSE_BARE_EXT_ALLOW.has(ext)) continue;
      }
    }
    out.push({ text: raw, start, end, file });
  }
  return out;
}

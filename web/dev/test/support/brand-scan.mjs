// The user-visible name of the daemon is argo and the product is Argo. This
// module finds the old names (loomd, Loom) where a user could read them: in
// the string literals of the shipped Go, Swift and JS sources, in the plist,
// HTML and CSS, in the Agent prompts and in the user documentation. Comments
// and identifiers are never looked at.
//
// guide.test.mjs runs it as a guard. It is a plain scan, so it can be run
// again after every merge of integ:  node web/dev/test/support/brand-scan.mjs
//
// A hit is allowed only by an entry of ALLOWED, and every entry says why the
// old name has to stay there. An entry that matches nothing fails too, so the
// list cannot rot.
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

export const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../../..');

// Whole words only: `argo-loomd`, `X-Loom-Session` and `dev.loom.x` are other
// tokens (hyphen and dot are word characters here), `loomd.log` is checked by
// ALLOWED.
const OLD_NAME = /(?<![\w.-])(?:loomd|Loom)(?![\w-])/g;

// ---- what the old name is still allowed to mean -------------------------------------

// files: which files; re: the exact text (matched against the literal; every
// match is allowed, and nothing else in the literal is); why: required.
export const ALLOWED = [
  {
    files: /^cmd\/loomd\/gateway\.go$/, re: /Description=Loom daemon/g,
    why: 'Only an exact match to the old generated systemd unit may be migrated. Custom units must be preserved.',
  },
  {
    files: /./, re: /\bloomd\.(?:log|pid|exec|launch\.lock)\b/g,
    why: 'state files: the 1.0.9 serve, supervisor and the Mac app read and write them under these names (~/.local/state/loom is kept by decision); renaming would orphan the logs and break takeover of a running old serve',
  },
  {
    files: /./, re: /\bcmd\/loomd\b/g,
    why: 'cmd/loomd is the Go package directory of the program; paths in docs and messages name it as it is',
  },
  {
    files: /./, re: /\bSources\/Loom(?:Kit|Tests)?\b|\bLoomKit\b/g,
    why: 'the Swift module directories mac/Sources/Loom* and the LoomKit module are source-tree names, not renamed',
  },
  {
    files: /./, re: /\bLoom\/(?:audit|domain-cleanup|Layouts|PageState|PageHangs)\b/g,
    why: 'Mac data directories under Application Support/Loom: users have data there (layouts, page state, audit); the bundle id and these paths are kept by decision',
  },
  {
    files: /./, re: /\bLoom Local Signing\b/g,
    why: 'the code-signing identity name: changing it would invalidate the keychain grants of installed apps',
  },
  {
    files: /^mac\/Sources\/LoomKit\/RemoteHint\.swift$/, re: /旧版远程用 loomd /g,
    why: 'the one place that tells a user what to type on a remote that still runs Argo 1.0.9, where the program is called loomd and there is no argo command yet; the Mac needs pairing before it can upgrade that remote',
  },
  {
    files: /^docs\/api\.md$/, re: /^# 后台程序改名为 argo[\s\S]*?(?=\n# |$(?![\s\S]))/gm,
    why: 'the section that documents the rename and its migration has to name the old program, link, unit and pairing prefix',
  },
  {
    files: /^README\.md$/, re: /旧的 `loomd` 安装沿用原状态目录/g,
    why: 'the Linux migration note identifies the former binary name for existing installations',
  },
  {
    files: /^internal\/binname\/binname\.go$/, re: /^loomd$/g,
    why: 'Legacy: the one place that defines the name Argo 1.0.9 gave the binary (recognition and migration use it)',
  },
  {
    files: /^internal\/gateway\/(?:appupdate|upgrade)\.go$|^internal\/appupdate\//, re: /\bloomd\b/g,
    why: 'the key "loomd" of the release manifest.json (and of the upgrade request): old Macs and old remotes read it, so it keeps its name',
  },
  {
    files: /^docs\//, re: /\bloomd\.(?:commit|sha256|size|url)\b/g,
    why: 'the same manifest key, named where the docs describe the fields',
  },
  {
    files: /^internal\/hostres\/[^/]+\.go$|^mac\/Sources\/LoomKit\/HostResources\.swift$/, re: /^loomd$/g,
    why: 'the process kind "loomd" of the host-resources wire format: a 1.0.9 page and Mac read it, so the value is kept (the user sees the label "Argo 服务")',
  },
  {
    files: /^internal\/ide\/ide\.go$/, re: /^Loom$/g,
    why: 'legacyIDEName: the lock files an Argo 1.0.9 serve left in ~/.claude/ide say "Loom"; the stale-lock sweep has to recognise them',
  },
];

// ---- literal extraction --------------------------------------------------------------

// Spans [start, end) of the string literals of Go source.
export function goSpans(src) {
  const spans = [];
  const n = src.length;
  for (let i = 0; i < n; i++) {
    const c = src[i];
    if (c === '/' && src[i + 1] === '/') { const e = src.indexOf('\n', i + 2); if (e < 0) break; i = e; continue; }
    if (c === '/' && src[i + 1] === '*') { const e = src.indexOf('*/', i + 2); i = e < 0 ? n : e + 1; continue; }
    if (c === '"' || c === '`') {
      let j = i + 1;
      for (; j < n; j++) {
        if (c === '"' && src[j] === '\\') { j++; continue; }
        if (src[j] === c) break;
      }
      spans.push([i + 1, j]);
      i = j;
      continue;
    }
    if (c === "'") {
      let j = i + 1;
      for (; j < n; j++) { if (src[j] === '\\') { j++; continue; } if (src[j] === "'") break; }
      i = j;
    }
  }
  return spans;
}

// Spans of the literal text of Swift source: the parts between interpolations
// count, the interpolated code is scanned as code (so a nested literal does).
export function swiftSpans(src) {
  const spans = [];
  const n = src.length;
  const stringAt = (i) => {
    const m = /^(#*)("""|")/.exec(src.slice(i, i + 12));
    return m && (src[i] === '"' || src[i] === '#') ? m : null;
  };
  function code(i, untilParen) {
    let depth = 0;
    while (i < n) {
      const c = src[i];
      if (c === '/' && src[i + 1] === '/') { const e = src.indexOf('\n', i); i = e < 0 ? n : e; continue; }
      if (c === '/' && src[i + 1] === '*') {
        let level = 1, j = i + 2;
        while (j < n && level) {
          if (src[j] === '/' && src[j + 1] === '*') { level++; j += 2; } else if (src[j] === '*' && src[j + 1] === '/') { level--; j += 2; } else j++;
        }
        i = j;
        continue;
      }
      if (untilParen) {
        if (c === '(') depth++;
        else if (c === ')') { if (depth === 0) return i; depth--; }
      }
      const m = stringAt(i);
      if (m) {
        const hashes = m[1], multi = m[2] === '"""';
        const close = (multi ? '"""' : '"') + hashes;
        const esc = '\\' + hashes;
        let j = i + m[0].length, seg = j;
        while (j < n) {
          if (src.startsWith(esc + '(', j)) {
            spans.push([seg, j]);
            const end = code(j + esc.length + 1, true);
            j = end + 1;
            seg = j;
            continue;
          }
          if (!hashes && src[j] === '\\') { j += 2; continue; }
          if (hashes && src.startsWith(esc, j)) { j += esc.length + 1; continue; }
          if (src.startsWith(close, j)) break;
          j++;
        }
        spans.push([seg, j]);
        i = j + close.length;
        continue;
      }
      i++;
    }
    return i;
  }
  code(0, false);
  return spans;
}

// Spans of the string and template literals of JS source (regex literals are
// skipped by the usual "what came before" rule).
export function jsSpans(src) {
  const spans = [];
  const n = src.length;
  function code(i, untilBrace) {
    let depth = 0, prev = '';
    while (i < n) {
      const c = src[i];
      if (c === '/' && src[i + 1] === '/') { const e = src.indexOf('\n', i); i = e < 0 ? n : e; continue; }
      if (c === '/' && src[i + 1] === '*') { const e = src.indexOf('*/', i + 2); i = e < 0 ? n : e + 2; continue; }
      if (untilBrace) {
        if (c === '{') depth++;
        else if (c === '}') { if (depth === 0) return i; depth--; }
      }
      if (c === '"' || c === "'") {
        let j = i + 1;
        for (; j < n; j++) { if (src[j] === '\\') { j++; continue; } if (src[j] === c || src[j] === '\n') break; }
        spans.push([i + 1, j]);
        i = j + 1; prev = '"';
        continue;
      }
      if (c === '`') {
        let j = i + 1, seg = j;
        while (j < n) {
          if (src[j] === '\\') { j += 2; continue; }
          if (src[j] === '$' && src[j + 1] === '{') {
            spans.push([seg, j]);
            const end = code(j + 2, true);
            j = end + 1; seg = j;
            continue;
          }
          if (src[j] === '`') break;
          j++;
        }
        spans.push([seg, j]);
        i = j + 1; prev = '"';
        continue;
      }
      if (c === '/' && (prev === '' || '(,=:[!&|?{};+-*%<>~^'.includes(prev) || /(?:return|typeof|case|of|in)$/.test(src.slice(Math.max(0, i - 8), i).trimEnd()))) {
        let j = i + 1, cls = false;
        for (; j < n; j++) {
          if (src[j] === '\\') { j++; continue; }
          if (src[j] === '[') cls = true; else if (src[j] === ']') cls = false;
          else if ((src[j] === '/' && !cls) || src[j] === '\n') break;
        }
        i = j + 1; prev = ')';
        continue;
      }
      if (!/\s/.test(c)) prev = c;
      i++;
    }
    return i;
  }
  code(0, false);
  return spans;
}

// Text with comments blanked, for HTML and CSS (their copy is the text).
function withoutComments(src, kind) {
  const re = kind === 'html' ? /<!--[\s\S]*?-->/g : /\/\*[\s\S]*?\*\//g;
  return src.replace(re, (m) => m.replace(/[^\n]/g, ' '));
}

// ---- what is scanned -----------------------------------------------------------------

const SKIP_DIRS = new Set(['node_modules', 'testdata', 'vendor', '.git', '.build', 'reference']);

export function filesUnder(rel, exts, { skipTests = true, out = [] } = {}) {
  const abs = path.join(REPO, rel);
  if (!fs.existsSync(abs)) return out;
  for (const d of fs.readdirSync(abs, { withFileTypes: true })) {
    const child = path.join(rel, d.name);
    if (d.isDirectory()) {
      if (!SKIP_DIRS.has(d.name)) filesUnder(child, exts, { skipTests, out });
    } else if (exts.includes(path.extname(d.name)) && !(skipTests && /_test\.go$|Tests?\.swift$/.test(d.name))) {
      out.push(child.split(path.sep).join('/'));
    }
  }
  return out;
}

// [file, how to read it]. `spans` files are read literal by literal; `text`
// files whole (their prose is the copy).
export function sources() {
  const spans = (files, fn) => files.map((f) => [f, fn]);
  const text = (files, kind) => files.map((f) => [f, kind]);
  return [
    ...spans([...filesUnder('internal', ['.go']), ...filesUnder('cmd', ['.go']), ...filesUnder('.', ['.go']).filter((f) => !f.includes('/'))], goSpans),
    ...spans(filesUnder('mac/Sources', ['.swift']), swiftSpans),
    ...spans([...filesUnder('web/js', ['.js']), ...filesUnder('vscode-ext', ['.js']).filter((f) => !f.includes('/test/'))], jsSpans),
    ...text(['web/index.html'].filter((f) => fs.existsSync(path.join(REPO, f))), 'html'),
    ...text(filesUnder('web/css', ['.css']), 'css'),
    ...text(['mac/Resources/Info.plist'].filter((f) => fs.existsSync(path.join(REPO, f))), 'plain'),
    ...text(['vscode-ext/loom-bridge/package.json', 'vscode-ext/loom-bridge/package.nls.json'].filter((f) => fs.existsSync(path.join(REPO, f))), 'plain'),
    // the Agent prompts and the argo-cli reference
    ...text(filesUnder('internal/argocli/skills', ['.md', '.txt']), 'plain'),
    ...text(filesUnder('skills', ['.md']), 'plain'),
    // user documentation; docs/reference/ is kept as the record it is
    ...text(['README.md', ...filesUnder('docs', ['.md']), ...filesUnder('web/docs', ['.md'])].filter((f) => fs.existsSync(path.join(REPO, f))), 'plain'),
  ];
}

function literals(file, how) {
  const src = fs.readFileSync(path.join(REPO, file), 'utf8');
  if (typeof how === 'function') return how(src).map(([a, b]) => ({ at: a, text: src.slice(a, b), src }));
  const body = how === 'plain' ? src : withoutComments(src, how);
  return [{ at: 0, text: body, src: body }];
}

// Every use of the old names, minus what ALLOWED says may stay. `used` gets
// the ALLOWED entries that allowed something.
export function scan(used = new Set()) {
  const found = [];
  for (const [file, how] of sources()) {
    for (const lit of literals(file, how)) {
      OLD_NAME.lastIndex = 0;
      const hits = [...lit.text.matchAll(OLD_NAME)];
      if (!hits.length) continue;
      const covered = [];
      ALLOWED.forEach((entry, idx) => {
        if (!entry.files.test(file)) return;
        for (const m of lit.text.matchAll(new RegExp(entry.re.source, entry.re.flags.includes('g') ? entry.re.flags : entry.re.flags + 'g'))) {
          covered.push([m.index, m.index + m[0].length, idx]);
        }
      });
      for (const h of hits) {
        const hit = covered.find(([a, b]) => a <= h.index && h.index + h[0].length <= b);
        if (hit) { used.add(hit[2]); continue; }
        const line = lit.src.slice(0, lit.at + h.index).split('\n').length;
        found.push({ file, line, word: h[0], context: lit.text.slice(Math.max(0, h.index - 30), h.index + 40).replace(/\s+/g, ' ') });
      }
    }
  }
  return found;
}

export function unusedAllowances(used) {
  return ALLOWED.map((e, i) => [e, i]).filter(([, i]) => !used.has(i)).map(([e]) => e);
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const used = new Set();
  const found = scan(used);
  for (const f of found) console.log(`${f.file}:${f.line}: ${f.word}  …${f.context}…`);
  for (const e of unusedAllowances(used)) console.log(`unused allowance: ${e.files} ${e.re}`);
  console.log(`${found.length} use(s) of the old names`);
  process.exit(found.length ? 1 : 0);
}

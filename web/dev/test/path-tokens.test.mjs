import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { createRequire } from 'node:module';
import { findPathTokens } from '../../js/linkage.js';

// FT85-01: the page and loom-bridge share one rule set. loomd embeds web/ and
// the extension separately, so the two files must stay byte-identical.
test('web and loom-bridge path-tokens.js are one file', () => {
  const web = fs.readFileSync(new URL('../../js/path-tokens.js', import.meta.url));
  const bridgeFile = new URL('../../../vscode-ext/loom-bridge/path-tokens.js', import.meta.url);
  assert.ok(web.equals(fs.readFileSync(bridgeFile)), 'copy vscode-ext/loom-bridge/path-tokens.js to web/js/');
  const bridge = createRequire(import.meta.url)(bridgeFile.pathname);
  const text = 'see `internal/a.go:5` and web/js/usage.js:176';
  assert.deepEqual(bridge.findPathTokens(text), findPathTokens(text));
});

test('path tokens preserve raw boundaries and the existing display/path fields', () => {
  for (const [source, visible, raw, path, line, col] of [
    ['src/a.js...', 'src/a.js', 'src/a.js...', 'src/a.js', 0, 0],
    ['./目录/𐐀.go..', './目录/𐐀.go', './目录/𐐀.go..', './目录/𐐀.go', 0, 0],
    ['src/a.go:12:3', 'src/a.go:12:3', 'src/a.go:12:3', 'src/a.go', 12, 3],
    ['`src/a.js...`', 'src/a.js...', 'src/a.js...', 'src/a.js...', 0, 0],
    ['"/仓库/中文 文件.go:12:3"', '/仓库/中文 文件.go:12:3', '/仓库/中文 文件.go:12:3', '/仓库/中文 文件.go', 12, 3],
    ['[代码](src/a%20b.js:7)', 'src/a%20b.js:7', 'src/a%20b.js:7', 'src/a b.js', 7, 0],
  ]) {
    const text = '看😀 ' + source + ' tail', start = text.indexOf(visible);
    const [token] = findPathTokens(text);
    assert.deepEqual(token, { text: visible, start, end: start + visible.length, rawEnd: start + raw.length, path, line, col }, source);
    assert.equal(text.slice(token.start, token.end), visible);
    assert.equal(text.slice(token.start, token.rawEnd), raw);
  }
});

test('codePath: a whole code span with an optional line range', () => {
  const { codePath } = globalThis.loomPathTokens;
  for (const [text, want] of [
    ['internal/agent/state/stuck.go:57-67', ['internal/agent/state/stuck.go', 57, 67]],
    ['web/js/usage.js:176', ['web/js/usage.js', 176, 176]],
    ['/仓库/中文 文件.go:12:3', ['/仓库/中文 文件.go', 12, 12]],
    ['README.md', ['README.md', 0, 0]],
    ['a.go:5:3-9', null], ['a.go:9-3', null], ['go test ./...', null], ['README', null],
    ['https://h/a.go:3', null], ['//h/a.go', null], ['a.go\n:3', null], ['./', null],
  ]) {
    const p = codePath(text);
    assert.deepEqual(p && [p.path, p.line, p.endLine], want, text);
  }
});

test('VSC-03: CONSTRUCT matches paired delimiters, preserves apostrophes/CJK quotes/bracketed routes, and runs in O(N)', () => {
  // Contractions and possessives must not swallow paths or Markdown links between them.
  const prose = "It's in src/app.go:12 and doesn't break [guide](docs/readme.md:3) or user's config.json";
  assert.deepEqual(
    findPathTokens(prose).map((t) => [t.path, t.line, prose.slice(t.start, t.end)]),
    [
      ['src/app.go', 12, 'src/app.go:12'],
      ['docs/readme.md', 3, 'docs/readme.md:3'],
      ['config.json', 0, 'config.json'],
    ],
  );
  // Plural possessive followed by another apostrophe must not pair either.
  const plural = "users' src/u.go and admin's web/a.js";
  assert.deepEqual(findPathTokens(plural).map((t) => t.path), ['src/u.go', 'web/a.js']);

  // Matched per-delimiter quotes: inner mismatched quotes stay literal, unmatched delimiter does not swallow.
  const mixed = `see "src/don't fail.go:4", \`pkg/a"b.go:7\`, 'dir/x\`y.go:2' and "unclosed src/ok.go`;
  assert.deepEqual(
    findPathTokens(mixed).map((t) => [t.path, t.line, mixed.slice(t.start, t.end)]),
    [
      ['src/don\'t fail.go', 4, 'src/don\'t fail.go:4'],
      ['pkg/a"b.go', 7, 'pkg/a"b.go:7'],
      ['dir/x`y.go', 2, 'dir/x`y.go:2'],
      ['src/ok.go', 0, 'src/ok.go'],
    ],
  );

  // CJK-adjacent single-quoted paths still match.
  const cjk = "看'src/中文 路径.go:9'和'README.md'吧";
  assert.deepEqual(
    findPathTokens(cjk).map((t) => [t.path, t.line, cjk.slice(t.start, t.end)]),
    [
      ['src/中文 路径.go', 9, 'src/中文 路径.go:9'],
      ['README.md', 0, 'README.md'],
    ],
  );

  // Bracketed route paths (e.g. Next.js dynamic routes) work in quotes and Markdown links.
  const routes = 'edit `app/[id]/page.tsx:15`, "app/[slug]/route.ts", and [page](app/[id]/layout.tsx:8)';
  assert.deepEqual(
    findPathTokens(routes).map((t) => [t.path, t.line, routes.slice(t.start, t.end)]),
    [
      ['app/[id]/page.tsx', 15, 'app/[id]/page.tsx:15'],
      ['app/[slug]/route.ts', 0, 'app/[slug]/route.ts'],
      ['app/[id]/layout.tsx', 8, 'app/[id]/layout.tsx:8'],
    ],
  );

  // Markdown link with optional title and angle-bracket destination keeps accurate offsets.
  const md = '[doc](<docs/a b.md:4> "title") and ![img](assets/pic.png "pic")';
  assert.deepEqual(
    findPathTokens(md).map((t) => [t.path, t.line, md.slice(t.start, t.end)]),
    [
      ['docs/a b.md', 4, 'docs/a b.md:4'],
      ['assets/pic.png', 0, 'assets/pic.png'],
    ],
  );

  // Strictly linear-time on pathological 50 KB inputs (no O(N^2) backtracking).
  for (const [label, input] of [
    ['50KB open brackets', '['.repeat(50_000)],
    ['50KB unclosed markdown link', '[a]('.repeat(12_500)],
    ['50KB unclosed angle dest', '[a](<'.repeat(10_000)],
  ]) {
    const t0 = performance.now();
    const res = findPathTokens(input);
    const ms = performance.now() - t0;
    assert.deepEqual(res, [], label);
    assert.ok(ms < 500, `${label} took ${ms.toFixed(1)}ms (expected linear time < 500ms)`);
  }
});

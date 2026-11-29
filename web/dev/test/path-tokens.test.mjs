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

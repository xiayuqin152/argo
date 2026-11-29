// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  selectionReference, fileReference, bracketed, stripPasteMarkers, wrapFor, wantsBracket, refPath, referenceFor, findPathTokens, findUrls,
  resolveTermPath, pickTarget, pasteMatchesSelection, pasteDecision, pasteGuard, pasteLarge, PASTE_CONFIRM_BYTES,
  findCommitTokens,
} from '../../js/linkage.js';

test('reference format: multi-line, relative to cwd', () => {
  const s = selectionReference({ path: '/r/api/main.go', cwd: '/r/api', startLine: 3, endLine: 5, language: 'go', code: 'a\nb\nc' });
  assert.equal(s, 'main.go:3-5\n```go\na\nb\nc\n```\n');
  assert.equal(bracketed(s), '\x1b[200~main.go:3-5\n```go\na\nb\nc\n```\n\x1b[201~');
});
test('reference format: single line, absolute when outside cwd', () => {
  assert.equal(selectionReference({ path: '/r/web/a.js', cwd: '/r/api', startLine: 7, endLine: 7, language: 'javascript', code: 'x()' }),
    '/r/web/a.js:7\n```javascript\nx()\n```\n');
});
test('reference fence grows when code contains a fence', () => {
  const s = selectionReference({ path: '/a/R.md', cwd: '/a', startLine: 1, endLine: 2, language: 'markdown', code: '```js\n```' });
  assert.ok(s.includes('````markdown\n```js\n```\n````'));
});
test('file reference', () => {
  assert.equal(fileReference('/r/api/x/y.go', '/r/api'), '@x/y.go ');
  assert.equal(fileReference('/elsewhere/y.go', '/r/api'), '@/elsewhere/y.go ');
  assert.equal(refPath('/r/apix/y', '/r/api'), '/r/apix/y');
});
test('bridge send message → reference; path only → @path', () => {
  const m = { type: 'send', path: '/r/api/x.go', startLine: 2, endLine: 4, text: 'a\nb\nc\n', language: 'go' };
  assert.equal(referenceFor(m, '/r/api'), 'x.go:2-4\n```go\na\nb\nc\n```\n');
  assert.equal(referenceFor({ type: 'send', path: '/r/api/x.go' }, '/r/api'), '@x.go ');
  assert.equal(referenceFor({ type: 'send', path: '/r/api/x.go', text: '' }, '/r'), '@api/x.go ');
  assert.equal(referenceFor({ type: 'send' }, '/r'), '');
});
test('bracketed paste: a shell only in mode 2004; an agent for every multi-line text (v1.10)', () => {
  assert.equal(wrapFor('x', { agent: false, bracketedMode: true }), '\x1b[200~x\x1b[201~');
  assert.equal(wrapFor('a\nb', { agent: false, bracketedMode: false }), 'a\nb');
  assert.equal(wrapFor('a\nb', { agent: true, bracketedMode: false }), '\x1b[200~a\nb\x1b[201~');
  assert.equal(wrapFor('@a.go ', { agent: true, bracketedMode: false }), '@a.go ');
  assert.ok(wantsBracket('x\r', { agent: true }) && !wantsBracket('x', { agent: true }));
});
test('paste matches the latest selection ignoring surrounding whitespace and CRLF', () => {
  const sel = { path: '/r/a.go', startLine: 1, endLine: 2, text: '  foo()\nbar()\n', language: 'go' };
  assert.ok(pasteMatchesSelection('foo()\r\nbar()', sel));
  assert.ok(pasteMatchesSelection('\n  foo()\nbar()  \n', sel));
  assert.ok(!pasteMatchesSelection('foo()\nbaz()', sel));
  assert.ok(!pasteMatchesSelection('   ', { text: '  ' }));
  assert.ok(!pasteMatchesSelection('x', null));
});
test('paste decision: agent + matching → bracketed reference; agent multi-line → bracketed; otherwise null', () => {
  const sel = { path: '/r/api/a.go', startLine: 3, endLine: 3, text: 'x := 1', language: 'go' };
  assert.equal(pasteDecision('x := 1', sel, { agent: true, cwd: '/r/api', bracketedMode: false }), '\x1b[200~a.go:3\n```go\nx := 1\n```\n\x1b[201~');
  assert.equal(pasteDecision('line 1\nline 2', sel, { agent: true, cwd: '/r/api', bracketedMode: false }), '\x1b[200~line 1\rline 2\x1b[201~');
  assert.equal(pasteDecision('line 1\nline 2', sel, { agent: true, cwd: '/r/api', bracketedMode: true }), null, 'xterm brackets it itself in 2004 mode');
  assert.equal(pasteDecision('line 1\nline 2', sel, { agent: false, cwd: '/r/api', bracketedMode: false }), null);
  assert.equal(pasteDecision(' x := 1 ', sel, { agent: true, cwd: '/r/api', bracketedMode: true }), '\x1b[200~a.go:3\n```go\nx := 1\n```\n\x1b[201~');
  assert.equal(pasteDecision('x := 1', sel, { agent: false, cwd: '/r/api' }), null);
  assert.equal(pasteDecision('other', sel, { agent: true, cwd: '/r/api' }), null);
});
test('paste guard (FT59-01): only a plain terminal without 2004, outside the alternate screen, with the switch on', () => {
  const plain = { agent: false, bracketedMode: false, alternate: false, guard: true };
  const two = 'echo a\necho b\n';
  assert.ok(pasteGuard(two, plain));
  for (const off of [{ agent: true }, { bracketedMode: true }, { alternate: true }, { guard: false }]) {
    assert.equal(pasteGuard(two, { ...plain, ...off }), null, JSON.stringify(off));
  }
  // Only a trailing newline: pasted without it, no question.
  for (const s of ['ls -la\n', 'ls -la\r\n', 'ls -la\r']) assert.deepEqual(pasteGuard(s, plain), { trim: 'ls -la', runs: [plain] }, JSON.stringify(s));
  assert.equal(pasteGuard('ls -la', plain), null);
  // One trailing newline is forgiven; a second one is a (blank) line that runs.
  assert.equal(pasteGuard('ls\n\n', plain).lines, 2);
});
test('paste guard (BG126-01): every broadcast target is judged by its own mode', () => {
  const src = { name: 'zsh', agent: false, bracketedMode: true, alternate: false, guard: true };
  const ssh1 = { name: 'srv-1', bracketedMode: false }, ssh2 = { name: 'srv-2', bracketedMode: false };
  const local = { name: 'zsh-2', bracketedMode: true }, vim = { name: 'vim', bracketedMode: false, alternate: true };
  // The source brackets the paste itself, yet two of its three receivers would run it.
  const g = pasteGuard('a\nb\n', src, [ssh1, local, ssh2]);
  assert.equal(g.lines, 2);
  assert.deepEqual(g.runs.map((p) => p.name), ['srv-1', 'srv-2']);
  assert.deepEqual(pasteGuard('rm -rf build\n', src, [ssh1]), { trim: 'rm -rf build', runs: [ssh1] });
  // Nobody runs it: no question, nothing changed.
  assert.equal(pasteGuard('a\nb\n', src, [local, vim]), null);
  // The source itself is listed first when it runs the lines too.
  assert.deepEqual(pasteGuard('a\nb', { ...src, bracketedMode: false }, [ssh1]).runs.map((p) => p.name), ['zsh', 'srv-1']);
  // The switch and an Agent source still turn the guard off for everyone.
  assert.equal(pasteGuard('a\nb', { ...src, guard: false }, [ssh1]), null);
  assert.equal(pasteGuard('a\nb', { ...src, agent: true }, [ssh1]), null);
});
test('paste guard: line count, a cut preview and the one-line form', () => {
  const plain = { guard: true };
  const g = pasteGuard('a\r\nb\rc\nd\ne\nf\n', plain);
  assert.equal(g.lines, 6);
  assert.deepEqual(g.preview, ['a', 'b', 'c', 'd', 'e']);
  // Cut by code points: a CJK / astral character at the cut stays whole.
  const long = '中'.repeat(119) + '😀😀';
  assert.equal(pasteGuard(long + '\nx', plain).preview[0], '中'.repeat(119) + '😀…');
  // Continuations and indentation fold into one runnable line; blank lines vanish.
  assert.equal(pasteGuard('docker run \\\n  --rm \\\n\n  img *.log [a]?\n', plain).oneLine, 'docker run --rm img *.log [a]?');
});
test('terminal path tokens', () => {
  const t = findPathTokens('error at src/app.js:12:5: boom, see ./README.md and https://x.com/a/b.js 1.2.3 internal/billing/invoice.go:9.');
  assert.deepEqual(t.map((x) => [x.path, x.line, x.col]), [['src/app.js', 12, 5], ['./README.md', 0, 0], ['internal/billing/invoice.go', 9, 0]]);
  assert.equal(t[0].start, 9);
  assert.deepEqual(findPathTokens('foo bar 42').length, 0);
});
test('resolve terminal paths', () => {
  assert.equal(resolveTermPath('../web/a.js', '/r/api', '/h'), '/r/web/a.js');
  assert.equal(resolveTermPath('~/x/y', '/r', '/h'), '/h/x/y');
  assert.equal(resolveTermPath('~/x/y', '/r', null), null);
  assert.equal(resolveTermPath('/abs/p', '/r', '/h'), '/abs/p');
});
test('target terminal: last focused agent first', () => {
  assert.equal(pickTarget([{ id: 'a' }, { id: 'b', agent: true }]).id, 'b');
  assert.equal(pickTarget([{ id: 'a' }, { id: 'b' }]).id, 'a');
  assert.equal(pickTarget([{ id: 'b', agent: true, alive: false }, { id: 'a' }]).id, 'a');
  assert.equal(pickTarget([]), null);
});
test('terminal URLs', () => {
  assert.deepEqual(findUrls('see https://example.com/a?b=1). and http://x.y/z,').map((u) => u.url), ['https://example.com/a?b=1', 'http://x.y/z']);
  assert.deepEqual(findUrls('see HTTP://Example.TEST/UP%2F?x=%2F#F and HTTPS://Example.TEST/Y').map((u) => u.url), ['HTTP://Example.TEST/UP%2F?x=%2F#F', 'HTTPS://Example.TEST/Y']);
});

test('terminal URLs preserve the untrimmed match boundary', () => {
  const text = 'see https://a.test/x), next';
  const [u] = findUrls(text);
  assert.equal(text.slice(u.start, u.end), 'https://a.test/x');
  assert.equal(text.slice(u.start, u.rawEnd), 'https://a.test/x),');
  assert.equal(text[u.rawEnd], ' ');
});

test('terminal URLs stop at CJK / full-width punctuation (TM-01)', () => {
  const urls = (t) => findUrls(t).map((u) => u.url);
  // the backlog's measured cases
  assert.deepEqual(urls('服务已启动：http://localhost:3000/，请打开'), ['http://localhost:3000/']);
  assert.deepEqual(urls('打开 http://127.0.0.1:8080。'), ['http://127.0.0.1:8080']);
  assert.deepEqual(urls('见 https://example.com/a（文档）'), ['https://example.com/a']);
  assert.deepEqual(urls('“https://x.com/a”'), ['https://x.com/a']);
  assert.deepEqual(urls('https://en.wikipedia.org/wiki/Foo_(bar)'), ['https://en.wikipedia.org/wiki/Foo_(bar)']);
  // more full-width / CJK punctuation
  for (const p of ['；', '：', '！', '？', '、', '】', '」', '』', '》', '’', '…', '）', '—', '\u3000']) {
    assert.deepEqual(urls(`见http://a.test/x${p}后文`), ['http://a.test/x'], p);
  }
  assert.deepEqual(urls('【http://a.test/p?q=1】'), ['http://a.test/p?q=1']);
  assert.deepEqual(urls('「http://a.test/」和『https://b.test/』'), ['http://a.test/', 'https://b.test/']);
  // offsets still index the original text
  const t = '地址：http://localhost:5173/app，好了';
  const [u] = findUrls(t);
  assert.equal(t.slice(u.start, u.end), 'http://localhost:5173/app');
  // CJK letters inside a decoded URL are kept
  assert.deepEqual(urls('看 https://zh.wikipedia.org/wiki/中文 吧'), ['https://zh.wikipedia.org/wiki/中文']);
  // bracket pairing
  assert.deepEqual(urls('(see https://en.wikipedia.org/wiki/Foo_(bar))'), ['https://en.wikipedia.org/wiki/Foo_(bar)']);
  assert.deepEqual(urls('(https://example.com/a)'), ['https://example.com/a']);
  assert.deepEqual(urls('[link](https://example.com/b)'), ['https://example.com/b']);
  assert.deepEqual(urls('https://en.wikipedia.org/wiki/Foo_(bar).'), ['https://en.wikipedia.org/wiki/Foo_(bar)']);
  assert.deepEqual(urls('https://a.test/x?arr[0]=1]'), ['https://a.test/x?arr[0]=1']);
  assert.deepEqual(urls('{"u":"https://a.test/y"}'), ['https://a.test/y']);
  assert.deepEqual(urls('https://a.test/z),'), ['https://a.test/z']);
  // ASCII trailing punctuation unchanged
  assert.deepEqual(urls('go to https://a.test/q?x=1!'), ['https://a.test/q?x=1']);
});

test('reply paths retain Markdown/quoted spaces, Unicode, locations and source offsets', () => {
  const text = '看 `/仓库/中文 文件.go:12:3`、[代码](<src/中文 文件.js:7:2>) 和 [编码](src/a%20b.ts:8) ./相对/结果.py:4。';
  const tokens = findPathTokens(text);
  assert.deepEqual(tokens.map((t) => [t.path, t.line, t.col]), [
    ['/仓库/中文 文件.go', 12, 3], ['src/中文 文件.js', 7, 2], ['src/a b.ts', 8, 0], ['./相对/结果.py', 4, 0],
  ]);
  for (const t of tokens) assert.equal(text.slice(t.start, t.end), t.text);
});

test('URI targets, their labels and fragments never become file operations', () => {
  for (const text of [
    'https://example.com/src/a.js:3#../private.go', '//host/src/a.js', 'file:///tmp/a.go',
    '`javascript:/tmp/a.js`', 'data:text/plain,/tmp/a.go', 'mailto:me@host/src/a.js', 'custom:src/a.go',
    '[src/label.go](https://host/src/a.go)', '[x](javascript%3A/tmp/a.go)', '[x](%2F%2Fhost/src/a.go)', '[x](src/a%ZZ.go)',
  ]) assert.deepEqual(findPathTokens(text), [], text);
  assert.deepEqual(findPathTokens('src/a.go:12:5').map((t) => [t.path, t.line, t.col]), [['src/a.go', 12, 5]]);
});

test('unknown cwd never resolves a relative path against the filesystem root', () => {
  for (const cwd of [null, undefined, '', 'relative']) assert.equal(resolveTermPath('src/a.go', cwd, '/home/u'), null);
  assert.equal(resolveTermPath('/tmp/a.go', null), '/tmp/a.go');
  assert.equal(resolveTermPath('~/a.go', null, '/home/u'), '/home/u/a.go');
});

test('paste markers inside the text cannot end a bracketed paste early (audit #9)', () => {
  assert.equal(stripPasteMarkers('a\x1b[201~rm -rf ~\r'), 'arm -rf ~\r');
  assert.equal(stripPasteMarkers('\x1b[2\x1b[201~01~x'), 'x'); // removal must not join a new marker
  assert.equal(stripPasteMarkers('plain 中文\n'), 'plain 中文\n');
  assert.equal(bracketed('a\x1b[201~b\x1b[200~c'), '\x1b[200~abc\x1b[201~');
  assert.equal(wrapFor('x\x1b[201~y', { bracketedMode: true }), '\x1b[200~xy\x1b[201~');
});

// TM-07: over 1 MiB a paste asks first whatever the modes (lines are FT59-01's pasteGuard).
test('pasteLarge: only over 1 MiB, counted in UTF-8 bytes', () => {
  assert.deepEqual(pasteLarge('x'.repeat(PASTE_CONFIRM_BYTES + 1) + '\nb\n'), { bytes: PASTE_CONFIRM_BYTES + 4, lines: 2 });
  assert.equal(pasteLarge('x'.repeat(PASTE_CONFIRM_BYTES)), null, 'exactly 1 MiB: no question');
  assert.ok(pasteLarge('中'.repeat(Math.ceil((PASTE_CONFIRM_BYTES + 1) / 3))), 'a CJK text over 1 MiB in UTF-8');
  assert.equal(pasteLarge('a\nb'), null);
  assert.equal(pasteLarge(undefined), null);
});

test('commit id candidates (FT80-01): standalone 7–40 hex, never inside words, paths or URLs', () => {
  const ids = (t) => findCommitTokens(t).map((x) => x.text);
  for (const [text, want] of [
    ['要 revert 的是 `6b42a1532`、`34e2e81d5`', ['6b42a1532', '34e2e81d5']],
    ['（e07cde40）提交 abc1234。**fedcba9** ~~1234567~~', ['e07cde40', 'abc1234', 'fedcba9', '1234567']],
    ['see abc1234. then abc1234: done', ['abc1234', 'abc1234']],
    [`x ${'a'.repeat(40)} y`, ['a'.repeat(40)]],
    ['abc1234.go file.abc1234 commit:abc1234 a/abc1234 abc1234/b abc1234-x _abc1234', []],
    [`${'a'.repeat(41)} ${'a'.repeat(64)} abc123 ABC1234 abC1234 gabc1234`, []],
    ['https://code.example.com/ad/acme/commit/abc1234 http://x.test/?a=1,abc1234;x (https://x.test/abc1234)', []],
  ]) assert.deepEqual(ids(text), want, text);
  const s = '提交：abc1234';
  const [t] = findCommitTokens(s);
  assert.equal(s.slice(t.start, t.end), 'abc1234');
});

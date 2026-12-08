import test from 'node:test';
import assert from 'node:assert/strict';
import { parseMarkdown, parseInline, safeHref } from '../../js/markdown-model.js';
import { chatSourceFile } from '../../js/chat-source-links-model.js';

const source = { hostID: 'original-host', ws: 'original-ws', ctx: 'root:/repo', terminal: 'native-pane', cwd: '/repo' };

test('local Markdown destinations retain spaces, punctuation escapes and file line suffixes', () => {
  for (const [markdown, path, line] of [
    ['[source](</repo/source files/a (b).go:42>)', '/repo/source files/a (b).go', 42],
    [String.raw`[source](source\ files/a\ \(b\).go:43)`, '/repo/source files/a (b).go', 43],
    ['[source](source%20files/a%20%28b%29.go:44)', '/repo/source files/a (b).go', 44],
    ['[source](chat.go:45)', '/repo/chat.go', 45],
    ['[source](src/chat.go#L46-L49)', '/repo/src/chat.go', 46],
    ['[source](chat.go#L47)', '/repo/chat.go', 47],
    ['[source](src/a%23b.go:48)', '/repo/src/a#b.go', 48],
  ]) {
    const nodes = parseInline(markdown, { relativeLinks: true });
    assert.equal(nodes.length, 1, markdown);
    assert.equal(nodes[0].relative, true, markdown);
    const file = chatSourceFile(nodes[0].href, source, true);
    assert.equal(file.path, path, markdown);
    assert.equal(file.line, line, markdown);
  }
});

test('inline code paths use recorded cwd and preserve native line/column, relPath or ranges', () => {
  assert.deepEqual(chatSourceFile('src/chat.go:42:8', source), { hostID: source.hostID, ws: source.ws, ctx: source.ctx, terminal: source.terminal, path: '/repo/src/chat.go', relPath: 'src/chat.go', line: 42, column: 8 });
});

test('relative source paths preserve relPath for workspace-root probing while tilde paths require home', () => {
  for (const cwd of ['', 'relative/repo', undefined]) {
    assert.deepEqual(chatSourceFile('src/chat.go:42', { ...source, cwd }), {
      hostID: source.hostID, ws: source.ws, ctx: source.ctx, terminal: source.terminal,
      path: '', relPath: 'src/chat.go', line: 42, column: 0,
    });
    assert.equal(chatSourceFile('~/chat.go:42', { ...source, cwd }), null);
    assert.equal(chatSourceFile('~/chat.go:42', { ...source, cwd, home: '/home/dev' }).path, '/home/dev/chat.go');
    assert.equal(chatSourceFile('/repo/chat.go:42', { ...source, cwd }).path, '/repo/chat.go');
  }
  assert.equal(chatSourceFile('src/chat.go:42-49', source).line, 42);
  assert.equal(chatSourceFile('src/chat.go#L42-L49', source).line, 42);
  assert.equal(chatSourceFile('src/chat.go#some-heading', source), null);
});

test('source identity is captured with the target rather than read from current application focus', () => {
  const original = { ...source };
  const file = chatSourceFile('chat.go:12', original);
  Object.assign(original, { hostID: 'other-host', ws: 'other-ws', ctx: 'root:/elsewhere', cwd: '/elsewhere' });
  assert.deepEqual(file, { hostID: source.hostID, ws: source.ws, ctx: source.ctx, terminal: source.terminal, path: '/repo/chat.go', relPath: 'chat.go', line: 12, column: 0 });
  assert.equal(chatSourceFile('/repo/chat.go', { ...source, hostID: '' }), null);
});

test('HTTP retains its external route while unsafe URI forms never become local targets', () => {
  assert.equal(parseInline('[docs](https://example.test/docs)')[0].href, 'https://example.test/docs');
  assert.equal(safeHref('file:///repo/chat.go'), '');
  for (const target of ['javascript:alert(1)', 'javascript:123.go:42', 'file:123.go:42', 'data:123.go:42', 'https:123.go:42', 'file:///repo/chat.go', 'data:text/plain,test', '//other-host/chat.go', '%2F%2Fother-host/chat.go', '%66ile%3A///repo/chat.go', '%6Aavascript%3Aalert(1)', '%66ile%3A123.go:42', 'src/chat.go%00', 'src/chat.go%ZZ']) {
    assert.equal(chatSourceFile(target, source, true), null, target);
  }
  for (const target of ['javascript:alert(1)', 'javascript:123.go:42', 'file:123.go:42', 'data:123.go:42', 'file:///repo/chat.go', 'data:text/plain,test', '//other-host/chat.go']) {
    assert.equal(parseInline(`[unsafe](${target})`, { relativeLinks: true }).some((n) => n.type === 'link'), false, target);
  }
});

test('source-aware Markdown keeps code fences as code and default history links HTTP-only', () => {
  const text = '```\n[not a link](/repo/chat.go:42)\n```\n\n[source](chat.go:42)';
  const blocks = parseMarkdown(text, { relativeLinks: true });
  assert.equal(blocks[0].type, 'code');
  assert.equal(blocks[0].text, '[not a link](/repo/chat.go:42)');
  assert.equal(blocks[1].inline[0].relative, true);
  assert.equal(parseInline('[source](chat.go:42)').some((n) => n.type === 'link'), false);
});

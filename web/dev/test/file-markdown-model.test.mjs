// node --test web/dev/test/ — relative document destinations in a Markdown
// file preview stay inside the context's folders.
import test from 'node:test';
import assert from 'node:assert/strict';
import { splitDest, normalizePath, lineFromFragment, resolveDocPath } from '../../js/file-markdown-model.js';

const roots = ['/repo', '/repo/worktrees/task-a'];

test('destinations keep the path and fragment, drop query strings, decode %20', () => {
  assert.deepEqual(splitDest('docs/a%20b.md#L12'), { path: 'docs/a b.md', fragment: 'L12' });
  assert.deepEqual(splitDest('../x.png?raw=1#top'), { path: '../x.png', fragment: 'top' });
  assert.deepEqual(splitDest('#安装'), { path: '', fragment: '安装' });
  for (const bad of ['https://x/y', '//cdn/x', 'javascript:alert(1)', 'data:text/html,x', 'a\u0000b', '']) {
    assert.equal(splitDest(bad), null, bad);
  }
});

test('normalizePath resolves . and .. and refuses climbing above /', () => {
  assert.equal(normalizePath('/a/b/../c/./d'), '/a/c/d');
  assert.equal(normalizePath('/../etc/passwd'), null);
});

test('a relative link resolves against the document, a /path against its root', () => {
  assert.deepEqual(resolveDocPath('/repo/docs/guide/intro.md', '../images/a.png', roots), { path: '/repo/docs/images/a.png', fragment: '', line: 0 });
  assert.deepEqual(resolveDocPath('/repo/docs/a.md', '/README.md', roots), { path: '/repo/README.md', fragment: '', line: 0 });
  // The deepest root wins for a worktree file.
  assert.deepEqual(resolveDocPath('/repo/worktrees/task-a/docs/a.md', '/src/b.go', roots), { path: '/repo/worktrees/task-a/src/b.go', fragment: '', line: 0 });
});

test('#anchor is the same document; #L12 is a line', () => {
  assert.deepEqual(resolveDocPath('/repo/docs/a.md', '#安装', roots), { path: '/repo/docs/a.md', fragment: '安装', line: 0 });
  assert.deepEqual(resolveDocPath('/repo/docs/a.md', '#L42', roots), { path: '/repo/docs/a.md', fragment: 'L42', line: 42 });
  assert.equal(lineFromFragment('L12-L20'), 12);
  assert.equal(lineFromFragment('line-7'), 7);
  assert.equal(lineFromFragment('安装'), 0);
});

test('a link that leaves the context folders, or a remote URL, is not openable', () => {
  assert.equal(resolveDocPath('/repo/docs/a.md', '../../../../etc/passwd', roots), null);
  assert.equal(resolveDocPath('/repo/docs/a.md', '/../../outside/x', roots), null);
  assert.equal(resolveDocPath('/repo/docs/a.md', 'https://example.com/a.md', roots), null);
  assert.equal(resolveDocPath('/elsewhere/a.md', 'b.md', roots), null);
  // A sibling within the same root is fine.
  assert.deepEqual(resolveDocPath('/repo/docs/a.md', '../README.md', roots), { path: '/repo/README.md', fragment: '', line: 0 });
});

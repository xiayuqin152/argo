import test from 'node:test';
import assert from 'node:assert/strict';
import { FILE_TRANSFER_MIME, MAX_TRANSFER_BYTES, dragReference, isRemoteDrag, readRemoteDrag, sourceFiles, resultFiles, transferPercent, macLocalPath } from '../../js/xfer-format.js';
import { dropText, dropPaste } from '../../js/drop-format.js';

const host = '11111111-2222-4333-8444-555555555555';
const drag = 'aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee';

test('cross-host drags contain only the native offer ID and host', () => {
  const ref = dragReference(host, drag);
  assert.deepEqual(ref, { v: 1, host, drag });
  assert.ok(isRemoteDrag(['Files', FILE_TRANSFER_MIME.toUpperCase(), 'codefiles']));
  assert.deepEqual(readRemoteDrag((k) => k === FILE_TRANSFER_MIME ? JSON.stringify({ ...ref, url: 'http://evil/', token: 'x' }) : ''), ref);
  for (const bad of ['null', '{', '{}', JSON.stringify({ ...ref, v: 2 }), JSON.stringify({ ...ref, host: 'http://evil/' })]) assert.equal(readRemoteDrag(() => bad), null);
  assert.equal(dragReference(host, 'not-a-nonce'), null);
  assert.deepEqual(readRemoteDrag((k) => k === 'text/uri-list' ? `loom-file://${host}/${drag}` : ''), ref);
  for (const uri of [`https://${host}/${drag}`, `loom-file://${host}/${drag}/extra`, `loom-file://${host}/${drag}\nfile:///source/file`]) {
    assert.equal(readRemoteDrag((k) => k === 'text/uri-list' ? uri : ''), null);
  }
  assert.equal(readRemoteDrag((k) => k === FILE_TRANSFER_MIME ? '{}' : `loom-file://${host}/${drag}`), null);
});

test('source offers bind workspace and source terminal and reject invalid paths', () => {
  assert.deepEqual(sourceFiles(['/a/log final.txt', '/a/log final.txt', '/a/image.png'], 'ws-a', 't-a'), [
    { ws: 'ws-a', path: '/a/log final.txt', terminal: 't-a' }, { ws: 'ws-a', path: '/a/image.png', terminal: 't-a' },
  ]);
  for (const paths of [[], ['relative'], ['/tmp/\x1b[201~evil'], Array(21).fill('/a'), ['/' + 'x'.repeat(4096)]]) assert.equal(sourceFiles(paths, 'ws'), null);
  assert.equal(sourceFiles(['/a'], ''), null);
});

test('only target paths enter the terminal, retaining quoting and no Enter', () => {
  const files = resultFiles([{ path: '/target/uploads/report final.txt', size: MAX_TRANSFER_BYTES }]);
  assert.ok(files);
  const text = dropPaste(dropText(files.map((f) => f.path), { agent: true, uploaded: true, cwd: '/target/repo' }), { agent: true });
  assert.equal(text, '\x1b[200~@"/target/uploads/report final.txt" \x1b[201~');
  assert.ok(!/[\r\n]/.test(text));
  for (const bad of [null, [], [{ path: '/a', size: MAX_TRANSFER_BYTES + 1 }], [{ path: '/a\ncmd', size: 1 }], [{ path: '/a', size: -1 }]]) assert.equal(resultFiles(bad), null);
});

test('two phases per file have bounded progress and handle unknown lengths', () => {
  assert.equal(transferPercent({ phase: 'download', file: 1, count: 2, bytes: 10, total: 10 }), 25);
  assert.equal(transferPercent({ phase: 'upload', file: 1, count: 2, bytes: 10, total: 10 }), 50);
  assert.equal(transferPercent({ phase: 'upload', file: 2, count: 2, bytes: 50, total: 10 }), 100);
  assert.equal(transferPercent({ phase: 'download', file: 1, count: 2, bytes: 5, total: -1 }), null);
});

// FT59-07: one Mac path pasted as text (Finder's 拷贝为路径名). Only the
// shapes a Mac path has; the shell decides whether it exists.
test('macLocalPath: a single /Users/, /Volumes/ or ~/ path, nothing else', () => {
  for (const [text, want] of [
    ['/Users/x/Downloads/crash.log', '/Users/x/Downloads/crash.log'],
    ['/Users/x/Downloads/crash.log\n', '/Users/x/Downloads/crash.log'], // Finder adds no newline, a terminal copy may
    ['/Volumes/盘 1/设计稿 v2 [final]*.png', '/Volumes/盘 1/设计稿 v2 [final]*.png'],
    ['~/Desktop/a b.txt', '~/Desktop/a b.txt'],
    ['/home/x/a.log', null], // the dev machine's own paths
    ['/Users/x/a.log\n/Users/x/b.log', null],
    ['see /Users/x/a.log', null],
    ['/Users/', null],
    ['/Users/x/../../etc/passwd', null],
    ['/Users/x/a\u001b[201~.log', null],
    ['~/' + 'a'.repeat(4096), null],
    ['', null],
    [null, null],
  ]) assert.equal(macLocalPath(text), want, JSON.stringify(text));
});

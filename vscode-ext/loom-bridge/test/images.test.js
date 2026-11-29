'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const { createImages, openArtifact } = require('../images');

test('image opens use native image editors; markdown uses preview', async () => {
  const calls = [], vscode = { commands: { executeCommand: async (...args) => calls.push(args) } }, uri = { path: '/r/a.png' };
  assert.equal(await openArtifact(vscode, uri, { path: uri.path, preview: true }), true);
  assert.deepEqual(calls[0], ['vscode.open', uri, { preview: true, preserveFocus: true }]);
  assert.equal(await openArtifact(vscode, uri, { path: '/r/README.md', markdown: true }), true);
  assert.equal(calls[1][0], 'markdown.showPreview');
  assert.equal(await openArtifact(vscode, uri, { path: '/r/main.go' }), false);
});
test('base64 images are exposed in a read-only virtual file without disk writes', async () => {
  let fs; const calls = [];
  const vscode = { EventEmitter: class { event = () => {}; dispose() {} }, Disposable: class { constructor(fn) { this.dispose = fn; } },
    workspace: { registerFileSystemProvider: (scheme, value, opts) => { assert.equal(scheme, 'loom-image'); assert.equal(opts.isReadonly, true); fs = value; return { dispose() {} }; } },
    FileSystemError: { FileNotFound: () => Error('not found'), NoPermissions: () => Error('read only') }, FileType: { File: 1 },
    Uri: { parse: (raw) => ({ path: raw.slice('loom-image:'.length) }) }, commands: { executeCommand: async (...args) => calls.push(args) } };
  const open = createImages(vscode, { subscriptions: [] });
  await open('data:image/png;base64,YWJjZA==');
  const uri = calls[0][1]; assert.equal(calls[0][0], 'vscode.open'); assert.equal(fs.readFile(uri).toString(), 'abcd'); assert.equal(fs.stat(uri).size, 4);
  for (const action of ['writeFile', 'delete', 'rename', 'createDirectory']) assert.throws(() => fs[action](uri), /read only/);
  await assert.rejects(open('data:image/svg+xml;base64,AAAA'), /无效/);
});

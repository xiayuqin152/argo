'use strict';

const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const { editorStatus, closeEditors } = require('../code-context');

const uri = (fsPath, scheme = 'file') => ({ scheme, fsPath });

test('editorStatus filters external, escaping, dangling, and malformed paths while preserving dirty count', async (t) => {
  const dir = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-code-ctx-')));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));

  const repo = path.join(dir, 'repo');
  const repoLink = path.join(dir, 'repo-link');
  const sibling = path.join(dir, 'repo2'); // shares string prefix with repo
  const outside = path.join(dir, 'outside');
  await fs.mkdir(repo);
  await fs.mkdir(sibling);
  await fs.mkdir(outside);

  const inFile = path.join(repo, 'in.go');
  const remoteInFile = path.join(repo, 'remote.go');
  const plainFile = path.join(repo, 'plain.txt');
  const siblingFile = path.join(sibling, 'prefix.go');
  const outsideFile = path.join(outside, 'secret.go');
  const outsideClean = path.join(outside, 'upload.png');
  await fs.writeFile(inFile, 'package in\n');
  await fs.writeFile(remoteInFile, 'package remote\n');
  await fs.writeFile(plainFile, 'hello\n');
  await fs.writeFile(siblingFile, 'package sibling\n');
  await fs.writeFile(outsideFile, 'package secret\n');
  await fs.writeFile(outsideClean, 'png\n');

  await fs.symlink(repo, repoLink);
  await fs.symlink(inFile, path.join(repo, 'internal-link.go'));
  await fs.symlink(outsideFile, path.join(repo, 'escape-file.go'));
  await fs.symlink(outside, path.join(repo, 'escape-dir'));
  await fs.symlink(path.join(outside, 'nonexistent.go'), path.join(repo, 'dangling-file.go'));
  await fs.symlink(path.join(outside, 'missing-dir'), path.join(repo, 'dangling-dir'));
  await fs.symlink(path.join(repo, 'self-loop'), path.join(repo, 'self-loop'));

  const deletedInRepo = path.join(repo, 'deleted.go');
  const deepMissingInRepo = path.join(repo, 'sub', 'nested', 'new.go');
  const viaRepoLink = path.join(repoLink, 'in.go');
  const internalLink = path.join(repo, 'internal-link.go');
  const escapeFile = path.join(repo, 'escape-file.go');
  const escapeMissing = path.join(repo, 'escape-dir', 'missing.go');
  const danglingFile = path.join(repo, 'dangling-file.go');
  const danglingChild = path.join(repo, 'dangling-dir', 'child.go');
  const loopFile = path.join(repo, 'self-loop');
  const enotdirFile = path.join(plainFile, 'child.go');

  const dirtyInDoc = { uri: uri(viaRepoLink), fileName: viaRepoLink, isDirty: true };
  const dirtyOutsideDoc = { uri: uri(outsideFile), fileName: outsideFile, isDirty: true };
  const dirtyUntitledDoc = { uri: uri('untitled:1', 'untitled'), fileName: 'Untitled-1', isDirty: true };

  const vscode = {
    workspace: {
      workspaceFolders: [
        { uri: uri('/vfs/ignored', 'vscode-vfs') },
        { uri: uri(path.join(dir, 'missing-root')) },
        { uri: uri(repoLink) },
      ],
      textDocuments: [dirtyInDoc, dirtyOutsideDoc, dirtyUntitledDoc],
    },
    window: {
      activeTextEditor: { document: dirtyInDoc },
      tabGroups: {
        all: [{
          tabs: [
            { label: 'in.go', isDirty: true, isActive: true, input: { uri: uri(viaRepoLink) } },
            { label: 'remote.go', isDirty: false, isActive: false, input: { uri: uri(remoteInFile, 'vscode-remote') } },
            { label: 'internal-link.go', isDirty: false, isActive: false, input: { uri: uri(internalLink) } },
            { label: 'deleted.go', isDirty: false, isActive: false, input: { original: uri(deletedInRepo), modified: uri(outsideClean) } },
            { label: 'new.go', isDirty: false, isActive: false, input: { uri: uri(deepMissingInRepo) } },
            { label: 'prefix.go', isDirty: false, isActive: false, input: { uri: uri(siblingFile) } },
            { label: 'secret.go', isDirty: true, isActive: false, input: { uri: uri(outsideFile) } },
            { label: 'upload.png', isDirty: false, isActive: false, input: { uri: uri(outsideClean) } },
            { label: 'escape-file.go', isDirty: true, isActive: false, input: { uri: uri(escapeFile) } },
            { label: 'missing.go', isDirty: false, isActive: false, input: { uri: uri(escapeMissing) } },
            { label: 'dangling-file.go', isDirty: true, isActive: false, input: { uri: uri(danglingFile) } },
            { label: 'dangling-child.go', isDirty: false, isActive: false, input: { uri: uri(danglingChild) } },
            { label: 'self-loop', isDirty: false, isActive: false, input: { uri: uri(loopFile) } },
            { label: 'enotdir', isDirty: false, isActive: false, input: { uri: uri(enotdirFile) } },
            { label: 'nul.go', isDirty: false, isActive: false, input: { uri: uri(inFile + '\0bad') } },
            { label: 'rel.go', isDirty: false, isActive: false, input: { uri: uri('relative/in.go') } },
            { label: 'Untitled-1', isDirty: true, isActive: false, input: { uri: uri('untitled:1', 'untitled') } },
          ],
        }],
      },
    },
  };

  const status = editorStatus(vscode);
  // Dirty count retains external, symlink, and untitled dirty tabs so unsafe
  // eviction stays blocked and WorktreeProtection reports them via unknownDirty.
  assert.equal(status.dirty, 5);
  assert.deepEqual(status.dirtyFiles, [{ path: viaRepoLink, label: 'in.go', active: true, dirty: true }]);
  assert.deepEqual(
    status.recentFiles.map((f) => f.path).sort(),
    [viaRepoLink, remoteInFile, internalLink, deletedInRepo, deepMissingInRepo].sort(),
  );
});

test('editorStatus fails closed when workspaceFolders is empty, undefined, or unresolvable', async (t) => {
  const dir = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-code-ctx-empty-')));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  const file = path.join(dir, 'a.go');
  await fs.writeFile(file, 'package a\n');
  const doc = { uri: uri(file), fileName: file, isDirty: true };

  for (const workspaceFolders of [
    [],
    undefined,
    [{ uri: uri(dir, 'vscode-vfs') }, { uri: uri(path.join(dir, 'does-not-exist')) }],
  ]) {
    const vscode = {
      workspace: { workspaceFolders, textDocuments: [doc] },
      window: {
        activeTextEditor: { document: doc },
        tabGroups: { all: [{ tabs: [{ label: 'a.go', isDirty: true, isActive: true, input: { uri: doc.uri } }] }] },
      },
    };
    const status = editorStatus(vscode);
    assert.deepEqual(status, { dirty: 1 });
  }
});

test('editorStatus sanitizes oversized or NUL labels and closeEditors keeps external tabs filtered', async (t) => {
  const dir = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-code-ctx-close-')));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  const repo = path.join(dir, 'repo');
  const outside = path.join(dir, 'outside');
  await fs.mkdir(repo);
  await fs.mkdir(outside);
  const inFile = path.join(repo, 'a.go');
  const extFile = path.join(outside, 'ext.go');
  await fs.writeFile(inFile, 'package a\n');
  await fs.writeFile(extFile, 'package ext\n');

  const longLabel = '中'.repeat(120) + '\0tail';
  const doc = { uri: uri(inFile), fileName: longLabel, isDirty: true };
  const extDoc = { uri: uri(extFile), fileName: extFile, isDirty: true };
  const vscode = {
    workspace: { workspaceFolders: [{ uri: uri(repo) }], textDocuments: [doc, extDoc] },
    window: {
      activeTextEditor: { document: doc },
      tabGroups: {
        all: [{ tabs: [{ label: 'ext.go', isDirty: true, isActive: false, input: { uri: extDoc.uri } }] }],
        close: async () => false,
      },
    },
  };

  const res = await closeEditors(vscode);
  assert.equal(res.closed, false);
  assert.equal(res.dirty, 2);
  assert.equal(res.recentFiles, undefined);
  assert.equal(res.dirtyFiles.length, 1);
  assert.equal(res.dirtyFiles[0].path, inFile);
  assert.equal(res.dirtyFiles[0].label.includes('\0'), false);
  assert.ok(Buffer.byteLength(res.dirtyFiles[0].label, 'utf8') <= 300);
});

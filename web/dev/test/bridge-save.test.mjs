import test from 'node:test';
import assert from 'node:assert/strict';
import { loadBridge } from './bridge-harness.mjs';

const load = loadBridge;
const doc = (scheme, fsPath, isDirty = false) => ({ uri: { scheme, fsPath, toString: () => scheme + '://' + fsPath }, isDirty, encoding: 'utf8', getText: () => '' });

test('loom-bridge sends saved file paths for local and remote documents', async () => {
  const x = await load();
  x.onSave(doc('file', '/repo/local.go'));
  x.onSave(doc('vscode-remote', '/repo/remote.go'));
  x.onSave(doc('untitled', '/repo/untitled.go'));
  assert.deepEqual(x.sent, [{ type: 'saved', path: '/repo/local.go', unsaved: 0 }, { type: 'saved', path: '/repo/remote.go', unsaved: 0 }]);
  x.close();
});

// UD-07: a saveAll whose writes fail leaves those editors dirty; the answer
// counts them (file editors only: an untitled buffer is not on disk anyway),
// and a later save reports what is still left.
test('loom-bridge answers saveAll with the file editors still dirty', async () => {
  const docs = [doc('file', '/repo/a.go', true), doc('vscode-remote', '/repo/b.go', true), doc('untitled', '/u', true), doc('file', '/repo/c.go')];
  let saves = 0;
  const x = await load({ textDocuments: docs, executeCommand: async (id) => { if (id === 'workbench.action.files.saveAll') saves++; } });
  const answer = async (id) => {
    x.sock.emit('data', JSON.stringify({ id, type: 'saveAll' }) + '\n');
    for (let i = 0; i < 50 && !x.sent.some((m) => m.id === id); i++) await new Promise((r) => setTimeout(r, 1));
    return x.sent.find((m) => m.id === id);
  };
  assert.deepEqual(await answer(1), { id: 1, result: { ok: true, unsaved: 2 } });
  assert.equal(saves, 1);
  docs[0].isDirty = false;
  x.onSave(docs[0]);
  assert.deepEqual(x.sent.at(-1), { type: 'saved', path: '/repo/a.go', unsaved: 1 });
  docs[1].isDirty = false;
  assert.deepEqual(await answer(2), { id: 2, result: { ok: true, unsaved: 0 } });
  x.close();
});

test('loom-bridge still answers saveAll when the save command throws', async () => {
  const x = await load({ textDocuments: [doc('file', '/repo/a.go', true)], executeCommand: async (id) => { if (id === 'workbench.action.files.saveAll') throw new Error('EACCES'); } });
  x.sock.emit('data', JSON.stringify({ id: 7, type: 'saveAll' }) + '\n');
  for (let i = 0; i < 50 && !x.sent.some((m) => m.id === 7); i++) await new Promise((r) => setTimeout(r, 1));
  assert.deepEqual(x.sent.find((m) => m.id === 7), { id: 7, result: { ok: true, unsaved: 1 } });
  x.close();
});

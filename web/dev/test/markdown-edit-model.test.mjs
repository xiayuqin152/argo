import test from 'node:test';
import assert from 'node:assert/strict';
import { MarkdownEditModel, mergeMarkdown, hasMergeMarkers, applySourceInput } from '../../js/markdown-edit-model.js';
const snap = (text, revision = text) => ({ text, revision });

test('Markdown draft, disk changes and save state', async (t) => {
  await t.test('dirty tracks the saved base and clears when undo restores exact bytes', () => {
    const m = new MarkdownEditModel(snap('base\r\n'));
    assert.equal(m.dirty, false); m.edit('base\n'); assert.equal(m.dirty, true);
    m.edit('base\r\n'); assert.equal(m.dirty, false);
  });
  await t.test('a clean document automatically receives an external version', () => {
    const m = new MarkdownEditModel(snap('base'));
    assert.equal(m.receive(snap('remote')), 'reloaded');
    assert.equal(m.draft, 'remote'); assert.equal(m.dirty, false); assert.equal(m.remote, null);
  });
  await t.test('a dirty draft survives an external version and a normal save is refused', () => {
    const m = new MarkdownEditModel(snap('base')); m.edit('local');
    assert.equal(m.receive(snap('remote')), 'conflict'); assert.equal(m.draft, 'local');
    assert.throws(() => m.beginSave(), /磁盘文件已更改/); assert.equal(m.remote.text, 'remote');
    m.discard(); assert.equal(m.draft, 'remote'); assert.equal(m.dirty, false);
  });
  await t.test('explicit overwrite pins the observed remote revision and finishes cleanly', () => {
    const m = new MarkdownEditModel(snap('base')); m.edit('local'); m.receive(snap('remote', 'r2'));
    assert.deepEqual(m.beginSave({ overwrite: true }), { text: 'local', revision: 'r2' });
    assert.throws(() => m.beginSave(), /正在保存/); assert.throws(() => m.discard(), /正在保存/);
    m.saved(snap('local', 'r3')); assert.equal(m.remote, null); assert.equal(m.dirty, false);
  });
  await t.test('typing while a save is in flight stays dirty when the response arrives', () => {
    const m = new MarkdownEditModel(snap('base')); m.edit('first'); m.beginSave(); m.edit('second');
    m.saved(snap('first')); assert.equal(m.draft, 'second'); assert.equal(m.dirty, true);
    assert.deepEqual(m.beginSave(), { text: 'second', revision: 'first' });
  });
  await t.test('a newer remote version survives a late successful save response', () => {
    const m = new MarkdownEditModel(snap('base')); m.edit('local'); m.receive(snap('remote'));
    m.beginSave({ overwrite: true }); m.receive(snap('newest')); m.saved(snap('local'));
    assert.equal(m.remote.text, 'newest'); assert.throws(() => m.beginSave(), /磁盘文件已更改/);
  });
  await t.test('a failed or rejected save keeps the draft and accepts the 409 snapshot', () => {
    const m = new MarkdownEditModel(snap('base')); m.edit('local'); m.beginSave(); m.failed(snap('remote'), '/repo/.argo-markdown-recovery');
    assert.equal(m.saving, null); assert.equal(m.draft, 'local'); assert.equal(m.remote.text, 'remote');
    assert.equal(m.recovery, '/repo/.argo-markdown-recovery');
    m.failed(); assert.equal(m.draft, 'local'); assert.throws(() => m.saved(snap('bad')), /没有待完成/);
  });
  await t.test('a watcher of the saved version is cleared by the save receipt', () => {
    const m = new MarkdownEditModel(snap('base')); m.edit('local'); m.beginSave(); m.receive(snap('local')); m.saved(snap('local'));
    assert.equal(m.remote, null); assert.equal(m.dirty, false);
    m.receive(snap('remote')); assert.equal(m.receive(snap('remote')), 'same');
  });
  await t.test('three-way merge keeps independent edits and exact CRLF/end-of-file bytes', () => {
    const base = 'A\r\nB\r\nC';
    assert.deepEqual(mergeMarkdown(base, 'local\r\nB\r\nC', 'A\r\nB\r\nremote'), { text: 'local\r\nB\r\nremote', conflicts: 0 });
    assert.deepEqual(mergeMarkdown('a', 'a', 'b'), { text: 'b', conflicts: 0 });
    assert.deepEqual(mergeMarkdown('a', 'b', 'b'), { text: 'b', conflicts: 0 });
    assert.deepEqual(mergeMarkdown('a', 'b', 'a'), { text: 'b', conflicts: 0 });
    const m = new MarkdownEditModel(snap('A\nB\nC\n')); m.edit('local\nB\nC\n'); m.receive(snap('A\nB\nremote\n'));
    assert.equal(m.merge().conflicts, 0); assert.equal(m.remote, null);
    assert.equal(m.beginSave().revision, 'A\nB\nremote\n');
  });
  await t.test('overlapping edits get editable conflict markers and cannot be saved until resolved', () => {
    const m = new MarkdownEditModel(snap('A\n')); m.edit('local\n'); m.receive(snap('remote\n'));
    const result = m.merge(); assert.equal(result.conflicts, 1); assert.match(result.text, /<<<<<<< Argo\nlocal\n=======\nremote\n>>>>>>> 磁盘\n/);
    assert.equal(hasMergeMarkers(result.text), true); assert.equal(m.blocked, true);
    assert.throws(() => m.beginSave(), /合并冲突标记/);
    m.edit('resolved\n=======\n'); assert.equal(m.blocked, false); assert.equal(m.beginSave().text, 'resolved\n=======\n');
    m.failed(); assert.equal(m.merge().conflicts, 0);
  });
  await t.test('source textarea edits preserve CRLF, mixed endings, BOM and final-newline choice', () => {
    for (const [source, input, expected] of [
      ['\ufeffA\r\nB\nC\r\n', '\ufeffA\nBx\nC\n', '\ufeffA\r\nBx\nC\r\n'],
      ['A\r\nB', 'A\nB\nnew', 'A\r\nB\r\nnew'],
      ['A\r\nB\r\n', 'A\n', 'A\r\n'],
      ['', 'new', 'new'], ['abc', '', ''], ['A\rB', 'A\nBx', 'A\rBx'],
    ]) assert.equal(applySourceInput(source, input), expected);
  });
});

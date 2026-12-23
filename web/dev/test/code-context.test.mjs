import test from 'node:test';
import { EditorState } from '../../vendor/code-editor/dist/editor.mjs';
import { sourceReference, selectionReporter } from '../../js/code-selection.js';
import assert from 'node:assert/strict';
import { CodeContexts, contextReference, withCodeContext, matchesCodeSelection } from '../../js/code-context-model.js';

test('selected code references mask credentials before fencing', () => {
  const secret = 'SyntheticAa1234567890Zz0987654321';
  const snapshot = { path: '/repo/a.go', mode: 'selection', startLine: 1, endLine: 1 };
  const text = contextReference(snapshot, '/repo', '', 'Authorization: Bearer ' + secret);
  assert.ok(!text.includes(secret));
  assert.match(text, /Authorization: Bearer \*\*\*/);
});

const scope = { ws: 'ws-a', context: 'root:/repo/a', terminal: 'term-a', run: 'run-a' };
const ref = { path: '/repo/a/中文 file.js', version: 4, hasSelection: true, startLine: 2, endLine: 3, selectionEndLine: 4, startCharacter: 2, endCharacter: 0 };

test('a source tab binds to one Agent independently of its terminal context', () => {
  const store = new CodeContexts();
  const source = { ws: scope.ws, tabID: 'reader-b', context: 'root:/repo/b', hostID: 'host-a' };
  const selected = { ...ref, context: source.context, path: '/repo/b/中文 file.js' };
  const a = store.stage(scope, selected, false, source);
  assert.equal(a.context, scope.context);
  assert.deepEqual(a.source, source);
  const other = { ...scope, terminal: 'term-other', run: 'run-other', context: 'root:/repo/c' };
  assert.equal(store.bound(source, selected), a);
  assert.equal(store.stage(other, selected, false, source), a, 'passive metadata cannot move or duplicate a staged reference when focus changes');
  assert.equal(store.get(other), null);
  store.clear(a);
  assert.equal(store.stage(scope, selected, false, source), null);
  const b = store.stage(other, { ...selected, version: 5 }, false, source);
  assert.equal(b.terminal, other.terminal, 'a genuinely changed editor selection can bind to the newly focused Agent');
  assert.equal(b.source.context, source.context);
  store.invalidate();
  assert.equal(store.current(b), false, 'source/tab invalidation rejects asynchronous completion');
});

test('a cleared pending selection stays cleared for the same editor state', () => {
  const store = new CodeContexts();
  const selected = store.stage(scope, ref);
  assert.equal(selected.mode, 'selection');
  assert.equal(matchesCodeSelection(selected, { ...ref, text: 'copied text' }), true, 'copy-as-reference consumes the matching pending selection');
  assert.equal(matchesCodeSelection(selected, { ...ref, path: '/other/中文 file.js' }), false);
  store.clear(selected);
  assert.equal(store.get(scope), null);
  assert.equal(store.stage(scope, ref), null, 'the same editor/copy state cannot resurrect a cleared reference');
  assert.equal(store.stage(scope, { ...ref, version: 5 }).mode, 'selection', 'a new real editor state can be selected');
});

test('same-basename files, workspaces, contexts and Agent targets remain isolated', () => {
  const store = new CodeContexts();
  const a = store.stage(scope, ref);
  const bScope = { ...scope, terminal: 'term-b', run: 'run-b' };
  assert.equal(store.get(bScope), null, 'focusing another Agent never migrates an attachment');
  store.stage(bScope, { ...ref, path: '/repo/a/sub/中文 file.js' });
  assert.equal(store.current(a), false, 'the old file is invalidated');
  const foreign = { ...scope, ws: 'ws-b', context: 'root:/repo/b' };
  store.stage(foreign, { ...ref, path: '/repo/b/中文 file.js' });
  store.invalidate(scope.ws, scope.context);
  assert.ok(store.get(foreign));
  store.invalidate();
  assert.equal(store.entries.size, 0);
});

test('passive file open/focus never attaches the whole file; only explicit sends do', () => {
  const store = new CodeContexts();
  assert.equal(store.stage(scope, { path: ref.path, version: 4, hasSelection: false }), null);
  assert.equal(store.get(scope), null, 'a file open without a selection creates no whole-file draft');
  const selected = store.stage(scope, ref);
  assert.equal(selected.mode, 'selection');
  assert.equal(store.stage(scope, { path: ref.path, version: 4, hasSelection: false }), null);
  assert.equal(store.get(scope), null, 'clearing the selection drops the selection draft instead of turning it into the whole file');
  assert.equal(store.stage(scope, { path: '/repo/a/other.js', version: 4, hasSelection: false }), null);
  assert.equal(store.get(scope), null, 'switching files without a selection never attaches another whole file');
  const explicit = store.stage(scope, { path: ref.path, version: 4, hasSelection: false }, true);
  assert.equal(explicit.mode, 'file');
  assert.equal(store.stage(scope, { path: ref.path, version: 5, hasSelection: false }).mode, 'file', 'an explicit whole-file draft follows the same file through passive updates');
  assert.equal(store.stage(scope, { path: '/repo/a/other.js', version: 5, hasSelection: false }), null);
  assert.equal(store.get(scope), null, 'switching files never converts an explicit draft into another whole file');
  store.stage(scope, ref);
  assert.equal(store.stage(scope, {}), null);
  assert.equal(store.get(scope), null, 'closing an editor clears its attachment');
});

test('compact references quote exact paths and preserve prompts without serializing code into input', () => {
  assert.equal(contextReference({ mode: 'file', path: ref.path, dirty: false }, '/repo/a'), '@"中文 file.js"');
  assert.equal(contextReference({ mode: 'selection', ...ref, text: 'α\nβ\n' }, '/repo/a'), '@"中文 file.js"#2-3');
  assert.equal(contextReference({ mode: 'selection', ...ref, endLine: 2 }, '/repo'), '@"a/中文 file.js"#2');
  assert.equal(contextReference({ mode: 'file', path: '/other/a#b.js' }, '/repo/a'), '@"/other/a#b.js"');
  const dirty = { mode: 'selection', ...ref, dirty: true, text: 'unsaved selection' };
  assert.throws(() => contextReference(dirty, '/repo/a'), /缺少未保存/);
  const buffer = contextReference(dirty, '/repo/a', '/private/中文 file.js');
  assert.equal(buffer, '@"中文 file.js"#2-3（未保存快照：@"/private/中文 file.js"#2-3）');
  assert.equal(contextReference({ ...dirty, mode: 'file' }, '/repo/a', '/private/中文 file.js'), '@"中文 file.js"（未保存快照：@"/private/中文 file.js"）');
  assert.equal(buffer.includes('```'), false);
  assert.equal(buffer.includes('unsaved selection'), false);
  const prompt = '  unchanged prompt\n  多行内容  ';
  assert.equal(withCodeContext(prompt, buffer), prompt + '\n\n' + buffer);
  assert.equal(withCodeContext(prompt, ''), prompt);
  assert.equal(withCodeContext('', buffer), buffer);
});

test('the reader counts UTF-16 columns and keeps the raw end at column zero', () => {
  const doc = 'first\n🌊αβ\nlast\n';
  const state = EditorState.create({ doc, selection: { anchor: doc.length, head: doc.indexOf('α') } });
  assert.deepEqual(sourceReference(state, '/repo/example.go', 3, true), {
    path: '/repo/example.go', dirty: true, version: 3, text: 'αβ\nlast\n', language: 'go', hasSelection: true,
    startLine: 2, endLine: 3, selectionEndLine: 4, startCharacter: 2, endCharacter: 0,
  });
  const cursor = sourceReference(EditorState.create({ doc }), '/repo/example.go', 4, false);
  assert.equal(cursor.text, '');
  assert.equal(cursor.hasSelection, false);
  assert.equal(cursor.startLine, cursor.endLine);
});

test('the native selection limit is in bytes, including multi-byte code points', () => {
  const read = doc => sourceReference(EditorState.create({ doc, selection: { anchor: 0, head: doc.length } }), ref.path, 1, false);
  for (const doc of ['a'.repeat(65536), '字'.repeat(21845) + 'x', '🌊'.repeat(16384)]) {
    assert.equal(read(doc).text, doc);
    assert.equal(read(doc + 'x'), null);
  }
});

test('rapid file changes cannot clear a newer selection or serialize separate hosts', async () => {
  const a = { hostID: 'a', ws: 'w', path: '/a.go' };
  const b = { ...a, path: '/b.go' }, other = { ...a, hostID: 'other' };
  const sent = [];
  let release;
  const publish = selectionReporter(async (host, selection) => {
    sent.push([host, selection.path, selection.text, selection.endLine]);
    if (sent.length === 1) await new Promise(resolve => { release = resolve; });
  });
  const select = text => ({ ...ref, text });
  for (let i = 0; i < 100; i++) publish(a, null);
  publish(a, select('first'));
  publish(a, null);
  const next = publish(b, select('second'));
  publish(a, null);
  await publish(other, select('other host'));
  assert.deepEqual(sent, [['a', '/a.go', 'first', 4], ['other', '/a.go', 'other host', 4]]);
  release();
  await next;
  await publish(b, null);
  await publish(b, null);
  assert.deepEqual(sent.slice(2), [['a', '/a.go', '', 1], ['a', '/b.go', 'second', 4], ['a', '/b.go', '', 1]]);
});

import test from 'node:test';
import assert from 'node:assert/strict';
import { CodeContexts, contextReference, withCodeContext, matchesCodeSelection } from '../../js/code-context-model.js';
import editorContext from '../../../vscode-ext/loom-bridge/code-context.js';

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
  const source = { ws: scope.ws, tabID: 'editor-b', context: 'root:/repo/b', token: 'iframe-b', scope: '/private/b', window: 'native-b', folders: ['/repo/b'] };
  const selected = { ...ref, context: source.context, path: '/repo/b/中文 file.js', window: source.window, folders: source.folders };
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

test('native editor close awaits Save/Cancel and counts untitled or non-text dirty tabs', async () => {
  const document = { uri: { scheme: 'file' }, isDirty: true }, tab = { isDirty: true };
  let release;
  const vscode = { workspace: { textDocuments: [document] }, window: { tabGroups: {
    all: [{ tabs: [tab] }],
    close: async (groups, preserveFocus) => {
      assert.equal(groups, vscode.window.tabGroups.all); assert.equal(preserveFocus, true);
      return new Promise(r => { release = r; });
    },
  } } };
  assert.deepEqual(editorContext.editorStatus(vscode), { dirty: 1 });
  let resolved = false;
  const canceled = editorContext.closeEditors(vscode).then(v => { resolved = true; return v; });
  await Promise.resolve(); assert.equal(resolved, false, 'iframe eviction cannot precede the native decision');
  release(false); assert.deepEqual(await canceled, { dirty: 1, closed: false }, 'Cancel retains the dirty window');
  document.isDirty = false;
  assert.equal(editorContext.editorStatus(vscode).dirty, 1, 'dirty custom/untitled tabs remain protected');
  const closed = editorContext.closeEditors(vscode);
  vscode.workspace.textDocuments.push({ uri: { scheme: 'vscode-userdata' }, isDirty: true });
  tab.isDirty = false; release(true);
  assert.deepEqual(await closed, { dirty: 0, closed: true }, 'native completion remains authoritative while the tab mirror catches up; internal configuration documents are not editor buffers');
  vscode.window.tabGroups.close = async () => { throw new Error('native disconnected'); };
  await assert.rejects(editorContext.closeEditors(vscode), /native disconnected/);
});

test('editor status reports dirty files and recent file tabs without exposing buffer text', () => {
  const uri = (fsPath, scheme = 'file') => ({ scheme, fsPath });
  const doc = { uri: uri('/repo/wt/a.go'), fileName: '/repo/wt/a.go', isDirty: true };
  const active = { document: doc };
  const vscode = {
    workspace: { textDocuments: [doc] },
    window: {
      activeTextEditor: active,
      tabGroups: { all: [{ tabs: [
        { label: 'a.go', isDirty: true, isActive: true, input: { uri: doc.uri } },
        { label: 'b.go', isDirty: false, isActive: false, input: { original: uri('/repo/wt/b.go'), modified: uri('/repo/wt/b.go') } },
        { label: '未命名', isDirty: true, isActive: false, input: { uri: uri('untitled:1', 'untitled') } },
      ] }] },
    },
  };
  const status = editorContext.editorStatus(vscode);
  assert.equal(status.dirty, 2);
  assert.deepEqual(status.dirtyFiles, [{ path: '/repo/wt/a.go', label: 'a.go', active: true, dirty: true }]);
  assert.equal(status.recentFiles.length, 2);
  assert.ok(status.recentFiles.every((f) => f.path === '/repo/wt/a.go' || f.path === '/repo/wt/b.go'));
  assert.ok(!JSON.stringify(status).includes('buffer contents'));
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

function editor(text = 'first\nαβ\nlast\n', dirty = false) {
  const selection = { isEmpty: false, start: { line: 1, character: 0 }, end: { line: 3, character: 0 } };
  const document = { uri: { scheme: 'vscode-remote', fsPath: ref.path }, version: 4, isDirty: dirty, languageId: 'javascript',
    getText(range) { return range ? text.slice(text.indexOf('\n') + 1) : text; } };
  const e = { document, selection };
  return { e, api: { window: { activeTextEditor: e }, workspace: { textDocuments: [document] } } };
}
const request = (e, mode) => ({ ...editorContext.describe(e), mode, active: true });

test('extension snapshot preserves VS Code zero-based character positions and raw column-zero end', () => {
  const { e, api } = editor();
  const m = editorContext.describe(e);
  assert.deepEqual({ start: m.startLine, end: m.endLine, rawEnd: m.selectionEndLine, col: m.endCharacter }, { start: 2, end: 3, rawEnd: 4, col: 0 });
  const snap = editorContext.snapshot(api, request(e, 'selection'));
  assert.equal(snap.text, 'αβ\nlast\n');
  assert.equal(snap.selectionEndLine, 4);
  const old = request(e, 'selection');
  e.selection.start.character++;
  assert.throws(() => editorContext.snapshot(api, old), /选区已变化/);
});

test('clean whole files stay small references; dirty files use bounded full-buffer snapshots', () => {
  const clean = editor('x'.repeat(4 * 1024 * 1024));
  clean.e.document.getText = () => { throw new Error('clean whole file must not be read into JSON'); };
  assert.equal(editorContext.snapshot(clean.api, request(clean.e, 'file')).text, undefined);
  const dirty = editor('unsaved entire file\n', true);
  assert.equal(editorContext.snapshot(dirty.api, request(dirty.e, 'file')).text, 'unsaved entire file\n');
  const large = editor('中'.repeat(editorContext.MAX_SNAPSHOT), true);
  assert.throws(() => editorContext.snapshot(large.api, request(large.e, 'file')), /先保存/);
  assert.throws(() => editorContext.snapshot(large.api, request(large.e, 'selection')), /缩小选区/);
  const binary = editor('binary\0content', true);
  assert.throws(() => editorContext.snapshot(binary.api, request(binary.e, 'file')), /二进制/);
});

test('changed documents, changed active files, empty selections and closed buffers fail explicitly', () => {
  const { e, api } = editor();
  const old = request(e, 'selection');
  e.document.version++;
  assert.throws(() => editorContext.snapshot(api, old), /文件内容已变化/);
  const current = request(e, 'selection');
  e.selection.isEmpty = true;
  assert.throws(() => editorContext.snapshot(api, current), /选区已清空/);
  api.window.activeTextEditor = undefined;
  assert.throws(() => editorContext.snapshot(api, request(e, 'file')), /当前编辑文件已变化/);
  api.workspace.textDocuments = [];
  assert.throws(() => editorContext.snapshot(api, { ...request(e, 'file'), active: false }), /文件内容已变化/);
});

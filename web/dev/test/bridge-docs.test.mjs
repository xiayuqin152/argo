import test from 'node:test';
import assert from 'node:assert/strict';
import { loadBridge } from './bridge-harness.mjs';

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
// A minimal TextDocument: offsetAt/lineAt are what docLength uses.
function textDoc(path, text, { dirty = false, version = 1, encoding = 'utf8' } = {}) {
  const lines = text.split('\n');
  const doc = {
    uri: { scheme: 'file', fsPath: path, toString: () => 'file://' + path },
    isDirty: dirty, version, encoding, languageId: 'go', getTexts: 0,
    get lineCount() { return lines.length; },
    lineAt: (i) => ({ range: { end: { line: i, character: lines[i].length } } }),
    offsetAt: (pos) => lines.slice(0, pos.line).reduce((n, l) => n + l.length + 1, 0) + pos.character,
    getText() { doc.getTexts++; return text; },
  };
  return doc;
}
const editorOf = (doc, sel = { isEmpty: true }) => ({ document: doc, selection: sel });
async function answered(x, type, reply) {
  for (let i = 0; i < 200; i++) {
    const req = x.sent.find((m) => m.type === type && !m.__answered);
    if (req) { req.__answered = true; x.receive({ id: req.id, ...reply(req) }); return req; }
    await sleep(1);
  }
  throw new Error('no ' + type + ' request');
}

// E-05: an unchanged file goes as path + length; the text only when loomd
// says its disk copy is stale, or when the buffer is edited.
test('outline and definition of an unchanged file send no text', async () => {
  const x = await loadBridge();
  const doc = textDoc('/repo/a.go', 'package a\n\nfunc A() {}\n');
  const p = x.providers.symbols.provideDocumentSymbols(doc, null);
  const req = await answered(x, 'outline', () => ({ result: [{ name: 'A', kind: 'function', line: 3, column: 6 }] }));
  assert.equal(req.content, undefined, 'no text for an unchanged file');
  assert.equal(req.disk, true);
  assert.equal(req.length, 'package a\n\nfunc A() {}\n'.length);
  assert.equal(doc.getTexts, 0, 'the document text was not even copied');
  assert.equal((await p).length, 1);
  const d = x.providers.definition.provideDefinition(doc, { line: 2, character: 5 }, null);
  const dreq = await answered(x, 'definition', () => ({ result: [{ path: '/repo/a.go', line: 3, column: 6 }] }));
  assert.equal(dreq.content, undefined);
  assert.equal((await d).length, 1);
  x.close();
});

test('a stale disk copy and an edited buffer send the text', async () => {
  const x = await loadBridge();
  const doc = textDoc('/repo/a.go', 'package a\n');
  const p = x.providers.symbols.provideDocumentSymbols(doc, null);
  await answered(x, 'outline', () => ({ result: { stale: true } }));
  const again = await answered(x, 'outline', () => ({ result: [] }));
  assert.equal(again.content, 'package a\n', 'resent with the text after stale');
  assert.equal(again.disk, undefined);
  await p;
  const dirty = textDoc('/repo/b.go', 'package b\n', { dirty: true });
  const q = x.providers.symbols.provideDocumentSymbols(dirty, null);
  const req = await answered(x, 'outline', () => ({ result: [] }));
  assert.equal(req.content, 'package b\n');
  await q;
  x.close();
});

test('the outline of an unchanged version is answered from cache', async () => {
  const x = await loadBridge();
  const doc = textDoc('/repo/a.go', 'package a\n');
  const p = x.providers.symbols.provideDocumentSymbols(doc, null);
  await answered(x, 'outline', () => ({ result: [{ name: 'A', kind: 'function', line: 1, column: 1 }] }));
  await p;
  const n = x.sent.filter((m) => m.type === 'outline').length;
  assert.equal((await x.providers.symbols.provideDocumentSymbols(doc, null)).length, 1);
  assert.equal(x.sent.filter((m) => m.type === 'outline').length, n, 'same version: no request');
  doc.version = 2;
  const q = x.providers.symbols.provideDocumentSymbols(doc, null);
  await answered(x, 'outline', () => ({ result: [] }));
  await q;
  x.close();
});

// E-06: code_context is trailing-debounced (150 ms) and skipped when equal.
test('code_context goes out once per burst and not when unchanged', async () => {
  const x = await loadBridge();
  const doc = textDoc('/repo/a.go', 'package a\n');
  const ed = editorOf(doc);
  for (let i = 0; i < 20; i++) { doc.version = 2 + i; x.on.selection({ textEditor: ed, kind: 1 }); }
  assert.equal(x.sent.filter((m) => m.type === 'code_context').length, 0, 'nothing during the burst');
  await sleep(200);
  const ctx = x.sent.filter((m) => m.type === 'code_context');
  assert.equal(ctx.length, 1, 'one message for the burst');
  assert.equal(ctx[0].version, 21, 'with the latest state');
  x.on.selection({ textEditor: ed, kind: 1 });
  await sleep(200);
  assert.equal(x.sent.filter((m) => m.type === 'code_context').length, 1, 'unchanged: not sent again');
  x.close();
});

test('sending to an Agent flushes the pending context first', async () => {
  const x = await loadBridge();
  const doc = textDoc('/repo/a.go', 'package a\n', { version: 7 });
  const ed = editorOf(doc);
  x.vscode.window.activeTextEditor = ed;
  x.on.selection({ textEditor: ed, kind: 1 });
  assert.equal(x.sent.length, 0, 'context still pending');
  await x.commands['loom.sendToAgent']();
  assert.deepEqual(x.sent.map((m) => m.type), ['code_context', 'send'], 'the context it was made in arrives first');
  await sleep(200);
  assert.equal(x.sent.filter((m) => m.type === 'code_context').length, 1, 'not sent twice');
  x.close();
});

// E-09: the file changed on disk while its editor has unsaved edits.
test('a disk change under unsaved edits warns once, offers 对比, and clears when saved', async () => {
  const docA = textDoc('/repo/a.go', 'package a // mine\n', { dirty: true });
  const x = await loadBridge({ textDocuments: [docA], disk: { '/repo/a.go': 'package a // agent\n' } });
  const change = async (doc) => { x.on.diskChange(doc.uri); await sleep(5); };
  await change(docA);
  assert.deepEqual(x.sent.filter((m) => m.type === 'conflict'), [{ type: 'conflict', path: '/repo/a.go', on: true }]);
  assert.equal(x.warnings.length, 1);
  assert.match(x.warnings[0].text, /a\.go.*Agent.*覆盖/);
  assert.deepEqual(x.warnings[0].items, ['对比']);
  await change(docA);
  assert.equal(x.warnings.length, 1, 'one warning per conflict');
  docA.isDirty = false; x.on.save(docA);
  assert.deepEqual(x.sent.filter((m) => m.type === 'conflict').at(-1), { type: 'conflict', path: '/repo/a.go', on: false });
  x.close();
});

test('no conflict for an equal disk copy or a clean editor', async () => {
  const cases = [
    ['disk equals the buffer', textDoc('/repo/a.go', 'same\n', { dirty: true }), 'same\n'],
    ['editor not dirty', textDoc('/repo/a.go', 'x\n'), 'y\n'],
  ];
  for (const [name, doc, onDisk] of cases) {
    const x = await loadBridge({ textDocuments: [doc], disk: { '/repo/a.go': onDisk } });
    x.on.diskChange(doc.uri); await sleep(5);
    assert.equal(x.sent.filter((m) => m.type === 'conflict').length + x.warnings.length, 0, name);
    if (name === 'editor not dirty') assert.deepEqual(x.reads, [], 'a clean editor never reads the disk');
    x.close();
  }
});

// FT12-03: the explorer / tab menu sends the directory (a file: its directory).
test('「在此目录…」 sends the directory of a file, or the directory itself', async () => {
  const x = await loadBridge();
  const uri = (p) => x.vscode.Uri.file(p);
  await x.commands['loom.terminalHere'](uri('/repo/pkg/a.go'));
  await x.commands['loom.agentHere'](uri('/repo/pkg'));
  assert.deepEqual(x.sent.filter((m) => m.type === 'openHere'), [{ type: 'openHere', path: '/repo/pkg', agent: false }, { type: 'openHere', path: '/repo/pkg', agent: true }]);
  x.close();
});

// BG61-01: autosave runs every second; an Agent write 300 ms after one is
// still a conflict. Only a disk copy equal to what we saved is ours.
test('an Agent write right after our autosave is still a conflict; our own write is not', async () => {
  const doc = textDoc('/repo/a.go', 'v1 mine\n', { dirty: true });
  const disk = { '/repo/a.go': 'v1 mine\n' };
  const x = await loadBridge({ textDocuments: [doc], disk });
  // autosave writes v1; the user goes on typing right away.
  x.on.willSave({ document: doc });
  doc.isDirty = false; x.on.save(doc);
  doc.getText = () => 'v1 mine + more\n'; doc.isDirty = true;
  x.on.diskChange(doc.uri); await sleep(5); // the watcher reports our own write
  assert.equal(x.sent.filter((m) => m.type === 'conflict').length, 0, 'our autosave is not a conflict');
  await sleep(300);
  disk['/repo/a.go'] = 'agent version\n';
  x.on.diskChange(doc.uri); await sleep(5);
  assert.deepEqual(x.sent.filter((m) => m.type === 'conflict'), [{ type: 'conflict', path: '/repo/a.go', on: true }]);
  x.close();
});

// BG95-01: our own save is recognised by the bytes the editor writes (BOM,
// GBK), also when it is reported before onDidSave and the buffer changed
// while it wrote (format on save, typing on).
test('our own save of a BOM, GBK or formatted file is not a conflict; an Agent write is', async () => {
  const BOM = Buffer.from([0xef, 0xbb, 0xbf]);
  const gbk = Buffer.from([0x2f, 0x2f, 0x20, 0xd6, 0xd0, 0xce, 0xc4, 0x0a]); // "// 中文\n"
  const cases = [
    // name, encoding, text at onWillSave, bytes written, buffer before onDidSave, Agent bytes
    ['UTF-8 with BOM', 'utf8bom', 'x\n', Buffer.concat([BOM, Buffer.from('x\n')]), null, Buffer.concat([BOM, Buffer.from('agent\n')])],
    ['GBK', 'gbk', '// 中文\n', gbk, null, Buffer.from('agent\n')],
    ['formatted, typed on during the save', 'utf8', 'x  \n', Buffer.from('x\n'), 'x\ntyped\n', Buffer.from('agent\n')],
  ];
  for (const [name, encoding, text, written, during, agent] of cases) {
    const doc = textDoc('/repo/a.go', text, { dirty: true, encoding });
    const disk = { '/repo/a.go': written };
    const x = await loadBridge({ textDocuments: [doc], disk });
    x.on.willSave({ document: doc });
    // format on save, then typing, while the save runs
    if (during) for (const t of [written.toString(), during]) { doc.getText = () => t; x.on.change({ document: doc, contentChanges: [{}] }); }
    x.on.diskChange(doc.uri); await sleep(5); // the watcher beats onDidSave
    doc.isDirty = !!during; x.on.save(doc); await sleep(5);
    doc.getText = () => text + 'typed on\n'; doc.isDirty = true;
    x.on.diskChange(doc.uri); await sleep(5);
    assert.equal(x.sent.filter((m) => m.type === 'conflict').length + x.warnings.length, 0, name + ': our save');
    disk['/repo/a.go'] = agent;
    x.on.diskChange(doc.uri); await sleep(5);
    assert.equal(x.sent.filter((m) => m.type === 'conflict' && m.on).length, 1, name + ': the Agent write');
    x.close();
  }
});

// BG115-01: typing on while a save runs must not make the disk "ours": an
// Agent write landing between the save and onDidSave is still reported.
test('an Agent write during a save the user typed through is still a conflict', async () => {
  const doc = textDoc('/repo/a.go', 'mine\n', { dirty: true });
  const disk = { '/repo/a.go': 'mine\n' };
  const x = await loadBridge({ textDocuments: [doc], disk });
  x.on.willSave({ document: doc });
  doc.getText = () => 'mine\nmore\n'; x.on.change({ document: doc, contentChanges: [{}] });
  disk['/repo/a.go'] = 'agent\n'; // right after our write, before onDidSave
  x.on.save(doc); await sleep(5);
  x.on.diskChange(doc.uri); await sleep(5);
  assert.deepEqual(x.sent.filter((m) => m.type === 'conflict'), [{ type: 'conflict', path: '/repo/a.go', on: true }]);
  x.close();
});

// A save that fails (VS Code's own 「文件已更改」) never reports onDidSave;
// the Agent's write is still reported once the wait runs out.
test('a change during a save that never finishes is still checked', async () => {
  const doc = textDoc('/repo/a.go', 'mine\n', { dirty: true });
  const x = await loadBridge({ textDocuments: [doc], disk: { '/repo/a.go': 'agent\n' } });
  x.on.willSave({ document: doc });
  x.on.diskChange(doc.uri); await sleep(5);
  assert.equal(x.sent.filter((m) => m.type === 'conflict').length, 0, 'held while the save runs');
  await sleep(3100);
  assert.deepEqual(x.sent.filter((m) => m.type === 'conflict'), [{ type: 'conflict', path: '/repo/a.go', on: true }]);
  x.close();
});

// BG61-02: a reconnect (loomd or the extension host restarted) re-announces
// the conflicts still open, so the page can drop the old window's list.
test('conflicts still open are sent again after a reconnect', async () => {
  const doc = textDoc('/repo/a.go', 'mine\n', { dirty: true });
  const x = await loadBridge({ textDocuments: [doc], disk: { '/repo/a.go': 'agent\n' } });
  x.on.diskChange(doc.uri); await sleep(5);
  x.sent.length = 0;
  x.sock.emit('connect');
  assert.deepEqual(x.sent.filter((m) => m.type === 'conflict'), [{ type: 'conflict', path: '/repo/a.go', on: true }]);
  x.close();
});

const flushTheme = () => new Promise(resolve => setImmediate(resolve));
test('startup appearance: editor_status waits for the official theme event and disposes its subscription', async () => {
  const x = await loadBridge();
  x.receive({ type: 'editor_status', id: 901, appearance: 'light' });
  await flushTheme();
  assert.equal(x.sent.length, 0, 'old cached Dark+ is internal, never a ready answer');
  assert.equal(x.themeListeners.size, 1);
  x.changeTheme(1); await flushTheme();
  assert.deepEqual(x.sent, [{ id: 901, result: { dirty: 0, appearance: 'light' } }]);
  assert.equal(x.themeListeners.size, 0);
  x.close();
});
test('startup appearance: all official ThemeKinds include both high contrast variants', async () => {
  const x = await loadBridge();
  for (const [kind, appearance] of [[1, 'light'], [2, 'dark'], [3, 'dark'], [4, 'light']]) {
    x.changeTheme(kind); x.receive({ type: 'editor_status', id: kind, appearance });
    await flushTheme();
    assert.deepEqual(x.sent.at(-1), { id: kind, result: { dirty: 0, appearance } });
    assert.equal(x.themeListeners.size, 0, 'a matching kind returns without blocking');
  }
  x.close();
});
test('startup appearance: cancel id, socket loss and deactivation remove listeners and old replies', async () => {
  for (const cancel of ['id', 'socket', 'deactivate']) {
    const x = await loadBridge();
    x.receive({ type: 'editor_status', id: 902, appearance: 'light' });
    assert.equal(x.themeListeners.size, 1);
    if (cancel === 'id') x.receive({ type: 'editor_status', id: 902, cancel: true });
    if (cancel === 'socket') x.sock.emit('close');
    if (cancel === 'deactivate') x.close();
    await flushTheme();
    assert.equal(x.themeListeners.size, 0, cancel);
    x.changeTheme(1); await flushTheme();
    assert.ok(!x.sent.some(m => m.result), cancel + ': a late theme does not answer ready');
    if (cancel === 'id') assert.match(x.sent.at(-1).error, /取消/);
    else assert.equal(x.sent.length, 0, 'an ended connection cannot reply into a replacement');
    x.close();
  }
});
test('startup appearance: cancelling one window does not cancel another window', async () => {
  const a = await loadBridge(), b = await loadBridge();
  a.receive({ type: 'editor_status', id: 1, appearance: 'light' });
  b.receive({ type: 'editor_status', id: 1, appearance: 'light' });
  a.receive({ type: 'editor_status', id: 1, cancel: true }); await flushTheme();
  assert.equal(a.themeListeners.size, 0); assert.equal(b.themeListeners.size, 1);
  b.changeTheme(4); await flushTheme();
  assert.equal(b.sent.at(-1).result.appearance, 'light');
  a.close(); b.close();
});

test('socket framer handles split chunks, Buffer chunks, and stops if socket disconnects mid-chunk', async () => {
  const x = await loadBridge();
  const payload = JSON.stringify({ type: 'editor_status', id: 701 }) + '\n' + JSON.stringify({ type: 'editor_status', id: 702 }) + '\n';
  // Split first line across 3 string chunks + a Buffer chunk.
  x.sock.emit('data', payload.slice(0, 10));
  x.sock.emit('data', payload.slice(10, 22));
  x.sock.emit('data', Buffer.from(payload.slice(22)));
  await sleep(10);
  assert.deepEqual(x.sent.map((m) => m.id), [701, 702]);
  x.sent.length = 0;

  // If onLine closes/disconnects the socket, subsequent lines in the same chunk must not run.
  const two = JSON.stringify({ type: 'editor_status', id: 703, appearance: 'light' }) + '\n' + JSON.stringify({ type: 'editor_status', id: 704 }) + '\n';
  x.sock.emit('close');
  x.sock.emit('data', two);
  await sleep(10);
  assert.equal(x.sent.length, 0);
  x.close();
});

test('FS watcher short-circuits clean/unopened URIs, deduplicates in-flight bursts, and does not block on undismissed toast', async () => {
  let cleanToStrings = 0;
  const cleanDoc = textDoc('/repo/clean.go', 'x\n');
  cleanDoc.uri.toString = () => { cleanToStrings++; return 'file:///repo/clean.go'; };
  const dirtyDoc = textDoc('/repo/dirty.go', 'mine\n', { dirty: true });
  const disk = { '/repo/dirty.go': 'mine\n' };
  const x = await loadBridge({ textDocuments: [cleanDoc, dirtyDoc], disk });

  // Unopened or clean files do not call uri.toString() or readFile.
  let probeToStrings = 0;
  const probeUri = { scheme: 'file', fsPath: '/repo/clean.go', toString: () => { probeToStrings++; return 'file:///repo/clean.go'; } };
  x.on.diskChange(probeUri);
  assert.equal(probeToStrings, 0);
  assert.equal(cleanToStrings, 0);
  assert.equal(x.reads.length, 0);

  // Burst of diskChanged while readFile is slow: deduplicates and reruns once to catch later edit.
  let releaseRead;
  let readCalls = 0;
  const origRead = x.vscode.workspace.fs.readFile;
  x.vscode.workspace.fs.readFile = async (uri) => {
    readCalls++;
    if (readCalls === 1) {
      await new Promise((r) => { releaseRead = r; });
      throw new Error('transient rename gap');
    }
    return origRead(uri);
  };
  let resolveToast;
  x.vscode.window.showWarningMessage = async (text, ...items) => {
    x.warnings.push({ text, items });
    return new Promise((r) => { resolveToast = r; });
  };
  x.on.diskChange(dirtyDoc.uri);
  disk['/repo/dirty.go'] = 'agent v2\n';
  for (let i = 0; i < 10; i++) x.on.diskChange(dirtyDoc.uri);
  releaseRead();
  await sleep(15);
  assert.equal(readCalls, 2, 'transient readFile error preserved queued rerun and collapsed burst into 1 rerun');
  assert.equal(x.warnings.length, 1);

  // While the first toast is STILL undismissed, save (resolves conflict), edit again, and agent writes again.
  dirtyDoc.isDirty = false;
  x.on.save(dirtyDoc);
  await sleep(5);
  dirtyDoc.isDirty = true;
  disk['/repo/dirty.go'] = 'agent v3\n';
  x.on.diskChange(dirtyDoc.uri);
  await sleep(15);
  assert.equal(x.warnings.length, 2, 'undismissed toast must not block subsequent conflict checks');
  resolveToast?.();
  x.close();
});

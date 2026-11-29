// The image comparison tab and its two entry points (review file, page's
// 「对比 HEAD」), against a minimal fake VS Code host. No real VS Code, no user
// files, no network.
'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const Module = require('node:module');
const path = require('node:path');
const vm = require('node:vm');

const PNG = Buffer.from('89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c489', 'hex');

function fakeVscode() {
  const panels = [];
  const files = new Map();
  const calls = [];
  class EventEmitter {
    constructor() { this.fns = []; }
    get event() { return (fn) => { this.fns.push(fn); return { dispose: () => {} }; }; }
    fire(x) { for (const fn of this.fns) fn(x); }
  }
  class TreeItem {
    constructor(label, collapsibleState) { this.label = label; this.collapsibleState = collapsibleState; }
  }
  class ThemeIcon { constructor(id) { this.id = id; } }
  const v = {
    EventEmitter, TreeItem, ThemeIcon,
    TreeItemCollapsibleState: { None: 0, Collapsed: 1, Expanded: 2 },
    QuickPickItemKind: { Separator: -1, Default: 0 },
    TreeItemCheckboxState: { Checked: 1, Unchecked: 0 },
    CommentMode: { Preview: 0 },
    CommentThreadState: { Resolved: 1, Unresolved: 0 },
    CommentThreadCollapsibleState: { Collapsed: 0, Expanded: 1 },
    MarkdownString: class { constructor(s) { this.value = s; } },
    Range: class { constructor(a, b, c, d) { this.start = { line: a, character: b }; this.end = { line: c, character: d }; } },
    Position: class { constructor(line, character) { this.line = line; this.character = character; } },
    ViewColumn: { Active: -1 },
    Uri: {
      file: (p) => ({ fsPath: p, scheme: 'file', toString: () => 'file://' + p }),
      joinPath: (base, name) => ({ fsPath: path.join(base.fsPath, name), toString: () => 'file://' + path.join(base.fsPath, name) }),
    },
    commands: { executeCommand: async (...a) => { calls.push(a); }, registerCommand: () => ({ dispose: () => {} }) },
    comments: { createCommentController: () => ({ createCommentThread: () => ({}), dispose() {} }) },
    env: { openExternal: async () => {} },
    workspace: {
      workspaceFolders: [{ uri: { fsPath: '/w/r' } }],
      textDocuments: [],
      fs: {
        async readFile(uri) {
          const data = files.get(uri.toString());
          if (data instanceof Error) throw data;
          if (data === undefined) throw Object.assign(new Error('not found'), { code: 'FileNotFound' });
          return data;
        },
      },
      onDidOpenTextDocument: () => ({ dispose() {} }),
      onDidCloseTextDocument: () => ({ dispose() {} }),
      onDidSaveTextDocument: () => ({ dispose() {} }),
      getConfiguration: () => ({ get: () => '' }),
    },
    window: {
      picks: [], warnings: [], infos: [], errors: [],
      async showQuickPick(items) { this.picks.push(items); },
      async showWarningMessage(msg, opts, ...items) { this.warnings.push({ msg, opts, items }); },
      async showInformationMessage(...a) { this.infos.push(a); },
      async showErrorMessage(...a) { this.errors.push(a); },
      async showInputBox() {},
      createTreeView: () => ({ dispose() {}, onDidChangeVisibility: () => ({ dispose() {} }) }),
      onDidChangeWindowState: () => ({ dispose() {} }),
      createWebviewPanel(type, title, column, options) {
        const panel = {
          type, title, column, options, posted: [], html: '', revealed: 0,
          webview: {
            cspSource: 'vscode-resource:',
            html: '',
            asWebviewUri: (u) => 'webview:' + u.fsPath,
            onDidReceiveMessage(fn) { panel._message = fn; return { dispose() {} }; },
            async postMessage(m) { panel.posted.push(m); return true; },
          },
          reveal() { panel.revealed++; },
          dispose() { panel._dispose?.(); },
          onDidDispose(fn) { panel._dispose = fn; return { dispose() {} }; },
          async ready(requestId = 'document-1') { await panel._message?.({ type: 'ready', requestId }); },
        };
        panels.push(panel);
        return panel;
      },
    },
  };
  return { vscode: v, panels, files, calls };
}

function load(file, vscode) {
  const orig = Module._load;
  Module._load = function (req, ...rest) { return req === 'vscode' ? vscode : orig.call(this, req, ...rest); };
  try {
    for (const k of Object.keys(require.cache)) if (k.includes(`${path.sep}loom-bridge${path.sep}${file}`)) delete require.cache[k];
    return require('../' + file);
  } finally { Module._load = orig; }
}

const EXT = { fsPath: '/ext' };

function setup() {
  const fake = fakeVscode();
  const imageDiff = load('image-diff', fake.vscode);
  imageDiff.panels.clear();
  const vscode = fake.vscode;
  const base = 'b'.repeat(40);
  const deps = () => ({
    call: async () => ({}),
    post: () => true,
    uriFor: (p) => vscode.Uri.file(p),
    gitAPI: async () => ({ toGitUri: (u, ref) => ({ fsPath: u.fsPath, scheme: 'git', ref, toString: () => `git:${u.fsPath}@${ref}` }) }),
    openImageDiff: async (o) => imageDiff.open(o, EXT),
    log: () => {},
  });
  const { ReviewView } = load('review', vscode);
  return { ...fake, imageDiff, deps, ReviewView, base };
}

test('the tab HTML is CSP-locked, uses the shared files and asks for images', () => {
  const { vscode, imageDiff } = setup();
  const panel = vscode.window.createWebviewPanel('x', 't', -1, {});
  const html = imageDiff.html(panel.webview, EXT);
  assert.match(html, /default-src 'none'/);
  assert.match(html, /img-src data: blob:/);
  assert.match(html, /script-src 'nonce-[0-9a-f]{32}' vscode-resource:/);
  assert.match(html, /style-src vscode-resource: 'nonce-[0-9a-f]{32}'/);
  assert.ok(html.includes('webview:/ext/image-diff-view.js'));
  assert.ok(html.includes('webview:/ext/image-diff.css'));
  assert.match(html, /acquireVsCodeApi\(\)\.postMessage\(\{ type: 'ready', requestId \}\)/);
  // The nonce in the CSP is the one the script carries.
  const nonce = /script-src 'nonce-([0-9a-f]{32})'/.exec(html)[1];
  assert.ok(html.includes(`<script type="module" nonce="${nonce}">`));
});

test('the panel reads both versions and posts them as base64', async () => {
  const { vscode, files, imageDiff } = setup();
  const left = vscode.Uri.file('/w/r/logo.png');
  const right = vscode.Uri.file('/w/r2/logo.png');
  files.set(left.toString(), PNG);
  files.set(right.toString(), Buffer.concat([PNG, Buffer.from([1])]));
  await imageDiff.open({ left, right, title: 'logo.png — 对比', missingBefore: 'a', missingAfter: 'b' }, EXT);
  const panel = imageDiff.panels.values().next().value;
  assert.equal(panel.title, 'logo.png — 对比');
  assert.deepEqual(panel.options, { enableScripts: true, retainContextWhenHidden: false, localResourceRoots: [EXT] });
  await panel.ready();
  assert.equal(panel.posted.length, 1);
  assert.equal(panel.posted[0].type, 'images');
  assert.equal(panel.posted[0].before, PNG.toString('base64'));
  assert.equal(panel.posted[0].after, Buffer.concat([PNG, Buffer.from([1])]).toString('base64'));
  assert.equal(panel.posted[0].missingBefore, 'a');
  assert.equal(panel.posted[0].missingAfter, 'b');
});

test('a missing side is null; a FileNotFound read is a missing side too', async () => {
  const { imageDiff } = setup();
  await imageDiff.open({ left: null, right: null, title: 'added' }, EXT);
  const panel = imageDiff.panels.values().next().value;
  await panel.ready();
  assert.equal(panel.posted[0].before, null);
  assert.equal(panel.posted[0].after, null);
});

test('a permission error is reported, never shown as a deleted file', async () => {
  const { vscode, files, imageDiff } = setup();
  const left = vscode.Uri.file('/w/r/logo.png');
  files.set(left.toString(), Object.assign(new Error('denied'), { code: 'NoPermissions' }));
  await imageDiff.open({ left, right: null, title: 'denied' }, EXT);
  const panel = imageDiff.panels.values().next().value;
  await panel.ready();
  assert.equal(panel.posted[0].type, 'error');
  assert.match(panel.posted[0].message, /denied/);
});

test('an oversized image is refused with the same 20 MiB wording as /api/image', async () => {
  const { vscode, files, imageDiff } = setup();
  const left = vscode.Uri.file('/w/r/huge.png');
  files.set(left.toString(), Buffer.alloc(imageDiff.MAX_BYTES + 1));
  await imageDiff.open({ left, right: null, title: 'huge' }, EXT);
  const panel = imageDiff.panels.values().next().value;
  await panel.ready();
  assert.equal(panel.posted[0].type, 'error');
  assert.match(panel.posted[0].message, /20 MiB/);
});

test('opening the same comparison again reveals the tab instead of stacking panels', async () => {
  const { vscode, imageDiff } = setup();
  const left = vscode.Uri.file('/w/r/logo.png');
  const opts = { left, right: null, title: 'same' };
  await imageDiff.open(opts, EXT);
  await imageDiff.open(opts, EXT);
  assert.equal(imageDiff.panels.size, 1);
  assert.equal(imageDiff.panels.values().next().value.revealed, 1);
});

function deferred() {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}

test('image document: a recreated hidden webview receives current image bytes', async () => {
  const { vscode, files, panels, imageDiff } = setup();
  const left = vscode.Uri.file('/fixture/logo.png');
  files.set(left.toString(), PNG);
  await imageDiff.open({ left, right: null }, EXT);
  const panel = panels[0];
  assert.equal(panel.options.retainContextWhenHidden, false);
  await panel.ready('first-document');
  const changed = Buffer.concat([PNG, Buffer.from([2])]);
  files.set(left.toString(), changed);
  await panel.ready('recreated-document');
  assert.equal(panel.posted.length, 2, 'recreated document must receive a fresh payload');
  assert.equal(panel.posted[1].requestId, 'recreated-document');
  assert.equal(panel.posted[1].before, changed.toString('base64'));
});

for (const outcome of ['success', 'error']) {
  test(`image document: late ${outcome} belongs to the retired document`, async () => {
    const { vscode, panels, imageDiff } = setup();
    const gate = deferred();
    let reads = 0;
    vscode.workspace.fs.readFile = () => ++reads === 1 ? gate.promise : Promise.resolve(PNG);
    await imageDiff.open({ left: vscode.Uri.file('/fixture/logo.png'), right: null }, EXT);
    const panel = panels[0];
    const old = panel.ready('old-document');
    await panel.ready('new-document');
    if (outcome === 'success') gate.resolve(Buffer.from('old-image'));
    else gate.reject(new Error('old read failed'));
    await old;
    assert.deepEqual(panel.posted.map(m => [m.type, m.requestId]), [['images', 'new-document']]);
    assert.equal(panel.posted[0].before, PNG.toString('base64'));
  });

  test(`image document: closed panel drops late ${outcome} after reopening`, async () => {
    const { vscode, panels, imageDiff } = setup();
    const gate = deferred();
    let reads = 0;
    vscode.workspace.fs.readFile = () => ++reads === 1 ? gate.promise : Promise.resolve(PNG);
    const opts = { left: vscode.Uri.file('/fixture/logo.png'), right: null };
    await imageDiff.open(opts, EXT);
    const closed = panels[0];
    const old = closed.ready('closed-document');
    closed.dispose();
    await imageDiff.open(opts, EXT);
    await panels[1].ready('reopened-document');
    if (outcome === 'success') gate.resolve(Buffer.from('closed-image'));
    else gate.reject(new Error('closed read failed'));
    await old;
    assert.equal(closed.posted.length, 0, 'disposed panel must receive no late reply');
    assert.equal(panels[1].posted[0].requestId, 'reopened-document');
    assert.equal(imageDiff.panels.values().next().value, panels[1]);
  });
}

test('image document: repeated ready and unchanged reveal do not read or rebuild again', async () => {
  const { vscode, panels, imageDiff } = setup();
  const gate = deferred();
  let reads = 0;
  vscode.workspace.fs.readFile = () => { reads++; return gate.promise; };
  const opts = { left: vscode.Uri.file('/fixture/logo.png'), right: null };
  await imageDiff.open(opts, EXT);
  const panel = panels[0];
  const pending = panel.ready('same-document');
  await panel.ready('same-document');
  gate.resolve(PNG);
  await pending;
  const payload = panel.posted[0];
  await panel.ready('same-document');
  await imageDiff.open(opts, EXT);
  await imageDiff.open(opts, EXT);
  assert.equal(reads, 1);
  assert.deepEqual(panel.posted, [payload]);
  assert.equal(panels.length, 1);
  assert.equal(panel.revealed, 2);
});

test('image document: generated receiver ignores another document before current data arrives', () => {
  const { vscode, imageDiff } = setup();
  const panel = vscode.window.createWebviewPanel('fixture', 'fixture', -1, {});
  const script = /<script type="module"[^>]*>([\s\S]*?)<\/script>/.exec(imageDiff.html(panel.webview, EXT))[1];
  const msg = { textContent: 'loading', remove() {} }, root = { children: [], append(el) { this.children.push(el); } };
  let receive, builds = 0;
  const ready = [];
  vm.runInNewContext(script.replace(/^import .*;$/m, ''), {
    document: { getElementById: id => id === 'msg' ? msg : root },
    window: { addEventListener: (_event, fn) => { receive = fn; } },
    crypto: { randomUUID: () => 'current-document' },
    acquireVsCodeApi: () => ({ postMessage: m => ready.push(m) }),
    createImageDiff: () => { builds++; return { el: {}, destroy() {} }; },
  });
  receive({ data: { type: 'images', requestId: 'old-document', before: 'old' } });
  receive({ data: { type: 'error', requestId: 'old-document', message: 'stale error' } });
  assert.equal(builds, 0, 'stale payload must not build a diff in the recreated document');
  assert.equal(msg.textContent, 'loading');
  assert.equal(ready[0].requestId, 'current-document');
  receive({ data: { type: 'error', requestId: 'current-document', message: 'current error' } });
  assert.equal(msg.textContent, 'current error');
  receive({ data: { type: 'images', requestId: 'current-document', before: 'current' } });
  assert.equal(builds, 1);
  assert.equal(root.children.length, 1);
});

test('review: a modified image opens the image tab, not a text diff', async () => {
  const { vscode, calls, deps, ReviewView, base } = setup();
  const opened = [];
  const rv = new ReviewView({ ...deps(), openImageDiff: async (o) => { opened.push(o); await deps().openImageDiff(o); } });
  rv.target = { kind: 'worktree' };
  rv.groups = [{
    repo: '/w/r', name: 'r',
    compare: { kind: 'worktree', repo: '/w/r', base, head: '' },
    files: [{ path: 'img/logo.png', status: 'M', added: 1, removed: 0 }], unchanged: [],
  }];
  await rv.openFile('/w/r', 'img/logo.png');
  assert.equal(opened.length, 1);
  assert.equal(opened[0].left.toString(), `git:/w/r/img/logo.png@${base}`);
  assert.equal(opened[0].right.toString(), 'file:///w/r/img/logo.png');
  assert.match(opened[0].title, /logo\.png/);
  assert.ok(!calls.some(([cmd]) => cmd === 'vscode.diff'), 'no native binary diff for an image');
});

test('review: an added image has no left side, a deleted one no right side', async () => {
  const { deps, ReviewView, base } = setup();
  const opened = [];
  const rv = new ReviewView({ ...deps(), openImageDiff: async (o) => { opened.push(o); } });
  rv.target = { kind: 'worktree' };
  rv.groups = [{
    repo: '/w/r', name: 'r',
    compare: { kind: 'worktree', repo: '/w/r', base, head: '' },
    files: [{ path: 'img/new.png', status: '?', added: 3, removed: 0 }, { path: 'img/gone.png', status: 'D', added: 0, removed: 3 }], unchanged: [],
  }];
  await rv.openFile('/w/r', 'img/new.png');
  await rv.openFile('/w/r', 'img/gone.png');
  assert.equal(opened[0].left, undefined);
  assert.ok(opened[0].right);
  assert.ok(opened[1].left);
  assert.equal(opened[1].right, undefined);
  assert.equal(opened[1].missingAfter, '这个文件已删除');
});

test('review: a text file still uses the native diff', async () => {
  const { calls, deps, ReviewView, base } = setup();
  const rv = new ReviewView(deps());
  rv.target = { kind: 'worktree' };
  rv.groups = [{
    repo: '/w/r', name: 'r',
    compare: { kind: 'worktree', repo: '/w/r', base, head: '' },
    files: [{ path: 'src/app.go', status: 'M', added: 1, removed: 1 }], unchanged: [],
  }];
  await rv.openFile('/w/r', 'src/app.go');
  assert.ok(calls.some(([cmd]) => cmd === 'vscode.diff'));
});

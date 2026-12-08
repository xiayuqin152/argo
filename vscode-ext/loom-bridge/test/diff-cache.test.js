'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const Module = require('node:module');

function loadExtensionWithMockVscode(vscodeMock) {
  const origLoad = Module._load;
  Module._load = (request, parent, isMain) => (request === 'vscode' ? vscodeMock : origLoad(request, parent, isMain));
  try {
    delete require.cache[require.resolve('../extension')];
    return require('../extension');
  } finally {
    Module._load = origLoad;
  }
}

function makeVscodeMock() {
  const diffCommands = [];
  const closeDocListeners = [];
  const tabChangeListeners = [];
  const providers = new Map();
  const textDocuments = [];
  const tabGroupsAll = [];

  const vscode = {
    Uri: {
      from({ scheme, path }) {
        return { scheme, path, toString: () => `${scheme}:${path}` };
      },
      file(p) {
        return { scheme: 'file', path: p, fsPath: p, toString: () => `file://${p}` };
      },
    },
    commands: {
      async executeCommand(cmd, ...args) {
        if (cmd === 'vscode.diff') diffCommands.push(args);
      },
      registerCommand() { return { dispose() {} }; },
    },
    languages: {
      registerDefinitionProvider() { return { dispose() {} }; },
      registerDocumentSymbolProvider() { return { dispose() {} }; },
      registerWorkspaceSymbolProvider() { return { dispose() {} }; },
      registerCodeActionsProvider() { return { dispose() {} }; },
      createDiagnosticCollection() { return { set() {}, delete() {}, clear() {}, dispose() {} }; },
      onDidChangeDiagnostics() { return { dispose() {} }; },
    },
    workspace: {
      textDocuments,
      registerTextDocumentContentProvider(scheme, provider) {
        providers.set(scheme, provider);
        return { dispose() { providers.delete(scheme); } };
      },
      onDidCloseTextDocument(fn) {
        closeDocListeners.push(fn);
        return { dispose() {} };
      },
      onDidChangeWorkspaceFolders() { return { dispose() {} }; },
      onDidSaveTextDocument() { return { dispose() {} }; },
      onDidChangeTextDocument() { return { dispose() {} }; },
      onDidOpenTextDocument() { return { dispose() {} }; },
      onDidCreateFiles() { return { dispose() {} }; },
      onDidDeleteFiles() { return { dispose() {} }; },
      onDidRenameFiles() { return { dispose() {} }; },
      registerFileSystemProvider() { return { dispose() {} }; },
    },
    window: {
      activeColorTheme: { kind: 2 },
      activeTextEditor: null,
      tabGroups: {
        all: tabGroupsAll,
        onDidChangeTabs(fn) {
          tabChangeListeners.push(fn);
          return { dispose() {} };
        },
      },
      createOutputChannel() { return { appendLine() {}, dispose() {} }; },
      createTextEditorDecorationType() { return { dispose() {} }; },
      createTreeView() {
        return {
          visible: false,
          onDidChangeCheckboxState() { return { dispose() {} }; },
          onDidChangeVisibility() { return { dispose() {} }; },
          dispose() {},
        };
      },
      onDidChangeWindowState() { return { dispose() {} }; },
      onDidChangeTextEditorSelection() { return { dispose() {} }; },
      onDidChangeActiveTextEditor() { return { dispose() {} }; },
      onDidChangeVisibleTextEditors() { return { dispose() {} }; },
      onDidChangeActiveColorTheme() { return { dispose() {} }; },
      registerWebviewViewProvider() { return { dispose() {} }; },
      registerCustomEditorProvider() { return { dispose() {} }; },
    },
    extensions: {
      getExtension() { return null; },
    },
    comments: {
      createCommentController() { return { dispose() {} }; },
    },
    CodeActionKind: { QuickFix: 'quickfix' },
    ColorThemeKind: { Light: 1, Dark: 2, HighContrast: 3, HighContrastLight: 4 },
    EventEmitter: class {
      constructor() { this.event = () => ({ dispose() {} }); }
      fire() {}
      dispose() {}
    },
  };

  return { vscode, diffCommands, closeDocListeners, tabChangeListeners, providers, textDocuments, tabGroupsAll };
}

test('VSCODE-01: showDiff raises MAX_DIFF_DOCS to 512 and never evicts open textDocuments or tabGroups', async () => {
  const mock = makeVscodeMock();
  const ext = loadExtensionWithMockVscode(mock.vscode);
  const { DIFF_SCHEME, MAX_DIFF_DOCS, diffContent, showDiff } = ext._diffCache;

  assert.equal(MAX_DIFF_DOCS, 512);
  assert.equal(ext._limits.MAX_SELECTION, 64 * 1024);
  assert.equal(ext._limits.MAX_DOCUMENT, 5 * 1024 * 1024);

  // Open diff #1 (backed by open TextDocument) and diff #2 (backed by open TabInputTextDiff in tabGroups).
  await showDiff({ path: '/repo/open-doc.js', oldContent: 'old-doc', content: 'new-doc' });
  const [openDocLeft, openDocRight] = mock.diffCommands[0];
  mock.textDocuments.push(
    { uri: openDocLeft, isClosed: false },
    { uri: openDocRight, isClosed: false },
  );

  await showDiff({ path: '/repo/open-tab.js', oldContent: 'old-tab', content: 'new-tab' });
  const [openTabLeft, openTabRight] = mock.diffCommands[1];
  mock.tabGroupsAll.push({
    tabs: [
      { input: { original: openTabLeft, modified: openTabRight } },
    ],
  });

  // Diff #3 is backed by a single-URI TabInputText.
  await showDiff({ path: '/repo/single-tab.js', oldContent: 'old-single', content: 'new-single' });
  const [singleLeft, singleRight] = mock.diffCommands[2];
  mock.tabGroupsAll[0].tabs.push({ input: { uri: singleLeft } });

  // Open 260 more diffs (520 entries), pushing total past 512.
  for (let i = 0; i < 260; i++) {
    await showDiff({ path: `/repo/f${i}.js`, oldContent: `old-${i}`, content: `new-${i}` });
  }

  assert.equal(diffContent.size, 512, 'closed diff entries are evicted to stay at MAX_DIFF_DOCS');
  // All open diff entries must remain intact!
  assert.equal(diffContent.get(openDocLeft.path), 'old-doc', 'open textDocument left entry preserved');
  assert.equal(diffContent.get(openDocRight.path), 'new-doc', 'open textDocument right entry preserved');
  assert.equal(diffContent.get(openTabLeft.path), 'old-tab', 'open TabInputTextDiff original preserved');
  assert.equal(diffContent.get(openTabRight.path), 'new-tab', 'open TabInputTextDiff modified preserved');
  assert.equal(diffContent.get(singleLeft.path), 'old-single', 'open TabInputText uri preserved');
  // Unopened right half of diff #3 was eligible for eviction.
  assert.equal(diffContent.has(singleRight.path), false, 'closed diff entry evicted before open ones');

  // Even if >512 diff entries are ALL open simultaneously, showDiff terminates cleanly without evicting any open entry or the new pair.
  diffContent.clear();
  mock.textDocuments.length = 0;
  mock.tabGroupsAll.length = 0;
  for (let i = 0; i < 260; i++) {
    const kL = `/open/${i}/L.js`;
    const kR = `/open/${i}/R.js`;
    diffContent.set(kL, `L${i}`);
    diffContent.set(kR, `R${i}`);
    mock.textDocuments.push(
      { uri: { scheme: DIFF_SCHEME, path: kL }, isClosed: false },
      { uri: { scheme: DIFF_SCHEME, path: kR }, isClosed: false },
    );
  }
  assert.equal(diffContent.size, 520);
  await showDiff({ path: '/repo/overflow.js', oldContent: 'ov-old', content: 'ov-new' });
  const [ovLeft, ovRight] = mock.diffCommands.at(-1);
  assert.equal(diffContent.size, 522, 'all 520 open entries plus newly created pair are kept without infinite loop');
  assert.equal(diffContent.get('/open/0/L.js'), 'L0');
  assert.equal(diffContent.get(ovLeft.path), 'ov-old');
  assert.equal(diffContent.get(ovRight.path), 'ov-new');
});

test('VSCODE-01: onDidCloseTextDocument keeps content while tab stays open, and tab close cleans it up', async () => {
  const mock = makeVscodeMock();
  const prevSocket = process.env.LOOM_BRIDGE_SOCKET;
  delete process.env.LOOM_BRIDGE_SOCKET;
  try {
    const ext = loadExtensionWithMockVscode(mock.vscode);
    const context = { subscriptions: [], extensionUri: mock.vscode.Uri.file('/ext') };
    await ext.activate(context);

    const { DIFF_SCHEME, diffContent, showDiff } = ext._diffCache;
    await showDiff({ path: '/repo/a.js', oldContent: 'before', content: 'after' });
    const [left, right] = mock.diffCommands[0];
    const diffTab = { input: { original: left, modified: right } };
    mock.tabGroupsAll.push({ tabs: [diffTab] });

    // VS Code unloads the inactive TextDocument while the diff tab is still open in tabGroups.
    for (const fn of mock.closeDocListeners) fn({ uri: left, isClosed: true });
    assert.equal(diffContent.get(left.path), 'before', 'must keep diff content while tab remains open');
    assert.equal(mock.providers.get(DIFF_SCHEME).provideTextDocumentContent(left), 'before');

    // Once the user closes the tab, tabGroups.onDidChangeTabs cleans up the unloaded diff entry.
    mock.tabGroupsAll[0].tabs = [];
    for (const fn of mock.tabChangeListeners) fn({ opened: [], changed: [], closed: [diffTab] });
    assert.equal(diffContent.has(left.path), false, 'closed tab without open TextDocument is freed');
    assert.equal(diffContent.has(right.path), false, 'both sides of closed tab are freed');

    // Multi-diff tab inputs (TabInputTextMultiDiff: input.textDiffs) are also preserved while open and cleaned on close.
    await showDiff({ path: '/repo/multi.js', oldContent: 'm-old', content: 'm-new' });
    const [mLeft, mRight] = mock.diffCommands[1];
    const multiTab = { input: { textDiffs: [{ original: mLeft, modified: mRight }] } };
    mock.tabGroupsAll[0].tabs = [multiTab];
    for (const fn of mock.closeDocListeners) fn({ uri: mLeft, isClosed: true });
    assert.equal(diffContent.get(mLeft.path), 'm-old', 'multi-diff tab keeps unloaded virtual document');
    mock.tabGroupsAll[0].tabs = [];
    for (const fn of mock.tabChangeListeners) fn({ opened: [], changed: [], closed: [multiTab] });
    assert.equal(diffContent.has(mLeft.path), false, 'closing multi-diff tab frees original');
    assert.equal(diffContent.has(mRight.path), false, 'closing multi-diff tab frees modified');

    ext.deactivate();
  } finally {
    if (prevSocket !== undefined) process.env.LOOM_BRIDGE_SOCKET = prevSocket;
  }
});

test('VSCODE-01: concurrent in-flight showDiff entries are protected from pruning, and failed opens clean up', async () => {
  const mock = makeVscodeMock();
  const resolvers = [];
  let failNext = false;
  mock.vscode.commands.executeCommand = (cmd, ...args) => {
    if (cmd !== 'vscode.diff') return Promise.resolve();
    mock.diffCommands.push(args);
    if (failNext) {
      failNext = false;
      return Promise.reject(new Error('diff failed'));
    }
    return new Promise((resolve) => resolvers.push(resolve));
  };

  const ext = loadExtensionWithMockVscode(mock.vscode);
  const { DIFF_SCHEME, diffContent, pendingDiffPaths, pruneDiffContent, showDiff } = ext._diffCache;

  // Fill diffContent with 512 already-open entries.
  for (let i = 0; i < 256; i++) {
    const kL = `/busy/${i}/L.js`;
    const kR = `/busy/${i}/R.js`;
    diffContent.set(kL, `L${i}`);
    diffContent.set(kR, `R${i}`);
    mock.textDocuments.push(
      { uri: { scheme: DIFF_SCHEME, path: kL }, isClosed: false },
      { uri: { scheme: DIFF_SCHEME, path: kR }, isClosed: false },
    );
  }
  assert.equal(diffContent.size, 512);

  // Launch two concurrent showDiff calls before either vscode.diff completes.
  const p1 = showDiff({ path: '/repo/first.js', oldContent: 'first-old', content: 'first-new' });
  const [left1, right1] = mock.diffCommands[0];
  const p2 = showDiff({ path: '/repo/second.js', oldContent: 'second-old', content: 'second-new' });
  const [left2, right2] = mock.diffCommands[1];

  // Even an independent pruneDiffContent() (e.g. from tab close) must not evict in-flight pairs.
  pruneDiffContent();
  assert.equal(diffContent.get(left1.path), 'first-old', 'in-flight first showDiff left protected from concurrent showDiff/prune');
  assert.equal(diffContent.get(right1.path), 'first-new', 'in-flight first showDiff right protected from concurrent showDiff/prune');
  assert.equal(diffContent.get(left2.path), 'second-old', 'in-flight second showDiff left protected');
  assert.equal(diffContent.get(right2.path), 'second-new', 'in-flight second showDiff right protected');
  assert.equal(pendingDiffPaths.size, 4);

  resolvers.shift()();
  resolvers.shift()();
  await Promise.all([p1, p2]);
  assert.equal(pendingDiffPaths.size, 0, 'in-flight paths cleared once showDiff settles');

  // If vscode.diff fails, its unreferenced entries are cleaned up immediately.
  failNext = true;
  await assert.rejects(
    () => showDiff({ path: '/repo/broken.js', oldContent: 'b-old', content: 'b-new' }),
    /diff failed/,
  );
  const [brokenLeft, brokenRight] = mock.diffCommands[2];
  assert.equal(pendingDiffPaths.size, 0);
  assert.equal(diffContent.has(brokenLeft.path), false, 'failed showDiff cleans up left entry');
  assert.equal(diffContent.has(brokenRight.path), false, 'failed showDiff cleans up right entry');

  ext.deactivate();
  assert.equal(diffContent.size, 0, 'deactivate releases cached diff snapshots');
});

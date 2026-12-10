'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const { EventEmitter } = require('node:events');
const Module = require('node:module');

class FakeSocket extends EventEmitter {
  constructor() {
    super();
    this.encoding = null;
    this.destroyed = false;
    this.writes = [];
  }
  setEncoding(enc) { this.encoding = enc; }
  write(data) { this.writes.push(data); return true; }
  destroy() {
    if (this.destroyed) return;
    this.destroyed = true;
  }
}

function makeVscodeMock() {
  const disposable = () => ({ dispose() {} });
  return {
    Uri: {
      from({ scheme, path }) { return { scheme, path, toString: () => `${scheme}:${path}` }; },
      file(p) { return { scheme: 'file', path: p, fsPath: p, toString: () => `file://${p}` }; },
    },
    commands: {
      executeCommand: async () => {},
      registerCommand: disposable,
    },
    languages: {
      registerDefinitionProvider: disposable,
      registerDocumentSymbolProvider: disposable,
      registerWorkspaceSymbolProvider: disposable,
      registerCodeActionsProvider: disposable,
      createDiagnosticCollection() { return { set() {}, delete() {}, clear() {}, dispose() {} }; },
      onDidChangeDiagnostics: disposable,
    },
    workspace: {
      workspaceFile: null,
      workspaceFolders: [],
      textDocuments: [],
      registerTextDocumentContentProvider: disposable,
      onDidCloseTextDocument: disposable,
      onDidChangeWorkspaceFolders: disposable,
      onDidSaveTextDocument: disposable,
      onDidChangeTextDocument: disposable,
      onDidOpenTextDocument: disposable,
      onDidCreateFiles: disposable,
      onDidDeleteFiles: disposable,
      onDidRenameFiles: disposable,
      registerFileSystemProvider: disposable,
      getConfiguration() { return { get: (_k, d) => d }; },
    },
    window: {
      activeColorTheme: { kind: 2 },
      activeTextEditor: null,
      visibleTextEditors: [],
      tabGroups: { all: [], onDidChangeTabs: disposable },
      createOutputChannel() { return { appendLine() {}, dispose() {} }; },
      createTextEditorDecorationType: disposable,
      createTreeView() {
        return {
          visible: false,
          onDidChangeCheckboxState: disposable,
          onDidChangeVisibility: disposable,
          dispose() {},
        };
      },
      onDidChangeWindowState: disposable,
      onDidChangeTextEditorSelection: disposable,
      onDidChangeActiveTextEditor: disposable,
      onDidChangeVisibleTextEditors: disposable,
      onDidChangeActiveColorTheme: disposable,
      registerWebviewViewProvider: disposable,
      registerCustomEditorProvider: disposable,
      showWarningMessage() {},
    },
    extensions: { getExtension() { return null; } },
    comments: { createCommentController: disposable },
    CodeActionKind: { QuickFix: 'quickfix' },
    ColorThemeKind: { Light: 1, Dark: 2, HighContrast: 3, HighContrastLight: 4 },
    ThemeIcon: class { constructor(id) { this.id = id; } },
    TreeItem: class { constructor(label) { this.label = label; } },
    TreeItemCollapsibleState: { None: 0, Collapsed: 1, Expanded: 2 },
    EventEmitter: class {
      constructor() { this.event = disposable; }
      fire() {}
      dispose() {}
    },
  };
}

function loadExtensionWithMocks(vscodeMock, netMock, reviewViewSpy) {
  const origLoad = Module._load;
  Module._load = (request, parent, isMain) => {
    if (request === 'vscode') return vscodeMock;
    if (request === 'net') return netMock;
    if (request === './review' && reviewViewSpy) return reviewViewSpy;
    return origLoad(request, parent, isMain);
  };
  try {
    delete require.cache[require.resolve('../extension')];
    return require('../extension');
  } finally {
    Module._load = origLoad;
  }
}

test('deactivate destroys an in-flight connecting socket and blocks late connect hello', (t) => {
  const prevSocketEnv = process.env.LOOM_BRIDGE_SOCKET;
  process.env.LOOM_BRIDGE_SOCKET = '/tmp/loom-bridge-test.sock';
  t.after(() => {
    if (prevSocketEnv === undefined) delete process.env.LOOM_BRIDGE_SOCKET;
    else process.env.LOOM_BRIDGE_SOCKET = prevSocketEnv;
  });

  const sockets = [];
  const netMock = {
    createConnection() {
      const s = new FakeSocket();
      sockets.push(s);
      return s;
    },
  };
  let reviewConnectedCalls = 0;
  const reviewViewSpy = {
    activate() {
      return {
        onConnected() { reviewConnectedCalls += 1; },
        pickAgent: async () => null,
      };
    },
  };

  const ext = loadExtensionWithMocks(makeVscodeMock(), netMock, reviewViewSpy);
  const context = { subscriptions: [] };
  ext.activate(context);

  assert.equal(sockets.length, 1, 'activate should start one bridge connection');
  const inFlight = sockets[0];
  assert.equal(inFlight.destroyed, false);

  // Deactivate while the socket has not emitted 'connect' yet.
  ext.deactivate();
  assert.equal(inFlight.destroyed, true, 'deactivate must destroy in-flight connecting socket');

  // Even if an already-queued 'connect' event arrives after deactivate(), it must not register hello or notify reviewView.
  inFlight.destroyed = false;
  inFlight.emit('connect');
  assert.equal(inFlight.destroyed, true, 'late connect after deactivate must destroy the socket');
  assert.equal(inFlight.writes.length, 0, 'late connect after deactivate must never send hello');
  assert.equal(reviewConnectedCalls, 0, 'late connect after deactivate must never invoke reviewView.onConnected');

  // Emitting close after deactivate must not schedule a reconnect.
  inFlight.emit('close');
  assert.equal(sockets.length, 1, 'close after deactivate must not reconnect');
});

test('connected socket sends hello and deactivate destroys it cleanly', (t) => {
  const prevSocketEnv = process.env.LOOM_BRIDGE_SOCKET;
  process.env.LOOM_BRIDGE_SOCKET = '/tmp/loom-bridge-test-live.sock';
  t.after(() => {
    if (prevSocketEnv === undefined) delete process.env.LOOM_BRIDGE_SOCKET;
    else process.env.LOOM_BRIDGE_SOCKET = prevSocketEnv;
  });

  const sockets = [];
  const netMock = {
    createConnection() {
      const s = new FakeSocket();
      sockets.push(s);
      return s;
    },
  };
  let reviewConnectedCalls = 0;
  const reviewViewSpy = {
    activate() {
      return {
        onConnected() { reviewConnectedCalls += 1; },
        pickAgent: async () => null,
      };
    },
  };

  const ext = loadExtensionWithMocks(makeVscodeMock(), netMock, reviewViewSpy);
  ext.activate({ subscriptions: [] });
  assert.equal(sockets.length, 1);

  const live = sockets[0];
  live.emit('connect');
  assert.equal(live.destroyed, false);
  assert.ok(live.writes.some((w) => JSON.parse(w).type === 'hello'), 'live connection should send hello');
  assert.equal(reviewConnectedCalls, 1);

  ext.deactivate();
  assert.equal(live.destroyed, true, 'deactivate must destroy active socket');
  live.emit('close');
  assert.equal(sockets.length, 1);
});

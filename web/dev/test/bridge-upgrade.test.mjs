// Drive the shipped extension through its public activation and bridge
// socket callbacks, with a VS Code API stand-in (no VS Code/Agent process).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { EventEmitter } from 'node:events';
import { createRequire } from 'node:module';

const file = new URL('../../../vscode-ext/loom-bridge/extension.js', import.meta.url);
const require = createRequire(file);
const disposable = () => ({ dispose() {} });

test('extension advertises its loaded content hash and acknowledges reload before restarting host', async () => {
  const events = [];
  const socket = new EventEmitter();
  socket.setEncoding = () => {};
  socket.destroy = () => {};
  socket.write = (line) => { events.push({ message: JSON.parse(line) }); return true; };
  let connected = false;
  let settingsWrites = 0;
  const vscode = {
    ConfigurationTarget: { Global: 1 },
    window: { createOutputChannel: () => ({ appendLine() {}, dispose() {} }), onDidChangeTextEditorSelection: disposable, onDidChangeActiveTextEditor: disposable },
    workspace: { workspaceFolders: [{ uri: { fsPath: '/private/repo' } }], onDidChangeWorkspaceFolders: disposable, onDidOpenTextDocument: disposable, onDidSaveTextDocument: disposable, registerTextDocumentContentProvider: disposable, onDidCloseTextDocument: disposable,
      getConfiguration: () => ({ inspect: () => ({}), update: async () => { settingsWrites++; } }) },
    commands: { registerCommand: disposable, executeCommand: async (command) => { events.push({ command }); } },
    languages: { registerWorkspaceSymbolProvider: disposable, registerDefinitionProvider: disposable, registerDocumentSymbolProvider: disposable },
  };
  const module = { exports: {} };
  vm.runInNewContext(fs.readFileSync(file, 'utf8'), {
    module, process: { env: { LOOM_BRIDGE_SOCKET: '/private/test.sock' } }, setTimeout, clearTimeout,
    require: (name) => name === 'vscode' ? vscode : name === 'net' ? { createConnection: () => { connected = true; return socket; } }
      : name === './review' ? { activate: () => ({ onConnected() {} }) }
      : ['./diagnostics', './markdown-pdf', './ext'].includes(name) ? { activate: () => ({}) } : name === './fix-with-agent' ? { register() {} } : name === './images' ? { createImages: () => async () => {} } : name === './image-diff' ? { isImagePath: () => false, open: async () => ({ ok: true }) } : require(name),
  }, { filename: file.pathname });
  const activation = module.exports.activate({ subscriptions: [] });
  await activation;
  assert.equal(connected, true, 'activation announces the native bridge without waiting for settings');
  assert.equal(settingsWrites, 0, 'activation must not write user settings');
  try {
    events.length = 0; // activation also sets the ext visibility context
    socket.emit('connect');
    assert.equal(events[0].message.type, 'hello');
    assert.match(events[0].message.bridgeHash, /^[0-9a-f]{64}$/);
    assert.equal(events[0].message.bridgeHash, require('./content-hash'));
    socket.emit('data', JSON.stringify({ type: 'reload', id: 42 }) + '\n');
    await new Promise(setImmediate);
    assert.deepEqual(events.slice(1), [
      { message: { type: 'code_context' } },
      { message: { id: 42, result: { ok: true } } },
      { command: 'workbench.action.restartExtensionHost' },
    ]);
  } finally {
    module.exports.deactivate();
  }
});

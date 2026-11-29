// Loads loom-bridge's extension.js against a fake vscode API and bridge
// socket (shared by the bridge-*.test.mjs files).
import crypto from 'node:crypto';
import fs from 'node:fs';
import vm from 'node:vm';
import path from 'node:path';
import { EventEmitter } from 'node:events';
import codeContext from '../../../vscode-ext/loom-bridge/code-context.js';

export async function loadBridge({ textDocuments = [], executeCommand = async () => {}, activeTextEditor = null, source = null, disk = {} } = {}) {
  const on = {}, providers = {}, commands = {}, warnings = [], executed = [], reads = [];
  const sent = [];
  const themeListeners = new Set();
  const sock = new EventEmitter();
  sock.setEncoding = () => {};
  sock.write = (line) => sent.push(JSON.parse(line));
  sock.destroy = () => {};
  const disposable = () => ({ dispose() {} });
  const listen = (name) => (fn) => { on[name] = fn; return disposable(); };
  const vscode = {
    window: { createOutputChannel: () => ({ appendLine() {}, dispose() {} }), activeTextEditor, showTextDocument: async () => {},
      activeColorTheme: { kind: 2 },
      onDidChangeActiveColorTheme: (fn) => { themeListeners.add(fn); return { dispose: () => themeListeners.delete(fn) }; },
      showWarningMessage: async (text, ...items) => { warnings.push({ text, items }); return undefined; },
      onDidChangeTextEditorSelection: listen('selection'), onDidChangeActiveTextEditor: listen('activeEditor') },
    TextEditorSelectionChangeKind: { Keyboard: 1, Mouse: 2, Command: 3 },
    ColorThemeKind: { Light: 1, Dark: 2, HighContrast: 3, HighContrastLight: 4 },
    FileType: { File: 1, Directory: 2 },
    SymbolKind: new Proxy({}, { get: (_, k) => String(k) }),
    SymbolInformation: class { constructor(name, kind, container, location) { Object.assign(this, { name, kind, container, location }); } },
    Location: class { constructor(uri, range) { Object.assign(this, { uri, range }); } },
    Position: class { constructor(line, character) { Object.assign(this, { line, character }); } },
    Uri: class Uri { static file(p) { return Object.assign(new Uri(), { scheme: 'file', fsPath: p, toString: () => 'file://' + p }); } },
    commands: { registerCommand: (id, fn) => { commands[id] = fn; return disposable(); }, executeCommand: async (id, ...a) => { executed.push(id); return executeCommand(id, ...a); } },
    workspace: {
      workspaceFolders: [{ uri: { scheme: 'file', fsPath: '/repo' } }],
      textDocuments,
      onDidChangeWorkspaceFolders: disposable, onDidOpenTextDocument: listen('open'),
      registerTextDocumentContentProvider: disposable, onDidCloseTextDocument: listen('close'),
      onDidSaveTextDocument: listen('save'), onDidChangeTextDocument: listen('change'), onWillSaveTextDocument: listen('willSave'),
      fs: { readFile: async (uri) => { reads.push(uri.fsPath); if (!(uri.fsPath in disk)) throw new Error('ENOENT'); return Buffer.from(disk[uri.fsPath]); },
        stat: async (uri) => ({ type: uri.fsPath.endsWith('/') || !/\.[a-z]+$/.test(uri.fsPath) ? 2 : 1 }) },
      createFileSystemWatcher: () => ({ onDidChange: listen('diskChange'), dispose() {} }),
      // VS Code 1.109: the bytes a save writes, BOM included, in the
      // document's encoding. GBK knows only 中文 here; anything else throws.
      encode: async (text, opts) => {
        if (typeof opts?.encoding !== 'string' || !opts.uri) throw new Error('encode needs { uri, encoding }');
        if (opts.encoding === 'utf8') return new Uint8Array(Buffer.from(text));
        if (opts.encoding === 'utf8bom') return new Uint8Array(Buffer.concat([Buffer.from([0xef, 0xbb, 0xbf]), Buffer.from(text)]));
        if (opts.encoding !== 'gbk') throw new Error('unknown encoding ' + opts.encoding);
        const gbk = { 中: [0xd6, 0xd0], 文: [0xce, 0xc4] };
        return new Uint8Array([...text].flatMap((c) => gbk[c] || (c.charCodeAt(0) < 0x80 ? [c.charCodeAt(0)] : (() => { throw new Error('no GBK for ' + c); })())));
      },
    },
    languages: {
      registerWorkspaceSymbolProvider: disposable,
      registerDefinitionProvider: (_, p) => { providers.definition = p; return disposable(); },
      registerDocumentSymbolProvider: (_, p) => { providers.symbols = p; return disposable(); },
    },
  };
  const sandbox = {
    module: { exports: {} }, process: { env: { LOOM_BRIDGE_SOCKET: '/fake.sock' } },
    setTimeout, clearTimeout, Buffer,
    require: (name) => {
      if (name === 'vscode') return vscode;
      if (name === 'net') return { createConnection: () => sock };
      if (name === 'fs') return fs;
      if (name === 'path') return path;
      if (name === 'crypto') return crypto;
      if (name === './review') return { activate: () => ({ onConnected() {} }) };
      if (name === './ext') return { activate() {} };
      if (name === './diagnostics' || name === './markdown-pdf') return { activate() {} };
      if (name === './markdown-plugin') return {};
      if (name === './content-hash') return 'test-hash';
      if (name === './code-context') return codeContext;
      if (name === './report-version') return {};
      if (name === './images') return { createImages: () => async () => {} };
      // Its own tests: vscode-ext/loom-bridge/test/image-diff.test.js. The
      // bridge tests only need the two entry points extension.js uses.
      if (name === './image-diff') return { isImagePath: () => false, open: async () => ({ ok: true }) };
      if (name === './fix-with-agent') return { register() {} }; // its own tests: vscode-ext/loom-bridge/test/fix-with-agent.test.js
      throw new Error(name);
    },
  };
  vm.runInNewContext(source ?? fs.readFileSync(new URL('../../../vscode-ext/loom-bridge/extension.js', import.meta.url), 'utf8'), sandbox);
  await sandbox.module.exports.activate({ subscriptions: [] });
  sock.emit('connect');
  sent.length = 0;
  // Answer loomd → extension: feed one line on the socket.
  const receive = (msg) => sock.emit('data', JSON.stringify(msg) + '\n');
  return { sent, sock, on, providers, commands, warnings, executed, disk, reads, vscode, receive, themeListeners,
    changeTheme: (kind) => { vscode.window.activeColorTheme = { kind }; for (const fn of [...themeListeners]) fn({ kind }); },
    onSave: (doc) => on.save(doc), close: () => sandbox.module.exports.deactivate() };
}

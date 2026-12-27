import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { codePath, findPathTokens } from '../../js/path-tokens.js';
import { chatSourceFile } from '../../js/chat-source-links-model.js';
import { contextExists, contextRoots } from '../../js/contexts.js';
import { resolveTermPath } from '../../js/linkage.js';
import { isImage, previewKind, previewsPath } from '../../js/images-model.js';
import { createDOM } from './support/overlay-dom.mjs';

const read = (rel) => fs.readFileSync(new URL(`../../${rel}`, import.meta.url), 'utf8');

const SAMPLE_SOURCE = {
  hostID: 'host-1',
  ws: 'ws-1',
  ctx: 'root:/workspace/repos/argo/main',
  terminal: 'term-1',
  cwd: '/workspace/repos/argo/worktrees/stage56',
  home: '/home/dev',
};

test('path-tokens & chatSourceFile reject bare extensions, git branches, and MIME/command slashes while keeping real files', () => {
  // 1. Bare extensions (.zip, .json, .dmg, .woff2) must NOT match codePath, findPathTokens, or chatSourceFile
  for (const bare of ['.zip', '.json', '.dmg', '.woff2', '.js', '..go']) {
    assert.equal(codePath(bare), null, `expected codePath(${bare}) to be null`);
    assert.equal(chatSourceFile(bare, SAMPLE_SOURCE, false), null, `expected chatSourceFile(${bare}) to be null`);
  }
  assert.deepEqual(findPathTokens('产物包含 `.zip` / `.json` 以及 .dmg 文件'), []);

  // Legitimate dotfiles and normal files still match
  assert.equal(codePath('README.md')?.path, 'README.md');
  assert.equal(codePath('.eslintrc.json')?.path, '.eslintrc.json');
  assert.equal(codePath('./.env')?.path, './.env');
  assert.equal(codePath('/home/dev/.zshrc')?.path, '/home/dev/.zshrc');

  // 2. Git branches, MIME types, and shell commands in inline code must NOT become chatSourceFile links
  for (const nonFile of [
    'fix/bugfix-stage56-20261223',
    'feat/math-rendering',
    'origin/master',
    'refs/heads/main',
    'application/json',
    'text/plain',
    'git push origin/master',
  ]) {
    assert.equal(chatSourceFile(nonFile, SAMPLE_SOURCE, false), null, `expected non-file ${nonFile} to stay code pill`);
  }

  // Real relative & absolute source paths (including extensionless repo files and subdir dotfiles) still resolve cleanly
  assert.equal(chatSourceFile('web/js/sidebar.js:120', SAMPLE_SOURCE, false)?.relPath, 'web/js/sidebar.js');
  assert.equal(chatSourceFile('src/Makefile', SAMPLE_SOURCE, false)?.relPath, 'src/Makefile');
  assert.equal(chatSourceFile('./cmd/argo', SAMPLE_SOURCE, false)?.relPath, './cmd/argo');
  assert.equal(chatSourceFile('cmd/argo', SAMPLE_SOURCE, false), null, 'ambiguous extensionless a/b without ./ or :line is rejected');
  assert.equal(chatSourceFile('src/.env', SAMPLE_SOURCE, false)?.relPath, 'src/.env');
  assert.equal(chatSourceFile('./scripts/build', SAMPLE_SOURCE, false)?.relPath, './scripts/build');
  assert.equal(chatSourceFile('internal/server/files:42', SAMPLE_SOURCE, false)?.line, 42);
  assert.equal(chatSourceFile('~/.zshrc', SAMPLE_SOURCE, false)?.path, '/home/dev/.zshrc');
});

test('clipboard.js recovers from WebKit NotAllowedError via Mac native clipboardWrite bridge, supports silentFail, and handles HTTP execCommand', async () => {
  const clipSrc = read('js/clipboard.js').replace(/^import .*;\n/gm, '').replaceAll('export ', '');
  const toasts = [];
  const posts = [];
  let nativeOn = false;
  let capOn = false;
  let writeTextImpl = async () => {};
  let execCmdResult = false;

  const dom = createDOM();
  const sandbox = {
    toast: (msg, kind) => toasts.push([msg, kind]),
    inNativeShell: () => nativeOn,
    shellHas: (cap) => capOn && cap === 'clipboard.write',
    SHELL_CAP: { clipboardWrite: 'clipboard.write' },
    post: (msg) => { posts.push(msg); return true; },
    TextEncoder,
    Blob,
    window: {
      addEventListener() {},
      ClipboardItem: undefined,
    },
    document: {
      ...dom.document,
      body: dom.document.body,
      activeElement: null,
      hasFocus: () => true,
      getSelection: () => ({ rangeCount: 0, removeAllRanges() {}, addRange() {} }),
      createElement: (tag) => {
        const el = dom.document.createElement(tag);
        el.select = () => {};
        el.setSelectionRange = () => {};
        return el;
      },
      execCommand: (cmd) => (cmd === 'copy' ? execCmdResult : false),
    },
    navigator: {
      clipboard: {
        writeText: (t) => writeTextImpl(t),
      },
    },
  };
  const clip = vm.runInNewContext(`${clipSrc}\n({ writeClipboard, copyText, copyLater, tryNativeClipboardWrite })`, sandbox);

  // Case A: Plain browser refusal emits standard error toast unless silentFail is true
  writeTextImpl = async () => { throw new Error('NotAllowedError'); };
  assert.equal(await clip.copyText('/tmp/x'), false);
  assert.deepEqual(toasts, [['复制失败：浏览器不允许访问剪贴板', 'err']]);

  toasts.length = 0;
  assert.equal(await clip.copyText('/tmp/x', '已复制', { silentFail: true }), false);
  assert.deepEqual(toasts, [], 'silentFail suppresses duplicate inner error toast');

  // Case B: Mac native shell with clipboard.write recovers seamlessly when WebKit throws NotAllowedError after await!
  nativeOn = true;
  capOn = true;
  assert.equal(await clip.copyText('/home/dev/.zshrc', '该路径不在当前工作区目录内，已复制路径', { silentFail: true }), true);
  assert.deepEqual(JSON.parse(JSON.stringify(posts)), [{ type: 'clipboardWrite', text: '/home/dev/.zshrc' }]);
  assert.deepEqual(toasts, [['该路径不在当前工作区目录内，已复制路径', undefined]]);

  // Case C: Empty string or >1 MiB payload does NOT claim false native success
  posts.length = 0;
  assert.equal(clip.tryNativeClipboardWrite(''), false);
  assert.equal(clip.tryNativeClipboardWrite('x'.repeat((1 << 20) + 10)), false);
  assert.equal(posts.length, 0);

  // Case D: copyLater also recovers via native bridge when WebKit writeText throws NotAllowedError
  posts.length = 0;
  const laterVal = await clip.copyLater(Promise.resolve({ out: 'deferred-answer' }), (v) => v.out);
  assert.deepEqual(laterVal, { out: 'deferred-answer' });
  assert.deepEqual(JSON.parse(JSON.stringify(posts)), [{ type: 'clipboardWrite', text: 'deferred-answer' }]);

  // Case E: Non-secure HTTP plain browser (navigator.clipboard undefined) falls back to execCommand('copy')
  nativeOn = false;
  capOn = false;
  sandbox.navigator = {};
  execCmdResult = true;
  toasts.length = 0;
  assert.equal(await clip.copyText('http-fallback', '已复制'), true);
  assert.deepEqual(toasts, [['已复制', undefined]]);
});

test('file-links.js: missing relative tokens in out-of-workspace cwd never claim outside-workspace or stack double toasts, and probeLocalPaths demotes non-existent filenames', async () => {
  const code = read('js/file-links.js')
    .replace(/^import .*;\n/gm, '')
    .replaceAll('export ', '')
    .replace("import('./file-view.js')", 'loadFileView()');

  const existingInMain = new Set(['/workspace/repos/argo/main/README.md']);
  const copied = [];
  const toasts = [];
  const errors = [];
  let copySucceeds = false;

  const app = {
    wsId: 'ws-1',
    ws: { roots: [{ path: '/workspace/repos/argo/main' }] },
    ui: { ctx: 'root:/workspace/repos/argo/main' },
  };
  const api = {
    async stat(_ws, p) {
      if (!p.startsWith('/workspace/repos/argo/main/')) {
        throw Object.assign(new Error('forbidden'), { status: 403 });
      }
      if (existingInMain.has(p)) return { dir: false };
      throw Object.assign(new Error('not found'), { status: 404 });
    },
    async stats(_ws, paths) {
      return { items: paths.map((p) => (existingInMain.has(p) ? { dir: false } : null)) };
    },
  };

  const fl = vm.runInNewContext(`${code}\n({ openLocalPath, probeLocalPaths })`, {
    app,
    activeHostID: () => 'host-1',
    navigationIntent: () => () => true,
    contextExists,
    contextRoots,
    resolveTermPath,
    previewKind,
    previewsPath,
    isImage,
    inNativeShell: () => false,
    apiFor: () => api,
    bus: { emit() {} },
    loadFileView: async () => ({ openFileView() {} }),
    copyText: async (text, done, opts) => {
      copied.push({ text, done, silentFail: !!opts?.silentFail });
      return copySucceeds;
    },
    toast: (msg, kind, opts) => toasts.push({ msg, kind, hasAction: typeof opts?.action?.run === 'function' }),
    toastError: (prefix, err) => errors.push(prefix + err.message),
  });

  // 1. Non-existent relative token `Argo-macos-arm64.dmg` resolved against out-of-workspace worktree cwd:
  // MUST NOT claim "该路径不在当前工作区目录内" and MUST NOT copy bogus joined path!
  const relCandidate = chatSourceFile('Argo-macos-arm64.dmg', SAMPLE_SOURCE, false);
  await fl.openLocalPath(relCandidate);
  assert.equal(copied.length, 0, 'bogus joined relative path must never be copied');
  assert.equal(toasts.length, 0, 'must not emit outside-workspace warn toast for missing relative token');
  assert.deepEqual(errors, ['打开文件失败：文件不存在或无权读取']);

  // 2. Explicit outside-workspace path (`/home/dev/.zshrc`) when clipboard fails:
  // MUST pass `{ silentFail: true }` and emit ONLY ONE toast with a fresh-gesture `复制路径` action!
  errors.length = 0;
  copySucceeds = false;
  const absCandidate = chatSourceFile('~/.zshrc', SAMPLE_SOURCE, false);
  await fl.openLocalPath(absCandidate);
  assert.equal(copied.length, 1);
  assert.equal(copied[0].silentFail, true);
  assert.deepEqual(toasts, [{ msg: '该路径不在当前工作区目录内', kind: 'warn', hasAction: true }]);
  assert.equal(errors.length, 0);

  // 3. probeLocalPaths matches existing README.md across ws.roots, preserves cross-host safety, and marks missing `Argo-macos-arm64.dmg` for demotion
  const probed = await fl.probeLocalPaths([
    chatSourceFile('README.md', SAMPLE_SOURCE, false),
    chatSourceFile('Argo-macos-arm64.dmg', SAMPLE_SOURCE, false),
    { ...chatSourceFile('README.md', SAMPLE_SOURCE, false), hostID: 'host-other' },
  ]);
  assert.equal(probed[0]?.matchedPath, '/workspace/repos/argo/main/README.md');
  assert.deepEqual(JSON.parse(JSON.stringify(probed[1])), { demote: true });
  assert.deepEqual(JSON.parse(JSON.stringify(probed[2])), { unknown: true }, 'foreign host file never consults active host app.ws');
});

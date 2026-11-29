// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  hasFiles, isVscodeDrag, uriToPath, vscodePaths, safeForTerminal, mention, shellWord, dropText, dropPaste, overlayText, targetName, checkFiles,
  MAX_FILES, MAX_FILE_BYTES,
} from '../../js/drop-format.js';

// The DataTransfer of a drag from the VS Code explorer, as measured in
// openvscode-server v1.109.5 (web/dev/e2e-drop.mjs re-measures it).
const P = '/home/u/ws/repos/svc-api/main/go.mod';
const measured = {
  'text/plain': P,
  'text/uri-list': 'vscode-remote://127.0.0.1:34411' + P,
  'application/vnd.code.uri-list': 'vscode-remote://127.0.0.1:34411' + P,
  codeeditors: JSON.stringify([{ resource: { $mid: 1, external: 'vscode-remote://127.0.0.1:34411' + P, path: P, scheme: 'vscode-remote', authority: '127.0.0.1:34411' }, options: {} }]),
  resourceurls: JSON.stringify(['vscode-remote://127.0.0.1:34411' + P]),
};
const dt = (data) => ({ types: Object.keys(data), get: (k) => data[k] ?? '' });
const parse = (data) => { const d = dt(data); return vscodePaths(d.get, d.types); };

test('VS Code drag: measured types give the dev-machine path', () => {
  assert.deepEqual(parse(measured), [P]);
  assert.ok(isVscodeDrag(Object.keys(measured)) && !hasFiles(Object.keys(measured)));
});

test('VS Code drag: every carrier works alone, first one wins, duplicates go', () => {
  const two = ['vscode-remote://h:1/a/b%20c.txt', 'vscode-remote://h:1/a/d.go'];
  assert.deepEqual(parse({ resourceurls: JSON.stringify(two) }), ['/a/b c.txt', '/a/d.go']);
  assert.deepEqual(parse({ 'application/vnd.code.uri-list': '# comment\r\nfile:///x/y.md\r\nvscode-remote://h/z' }), ['/x/y.md', '/z']);
  assert.deepEqual(parse({ 'text/uri-list': 'file:///x/y.md', codefiles: '["/ignored"]' }), ['/x/y.md']); // codefiles marks it as VS Code
  assert.deepEqual(parse({ codefiles: JSON.stringify(['/p/one', '/p/two', '/p/one']) }), ['/p/one', '/p/two']);
  assert.deepEqual(parse({ codeeditors: JSON.stringify([{ resource: { scheme: 'vscode-remote', path: '/e/f.ts' } }, { resource: { scheme: 'untitled', path: 'Untitled-1' } }]) }), ['/e/f.ts']);
  assert.deepEqual(parse({ resourceurls: 'not json', 'text/uri-list': 'vscode-remote://h/fallback' }), ['/fallback']);
});

test('not from VS Code: no paths (a Mac app file:// names a Mac path)', () => {
  assert.deepEqual(parse({ 'text/uri-list': 'file:///Users/me/Desktop/shot.png' }), []);
  assert.deepEqual(parse({ 'text/plain': '/etc/passwd' }), []);
  assert.ok(hasFiles(['Files', 'text/uri-list']));
});

test('uriToPath: schemes, decoding and dot segments', () => {
  assert.equal(uriToPath('vscode-remote://127.0.0.1:9/a/%E4%B8%AD%E6%96%87/x%23y.txt'), '/a/中文/x#y.txt');
  assert.equal(uriToPath('file:///a/./b/../c'), '/a/c');
  assert.equal(uriToPath('file:///a/b?x=1#frag'), '/a/b');
  assert.equal(uriToPath('https://example.com/a'), null);
  assert.equal(uriToPath('vscode-remote://h/%E0%A4%A'), null); // bad escape
  assert.equal(uriToPath('vscode-remote://h'), null);
});

test('mention: relative to cwdNow, quoted with whitespace, space separated', () => {
  assert.equal(mention('a/b.go'), '@a/b.go');
  assert.equal(mention('my dir/a b.go'), '@"my dir/a b.go"');
  assert.equal(mention('say "hi".txt'), '@"say \\"hi\\".txt"');
  const cwd = '/r/api';
  assert.equal(dropText(['/r/api/cmd/main.go', '/r/api/docs/my notes.md', '/r/web/x.ts', '/r/api'], { cwd }), '@cmd/main.go @"docs/my notes.md" @/r/web/x.ts @. ');
  assert.equal(dropText([], { cwd }), '');
  assert.ok(!dropText(['/r/api/a', '/r/api/b'], { cwd, agent: true }).includes('\n'));
});

test('uploaded files: @path for agents, shell words for shells', () => {
  const up = ['/home/u/.local/state/loom/uploads/2026-10-31/0123456789abcdef/Screen Shot 1.png', "/run/x/it's.txt", '/run/x/plain.txt'];
  assert.equal(dropText(up, { cwd: '/r', agent: true, uploaded: true }), `@"${up[0]}" @${up[1]} @${up[2]} `);
  assert.equal(dropText(up, { cwd: '/r', agent: false, uploaded: true }), `'${up[0]}' '/run/x/it'\\''s.txt' /run/x/plain.txt `);
  assert.equal(shellWord('/a/b-c_d.e'), '/a/b-c_d.e');
  assert.equal(shellWord('/a/$(rm -rf ~)'), "'/a/$(rm -rf ~)'");
});

test('bracketed paste: always for agents, 2004 mode for shells, never Enter', () => {
  assert.equal(dropPaste('@a ', { agent: true, bracketedMode: false }), '\x1b[200~@a \x1b[201~');
  assert.equal(dropPaste('@a ', { agent: false, bracketedMode: true }), '\x1b[200~@a \x1b[201~');
  assert.equal(dropPaste('@a ', { agent: false, bracketedMode: false }), '@a ');
  assert.ok(!/[\r\n]/.test(dropPaste(dropText(['/x/a', '/x/b'], { cwd: '/x' }), { agent: true })));
});

test('control characters never reach a terminal', () => {
  for (const p of ['/a/b\n rm -rf ~', '/a/\x1b[201~evil', '/a/\x07', '/a/\x9b31m', '/a/\x7f']) assert.equal(safeForTerminal(p), false, JSON.stringify(p));
  for (const p of ['/a/b c', '/a/中文/ü.txt', '/a/"q"']) assert.equal(safeForTerminal(p), true);
  assert.equal(safeForTerminal(''), false);
});

test('targetName: a managed Agent and a hand-started CLI read the same, a plain terminal is 终端「…」 (U12)', () => {
  const cli = (s) => ({ claude: 'Claude Code', codex: 'Codex' })[s] || s;
  assert.equal(targetName({ agent: { profile: 'claude' }, title: '修登录' }, cli), 'Claude Code「修登录」');
  assert.equal(targetName({ agent: { profile: 'claude' }, title: 'Claude Code' }, cli), 'Claude Code', 'a title equal to the CLI says it once');
  assert.equal(targetName({ unmanaged: { engine: 'codex', name: 'codex' }, title: '浏览器 Codex' }, cli), 'Codex「浏览器 Codex」');
  assert.equal(targetName({ unmanaged: { engine: 'claude', name: 'trae-claude' }, title: '' }, cli), 'trae-claude', 'the CLI name when there is no title');
  assert.equal(targetName({ unmanaged: { engine: 'codex' }, title: '' }, cli), 'Codex', 'the engine when the CLI has no name');
  assert.equal(targetName({ title: 'zsh' }, cli), '终端「zsh」');
  assert.equal(targetName({ unmanaged: {}, title: 'zsh' }, cli), '终端「zsh」', 'no engine is no Agent');
});

test('overlay and file checks', () => {
  assert.equal(overlayText('Claude Code'), '松开发送给 Claude Code');
  assert.equal(overlayText('Claude Code', 3), '松开发送给 Claude Code（上传 3 个文件）');
  const f = (name, size) => ({ name, size });
  assert.equal(checkFiles([f('a', 1)]), '');
  assert.equal(checkFiles([f('a', MAX_FILE_BYTES)]), '');
  assert.match(checkFiles([f('a', 1), f('big.mov', MAX_FILE_BYTES + 1)]), /big\.mov.*50 MiB/);
  assert.match(checkFiles(Array.from({ length: MAX_FILES + 1 }, (_, i) => f('f' + i, 1))), /最多上传 20 个/);
  assert.equal(checkFiles([]), '没有文件');
});

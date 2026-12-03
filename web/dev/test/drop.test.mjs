// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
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

function dropTargetFixture() {
  const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
  const start = source.indexOf('let dropContextGeneration = 0;');
  const end = source.indexOf('export async function writeTo(', start);
  assert.ok(start >= 0 && end > start, 'captureDropTarget slice markers');
  const listeners = new Map();
  let host = 'host-a', paneRef = null;
  const app = { wsId: 'ws-1' };
  const warnings = [];
  const sandbox = {
    app,
    bus: { on: (name, fn) => listeners.set(name, fn) },
    activeHostID: () => host,
    paneOf: (id, h) => (paneRef && paneRef.id === id && paneRef.hostID === h ? paneRef : null),
    toast: (m) => warnings.push(m),
  };
  const api = vm.runInNewContext(source.slice(start, end).replace(/^export /gm, '') + '\n({ captureDropTarget, validUnmanagedDropIdentity, unmanagedTargetIdentity, sameDropIdentity })', sandbox);
  return {
    ...api, app, warnings,
    setPane(p) { paneRef = p; return p; },
    setHost(h) { host = h; },
    emit(name) { listeners.get(name)?.(); },
  };
}

test('UX-06: captureDropTarget resolves unmanaged identity in Terminal mode, survives polling object churn, and uses @path + unmanaged cwd', () => {
  const f = dropTargetFixture();
  const id = { engine: 'claude', session: 'sess-1', pid: 4242, start: '12345', started: '2026-11-20T10:00:00Z' };
  const pane = f.setPane({
    hostID: 'host-a', ws: 'ws-1', id: 't1', ctx: 'root:/repo', term: {}, released: false,
    agent: null, isAgentPane: true, chat: null,
    info: { alive: true, cwd: '/repo', cwdNow: '/repo', unmanaged: { engine: 'claude', cwd: '/repo/sub', session: { engine: 'claude', id: 'sess-1', identity: { ...id } } } },
  });
  const ctx = f.captureDropTarget(pane);
  assert.ok(ctx);
  assert.deepEqual(JSON.parse(JSON.stringify(ctx.target)), id);
  assert.equal(ctx.agent, true, 'unmanaged CLI gets @path mentions');
  assert.equal(ctx.cwd, '/repo/sub', 'unmanaged CLI uses its process cwd');
  assert.equal(ctx.valid(), true);
  assert.deepEqual(f.warnings, []);

  // Polling replaces info.unmanaged with a brand-new object carrying the same fields.
  pane.info.unmanaged = { engine: 'claude', cwd: '/repo/sub', session: { engine: 'claude', id: 'sess-1', identity: { ...id } } };
  assert.equal(ctx.valid(), true, 'polling object churn must not invalidate upload');

  // PID rotation on --resume <same-id> invalidates valid().
  pane.info.unmanaged = { engine: 'claude', cwd: '/repo/sub', session: { engine: 'claude', id: 'sess-1', identity: { ...id, pid: 9999 } } };
  assert.equal(ctx.valid(), false, 'restarted CLI with new PID must invalidate');
});

test('UX-06: captureDropTarget prefers valid unmanaged.session.identity over stale chat.identity and validates fields', () => {
  const f = dropTargetFixture();
  const fresh = { engine: 'claude', session: 's1', pid: 100, start: '11', started: '2026-11-20T10:00:00Z' };
  const staleChat = { engine: 'claude', session: 's1', pid: 50, start: '10', started: '2026-11-20T09:00:00Z' };
  const pane = f.setPane({
    hostID: 'host-a', ws: 'ws-1', id: 't1', ctx: 'root:/repo', term: {}, released: false,
    agent: null, isAgentPane: true, chat: { identity: staleChat },
    info: { alive: true, cwd: '/repo', unmanaged: { engine: 'claude', session: { engine: 'claude', id: 's1', identity: fresh } } },
  });
  assert.deepEqual(JSON.parse(JSON.stringify(f.captureDropTarget(pane).target)), fresh);

  // Invalid unmanaged identity (zero pid / zero timestamp) falls back to valid chat.identity.
  pane.info.unmanaged.session.identity = { ...fresh, pid: 0 };
  assert.deepEqual(JSON.parse(JSON.stringify(f.captureDropTarget(pane).target)), staleChat);
  pane.info.unmanaged.session.identity = { ...fresh, started: '0001-01-01T00:00:00Z' };
  assert.deepEqual(JSON.parse(JSON.stringify(f.captureDropTarget(pane).target)), staleChat);
});

test('UX-06: captureDropTarget allows fresh sessions, Gemini/OpenCode CLIs, and plain shells', () => {
  const f = dropTargetFixture();
  for (const engine of ['claude', 'gemini', 'opencode']) {
    const pane = f.setPane({
      hostID: 'host-a', ws: 'ws-1', id: 't1', ctx: 'root:/repo', term: {}, released: false,
      agent: null, isAgentPane: true, chat: null,
      info: { alive: true, cwd: '/repo', unmanaged: { engine } },
    });
    const ctx = f.captureDropTarget(pane);
    assert.ok(ctx, `${engine} without session must still accept drops`);
    assert.equal(ctx.target, null);
    assert.equal(ctx.agent, true);
    assert.equal(ctx.valid(), true);
  }

  const shell = f.setPane({
    hostID: 'host-a', ws: 'ws-1', id: 't2', ctx: 'root:/repo', term: {}, released: false,
    agent: null, isAgentPane: false, chat: null,
    info: { alive: true, cwd: '/repo', cwdNow: '/repo/dir' },
  });
  const shellCtx = f.captureDropTarget(shell);
  assert.equal(shellCtx.agent, false);
  assert.equal(shellCtx.target, null);
  assert.equal(shellCtx.cwd, '/repo/dir');
  assert.equal(shellCtx.valid(), true);
});

test('FT59-07: pasteWatchers forwards captured context.hostID to pastedPathInfo and uploadPastedPath', async () => {
  const dropSource = fs.readFileSync(new URL('../../js/drop.js', import.meta.url), 'utf8');
  const start = dropSource.indexOf('pasteWatchers.push(async (pane, text) => {');
  const end = dropSource.indexOf('// ---------- save VS Code', start);
  assert.ok(start >= 0 && end > start);

  const pasteWatchers = [];
  const calls = [];
  const toasts = [];
  const inserted = [];
  const sandbox = vm.createContext({
    pasteWatchers,
    SHELL_CAP: { pastedPath: 'paste.path' },
    inNativeShell: () => true,
    shellHas: () => true,
    macLocalPath: (t) => t.trim(),
    captureDropTarget: (pane) => ({ hostID: pane.hostID, terminal: pane.id, valid: () => true }),
    pastedPathInfo: async (path, hostID) => { calls.push(['info', path, hostID]); return { found: true, name: 'shot.png', size: 100, max: 1024 }; },
    uploadPastedPath: async (path, hostID) => { calls.push(['upload', path, hostID]); return { phase: 'done', file: { path: '/remote/uploads/shot.png' } }; },
    nameOf: () => 'Claude Code',
    fmtBytes: (n) => `${n} B`,
    toast: (msg, kind, opts) => toasts.push({ msg, kind, opts }),
    insert: async (t, paths, uploaded) => { inserted.push({ hostID: t.context.hostID, paths, uploaded }); return true; },
  });
  vm.runInContext(dropSource.slice(start, end), sandbox, { filename: 'web/js/drop.js#pasteWatcher' });
  assert.equal(pasteWatchers.length, 1);

  await pasteWatchers[0]({ id: 'term-remote', hostID: 'remote-host-2' }, '/Users/demo/shot.png');
  assert.deepEqual(calls, [['info', '/Users/demo/shot.png', 'remote-host-2']]);
  const action = toasts.find((x) => x.opts?.action?.run)?.opts?.action?.run;
  assert.equal(typeof action, 'function');
  await action();
  assert.deepEqual(calls, [
    ['info', '/Users/demo/shot.png', 'remote-host-2'],
    ['upload', '/Users/demo/shot.png', 'remote-host-2'],
  ]);
  assert.deepEqual(JSON.parse(JSON.stringify(inserted)), [{ hostID: 'remote-host-2', paths: ['/remote/uploads/shot.png'], uploaded: true }]);
});

import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import path from 'node:path';
import vm from 'node:vm';
import { fixture, initialTree, entry, flush } from './support/file-browser-fixture.mjs';

const trees = f => f.reads.filter(r => r.kind === 'tree');
const searches = f => f.reads.filter(r => r.kind === 'search');
const hits = f => f.list.querySelectorAll('.files-hit');
async function resolveTree(f, path, items) {
  const read = trees(f).findLast(r => r.path === path && !r.resolved);
  assert.ok(read, 'pending tree ' + path);
  read.resolved = true;
  read.resolve({ items }); await flush();
}
async function searchedHit(f, target) {
  f.search.input('foo'); f.tick(200);
  assert.equal(searches(f).length, 1);
  searches(f)[0].resolve({ items: [entry(target, { line: 7, text: 'foo' })] }); await flush();
  const hit = hits(f)[0];
  assert.ok(hit);
  hit.fire('contextmenu', { clientX: 4, clientY: 6 });
  assert.equal(f.menus.length, 1);
  return f.menus[0][0];
}

test('search hit menu reveals the deepest existing root without preview, terminal or file writes', async () => {
  const f = await fixture();
  f.app.ws.roots.push({ path: '/fixture/repo-a/src' });
  f.app.ws.tasks = [{ name: 'both', roots: ['/fixture/repo-a', '/fixture/repo-a/src'] }];
  f.app.ui.ctx = 'task:both';
  await initialTree(f);
  const target = await searchedHit(f, '/fixture/repo-a/src/nested/foo.md');
  assert.equal(target.hostID, 'host-a'); assert.equal(target.ws, 'ws-a'); assert.equal(target.ctx, 'task:both');
  let terminalActions = 0;
  f.bus.on('open-here', () => terminalActions++);
  f.bus.emit('files-reveal', target);
  await resolveTree(f, '/fixture/repo-a/src', [entry('/fixture/repo-a/src/nested', { dir: true })]);
  await resolveTree(f, '/fixture/repo-a/src/nested', [entry('/fixture/repo-a/src/nested/foo.md')]);
  await resolveTree(f, '/fixture/repo-a/src/nested/foo.md', []);
  const row = f.list.querySelector('[data-path="/fixture/repo-a/src/nested/foo.md"]');
  assert.ok(row); assert.equal(row.scrolledIntoView, true); assert.equal(row.scrollBlock, 'nearest');
  assert.equal(f.root.querySelector('.files-root').value, '/fixture/repo-a/src');
  assert.equal(f.opened.length, 0, 'no preview or terminal is opened');
  assert.equal(terminalActions, 0);
  assert.equal(f.reads.filter(r => r.kind === 'save').length, 0, 'no user file write');

  const before = trees(f).length;
  f.bus.emit('files-reveal', { ...target, path: '/outside/foo.md' }); await flush();
  assert.match(f.hint.textContent, /请先切换到这个文件夹所在的仓库/);
  assert.equal(trees(f).length, before, 'an outside path never adds a root or directory read');
});

for (const axis of ['host', 'workspace']) test(`a stale search menu cannot reveal into a different ${axis}`, async () => {
  const f = await fixture();
  await initialTree(f);
  const target = await searchedHit(f, '/fixture/repo-a/src/foo.md');
  if (axis === 'host') f.navigate({ host: 'host-b' });
  else f.navigate({ ws: 'ws-b', roots: ['/fixture/repo-b'] });
  const before = f.reads.length, settings = f.app.settings.rightPanel;
  f.bus.emit('files-reveal', target); await flush();
  assert.equal(f.reads.length, before, 'the captured old path issues no new-scope read');
  assert.equal(f.app.settings.rightPanel, settings, 'stale action does not invoke the existing panel setter');
  assert.equal(f.opened.length, 0);
});

test('openPathMenu exposes reveal and emits the captured file without opening a path or terminal', async () => {
  const source = await fs.readFile(new URL('../../js/path-menu.js', import.meta.url), 'utf8');
  const emitted = [], opened = [], terminalActions = [];
  let items;
  const context = {
    h: () => null,
    window: { addEventListener() {} }, document: { addEventListener() {} },
    bus: { emit: (name, value) => emitted.push({ name, value }), on: () => () => {} },
    app: { ws: { roots: [{ path: '/fixture/repo-a' }] }, home: '' },
    contextMenu: (_x, _y, value) => { items = value; return { _restore() {} }; },
    toast() {}, toastError() {}, confirmDialog: async () => true,
    hasCap: () => false, CAP: {},
    inNativeShell: () => false, shellHas: () => false, shellUpgradeToast: () => '', SHELL_CAP: {},
    fileURL: () => '', openLocalPath: value => opened.push(value),
    readRange: async () => ({}), lines: () => [], downloadToMac() {}, downloadDir: async () => {},
    relativePath: () => null, peekWindow: () => ({}), dirZipURL: () => '', dirConfirmText: () => '', skippedText: () => '',
    activeHostID: () => 'host-a', clientFor: () => ({}), apiFor: () => ({}),
    copyText: () => {}, errorView: () => '', openInAppItems: () => [], basename: path.basename, dirname: path.dirname,
    isMac: false,
  };
  const { openPathMenu } = vm.runInNewContext(`(() => { ${source.replace(/^import .*;\n/gm, '').replace(/^export /gm, '')}; return { openPathMenu }; })()`, context);
  const file = { hostID: 'host-a', ws: 'ws-a', ctx: 'root:/fixture/repo-a', path: '/fixture/repo-a/src/foo.md', line: 7 };
  openPathMenu(file, { clientX: 1, clientY: 2 }, 'code');
  const reveal = items.find(item => item.label === '在文件树中定位');
  assert.ok(reveal, 'existing menu gains the reveal action');
  assert.equal(items.some(item => item.label === '浏览文件夹'), false, 'file route does not invent a directory duplicate');
  reveal.onClick();
  assert.deepEqual(emitted, [{ name: 'files-reveal', value: file }]);
  assert.deepEqual(opened, []);
  assert.deepEqual(terminalActions, []);
});

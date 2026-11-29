// The shared source-link callback keeps directory browsing in its source scope.
// node --test web/dev/test/file-links-source.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { contextExists } from '../../js/contexts.js';
import { previewKind, previewsPath } from '../../js/images-model.js';

const code = fs.readFileSync(new URL('../../js/file-links.js', import.meta.url), 'utf8')
  .replace(/^import .*;\n/gm, '').replaceAll('export ', '')
  .replace("import('./file-view.js')", 'loadFileView()');
const deferred = () => { let resolve, reject; const promise = new Promise((yes, no) => { resolve = yes; reject = no; }); return { promise, resolve, reject }; };

function fixture(path = '/repo/directory') {
  let hostID = 'source-host';
  const app = { wsId: 'same-workspace', ws: { roots: [{ path: '/repo' }, { path: '/other' }] }, ui: { ctx: 'root:/repo' } };
  const file = { hostID, ws: app.wsId, ctx: app.ui.ctx, terminal: 'same-terminal', path, line: 12 };
  const stat = deferred(), reads = [], reveals = [], opened = [], errors = [];
  const open = vm.runInNewContext(`${code}; openLocalPath`, {
    app, activeHostID: () => hostID, navigationIntent: () => () => true, contextExists, previewKind, previewsPath, inNativeShell: () => false,
    apiFor: (host) => ({ stat: (ws, path) => { reads.push({ hostID: host, ws, path }); return stat.promise; } }),
    bus: { emit: (name, target) => { assert.equal(name, 'files-reveal'); reveals.push({ hostID, ws: app.wsId, ctx: app.ui.ctx, target }); } },
    loadFileView: async () => ({ openFileView: (target) => opened.push(target) }),
    toastError: (prefix, error) => errors.push(prefix + error.message),
  });
  return { app, file, stat, reads, reveals, opened, errors, open: () => open(file), setHost: (next) => { hostID = next; } };
}

test('directory source links', async (t) => {
  await t.test('open in the original host, workspace and context', async () => {
    const f = fixture(), opening = f.open();
    f.stat.resolve({ dir: true }); await opening;
    assert.deepEqual(f.reads, [{ hostID: f.file.hostID, ws: f.file.ws, path: f.file.path }]);
    assert.deepEqual(f.reveals, [{ hostID: f.file.hostID, ws: f.file.ws, ctx: f.file.ctx, target: f.file }]);
    assert.deepEqual(f.errors, []);
  });

  for (const [name, move] of [
    ['host', (f) => f.setHost('other-host')],
    ['workspace', (f) => { f.app.wsId = 'other-workspace'; }],
    ['context', (f) => { f.app.ui.ctx = 'root:/other'; }],
    ['removed context', (f) => { f.app.ws.roots = [{ path: '/other' }]; }],
  ]) {
    await t.test(`do not browse a changed ${name} after a delayed stat`, async () => {
      const f = fixture(), opening = f.open();
      assert.equal(f.reads.length, 1, 'the stat has started before navigation');
      move(f); f.stat.resolve({ dir: true }); await opening;
      assert.deepEqual(f.reads, [{ hostID: 'source-host', ws: 'same-workspace', path: f.file.path }], 'only the source host is queried');
      assert.deepEqual(f.reveals, [], 'the file explorer receives no directory request in the new scope');
      assert.equal(f.errors.length, 1);
      assert.match(f.errors[0], /切回文件夹所在/);
    });
  }

  for (const [name, move] of [
    ['host', (f) => f.setHost('other-host')],
    ['context', (f) => { f.app.ui.ctx = 'root:/other'; }],
  ]) {
    await t.test(`request switching back when the source ${name} differs at click time`, async () => {
      const f = fixture(); move(f);
      const opening = f.open(); f.stat.resolve({ dir: true }); await opening;
      assert.deepEqual(f.reads, [{ hostID: 'source-host', ws: 'same-workspace', path: f.file.path }]);
      assert.deepEqual(f.reveals, []);
      assert.equal(f.errors.length, 1);
      assert.match(f.errors[0], /切回文件夹所在/);
    });
  }

  await t.test('capture the entry host for shared callers without an explicit host', async () => {
    const f = fixture(); delete f.file.hostID;
    const opening = f.open(); f.setHost('other-host');
    f.stat.resolve({ dir: true }); await opening;
    assert.equal(f.reads[0].hostID, 'source-host');
    assert.deepEqual(f.reveals, []);
    assert.match(f.errors[0], /切回文件夹所在/);
  });
});

test('source file routes keep their existing behavior', async (t) => {
  for (const path of ['/repo/source.go', '/repo/README.md']) {
    await t.test(`open ${path} in its explicit source context`, async () => {
      const f = fixture(path); f.app.ui.ctx = 'root:/other';
      const opening = f.open(); f.stat.resolve({ dir: false }); await opening;
      assert.deepEqual(f.opened, [f.file], 'files retain source-pane routing across contexts');
      assert.deepEqual(f.reveals, []);
      assert.deepEqual(f.errors, []);
    });
  }

  for (const denied of [false, true]) {
    await t.test(denied ? 'report a failed stat' : 'report a missing file', async () => {
      const f = fixture('/repo/source.go'), opening = f.open();
      if (denied) f.stat.reject(new Error('denied')); else f.stat.resolve(null);
      await opening;
      assert.deepEqual(f.opened, []); assert.deepEqual(f.reveals, []);
      assert.deepEqual(f.errors, ['打开文件失败：文件不存在或无权读取']);
    });
  }

  await t.test('reject a closed source workspace before reading the path', async () => {
    const f = fixture(); f.app.wsId = 'other-workspace';
    await f.open();
    assert.deepEqual(f.reads, []); assert.deepEqual(f.reveals, []); assert.deepEqual(f.opened, []);
    assert.deepEqual(f.errors, ['打开文件失败：来源工作区或上下文已关闭，请重新打开这条回复']);
  });
});

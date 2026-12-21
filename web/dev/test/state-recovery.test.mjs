import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

test('browser recovery notice waits for a pane and is shown once per backup', () => {
  const source = fs.readFileSync(new URL('../../js/browser.js', import.meta.url), 'utf8');
  const start = source.indexOf('function showCatalogWarning()');
  const end = source.indexOf('\n}', start) + 2;
  const notices = [];
  const context = vm.createContext({ bpanes: new Map(), shownWarnings: new Set(), catalogWarning: null, toast: (...a) => notices.push(a) });
  vm.runInContext(source.slice(start, end), context);
  context.catalogWarning = { backup: '/state/tabs.json.invalid-A', message: '浏览器标签记录无效（原因），已备份为 A，标签列表已重置' };
  vm.runInContext('showCatalogWarning()', context);
  assert.equal(notices.length, 0, 'opening the workspace alone does not show a browser toast');
  context.bpanes.set('browser-pane', {});
  vm.runInContext('showCatalogWarning(); showCatalogWarning()', context);
  assert.deepEqual(notices, [[context.catalogWarning.message, 'warn']]);
  context.catalogWarning = { ...context.catalogWarning };
  vm.runInContext('showCatalogWarning()', context);
  assert.equal(notices.length, 1, 'reconnect/workspace switch does not repeat the same backup');
  context.catalogWarning = { backup: '/state/tabs.json.invalid-B', message: 'another reset' };
  vm.runInContext('showCatalogWarning()', context);
  assert.equal(notices.length, 2);
});

test('ordinary folder setup is informational and never opens a save form', async () => {
  const source = fs.readFileSync(new URL('../../js/worktreesetup.js', import.meta.url), 'utf8');
  const notices = [];
  const context = vm.createContext({
    hasCap: () => true, CAP: {}, register: () => {},
    app: { ws: {}, ui: { ctx: 'folder' } }, contextRoots: () => [],
    activeHostID: () => 'self',
    apiFor: () => ({ worktreeSetup: async () => ({ supported: false, reason: 'not_git_repository', message: '这个目录不是 Git 仓库。' }) }),
    toast: (...a) => notices.push(a),
    h: () => { throw new Error('an unsupported folder must not create a settings form'); },
  });
  vm.runInContext(source.replace(/^import .+;$/gm, '').replace(/^export /gm, '') + '\nglobalThis.openSetup = openWorktreeSetup;', context);
  assert.equal(await context.openSetup('/ordinary-folder'), false);
  assert.deepEqual(notices, [['这个目录不是 Git 仓库。']]);
});

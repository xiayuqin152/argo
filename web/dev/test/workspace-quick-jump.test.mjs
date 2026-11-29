import test from 'node:test';
import assert from 'node:assert/strict';
import { workspaceMatches } from '../../js/palette-model.js';
import { workspacePage } from './support/workspace-quick-jump-page.mjs';

const projects = [{ id: 'p1', name: '支付团队', hostID: 'alpha' }, { id: 'p2', name: '搜索平台', hostID: 'alpha' }];
const workspaces = [{ id: 'w1', projectId: 'p1', name: '默认', hostID: 'alpha' }, { id: 'w2', projectId: 'p2', name: '默认', hostID: 'alpha' }];

test('project and workspace names match Chinese and pinyin without changing the empty query', () => {
  assert.deepEqual(workspaceMatches('搜索平台', workspaces, projects, 'alpha').map(r => r.ws.id), ['w2']);
  assert.deepEqual(workspaceMatches('默认', workspaces, projects, 'alpha').map(r => r.ws.id).sort(), ['w1', 'w2']);
  assert.deepEqual(workspaceMatches('sousuo', workspaces, projects, 'alpha').map(r => r.ws.id), ['w2']);
  assert.deepEqual(workspaceMatches('', workspaces, projects, 'alpha'), []);
  assert.deepEqual(workspaceMatches('不存在', workspaces, projects, 'alpha'), []);
});

test('same-name workspaces identify their project; duplicate project names identify the project ID', () => {
  const rows = workspaceMatches('默认', workspaces, projects, 'alpha');
  assert.deepEqual(new Set(rows.map(r => r.label)), new Set(['默认 · 支付团队', '默认 · 搜索平台']));
  const duplicate = workspaceMatches('默认', workspaces, projects.map(p => ({ ...p, name: '同名项目' })), 'alpha');
  assert.deepEqual(new Set(duplicate.map(r => r.label)), new Set(['默认 · 同名项目 (p1)', '默认 · 同名项目 (p2)']));
});

test('foreign host collisions, removed projects and absent workspaces cannot enter the result scope', () => {
  const spaces = [...workspaces, { ...workspaces[1], hostID: 'beta', name: '远程独有' }, { id: 'orphan', projectId: 'gone', name: '孤立' }];
  const ps = [...projects, { id: 'p2', name: '异机项目', hostID: 'beta' }];
  const before = JSON.stringify({ spaces, ps });
  assert.deepEqual(workspaceMatches('异机项目', spaces, ps, 'alpha'), []);
  assert.deepEqual(workspaceMatches('远程独有', spaces, ps, 'alpha'), []);
  assert.deepEqual(workspaceMatches('孤立', spaces, ps, 'alpha'), []);
  assert.deepEqual(workspaceMatches('搜索平台', spaces, ps, 'alpha').map(r => r.ws.id), ['w2']);
  assert.equal(JSON.stringify({ spaces, ps }), before);
});

const options = p => p.document.querySelectorAll('#pal-list [role=option]');
const selected = p => options(p).find(row => row.getAttribute('aria-selected') === 'true');
const key = (p, value, init = {}) => p.dispatch(p.document.activeElement, 'keydown', { key: value, code: value, keyCode: value === 'Enter' ? 13 : 0, ...init });
const type = (p, value) => { p.document.activeElement.value = value; p.dispatch(p.document.activeElement, 'input'); };
const settle = () => new Promise(resolve => setTimeout(resolve, 0));
const finish = async p => { await settle(); assert.deepEqual(p.errors, []); };

test('Cmd+K project search enters the saved workspace context and original active split without creating a terminal', async () => {
  const p = await workspacePage();
  p.app.workspaces.push({ id: 'w2', projectId: 'p2', name: '默认', hostID: 'beta', roots: [{ path: '/foreign', name: '搜索平台' }], focus: ['/foreign'], tasks: [] });
  p.app.projects.push({ id: 'p2', name: '异机项目', hostID: 'beta' });
  p.dispatch(p.terminal, 'keydown', { key: 'k', code: 'KeyK', metaKey: true });
  assert.equal(p.palette.paletteOpen(), true);
  type(p, '搜索平台');
  assert.equal(options(p).length, 1, 'a foreign workspace/context with the same ID never joins this host');
  assert.match(selected(p).getAttribute('aria-label'), /工作区，默认 · 搜索平台/);
  key(p, 'Enter');
  await finish(p);
  assert.deepEqual(p.picked, [['w2', null]]);
  assert.equal(p.app.wsId, 'w2');
  assert.equal(p.app.ui.ctx, 'root:/two');
  assert.equal(p.app.ui.contexts['root:/two'].active, 'saved-split');
  assert.deepEqual(JSON.parse(JSON.stringify(p.app.ui.contexts['root:/two'])), p.savedTwo.contexts['root:/two']);
  assert.equal(p.created.length, 0);
  assert.equal(p.document.activeElement, p.destination);
  assert.equal(p.palette.paletteOpen(), false);
});

test('workspace query, arrows and Escape retain input ownership and restore the opener', async () => {
  const p = await workspacePage();
  p.palette.openPalette('contexts', '默认');
  const input = p.document.activeElement;
  assert.equal(options(p).length, 2);
  const first = selected(p).getAttribute('aria-label');
  key(p, 'ArrowDown');
  assert.notEqual(selected(p).getAttribute('aria-label'), first);
  assert.equal(p.document.activeElement, input);
  key(p, 'ArrowUp');
  assert.equal(selected(p).getAttribute('aria-label'), first);
  assert.equal(input.getAttribute('aria-activedescendant'), selected(p).id);
  key(p, 'Escape');
  assert.equal(p.document.activeElement, p.terminal);
  assert.equal(p.palette.paletteOpen(), false);
  assert.deepEqual(p.picked, []);
  await finish(p);
});

test('Chinese composition and the confirming Enter replay never navigate before a deliberate Enter', async () => {
  const p = await workspacePage();
  p.palette.openPalette();
  const input = p.document.activeElement;
  p.dispatch(input, 'compositionstart');
  input.value = 'sou'; p.dispatch(input, 'input', { isComposing: true });
  key(p, 'ArrowDown', { isComposing: true, keyCode: 229 });
  key(p, 'Enter', { isComposing: true, keyCode: 229 });
  key(p, 'Escape', { isComposing: true, keyCode: 229 });
  assert.equal(p.palette.paletteOpen(), true);
  assert.deepEqual(p.picked, []);
  input.value = '搜索平台'; p.dispatch(input, 'compositionend');
  key(p, 'Enter');
  assert.deepEqual(p.picked, []);
  assert.equal(p.palette.paletteOpen(), true);
  key(p, 'Enter');
  await finish(p);
  assert.deepEqual(p.picked, [['w2', null]]);
});

test('catalog reorder and delayed provider results retain the selected workspace identity', async () => {
  const p = await workspacePage();
  const pending = [];
  p.palette.addContextProvider(() => new Promise(resolve => pending.push(resolve)));
  p.palette.openPalette('contexts', '默认');
  while (!selected(p).getAttribute('aria-label').includes('搜索平台')) key(p, 'ArrowDown');
  p.app.workspaces = p.app.workspaces.toReversed();
  p.app.projects = p.app.projects.map(project => project.id === 'p2' ? { ...project, name: '默认搜索平台' } : project);
  p.util.bus.emit('workspace-lists');
  assert.match(selected(p).getAttribute('aria-label'), /默认搜索平台/);
  pending[0]([{ aria: '过期快捷项', text: '过期快捷项', run: () => p.ran.push('stale') }]);
  pending[1]([{ aria: '文件快捷项', text: '文件快捷项', run: () => p.ran.push('file') }]);
  await settle();
  assert.equal(options(p).some(row => row.getAttribute('aria-label') === '过期快捷项'), false);
  assert.equal(options(p).some(row => row.getAttribute('aria-label') === '文件快捷项'), true);
  assert.match(selected(p).getAttribute('aria-label'), /默认搜索平台/);
  key(p, 'Enter'); await finish(p);
  assert.deepEqual(p.picked, [['w2', null]]);
  assert.deepEqual(p.ran, []);
});

test('a renamed workspace stops selection when it no longer matches instead of choosing a different row', async () => {
  const p = await workspacePage();
  p.palette.openPalette('contexts', '默认');
  while (!selected(p).getAttribute('aria-label').includes('搜索平台')) key(p, 'ArrowDown');
  p.app.workspaces = p.app.workspaces.map(w => w.id === 'w2' ? { ...w, name: '其他' } : w);
  p.util.bus.emit('workspace-lists');
  assert.equal(!!selected(p), false, 'the removed match must not select a different workspace');
  assert.equal(p.document.activeElement.getAttribute('aria-activedescendant'), null);
  assert.match(p.document.querySelector('#pal-why').textContent, /重新选择/);
  key(p, 'Enter');
  assert.deepEqual(p.picked, []);
  key(p, 'ArrowDown');
  assert.match(selected(p).getAttribute('aria-label'), /支付团队/);
  key(p, 'Enter'); await finish(p);
  assert.deepEqual(p.picked, [['w1', null]]);
});

test('deleted or foreign-replaced results report the reason and never guess the current workspace', async () => {
  for (const notify of [false, true]) {
    const p = await workspacePage();
    p.palette.openPalette('contexts', '搜索平台');
    p.app.workspaces = p.app.workspaces.filter(w => w.id !== 'w2');
    p.app.workspaces.push({ id: 'w2', projectId: 'p2', name: '默认', hostID: 'beta' });
    if (notify) p.util.bus.emit('workspace-lists');
    key(p, 'Enter');
    assert.deepEqual(p.picked, []);
    assert.equal(p.app.wsId, 'w1');
    assert.match(p.document.querySelector('#pal-why').textContent, /已删除或不再可用/);
    assert.equal(selected(p).getAttribute('aria-disabled'), 'true');
    assert.equal(p.palette.paletteOpen(), true);
    p.palette.closePalette(); await finish(p);
  }
});

test('offline and changed hosts cannot run a workspace result; reconnect keeps the intended identity', async () => {
  const p = await workspacePage();
  p.palette.openPalette('contexts', '搜索平台');
  p.hosts.setHostDirectory([{ id: 'alpha', state: 'offline' }, { id: 'beta', state: 'online' }]);
  p.util.bus.emit('link', { hostID: 'alpha' });
  key(p, 'Enter');
  assert.match(p.document.querySelector('#pal-why').textContent, /主机离线/);
  assert.deepEqual(p.picked, []);
  p.hosts.setActiveHost('beta');
  key(p, 'Enter');
  assert.match(p.document.querySelector('#pal-why').textContent, /主机已切换/);
  assert.deepEqual(p.picked, []);
  p.hosts.setActiveHost('alpha');
  p.hosts.setHostDirectory([{ id: 'alpha', state: 'online' }]);
  p.util.bus.emit('link', { hostID: 'alpha' });
  assert.match(selected(p).getAttribute('aria-label'), /搜索平台/);
  key(p, 'Enter'); await finish(p);
  assert.deepEqual(p.picked, [['w2', null]]);
});

test('empty context order, command actions and file/Tab provider actions retain their operations', async () => {
  const p = await workspacePage();
  p.palette.openPalette();
  assert.deepEqual(options(p).map(row => row.getAttribute('aria-label')), ['one，main · 默认 · 支付团队，当前', 'two，main · 默认 · 搜索平台']);
  assert.match(selected(p).getAttribute('aria-label'), /^two/);
  key(p, 'Enter'); await finish(p);
  assert.deepEqual(p.picked, [['w2', 'root:/two']]);
  p.palette.openPalette('commands', '安全命令'); key(p, 'Enter');
  assert.deepEqual(p.ran, ['command']);
  p.palette.addContextProvider(({ q }) => q === '原快捷项' ? ['文件', 'Tab'].map(kind => ({ aria: kind, text: kind, run: () => p.ran.push(kind) })) : []);
  p.palette.openPalette('contexts', '原快捷项'); key(p, 'Enter');
  p.palette.openPalette('contexts', '原快捷项'); key(p, 'ArrowDown'); key(p, 'Enter');
  assert.deepEqual(p.ran, ['command', '文件', 'Tab']);
  assert.equal(p.created.length, 0);
  await finish(p);
});

test('workspace and context search share the existing 80 result limit and distinct headings', async () => {
  const p = await workspacePage();
  p.app.workspaces = Array.from({ length: 85 }, (_, i) => ({ id: 'many-' + i, projectId: 'p1', name: '默认' + i, hostID: 'alpha', roots: [] }));
  p.palette.openPalette('contexts', '默认');
  assert.equal(options(p).length, 80);
  assert.match(p.document.querySelector('.p-more').textContent, /还有 5 个结果/);
  assert.equal(p.document.querySelector('.p-group').textContent, '工作区');
  p.palette.closePalette();
  p.app.workspaces = workspaces.map(w => ({ ...w, roots: [{ path: '/默认', name: '默认仓库', branch: 'main' }], focus: ['/默认'], tasks: [] }));
  p.palette.openPalette('contexts', '默认');
  assert.deepEqual(p.document.querySelectorAll('.p-group').map(row => row.textContent), ['工作区', '仓库、任务与分支']);
  p.palette.closePalette(); await finish(p);
});

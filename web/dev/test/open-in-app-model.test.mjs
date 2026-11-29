// 「在 Mac 上打开」 model tests (open-in-app-model.js): the shell's catalog is
// sanitized, a remote host gets only Remote-SSH apps (Finder/local-only rows
// stay visible and explain 仅本地), both menus share one row builder, and the
// settings form rejects what the shell would reject. The DOM wiring is covered
// by e2e-open-in-app.
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  FINDER_ID, MAX_CUSTOM, cleanCatalog, availability, menuItems, saveProblem,
  savePayload, openMessage, remoteLabel,
} from '../../js/open-in-app-model.js';

const preset = (id, label, installed = true, remote = '') => ({ id, label, installed, remote });
const catalog = () => [
  preset('vscode', 'VS Code', true, 'vscode'),
  preset('cursor', 'Cursor', false, 'vscode'),
  preset('zed', 'Zed', true, 'zed'),
  preset(FINDER_ID, 'Finder', true, ''),
  { id: 'custom-12345678', label: 'Sublime', command: '/usr/local/bin/subl', installed: true, remote: '', custom: true },
];

test('cleanCatalog drops malformed rows, dedupes ids and keeps the shell order', () => {
  const rows = cleanCatalog([
    { id: 'vscode', label: ' VS Code ', installed: true, remote: 'vscode' },
    { id: 'vscode', label: 'duplicate' },
    { id: 'bad id', label: 'space in id' },
    { id: 'x', label: '' },
    null,
    'nope',
    { id: 'cursor', label: 'Cursor', installed: false, remote: 'weird' },
    { id: 'custom-1', label: 'A', installed: true, command: 'subl', custom: true },
    { id: 'zed', label: 'Zed', installed: true, remote: 'zed' },
  ]);
  assert.deepEqual(rows.map((r) => r.id), ['vscode', 'cursor', 'custom-1', 'zed']);
  assert.equal(rows[0].label, 'VS Code');
  assert.equal(rows[1].remote, '', 'an unknown remote style is not trusted');
  assert.equal(rows[1].installed, false);
  assert.equal(rows[2].custom, true);
  assert.equal(cleanCatalog(null).length, 0);
  assert.equal(cleanCatalog(undefined).length, 0);
});

test('availability: Finder and local-only apps are disabled on a remote host, with the reason', () => {
  const apps = cleanCatalog(catalog());
  const finder = apps.find((a) => a.id === FINDER_ID);
  const vscode = apps.find((a) => a.id === 'vscode');
  const sub = apps.find((a) => a.id === 'custom-12345678');

  assert.deepEqual(availability(finder, 'local'), { disabled: false, sub: '', title: '' });
  const remoteFinder = availability(finder, 'remote');
  assert.equal(remoteFinder.disabled, true);
  assert.equal(remoteFinder.sub, '仅本地');
  assert.match(remoteFinder.title, /Remote-SSH/);

  assert.equal(availability(vscode, 'remote').disabled, false);
  assert.equal(availability(vscode, 'remote').sub, 'Remote SSH');
  assert.equal(availability(vscode, 'local').sub, '');

  const remoteSub = availability(sub, 'remote');
  assert.equal(remoteSub.disabled, true);
  assert.equal(remoteSub.sub, '仅本地');
  assert.match(remoteSub.title, /不支持通过 SSH/);
  // An unknown host kind is treated as remote: never claim a local path.
  assert.equal(availability(finder, undefined).disabled, true);
});

test('menuItems: header, installed apps, Finder label by target and the customize entry', () => {
  const apps = cleanCatalog(catalog());
  const seen = [];
  const rows = menuItems({ apps, hostKind: 'remote', isDir: false, onOpen: (a) => seen.push(a.id), onCustomize: () => seen.push('customize') });
  assert.deepEqual(rows[0], { header: '在 Mac 上打开' });
  const labels = rows.slice(1).map((r) => r.label);
  assert.deepEqual(labels, ['用 VS Code 打开', '用 Zed 打开', '在 Finder 中显示', '用 Sublime 打开', '自定义外部 App…']);
  // Cursor is not installed → not offered.
  assert.ok(!labels.some((l) => l.includes('Cursor')));
  const finder = rows.find((r) => r.label === '在 Finder 中显示');
  assert.equal(finder.disabled, true);
  assert.equal(finder.sub, '仅本地');
  const vscode = rows.find((r) => r.label === '用 VS Code 打开');
  vscode.onClick();
  assert.deepEqual(seen, ['vscode'], 'a disabled row has no action');
  rows.find((r) => r.label === '自定义外部 App…').onClick();
  assert.deepEqual(seen, ['vscode', 'customize']);

  const local = menuItems({ apps, hostKind: 'local', isDir: true, onOpen: () => {}, onCustomize: () => {} });
  assert.ok(local.some((r) => r.label === '在 Finder 中打开'), 'a folder opens in Finder');
  assert.equal(local.find((r) => r.label === '在 Finder 中打开').disabled, false);

  const empty = menuItems({ apps: [], hostKind: 'local', isDir: true, onOpen: () => {}, onCustomize: () => {} });
  assert.equal(empty[0].header, '在 Mac 上打开');
  assert.equal(empty[1].disabled, true);
  assert.match(empty[1].label, /没有检测到/);
  assert.equal(empty[2].label, '自定义外部 App…');
});

test('saveProblem mirrors the shell validation and savePayload trims', () => {
  assert.equal(saveProblem([{ label: 'Sublime', command: 'subl' }]), '');
  assert.equal(saveProblem([]), '');
  assert.equal(saveProblem([{ label: '', command: 'code' }]), 'App 名称不能为空');
  assert.equal(saveProblem([{ label: 'A', command: '' }]), '「A」的命令不能为空');
  assert.match(saveProblem([{ label: 'A', command: 'code --wait' }]), /不能带参数/);
  assert.equal(saveProblem([{ label: 'A', command: 'code' }, { label: 'B', command: 'code' }]), '命令重复：code');
  assert.equal(saveProblem([{ label: 'x'.repeat(61), command: 'code' }]), 'App 名称最多 60 个字');
  const many = Array.from({ length: MAX_CUSTOM + 1 }, (_, i) => ({ label: `A${i}`, command: `app${i}` }));
  assert.equal(saveProblem(many), `最多添加 ${MAX_CUSTOM} 个外部 App`);
  assert.deepEqual(savePayload([{ label: '  A  ', command: '  code  ' }]), [{ label: 'A', command: 'code' }]);
  assert.deepEqual(savePayload(null), []);
});

test('openMessage accepts only a shaped request and drops a bad path', () => {
  const msg = openMessage({ id: 3, hostID: '11111111-1111-1111-1111-111111111111', appId: 'vscode', paths: ['/data/w', '/data/w/a.go'], line: 12 });
  assert.deepEqual(msg, { type: 'openInApp', id: 3, hostID: '11111111-1111-1111-1111-111111111111', appId: 'vscode', paths: ['/data/w', '/data/w/a.go'] });
  const file = openMessage({ id: 4, hostID: 'h', appId: 'vscode', paths: ['/data/w/a.go'], line: 12 });
  assert.equal(file.line, 12, 'a line belongs to one file');
  assert.equal(openMessage({ id: 3, hostID: 'h', appId: 'vscode', paths: ['relative/path'] }), null);
  assert.equal(openMessage({ id: 0, hostID: 'h', appId: 'vscode', paths: ['/w'] }), null);
  assert.equal(openMessage({ id: 1, hostID: '', appId: 'vscode', paths: ['/w'] }), null);
  assert.equal(openMessage({ id: 1, hostID: 'h', appId: 'bad id', paths: ['/w'] }), null);
  assert.equal(openMessage({ id: 1, hostID: 'h', appId: 'vscode', paths: [] }), null);
  const noLine = openMessage({ id: 1, hostID: 'h', appId: 'vscode', paths: ['/w'], line: 0 });
  assert.equal('line' in noLine, false, 'no line means the whole folder');
});

test('remoteLabel names the transport on the settings row', () => {
  assert.equal(remoteLabel({ remote: 'vscode' }), 'Remote-SSH');
  assert.equal(remoteLabel({ remote: 'zed' }), 'SSH');
  assert.equal(remoteLabel({ remote: '' }), '仅本地');
  assert.equal(remoteLabel(null), '仅本地');
});

// FT50-03: the pane-head words of the 「Argo 已代你信任这个目录」 notice.
import test from 'node:test';
import assert from 'node:assert/strict';
import { trustNoticeText, groupByFile, effectText } from '../../js/trust-notice-model.js';

test('counts become the chip and the spoken sentence', () => {
  assert.deepEqual(trustNoticeText({ hooks: 1, mcp: 2 }), {
    chip: '已代你信任 · hooks 1 · MCP 2 · 查看',
    full: 'Argo 已代你信任这个目录 · 它带有项目级 hooks（1）和 MCP 服务（2）· 查看',
  });
  assert.equal(trustNoticeText({ plugins: 1, commands: 2, unread: 1 }).full,
    'Argo 已代你信任这个目录 · 它带有项目级插件（1）、命令设置（2）和未读取的配置文件（1）· 查看');
  assert.equal(trustNoticeText({ mcp: 3 }).chip, '已代你信任 · MCP 3 · 查看');
  assert.deepEqual(trustNoticeText({ env: 2, permissions: 1 }), {
    chip: '已代你信任 · 环境变量 2 · 权限 1 · 查看',
    full: 'Argo 已代你信任这个目录 · 它带有项目级环境变量（2）和权限设置（1）· 查看',
  });
});

test('an unreadable record is shown, not taken for no notice', () => {
  assert.equal(trustNoticeText({ broken: true }).chip, '目录信任记录读取失败 · 查看');
});

test('no notice, a seen one (absent) or junk shows nothing', () => {
  for (const x of [undefined, null, {}, { hooks: 0 }, { hooks: '2' }, 'x']) assert.equal(trustNoticeText(x), null);
});

test('items group by file in order', () => {
  const g = groupByFile([{ file: '/a', name: '1' }, { file: '/b', name: '2' }, { file: '/a', name: '3' }, null, { name: 'nofile' }]);
  assert.deepEqual(g.map((x) => [x.file, x.items.map((i) => i.name)]), [['/a', ['1', '3']], ['/b', ['2']]]);
});

test('the dialog says what the listed kinds do', () => {
  assert.equal(effectText([{ kind: 'mcp' }]), '');
  assert.equal(effectText([{ kind: 'env' }, { kind: 'permission' }]), '：环境变量会改变 Claude 连接的服务和它运行的命令，权限设置不再询问就放行');
  assert.equal(effectText([{ kind: 'hook' }]), '：Hook 和命令设置会执行其中的命令');
});

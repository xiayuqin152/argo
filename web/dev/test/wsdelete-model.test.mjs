// FT15-01: the 删除工作区 confirmation says what really happens.
import test from 'node:test';
import assert from 'node:assert/strict';
import { deleteText, closedRecords, deleteNotices, deletedRow } from '../../js/wsdelete-model.js';

const shell = (title, cwd = '/r/a') => ({ id: title, title, cwd });
const agent = (title) => ({ id: title, title, cwd: '/r/a', agent: { run: 'r-' + title, engine: 'claude', profile: 'Claude', session: 's-' + title } });
const data = (cp, dl) => ({ checkpoints: cp, downloads: dl });

test('the dialog text follows the plan', () => {
  for (const [name, plan, want, ok] of [
    ['empty workspace', { terminals: [], data: data({ count: 0, bytes: 0 }, { count: 0, bytes: 0 }) },
      ['不会删除任何文件夹'], '删除'],
    ['data only, sized', { terminals: [], keep: 5, data: data({ count: 3, bytes: 2048 }, { count: 1, bytes: 1024 }) },
      ['检查点 3 个、Agent 下载 1 个（共 3.0 KB）会移到备份', '「恢复已删除的工作区」', '最近 5 个'], '删除'],
    ['demos too', { terminals: [], data: { checkpoints: { count: 1, bytes: 1024 }, demos: { count: 2, bytes: 1024 } } },
      ['检查点 1 个、浏览器演示 2 个（共 2.0 KB）会移到备份'], '删除'],
    ['size not measured in time', { terminals: [], data: data({ count: 2, bytes: -1 }, { count: 0, bytes: 0 }) },
      ['检查点 2 个（占用空间没来得及统计）'], '删除'],
    ['ended terminals kept', { terminals: [], ended: 2, data: {} },
      ['已退出的终端 2 个连同输出一起保留'], '删除'],
    ['children detach without cascade', { terminals: [], children: [{ id: 'c1', name: '平台适配' }, { id: 'c2', name: '返工修复' }], data: {} },
      ['有 2 个直接子工作区：「平台适配」、「返工修复」', '父工作区会置空', '不会级联删除'], '删除'],
    ['shells only', { terminals: [shell('build')], agents: 0, data: {} },
      ['还有 1 个终端在运行：「build」。删除会结束它们，无法恢复。'], '结束 1 个终端并删除'],
    ['agents first, five names', { terminals: [shell('s1'), agent('a1'), shell('s2'), agent('a2'), shell('s3'), shell('s4')], agents: 2, data: {} },
      ['还有 6 个终端在运行（其中 Agent 2 个）：「a1」、「a2」、「s1」、「s2」、「s3」 等 6 个', 'Agent 的对话保存在会话库，可随时续接，普通终端无法恢复'], '结束 6 个终端并删除'],
  ]) {
    const t = deleteText('需求 A', plan);
    assert.equal(t.title, '删除工作区「需求 A」？', name);
    for (const w of want) assert.ok(t.body.includes(w), `${name}: ${t.body}`);
    assert.equal(t.ok, ok, name);
    assert.ok(!t.body.includes('只删除工作区记录'), name);
  }
});

test('ended terminals become 最近关闭 records', () => {
  const recs = closedRecords({ terminals: [agent('a1'), shell('s1', '/r/b'), { id: 'u', title: '', cwd: '/r/c', unmanaged: { engine: 'codex', name: 'Codex', session: { id: 'x' } } }] }, 'T');
  assert.deepEqual(recs.map((r) => [r.kind, r.title, r.cwd, r.engine, r.session, r.run]), [
    ['agent', 'a1', '/r/a', 'claude', 's-a1', 'r-a1'],
    ['shell', 's1', '/r/b', '', '', ''],
    ['unmanaged', 'c', '/r/c', 'codex', 'x', ''],
  ]);
  assert.ok(recs.every((r) => r.closedAt === 'T'));
});

test('cleanup failures after a deletion are shown as errors', () => {
  assert.deepEqual(deleteNotices('需求 A', { ok: true, warnings: [] }), [{ text: '已删除「需求 A」', kind: '' }]);
  const n = deleteNotices('需求 A', { ok: true, warnings: ['清理更早的工作区备份失败：20261106T0-x：检查点：permission denied'] });
  assert.deepEqual(n.map((x) => x.kind), ['', 'err']);
  assert.ok(n[1].text.includes('permission denied') && n[1].text.includes('「需求 A」'));
});

test('restore list rows: readable backups restore, unreadable ones say why and where', () => {
  assert.deepEqual(deletedRow({ name: 'n1', workspace: '需求 A', project: 'P', data: { checkpoints: { count: 2 }, downloads: { count: 0 } } }),
    { title: '需求 A', detail: 'P · 检查点 2 个', restorable: true });
  assert.equal(deletedRow({ workspace: 'B', data: { demos: { count: 3 } } }).detail, '演示 3 个');
  const bad = deletedRow({ name: 'n2', error: '备份版本 2 不受支持', path: '/s/deleted-workspaces/n2' });
  assert.equal(bad.restorable, false);
  assert.ok(bad.detail.includes('备份版本 2 不受支持') && bad.detail.includes('/s/deleted-workspaces/n2'));
});

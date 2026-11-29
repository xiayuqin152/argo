import { test } from 'node:test';
import assert from 'node:assert/strict';
import { splitChanges, openAction, ownerNote, commitTitle, reviewRefs, actionTag, savedNote } from '../../js/changes-model.js';

// FT84-01: loomd's scope splits the list; an old loomd (no scope) keeps one list.
test('changes split into the checkout and 检出外 in argo order', () => {
  const list = [{ path: '/r/a.go', scope: 'checkout' }, { path: '/tmp/x.md', scope: 'outside' }, { path: '/r/b.go' }, { path: '/o/c.go', scope: 'repo' }];
  const { inside, outside } = splitChanges(list);
  assert.deepEqual(inside.map((c) => c.path), ['/r/a.go', '/r/b.go']);
  assert.deepEqual(outside.map((c) => c.path), ['/tmp/x.md', '/o/c.go']);
});

test('a click diffs only what HEAD has; new files open as themselves, Markdown as preview', () => {
  for (const [ch, want] of [
    [{ path: '/r/a.go', head: true }, 'diff'],
    [{ path: '/r/a.go' }, 'diff'], // HEAD unknown: the plain diff stays
    [{ path: '/r/new.go', head: false }, 'open'],
    [{ path: '/tmp/r-report.md', head: false }, 'markdown'],
    [{ path: '/tmp/[*?] 报告.MD', head: false }, 'markdown'],
    [{ path: '/r/docs/api.md', head: true }, 'diff'],
  ]) assert.equal(openAction(ch), want, ch.path);
});

// FT87-01
test('commit rows: amend and shared-time wording, refs for review', () => {
  const amend = { sha: 'b'.repeat(40), subject: 'fix', action: 'amend', replaced: 'a'.repeat(40), others: [{ run: 'r2', title: '修复 | 登录' }, { run: 'r3', title: '修复 | 登录' }] };
  assert.equal(actionTag(amend), '已修改提交');
  assert.equal(actionTag({ action: 'commit' }), '');
  assert.equal(ownerNote(amend), '可能是 修复 | 登录 的');
  assert.equal(ownerNote({ others: [] }), '');
  assert.match(commitTitle(amend), /替换了 aaaaaaaaa（a{40}）/);
  assert.match(commitTitle({ ...amend, replaced: '' }), /不在最近 200 条 reflog/);
  assert.deepEqual(reviewRefs(amend), { base: amend.sha + '^', head: amend.sha });
  assert.equal(reviewRefs({ sha: 'c', root: true }), null);
});

test('FT50-02: a change the user also saved in Argo\'s editor says when', () => {
  const now = new Date(2026, 4, 1, 15, 0);
  assert.deepEqual(savedNote({ savedAt: new Date(2026, 4, 1, 14, 59).toISOString() }, now), { tag: '你也改过（14:59）', title: 'Agent 开始之后你也在 Argo 编辑器里保存过这个文件（最后一次 14:59）；终端里手敲的改动 Argo 看不到' });
  assert.equal(savedNote({}, now), null);
  assert.equal(savedNote({ savedAt: 'x' }, now), null);
  assert.equal(savedNote({ savedAt: '2026-01-02T03:04:00' }, now).tag, '你也改过（1 月 2 日 03:04）', 'another day names the date');
});

import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, settle } from '../team-workspace-fixture.mjs';

test('team retention discloses family and history coverage from the matching feed', async () => {
  const f = await teamFixture();
  f.card.memberRetention = { total: 300, retained: 153, omittedHistory: 400 };
  const p = f.createPane();
  try {
    await settle(); await settle();
    const note = () => p.body.querySelector('[data-key="team-retention"]');
    assert.equal(note().textContent, '已显示 153/300 · 历史裁剪 400');
    assert.match(note().getAttribute('aria-label'), /省略 147 项较早结束任务、400 个历史轮次/);
    assert.match(note().getAttribute('title'), /统计、筛选及待看结果均以当前保留任务为范围/);
    const compact = p.body.querySelector('[data-key="team-compact-count"]');
    assert.match(compact.textContent, /\*$/);
    assert.match(compact.getAttribute('aria-label'), /当前保留 153\/300 项任务/);
    p.teamQuery = '不存在的任务';
    p.renderSummary();
    assert.equal(note().textContent, '已显示 153/300 · 历史裁剪 400', 'filters must not redefine snapshot coverage');
    p.detail.memberRetention = { total: 500, retained: 99, omittedHistory: 20 };
    delete f.card.memberRetention;
    p.renderSummary();
    assert.equal(note(), null, 'old detail coverage must not leak into the current unpruned feed');
  } finally { p.dispose(); }
});

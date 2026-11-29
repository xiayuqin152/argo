import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, settle } from '../team-workspace-fixture.mjs';

const byKey = (pane, key) => pane.body.querySelector(`[data-key="${key}"]`);
const flush = async () => { await settle(); await settle(); };
const guardLabel = '累计工作树：待复核文本匹配';
const badge = (card, label) => card.querySelectorAll('button').find((node) => node.textContent === label);
const taskCard = (pane) => byKey(pane, 'member-content').querySelector('.task-card');
const guard = () => ({ summary: '新增 100 处跳过测试', total: 187, more: 87,
  hits: Array.from({ length: 100 }, (_, index) => ({ path: `check-${index}.test.mjs`, line: index + 1, text: 'test.skip' })) });
const check = () => ({ state: 'passed', command: 'node check.mjs', exitCode: 0,
  tail: ['check output', '<script>literal log text</script>'], log: '/fixture/check.log' });

function assertWorkspaceHeader(card) {
  const execution = card.querySelector(':scope > .tc-execution');
  assert.ok(execution, 'use the production workspace execution disclosure');
  assert.equal(card.querySelector(':scope > .tc-head'), null, 'the header is nested, never a direct child');
  assert.equal(execution.querySelector(':scope > .tc-head'), card.querySelector('.tc-head'));
  return execution;
}

for (const layout of ['board', 'list']) {
  for (const kind of ['budget', 'hits']) {
    test(`${layout} report-search retains ${kind} guard and reading`, async (context) => {
      const members = sampleMembers(20, 480);
      const summary = '1 个未跟踪文件超出扫描预算，未读取';
      members[0].task.guard = kind === 'hits' ? guard() : { summary, hits: null, total: 187, more: 87 };
      const fixture = await teamFixture({ members });
      const pane = fixture.createPane({ memberId: members[0].id, teamLayout: layout });
      context.after(() => pane.dispose()); await flush();
      fixture.dispatch(byKey(pane, 'team-report-mode'), 'click');
      const content = byKey(pane, 'member-content'), card = taskCard(pane);
      const execution = assertWorkspaceHeader(card);
      if (kind === 'budget') {
        assert.ok(content.textContent.includes(`累计工作树：${summary}`));
        assert.equal(badge(card, guardLabel), undefined);
      } else {
        fixture.dispatch(badge(card, guardLabel), 'click');
        const list = card.querySelector(':scope > .tc-guard-list');
        assert.ok(list);
        assert.equal(list.parentElement, card);
        assert.equal(card.children.indexOf(list), card.children.indexOf(execution) + 1);
        assert.equal(list.querySelectorAll('.list-row').length, 100);
        assert.match(list.textContent, /共 187 条命中 · 已展示 100 条 · 未展示 87 条/);
        assert.match(list.textContent, /可能含历史、接管及前轮内容/);
        assert.match(list.textContent, /已展示命中中（分类计数）/);
      }
      const text = content.textContent, input = byKey(pane, 'team-report-query');
      const outline = byKey(pane, 'team-outline'), selection = byKey(pane, 'team-selection');
      const requests = fixture.calls.length;
      input.focus(); outline.scrollTop = 87; selection.scrollTop = 146;
      pane.renderSummary();
      assert.equal(byKey(pane, 'member-content'), content);
      assert.equal(content.textContent, text);
      assert.equal(byKey(pane, 'team-report-query'), input);
      assert.equal(fixture.context.document.activeElement, input);
      assert.equal(byKey(pane, 'team-outline'), outline); assert.equal(outline.scrollTop, 87);
      assert.equal(byKey(pane, 'team-selection'), selection); assert.equal(selection.scrollTop, 146);
      assert.equal(fixture.calls.length, requests);
      fixture.dispatch(byKey(pane, 'team-report-mode'), 'click');
      assert.equal(pane.teamLayout, layout);
      assert.ok(byKey(pane, `member:${pane.selected}`));
      assert.equal(byKey(pane, 'member-content').textContent, text);
    });
  }

  test(`${layout} check-log and guard preserve open and closed state across content redraws`, async (context) => {
    const members = sampleMembers(2, 0);
    members[0].task = { ...members[0].task, guard: guard(), check: check() };
    const fixture = await teamFixture({ members });
    const pane = fixture.createPane({ memberId: members[0].id, teamLayout: layout });
    context.after(() => pane.dispose()); await flush();
    const initial = taskCard(pane), execution = assertWorkspaceHeader(initial);
    execution.open = true;
    const checkLabel = 'Argo 复核：通过';
    const selectors = ['.tc-check-log', '.tc-guard-list'], labels = [checkLabel, guardLabel];
    for (let index = 0; index < labels.length; index++) {
      assert.equal(badge(initial, labels[index]).getAttribute('aria-expanded'), 'false');
      fixture.dispatch(badge(initial, labels[index]), 'click');
      const block = initial.querySelector(':scope > ' + selectors[index]);
      assert.ok(block);
      assert.equal(block.parentElement, initial);
      assert.equal(initial.children.indexOf(block), initial.children.indexOf(execution) + 1);
      assert.equal(badge(initial, labels[index]).getAttribute('aria-expanded'), 'true');
    }
    assert.match(initial.querySelector('.tc-check-log').textContent, /check output\n<script>literal log text<\/script>/);
    assert.equal(initial.querySelector('script'), null);
    const oldContent = byKey(pane, 'member-content');
    await pane.loadMember(pane.selected); await flush();
    assert.notEqual(byKey(pane, 'member-content'), oldContent, 'a real member response redraws the content');
    const redrawn = taskCard(pane);
    assert.notEqual(redrawn, initial);
    assert.equal(assertWorkspaceHeader(redrawn).open, true);
    for (let index = 0; index < labels.length; index++) {
      assert.equal(badge(redrawn, labels[index]).getAttribute('aria-expanded'), 'true');
      assert.equal(redrawn.querySelectorAll(':scope > ' + selectors[index]).length, 1);
      fixture.dispatch(badge(redrawn, labels[index]), 'click');
      assert.equal(redrawn.querySelector(':scope > ' + selectors[index]), null);
      assert.equal(badge(redrawn, labels[index]).getAttribute('aria-expanded'), 'false');
    }
    assertWorkspaceHeader(redrawn).open = false;
    await pane.loadMember(pane.selected); await flush();
    const closed = taskCard(pane);
    assert.notEqual(closed, redrawn);
    assert.equal(assertWorkspaceHeader(closed).open, false);
    for (let index = 0; index < labels.length; index++) {
      assert.equal(closed.querySelector(':scope > ' + selectors[index]), null);
      assert.equal(badge(closed, labels[index]).getAttribute('aria-expanded'), 'false');
      fixture.dispatch(badge(closed, labels[index]), 'click');
      assert.equal(closed.querySelectorAll(':scope > ' + selectors[index]).length, 1);
      fixture.dispatch(badge(closed, labels[index]), 'click');
      assert.equal(closed.querySelector(':scope > ' + selectors[index]), null);
    }
  });
}

test('ordinary task detail uses the same guard and check-log insertion and closing handlers', async () => {
  const members = sampleMembers(1, 0);
  members[0].task = { ...members[0].task, guard: guard(), check: check() };
  const fixture = await teamFixture({ members });
  const renderCard = fixture.agents.memberExtras.find((render) => render.name === 'taskCard');
  const card = renderCard(members[0], fixture.card, { detail: true, open() {} });
  const head = card.querySelector(':scope > .tc-head');
  assert.ok(head);
  assert.equal(card.querySelector('.tc-execution'), null);
  for (const [label, selector] of [['Argo 复核：通过', '.tc-check-log'], [guardLabel, '.tc-guard-list']]) {
    fixture.dispatch(badge(card, label), 'click');
    const block = card.querySelector(':scope > ' + selector);
    assert.ok(block);
    assert.equal(card.children.indexOf(block), card.children.indexOf(head) + 1);
    fixture.dispatch(badge(card, label), 'click');
    assert.equal(card.querySelector(':scope > ' + selector), null);
    assert.equal(badge(card, label).getAttribute('aria-expanded'), 'false');
  }
});

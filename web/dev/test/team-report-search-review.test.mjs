import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, settle } from '../team-workspace-fixture.mjs';

test('F1 historical team keeps file preview available without a live summary', async () => {
  const members = sampleMembers(0, 1), path = '/fixture/argo/research/needle.md';
  members[0].task.reportFile = path;
  const f = await teamFixture({ members }), p = f.createPane();
  const byKey = key => p.body.querySelector(`[data-key="${key}"]`);
  try {
    await settle(); await settle();
    p.openMember(members[0].id); await settle(); await settle();
    // onAgents/update explicitly permits a pane backed by its scoped detail
    // after the run disappears from the live summary map.
    f.app.agents.delete('lead'); p.update(); p.renderSummary();
    assert.equal(p.agent, null); assert.equal(p.detail.leader, true);
    assert.equal(f.agents.contextOfRun('lead'), null);
    const existing = p.body.querySelector('[aria-label="打开任务 fixture-0 的报告文件"]');
    assert.ok(existing, 'existing member report link renders');
    assert.equal(existing.getAttribute('disabled'), null);
    f.dispatch(existing, 'click'); await settle();
    assert.equal(f.calls.filter(c => c[0] === 'previewArtifact').at(-1)[1].path, path);
    f.state.reportSearch = async (run, ws, query, { history }) => ({
      run, workspace: ws, query, history, total: 1, next: null,
      coverage: { executions: 1, searched: 1, missingReports: 0, protocolErrors: 0, unreadable: 0, truncated: false, errors: [] },
      rows: [{ id: 'fixture-0', family: 'family-0', name: 'historical worker', round: 1, rounds: 1, latest: 'fixture-0',
        state: 'done', outcome: 'reported_done', check: 'none', moreMatches: 0,
        matches: [{ field: 'reportFile', snippet: 'research/needle.md', path }] }],
    });
    f.dispatch(byKey('team-report-mode'), 'click');
    const input = byKey('team-report-query'); input.value = 'needle';
    f.dispatch(input, 'input'); f.dispatch(byKey('team-report-query'), 'keydown', { key: 'Enter' });
    await settle(); await settle();
    const file = byKey('report-hit:fixture-0').querySelectorAll('button').find(b => b.textContent === '打开文件');
    assert.ok(file, 'same file is a report search hit');
    assert.equal(file.getAttribute('disabled'), null,
      'historical search keeps the existing file preview capability');
    f.dispatch(file, 'click'); await settle();
    const opened = f.calls.filter(c => c[0] === 'previewArtifact').at(-1)[1];
    assert.equal(opened.path, path); assert.equal(opened.hostID, 'fixture');
    assert.equal(opened.ws, 'fixture-ws');
  } finally { p.dispose(); }
});

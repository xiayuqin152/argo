import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, memberDetail, deferred, settle } from '../team-workspace-fixture.mjs';

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const hit = (id = 'old-round') => ({ id, family: 'family-0', name: '无关键词的任务', round: 1, rounds: 2, latest: 'new-round',
  state: 'done', outcome: 'partial', check: 'failed', matches: [
    { field: 'summary', snippet: 'fixture 六项失败已经闭合' },
    { field: 'reportFile', snippet: 'research/中文/report.md', path: '/fixture/argo/research/中文/report.md' },
  ], moreMatches: 0 });
const reply = (run, workspace, query, history, rows = [hit()], extra = {}) => ({ run, workspace, query, history, rows,
  total: rows.length, next: null, coverage: { scanned: 500, executions: 500, searched: history ? 500 : 250,
    missingReports: 3, protocolErrors: 1, unreadable: 0, errors: [], truncated: false }, ...extra });
async function setup(leaf = {}) {
  const f = await teamFixture({ members: sampleMembers(3, 0) }), p = f.createPane(leaf);
  await settle(); await settle();
  f.dispatch(byKey(p, 'team-report-mode'), 'click');
  return { f, p };
}
function enter(f, p, query) {
  const input = byKey(p, 'team-report-query'); input.value = query;
  f.dispatch(input, 'input');
  return f.dispatch(byKey(p, 'team-report-query'), 'keydown', { key: 'Enter' });
}

test('report search is explicit, opens the exact historical execution and previews only a clicked path', async () => {
  const { f, p } = await setup();
  try {
    assert.equal(f.calls.filter(c => c[0] === 'teamReportSearch').length, 0);
    assert.equal(byKey(p, 'team-report-mode').getAttribute('aria-expanded'), 'true');
    f.state.reportSearch = async (run, ws, query, { history }) => reply(run, ws, query, history);
    enter(f, p, '六项失败'); await settle(); await settle();
    const calls = f.calls.filter(c => c[0] === 'teamReportSearch');
    assert.equal(calls.length, 1); assert.equal(calls[0][1], 'fixture');
    assert.equal(calls[0][5].history, false, 'latest family is the default');
    assert.match(byKey(p, 'team-report-results').textContent, /汇报结论：fixture 六项失败已经闭合/);
    assert.match(byKey(p, 'team-report-results').textContent, /第 1\/2 轮 · old-round · 历史轮次/);
    assert.match(byKey(p, 'team-report-results').textContent, /worker 部分完成.*Argo 复核：失败/);
    assert.equal(f.calls.filter(c => c[0] === 'previewArtifact').length, 0);
    const file = byKey(p, 'report-hit:old-round').querySelectorAll('button').find(b => b.textContent === '打开文件');
    f.dispatch(file, 'click'); await settle();
    const opened = f.calls.find(c => c[0] === 'previewArtifact')[1];
    assert.equal(opened.path, '/fixture/argo/research/中文/report.md'); assert.equal(opened.hostID, 'fixture');

    // A newer family execution arrives after the hit, while old-round is
    // absent from the pruned feed. Opening must still read old-round exactly.
    f.card.members.push({ ...f.card.members[0], id: 'task:new-round', task: { ...f.card.members[0].task, id: 'new-round', latest: 'new-round' } });
    f.state.member = async (id) => memberDetail({ ...f.card.members[0], id, task: { ...f.card.members[0].task, id: id.slice(5) } });
    f.dispatch(byKey(p, 'report-hit:old-round').querySelector('button'), 'click'); await settle(); await settle();
    assert.equal(p.selected, 'task:old-round'); assert.equal(p.member.data.id, 'task:old-round');
    assert.equal(f.calls.filter(c => c[0] === 'member').at(-1)[3], 'task:old-round');
    assert.ok(byKey(p, 'member-content'), 'exact execution details render outside the feed outline');
    const history = byKey(p, 'team-report-history'); history.checked = true;
    f.dispatch(history, 'change'); await settle();
    assert.equal(f.calls.filter(c => c[0] === 'teamReportSearch').at(-1)[5].history, true);
    f.dispatch(byKey(p, 'team-report-mode'), 'click');
    assert.equal(byKey(p, 'team-report-mode').getAttribute('aria-expanded'), 'false');
  } finally { p.dispose(); }
});

test('report search renders the complete original summary snippet', async () => {
  const { f, p } = await setup();
  const summary = '搜索原文🚀'.repeat(100);
  try {
    f.state.reportSearch = async (run, ws, query, { history }) => ({ ...reply(run, ws, query, history, [hit()]),
      rows: [{ ...hit(), matches: [{ field: 'summary', snippet: summary }] }] });
    enter(f, p, '搜索原文'); await settle(); await settle();
    assert.ok(byKey(p, 'team-report-results').textContent.includes(summary), 'search result text is not clipped by compactLine');
  } finally { p.dispose(); }
});

test('query, history, close, cancellation and disposal reject delayed responses', async () => {
  const { f, p } = await setup();
  const pending = [];
  f.state.reportSearch = (run, ws, query, opts) => {
    const d = deferred(); pending.push({ d, run, ws, query, opts }); return d.promise;
  };
  const finish = (item, id) => item.d.resolve(reply(item.run, item.ws, item.query, item.opts.history, [hit(id)]));
  try {
    enter(f, p, 'first');
    enter(f, p, 'second');
    assert.equal(pending[0].opts.signal.aborted, true);
    finish(pending[1], 'second'); await settle();
    finish(pending[0], 'first'); await settle();
    assert.ok(byKey(p, 'report-hit:second')); assert.equal(byKey(p, 'report-hit:first'), null);
    enter(f, p, 'second');
    const history = byKey(p, 'team-report-history'); history.checked = true;
    f.dispatch(history, 'change');
    assert.equal(pending[2].opts.signal.aborted, true);
    finish(pending[3], 'historical'); await settle(); finish(pending[2], 'latest'); await settle();
    assert.ok(byKey(p, 'report-hit:historical')); assert.equal(byKey(p, 'report-hit:latest'), null);
    const staleHit = byKey(p, 'report-hit:historical').querySelector('button');
    const previousSelection = p.selected;
    enter(f, p, 'cancel');
    f.dispatch(staleHit, 'click');
    assert.equal(p.selected, previousSelection, 'an old hit retained during a deferred render cannot navigate after the query changes');
    f.dispatch(byKey(p, 'team-report-results').querySelectorAll('button').find(b => b.textContent === '取消搜索'), 'click');
    assert.equal(pending[4].opts.signal.aborted, true);
    finish(pending[4], 'cancelled'); await settle();
    assert.equal(byKey(p, 'report-hit:cancelled'), null);
    enter(f, p, 'close'); f.dispatch(byKey(p, 'team-report-mode'), 'click');
    assert.equal(pending[5].opts.signal.aborted, true); finish(pending[5], 'closed'); await settle();
    assert.equal(byKey(p, 'team-report-results'), null);
    f.dispatch(byKey(p, 'team-report-mode'), 'click'); enter(f, p, 'dispose');
    p.dispose(); assert.equal(pending[6].opts.signal.aborted, true); finish(pending[6], 'disposed'); await settle();
    assert.equal(p.teamReportSearch, null);
  } finally { p.dispose(); }
});

test('host/workspace scope changes abort even when the same IDs return later; mismatched replies show an error', async () => {
  for (const event of ['host', 'workspace']) {
    const { f, p } = await setup(), d = deferred();
    let opts;
    f.state.reportSearch = (run, ws, query, options) => { opts = options; return d.promise; };
    try {
      enter(f, p, 'scope');
      if (event === 'host') f.state.hostID = 'other-host'; else f.app.wsId = 'other-workspace';
      f.util.bus.emit(event);
      if (event === 'host') f.state.hostID = 'fixture'; else f.app.wsId = 'fixture-ws';
      assert.equal(opts.signal.aborted, true);
      d.resolve(reply('lead', 'fixture-ws', 'scope', false)); await settle();
      assert.equal(p.teamReportSearch, null);
      assert.equal(p.disposed, true);
      const reopened = f.createPane(); await settle();
      f.dispatch(byKey(reopened, 'team-report-mode'), 'click');
      f.state.reportSearch = async (run, ws, query, { history }) => reply('other-run', ws, query, history);
      enter(f, reopened, 'mismatch'); await settle();
      assert.match(byKey(reopened, 'team-report-status').textContent, /搜索响应与当前团队不一致/);
      assert.equal(byKey(reopened, 'report-hit:old-round'), null);
      reopened.dispose();
    } finally { p.dispose(); }
  }
});

test('pagination, partial coverage, request errors and IME remain explicit without background reads', async () => {
  const { f, p } = await setup();
  try {
    let count = 0;
    f.state.reportSearch = async (run, ws, query, { history, offset }) => {
      count++;
      return reply(run, ws, query, history, [hit(offset ? 'page-2' : 'page-1')], { total: 2, next: offset ? null : 25,
        coverage: { scanned: 2048, executions: 500, searched: 500, missingReports: 4, protocolErrors: 2,
          unreadable: 1, errors: ['损坏记录'], truncated: true, reason: '达到读取上限' } });
    };
    const input = byKey(p, 'team-report-query');
    f.dispatch(input, 'compositionstart'); input.value = '中文路径'; f.dispatch(input, 'input', { isComposing: true });
    f.dispatch(input, 'keydown', { key: 'Enter', isComposing: true, keyCode: 229 });
    assert.equal(count, 0);
    f.dispatch(input, 'compositionend'); f.dispatch(byKey(p, 'team-report-query'), 'keydown', { key: 'Enter' }); await settle();
    assert.match(byKey(p, 'team-report-results').textContent, /读取上限.*无法确认各任务族最新轮/);
    assert.match(byKey(p, 'team-report-status').textContent, /覆盖不完整，最新轮次尚未确认/);
    assert.doesNotMatch(byKey(p, 'team-report-status').textContent, /找到 0|命中 0/);
    f.dispatch(byKey(p, 'team-report-results').querySelectorAll('button').find(b => b.textContent === '更多结果'), 'click'); await settle();
    assert.equal(count, 2); assert.ok(byKey(p, 'report-hit:page-1')); assert.ok(byKey(p, 'report-hit:page-2'));
    p.renderSummary(); p.renderSummary(); assert.equal(count, 2, 'feed repaint never searches');
    f.state.reportSearch = async () => { throw new Error('offline'); };
    enter(f, p, 'error'); await settle();
    assert.match(byKey(p, 'team-report-status').textContent, /搜索失败：offline/);
    assert.equal(byKey(p, 'report-hit:page-1'), null);
  } finally { p.dispose(); }
});

test('scope metadata gaps show incomplete coverage without claiming a latest execution', async () => {
  const { f, p } = await setup();
  try {
    f.state.reportSearch = async (run, ws, query, { history }) => reply(run, ws, query, history, [], {
      coverage: { executions: 1, searched: 0, missingReports: 0, protocolErrors: 0,
        scopeUnreadable: 2, unreadable: 0, truncated: false, errors: [] },
    });
    enter(f, p, 'needle'); await settle();
    assert.match(byKey(p, 'team-report-status').textContent, /覆盖不完整，最新轮次尚未确认/);
    assert.doesNotMatch(byKey(p, 'team-report-status').textContent, /命中 0/);
    assert.match(byKey(p, 'team-report-results').textContent, /2 条团队范围元数据缺失或不可读/);
  } finally { p.dispose(); }
});

test('retained file buttons cannot preview after query or host/workspace scope changes', async () => {
  for (const event of ['query', 'host', 'workspace']) {
    const { f, p } = await setup();
    try {
      f.state.reportSearch = async (run, ws, query, { history }) => reply(run, ws, query, history);
      enter(f, p, 'needle'); await settle();
      const file = byKey(p, 'report-hit:old-round').querySelectorAll('button').find(b => b.textContent === '打开文件');
      assert.ok(file);
      if (event === 'query') {
        const input = byKey(p, 'team-report-query'); input.value = 'different'; f.dispatch(input, 'input');
      } else {
        if (event === 'host') f.state.hostID = 'other-host'; else f.app.wsId = 'other-workspace';
        f.util.bus.emit(event);
        if (event === 'host') f.state.hostID = 'fixture'; else f.app.wsId = 'fixture-ws';
      }
      f.dispatch(file, 'click'); await settle();
      assert.equal(f.calls.filter(c => c[0] === 'previewArtifact').length, 0, event);
    } finally { p.dispose(); }
  }
});

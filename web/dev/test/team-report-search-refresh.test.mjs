import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, memberDetail, deferred, settle } from '../team-workspace-fixture.mjs';

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const calls = (f, type) => f.calls.filter(c => c[0] === type);
const hit = { id: 'old-round', family: 'family-0', name: 'historical report', round: 1, rounds: 2, latest: 'new-round',
  state: 'done', outcome: 'reported_done', check: 'passed', moreMatches: 0,
  matches: [{ field: 'reportFile', snippet: 'research/needle.md', path: '/fixture/argo/research/needle.md' }] };
const reply = (run, workspace, query, history) => ({ run, workspace, query, history, rows: [hit], total: 2, next: 25,
  coverage: { executions: 2, searched: 2, missingReports: 0, protocolErrors: 0, unreadable: 0, truncated: false, errors: [] } });

// Same deterministic clock as team-member-refresh: each timer turn settles
// the production pane's HTTP promises without sleeps or browser processes.
function clockFor(f) {
  let now = 0, serial = 0;
  const timers = new Map();
  f.context.setTimeout = (fn, ms = 0) => {
    const id = ++serial; timers.set(id, { fn, at: now + Number(ms) }); return id;
  };
  f.context.clearTimeout = id => timers.delete(id);
  return { timers, async advance(ms) {
    const end = now + ms;
    for (;;) {
      const due = [...timers].filter(([, timer]) => timer.at <= end)
        .sort((a, b) => a[1].at - b[1].at || a[0] - b[0])[0];
      if (!due) break;
      const [id, timer] = due; timers.delete(id); now = timer.at; timer.fn(); await settle();
    }
    now = end; await settle();
  } };
}

async function ready(t) {
  const f = await teamFixture({ members: sampleMembers(3, 0) }), clock = clockFor(f), cleanup = [];
  const member = f.api.member, agent = f.api.agent;
  f.api.member = async (...args) => ({ ...await member(...args), etag: '"member-v1"' });
  f.api.agent = async (...args) => ({ ...await agent(...args), etag: '"lead-v1"' });
  const p = f.createPane({ memberId: f.card.members[0].id });
  t.after(async () => {
    p.dispose();
    for (const finish of cleanup) await finish();
    await settle(); await settle();
    assert.equal(clock.timers.size, 0, 'dispose clears every private timer');
  });
  await settle(); await settle();
  f.state.reportSearch = async (run, ws, query, { history }) => reply(run, ws, query, history);
  f.dispatch(byKey(p, 'team-report-mode'), 'click');
  const history = byKey(p, 'team-report-history'); history.checked = true; f.dispatch(history, 'change');
  const input = byKey(p, 'team-report-query'); input.value = 'needle'; f.dispatch(input, 'input');
  await f.dispatch(byKey(p, 'team-report-query'), 'keydown', { key: 'Enter' });
  await settle(); await settle();
  assert.equal(calls(f, 'teamReportSearch').length, 1, 'only explicit submit searches');
  assert.ok(byKey(p, 'report-hit:old-round'));
  return { ...f, p, clock, cleanup };
}

async function holdLead(f) {
  const pending = deferred();
  f.state.agent = () => pending.promise;
  const loading = f.p.load();
  f.cleanup.push(async () => { pending.resolve(f.detail()); await loading; });
  await settle(); await settle();
  assert.equal(f.p.loading, true); assert.equal(f.p.member.loading, false);
  return async () => {
    f.state.agent = async () => f.detail(); pending.resolve(f.detail());
    await loading; await settle(); await settle();
  };
}

test('F1 query, results and IME survive same-scope member/Lead refresh and 304 without automatic search', { timeout: 5000 }, async t => {
  const f = await ready(t), { p } = f, release = await holdLead(f);
  const search = p.teamReportSearch, data = search.data, row = byKey(p, 'report-hit:old-round');
  const input = byKey(p, 'team-report-query'), member = p.member.data;
  const content = byKey(p, 'member-content'), memberRequests = [], leadRequests = [];
  f.api.member = async (run, id, options) => {
    memberRequests.push({ run, id, options }); return { notModified: true, etag: '"member-v1"' };
  };
  for (let burst = 0; burst < 2; burst++) {
    for (let i = 0; i < 12; i++) p.onAgents(new Set(['lead']));
    await f.clock.advance(500);
  }
  assert.equal(memberRequests.length, 2, 'held Lead permits each debounced member read');
  for (const request of memberRequests) {
    assert.equal(request.id, p.selected); assert.equal(request.run, p.run);
    assert.equal(request.options.conditional.etag, '"member-v1"');
  }
  assert.equal(p.member.error, ''); assert.equal(p.member.data, member);
  assert.equal(byKey(p, 'member-content'), content);
  assert.equal(p.teamReportSearch, search); assert.equal(search.data, data);
  assert.equal(byKey(p, 'report-hit:old-round'), row);
  assert.equal(byKey(p, 'team-report-query'), input); assert.equal(input.value, 'needle');
  assert.equal(byKey(p, 'team-report-history').checked, true);

  input.focus(); f.dispatch(input, 'compositionstart'); input.value = '结论输入中';
  f.dispatch(input, 'input', { isComposing: true });
  p.onAgents(new Set(['lead'])); await f.clock.advance(500);
  f.api.agent = async (run, options) => {
    leadRequests.push({ run, options });
    return { notModified: true, etag: '"lead-v1"', data: options.conditional.data };
  };
  await release();
  assert.equal(leadRequests.length, 1, 'held Lead consumes its events with one conditional catch-up');
  assert.equal(leadRequests[0].options.conditional.etag, '"lead-v1"');
  assert.equal(p.detailError, ''); assert.equal(p.loading, false);
  assert.equal(p.teamSearchComposing, true); assert.equal(byKey(p, 'team-report-query'), input);
  assert.equal(f.context.document.activeElement, input); assert.equal(input.value, '结论输入中');
  assert.equal(search.query, '结论输入中'); assert.equal(search.history, true);
  assert.equal(calls(f, 'teamReportSearch').length, 1);
  f.dispatch(input, 'keydown', { key: 'Enter', isComposing: true, keyCode: 229 });
  f.dispatch(input, 'compositionend'); await settle();
  assert.equal(calls(f, 'teamReportSearch').length, 1, 'composition end never submits');
  await f.dispatch(byKey(p, 'team-report-query'), 'keydown', { key: 'Enter' });
  assert.equal(calls(f, 'teamReportSearch').length, 2);
  assert.equal(calls(f, 'teamReportSearch').at(-1)[4], '结论输入中');
});

test('F1 historical execution stays exact through held Lead, member switches, late member replies and bursts', { timeout: 5000 }, async t => {
  const f = await ready(t), { p } = f, release = await holdLead(f);
  const first = f.card.members[0], other = f.card.members[1], stale = deferred();
  const detailFor = id => memberDetail({ ...first, id, task: { ...first.task, id: id.slice(5), latest: 'new-round' } });
  f.cleanup.push(() => stale.resolve(memberDetail(first)));
  f.state.member = id => id === first.id ? stale.promise : Promise.resolve(detailFor(id));
  p.onAgents(new Set(['lead'])); await f.clock.advance(500);
  const oldSignal = calls(f, 'member').at(-1)[4].signal;
  f.card.members.push({ ...first, id: 'task:new-round', task: { ...first.task, id: 'new-round' } });
  f.dispatch(byKey(p, 'report-hit:old-round').querySelector('button'), 'click'); await settle();
  assert.equal(oldSignal.aborted, true);
  assert.equal(p.selected, 'task:old-round'); assert.equal(p.member.data.task.id, 'old-round');
  stale.resolve(memberDetail(first)); await settle();
  for (let i = 0; i < 12; i++) p.onAgents(new Set(['lead']));
  await f.clock.advance(500);
  assert.equal(p.selected, 'task:old-round'); assert.equal(p.member.data.id, 'task:old-round');
  assert.equal(calls(f, 'member').at(-1)[3], 'task:old-round');

  const late = deferred(); f.cleanup.push(() => late.resolve(detailFor('task:old-round')));
  f.state.member = id => id === 'task:old-round' ? late.promise : Promise.resolve(detailFor(id));
  p.loadMember('task:old-round');
  const historicalSignal = calls(f, 'member').at(-1)[4].signal;
  p.openMember(other.id); await settle();
  assert.equal(historicalSignal.aborted, true);
  late.resolve(detailFor('task:old-round')); await settle();
  assert.equal(p.selected, other.id); assert.equal(p.member.data.id, other.id);
  f.state.member = async id => detailFor(id);
  f.dispatch(byKey(p, 'report-hit:old-round').querySelector('button'), 'click'); await settle();
  await release();
  assert.equal(p.selected, 'task:old-round'); assert.equal(p.member.data.task.id, 'old-round');
  assert.equal(calls(f, 'member').some(c => c[3] === 'task:new-round'), false, 'family latest never replaces the clicked execution');
  assert.equal(calls(f, 'teamReportSearch').length, 1, 'member events never search');
});

for (const scope of ['host', 'workspace', 'run', 'dispose']) {
  test(`F1 scheduled refresh invalidates old rows and late pages on ${scope}`, { timeout: 5000 }, async t => {
    const f = await ready(t), { p } = f, release = await holdLead(f);
    const search = p.teamReportSearch, row = byKey(p, 'report-hit:old-round');
    const open = row.querySelector('button'), file = row.querySelectorAll('button').find(b => b.textContent === '打开文件');
    const capturedContext = f.app.ui.ctx;
    f.app.ui.ctx = 'root:/changed-context'; f.dispatch(file, 'click'); await settle();
    const preview = calls(f, 'previewArtifact').at(-1)[1];
    assert.equal(preview.hostID, 'fixture'); assert.equal(preview.ws, 'fixture-ws');
    assert.equal(preview.ctx, capturedContext, 'a current file button retains the rendered authorization context');
    f.app.ui.ctx = capturedContext;

    const pending = deferred(); let options;
    f.state.reportSearch = (_run, _ws, _query, opts) => { options = opts; return pending.promise; };
    const loading = f.dispatch(byKey(p, 'team-report-results').querySelectorAll('button').find(b => b.textContent === '更多结果'), 'click');
    f.cleanup.push(async () => { pending.resolve(reply('lead', 'fixture-ws', 'needle', true)); await loading; });
    assert.equal(options.signal.aborted, false); assert.ok(search.rows.length, 'a pending page retains clickable rows until scope changes');
    const heldLead = p.detailAbort.signal;
    p.onAgents(new Set(['lead']));
    if (scope === 'host') { f.state.hostID = 'other-host'; f.util.bus.emit('host'); }
    else if (scope === 'workspace') { f.app.wsId = 'other-workspace'; f.util.bus.emit('workspace'); }
    else if (scope === 'run') p.run = 'other-run';
    else p.dispose();
    f.state.agent = async () => ({ ...f.detail(), run: p.run, ws: f.app.wsId });
    await f.clock.advance(500);
    if (scope !== 'run') assert.ok(p.disposed, 'a different workspace or host retires this dialog');
    else {
      const expected = `${f.state.hostID}:${f.app.wsId}\0${p.run}`;
      assert.equal(p.detailScope, expected, 'cross-scope timer takes load(), not the member-only fast path');
      assert.equal(p.member.scope, expected);
    }
    assert.equal(heldLead.aborted, true); assert.equal(options.signal.aborted, true);
    assert.equal(search.closed, true); assert.equal(p.teamReportSearch, null);
    const selected = p.selected, previews = calls(f, 'previewArtifact').length;
    f.dispatch(open, 'click'); f.dispatch(file, 'click');
    assert.equal(p.selected, selected); assert.equal(calls(f, 'previewArtifact').length, previews);
    // Returning to identical IDs must not revive the closed generation.
    f.state.hostID = 'fixture'; f.app.wsId = 'fixture-ws'; p.run = 'lead';
    pending.resolve(reply('lead', 'fixture-ws', 'needle', true)); await loading; await release();
    assert.equal(p.teamReportSearch, null); assert.equal(search.rows.length, 1);
    assert.equal(calls(f, 'teamReportSearch').length, 2, 'scope and event refreshes never issue another search');
  });
}

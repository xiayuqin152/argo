import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, memberDetail, settle, deferred } from '../team-workspace-fixture.mjs';

const flush = async () => { await settle(); await settle(); };
const byKey = (pane, key) => pane.body.querySelector(`[data-key="${key}"]`);
const panel = pane => pane.body.querySelector('.tc-report-comparison');
const reads = fixture => fixture.calls.filter(call => call[0] === 'taskReportComparison');
const pair = (execution, previous) => ({
  current: { execution_id: execution, report: { status: 'partial', summary: execution, changed: [], commits: [],
    verified: [{ cmd: 'synthetic check', ok: false }], assumptions: [], blockers: [] },
  crosscheck: [{ cmd: 'synthetic check', found: 'failed', exit_code: 7 }] },
  previous_id: previous, previous: { execution_id: previous, report: null }, verified: [],
});

test('42×45: pending A survives dual 304, F1 history B cancels A and manually reads exact B/prev', async context => {
  const members = sampleMembers(0, 2).slice(0, 2), first = members[0];
  first.task.prev = 'a-prev'; first.task.round = first.task.rounds = 2;
  const history = { ...first, id: 'task:history-b', name: 'historical B',
    task: { ...first.task, id: 'history-b', prev: 'b-prev', round: 1, latest: first.task.id } };
  members.push(history);
  const fixture = await teamFixture({ members });
  let stored = '[]', writes = 0;
  fixture.context.localStorage = {
    getItem: key => key === 'loom.teamResultOpened' ? stored : null,
    setItem: (key, value) => { assert.equal(key, 'loom.teamResultOpened'); stored = value; writes++; },
    removeItem() { assert.fail('no browsing delete'); },
  };
  const lead = fixture.detail(), records = new Map(members.map(member => [member.id, memberDetail(member)]));
  fixture.state.agent = async () => lead;
  fixture.state.member = async id => records.get(id);
  const originalAgent = fixture.api.agent, originalMember = fixture.api.member;
  const cached = [];
  fixture.api.agent = async (run, options) => options.conditional.data
    ? (cached.push('agent'), { notModified: true, data: options.conditional.data, etag: 'lead' })
    : { ...await originalAgent(run, options), etag: 'lead' };
  fixture.api.member = async (run, id, options) => options.conditional.etag
    ? (cached.push('member'), { notModified: true, etag: id })
    : { ...await originalMember(run, id, options), etag: id };
  const pending = deferred();
  fixture.state.taskReports = async (run, execution) => execution === first.task.id
    ? pending.promise : pair(execution, 'b-prev');
  fixture.state.reportSearch = async (run, workspace, query) => ({ run, workspace, query, history: true,
    total: 1, next: null, coverage: { executions: 2, searched: 2, missingReports: 0, protocolErrors: 0,
      unreadable: 0, truncated: false, errors: [] }, rows: [{ id: 'history-b', family: first.task.taskID,
      name: history.name, round: 1, rounds: 2, latest: first.task.id, state: 'done', outcome: 'reported_done',
      check: 'failed', moreMatches: 0, matches: [{ field: 'summary', snippet: 'historical B' }] }] });
  const pane = fixture.createPane({ memberId: first.id, teamLayout: 'board' });
  context.after(() => pane.dispose()); await flush();
  const entry = panel(pane).querySelector('button');
  entry.focus(); fixture.dispatch(entry, 'click'); await flush();
  assert.equal(reads(fixture).length, 1);
  const comparison = pane.memberReportComparison, content = byKey(pane, 'member-content');
  const region = byKey(pane, 'team-selection'), disclosure = pane.body.querySelector('.team-round-history');
  region.clientHeight = 300; region.scrollHeight = 1000; region.scrollTop = 81; disclosure.open = true;
  const beforeWrites = writes, beforeStored = stored;
  let elements = 0;
  const createElement = fixture.context.document.createElement;
  fixture.context.document.createElement = (...args) => { elements++; return createElement(...args); };
  await pane.load(); await flush();
  assert.deepEqual(cached.sort(), ['agent', 'member']); assert.equal(elements, 0);
  assert.equal(pane.memberReportComparison, comparison); assert.equal(comparison.loading, true);
  assert.equal(comparison.expanded, true); assert.equal(byKey(pane, 'member-content'), content);
  assert.equal(fixture.context.document.activeElement, entry); assert.equal(disclosure.open, true);
  assert.equal(region.scrollTop, 81); assert.equal(writes, beforeWrites); assert.equal(stored, beforeStored);
  fixture.dispatch(byKey(pane, 'team-report-mode'), 'click');
  const historyToggle = byKey(pane, 'team-report-history'); historyToggle.checked = true;
  fixture.dispatch(historyToggle, 'change'); await flush();
  const input = byKey(pane, 'team-report-query'); input.value = 'historical B';
  fixture.dispatch(input, 'input'); fixture.dispatch(input, 'keydown', { key: 'Enter' }); await flush();
  fixture.dispatch(byKey(pane, 'report-hit:history-b').querySelector('button'), 'click'); await flush();
  assert.equal(pane.selected, history.id); assert.equal(pane.member.data.task.id, 'history-b');
  assert.equal(reads(fixture)[0][4].signal.aborted, true); assert.equal(reads(fixture).length, 1);
  pending.resolve(pair(first.task.id, 'a-prev')); await flush();
  assert.equal(pane.memberReportComparison.data, null); assert.equal(pane.memberReportComparison.expanded, false);
  assert.doesNotMatch(panel(pane).textContent, /a-prev/);
  fixture.dispatch(panel(pane).querySelector('button'), 'click'); await flush();
  assert.deepEqual(reads(fixture).map(call => call[3]), [first.task.id, 'history-b']);
  assert.equal(reads(fixture)[1][4].ws, 'fixture-ws');
  assert.match(panel(pane).textContent, /history-b/); assert.match(panel(pane).textContent, /b-prev/);
  assert.match(panel(pane).textContent, /partial/); assert.match(panel(pane).textContent, /退出码 7/);
  assert.doesNotMatch(panel(pane).textContent, /a-prev/);
  assert.equal(writes, beforeWrites); assert.equal(stored, beforeStored);
  await pane.load(); await flush();
  assert.equal(reads(fixture).length, 2); assert.equal(pane.member.data.task.id, 'history-b');
  assert.equal(pane.memberReportComparison.data.current.execution_id, 'history-b');
});

test('comparison timeout remains manual while ordinary agent/member/F1 GETs retry once', async context => {
  globalThis.window ??= { addEventListener() {} };
  globalThis.document ??= { addEventListener() {}, visibilityState: 'visible' };
  globalThis.localStorage ??= { getItem: () => null, setItem() {}, removeItem() {} };
  const { createApi } = await import('../../js/api.js');
  const originalTimeout = globalThis.setTimeout;
  globalThis.setTimeout = (callback, delay, ...args) => originalTimeout(callback, delay === 15000 ? 1 : delay, ...args);
  context.after(() => { globalThis.setTimeout = originalTimeout; });
  const calls = [];
  const api = createApi({ hostID: 'synthetic-timeout-host', fetch(path, init) {
    calls.push({ path, method: init.method });
    return new Promise((resolve, reject) => init.signal.addEventListener('abort', () =>
      reject(new DOMException('synthetic stalled headers', 'AbortError')), { once: true }));
  } });
  for (const [invoke, attempts] of [
    [() => api.taskReportComparison('lead', 'history-b', { ws: 'workspace' }), 1],
    [() => api.agent('lead'), 2], [() => api.member('lead', 'task:history-b'), 2],
    [() => api.teamReportSearch('lead', 'workspace', 'needle'), 2],
  ]) {
    const before = calls.length;
    await assert.rejects(invoke(), error => error.phase === 'headers' && error.attempts === attempts);
    assert.equal(calls.length - before, attempts);
  }
  assert.ok(calls.every(call => call.method === 'GET'));
});

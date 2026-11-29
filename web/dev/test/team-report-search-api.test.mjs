import test from 'node:test';
import assert from 'node:assert/strict';

globalThis.window ??= { addEventListener() {} };
globalThis.document ??= { addEventListener() {}, visibilityState: 'visible' };
globalThis.localStorage ??= { getItem: () => null, setItem() {}, removeItem() {} };
const { createApi } = await import('../../js/api.js');

test('report search uses the bound host GET, encoded scope/query and caller cancellation', async () => {
  const requests = [];
  const api = createApi({ hostID: 'report-host', async fetch(path, init) {
    requests.push({ path, init });
    return new Response(JSON.stringify({ rows: [] }), { headers: { 'Content-Type': 'application/json' } });
  } });
  const controller = new AbortController(), query = '中文 Report/path ?&';
  await api.teamReportSearch('lead/id', 'workspace ?&', query, { signal: controller.signal });
  await api.teamReportSearch('lead/id', 'workspace ?&', query, { history: true, offset: 25 });
  assert.equal(requests.length, 2, 'search makes no list, seen, transcript or file request');
  const first = new URL(requests[0].path, 'http://localhost');
  assert.equal(first.pathname, '/api/agents/lead%2Fid/report-search');
  assert.deepEqual([...first.searchParams], [['ws', 'workspace ?&'], ['q', query]]);
  const second = new URL(requests[1].path, 'http://localhost');
  assert.equal(second.searchParams.get('history'), '1'); assert.equal(second.searchParams.get('offset'), '25');
  assert.ok(requests.every(r => r.init.method === 'GET'));
  controller.abort(); assert.equal(requests[0].init.signal.aborted, true);
});

test('search and exact report comparison keep separate GET paths and cancellation signals', async () => {
  const requests = [];
  const api = createApi({ hostID: 'shared-report-host', async fetch(path, init) {
    requests.push({ path, init });
    return new Response('{}', { headers: { 'Content-Type': 'application/json' } });
  } });
  const search = new AbortController(), compare = new AbortController();
  await api.teamReportSearch('lead/id', 'workspace ?&', 'needle', { signal: search.signal });
  await api.taskReportComparison('lead/id', 'exact/id', { ws: 'workspace ?&', signal: compare.signal });
  assert.equal(requests.length, 2);
  const comparison = new URL(requests[1].path, 'http://localhost');
  assert.equal(comparison.pathname, '/api/agents/lead%2Fid/task-reports/exact%2Fid/previous');
  assert.deepEqual([...comparison.searchParams], [['ws', 'workspace ?&']]);
  assert.ok(requests.every(r => r.init.method === 'GET'));
  search.abort();
  assert.equal(requests[0].init.signal.aborted, true);
  assert.equal(requests[1].init.signal.aborted, false);
  compare.abort(); assert.equal(requests[1].init.signal.aborted, true);
});

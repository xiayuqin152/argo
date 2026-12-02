// Production pane/renderers with private inert DOM and in-memory host/storage.
import test from 'node:test';
import assert from 'node:assert/strict';
import vm from 'node:vm';
import { teamFixture, sampleMembers, memberDetail, settle, deferred } from '../team-workspace-fixture.mjs';

const flush = async () => { await settle(); await settle(); };
const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
function storage(f, initial = []) {
  let value = JSON.stringify(initial), writes = 0;
  f.context.localStorage = {
    getItem: key => key === 'loom.teamResultOpened' ? value : null,
    setItem: (key, text) => { assert.equal(key, 'loom.teamResultOpened'); value = text; writes++; },
    removeItem() { assert.fail('browsing must not delete storage'); },
  };
  return { seed: data => { value = JSON.stringify(data); }, writes: () => writes, records: () => JSON.parse(value) };
}
function elements(f) {
  let total = 0;
  for (const method of ['createElement', 'createElementNS']) {
    const original = f.context.document[method];
    f.context.document[method] = (...args) => { total++; return original(...args); };
  }
  return () => total;
}

test('unchanged Lead/member 304 refresh creates no elements and preserves disclosure/focus', async t => {
  const members = sampleMembers(2, 0).slice(0, 2), latest = members[0];
  latest.task = { ...latest.task, taskID: 'first', round: 2, rounds: 2 };
  members.push({ ...latest, id: 'task:first', task: { ...latest.task, id: 'first', round: 1, state: 'done', outcome: 'reported_done' } });
  const f = await teamFixture({ members }), saved = storage(f), p = f.createPane({ teamLayout: 'board' });
  t.after(() => p.dispose()); await flush();
  const disclosure = p.body.querySelector('.team-round-history'), content = byKey(p, 'member-content');
  const search = byKey(p, 'team-search'), record = p.member.data, selected = p.selected;
  disclosure.open = true; search.focus();
  const reads = [];
  f.api.agent = async (_run, options) => { reads.push('lead'); return { notModified: true, etag: 'lead', data: options.conditional.data }; };
  f.api.member = async () => { reads.push('member'); return { notModified: true, etag: 'member' }; };
  const nodes = elements(f);
  await p.load(); await flush();
  assert.deepEqual(reads.sort(), ['lead', 'member']);
  assert.equal(nodes(), 0, 'a validated unchanged read must not construct a candidate workspace');
  assert.equal(p.member.data, record); assert.equal(p.selected, selected);
  assert.equal(byKey(p, 'member-content'), content);
  assert.equal(p.body.querySelector('.team-round-history'), disclosure); assert.equal(disclosure.open, true);
  assert.equal(f.context.document.activeElement, search); assert.equal(saved.writes(), 0);

  f.api.member = async () => ({ notModified: false, etag: 'member-new', data: { ...record, assigned: 'new 200 assignment' } });
  await p.loadMember(selected);
  assert.match(p.body.textContent, /new 200 assignment/);
  assert.notEqual(byKey(p, 'member-content'), content);
  assert.equal(p.body.querySelector('.team-round-history').open, true);
  assert.equal(f.context.document.activeElement, search);
});

test('unchanged Lead 304 refreshes the independently changing preview catalog', async t => {
  const f = await teamFixture({ members: sampleMembers(20, 0) });
  let catalog = [{ path: 'initial-preview.md' }];
  f.state.artifacts = async () => catalog;
  const p = f.createPane({ teamLayout: 'board' });
  t.after(() => p.dispose());
  await flush();
  const reads = () => f.calls.filter(call => call[0] === 'artifacts').length;
  assert.equal(reads(), 1, 'the initial Lead 200 starts one artifact read');
  f.api.agent = async (_run, options) => ({ notModified: true, etag: 'lead', data: options.conditional.data });
  for (let i = 0; i < 3; i++) {
    catalog = [{ path: `preview-${i}.md` }];
    await p.load(); await flush();
    assert.equal(p.detail.artifacts[0].path, `preview-${i}.md`);
  }
  assert.equal(reads(), 4, 'three unchanged Lead 304s retain independent catalog refreshes');
  f.api.agent = async () => ({ notModified: false, etag: 'lead-new', data: f.detail() });
  catalog = [{ path: 'new-200-preview.md' }];
  await p.load(); await flush();
  assert.equal(reads(), 5, 'a changed Lead 200 still refreshes artifacts');
  assert.equal(p.detail.artifacts[0].path, 'new-200-preview.md');
});

test('same-scope Lead 304 and 200 share an in-flight artifact read that still commits', async t => {
  const f = await teamFixture({ members: sampleMembers(20, 0) });
  const pending = deferred(), reads = [];
  f.api.artifacts = async (ws, run, options) => { reads.push(options.signal); return pending.promise; };
  const p = f.createPane({ teamLayout: 'board' });
  t.after(() => p.dispose());
  await flush();
  assert.equal(reads.length, 1);
  f.api.agent = async (_run, options) => ({ notModified: true, etag: 'lead', data: options.conditional.data });
  await p.load(); await flush();
  assert.equal(reads.length, 1, 'the 304 leaves the same in-flight request');
  assert.equal(reads[0].aborted, false);
  f.api.agent = async () => ({ notModified: false, etag: 'lead-new', data: f.detail() });
  await p.load(); await flush();
  assert.equal(reads.length, 1, 'a new Lead body has the same artifact scope');
  assert.equal(reads[0].aborted, false);
  pending.resolve([{ path: 'arrived-preview.md' }]);
  await flush();
  assert.equal(reads.length, 1);
  assert.equal(p.detail.artifacts[0].path, 'arrived-preview.md');
  assert.equal(p.artifactsAbort, null, 'only the completing request retires its identity');
});

test('304 cannot suppress error recovery or a member response whose commit was deferred', async t => {
  let defer = false;
  const f = await teamFixture({ members: sampleMembers(2, 0).slice(0, 2), deferPaneRender: () => defer });
  storage(f); const p = f.createPane({ teamLayout: 'board' }); t.after(() => p.dispose()); await flush();
  const id = p.selected, previous = p.member.data;
  f.api.member = async () => { throw new Error('member-refresh-unavailable'); };
  await p.loadMember(id);
  assert.match(p.body.textContent, /member-refresh-unavailable/);
  f.api.member = async () => ({ notModified: false, etag: 'restored', data: { ...previous, assigned: 'recovered assignment' } });
  await p.loadMember(id);
  assert.doesNotMatch(p.body.textContent, /member-refresh-unavailable/);
  assert.match(p.body.textContent, /recovered assignment/);

  defer = true;
  const pending = { ...p.member.data, assigned: 'deferred assignment' };
  f.api.member = async () => ({ notModified: false, etag: 'pending', data: pending });
  await p.loadMember(id);
  assert.doesNotMatch(p.body.textContent, /deferred assignment/);
  defer = false;
  f.api.member = async () => ({ notModified: true, etag: 'pending' });
  await p.loadMember(id);
  assert.match(p.body.textContent, /deferred assignment/, '304 must still commit the previously deferred 200');

  p.detail.artifactsError = 'artifact-list-unavailable';
  f.api.agent = async (_run, options) => ({ notModified: true, etag: 'lead', data: options.conditional.data });
  let rendered = 0; const render = p.renderSummary.bind(p);
  p.renderSummary = () => { rendered++; return render(); };
  await p.load(); await flush();
  assert.equal(p.detail.artifactsError, ''); assert.ok(rendered > 0, 'clearing an artifact error is a visible change');
});

test('unopened index preserves all five identity fields, end versions and invalid-storage behavior', async t => {
  const member = sampleMembers(0, 1)[0], f = await teamFixture({ members: [member] }), saved = storage(f);
  const p = f.createPane({ teamLayout: 'board' }); t.after(() => p.dispose()); await flush();
  p.teamStateFilter = 'unopened';
  const tuple = ['fixture', 'fixture-ws', 'lead', member.task.id, member.ended];
  for (let field = 0; field < tuple.length; field++) {
    const other = [...tuple]; other[field] = field === 4 ? '2026-11-15T01:00:00Z' : tuple[field] + ':other';
    saved.seed([other]); p.renderSummary();
    assert.ok(byKey(p, 'member:' + member.id), `field ${field} identifies a different result`);
  }
  saved.seed([tuple]); p.renderSummary();
  assert.equal(byKey(p, 'member:' + member.id), null);
  assert.equal(saved.writes(), 0, 'filtering remains read-only');
  saved.seed([['fixture', 'fixture-ws', 'lead', member.task.id, 'invalid-ended']]); p.renderSummary();
  assert.ok(byKey(p, 'member:' + member.id), 'unreadable browsing records leave results visible');
  assert.equal(saved.writes(), 0);
  assert.equal(f.calls.filter(call => call[0] === 'toast').length, 1);
});

test('passive reads do not consume unopened results and explicit open still records one tuple', async t => {
  const member = sampleMembers(0, 1)[0], f = await teamFixture({ members: [member] }), saved = storage(f);
  f.card.unread = true;
  f.state.member = async () => memberDetail(member);
  const p = f.createPane({ teamLayout: 'board' }); t.after(() => p.dispose()); await flush();
  p.teamStateFilter = 'unopened'; p.renderSummary();
  await p.loadMember(member.id);
  assert.equal(saved.writes(), 0); assert.ok(byKey(p, 'member:' + member.id));
  p.openMember(member.id); await flush();
  assert.equal(saved.writes(), 1);
  assert.deepEqual(saved.records(), [['fixture', 'fixture-ws', 'lead', member.task.id, member.ended]]);
  assert.equal(f.card.unread, true);
  assert.match(byKey(p, 'team-match-count').textContent, /匹配 0 个任务/);
});

for (const layout of ['board', 'list']) test(`report search skips discarded ${layout} rows while retaining selection and reading`, async testContext => {
  const fixture = await teamFixture({ members: sampleMembers(20, 480) });
  const pane = fixture.createPane({ teamLayout: layout });
  testContext.after(() => pane.dispose()); await flush();
  fixture.dispatch(byKey(pane, 'team-report-mode'), 'click');
  const input = byKey(pane, 'team-report-query'), content = byKey(pane, 'member-content');
  const outline = byKey(pane, 'team-outline'), selection = byKey(pane, 'team-selection');
  outline.scrollTop = 87; selection.scrollTop = 146; input.focus();
  const selected = pane.selected, search = pane.teamReportSearch, requests = fixture.calls.length;
  const nodes = elements(fixture);
  pane.renderSummary();
  assert.ok(nodes() < 200, `search refresh must not build hundreds of discarded rows: ${nodes()}`);
  assert.equal(byKey(pane, 'team-report-query'), input);
  assert.equal(fixture.context.document.activeElement, input);
  assert.equal(pane.teamReportSearch, search); assert.equal(pane.selected, selected);
  assert.equal(byKey(pane, 'member-content'), content);
  assert.equal(byKey(pane, 'team-outline'), outline); assert.equal(outline.scrollTop, 87);
  assert.equal(byKey(pane, 'team-selection'), selection); assert.equal(selection.scrollTop, 146);
  assert.equal(outline.getAttribute('role'), 'region');
  assert.equal(outline.getAttribute('aria-label'), '汇报与文件搜索');
  assert.equal(fixture.calls.length, requests);
  fixture.dispatch(byKey(pane, 'team-report-mode'), 'click');
  assert.equal(pane.teamLayout, layout);
  assert.ok(byKey(pane, 'member:' + selected));
  assert.equal(outline.dataset.layout, layout);
  assert.equal(outline.getAttribute('role'), layout === 'board' ? 'region' : 'tree');
});

test('304 summary event on visible leader pane builds no candidate DOM and clock shares one Date.now() per tick', async t => {
  const members = sampleMembers(2, 0).slice(0, 2);
  members[0].status = 'active';
  members[0].started = new Date(Date.now() - 5000).toISOString();
  const f = await teamFixture({ members });
  const intervals = new Map();
  let nextInterval = 1;
  f.context.setInterval = (fn, ms) => { const id = nextInterval++; intervals.set(id, { fn, ms }); return id; };
  f.context.clearInterval = (id) => { intervals.delete(id); };

  const p = f.createPane({ teamLayout: 'board' });
  t.after(() => p.dispose());
  await flush();
  assert.equal(intervals.size, 1, 'visible agent-session pane starts clock');

  const nodes = elements(f);
  p.onAgents(new Set([p.run]), { summaryChanged: false });
  assert.equal(nodes(), 0, '304 with unchanged summary creates zero DOM nodes');
  assert.ok(p.reloadTimer, '304 for this run still schedules detail reload');

  clearTimeout(p.reloadTimer);
  p.reloadTimer = null;
  p.onAgents(new Set(['unrelated-run']), { summaryChanged: false });
  assert.equal(nodes(), 0, 'irrelevant 304 creates zero DOM nodes');
  assert.equal(p.reloadTimer, null, 'irrelevant 304 schedules no reload');

  // Append two [data-since] nodes to verify single-Date.now() per tick and cleanup on dispose.
  let nowCalls = 0;
  let fakeNow = 1700000000000;
  const origNow = vm.runInContext('Date.now', f.context);
  vm.runInContext('Date', f.context).now = () => { nowCalls++; return fakeNow += 1000; };
  t.after(() => { vm.runInContext('Date', f.context).now = origNow; });
  const ticked = [];
  for (let i = 0; i < 2; i++) {
    const fakeSince = f.context.document.createElement('span');
    fakeSince.dataset.since = new Date().toISOString();
    fakeSince._tick = (now) => ticked.push(now);
    p.body.append(fakeSince);
  }
  [...intervals.values()][0].fn();
  assert.equal(nowCalls, 1, 'clock computes Date.now() once per tick');
  assert.equal(ticked.length, 2);
  assert.equal(ticked[0], ticked[1], 'one Date.now() shared across all [data-since] nodes in a tick');
  p.dispose();
  assert.equal(intervals.size, 0, 'clock interval stops once last visible pane disposes');
});

test('r10-web-team-06: unchanged 200ms renderSummary ticks keep .team-selection sibling DOM nodes intact with zero removals and zero reflows', async t => {
  const members = sampleMembers(2, 0).slice(0, 2), latest = members[0];
  latest.task = { ...latest.task, taskID: 'first', round: 2, rounds: 2 };
  members.push({ ...latest, id: 'task:first', task: { ...latest.task, id: 'first', round: 1, state: 'done', outcome: 'reported_done' } });
  const f = await teamFixture({ members });
  const saved = storage(f);
  const p = f.createPane({ teamLayout: 'board' });
  t.after(() => p.dispose());
  await flush();

  const selection = byKey(p, 'team-selection');
  const heading = selection.querySelector('.team-detail-heading');
  const askSection = selection.querySelector('.team-detail-section');
  const roundHistory = selection.querySelector('.team-round-history');
  const content = byKey(p, 'member-content');
  assert.ok(heading && askSection && roundHistory && content);
  roundHistory.open = true;

  // Instrument selection mutations and getBoundingClientRect calls.
  let selectionMutations = 0, rectCalls = 0;
  const origInsert = selection.insertBefore.bind(selection);
  selection.insertBefore = (...args) => { selectionMutations++; return origInsert(...args); };
  const origGetRect = selection.getBoundingClientRect.bind(selection);
  selection.getBoundingClientRect = (...args) => { rectCalls++; return origGetRect(...args); };
  const origRemove = heading.remove.bind(heading);
  let headingRemovals = 0;
  heading.remove = (...args) => { headingRemovals++; return origRemove(...args); };

  // Repeated unchanged 200ms summary ticks must NOT remove/re-insert .team-selection siblings or force scroll reflows.
  for (let i = 0; i < 5; i++) p.renderSummary();
  assert.equal(selectionMutations, 0, 'no .team-selection child insertions on unchanged summary ticks');
  assert.equal(headingRemovals, 0, 'no .team-detail-heading removals on unchanged summary ticks');
  assert.equal(rectCalls, 0, 'skips teamReadingPosition/restoreTeamReading getBoundingClientRect when .team-selection did not mutate');
  assert.equal(selection.querySelector('.team-detail-heading'), heading);
  assert.equal(selection.querySelector('.team-detail-section'), askSection);
  assert.equal(selection.querySelector('.team-round-history'), roundHistory);
  assert.equal(roundHistory.open, true);
  assert.equal(byKey(p, 'member-content'), content);

  // Under filter='unopened', cached openedResults avoids re-parsing localStorage across unchanged ticks.
  p.teamStateFilter = 'unopened';
  saved.seed([['fixture', 'fixture-ws', 'lead', 'other-task', '2026-11-15T01:00:00Z']]);
  p.renderSummary();
  let parseCount = 0;
  const origParse = vm.runInContext('JSON.parse', f.context);
  vm.runInContext('JSON', f.context).parse = (...args) => { parseCount++; return origParse(...args); };
  t.after(() => { vm.runInContext('JSON', f.context).parse = origParse; });
  p.renderSummary();
  p.renderSummary();
  assert.equal(parseCount, 0, 'openedResults cache avoids JSON.parse across unchanged unopened ticks');
});

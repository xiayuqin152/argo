import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { SourceTextModule, SyntheticModule } from 'node:vm';
import * as ime from '../../js/ime.js';
import * as focus from '../../js/focus.js';
import { teamFixture, sampleMembers, memberDetail, deferred, settle } from '../team-workspace-fixture.mjs';

const flush = async () => { await settle(); await settle(); };
const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const searchReads = f => f.calls.filter(call => call[0] === 'teamReportSearch').length;

async function ready(t) {
  const members = sampleMembers(0, 2).slice(0, 2), first = members[0];
  first.name = 'needle current worker'; first.task.round = first.task.rounds = 2;
  members.push({ ...first, id: 'task:old-round', name: 'needle historical worker',
    task: { ...first.task, id: 'old-round', round: 1 } });
  const f = await teamFixture({ members });
  let value = '[]', writes = 0;
  f.context.localStorage = {
    getItem: key => key === 'loom.teamResultOpened' ? value : null,
    setItem: (key, text) => { assert.equal(key, 'loom.teamResultOpened'); value = text; writes++; },
    removeItem() { assert.fail('browsing must not delete storage'); },
  };
  const records = new Map(members.map(member => [member.id, memberDetail(member)]));
  const lead = f.detail();
  f.state.agent = async () => lead;
  f.state.member = async id => records.get(id);
  const agent = f.api.agent, member = f.api.member;
  f.api.agent = async (run, options) => options.conditional.data
    ? { notModified: true, data: options.conditional.data, etag: 'lead' }
    : { ...await agent(run, options), etag: 'lead' };
  f.api.member = async (run, id, options) => options.conditional.etag
    ? { notModified: true, etag: 'member:' + id }
    : { ...await member(run, id, options), etag: 'member:' + id };
  f.state.reportSearch = async (run, workspace, query, { history }) => ({
    run, workspace, query, history, total: 2, next: null,
    coverage: { executions: 3, searched: 3, missingReports: 0, protocolErrors: 0, unreadable: 0, truncated: false, errors: [] },
    rows: [first, members[2]].map(record => ({ id: record.task.id, family: record.task.taskID,
      name: record.name, round: record.task.round, rounds: 2, latest: first.task.id,
      state: 'done', outcome: 'reported_done', check: 'passed', moreMatches: 0,
      matches: [{ field: 'summary', snippet: 'needle report' }] })),
  });
  f.card.unread = true;
  const p = f.createPane({ memberId: first.id, teamLayout: 'board' });
  t.after(() => p.dispose()); await flush();
  f.dispatch(byKey(p, 'team-report-mode'), 'click');
  const submit = async query => {
    const input = byKey(p, 'team-report-query'); input.value = query;
    f.dispatch(input, 'input'); f.dispatch(byKey(p, 'team-report-query'), 'keydown', { key: 'Enter' });
    await flush();
  };
  await submit('needle');
  return { ...f, p, first, records, submit, writes: () => writes, opened: () => JSON.parse(value) };
}

async function detailFindFor(f) {
  // The existing inert pane fixture stubs this module. Load its production
  // implementation in the same VM, adding only the DOM primitives it uses.
  f.context.MutationObserver = class {
    observe() {} disconnect() {} takeRecords() { return []; }
  };
  f.context.Highlight = class extends Set { constructor(...ranges) { super(ranges); } };
  f.context.CSS.highlights = new Map();
  f.context.document.createRange = () => ({
    setStart(node, offset) { this.startContainer = node; this.startOffset = offset; },
    setEnd(node, offset) { this.endContainer = node; this.endOffset = offset; },
    getBoundingClientRect() { return { top: 180 }; },
  });
  f.Element.prototype.getBoundingClientRect = () => ({ top: 0, left: 0, right: 800, bottom: 300, width: 800, height: 300 });
  const imports = {
    './util.js': f.util, './state.js': { app: f.app }, './ime.js': ime, './focus.js': focus,
    './host-client.js': { activeHostID: () => f.state.hostID, workspaceKey: (host, ws) => host + ':' + ws },
  };
  const module = new SourceTextModule(await readFile(new URL('../../js/team-detail-find.js', import.meta.url), 'utf8'), { context: f.context });
  f.context.__vmModules?.push(module);
  await module.link(dep => {
    const values = imports[dep]; assert.ok(values, 'declared production dependency');
    const mod = new SyntheticModule(Object.keys(values), function () {
      for (const [key, value] of Object.entries(values)) this.setExport(key, value);
    }, { context: f.context });
    f.context.__vmModules?.push(mod);
    return mod;
  });
  await module.evaluate();
  return module.namespace;
}

test('F1 search and real detail highlights survive zero-element RB1 304s without browsing writes', async t => {
  const f = await ready(t), { p } = f, find = await detailFindFor(f);
  const region = byKey(p, 'team-selection'), disclosure = p.body.querySelector('.team-round-history');
  region.clientHeight = 300; region.scrollHeight = 1000; region.scrollTop = 81;
  disclosure.open = true; region.focus();
  assert.equal(find.openTeamDetailFind(p), true);
  const detail = p.detailFind; detail.input.value = 'needle'; f.dispatch(detail.input, 'input');
  assert.ok(detail.hits.length > 0, 'production Range matching finds committed text');
  assert.equal(detail.step(1), true);
  const top = region.scrollTop, ranges = [...detail.hits];
  const highlights = f.context.CSS.highlights.get('team-detail-hit');
  const active = f.context.CSS.highlights.get('team-detail-active');
  const input = byKey(p, 'team-report-query'), row = byKey(p, 'report-hit:old-round');
  const content = byKey(p, 'member-content'), data = p.member.data;
  let elements = 0;
  for (const method of ['createElement', 'createElementNS']) {
    const create = f.context.document[method];
    f.context.document[method] = (...args) => { elements++; return create(...args); };
  }
  await p.load(); await flush();
  assert.equal(elements, 0, 'F1 results and open detail find do not defeat unchanged-304 skipping');
  assert.equal(p.member.data, data); assert.equal(byKey(p, 'member-content'), content);
  assert.equal(byKey(p, 'team-report-query'), input); assert.equal(input.value, 'needle');
  assert.equal(byKey(p, 'report-hit:old-round'), row); assert.equal(searchReads(f), 1);
  assert.equal(p.detailFind, detail); assert.equal(detail.closed, false);
  assert.deepEqual([...detail.hits], ranges);
  assert.equal(f.context.CSS.highlights.get('team-detail-hit'), highlights);
  assert.equal(f.context.CSS.highlights.get('team-detail-active'), active);
  assert.equal(f.context.document.activeElement, detail.input);
  assert.equal(region.scrollTop, top); assert.equal(disclosure.open, true);
  assert.equal(f.writes(), 0); assert.equal(f.card.unread, true);
  t.diagnostic(JSON.stringify({ createdElements: elements, retainedHighlightRanges: ranges.length,
    reportSearchReads: searchReads(f), browsingWrites: f.writes() }));
});

test('F1 query, errors, exact navigation and host changes commit independently of RB cached data', async t => {
  const f = await ready(t), { p, first } = f;
  const initial = p.member.data, stale = byKey(p, 'report-hit:old-round').querySelector('button');
  const conditionalMember = f.api.member, pending = deferred();
  f.api.member = () => pending.promise;
  const refreshing = p.loadMember(first.id);
  const input = byKey(p, 'team-report-query'); input.value = 'changed'; f.dispatch(input, 'input');
  assert.equal(byKey(p, 'report-hit:old-round'), null, 'a query edit immediately clears old UI');
  f.dispatch(stale, 'click'); assert.equal(p.selected, first.id);
  pending.resolve({ notModified: true, etag: 'member:' + first.id }); await refreshing;
  f.api.member = conditionalMember;
  assert.equal(p.member.data, initial); assert.equal(byKey(p, 'team-report-query').value, 'changed');
  assert.equal(byKey(p, 'report-hit:old-round'), null); assert.equal(f.writes(), 0);

  const reportSearch = f.state.reportSearch;
  f.state.reportSearch = async () => { throw new Error('report-search-unavailable'); };
  await f.submit('failed'); assert.match(byKey(p, 'team-report-status').textContent, /report-search-unavailable/);
  await p.load(); await flush();
  assert.equal(p.member.data, initial); assert.match(byKey(p, 'team-report-status').textContent, /report-search-unavailable/);
  assert.equal(searchReads(f), 2, '304s neither repeat nor clear an explicit search failure');
  f.state.reportSearch = reportSearch; await f.submit('recovered');
  assert.doesNotMatch(byKey(p, 'team-report-status').textContent, /report-search-unavailable/);

  f.dispatch(byKey(p, 'report-hit:old-round').querySelector('button'), 'click'); await flush();
  assert.equal(p.selected, 'task:old-round'); assert.equal(p.member.data.task.id, 'old-round');
  assert.equal(f.calls.filter(call => call[0] === 'member').at(-1)[3], 'task:old-round');
  assert.equal(f.writes(), 0, 'opening history cannot consume the latest result');
  f.dispatch(byKey(p, 'report-hit:' + first.task.id).querySelector('button'), 'click'); await flush();
  assert.equal(p.member.data, initial, 'the same stored data object still commits an explicit selection');
  assert.equal(p.selected, first.id); assert.equal(f.writes(), 1);
  assert.deepEqual(f.opened(), [['fixture', 'fixture-ws', 'lead', first.task.id, first.ended]]);
  await p.load(); await flush(); assert.equal(f.writes(), 1);
  p.teamStateFilter = 'unopened'; f.dispatch(byKey(p, 'team-report-mode'), 'click');
  assert.equal(byKey(p, 'member:' + first.id), null, 'the indexed same-scope opened result is filtered');
  assert.ok(byKey(p, 'member:' + f.card.members[1].id));

  f.dispatch(byKey(p, 'team-report-mode'), 'click'); await f.submit('scope');
  const search = p.teamReportSearch, oldButton = byKey(p, 'report-hit:old-round').querySelector('button');
  f.state.hostID = 'other-host'; f.util.bus.emit('host'); await p.load(); await flush();
  assert.equal(search.closed, true); assert.equal(p.teamReportSearch, null);
  assert.ok(byKey(p, 'team-search')); assert.equal(byKey(p, 'team-report-results'), null);
  assert.equal(p.member.data, initial, 'the synthetic server returns the identical object in the new host');
  assert.equal(byKey(p, 'member-content')._member.scope, 'other-host:fixture-ws\0lead');
  assert.ok(byKey(p, 'member:' + first.id), 'a tuple from the previous host cannot filter this host');
  const reads = f.calls.filter(call => call[0] === 'member').length;
  f.dispatch(oldButton, 'click'); await flush();
  assert.equal(p.selected, first.id); assert.equal(f.calls.filter(call => call[0] === 'member').length, reads);
  assert.equal(f.writes(), 1); assert.equal(f.card.unread, true);
  t.diagnostic(JSON.stringify({ reportSearchReads: searchReads(f), browsingWrites: f.writes(),
    historicalExecution: 'old-round', committedScope: byKey(p, 'member-content')._member.scope }));
});

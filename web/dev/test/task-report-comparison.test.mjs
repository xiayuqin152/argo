import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { teamFixture, sampleMembers, memberDetail, settle, deferred } from '../team-workspace-fixture.mjs';

const report = (a) => ({ status: 'partial', summary: 'same <original> summary', changed: [], commits: [], assumptions: [], blockers: [],
  verified: [{ cmd: 'A', ok: a }, { cmd: 'B', ok: !a }] });
function pair() {
  return {
    current: { execution_id: 'fixture-0', task_id: 'family', report: report(true), crosscheck: [{ cmd: 'A', found: 'ok' }, { cmd: 'B', found: 'failed', exit_code: 7 }] },
    previous_id: 'previous', previous: { execution_id: 'previous', task_id: 'family', report: report(false), crosscheck: [{ cmd: 'A', found: 'failed', exit_code: 9 }, { cmd: 'B', found: 'ok' }] },
    verified: [{ previous_index: 0, current_index: 0 }, { previous_index: 1, current_index: 1 }],
  };
}
const panel = (p) => p.body.querySelector('.tc-report-comparison');
const button = (p) => panel(p).querySelector('button');
const reads = (f) => f.calls.filter(c => c[0] === 'taskReportComparison');
async function ready(t, data = pair()) {
  const members = sampleMembers(2, 0).slice(0, 2);
  members[0].task.prev = 'previous';
  const f = await teamFixture({ members });
  f.state.taskReports = async () => data;
  const p = f.createPane({ memberId: members[0].id });
  t.after(() => p.dispose());
  await settle(); await settle();
  return { ...f, p, members };
}
async function expand(f) { await f.dispatch(button(f.p), 'click'); await settle(); }

test('production member button reads the exact pair only on demand and exposes swapped claims/crosschecks', async t => {
  const f = await ready(t), p = f.p, entry = button(p);
  assert.equal(reads(f).length, 0);
  assert.equal(entry.tagName, 'button'); assert.equal(entry.getAttribute('type'), 'button');
  assert.equal(entry.getAttribute('aria-expanded'), 'false'); assert.ok(entry.getAttribute('aria-controls'));
  entry.focus(); await expand(f);
  assert.equal(f.context.document.activeElement, button(p), 'expanding retains the native keyboard entry');
  assert.equal(button(p).getAttribute('aria-expanded'), 'true');
  assert.deepEqual(reads(f)[0].slice(1, 4), ['fixture', 'lead', 'fixture-0']);
  assert.equal(reads(f)[0][4].ws, 'fixture-ws');
  const rows = panel(p).querySelectorAll('.tc-report-pair');
  assert.equal(rows.length, 2);
  for (const [i, ok, previousOK] of [[0, true, false], [1, false, true]]) {
    const cells = rows[i].querySelectorAll('.tc-report-step');
    assert.match(cells[0].textContent, new RegExp(`上一轮 verified\\[${i}\\].*对齐对方 verified\\[${i}\\]`));
    assert.ok(cells[0].textContent.includes(`(${previousOK})`));
    assert.ok(cells[1].textContent.includes(`(${ok})`));
  }
  assert.match(rows[0].textContent, /过程里找到 · 失败（退出码 9）/);
  assert.match(rows[1].textContent, /过程里找到 · 失败（退出码 7）/);
  assert.equal(panel(p).querySelectorAll('.tc-report-side').filter(el => el.textContent.includes('worker 自报 status：partial')).length, 2);
  assert.match(panel(p).textContent, /prev 仅表示续接，验收范围需看双方摘要/);
  assert.match(panel(p).textContent, /same <original> summary/);
  assert.match(panel(p).textContent, /未列出不表示已解决、通过或失败/);
  assert.equal(panel(p).querySelectorAll('original').length, 0, 'summary remains text');
  f.members[0].task.latest = 'new-latest';
  await p.loadMember(p.selected); await p.load(); await settle();
  assert.equal(reads(f).length, 1, 'member and Lead refresh never read reports again');
  assert.match(panel(p).textContent, /recorded prev：previous/);
  assert.doesNotMatch(panel(p).textContent, /new-latest/);
});

test('duplicate commands keep every original index and crosscheck; changed text and absent items remain separate', async t => {
  const data = pair();
  data.previous.report.changed = ['old-only.go']; data.previous.report.blockers = ['previous blocker'];
  data.previous.report.verified = [{ cmd: 'repeat', ok: false }, { cmd: 'repeat', ok: true }, { cmd: 'echo old', ok: true }, { cmd: 'old only', ok: false }];
  data.current.report.verified = [{ cmd: 'repeat', ok: true }, { cmd: 'repeat', ok: false }, { cmd: 'echo  old', ok: true }];
  data.previous.crosscheck = [{ cmd: 'repeat', found: 'failed', exit_code: 13 }, { cmd: 'repeat', found: 'ok' }];
  data.current.crosscheck = [{ cmd: 'repeat', found: 'ok' }, { cmd: 'repeat', found: 'missing' }];
  data.verified = [{ previous_index: 0, current_index: 0 }, { previous_index: 1, current_index: 1 },
    { previous_index: null, current_index: 2 }, { previous_index: 2, current_index: null }, { previous_index: 3, current_index: null }];
  const f = await ready(t, data); await expand(f);
  const rows = panel(f.p).querySelectorAll('.tc-report-pair');
  assert.equal(rows.length, 5);
  assert.match(rows[0].textContent, /退出码 13/); assert.match(rows[1].textContent, /过程里没有这条命令/);
  assert.match(rows[1].textContent, /verified\[1\].*对齐对方 verified\[1\]/);
  assert.match(rows[2].textContent, /上一轮：未列出/); assert.ok(rows[2].textContent.includes('echo  old'));
  assert.match(rows[3].textContent, /本轮：未列出/); assert.ok(rows[3].textContent.includes('echo old'));
  assert.match(rows[4].textContent, /本轮：未列出/); assert.match(rows[4].textContent, /old only/);
  const sides = panel(f.p).querySelectorAll('.tc-report-side');
  assert.match(sides[0].textContent, /old-only.go/); assert.match(sides[0].textContent, /previous blocker/);
  assert.doesNotMatch(sides[1].textContent, /old-only.go|previous blocker|已解决/);
});

test('missing report and unavailable prev are explicit unknowns rather than empty differences', async t => {
  for (const missing of ['current', 'previous', 'no_previous', 'unreadable', 'family_mismatch', 'run_mismatch', 'workspace_mismatch', 'id_mismatch']) {
    const data = pair(); data.verified = null;
    if (missing === 'current' || missing === 'previous') data[missing].report = null;
    else { data.previous = null; data.unavailable = { code: missing, message: '具体原因 ' + missing }; }
    const f = await ready(t, data); await expand(f);
    assert.match(panel(f.p).textContent, /未知/);
    assert.doesNotMatch(panel(f.p).textContent, /双方均未列出验收命令|对方未列出/);
    if (data.unavailable) assert.ok(panel(f.p).textContent.includes(missing));
    f.p.dispose();
  }
});

for (const change of ['host', 'workspace', 'run', 'member', 'collapse', 'dispose']) test(`${change} cancels the request and a late reply cannot render or restart it`, async t => {
  const f = await ready(t), pending = deferred();
  f.state.taskReports = () => pending.promise;
  await expand(f);
  const signal = reads(f)[0][4].signal;
  assert.equal(signal.aborted, false);
  if (change === 'host') {
    f.state.hostID = 'other-host'; f.util.bus.emit('host');
    f.state.hostID = 'fixture'; f.util.bus.emit('host');
  } else if (change === 'workspace') {
    f.app.wsId = 'other-ws'; f.util.bus.emit('workspace');
    f.app.wsId = 'fixture-ws'; f.util.bus.emit('workspace');
  } else if (change === 'run') { f.p.run = 'other-run'; await f.p.load(); }
  else if (change === 'member') { f.p.openMember(f.members[1].id); await settle(); }
  else if (change === 'collapse') await f.dispatch(button(f.p), 'click');
  else f.p.dispose();
  assert.equal(signal.aborted, true, change);
  const late = pair(); late.current.report.summary = 'LATE_OLD_REPORT_MUST_NOT_RENDER';
  pending.resolve(late); await settle(); await settle();
  assert.doesNotMatch(f.p.body.textContent, /LATE_OLD_REPORT_MUST_NOT_RENDER/);
  assert.equal(reads(f).length, 1);
});

test('collapse/reopen owns a new request; errors retry only when the user clicks', async t => {
  const f = await ready(t), old = deferred(), fresh = deferred();
  f.state.taskReports = () => reads(f).length === 1 ? old.promise : fresh.promise;
  await expand(f); await f.dispatch(button(f.p), 'click'); await expand(f);
  const stale = pair(); stale.current.report.summary = 'STALE'; old.resolve(stale); await settle();
  assert.doesNotMatch(panel(f.p).textContent, /STALE/); assert.match(panel(f.p).textContent, /正在读取/);
  fresh.reject(new Error('synthetic read failure')); await settle();
  assert.match(panel(f.p).textContent, /synthetic read failure/);
  await f.p.loadMember(f.p.selected); await settle();
  assert.equal(reads(f).length, 2);
  f.state.taskReports = async () => pair();
  await f.dispatch(panel(f.p).querySelectorAll('button').find(el => el.textContent === '重试读取汇报'), 'click'); await settle();
  assert.equal(reads(f).length, 3); assert.match(panel(f.p).textContent, /same <original> summary/);
});

for (const retry of [true, false]) test(`${retry ? 'retry' : 'manual reread'} hands keyboard focus to the disclosure before pending paint removes the read button`, async t => {
  const f = await ready(t), pending = deferred();
  t.after(() => pending.resolve(pair()));
  if (retry) f.state.taskReports = async () => { throw new Error('synthetic read failure'); };
  await expand(f);
  const entry = button(f.p), label = retry ? '重试读取汇报' : '重新读取汇报';
  const control = panel(f.p).querySelectorAll('button').find(el => el.textContent === label);
  control.focus();
  f.state.taskReports = () => pending.promise;
  const reading = f.dispatch(control, 'click');
  assert.equal(reads(f).length, 2);
  assert.match(panel(f.p).textContent, /正在读取/);
  assert.equal(f.p.body.contains(control), false, 'loading paint removes the manual read control');
  assert.ok(f.context.document.activeElement === entry, 'focus is handed back to the native disclosure');
  assert.ok(f.p.body.contains(f.context.document.activeElement), 'focus stays attached while pending');
  assert.equal(entry.hasAttributeNS(null, 'disabled'), false, 'focused disclosure remains usable');
  assert.equal(entry.getAttribute('aria-expanded'), 'true');
  await f.dispatch(control, 'click');
  assert.equal(reads(f).length, 2, 'another activation while pending cannot start a duplicate request');
  pending.resolve(pair()); await reading; await settle();
  assert.ok(f.context.document.activeElement === entry, 'completion preserves the disclosure focus');
  assert.ok(f.p.body.contains(entry));
  assert.match(panel(f.p).textContent, /same <original> summary/);
  await f.dispatch(entry, 'click');
  assert.equal(entry.getAttribute('aria-expanded'), 'false', 'the focused disclosure can collapse the comparison');
  assert.equal(reads(f).length, 2);
});

test('an API reply for another execution or prev cannot replace the selected pair', async t => {
  for (const mismatch of ['current', 'previous_id', 'previous']) {
    const data = pair();
    if (mismatch === 'previous_id') data.previous_id = 'latest';
    else data[mismatch].execution_id = 'latest';
    data.current.report.summary = 'WRONG_PAIR_REPORT';
    const f = await ready(t, data); await expand(f);
    assert.match(panel(f.p).textContent, /配对与所选成员不符/);
    assert.doesNotMatch(panel(f.p).textContent, /WRONG_PAIR_REPORT/);
    assert.equal(reads(f).length, 1); f.p.dispose();
  }
});

test('a manually opened comparison can finish while hidden without building DOM or reading again on reveal', async t => {
  const f = await ready(t), pending = deferred();
  f.state.taskReports = () => pending.promise; await expand(f);
  let created = 0;
  const create = f.context.document.createElement;
  f.context.document.createElement = (...args) => { created++; return create(...args); };
  f.p.body.isConnected = false;
  const data = pair(); data.current.report.summary = 'HIDDEN_COMPARISON_RESULT';
  pending.resolve(data); await settle(); await settle();
  assert.equal(created, 0);
  assert.doesNotMatch(f.p.body.textContent, /HIDDEN_COMPARISON_RESULT/);
  f.p.body.isConnected = true; f.p.ensureOpen(); await settle(); await settle();
  assert.match(panel(f.p).textContent, /HIDDEN_COMPARISON_RESULT/);
  assert.equal(reads(f).length, 1);
});

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const searchReads = (f) => f.calls.filter(c => c[0] === 'teamReportSearch');
const searchReply = (query, id = 'historical') => ({ run: 'lead', workspace: 'fixture-ws', query, history: false,
  rows: [{ id, family: 'family', name: id, round: 1, rounds: 2, latest: 'successor', state: 'done', outcome: 'partial', matches: [] }], total: 1, next: null });
function search(f, query) {
  const input = byKey(f.p, 'team-report-query'); input.value = query;
  f.dispatch(input, 'input');
  f.dispatch(byKey(f.p, 'team-report-query'), 'keydown', { key: 'Enter' });
}

test('an F1 historical hit compares its exact prev; closing a pending search leaves the comparison read intact', async t => {
  const f = await ready(t), comparison = deferred(), pendingSearch = deferred();
  t.after(() => { comparison.resolve(pair()); pendingSearch.resolve(searchReply('pending')); });
  f.state.reportSearch = async () => searchReply('needle');
  f.dispatch(byKey(f.p, 'team-report-mode'), 'click'); search(f, 'needle'); await settle();
  assert.equal(reads(f).length, 0, 'search never loads the comparison reports');
  f.state.member = async id => memberDetail({ ...f.members[0], id, task: { ...f.members[0].task, id: id.slice(5), latest: 'successor' } });
  f.dispatch(byKey(f.p, 'report-hit:historical').querySelector('button'), 'click'); await settle(); await settle();
  assert.equal(f.p.selected, 'task:historical');
  assert.equal(reads(f).length, 0, 'opening a search hit does not expand the comparison');
  f.state.taskReports = () => comparison.promise; await expand(f);
  assert.deepEqual(reads(f)[0].slice(1, 4), ['fixture', 'lead', 'historical']);
  const comparisonSignal = reads(f)[0][4].signal;
  f.state.reportSearch = () => pendingSearch.promise; search(f, 'pending');
  const searchSignal = searchReads(f).at(-1)[5].signal;
  f.dispatch(byKey(f.p, 'team-report-mode'), 'click');
  assert.equal(searchSignal.aborted, true);
  assert.equal(comparisonSignal.aborted, false, 'search cancellation never cancels a member comparison');
  const data = pair(); data.current.execution_id = 'historical';
  comparison.resolve(data); pendingSearch.resolve(searchReply('pending', 'LATE_SEARCH_MUST_NOT_RENDER'));
  await settle(); await settle();
  assert.match(panel(f.p).textContent, /recorded prev：previous/);
  assert.match(panel(f.p).textContent, /same <original> summary/);
  assert.doesNotMatch(f.p.body.textContent, /LATE_SEARCH_MUST_NOT_RENDER/);
  await f.p.load(); await f.p.loadMember(f.p.selected); await settle();
  assert.equal(reads(f).length, 1); assert.equal(searchReads(f).length, 2);
});

for (const change of ['host', 'workspace', 'run', 'dispose']) test(`shared ${change} cleanup cancels both F1 and comparison requests without reviving late replies`, async t => {
  const f = await ready(t), comparison = deferred(), pendingSearch = deferred();
  t.after(() => { comparison.resolve(pair()); pendingSearch.resolve(searchReply('scope')); });
  f.state.taskReports = () => comparison.promise; await expand(f);
  f.state.reportSearch = () => pendingSearch.promise;
  f.dispatch(byKey(f.p, 'team-report-mode'), 'click'); search(f, 'scope');
  const comparisonSignal = reads(f)[0][4].signal, searchSignal = searchReads(f)[0][5].signal;
  if (change === 'host') {
    f.state.hostID = 'other-host'; f.util.bus.emit('host');
    f.state.hostID = 'fixture'; f.util.bus.emit('host');
  } else if (change === 'workspace') {
    f.app.wsId = 'other-ws'; f.util.bus.emit('workspace');
    f.app.wsId = 'fixture-ws'; f.util.bus.emit('workspace');
  } else if (change === 'run') { f.p.run = 'other-run'; await f.p.load(); }
  else f.p.dispose();
  assert.equal(comparisonSignal.aborted, true); assert.equal(searchSignal.aborted, true);
  const data = pair(); data.current.report.summary = 'LATE_COMPARISON_MUST_NOT_RENDER';
  comparison.resolve(data); pendingSearch.resolve(searchReply('scope', 'LATE_SEARCH_MUST_NOT_RENDER'));
  await settle(); await settle();
  assert.doesNotMatch(f.p.body.textContent, /LATE_COMPARISON_MUST_NOT_RENDER|LATE_SEARCH_MUST_NOT_RENDER/);
  assert.equal(reads(f).length, 1); assert.equal(searchReads(f).length, 1);
});

test('comparison CSS stacks narrow columns and wraps raw long text', async () => {
  const css = await readFile(new URL('../../css/team.css', import.meta.url), 'utf8');
  assert.match(css, /\.tc-report-grid\s*\{[^}]*repeat\(auto-fit, minmax\(min\(280px, 100%\), 1fr\)\)/);
  assert.match(css, /\.tc-report-comparison pre\s*\{[^}]*white-space: pre-wrap;[^}]*overflow-wrap: anywhere/);
});

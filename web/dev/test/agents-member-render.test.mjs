import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { teamFixture, sampleMembers, memberDetail, deferred, settle } from '../team-workspace-fixture.mjs';

const taskCard = (p) => p.body.querySelector('.task-card');
const selection = (p) => p.body.querySelector('.team-selection') || p.body;
const record = (member, summary) => ({ ...memberDetail(member),
  task: { ...member.task, state: 'done', outcome: 'reported_done', report: { status: 'done', summary },
    artifacts: [{ path: '/fixture/member-result.md', label: '成员工件：' + summary }] },
});

async function loaded(t, leader) {
  const member = sampleMembers(1, 0)[0], f = await teamFixture({ members: [member] });
  f.card.leader = leader;
  f.state.agent = async () => ({ ...f.detail(), leader });
  f.state.member = async () => record(member, '已提交成员内容');
  const p = f.createPane({ memberId: member.id }); t.after(() => p.dispose());
  await settle(); await settle();
  assert.ok(taskCard(p), 'real team.js member extension renders its task card');
  assert.match(taskCard(p).textContent, /已提交成员内容/);
  const commits = [], render = p.render;
  p.render = function (...args) {
    const before = taskCard(this); render.apply(this, args); const after = taskCard(this);
    if (before !== after) commits.push({ before, after });
  };
  return { ...f, p, member, commits };
}

function retainedState(f) {
  const { p } = f, content = taskCard(p), pane = selection(p);
  const text = f.walk(content).find((node) => node.nodeType === 3 && node.textContent.includes('已提交成员内容'));
  assert.ok(text, 'selection anchor belongs to actual member report text');
  const control = content.querySelector('button'); assert.ok(control);
  control.focus(); content.scrollTop = 37; pane.scrollTop = 145; p.body.scrollTop = 81;
  const fold = content.querySelector('details'); if (fold) fold.setAttribute('open', '');
  return () => {
    assert.ok(taskCard(p) === content, 'parent/summary refresh must preserve the committed member DOM');
    assert.ok(p.body.contains(text), 'the selected report text stays mounted');
    assert.ok(f.context.document.activeElement === control, 'focused member action keeps its identity');
    assert.ok(p.body.contains(control));
    assert.equal(content.scrollTop, 37); assert.equal(pane.scrollTop, pane === p.body ? 81 : 145);
    assert.equal(p.body.scrollTop, 81);
    if (fold) assert.equal(fold.getAttribute('open'), '', 'member expansion survives summary refresh');
    assert.equal(f.commits.length, 0, 'no member-content commit before a complete member answer');
  };
}

for (const leader of [false, true]) {
  const mode = leader ? 'team' : 'session';
  test(`${mode}: summary, parent and artifacts retain the selected member until one fresh commit`, async (t) => {
    const f = await loaded(t, leader), { p, member } = f, check = retainedState(f);
    const full = deferred(), artifacts = deferred(), fresh = deferred();
    f.state.agent = () => full.promise; f.state.artifacts = () => artifacts.promise;
    f.state.member = () => fresh.promise;
    f.card.members = [{ ...member, name: '摘要中的新名称', task: { ...member.task, progress: '摘要中的新动作' } }];
    p.onAgents(new Set(['lead'])); clearTimeout(p.reloadTimer); check();
    if (leader) {
      assert.match(selection(p).querySelector('.team-detail-heading').textContent, /摘要中的新名称/);
      assert.match(p.body.querySelector('.team-outline').textContent, /摘要中的新名称/);
    }
    const loading = p.load();
    full.resolve({ ...f.detail(), leader }); await loading; await settle(); check();
    artifacts.resolve([{ path: 'fixture-artifact.md' }]); await settle(); check();
    assert.equal(p.detail.artifacts[0].path, 'fixture-artifact.md', 'secondary artifacts still commit to run detail');
    assert.equal(f.calls.filter((c) => c[0] === 'artifacts').length, 2, 'one initial and one current artifact read');
    fresh.resolve(record(member, '新成员完整内容')); await settle();
    assert.match(taskCard(p).textContent, /新成员完整内容/);
    assert.match(taskCard(p).textContent, /成员工件：新成员完整内容/);
    assert.equal(f.commits.length, 1, 'fresh complete data commits exactly once');
    assert.equal(p.member.loading, false); assert.equal(p.memberAbort, null);
  });

  test(`${mode}: parent and artifacts arriving after the member cannot commit its content again`, async (t) => {
    const f = await loaded(t, leader), { p, member } = f;
    const full = deferred(), artifacts = deferred(), fresh = deferred();
    f.state.agent = () => full.promise; f.state.artifacts = () => artifacts.promise;
    f.state.member = () => fresh.promise;
    const loading = p.load();
    if (!leader) { full.resolve({ ...f.detail(), leader }); await loading; await settle(); }
    fresh.resolve(record(member, '先到达的完整成员')); await settle();
    assert.equal(f.commits.length, 1);
    assert.match(taskCard(p).textContent, /成员工件：先到达的完整成员/, 'member artifacts publish without waiting for run artifacts');
    const committed = taskCard(p);
    if (leader) { full.resolve({ ...f.detail(), leader }); await loading; await settle(); }
    artifacts.resolve([]); await settle();
    assert.ok(taskCard(p) === committed, 'late parent/secondary replies retain the committed member');
    assert.equal(f.commits.length, 1);
    assert.match(committed.textContent, /先到达的完整成员/);
  });

  test(`${mode}: member refresh errors and retry keep readable content until success`, async (t) => {
    const f = await loaded(t, leader), { p, member } = f, check = retainedState(f);
    const failed = deferred(); f.state.member = () => failed.promise;
    const reading = p.loadMember(member.id); check();
    failed.reject(new Error('fixture member unavailable')); await reading; check();
    assert.match(p.body.textContent, /fixture member unavailable/);
    const fresh = deferred(); f.state.member = () => fresh.promise;
    const retry = p.loadMember(member.id); check();
    assert.doesNotMatch(p.body.textContent, /fixture member unavailable/);
    fresh.resolve(record(member, '重试成功的成员')); await retry;
    assert.equal(f.commits.length, 1); assert.match(taskCard(p).textContent, /重试成功的成员/);
  });
}

test('team: outline search and filters keep member content and do not refetch it', async (t) => {
  const f = await loaded(t, true), { p } = f, check = retainedState(f);
  const memberReads = f.calls.filter((c) => c[0] === 'member').length;
  const search = p.body.querySelector('.team-search');
  search.value = 'no matching member'; f.dispatch(search, 'input'); check();
  assert.equal(p.body.querySelectorAll('.team-task').length, 1, 'only Lead remains in filtered outline');
  const waiting = p.body.querySelector('.team-state-filter');
  waiting.value = 'waiting'; f.dispatch(waiting, 'change'); check();
  assert.equal(p.teamStateFilter, 'waiting');
  assert.equal(f.calls.filter((c) => c[0] === 'member').length, memberReads);
});

test('team: feed progress, question, hierarchy and rounds update while full member content stays mounted', async (t) => {
  const f = await loaded(t, true), { p, member } = f, check = retainedState(f);
  const recent = () => p.body.querySelectorAll('.team-detail-section')
    .find((section) => section.querySelector('h3')?.textContent === '最近动作').textContent;
  const feed = (members) => { f.card.members = members; p.onAgents(new Set(['lead'])); clearTimeout(p.reloadTimer); };
  // `.team-detail-note` is a shared typographic class: the process and goal
  // disclosures below also carry it. Scope the assertion to the hierarchy note
  // by its data-key instead of matching unrelated member-content disclosures.
  const hierarchyNote = () => [...p.body.querySelectorAll('.team-detail-note')]
    .find((el) => el.dataset.key?.startsWith('hierarchy:')) ?? null;
  const progress = { ...member, task: { ...member.task, progress: '即时进度摘要' } };
  feed([progress]); assert.match(recent(), /即时进度摘要/); check();
  const waiting = { ...progress, parentId: null, task: { ...progress.task,
    question: { id: 'fixture-new-question', question: { text: '即时问题摘要' } } } };
  feed([waiting]); assert.match(recent(), /即时问题摘要/); check();
  assert.ok(hierarchyNote(), 'newly unknown hierarchy is published immediately');
  const failed = deferred(); f.state.member = () => failed.promise;
  const read = p.loadMember(member.id); failed.reject(new Error('fixture member 503')); await read;
  assert.match(recent(), /即时问题摘要/); assert.match(p.body.textContent, /fixture member 503/); check();
  const next = { ...member, id: 'task:fixture-next', task: { ...member.task, id: 'fixture-next', round: 2, rounds: 2, latest: 'fixture-next' } };
  feed([{ ...waiting, parentId: 'root' }, next]); check();
  assert.equal(hierarchyNote(), null, 'known hierarchy replaces the old summary note');
  assert.match(p.body.querySelector('.team-round-history').textContent, /第 2 轮/);
  assert.equal(f.calls.filter((c) => c[0] === 'member').length, 2, 'feed summaries do not refetch full content');
  f.state.member = async () => record(next, '第二轮完整内容');
  f.dispatch(p.body.querySelector('.team-round-history').querySelector('button'), 'click'); await settle();
  assert.equal(p.selected, next.id); assert.match(taskCard(p).textContent, /第二轮完整内容/);
});

// Load production press.js into the existing inert adapter, as in the
// independent review probe. Keep the shared fixture and all product bytes
// untouched; relative imports keep the fixture's base URL.
async function pressFixture() {
  const url = new URL('../team-workspace-fixture.mjs', import.meta.url);
  let source = await readFile(url, 'utf8');
  source = source.replace("real['./navigation.js'] = await load('navigation.js');",
    "real['./press.js'] = await load('press.js');\n  real['./navigation.js'] = await load('navigation.js');");
  source = source.replaceAll('import.meta.url', JSON.stringify(url.href));
  return (await import('data:text/javascript,' + encodeURIComponent(source))).teamFixture;
}

for (const leader of [false, true]) for (const explicit of [false, true]) {
  test(`${leader ? 'team' : 'session'}: real press replay commits one member response once (explicit action ${explicit})`, async (t) => {
    const fixture = await pressFixture(), member = sampleMembers(1, 0)[0], f = await fixture({ members: [member] });
    const result = (prefix) => ({ text: Array.from({ length: 60 }, (_, i) => `${prefix}_${i}`).join('\n') });
    f.card.leader = leader; f.state.agent = async () => ({ ...f.detail(), leader });
    f.state.member = async () => ({ ...record(member, '初始正文'), result: result('OLD') });
    const p = f.createPane({ memberId: member.id }); t.after(() => p.dispose()); await settle(); await settle();
    const content = taskCard(p), full = deferred(), fresh = deferred();
    f.state.agent = () => full.promise; f.state.member = () => fresh.promise;
    let commits = 0; const render = p.render;
    p.render = function (...args) { const before = taskCard(this); render.apply(this, args); if (before !== taskCard(this)) commits++; };
    const emit = (type) => f.context.document.dispatchEvent({ type, button: 0, target: content });
    const reads = f.calls.filter((c) => c[0] === 'member').length;
    emit('pointerdown'); p.onAgents(new Set(['lead'])); clearTimeout(p.reloadTimer);
    const reading = p.load();
    if (!leader) { full.resolve({ ...f.detail(), leader }); await reading; await settle(); }
    fresh.resolve({ ...record(member, '新响应正文'), result: result('FRESH') }); await settle(); await settle();
    assert.equal(commits, 0, 'pressed content cannot be detached before the click');
    assert.ok(taskCard(p) === content);
    emit('click');
    if (explicit) f.dispatch(p.body.querySelector('.dr-result').querySelector('.dr-result-more'), 'click');
    await settle();
    assert.equal(f.calls.filter((c) => c[0] === 'member').length - reads, 1);
    assert.equal(commits, explicit ? 2 : 1, 'one data commit plus an independent explicit content action');
    assert.match(taskCard(p).textContent, /新响应正文/);
    if (explicit) assert.match(p.body.querySelector('.dr-result').querySelector('.dr-result-text').textContent, /FRESH_59/);
    if (leader) { full.resolve({ ...f.detail(), leader }); await reading; await settle(); }
    assert.equal(commits, explicit ? 2 : 1, 'late parent/artifacts do not commit member content again');
  });
}

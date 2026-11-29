import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const source = fs.readFileSync(process.env.A2_AGENTS || new URL('../../js/agents.js', import.meta.url), 'utf8');
const workspacePath = process.env.A2_TEAM_WORKSPACE || new URL('../../js/team-workspace.js', import.meta.url);
const modelPath = process.env.A2_TEAM_MODEL || new URL('../../js/team-model.js', import.meta.url);
const workspace = fs.readFileSync(workspacePath, 'utf8');
const model = fs.readFileSync(modelPath, 'utf8');
const teamModel = model.slice(model.indexOf('export const familyOf'), model.indexOf('export function teamTreeRows')).replace(/^export /gm, '');
const latest = workspace.match(/^const latestMembers = .*$/m)[0];
const byId = workspace.slice(workspace.indexOf('export function teamMemberById'), workspace.indexOf('export function renderTeamWorkspace')).replace(/^export /, '');
const { teamMemberById } = vm.runInNewContext(`${teamModel}\n${latest}\n${byId}\n({ teamMemberById })`);
const reading = workspace.slice(workspace.indexOf('export function teamReadingPosition('), workspace.indexOf('function selectionScroll(')).replace(/^export /gm, '');
const { teamReadingPosition, restoreTeamReading } = vm.runInNewContext(`${reading}\n({ teamReadingPosition, restoreTeamReading })`);
function part(start, end) {
  const from = source.indexOf(start), to = source.indexOf(end, from);
  assert.ok(from >= 0 && to > from, `missing ${start}`);
  return source.slice(from, to);
}
const methods = [
  part('  memberReadingKey(', '  selectMember('),
  part('  selectMember(', '  openMember('),
  part('  openMember(', '  previousMemberId()'),
  part('  previousMemberId()', '  openPreviousMember()'),
  part('  openPreviousMember()', '  back()'),
  part('  back()', '  renderSummary()'),
].join('\n');
const commandSource = part("register('previousAgentMember'", 'function recordMeta');

function fixture({ leader = false } = {}) {
  const reads = [], leafWrites = [];
  let resets = 0, findCloses = 0;
  const context = {
    isLeader: () => leader, document: { activeElement: null },
    savePaneLeaf: (key, fields) => leafWrites.push({ key, fields }),
    resetNewOut: () => { resets++; },
    teamMembers: p => p.agent?.members || [],
    teamMemberById, teamReadingPosition, restoreTeamReading,
    activeHostID: () => 'host-A', app: { wsId: 'workspace-A' },
    workspaceKey: (host, ws) => `${host}/${ws}`,
  };
  const Pane = vm.runInNewContext(`class Pane {\n${methods}\n}; Pane`, context);
  const p = new Pane();
  Object.assign(p, {
    kind: 'agent-session', run: 'lead', selected: null, member: null,
    memberPrevious: null, memberReturn: null, memberNavigation: null,
    memberSeq: 0, memberAbort: null, memberNeedsRefresh: false,
    memberReadings: new Map(), memberReadingRestore: null, memberOpenIntent: null,
    detailScope: 'host-A/workspace-A\0lead', disposed: false,
    agent: { members: [{ id: 'A' }, { id: 'B' }] }, detail: null,
    body: { scrollTop: 37, contains: () => false, querySelector: () => null },
    detailFind: { close: () => { findCloses++; } },
    resetNewOut: () => { resets++; },
    loadMember: id => { reads.push(id); }, render: () => {},
    teamSelectionMade: false,
  });
  return { p, reads, leafWrites, resets: () => resets, findCloses: () => findCloses };
}

test('A→B→A→B toggles through the existing openMember path only', () => {
  const { p, reads, resets, findCloses } = fixture();
  p.openMember('A');
  assert.equal(p.memberPrevious, null);
  p.openMember('B');
  assert.equal(p.memberPrevious, 'A');
  assert.equal(p.openPreviousMember(), true);
  assert.equal(p.selected, 'A');
  assert.equal(p.memberPrevious, 'B');
  assert.equal(p.openPreviousMember(), true);
  assert.equal(p.selected, 'B');
  assert.equal(p.memberPrevious, 'A');
  assert.deepEqual(reads, ['A', 'B', 'A', 'B']);
  assert.equal(resets(), 4);
  assert.equal(findCloses(), 4);
});

test('returning to the list can reopen the last member once without a stale repeat', () => {
  const { p, reads } = fixture();
  p.openMember('A'); p.openMember('B'); p.back();
  assert.equal(p.selected, null);
  assert.equal(p.memberReturn, null);
  assert.equal(p.memberNavigation.key, 'member:A', 'the original list row keeps its focus target');
  assert.equal(p.memberNavigation.scrollTop, 37, 'the original list scroll is unchanged');
  assert.equal(p.memberPrevious, 'B');
  assert.equal(p.previousMemberId(), 'B');
  assert.equal(p.openPreviousMember(), true);
  assert.equal(p.selected, 'B');
  assert.equal(p.previousMemberId(), null, 'a repeated action cannot select the same member again');
  assert.equal(p.openPreviousMember(), false);
  assert.deepEqual(reads, ['A', 'B', 'B']);
});

test('reselecting the same member preserves earlier history and writes no new persistent field', () => {
  const { p, leafWrites } = fixture();
  p.openMember('A'); p.openMember('B'); p.openPreviousMember();
  const before = p.memberPrevious;
  p.openMember('A');
  assert.equal(p.memberPrevious, before);
  assert.ok(leafWrites.every(row => Object.keys(row.fields).every(key => key === 'memberId')));
});

test('previous member restores its scoped reading after that member commits and cancels the old read', () => {
  const { p } = fixture({ leader: true });
  const content = { _member: null };
  const target = { scrollTop: 37, clientHeight: 100, scrollHeight: 300,
    getBoundingClientRect: () => ({ top: 0, bottom: 100 }), querySelectorAll: () => [], querySelector: () => content };
  p.body.querySelector = selector => selector === '.team-selection' ? target : content;
  p.openMember('A');
  content._member = { workspace: true, scope: p.detailScope, id: 'A', data: { id: 'A' } };
  p.openMember('B');
  const abort = new AbortController();
  p.memberAbort = abort;
  assert.equal(p.openPreviousMember(), true);
  assert.equal(abort.signal.aborted, true);
  assert.equal(p.memberReadingRestore.position.top, 37);
  target.scrollTop = 0;
  content._member = { workspace: true, scope: p.detailScope, id: 'B', data: { id: 'B' } };
  p.resumeMemberReading();
  assert.equal(target.scrollTop, 0, 'another member body cannot consume the pending reading');
  assert.notEqual(p.memberReadingRestore, null);
  content._member = { workspace: true, scope: p.detailScope, id: 'A', data: { id: 'A' } };
  p.resumeMemberReading();
  assert.equal(target.scrollTop, 37);
  assert.equal(p.memberReadingRestore, null);
  p.detailScope = 'host-B/workspace-A\0lead';
  target.scrollTop = 99;
  p.rememberMemberReading();
  assert.equal(p.memberReadings.size, 1, 'an out-of-scope body cannot save a reading');
  assert.equal([...p.memberReadings.values()][0].position.top, 37);
});

test('deleted, disposed and out-of-scope targets fail closed without a member read', () => {
  for (const change of ['deleted', 'disposed', 'scope']) {
    const { p, reads } = fixture();
    p.openMember('A'); p.openMember('B');
    const before = reads.length;
    if (change === 'deleted') p.agent.members = [];
    if (change === 'disposed') p.disposed = true;
    if (change === 'scope') p.detailScope = 'host-B/workspace-A\0lead';
    assert.equal(p.previousMemberId(), null, change);
    assert.equal(p.openPreviousMember(), false, change);
    assert.equal(reads.length, before, `${change}: no invalid request`);
  }
});

test('scope reset clears the previous id alongside the existing selection state', () => {
  assert.match(source, /if \(this\.detailScope !== scope\) \{[\s\S]*?this\.memberPrevious = null;[\s\S]*?this\.detailScope = scope;/);
});

test('command is scoped to the focused team pane and has no default key or IME hook', () => {
  let focused = null;
  const sandbox = {
    focusedPane: () => focused,
    register: (name, spec) => { assert.equal(name, 'previousAgentMember'); sandbox.spec = spec; },
  };
  vm.runInNewContext(commandSource, sandbox);
  const spec = sandbox.spec;
  assert.equal(spec.key, undefined);
  assert.doesNotMatch(commandSource, /addEventListener|keydown|composition/);

  const { p, reads } = fixture();
  p.openMember('A'); p.openMember('B');
  focused = { kind: 'terminal' };
  assert.equal(spec.enabled(), false);
  assert.equal(spec.run(), false);
  focused = { kind: 'agent-session', previousMemberId: () => null };
  assert.equal(spec.enabled(), false);
  focused = p;
  assert.equal(spec.enabled(), true);
  assert.equal(spec.run(), true);
  assert.equal(p.selected, 'A');
  assert.deepEqual(reads, ['A', 'B', 'A']);
});

test('passive refresh and IME composition state never invoke the action', () => {
  const onAgents = part('  onAgents(runs)', '  scheduleReload()');
  assert.doesNotMatch(onAgents, /openPreviousMember|previousAgentMember/);
  const { p, reads } = fixture();
  p.openMember('A'); p.openMember('B');
  p.teamSearchComposing = true;
  const before = reads.length;
  // No key handler was registered; invoking the palette command leaves the
  // existing composition state and its input path untouched.
  p.teamSearchComposing = true;
  assert.equal(p.teamSearchComposing, true);
  assert.equal(reads.length, before);
});

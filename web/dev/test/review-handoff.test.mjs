// node --test web/dev/test/ — RV-02: 「把未解决评论交给 Agent」 per repository.
import test from 'node:test';
import assert from 'node:assert/strict';
import { handoffAgents, handoffTarget } from '../../js/review-format.js';

const agents = [
  { run: 'b', cwd: '/w/repos/b/main', state: 'idle' },
  { run: 'a-old', cwd: '/w/repos/a/main', state: 'idle', since: 1 },
  { run: 'a-now', cwd: '/w/repos/a/main/src', state: 'working', since: 0 },
  { run: 'ax', cwd: '/w/repos/a/mainx', state: 'working' },
  { run: 'gone', cwd: '/w/repos/a/main', state: 'idle', dead: true },
];
const deps = { cwdOf: (a) => a.cwd, alive: (a) => !a.dead, since: (a) => a.since || 0 };

test("a repository's comments are offered only to its own live Agents, most active first", () => {
  const { own, others } = handoffAgents(agents, '/w/repos/a/main', deps);
  assert.deepEqual(own.map((a) => a.run), ['a-now', 'a-old']);
  assert.deepEqual(others, [], 'no other repository is offered while it has its own Agent');
});

test('with no Agent in the repository, the others are offered for an explicit choice, none preselected', () => {
  const { own, others } = handoffAgents(agents, '/w/repos/c/main', deps);
  assert.deepEqual(own, []);
  assert.deepEqual(others.map((a) => a.run), ['b', 'a-old', 'a-now', 'ax']);
  assert.deepEqual(handoffAgents(agents, '', deps).own, [], 'MR threads without a local repository have no own Agent');
});

test('the dialog answer maps to the bridge target: a run, skip, or cancelled', () => {
  assert.deepEqual(handoffTarget({ run: 'a-now' }), { run: 'a-now' });
  assert.deepEqual(handoffTarget({ terminal: 'hand-started' }), { terminal: 'hand-started' });
  assert.deepEqual(handoffTarget('skip'), { skip: true });
  assert.equal(handoffTarget(null), null);
  assert.equal(handoffTarget({ run: '' }), null);
});

test('RP-N: an outer repository\'s comments are not handed to an Agent of a repository nested in it', () => {
  const nested = { ...deps, gitRoots: ['/w', '/w/repos/a/main'] };
  const { own, others } = handoffAgents([...agents, { run: 'top', cwd: '/w/docs', state: 'idle' }], '/w', nested);
  assert.deepEqual(own.map((a) => a.run), ['ax', 'b', 'top'], "/w's own Agents only; repos/a/main is a repository of its own");
  assert.deepEqual(others, []);
});

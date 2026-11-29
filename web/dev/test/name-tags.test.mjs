import { test } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { nameTags, contextName } from '../../js/name-tags.js';
import { agentRows, agentNameTags, matchesAgent } from '../../js/sidebar-model.js';

// FT67-02: one case list for the page and LoomKit (AgentNameTagsTests).
const fixture = JSON.parse(fs.readFileSync(new URL('../../../mac/Tests/LoomKitTests/Fixtures/name-tags.json', import.meta.url), 'utf8'));

test('contextName names the worktree of a terminal context', () => {
  for (const [key, want] of fixture.contexts) assert.equal(contextName(key), want, key);
});

for (const c of fixture.cases) {
  test(`nameTags: ${c.name}`, () => {
    assert.deepEqual(Object.fromEntries(nameTags(c.items)), c.want);
  });
}

// The sidebar and the tabs feed it rows: a managed card and a hand-started
// CLI with the same title, in two worktrees of one workspace.
test('agentNameTags reads worktree, CLI and start time from sidebar rows', () => {
  const managed = [
    { run: 'r1', terminal: 't1', title: '修复 | 登录页 500', profile: 'claude', context: 'task:feat-a', created: '2026-11-06T02:02:00Z' },
    { run: 'r2', terminal: 't2', title: '修复 | 登录页 500', profile: 'codex', context: 'task:feat-a', created: '0001-01-01T00:00:00Z' },
  ];
  const terminals = [{ id: 't3', ws: 'ws', alive: true, title: '修复 | 登录页 500', pinned: true, context: 'root:/w/feat-b', created: '2026-11-06T02:30:00Z', unmanaged: { engine: 'gemini' } }];
  const rows = agentRows('ws', managed, terminals);
  const seen = [];
  const tags = agentNameTags('ws', rows, { cli: (s) => ({ claude: 'Claude Code', codex: 'Codex', gemini: 'Gemini CLI' })[s] || s, clock: (iso) => { seen.push(iso); return iso.slice(11, 16); } });
  assert.deepEqual(Object.fromEntries(tags), { t1: 'feat-a · Claude Code', t2: 'feat-a · Codex', t3: 'feat-b · Gemini CLI' });
  assert.deepEqual(seen.sort(), ['2026-11-06T02:02:00Z', '2026-11-06T02:30:00Z'], 'a zero created time is never shown as a clock');
  assert.ok(matchesAgent({ ...rows[0], nameTag: 'feat-b · Gemini CLI' }, 'gemini cli'), 'search finds a row by its suffix');
});

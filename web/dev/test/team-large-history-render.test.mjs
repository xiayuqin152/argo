// Counts production rendering against the existing inert DOM; no browser or
// elapsed-time claims. Selector visits are this fixture's full subtree walks.
import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, sampleMembers, settle } from '../team-workspace-fixture.mjs';

const byKey = (p, key) => p.body.querySelector(`[data-key="${key}"]`);
const flush = async () => { await settle(); await settle(); };

test('large histories cost no list construction for an explicitly selected execution', async t => {
  const members = sampleMembers(20, 400);
  const f = await teamFixture({ members });
  const p = f.createPane({ memberId: members[290].id });
  t.after(() => p.dispose()); await flush();
  assert.equal(p.member.data.id, members[290].id);
  assert.equal(f.calls.filter(c => c[0] === 'member').length, 1);
  assert.ok(byKey(p, 'member-content'));
  assert.equal(p.body.querySelectorAll('.agent-list').length, 0);
  assert.equal(f.walk(p.body).length < 220, true);
});

for (const identity of ['unkeyed', 'keyed', 'plan']) {
  test(`ordinary session still reconciles members and restores replaced ${identity} focus`, async t => {
    const members = sampleMembers(2, 0).slice(0, 2), f = await teamFixture({ members });
    f.card.leader = false;
    f.state.agent = async () => ({ ...f.detail(), leader: false });
    const dataset = identity === 'keyed' ? { key: 'fixture-focus' } : identity === 'plan' ? { planKey: 'fixture-plan' } : {};
    f.agents.drawerSections.push(() => f.util.h('textarea.fixture-focus', { dataset }));
    const p = f.createPane(); t.after(() => p.dispose()); await flush();
    const list = byKey(p, 'member-list'), row = byKey(p, 'member:' + members[0].id);
    const input = p.body.querySelector('.fixture-focus'); input.focus();
    p.detail = { ...p.detail, members: members.map((m, i) => i ? m : { ...m, name: 'updated worker' }) };
    p.render();
    const replacement = p.body.querySelector('.fixture-focus');
    assert.notEqual(replacement, input, 'this exercises focus restoration after replacement');
    assert.equal(f.context.document.activeElement, replacement);
    assert.equal(byKey(p, 'member-list'), list);
    assert.equal(byKey(p, 'member:' + members[0].id), row);
    assert.match(row.textContent, /updated worker/);
    f.dispatch(row, 'click'); await flush();
    assert.equal(p.selected, members[0].id);
    assert.equal(p.member.data.id, members[0].id);
  });
}

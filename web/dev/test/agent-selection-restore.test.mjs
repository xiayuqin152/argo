import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, deferred, memberDetail, settle, sampleMembers } from '../team-workspace-fixture.mjs';

const key = (p, k) => p.body.querySelector(`[data-key="${k}"]`);
const flush = async () => { await settle(); await settle(); };
async function setup(t) {
  const members = sampleMembers(2, 0).slice(0, 2);
  const f = await teamFixture({ members });
  const p = f.createPane(); t.after(() => p.dispose()); await flush();
  return { ...f, members, p };
}

for (const activate of ['Enter', ' ']) test(`${JSON.stringify(activate)} opens an execution, Back restores focus and scroll without a layout write`, async t => {
  const f = await setup(t), { p, members } = f;
  const id = members[0].id, row = key(p, 'member:' + id);
  p.body.scrollTop = 136;
  row.focus();
  f.dispatch(row, 'keydown', { key: activate }); await flush();
  assert.equal(p.selected, id);
  assert.equal(f.context.document.activeElement, key(p, 'member-back'));
  f.dispatch(key(p, 'member-back'), 'click'); await flush();
  assert.equal(p.selected, null);
  assert.equal(p.body.scrollTop, 136);
  assert.equal(f.context.document.activeElement, key(p, 'member:' + id));
  assert.deepEqual(f.leaves, []);
});

test('an explicitly opened historical round survives pruning until its own 404', async t => {
  const f = await setup(t), { p, members } = f;
  const id = members[0].id;
  p.openMember(id); await flush();
  const prior = p.member.data;
  f.card.members = [members[1]];
  f.state.member = async () => prior;
  await p.load(); await flush();
  assert.equal(p.selected, id);
  assert.equal(p.member.data, prior);
  f.state.member = async () => { throw Object.assign(new Error('missing'), { status: 404 }); };
  await p.loadMember(id);
  assert.equal(p.selected, null);
  assert.ok(key(p, 'member-list'));
  assert.equal(key(p, 'member:' + id), null);
  assert.deepEqual(f.leaves, []);
});

test('late member reads do not steal focus or restore an earlier selection after reopening', async t => {
  const f = await setup(t), { p, members } = f;
  const old = deferred();
  let signal;
  f.state.member = (_id, opts) => { signal = opts.signal; return old.promise; };
  p.openMember(members[0].id); await settle();
  p.close();
  assert.equal(signal.aborted, true);
  const other = f.createPane();
  t.after(() => other.dispose());
  const field = new f.Element('input'); f.context.document.body.append(field); field.focus();
  old.resolve(memberDetail(members[0])); await flush();
  assert.equal(other.selected, null);
  assert.equal(key(other, 'member-content'), null);
  assert.equal(f.context.document.activeElement, field);
  assert.equal(f.calls.filter(c => c[0] === 'member').length, 1);
});

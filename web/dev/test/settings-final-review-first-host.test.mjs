import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, closePage, holdNextRead, switchHost, sw, finish, settle, app, disk, saved, control, reads, writes }
  from './support/settings-fixture.mjs';

test('first B read overlapping a successful plan write must still populate B sibling limit', async () => {
  const host = await openPage('resume');
  try {
    assert.equal(app.settings.continuePlanLimit, 3);
    const firstB = holdNextRead('continue', 'other');
    await switchHost(host, 'other');
    assert.ok(firstB.release, 'B starts GET without waiting for A');
    sw(host, 'continuePlan');
    assert.equal(writes[0].hostID, 'other');
    assert.deepEqual(writes[0].body, { plan: true });
    await finish(0);
    firstB.release(); await settle();
    console.log(JSON.stringify({ case: 'first-B-sibling', disk: disk.other, appLimit: app.settings.continuePlanLimit, uiLimit: control(host, 'continuePlanLimit').getAttribute('value'), savedLimit: saved().continuePlanLimit, response: writes[0].answer, reads: reads.filter((r) => r.hostID === 'other' && r.group === 'continue').length }));
    assert.equal(app.settings.continuePlanLimit, disk.other.planLimit, 'untouched B sibling must converge after all requests settle');
    assert.equal(control(host, 'continuePlanLimit').getAttribute('value'), '7');
    assert.equal(saved().continuePlanLimit, 7);
  } finally { await closePage(host); }
});

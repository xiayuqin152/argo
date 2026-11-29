import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, closePage, holdNextRead, switchHost, settings, sw, finish, settle, app, disk, saved, control, writes }
  from './support/settings-fixture.mjs';

test('a held A GET does not delay B reads or B save after its first read', async () => {
  const host = await openPage('resume');
  try {
    const a = holdNextRead('continue');
    settings.closeSettings({ focus: false }); settings.openSettings('resume');
    assert.ok(a.release);
    await switchHost(host, 'other');
    assert.equal(app.settings.continuePlanLimit, 7, 'B reads finish while A is still pending');
    sw(host, 'continuePlan');
    assert.deepEqual(writes[0].body, { plan: false });
    assert.equal(writes[0].hostID, 'other');
    await finish(0);
    assert.equal(disk.other.plan, false);
    assert.equal(saved().continuePlanLimit, 7);
    a.release(); await settle();
    assert.equal(control(host, 'continuePlanLimit').getAttribute('value'), '7');
    console.log(JSON.stringify({ case: 'B-independent-control', disk: disk.other, uiLimit: control(host, 'continuePlanLimit').getAttribute('value'), savedLimit: saved().continuePlanLimit }));
  } finally { await closePage(host); }
});

import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, closePage, holdNextRead, switchHost, sw, finish, settle, app, disk, saved, control, writes }
  from './support/settings-fixture.mjs';

test('first B settings read still populates B keep when the overlapping control save is refused', async () => {
  const host = await openPage('automation');
  try {
    const firstB = holdNextRead('checkpoint', 'other');
    await switchHost(host, 'other');
    assert.ok(firstB.release);
    sw(host, 'checkpointAuto');
    assert.equal(writes[0].hostID, 'other');
    assert.deepEqual(writes[0].body, { auto: true });
    await finish(0, 500);
    firstB.release(); await settle();
    console.log(JSON.stringify({ case: 'first-B-refused-control', bKeep: disk.other.keep, appKeep: app.settings.checkpointKeep, uiKeep: control(host, 'checkpointKeep').getAttribute('value'), cacheKeep: saved().checkpointKeep, checkpointSynced: app.checkpointSynced }));
    assert.equal(control(host, 'checkpointKeep').getAttribute('value'), '80', 'successful first B GET must replace A keep after the overlapping save failed');
    assert.equal(saved().checkpointKeep, 80);
  } finally { await closePage(host); }
});

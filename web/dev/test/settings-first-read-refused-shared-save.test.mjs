import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, closePage, holdNextRead, switchHost, finish, settle, app, disk, saved, writes, reads }
  from './support/settings-fixture.mjs';
const { syncCheckpointSettings, updateCheckpointSettings } = await import('../../js/checkpoint-settings.js');

test('first B read overlapping a refused shared write must still establish the B mirror', async () => {
  const host = await openPage('automation');
  try {
    await switchHost(host, 'other', false);
    const firstB = holdNextRead('checkpoint', 'other');
    const loading = syncCheckpointSettings();
    assert.ok(firstB.release);
    const refused = assert.rejects(updateCheckpointSettings({ auto: true }), /controlled refusal/);
    assert.equal(writes[0].hostID, 'other');
    assert.deepEqual(writes[0].body, { auto: true });
    await finish(0, 500); await refused;
    firstB.release(); await loading; await settle();
    console.log(JSON.stringify({ case: 'first-B-refused-write', bKeep: disk.other.keep, appKeep: app.settings.checkpointKeep, cacheKeep: saved().checkpointKeep, checkpointSynced: app.checkpointSynced, bReads: reads.filter((r) => r.group === 'checkpoint' && r.hostID === 'other').length, bWrites: writes.map((w) => ({ body: w.body, delivered: w.delivered, processed: w.processed })) }));
    assert.equal(app.settings.checkpointKeep, 80, 'successful first B read must establish untouched B keep after a refused write');
    assert.equal(saved().checkpointKeep, 80);
    assert.equal(app.checkpointSynced, true);
  } finally { await closePage(host); }
});

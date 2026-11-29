import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, closePage, holdNextRead, switchHost, sw, number, finish, settle,
  app, bus, disk, saved, control, reads, writes, settings } from './support/settings-fixture.mjs';
import { hostDirectory, setHostDirectory } from '../../js/host-client.js';
import { syncCheckpointSettings } from '../../js/checkpoint-settings.js';

function addFirstHost(id) {
  disk[id] = { ...disk.other };
  setHostDirectory([...hostDirectory().list(), { id, name: id, kind: 'remote', state: 'online' }]);
}

for (const order of ['GET first', 'refusal first']) {
  test(`initial confirmation ${order}: two refused intents roll back to B without losing a queued sibling`, async () => {
    const host = await openPage('automation'), id = order === 'GET first' ? 'b_get_first' : 'b_refusal_first';
    try {
      addFirstHost(id);
      const first = holdNextRead('checkpoint', id);
      await switchHost(host, id);
      sw(host, 'checkpointAuto'); number(host, 'checkpointKeep', 90);
      assert.equal(writes.length, 1);
      assert.deepEqual(writes[0].body, { auto: true });
      if (order === 'refusal first') await finish(0, 500);
      first.release(); await settle();
      assert.equal(app.settings.checkpointAuto, order === 'GET first');
      assert.equal(app.settings.checkpointKeep, 90, 'successful GET does not replace the newer keep intent');
      assert.equal(control(host, 'checkpointKeep').getAttribute('value'), '90');
      assert.equal(saved().checkpointKeep, 90);
      assert.equal(app.checkpointSynced, true);
      if (order === 'GET first') await finish(0, 500);
      assert.deepEqual(writes[1].body, { keep: 90 });
      await finish(1, 500);
      assert.equal(app.settings.checkpointAuto, false);
      assert.equal(app.settings.checkpointKeep, 80);
      assert.equal(control(host, 'checkpointKeep').getAttribute('value'), '80');
      assert.equal(saved().checkpointKeep, 80);
      assert.equal(disk[id].keep, 80);
      assert.ok(writes.every((w) => !w.processed), 'both PUTs were actually refused');
      assert.equal(reads.filter((r) => r.hostID === id && r.group === 'checkpoint').length, 1, 'no retry GET');
    } finally { await closePage(host); }
  });
}

test('an overlapping read does not replace an existing confirmed rollback value or metadata', async () => {
  const host = await openPage('automation', { keep: 60, autoError: { message: 'confirmed error' } });
  try {
    // Another writer changes the server before this read; our known value is
    // still 60. A refused local write must retain its own confirmed baseline.
    disk.self.keep = 70; disk.self.autoError = { message: 'other writer error' };
    const stale = holdNextRead('checkpoint');
    const loading = syncCheckpointSettings();
    number(host, 'checkpointKeep', 90);
    stale.release(); await loading; await settle();
    assert.equal(app.settings.checkpointKeep, 90);
    await finish(0, 500);
    assert.equal(app.settings.checkpointKeep, 60);
    assert.equal(saved().checkpointKeep, 60);
    assert.equal(app.settings.checkpointAutoError, 'confirmed error');
    await syncCheckpointSettings();
    assert.equal(app.settings.checkpointKeep, 70, 'a subsequent ordinary read still updates confirmed values');
    assert.equal(saved().checkpointKeep, 70);
  } finally { await closePage(host); }
});

test('unknown failed-save convergence retires on host exit before its first GET answers', async () => {
  const host = await openPage('automation'), id = 'b_retired_first';
  try {
    addFirstHost(id);
    const first = holdNextRead('checkpoint', id);
    await switchHost(host, id);
    sw(host, 'checkpointAuto'); await finish(0, 500);
    await switchHost(host, 'self');
    const before = saved(); let saves = 0;
    const off = bus.on('settings', () => saves++);
    try { first.release(); await settle(); } finally { off(); }
    assert.equal(saves, 0);
    assert.deepEqual(saved(), before);
    assert.equal(app.settings.checkpointKeep, 30);
    await switchHost(host, id);
    assert.equal(app.settings.checkpointKeep, 80);
    assert.equal(saved().checkpointKeep, 80);
  } finally { await closePage(host); }
});

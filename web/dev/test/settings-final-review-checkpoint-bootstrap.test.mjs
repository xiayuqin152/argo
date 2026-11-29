import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, closePage, holdNextRead, switchHost, settle, app, disk, saved, activeHostID }
  from './support/settings-fixture.mjs';
const { syncCheckpointSettings } = await import('../../js/checkpoint-settings.js');

test('the production bootstrap checkpoint read must not replace B state after leaving A', async () => {
  const host = await openPage('automation');
  try {
    const a = holdNextRead('checkpoint');
    // main.js invokes this production entry point after ready + 1500 ms.
    const loading = syncCheckpointSettings();
    assert.ok(a.release);
    await switchHost(host, 'other');
    assert.equal(app.settings.checkpointKeep, 80);
    a.release(); await loading; await settle();
    console.log(JSON.stringify({ case: 'bootstrap-cross-host', activeHost: activeHostID(), aKeep: disk.self.keep, bKeep: disk.other.keep, appKeep: app.settings.checkpointKeep, savedKeep: saved().checkpointKeep, checkpointSynced: app.checkpointSynced }));
    assert.equal(app.settings.checkpointKeep, disk.other.keep, 'late bootstrap A must preserve the current B checkpoint mirror');
    assert.equal(saved().checkpointKeep, 80);
  } finally { await closePage(host); }
});

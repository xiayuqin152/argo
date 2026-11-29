import test from 'node:test';
import assert from 'node:assert/strict';
import { El, all, app, bus, settings, control, number, saved, settle, openPage, closePage,
  disk, writes, reads, processWrite, finish, holdNextRead, switchHost } from './support/settings-fixture.mjs';
const { syncCheckpointSettings } = await import('../../js/checkpoint-settings.js');
document.hasFocus = () => false;
const { answerAutoHint, enableAutoCheckpoints, openCheckpoints } = await import('../../js/checkpoints.js');

const mirror = () => ({ auto: app.settings.checkpointAuto, keep: app.settings.checkpointKeep,
  error: app.settings.checkpointAutoError, answered: app.checkpointHintAnswered,
  synced: app.checkpointSynced, cache: saved() });

test('first B checkpoint PUT confirms the rollback value without replacing a queued sibling draft', async () => {
  const host = await openPage('automation');
  try {
    const firstB = holdNextRead('checkpoint', 'other');
    await switchHost(host, 'other');
    assert.ok(firstB.release);
    const enabling = enableAutoCheckpoints();
    number(host, 'checkpointKeep', 90);
    assert.equal(writes.length, 1, 'entry point and settings page share one queue');
    assert.deepEqual(writes[0].body, { auto: true });
    await finish(0); await enabling;
    assert.equal(app.settings.checkpointKeep, 90, 'unknown sibling keeps its pending intent');
    assert.equal(control(host, 'checkpointKeep').getAttribute('value'), '90');
    assert.deepEqual(writes[1].body, { keep: 90 });
    await finish(1, 500);
    assert.equal(app.settings.checkpointKeep, 80, 'PUT confirmed the B rollback value before GET settled');
    assert.equal(control(host, 'checkpointKeep').getAttribute('value'), '80');
    assert.equal(saved().checkpointKeep, 80);
    assert.equal(app.checkpointHintAnswered, true);
    assert.equal(reads.filter((r) => r.hostID === 'other' && r.group === 'checkpoint').length, 1);
    firstB.release(); await settle();
    assert.equal(app.settings.checkpointAuto, true, 'retired GET cannot undo successful auto write');
    assert.equal(app.settings.checkpointKeep, disk.other.keep);
  } finally { await closePage(host); }
});

test('bootstrap GET cannot reapply fields or metadata after a same-host settings write', async () => {
  const host = await openPage('automation', { autoError: { message: 'old error' } });
  try {
    const old = holdNextRead('checkpoint');
    const loading = syncCheckpointSettings();
    assert.ok(old.release);
    disk.self.autoError = { message: 'current error' };
    number(host, 'checkpointKeep', 50); await finish(0);
    const before = mirror(); let saves = 0;
    const off = bus.on('settings', () => saves++);
    try { old.release(); await loading; await settle(); } finally { off(); }
    assert.deepEqual(mirror(), before);
    assert.equal(saves, 0, 'retired read has no cache/save side effects');
    assert.equal(app.settings.checkpointKeep, 50);
    assert.equal(app.settings.checkpointAutoError, 'current error');
  } finally { await closePage(host); }
});

test('bootstrap with the settings page closed retires A reads across A to B to A', async () => {
  const host = await openPage('automation');
  try {
    settings.closeSettings({ focus: false });
    const old = holdNextRead('checkpoint');
    const loadingA = syncCheckpointSettings();
    await switchHost(host, 'other', false);
    await syncCheckpointSettings();
    assert.equal(app.settings.checkpointKeep, 80);
    await switchHost(host, 'self', false);
    disk.self.keep = 45;
    const loadingFreshA = syncCheckpointSettings();
    const before = reads.filter((r) => r.hostID === 'self' && r.group === 'checkpoint').length;
    old.release(); await loadingA; await loadingFreshA;
    assert.equal(reads.filter((r) => r.hostID === 'self' && r.group === 'checkpoint').length, before + 1);
    assert.equal(app.settings.checkpointKeep, 45);
    assert.equal(saved().checkpointKeep, 45);
  } finally { await closePage(host); }
});

test('the production checkpoint dialog uses the same read ownership before touching the mirror', async () => {
  const host = await openPage('automation', { autoError: { message: 'A only error' } });
  const getElement = document.getElementById, fetch = globalThis.fetch;
  const overlays = new El('div'); document.body.append(overlays);
  document.getElementById = (id) => id === 'overlays' ? overlays : getElement(id);
  globalThis.fetch = (url, init) => new URL(url, location.origin).pathname === '/api/checkpoints'
    ? Promise.resolve({ ok: true, status: 200, headers: new Map(), text: async () => '[]' }) : fetch(url, init);
  let dialog;
  try {
    const old = holdNextRead('checkpoint');
    dialog = openCheckpoints({ id: 'fixture-ws', hostID: 'self', name: 'A' });
    await settle(); assert.ok(old.release, 'real dialog starts the settings read');
    await switchHost(host, 'other');
    const before = mirror(); let saves = 0;
    const off = bus.on('settings', () => saves++);
    try { old.release(); await settle(); } finally { off(); }
    assert.deepEqual(mirror(), before);
    assert.equal(saves, 0);
    const close = all(overlays).find((el) => el.classList.contains('dlg-close'));
    assert.ok(close, 'production dialog was rendered');
    close.click(); await dialog;
  } finally {
    all(overlays).find((el) => el.classList.contains('dlg-close'))?.click();
    if (dialog) await dialog;
    document.getElementById = getElement; globalThis.fetch = fetch; overlays.remove();
    await closePage(host);
  }
});

test('checkpoint enable, keep and hint writes serialize together and late A hint cannot save B', async () => {
  const host = await openPage('automation');
  try {
    const enabling = enableAutoCheckpoints();
    number(host, 'checkpointKeep', 50);
    const answering = answerAutoHint();
    assert.equal(writes.length, 1);
    await finish(0); await enabling;
    assert.equal(app.settings.checkpointKeep, 50);
    assert.deepEqual(writes[1].body, { keep: 50 });
    await finish(1);
    assert.deepEqual(writes[2].body, { hintAnswered: true });
    assert.equal(writes[2].hostID, 'self');
    await switchHost(host, 'other');
    const before = mirror(); let saves = 0;
    const off = bus.on('settings', () => saves++);
    try { await finish(2); await answering; } finally { off(); }
    assert.deepEqual(mirror(), before);
    assert.equal(saves, 0);
    assert.equal(disk.self.keep, 50); assert.equal(disk.self.hintAnswered, true);
    assert.equal(disk.other.keep, 80); assert.equal(disk.other.auto, false);
  } finally { await closePage(host); }
});

test('a refused checkpoint hint write rejects and still releases the shared queue', async () => {
  const host = await openPage('automation');
  try {
    const answering = answerAutoHint();
    const rejected = assert.rejects(answering, /controlled refusal/);
    number(host, 'checkpointKeep', 50);
    assert.equal(writes.length, 1);
    assert.equal(app.checkpointHintAnswered, false, 'unacknowledged hint does not mutate metadata');
    await finish(0, 500); await rejected;
    assert.deepEqual(writes[1].body, { keep: 50 });
    await finish(1);
    assert.equal(app.settings.checkpointKeep, 50);
    assert.equal(app.checkpointHintAnswered, false);
    const retry = answerAutoHint();
    processWrite(2);
    // This fixture's ordinary checkpoint response derives hintAnswered from
    // auto. Supply the real API's explicit acknowledgement for dismiss-only.
    writes[2].answer.hintAnswered = true;
    await finish(2); await retry;
    assert.equal(app.checkpointHintAnswered, true);
    assert.equal(app.settings.checkpointKeep, 50);
  } finally { await closePage(host); }
});

test('failed bootstrap reads reject, retain the mirror and allow the next read', async () => {
  const host = await openPage('automation');
  try {
    const before = mirror(), failed = holdNextRead('checkpoint');
    const rejected = assert.rejects(syncCheckpointSettings(), /controlled read refusal/);
    failed.release(500); await rejected;
    assert.deepEqual(mirror(), before);
    disk.self.keep = 60;
    await syncCheckpointSettings();
    assert.equal(app.settings.checkpointKeep, 60); assert.equal(saved().checkpointKeep, 60);
  } finally { await closePage(host); }
});

import test from 'node:test';
import assert from 'node:assert/strict';
import { all, control, settings, bus, openPage, closePage, settle, switchHost } from './support/settings-fixture.mjs';
import { apiFor } from '../../js/api.js';

function gatewayForm(host) {
  const input = control(host, 'tpsGateway');
  const row = input.parentElement;
  const save = all(row).find((el) => el.tagName === 'BUTTON' && el.textContent === '保存');
  const error = all(row).find((el) => el.getAttribute('role') === 'alert');
  assert.ok(save && error, 'production gateway form is present');
  return { input, save, error };
}

test('gateway save failure survives unrelated host refresh with draft and busy state intact', async () => {
  const api = apiFor('self');
  const originalRead = api.tpsSettings, originalWrite = api.updateTpsSettings;
  const requests = [];
  api.tpsSettings = async () => ({ gatewayMetricsURL: 'http://saved.invalid/metrics' });
  api.updateTpsSettings = (body) => new Promise((resolve, reject) => requests.push({ body, resolve, reject }));
  let host;
  try {
    host = await openPage('terminal');
    const form = gatewayForm(host);
    form.input.value = 'http://draft.invalid/metrics';
    form.save.click();
    assert.equal(requests.length, 1);
    assert.equal(form.save.disabled, true);
    bus.emit('host-settings');
    await settle();
    const pending = gatewayForm(host);
    assert.equal(pending.input.value, 'http://draft.invalid/metrics');
    assert.equal(pending.save.disabled, true, 'only the pending request owns re-enabling save');
    requests[0].reject(new Error('controlled gateway refusal'));
    await settle();
    assert.equal(pending.input.value, 'http://draft.invalid/metrics');
    assert.equal(pending.save.disabled, false, 'failed save permits retry');
    assert.match(pending.error.textContent, /controlled gateway refusal/);
    assert.equal(pending.error.hidden, false);
    bus.emit('host-settings');
    await settle();
    assert.match(gatewayForm(host).error.textContent, /controlled gateway refusal/, 'failure remains on the current page');
    assert.equal(gatewayForm(host).input.value, 'http://draft.invalid/metrics');
    pending.save.click();
    assert.equal(requests.length, 2);
    assert.deepEqual(requests[1].body, { gatewayMetricsURL: 'http://draft.invalid/metrics' });
    requests[1].resolve({ gatewayMetricsURL: 'http://draft.invalid/metrics' });
    await settle();
    assert.equal(pending.error.hidden, true);
    assert.equal(pending.save.disabled, false);
  } finally {
    for (const request of requests) request.resolve({ gatewayMetricsURL: request.body.gatewayMetricsURL });
    if (host) await closePage(host);
    api.tpsSettings = originalRead; api.updateTpsSettings = originalWrite;
  }
});

test('gateway draft survives a host refresh before submission', async () => {
  const api = apiFor('self'), originalRead = api.tpsSettings;
  api.tpsSettings = async () => ({ gatewayMetricsURL: 'http://saved.invalid/metrics' });
  let host;
  try {
    host = await openPage('terminal');
    const form = gatewayForm(host);
    form.input.value = 'http://unsaved.invalid/metrics';
    bus.emit('host-settings');
    await settle();
    assert.equal(gatewayForm(host).input.value, 'http://unsaved.invalid/metrics');
    assert.equal(gatewayForm(host).save.disabled, false);
  } finally {
    if (host) await closePage(host);
    api.tpsSettings = originalRead;
  }
});

for (const move of ['reopen', 'host']) {
  test(`gateway ${move}: an old failed save cannot change the current draft, error or busy button`, async () => {
    const a = apiFor('self'), b = apiFor('other');
    const originals = [a, b].map((api) => ({ api, read: api.tpsSettings, write: api.updateTpsSettings }));
    const requests = [];
    for (const [id, api] of [['self', a], ['other', b]]) {
      api.tpsSettings = async () => ({ gatewayMetricsURL: `http://${id}.invalid/metrics` });
      api.updateTpsSettings = (body) => new Promise((resolve, reject) => requests.push({ id, body, resolve, reject }));
    }
    let host;
    try {
      host = await openPage('terminal');
      const old = gatewayForm(host);
      old.input.value = 'http://old-draft.invalid/metrics';
      old.save.click();
      if (move === 'host') await switchHost(host, 'other');
      else { settings.closeSettings({ focus: false }); settings.openSettings('terminal'); await settle(); }
      const current = gatewayForm(host);
      assert.equal(current.input.value, `http://${move === 'host' ? 'other' : 'self'}.invalid/metrics`);
      assert.equal(current.error.textContent, '');
      assert.equal(current.save.disabled, false);
      current.input.value = 'http://current-draft.invalid/metrics';
      current.save.click();
      assert.deepEqual(requests.map((r) => r.id), ['self', move === 'host' ? 'other' : 'self']);
      requests[0].reject(new Error('controlled retired save refusal'));
      await settle();
      assert.equal(current.input.value, 'http://current-draft.invalid/metrics');
      assert.equal(current.error.hidden, true, 'old failure is not this form error');
      assert.equal(current.save.disabled, true, 'current save still owns its busy button');
      requests[1].resolve({ gatewayMetricsURL: 'http://current-draft.invalid/metrics' });
      await settle();
      assert.equal(current.save.disabled, false);
      assert.equal(current.error.hidden, true);
    } finally {
      for (const request of requests) request.resolve({ gatewayMetricsURL: request.body.gatewayMetricsURL });
      if (host) await closePage(host);
      for (const { api, read, write } of originals) { api.tpsSettings = read; api.updateTpsSettings = write; }
    }
  });
}

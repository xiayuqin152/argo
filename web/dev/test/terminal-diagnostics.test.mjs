import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { savedScrollback, terminalDiagnostics } from '../../js/terminal-diagnostics.js';
import { pageEvents } from './events-harness.mjs';
import { HostScopedSet, resourceKey } from '../../js/host-client.js';
import { TermPool } from '../../js/termpool.js';

const no = () => { throw new Error('unexpected read/write/activation'); };
const main = fs.readFileSync(new URL('../../js/main.js', import.meta.url), 'utf8');
const hooksSource = main.match(/^const uiHooks = \{[\s\S]*?^\};/m)?.[0];
assert.ok(hooksSource, 'production UI hooks');
function productionDiagnosticsVersion(assetURL) {
  return vm.runInNewContext(`${hooksSource}\nuiHooks.diagnosticsVersion`, {
    URL, pageOrigin: () => 'https://page.example:8443',
    asset(path) { assert.equal(path, '/js/terminal-diagnostics.js'); return assetURL; },
    get location() { return no(); },
  });
}

test('production diagnostics version preserves hashed, absolute and unversioned asset URLs', () => {
  const hash = '0123456789abcdef01234567';
  for (const [url, expected] of [
    [`/js/terminal-diagnostics.js?v=${hash}`, hash],
    [`https://assets.example/js/terminal-diagnostics.js?v=${hash}&other=ignored#fragment`, hash],
    ['/js/terminal-diagnostics.js', null],
  ]) assert.equal(productionDiagnosticsVersion(url)(), expected);
});

function fixture(n, active = 'normal') {
  let reads = 0;
  const scalar = (values) => new Proxy(values, {
    get(t, k) { reads++; if (!(k in t)) return no(); return t[k]; }, set: no,
  });
  const term = scalar({ options: scalar({ scrollback: n }), rows: 24,
    buffer: scalar({ normal: scalar({ baseY: n, length: n + 24 }), active: scalar({ type: active }) }) });
  const pane = Object.freeze({ hostID: 'self', ws: 'w1', id: 't1', term, opened: true, released: false });
  return { pane, reads: () => reads };
}

test('diagnostics reports physical N+R and alternate type at constant cost for every N', () => {
  const counts = [];
  for (const n of [5000, 10000, 20000, 5000000]) {
    for (const active of ['normal', 'alternate']) {
      const f = fixture(n, active);
      const out = terminalDiagnostics({ hostID: 'self', ws: 'w1', id: 't1', pane: f.pane,
        settingsScrollback: n, saved: savedScrollback(() => JSON.stringify({ termScrollback: n, secret: 'DO-NOT-EXPORT' })) });
      assert.equal(out.savedScrollback, n);
      assert.equal(out.scrollback, n);
      assert.equal(out.normal.baseY, n);
      assert.equal(out.normal.length, n + 24);
      assert.equal(out.rows, 24);
      assert.equal(out.activeBuffer, active);
      assert.equal(out.unavailableReason, '');
      assert.ok(!JSON.stringify(out).includes('DO-NOT-EXPORT'));
      counts.push(f.reads());
    }
  }
  assert.ok(counts[0] > 0);
  assert.equal(new Set(counts).size, 1, 'buffer size must not change the number of public property reads');
});

test('saved field is independent of applied setting; missing/invalid/denied never guesses a default', () => {
  for (const [raw, reason] of [[null, 'not-saved'], ['{}', 'not-saved'], ['bad', 'invalid-settings'], ['[]', 'invalid-settings'],
    ['{"termScrollback":"5000"}', 'invalid-settings'], ['{"termScrollback":-1}', 'invalid-settings'], [' '.repeat(65537), 'settings-too-large']]) {
    assert.deepEqual(savedScrollback(() => raw), { value: null, reason });
  }
  assert.deepEqual(savedScrollback(no), { value: null, reason: 'storage-unavailable' });
  const out = terminalDiagnostics({ hostID: 'self', ws: 'w1', id: 't1', pane: fixture(10000).pane,
    settingsScrollback: 20000, saved: savedScrollback(() => '{"termScrollback":5000}') });
  assert.equal(out.savedScrollback, 5000);
  assert.equal(out.settingsScrollback, 20000);
  assert.equal(out.scrollback, 10000);
});

test('missing, released and foreign panes stay untouched and unknown', () => {
  for (const pane of [null, { hostID: 'other', ws: 'w1', id: 't1', get term() { return no(); } },
    { hostID: 'self', ws: 'w2', id: 't1', get term() { return no(); } },
    { hostID: 'self', ws: 'w1', id: 't2', get term() { return no(); } },
    { hostID: 'self', ws: 'w1', id: 't1', released: true, get term() { return no(); } }]) {
    const out = terminalDiagnostics({ hostID: 'self', ws: 'w1', id: 't1', pane, settingsScrollback: 10000, saved: { value: 10000, reason: '' } });
    assert.equal(out.scrollback, null);
    assert.equal(out.normal.length, null);
    assert.equal(out.activeBuffer, null);
    assert.equal(out.unavailableReason, pane?.released ? 'released' : 'pane-not-present');
  }
});

test('production UI handler and host-keyed pool read send only metadata without focus, replay or storage writes', async () => {
  const pool = new TermPool({ release: no });
  pool.add(resourceKey('self', 'terminal', 't1'), fixture(10000).pane);
  pool.add(resourceKey('other', 'terminal', 't1'), { hostID: 'other', ws: 'w1', id: 't1', get term() { return no(); } });
  const lru = [...pool.live()];
  const app = { wsId: 'w1', settings: Object.freeze({ termScrollback: 20000 }) };
  let host = 'self', storageReads = 0;
  const p = pageEvents([{ file: 'uievents.js', names: ['connectUiEvents', 'perform', 'handle'] }], { globals: {
    app, HostScopedSet, savedScrollback, terminalDiagnostics,
    hostFocused: (id) => id === host,
    apiFor: () => ({ uiAck: (ack) => { assert.ok(!JSON.stringify(ack).includes('DO-NOT-EXPORT')); return Promise.resolve(); } }),
    localStorage: { getItem(key) { assert.equal(key, 'loom.settings'); storageReads++; return '{"termScrollback":5000,"secret":"DO-NOT-EXPORT"}'; }, setItem: no },
    shouldReportPresent: () => false, PRESENT_EVERY: 30000, document: { addEventListener() {} }, setInterval: () => 0,
  } });
  // The imported model's default reader runs in this test realm, so pass the
  // same single-key storage boundary through the imported function explicitly.
  const old = globalThis.localStorage;
  globalThis.localStorage = { getItem(key) { assert.equal(key, 'loom.settings'); storageReads++; return '{"termScrollback":5000}'; }, setItem: no };
  try {
    p.connectUiEvents('w1', { diagnosticPane: (id, hostID) => pool.get(resourceKey(hostID, 'terminal', id)),
      diagnosticsVersion: productionDiagnosticsVersion('/js/terminal-diagnostics.js?v=0123456789abcdef01234567'),
      switchWorkspace: no, focusTerminal: no, addTerminal: no });
    const ev = { id: 'request', op: 'terminal.diagnostics', ws: 'w1', targetTerminal: 't1' };
    const out = await p.perform(ev, 'self');
    assert.equal(out.savedScrollback, 5000);
    assert.equal(out.scrollback, 10000);
    assert.equal(out.settingsScrollback, 20000);
    assert.equal(out.moduleVersion, '0123456789abcdef01234567');
    await p.handle(ev, 'self');
    assert.equal(storageReads, 2);
    assert.deepEqual(pool.live(), lru);
    await assert.rejects(p.perform({ ...ev, ws: 'w2' }, 'self'), /当前工作区/);
    host = 'other';
    await assert.rejects(p.perform(ev, 'self'), /另一台主机/);
    assert.equal(storageReads, 2);
  } finally { if (old === undefined) delete globalThis.localStorage; else globalThis.localStorage = old; }
});

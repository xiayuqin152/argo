import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { vaultQuery, vaultCleanupQuery } from '../../js/session-vault-model.js';
import { historyQuery } from '../../js/agent-history-model.js';

function fixture() {
  const writes = [], events = [], errors = [];
  const h = (tag, attrs, text) => ({ tag, ...attrs, text });
  const source = fs.readFileSync(new URL('../../js/session-favorites.js', import.meta.url), 'utf8').replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const apiFor = host => ({ setSessionFavorite: (...args) => new Promise((resolve, reject) => writes.push({ host, args, resolve, reject })) });
  const context = { h, apiFor, bus: { emit: (...event) => events.push(event) }, toastError: (...error) => errors.push(error) };
  vm.runInNewContext(source + '\nthis.button = sessionFavoriteButton; this.identity = favoriteIdentity; this.same = sameFavorite;', context);
  return { ...context, writes, events, errors };
}
const row = { engine: 'claude', id: 'shared', source: 'native-a', favorite: false };
const click = target => ({ currentTarget: target, stopPropagation() {} });

test('favorite filter reaches both history surfaces and unpaged cleanup plans', () => {
  for (const query of [vaultQuery, historyQuery, vaultCleanupQuery]) {
    assert.equal(query({ favorites: true }).favorites, '1');
    assert.equal('favorites' in query({ favorites: false }), false);
  }
  const cleanup = vaultCleanupQuery({ favorites: true, q: 'needle', body: true });
  assert.equal(cleanup.favorites, '1'); assert.equal(cleanup.body, '1');
  assert.equal('limit' in cleanup, false); assert.equal('offset' in cleanup, false);
});

test('morphed handlers disable current DOM and serialize writes across entry points by full identity', async () => {
  const f = fixture(), a = f.button(row, { hostID: 'host-a' });
  const retained = { disabled: false };
  const running = a.onclick(click(retained));
  assert.equal(retained.disabled, true); assert.equal(f.writes.length, 1);
  assert.equal(a.disabled, false, 'fresh node is detached after morph');
  const otherEntry = f.button(row, { hostID: 'host-a' });
  assert.equal(otherEntry.disabled, true);
  await otherEntry.onclick(click({ disabled: false }));
  assert.equal(f.writes.length, 1, 'another entry cannot send a duplicate write');
  assert.deepEqual(f.writes[0].args, ['shared', 'claude', 'native-a', true]);
  f.writes[0].resolve({ favorite: true }); await running;
  assert.equal(retained.disabled, false);
  assert.equal(f.events.filter(([name]) => name === 'session-favorite').length, 1);
  const unstar = f.button({ ...row, favorite: true }, { hostID: 'host-a' });
  const removing = unstar.onclick(click(unstar));
  assert.equal(f.writes[1].args[3], false, 'the next action uses the updated absolute state');
  f.writes[1].resolve({ favorite: false }); await removing;
});

test('host, engine and native source isolate in-flight writes and emitted identity', async () => {
  const f = fixture();
  const variants = [[row, 'host-a'], [row, 'host-b'], [{ ...row, engine: 'codex' }, 'host-a'], [{ ...row, source: 'native-b' }, 'host-a']];
  const buttons = variants.map(([s, hostID]) => f.button(s, { hostID }));
  const tasks = buttons.map(button => button.onclick(click(button)));
  assert.equal(f.writes.length, 4);
  assert.deepEqual(f.writes.map(w => w.host), ['host-a', 'host-b', 'host-a', 'host-a']);
  f.writes.forEach(w => w.resolve({ favorite: true })); await Promise.all(tasks);
  const saved = f.events.filter(([name]) => name === 'session-favorite').map(([, value]) => value);
  assert.equal(saved[0].hostID, 'host-a'); assert.equal(saved[1].hostID, 'host-b');
  assert.equal(f.same(saved[0], saved[2]), false); assert.equal(f.same(saved[0], saved[3]), false);
});

test('a failed save remains retryable and host switching suppresses stale errors', async () => {
  const f = fixture(); let current = true;
  const button = f.button(row, { hostID: 'host-a', isCurrent: () => current });
  const task = button.onclick(click(button)); current = false;
  f.writes[0].reject(new Error('source changed')); await task;
  assert.equal(button.disabled, false); assert.equal(f.errors.length, 0);
  assert.equal(f.events.some(([name]) => name === 'session-favorite'), false);
  const retry = f.button(row, { hostID: 'host-a' }); const retried = retry.onclick(click(retry));
  f.writes[1].reject(new Error('disk full')); await retried;
  assert.equal(f.errors.length, 1); assert.equal(retry.disabled, false);
});

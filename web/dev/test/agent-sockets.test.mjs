// M3: a background host's Agent socket may reconnect; only the focused host's
// reconnect may reload the page's workspace/terminal area.
// node --test web/dev/test/agent-sockets.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { reconnectAffectsPage } from '../../js/agent-sockets-model.js';

const A = '00000000-0000-0000-0000-00000000000a';
const B = '00000000-0000-0000-0000-00000000000b';

test('a reconnect on a host the page left does not resync the page', () => {
  assert.equal(reconnectAffectsPage(A, B), false, 'host A reconnecting while B is focused is background noise');
  assert.equal(reconnectAffectsPage(B, B), true, 'the focused host reconnecting is the page\'s business');
  assert.equal(reconnectAffectsPage('', B), false, 'a message without a host cannot be attributed');
  assert.equal(reconnectAffectsPage(undefined, undefined), false);
});

test('continuous Agent events get bounded per-workspace refreshes without losing the tail', () => {
  execFileSync(process.execPath, ['--experimental-vm-modules', fileURLToPath(new URL('./agents-refresh.vm.mjs', import.meta.url))], { timeout: 10000, stdio: 'pipe' });
});

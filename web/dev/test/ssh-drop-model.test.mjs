// FT66-02: when to offer 「重新连接」 and what it types.
import test from 'node:test';
import assert from 'node:assert/strict';
import { sshDrop, stillDropped, reconnectInput, latestCommand } from '../../js/ssh-drop-model.js';

const T0 = Date.parse('2026-11-06T10:00:00Z');
const iso = (ms) => new Date(T0 + ms).toISOString();
const ended = { via: 'ssh', host: 'ppe', target: 'u@ppe', line: 'ssh u@ppe', seenAt: iso(60_000) };
const info = (o = {}) => ({ alive: true, remoteEnded: ended, ...o });
const block = (seq, o = {}) => ({ seq, state: 'done', exit: 255, started: iso(1000), durationMs: 120_000, ...o });

test('a session seen alive inside a block that ended 255 is offered', () => {
  const d = sshDrop(info(), [block(1), { seq: 2, state: 'prompt' }]);
  assert.deepEqual(d, { host: 'ppe', target: 'u@ppe', line: 'ssh u@ppe', key: `${ended.seenAt}|1` });
});

test('no offer: other exits, a newer command, a live session, no line, not ssh, closed', () => {
  for (const [name, i, blocks, opts] of [
    ['exit 0', info(), [block(1, { exit: 0 })]],
    ['exit 130 (^C)', info(), [block(1, { exit: 130 })]],
    ['still running', info(), [block(1, { state: 'running', exit: undefined })]],
    ['newer command', info(), [block(1), block(2, { exit: 0, started: iso(200_000) })]],
    ['live session again', info({ remote: { via: 'ssh', host: 'ppe' } }), [block(1)]],
    ['block before the session was seen', info(), [block(1, { started: iso(0), durationMs: 5000 })]],
    ['no rebuildable line', info({ remoteEnded: { ...ended, line: '' } }), [block(1)]],
    ['kubectl exec', info({ remoteEnded: { ...ended, via: 'kubectl' } }), [block(1)]],
    ['terminal exited', info({ alive: false }), [block(1)]],
    ['dismissed', info(), [block(1)], { dismissed: `${ended.seenAt}|1` }],
  ]) assert.equal(sshDrop(i, blocks, opts), null, name);
});

test('a retry that fails at once (never seen alive) is offered again by block order', () => {
  const retry = block(2, { started: iso(300_200), durationMs: 40 });
  const opts = { retriedAfter: 1, dismissed: `${ended.seenAt}|1` };
  assert.equal(sshDrop(info(), [block(1), retry], opts).key, `${ended.seenAt}|2`);
  assert.equal(sshDrop(info(), [block(1), retry], { dismissed: opts.dismissed }), null, 'without the retry mark the old seenAt does not cover it');
  const later = block(3, { started: iso(400_000), durationMs: 40 });
  assert.equal(sshDrop(info(), [block(1), retry, later], opts), null, 'a later 255 of the user\'s own is not the retry');
});

test('the click types only while the shown drop is still the state', () => {
  const shown = sshDrop(info(), [block(1)]).key;
  assert.equal(stillDropped(shown, info(), [block(1)]), true);
  // Changed between showing and clicking: reconnected elsewhere, or another command ran.
  assert.equal(stillDropped(shown, info({ remote: { via: 'ssh', host: 'ppe' } }), [block(1)]), false);
  assert.equal(stillDropped(shown, info(), [block(1), block(2, { exit: 0, started: iso(200_000) })]), false);
});

test('the typed text clears the line first and ends with Enter', () => {
  assert.equal(reconnectInput("ssh 'a b'"), "\x05\x15ssh 'a b'\r");
  assert.equal(latestCommand([{ seq: 5, state: 'prompt' }, block(4)]).seq, 4);
});

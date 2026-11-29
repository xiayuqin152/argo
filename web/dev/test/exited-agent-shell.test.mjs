import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { endReason } from '../../js/end-reason-model.js';

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const start = source.indexOf('function canOpenExitedAgentShell('), end = source.indexOf('async function openExitedAgentShell(', start);
assert.ok(start >= 0 && end > start);
const canOpen = vm.runInNewContext(source.slice(start, end) + '\ncanOpenExitedAgentShell', { endReason });
const pane = (card = {}, info = {}) => ({ id: 'old-terminal', agent: { run: 'run-a' }, info: { alive: false, ...info }, card: () => ({ terminal: 'old-terminal', endReason: 'exit', exitCode: 0, ...card }) });

test('an exited CLI offers an ordinary shell for normal, failed and signal exits', async t => {
  for (const [reason, code] of [['exit', 0], ['exit', 7], ['signal:2', 130], ['signal:15', 143], ['signal:9', 137], ['oom', 137]]) {
    await t.test(`${reason}/${code}`, () => assert.equal(canOpen(pane({ endReason: reason, exitCode: code })), true));
  }
});

test('intentional stops, daemon loss and unknown reasons offer no shell recovery', () => {
  for (const reason of ['user_close', 'user_restart', 'hangup', 'ptyd_restart', 'ptyd_lost', '', 'unknown', 'signal', 'signal:', 'signal:-2', 'signal:2extra']) {
    assert.equal(canOpen(pane({ endReason: reason, exitCode: 129 })), false, reason);
  }
});

test('shell recovery requires a dead PTY, its current Agent card and an integer exit code', () => {
  assert.equal(canOpen(pane({}, { alive: true })), false);
  assert.equal(canOpen(pane({}, { alive: undefined })), false);
  assert.equal(canOpen(pane({ terminal: 'restarted-terminal' })), false);
  for (const exitCode of [undefined, null, '0', 0.5, NaN]) assert.equal(canOpen(pane({ exitCode })), false, String(exitCode));
  assert.equal(canOpen({ ...pane(), agent: null }), false);
  assert.equal(canOpen({ ...pane(), card: () => null }), false);
  assert.equal(canOpen(null), false);
});

import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { execFile, spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { runNodeTests } from './support/node-test-child.mjs';

const swiftc = process.env.LOOM_TEST_SWIFTC || (process.platform === 'darwin' ? '/usr/bin/swiftc' : '');
const skip = !swiftc && 'set LOOM_TEST_SWIFTC to run the native Swift cancellation scenarios';
const inC1 = process.platform === 'linux' && process.getuid() !== 0
  && fs.readFileSync('/proc/1/cmdline', 'utf8').includes('namespace-wait.py');

test('browser crash recovery stops with its command or original page owner',
  { skip, timeout: process.platform === 'darwin' ? 75_000 : 40_000 }, async () => {
    if (process.platform === 'darwin') {
      const child = await new Promise(resolve => {
        // The detached owner retains this pipe as a lifeline, including if
        // this test worker is KILLed. It owns the runner's private group.
        const proc = execFile('/usr/bin/python3', [
          fileURLToPath(new URL('./fixtures/browser-crash-recovery-darwin.py', import.meta.url)),
          process.execPath, fileURLToPath(new URL('./fixtures/browser-crash-recovery.mjs', import.meta.url)),
        ], { detached: true, encoding: 'utf8', maxBuffer: 1 << 20 }, (error, stdout, stderr) => {
          resolve({ error, stdout, stderr, status: proc.exitCode, signal: proc.signalCode });
        });
      });
      process.stdout.write(child.stdout || ''); process.stderr.write(child.stderr || '');
      assert.ifError(child.error);
      assert.equal(child.signal, null);
      assert.equal(child.status, 0);
      const receipt = child.stdout.match(/^# native-recovery-owner (.+)$/m);
      assert.ok(receipt, 'Darwin owner must finish cleanup');
      assert.deepEqual(JSON.parse(receipt[1]).errors, []);
      assert.match(child.stdout, /^ok 1 - native browser crash recovery scenarios$/m);
      assert.match(child.stdout, /^# skipped 0$/m);
      return;
    }
    await runNodeTests(['--test', '--test-concurrency=1',
      fileURLToPath(new URL('./fixtures/browser-crash-recovery.mjs', import.meta.url))],
    { timeout: 30_000, expectedNames: ['native browser crash recovery scenarios'] });
  });

test('native recovery helper closes its descendants before removing the build directory',
  { skip: !inC1 && 'requires the private Linux C1 namespace', timeout: 60_000 }, () => {
    const run = spawnSync('/usr/bin/python3', [
      fileURLToPath(new URL('./fixtures/browser-crash-recovery-lifecycle.py', import.meta.url)),
      fileURLToPath(import.meta.url),
    ], { encoding: 'utf8', timeout: 55_000 });
    process.stdout.write(run.stdout || ''); process.stderr.write(run.stderr || '');
    assert.ifError(run.error);
    assert.equal(run.signal, null);
    assert.equal(run.status, 0);
    assert.match(run.stdout, /native helper lifecycle controls passed/);
  });

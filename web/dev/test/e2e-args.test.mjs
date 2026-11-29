// The shared e2e cleanup must identify a run by its private XDG state marker,
// not by argv[0]: scripts share the same --loomd path under concurrency.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { hostBusy, hostCounters, killOwned, recordOwned, stopOwned } from '../e2e-args.mjs';
import { killStarted, processStart } from '../cdp.mjs';

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

test('recordOwned and killOwned only touch processes with this run marker', async () => {
  const dirA = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-e2e-args-a-'));
  const dirB = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-e2e-args-b-'));
  const start = (dir, seconds) => spawn('sleep', [String(seconds)], {
    env: { ...process.env, XDG_STATE_HOME: dir }, stdio: 'ignore',
  });
  const a = start(dirA, 30);
  const b = start(dirB, 30);
  try {
    await sleep(50);
    const ownedA = recordOwned({ XDG_STATE_HOME: dirA });
    assert.ok(ownedA.has(a.pid), 'the run-marked process is owned');
    assert.ok(!ownedA.has(b.pid), 'another private state dir is not owned');
    assert.ok(ownedA.get(a.pid), 'the process start time is recorded');

    const aExit = once(a, 'exit');
    killOwned(ownedA, { XDG_STATE_HOME: dirA });
    await aExit;
    assert.equal(b.exitCode, null, 'a shared binary from another run stays alive');
    assert.equal(b.signalCode, null);

    const ownedB = recordOwned({ XDG_STATE_HOME: dirB });
    assert.deepEqual([...ownedB.keys()], [b.pid]);
    const bExit = once(b, 'exit');
    await stopOwned(ownedB, { XDG_STATE_HOME: dirB }, { graceMs: 20 });
    await bExit;
  } finally {
    for (const child of [a, b]) { try { child.kill('SIGKILL'); } catch { /* gone */ } }
    fs.rmSync(dirA, { recursive: true, force: true });
    fs.rmSync(dirB, { recursive: true, force: true });
  }
});

test('killStarted never signals a live process whose start token does not match', async () => {
  const child = spawn('sleep', ['30'], { stdio: 'ignore', detached: true });
  try {
    await sleep(50);
    const start = processStart(child.pid);
    assert.ok(start);
    assert.equal(killStarted(child.pid, 'not-the-start-token', 'SIGKILL', { group: true }), false);
    await sleep(50);
    assert.equal(child.exitCode, null, 'a stale token cannot kill a reused/live PID');
    assert.equal(killStarted(child.pid, start, 'SIGKILL', { group: true }), true);
    await once(child, 'exit');
  } finally {
    try { child.kill('SIGKILL'); } catch { /* gone */ }
  }
});

test('hostBusy is the busy share between two CPU readings, idle including iowait', () => {
  const at = (total, idle) => ({ total, idle, memUsedPercent: 10 });
  assert.equal(hostBusy(at(1000, 400), at(1200, 500)), 50);
  assert.equal(hostBusy(at(1000, 400), at(1100, 500)), 0);
  assert.equal(hostBusy(at(1000, 400), at(1000, 400)), null, 'counters that did not advance are unknown, not 0%');
  assert.equal(hostBusy(null, at(1200, 500)), null);
});

test('hostCounters reads this host once /proc exists', { skip: !fs.existsSync('/proc/stat') }, () => {
  const a = hostCounters();
  assert.ok(a && a.total > 0 && a.idle >= 0 && a.memUsedPercent > 0 && a.memUsedPercent < 100);
  const busy = hostBusy(a, hostCounters());
  assert.ok(busy === null || (busy >= 0 && busy <= 100), `busy ${busy}`);
});

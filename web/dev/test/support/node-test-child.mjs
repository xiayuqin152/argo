import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { execFile } from 'node:child_process';
import { fileURLToPath } from 'node:url';

// Only for independent `node --test` runners, not ordinary Node scripts.
export async function runNodeTests(args, { timeout, expectedNames }) {
  // Node marks file workers with child-v8. Inheriting it makes a second
  // runner skip its files and exit 0; keep the parent worker's env intact.
  const { NODE_TEST_CONTEXT, ...env } = process.env;
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'node-test-child-owner-'));
  // Give the existing resource owner a unique scope. Inherited suite markers
  // must never make a wrapper clean up a sibling's runner or private HOME.
  for (const key of Object.keys(env)) if (key.startsWith('ARGO_E2E_')) delete env[key];
  for (const [key, dir] of Object.entries({ HOME: 'home', XDG_STATE_HOME: 'state', XDG_CONFIG_HOME: 'config',
    XDG_DATA_HOME: 'data', XDG_CACHE_HOME: 'cache', XDG_RUNTIME_DIR: 'run' })) {
    env[key] = path.join(root, dir); fs.mkdirSync(env[key], { mode: 0o700 });
  }
  env.ARGO_E2E_SUITE_ROOT = root; // keep startup tool allocation inside the owned root
  const owner = fileURLToPath(new URL('../../test-resources.mjs', import.meta.url));
  let child;
  try {
    child = await new Promise(resolve => {
      // stdin remains open until the wrapper exits, including SIGKILL; the
      // owner uses EOF plus its existing watcher to TERM, escalate and Wait.
      const proc = execFile(process.execPath, [owner, '--run-child', String(timeout / 1000),
        process.execPath, '--test-reporter=tap', ...args], { env, encoding: 'utf8' }, (error, stdout, stderr) => {
        resolve({ error, stdout, stderr, status: proc.exitCode, signal: proc.signalCode });
      });
    });
  } finally { fs.rmSync(root, { recursive: true, force: true }); }
  if (child.stdout) process.stdout.write(child.stdout);
  if (child.stderr) process.stderr.write(child.stderr);
  if (child.error && child.error.code !== child.status) throw child.error;
  assert.equal(child.signal, null, `child test runner terminated by ${child.signal}`);
  const resultLine = child.stdout.match(/^# child-runner-result (.+)$/m);
  assert.ok(resultLine, 'child resource owner did not complete cleanup');
  const result = JSON.parse(resultLine[1]);
  if (result.timedOut) throw Object.assign(new Error(`child test runner timed out after ${timeout}ms`), { code: 'ETIMEDOUT' });
  assert.equal(result.exit.signal, null, `child test runner terminated by ${result.exit.signal}`);
  assert.equal(child.status, 0, 'child test runner must pass');

  // Node counts even an empty file as one passing test. Require completed,
  // named leaves as well as a clean summary, never merely a nonzero count.
  const passed = [...child.stdout.matchAll(/^ok \d+ - (.+)$/gm)].map(match => match[1]);
  assert.ok(expectedNames.length > 0, 'declare the child leaves that must execute');
  for (const name of expectedNames) {
    assert.ok(passed.includes(name), `child test runner did not complete leaf: ${name}`);
  }
  for (const field of ['fail', 'cancelled', 'skipped', 'todo']) {
    assert.match(child.stdout, new RegExp(`^# ${field} 0$`, 'm'), `unexpected child ${field}`);
  }
  assert.match(child.stdout, /^# tests [1-9]\d*$/m, 'child test summary is missing');
  return child;
}

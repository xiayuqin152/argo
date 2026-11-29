import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

test('independent Node test children execute named leaves and propagate unsuccessful completion', async t => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'node-test-child-'));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const helper = new URL('./support/node-test-child.mjs', import.meta.url).href;
  const driver = path.join(root, 'driver.mjs');
  fs.writeFileSync(driver, `import assert from 'node:assert/strict';
    import { runNodeTests } from ${JSON.stringify(helper)};
    const before = { ...process.env };
    try { await runNodeTests(JSON.parse(process.argv[2]), JSON.parse(process.argv[3])); }
    finally { assert.deepEqual({ ...process.env }, before); console.log('parent environment unchanged'); }
  `);
  const fixture = (name, body) => {
    const file = path.join(root, name + '.mjs');
    fs.writeFileSync(file, body);
    return file;
  };
  const knownName = 'known child leaf';
  const leaf = body => `import test from 'node:test'; import assert from 'node:assert/strict';
    console.log('sentinel loaded'); test(${JSON.stringify(knownName)}, ${body});`;
  const pass = fixture('pass', leaf(`() => { console.log('sentinel body'); assert.equal(2 + 2, 4); }`));
  const args = file => ['--test', '--test-concurrency=1', file];
  const options = { timeout: 2500, expectedNames: [knownName] };
  const check = (name, argv, expectedExit, pattern, extra = {}) => {
    // An ordinary script preserves the worker marker up to the helper boundary.
    // Each --test child and this directly owned driver are synchronously waited.
    const run = spawnSync(process.execPath, [driver, JSON.stringify(argv), JSON.stringify({ ...options, ...extra })], {
      encoding: 'utf8', timeout: 6000,
    });
    process.stdout.write(`control ${name}: raw exit=${run.status} signal=${run.signal}\n${run.stdout}${run.stderr}`);
    assert.ifError(run.error);
    assert.equal(run.signal, null);
    assert.equal(run.status, expectedExit);
    assert.match(run.stdout, /parent environment unchanged/);
    assert.match(run.stdout + run.stderr, pattern);
    return run;
  };

  await t.test('inherited worker marker reproduces skipped loading and stays on the parent', () => {
    assert.equal(process.env.NODE_TEST_CONTEXT, 'child-v8');
    const before = { ...process.env };
    const run = spawnSync(process.execPath, args(pass), { encoding: 'utf8', timeout: 2500 });
    process.stdout.write(`control inherited: raw exit=${run.status}\n${run.stdout}${run.stderr}`);
    assert.ifError(run.error);
    assert.equal(run.status, 0);
    assert.match(run.stderr, /run\(\) is being called recursively/);
    assert.doesNotMatch(run.stdout, /sentinel (loaded|body)/);
    assert.deepEqual({ ...process.env }, before);
  });
  await t.test('a known successful leaf executes under inherited pollution', () => {
    const run = check('pass', args(pass), 0, /^ok 1 - known child leaf$/m);
    assert.match(run.stdout, /sentinel loaded/);
    assert.match(run.stdout, /sentinel body/);
  });
  await t.test('a loaded failing leaf gives its caller a nonzero exit and readable TAP', () => {
    const fail = fixture('fail', leaf(`() => { console.log('sentinel failing body'); assert.fail('expected sentinel failure'); }`));
    const run = check('fail', args(fail), 1, /^not ok 1 - known child leaf$/m);
    assert.match(run.stdout, /sentinel loaded/);
    assert.match(run.stdout, /sentinel failing body/);
    assert.match(run.stdout, /^# fail 1$/m);
    assert.match(run.stderr, /child test runner must pass/);
  });
  await t.test('empty and wrong passing targets cannot satisfy the expected leaf', () => {
    check('empty', args(fixture('empty', '')), 1, /did not complete leaf: known child leaf/);
    check('wrong', args(fixture('wrong', "import test from 'node:test'; test('other leaf', () => {});")), 1,
      /did not complete leaf: known child leaf/);
  });
  await t.test('skip and todo cannot count as completing a required leaf', () => {
    for (const directive of ['skip', 'todo']) {
      check(directive, args(fixture(directive, `import test from 'node:test'; test(${JSON.stringify(knownName)}, { ${directive}: true }, () => {});`)),
        1, /did not complete leaf: known child leaf/);
    }
  });
  await t.test('unexpected skips after a completed required leaf are rejected', () => {
    check('extra-skip', args(fixture('extra-skip', leaf("() => {}") + "test('extra leaf', { skip: true }, () => {});")),
      1, /unexpected child skipped/);
  });
  await t.test('cancellation propagates instead of accepting an incomplete leaf', () => {
    check('cancel', args(fixture('cancel', leaf('async () => new Promise(() => {})'))), 1, /^# cancelled 1$/m);
  });
  await t.test('direct runner signals and timeout errors propagate after Wait', () => {
    // Exercise the process boundary directly, without creating a runner worker
    // that would outlive its killed parent. Product calls retain their --test flags.
    check('signal', [fixture('signal', "process.kill(process.pid, 'SIGTERM');")], 1,
      /child test runner terminated by SIGTERM/);
    check('timeout', [fixture('timeout', 'setTimeout(() => {}, 60000);')], 1,
      /ETIMEDOUT/, { timeout: 750 });
  });
});

test('owned child runners close real workers on host exit and escalate ignored TERM', { timeout: 60000 }, (t) => {
  let pid1 = '';
  try { pid1 = fs.readFileSync('/proc/1/cmdline', 'utf8'); } catch {}
  if (!pid1.includes('namespace-wait.py')) {
    t.skip('C1 PID namespace required');
    return;
  }
  const probe = fileURLToPath(new URL('./fixtures/node-test-child-lifecycle.py', import.meta.url));
  const helper = fileURLToPath(new URL('./support/node-test-child.mjs', import.meta.url));
  const run = spawnSync('/usr/bin/python3', [probe, helper], { encoding: 'utf8', timeout: 55000 });
  process.stdout.write(run.stdout || ''); process.stderr.write(run.stderr || '');
  assert.ifError(run.error);
  assert.equal(run.signal, null);
  assert.equal(run.status, 0);
  assert.match(run.stdout, /real-worker lifecycle controls passed/);
});

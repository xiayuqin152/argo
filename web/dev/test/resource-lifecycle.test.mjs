import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { disposeAll, processIdentity, signalIdentity, recordOwned, killOwned } from '../test-resources.mjs';

const fixture = fileURLToPath(new URL('./fixtures/resource-owner.mjs', import.meta.url));
const runner = fileURLToPath(new URL('../test-resources.mjs', import.meta.url));
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
const same = (a, b) => Boolean(a && b && a.pid === b.pid && a.uid === b.uid && a.start === b.start && a.boot === b.boot);
async function waitFor(read, message) {
  for (const deadline = Date.now() + 15000; ; await sleep(20)) {
    const result = read();
    if (result) return result;
    if (Date.now() > deadline) throw new Error(message);
  }
}
function json(file) { return fs.existsSync(file) ? JSON.parse(fs.readFileSync(file, 'utf8')) : null; }
function start(command, env) {
  const child = spawn(command[0], command.slice(1), { env, stdio: ['ignore', 'pipe', 'pipe'] });
  const identity = processIdentity(child.pid);
  let output = '';
  child.stdout.on('data', b => { output += b; }); child.stderr.on('data', b => { output += b; });
  const wait = new Promise((resolve, reject) => { child.once('error', reject); child.once('exit', (code, signal) => resolve({ code, signal })); });
  return { child, identity, wait, output: () => output };
}

test('every disposer is awaited even when an earlier close throws', async () => {
  const order = [];
  await assert.rejects(disposeAll([
    async () => { await sleep(1); order.push('browser'); throw new Error('close failed'); },
    async () => { await sleep(1); order.push('daemon'); },
    () => order.push('HOME'),
  ]), /test resource disposal failed/);
  assert.deepEqual(order, ['browser', 'daemon', 'HOME']);
});

test('runner cleanup uses the exact run marker and waits for its captured processes', async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-resource-run-'));
  const near = dir + '-near'; fs.mkdirSync(near, { mode: 0o700 });
  const a = start(['sleep','60'], { ...process.env, ARGO_E2E_RUN: dir });
  const b = start(['sleep','60'], { ...process.env, ARGO_E2E_RUN: near });
  try {
    const cleanup = start([process.execPath, runner, '--cleanup-run', dir], process.env);
    assert.equal((await cleanup.wait).code, 0, cleanup.output());
    await a.wait;
    assert.equal(processIdentity(a.identity.pid), null);
    assert.deepEqual(processIdentity(b.identity.pid), b.identity, 'a run marker with a suffix is a different owner');
  } finally {
    signalIdentity(a.identity,'SIGKILL');signalIdentity(b.identity,'SIGKILL');
    await Promise.all([a.wait,b.wait]);
    fs.rmSync(dir,{recursive:true,force:true});fs.rmSync(near,{recursive:true,force:true});
  }
});

test('private resources survive no exit path and leave concurrent fixtures untouched', async t => {
  const modes = process.env.ARGO_RESOURCE_EXIT_CASE ? [process.env.ARGO_RESOURCE_EXIT_CASE] : ['normal', 'registry-temp', 'assertion', 'initialization', 'close-error', 'browser-init', 'TERM', 'KILL', 'timeout', 'runner-cancel'];
  for (const mode of modes) {
    await t.test(mode, async () => {
      const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-resource-case-'));
      const receipt = path.join(dir, 'exit.json');
      const env = { ...process.env, ARGO_E2E_RESOURCE_RECEIPT: receipt };
      delete env.ARGO_E2E_RUN;
      if (mode === 'browser-init') {
        const fake = path.join(dir, 'fake-chrome');
        fs.writeFileSync(fake, `#!/usr/bin/env node
import fs from 'node:fs';import http from 'node:http';import path from 'node:path';import {spawn} from 'node:child_process';
const port=Number(process.argv.find(a=>a.startsWith('--remote-debugging-port=')).split('=')[1]);
const profile=process.argv.find(a=>a.startsWith('--user-data-dir=')).split('=')[1];
const renderer=spawn(process.execPath,['-e','setInterval(()=>{},1000)'],{env:{},detached:true,stdio:'ignore'});renderer.unref();
const fields=fs.readFileSync('/proc/'+renderer.pid+'/stat','utf8').split(') ').at(-1).trim().split(/\\s+/);
fs.writeFileSync(path.join(profile,'renderer.json'),JSON.stringify({pid:renderer.pid,uid:process.getuid(),start:fields[19],boot:fs.readFileSync('/proc/sys/kernel/random/boot_id','utf8').trim(),ppid:Number(fields[1]),pgid:Number(fields[2])}));
fs.writeFileSync(path.join(profile,'port'),String(port));
http.createServer((req,res)=>{res.setHeader('content-type','application/json');res.end(req.url==='/json/list'?'[]':'{}')}).listen(port,'127.0.0.1');
`, { mode: 0o700 });
        // Node treats an extensionless file as CommonJS; make the fake an
        // executable shell that selects the module loader explicitly.
        fs.renameSync(fake, fake + '.mjs');
        fs.writeFileSync(fake, `#!/bin/sh\nexec /usr/bin/env -i '${process.execPath}' '${fake}.mjs' "$@"\n`, { mode: 0o700 });
        env.LOOM_CHROME = fake;
      }
      const underRunner = ['timeout', 'runner-cancel'].includes(mode);
      if (underRunner) {
        const root = path.join(dir, 'runner'); fs.mkdirSync(root, { mode: 0o700 });
        Object.assign(env, { HOME: root, XDG_STATE_HOME: path.join(root, 'state'), XDG_CONFIG_HOME: path.join(root, 'config'), XDG_DATA_HOME: path.join(root, 'data'), XDG_CACHE_HOME: path.join(root, 'cache'), XDG_RUNTIME_DIR: path.join(root, 'run') });
      }
      const caseMode = ['TERM', 'KILL', 'timeout', 'runner-cancel'].includes(mode) ? 'hang' : mode;
      const command = underRunner ? [process.execPath, runner, '--run', '5', process.execPath, fixture, caseMode, dir] : [process.execPath, fixture, caseMode, dir];
      const owner = start(command, env);
      let ready, other;
      try {
        ready = await waitFor(() => json(path.join(dir, 'ready.json')), `fixture failed before ready: ${owner.output()}`);
        assert.equal(ready.phase, 'resources-ready', 'initialization must succeed before any exit-path assertion');
        const near = path.join(dir, 'fixture-near'); fs.mkdirSync(near, { mode: 0o700 });
        other = start(['sleep', '60'], { ...process.env, XDG_STATE_HOME: near });
        const current = recordOwned({ XDG_STATE_HOME: near });
        assert.ok(current.has(other.identity.pid));
        const wrong = new Map(current);
        wrong.set(other.identity.pid, { ...other.identity, start: 'reused-pid' });
        assert.deepEqual(killOwned(wrong, { XDG_STATE_HOME: near }, 'SIGKILL'), []);
        for (const edit of [{ uid: other.identity.uid + 1 }, { boot: 'another-boot' }]) {
          assert.equal(signalIdentity({ ...other.identity, ...edit }, 'SIGKILL'), false);
        }
        if (mode === 'TERM' || mode === 'runner-cancel') signalIdentity(owner.identity, 'SIGTERM');
        if (mode === 'KILL') signalIdentity(owner.identity, 'SIGKILL');
        const status = await owner.wait;
        if (['normal', 'registry-temp'].includes(mode)) assert.equal(status.code, 0, owner.output());
        else assert.notEqual(status.code, 0, owner.output());
        if (mode === 'timeout') assert.equal(status.code, 124, owner.output());
        if (mode === 'browser-init') assert.match(owner.output(), /Chrome 没有可用的 page 调试目标/);
        if (mode === 'close-error') {
          assert.match(owner.output(), /injected close failure/);
          assert.equal(fs.readFileSync(path.join(dir, 'later-disposer'), 'utf8'), 'closed');
        }
        const report = await waitFor(() => json(receipt), 'external watcher did not publish an exit receipt');
        assert.deepEqual(report.errors, [], owner.output());
        await waitFor(() => !same(processIdentity(report.watcher.pid), report.watcher), 'resource watcher stayed alive after publishing its receipt');
        for (const identity of ready.processes) {
          assert.equal(same(processIdentity(identity.pid), identity), false, `registered fake process left alive: ${JSON.stringify(identity)}`);
        }
        assert.equal(fs.existsSync(ready.base), false, 'private HOME is removed after its processes exit');
        assert.equal(fs.existsSync(ready.tools), false, 'the private CLI isolation tools directory is also reclaimed');
        if (ready.profile) assert.equal(fs.existsSync(ready.profile), false, 'partly initialized Chrome profile is removed');
        assert.deepEqual(processIdentity(other.identity.pid), other.identity, 'another fixture/approximate marker stays alive');
      } finally {
        signalIdentity(owner.identity, 'SIGKILL'); await owner.wait;
        for (const identity of ready?.processes || []) signalIdentity(identity, 'SIGKILL');
        await waitFor(() => (ready?.processes || []).every(identity => !same(processIdentity(identity.pid), identity)), 'verification cleanup left fake children alive');
        if (other) { signalIdentity(other.identity, 'SIGKILL'); await other.wait; }
        fs.rmSync(dir, { recursive: true, force: true });
      }
    });
  }
});

import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { processIdentity, signalIdentity, disposeAll } from '../test-resources.mjs';

const runner = fileURLToPath(new URL('../run-e2e.sh', import.meta.url));
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
const same = (a, b) => a && b && a.pid === b.pid && a.uid === b.uid && a.start === b.start && a.boot === b.boot;
const exists = file => { try { fs.lstatSync(file); return true; } catch (error) { if (error.code === 'ENOENT') return false; throw error; } };
const json = file => fs.existsSync(file) ? JSON.parse(fs.readFileSync(file, 'utf8')) : null;
async function until(read, message) {
  for (const deadline = Date.now() + 45000; ; await sleep(25)) {
    const result = read();
    if (result) return result;
    if (Date.now() > deadline) throw new Error(message);
  }
}
function descendants(owner) {
  const all = new Map(fs.readdirSync('/proc').map(name => processIdentity(Number(name))).filter(Boolean).map(identity => [identity.pid, identity]));
  const found = new Map([[owner.pid, owner]]);
  let added;
  do {
    added = false;
    for (const identity of all.values()) if (!found.has(identity.pid) && same(found.get(identity.ppid), all.get(identity.ppid))) {
      found.set(identity.pid, identity); added = true;
    }
  } while (added);
  return [...found.values()];
}

test('the Bash suite awaits resources on success, timeout and cancellation', { timeout: 180000 }, async t => {
  for (const mode of ['normal', 'queued', 'startup-KILL', 'TERM', 'KILL', 'timeout']) await t.test(mode, async st => {
    if (st.signal.aborted) return;
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-resource-suite-'));
    const fake = path.join(dir, 'fake-argo');
    fs.writeFileSync(fake, '#!/bin/sh\nexit 0\n', { mode: 0o700 });
    const env = { ...process.env, TMPDIR: dir, E2E_LOGDIR: path.join(dir, 'logs'), E2E_TIMEOUT: mode === 'timeout' ? '8' : '90', LOOM_CHROME: fake };
    for (const key of ['ARGO_E2E_RUN', 'ARGO_E2E_SUITE_RUN', 'ARGO_E2E_REGISTRY', 'ARGO_E2E_SUITE_OWNER', 'ARGO_E2E_SUITE_ROOT', 'ARGO_E2E_SUITE_PORT_CHUNK', 'ARGO_E2E_HARNESS_COPY', 'ARGO_E2E_SOURCE_DIR', 'ARGO_E2E_RESOURCE_RECEIPT', 'NODE_TEST_CONTEXT']) delete env[key];
    if (!['normal', 'queued', 'startup-KILL'].includes(mode)) env.ARGO_RESOURCE_RUNNER_PROBE = dir;
    const probe = path.join(dir, 'parallel.mjs');
    if (mode === 'queued') fs.writeFileSync(probe, `
import {spawn} from 'node:child_process';import {once} from 'node:events';
import {trackTestEnv,registerProcess} from '${new URL('../test-resources.mjs', import.meta.url).href}';
trackTestEnv(process.env);
const child=spawn(process.execPath,['-e','setTimeout(()=>{},100)'],{env:process.env,stdio:'ignore',detached:true});
registerProcess(child,process.env);await once(child,'exit');
`);
    const command = mode === 'queued' ? ['-j1', probe, probe, probe] : ['-j1', 'e2e-resource-lifecycle.mjs'];
    const child = spawn('bash', [runner, '--loomd', fake, ...command], { env, stdio: ['ignore', 'pipe', 'pipe'] });
    const owner = processIdentity(child.pid);
    const exited = new Promise((resolve, reject) => { child.once('error', reject); child.once('exit', (code, signal) => resolve({ code, signal })); });
    let output = '', captured = [], paths = [];
    child.stdout.on('data', b => { output += b; }); child.stderr.on('data', b => { output += b; });
    const abort = () => { if (same(owner, processIdentity(owner.pid))) { captured = descendants(owner); signalIdentity(owner, 'SIGKILL'); } };
    st.signal.addEventListener('abort', abort, { once: true });
    try {
      const suite = await until(() => {
        if (!same(owner, processIdentity(owner.pid))) throw new Error('suite exited before watcher registration: ' + output);
        const args = fs.readFileSync(`/proc/${owner.pid}/cmdline`, 'utf8').split('\0');
        if (!args[1]?.endsWith('/runner.sh')) return null;
        const root = path.dirname(args[1]), journal = json(path.join(root, 'owner.json'));
        if (!same(journal, owner)) return null;
        const registered = json(path.join(root, 'watchers', `${owner.pid}-${owner.start}.json`));
        return registered?.watcher ? { root, journal } : null;
      }, 'suite watcher never registered: ' + output);
      paths = [suite.root];
      captured = descendants(owner);
      if (mode === 'startup-KILL') assert.ok(signalIdentity(owner, 'SIGKILL'));
      else if (!['normal', 'queued'].includes(mode)) {
        const ready = await until(() => json(path.join(dir, 'ready.json')), 'suite failed before fake resources were ready: ' + output);
        assert.equal(ready.phase, 'resources-ready');
        captured = descendants(owner);
        for (const identity of ready.processes) if (!captured.some(known => same(known, identity))) captured.push(identity);
        const journal = json(path.join(suite.root, 'owner.json'));
        paths.push(...(journal.suiteClaims || []).filter(claim => {
          try { return fs.readlinkSync(claim.lock) === claim.target; } catch (error) { if (error.code === 'ENOENT') return false; throw error; }
        }).map(claim => claim.lock));
        if (mode !== 'timeout') assert.ok(signalIdentity(owner, mode === 'KILL' ? 'SIGKILL' : 'SIGTERM'));
      }
      const status = await exited;
      if (['normal', 'queued'].includes(mode)) {
        const suiteLogs = fs.existsSync(path.join(dir, 'logs')) ? fs.readdirSync(path.join(dir, 'logs')).map(name => path.join(dir, 'logs', name)) : [];
        const log = path.join(suiteLogs[0] || dir, 'e2e-resource-lifecycle-0.log');
        assert.equal(status.code, 0, output + (fs.existsSync(log) ? fs.readFileSync(log, 'utf8') : ''));
      }
      else assert.notEqual(status.code, 0, output);
      if (mode === 'queued') assert.match(output, /PASS=3 FAIL=0/);
      if (mode === 'timeout') assert.match(output, /timeout 8s/);
      await until(() => captured.every(identity => !same(identity, processIdentity(identity.pid))), 'suite left a registered process alive: ' + JSON.stringify(captured.filter(identity => same(identity, processIdentity(identity.pid)))));
      for (const file of paths) assert.equal(exists(file), false, `suite resource left behind: ${file}`);
      if (!['normal', 'queued', 'startup-KILL'].includes(mode)) assert.equal(fs.existsSync(path.join(dir, 'fixture')), false, 'the private fake HOME must be gone');
    } finally {
      st.signal.removeEventListener('abort', abort);
      if (same(owner, processIdentity(owner.pid))) captured = [...captured, ...descendants(owner)];
      signalIdentity(owner, 'SIGKILL');
      await exited;
      await disposeAll([
        async () => {
          try { await until(() => captured.every(identity => !same(identity, processIdentity(identity.pid))), 'verification left its fake processes alive'); }
          catch (error) {
            for (const identity of captured) signalIdentity(identity, 'SIGKILL');
            await until(() => captured.every(identity => !same(identity, processIdentity(identity.pid))), 'emergency verification cleanup did not finish');
            throw error;
          }
        },
        () => fs.rmSync(dir, { recursive: true, force: true }),
      ]);
    }
  });
});

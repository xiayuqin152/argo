import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { createFixture } from '../multihost-fixture.mjs';
import { ownedTempDir, processIdentity } from '../test-resources.mjs';

test('multi-host fixture owns and finishes its resources', async t => {
  await t.test('a close failure reaches the caller after the other resources close', async () => {
    const out = ownedTempDir('multihost-close-log-');
    const fixture = createFixture({ binary: process.execPath, out });
    try {
      // An owned fixture reports a failed disposer again at process shutdown.
      // Observe that real failure in a child, including its completed cleanup.
      const code = `import fs from 'node:fs';
        import { createFixture } from ${JSON.stringify(new URL('../multihost-fixture.mjs', import.meta.url).href)};
        const fixture = createFixture({ binary: process.execPath, out: process.argv[1] });
        const closed = [];
        fixture.track({ close: async () => { closed.push('remaining'); } });
        fixture.track({ close: async () => { closed.push('failed'); throw new Error('fixture close failed'); } });
        let error = '';
        try { await fixture.cleanup(); } catch (e) { error = e.message; }
        console.log(JSON.stringify({ closed, error, rootRemoved: !fs.existsSync(fixture.runtime) }));`;
      const { env } = fixture.envFor('close-case');
      const child = fixture.start(env, ['--input-type=module', '-e', code, out], 'close-case');
      await new Promise(resolve => child.once('close', resolve));
      const output = fs.readFileSync(path.join(out, 'close-case.log'), 'utf8');
      const result = JSON.parse(output.split('\n').find(line => line.startsWith('{"closed":')));
      assert.deepEqual(result.closed, ['failed', 'remaining']);
      assert.match(result.error, /fixture close failed/);
      assert.equal(result.rootRemoved, true);
      assert.equal(child.exitCode, 1, output);
    } finally { await fixture.cleanup(); }
  });

  await t.test('stopping one exact child preserves its sibling and cleanup waits for both', async () => {
    const out = ownedTempDir('multihost-child-log-');
    const fixture = createFixture({ binary: process.execPath, out });
    let first, second;
    try {
      const { env } = fixture.envFor('host');
      assert.ok(env.ARGO_E2E_RUN, 'private environment has an owner before spawning');
      assert.ok(env.ARGO_E2E_REGISTRY, 'private environment has its recovery registry');
      assert.notEqual(env.HOME, process.env.HOME);
      const args = ['-e', 'process.stdout.write("ready"); setInterval(() => {}, 1000)'];
      first = fixture.start(env, args, 'first');
      second = fixture.start(env, args, 'second');
      await fixture.wait(() => ['first', 'second'].every(name => fs.readFileSync(path.join(out, name + '.log'), 'utf8').includes('ready')), 'private children ready');
      const sibling = processIdentity(second.pid);
      assert.ok(sibling);
      await fixture.stop(first);
      assert.equal(processIdentity(first.pid), null, 'stopped child has exited');
      assert.ok(first.exitCode !== null || first.signalCode !== null, 'child close was awaited');
      assert.deepEqual(processIdentity(second.pid), sibling, 'same-HOME sibling remains live');
    } finally { await fixture.cleanup(); }
    assert.equal(processIdentity(second.pid), null);
    assert.ok(second.exitCode !== null || second.signalCode !== null);
    assert.equal(fs.existsSync(fixture.runtime), false);
  });
});

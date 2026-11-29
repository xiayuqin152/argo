import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { spawnSync } from 'node:child_process';

// Darwin's parent owns the entire private runner group and build directory.
// Import the /proc-based owner only for the existing Linux path.
const resources = process.platform === 'darwin' ? null : await import('../../test-resources.mjs');

const compileTimeout = process.platform === 'darwin' ? 45_000 : 15_000;
test('native browser crash recovery scenarios', { timeout: compileTimeout + 10_000 }, async () => {
  const source = fs.readFileSync(new URL('../../../../mac/Sources/Loom/BrowserTabs.swift', import.meta.url), 'utf8');
  const start = source.indexOf('    func recoverCrashed(_ tab: String, gate: BrowserGate) async throws {');
  const end = source.indexOf('    /// true once after', start);
  assert.ok(start >= 0 && end > start, 'compile the shipped recovery method');
  const method = source.slice(start, end).trimEnd();
  const host = fs.readFileSync(new URL('../../../../mac/Sources/LoomKit/BrowserHostModel.swift', import.meta.url), 'utf8');
  const gateStart = host.indexOf('public final class BrowserGate {');
  const gateEnd = host.indexOf('/// Production initial-readiness state.', gateStart);
  assert.ok(gateStart >= 0 && gateEnd > gateStart, 'compile the shipped permission/deadline gate');
  const template = fs.readFileSync(new URL('./browser-crash-recovery.swift', import.meta.url), 'utf8');
  const root = resources ? resources.ownedTempDir('argo-browser-recovery-') : process.env.NATIVE_RECOVERY_ROOT;
  assert.ok(root, 'native build directory must have a resource owner');
  try {
    const main = path.join(root, 'Recovery.swift'), binary = path.join(root, 'recovery');
    fs.writeFileSync(main, template.replace('    // PRODUCTION_RECOVERY_METHOD', method)
      .replace('// PRODUCTION_GATE', host.slice(gateStart, gateEnd).trimEnd()));
    const compile = spawnSync(process.env.LOOM_TEST_SWIFTC || '/usr/bin/swiftc', ['-parse-as-library', '-swift-version', '5', '-j', '1', '-num-threads', '1',
      '-module-cache-path', path.join(root, 'cache'), main, '-o', binary],
    { encoding: 'utf8', timeout: compileTimeout, maxBuffer: 1 << 20 });
    assert.ifError(compile.error);
    assert.equal(compile.status, 0, compile.stderr);
    const run = spawnSync(binary, [], { encoding: 'utf8', timeout: 3_000, maxBuffer: 1 << 20 });
    assert.ifError(run.error);
    assert.equal(run.status, 0, run.stderr);
    const rows = run.stdout.trim().split('\n').map(line => JSON.parse(line));
    for (const row of rows) console.log(JSON.stringify(row));
    assert.deepEqual(rows.map(row => row.case), ['pre-cancelled', 'cancelled', 'removed', 'replaced', 'revoked', 'expired', 'completed', 'not-crashed']);
    assert.deepEqual(rows.filter(row => !row.ok).map(row => row.case), [], 'recovery must finish without the test safety stop');
  } finally {
    // The owner stops the compiler/binary descendants and joins its watcher
    // before deleting this owned root, including assertion/timeout failures.
    if (resources) await resources.finishResources();
  }
});

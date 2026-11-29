import test from 'node:test';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

test('team member selection survives layout pane rebuilds', () => {
  // Node 22.16 can crash in optimized synthetic-module calls across these VM
  // contexts. Keep this small functional harness independent of that JIT path.
  execFileSync(process.execPath, ['--jitless', '--experimental-vm-modules', fileURLToPath(new URL('./agent-selection-restore.vm.mjs', import.meta.url))], { timeout: 10000, stdio: 'pipe' });
});

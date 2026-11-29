import test from 'node:test';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

test('durable tabs survive restore, workspace and host races', () => {
  // Match the existing VM fixtures: isolate module globals and the Node 22 JIT.
  execFileSync(process.execPath, ['--jitless', '--experimental-vm-modules', fileURLToPath(new URL('./tab-restore-race.vm.mjs', import.meta.url))], { timeout: 10000, stdio: 'pipe' });
});

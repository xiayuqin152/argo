import test from 'node:test';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

test('recovery preserves later user actions and retires removed owners', () => {
  execFileSync(process.execPath, ['--jitless', '--experimental-vm-modules', fileURLToPath(new URL('./tab-restore-state.vm.mjs', import.meta.url))], { timeout: 10000, stdio: 'pipe' });
});

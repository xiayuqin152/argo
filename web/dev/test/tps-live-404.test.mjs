import { test } from 'node:test';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

test('the live meter uses panel/status-bar cadences and handles old hosts and errors', () => {
  execFileSync(process.execPath, ['--experimental-vm-modules', fileURLToPath(new URL('./tps-live-404.vm.mjs', import.meta.url))], { timeout: 10000, stdio: 'pipe' });
});

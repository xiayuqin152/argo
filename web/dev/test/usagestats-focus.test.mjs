import { test } from 'node:test';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

test('usage panel skips unavailable model selectors and traps keyboard focus', () => {
  execFileSync(process.execPath, ['--experimental-vm-modules', fileURLToPath(new URL('./usagestats-focus.vm.mjs', import.meta.url))], { timeout: 10000, stdio: 'inherit' });
});

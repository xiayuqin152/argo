import { test } from 'node:test';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

test('usage headline follows all four metrics and the live view lifecycle', () => {
  execFileSync(process.execPath, ['--experimental-vm-modules', fileURLToPath(new URL('./tps-throughput-headline.vm.mjs', import.meta.url))], { timeout: 10000, stdio: 'pipe' });
});

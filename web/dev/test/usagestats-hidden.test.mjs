import { test } from 'node:test';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

test('usage scanning stops hidden, resumes at once and keeps one request in flight', () => {
  execFileSync(process.execPath, ['--experimental-vm-modules', fileURLToPath(new URL('./usagestats-hidden.vm.mjs', import.meta.url))], { timeout: 10000, stdio: 'pipe' });
});

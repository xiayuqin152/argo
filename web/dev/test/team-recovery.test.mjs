// Run the production modules with inert DOM/API adapters; no browser or task runs.
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { runNodeTests } from './support/node-test-child.mjs';

test('team recovery production DOM and scoped send semantics', async () => {
  await runNodeTests(['--experimental-vm-modules', '--test', '--test-concurrency=1',
    fileURLToPath(new URL('./team-recovery.vm.mjs', import.meta.url))], {
    timeout: 20000,
    expectedNames: [
      'Codex: gateway category leads list/detail, raw 503 remains accessible',
      'cancel and empty input never send; concurrent submits send once',
      'in-flight send stays on its original host and drops stale success UI after a switch',
    ],
  });
});

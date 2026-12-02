import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { runNodeTests } from './support/node-test-child.mjs';

test('shared overlay keyboard and lifecycle production-module combinations', async () => {
  // Match the other VM harnesses: Node 22's synthetic-module JIT can crash
  // across isolated contexts. All handlers still run from production sources.
  await runNodeTests(['--jitless', '--experimental-vm-modules', '--test-concurrency=1', '--test',
    fileURLToPath(new URL('./overlay-keyboard-lifecycle.vm.mjs', import.meta.url))], {
    timeout: 15000,
    expectedNames: [
      'control: direct ordinary modal shields page/native commands and restores its opener',
      'K02: palette → Quick Open → Esc restores the original terminal across async results',
      'control/K05: danger confirmation keeps the safe button; explicit primary and first field priorities remain',
      'K06: Tab leaves a roving tree through the modal boundary, skipping its pointer-only action',
      'K06: initial focus and reverse Tab skip explicit negative tabindex on native controls',
      'K06: closing a modal still restores a replaced negative-tabindex opener by logical identity',
      'UX-25: contextMenu blur and outside click close without stealing focus from editor or native panes',
      'UX-25: contextMenu Escape, action, dialog handoff, and replace preserve opener return without focus bounce',
    ],
  });
});

// 导出续传的 host/workspace 归属；真实模块在受限子进程中执行。
import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

test('session export and native downloads keep their source host across scope switches', (t) => {
  const stdout = execFileSync(process.execPath, ['--experimental-vm-modules',
    fileURLToPath(new URL('./session-export-host.vm.mjs', import.meta.url))],
  { timeout: 15000, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] });
  const evidence = JSON.parse(stdout);
  assert.deepEqual(evidence.results.map((r) => r.case), [
    'summary-control', 'summary-host-switch', 'summary-workspace-switch',
    'history-resource-workspace-control', 'download-control', 'save-switch',
    'cleanup-switch', 'path-file-control', 'path-dir-switch', 'missing-host-rejected',
  ]);
  assert.ok(evidence.results.every((r) => r.ok));
  for (const r of evidence.results) t.diagnostic(`${r.case}: 来源 host/workspace 保持不变`);
});

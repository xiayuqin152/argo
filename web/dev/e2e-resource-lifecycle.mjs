#!/usr/bin/env node
// Exercise the actual run-e2e.sh/controller path with private fake children.
// The daemon open/close memory experiment lives in cmd/loomd's real e2e suite.
import { runMarker, trackTestEnv } from './e2e-args.mjs';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { registerProcess } from './test-resources.mjs';
import { fileURLToPath } from 'node:url';
runMarker();
if (process.env.ARGO_RESOURCE_RUNNER_PROBE) {
  trackTestEnv(process.env);
  const child = spawn(process.execPath, [fileURLToPath(new URL('./test/fixtures/resource-owner.mjs', import.meta.url)), 'hang', process.env.ARGO_RESOURCE_RUNNER_PROBE], { env: process.env, stdio: 'inherit' });
  registerProcess(child, process.env);
  await once(child, 'exit');
} else await import('./test/resource-lifecycle.test.mjs');

// iframes in real headless Chromium (api.md v1.42): one agent instance per
// frame document, composed the way the Mac does it (browser-frames.mjs).
// Two loopback ports give real cross-origin frames: main (A) > same-origin
// frame (A) > cross-origin login (B) > frame back on A, plus a
// document.write frame with no frame script (local to its parent). The
// cases live in browser-scenarios.mjs (also run by mac/Tests/BrowserJS).
import test from 'node:test';
import { openPage } from '../browser-agent-page.mjs';
import { serveTwo } from '../browser-fixtures.mjs';
import { frameCases } from '../browser-scenarios.mjs';

const env = { openPage };
let servers;
test.before(async () => {
  servers = await serveTwo();
  Object.assign(env, { A: servers.A, B: servers.B, page: await openPage({ width: 1000, height: 700 }) });
});
test.after(async () => { await env.page?.close(); await servers?.close(); });
for (const [name, fn] of frameCases(env)) test(name, fn);

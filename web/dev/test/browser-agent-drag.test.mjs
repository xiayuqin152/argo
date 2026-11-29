// drag (api.md v1.42) in real headless Chromium, driven like the Mac shell
// (browser-frames.mjs drag): trusted mouse along the line for pointer/mouse
// libraries and sliders; script HTML5 DnD for draggable sources, including a
// page that turns draggable on at mousedown; the same inside a cross-origin
// frame; end points checked like click targets. The cases live in
// browser-scenarios.mjs (also run by mac/Tests/BrowserJS).
import test from 'node:test';
import { openPage } from '../browser-agent-page.mjs';
import { serveTwo } from '../browser-fixtures.mjs';
import { dragCases } from '../browser-scenarios.mjs';

const env = { openPage };
let servers;
test.before(async () => {
  servers = await serveTwo();
  Object.assign(env, { A: servers.A, B: servers.B, page: await openPage({ width: 1000, height: 700 }) });
});
test.after(async () => { await env.page?.close(); await servers?.close(); });
for (const [name, fn] of dragCases(env)) test(name, fn);

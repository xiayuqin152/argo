#!/usr/bin/env node
// Native capability audit. This bypasses the CDP bridge; its PASS means the
// capability declarations match the installed engine. Product scenarios that
// need a missing capability remain UNSUPPORTED in run-e2e.sh.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { chromePath, opt, shotsDir } from './e2e-args.mjs';
import { WPE_UNSUPPORTED, unsupportedCapabilities } from './engine-capabilities.mjs';

const engine = opt(process.argv, '--engine', 'chromium');
const out = shotsDir(process.argv, '/tmp/argo-engine-capabilities');
const mod = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
const pw = mod.default?.webkit ? mod.default : mod;
const server = http.createServer((_req, res) => {
  res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' });
  res.end(`<!doctype html><input id="ime"><p id="desc">Native description</p><button id="ax" aria-describedby="desc">Action</button>
    <button id="copy" onclick="navigator.clipboard.writeText('capability-audit').then(()=>window.copied=true)">Copy</button>
    <button id="read" onclick="navigator.clipboard.readText().then(value=>window.clipboardReceipt={value},error=>window.clipboardReceipt={error:error.name})">Read</button>`);
});
await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
const origin = `http://127.0.0.1:${server.address().port}`;
let browser;
const observations = {};
try {
  browser = await pw[engine].launch({ headless: true, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}) });
  const context = await browser.newContext();
  const page = await context.newPage();
  await page.goto(origin);
  const impl = engine === 'webkit' ? page._connection.toImpl(page) : null;
  const session = engine === 'webkit' ? impl.delegate._session : await context.newCDPSession(page);
  const input = engine === 'webkit' ? impl.delegate._pageProxySession : session;
  await session.send('Runtime.enable');
  const command = async (capability, target, method, params) => {
    try { const result = await target.send(method, params); observations[capability] = { supported: true, method }; return result; }
    catch (error) {
      // A different native error is a probe failure, not an unsupported feature.
      assert.match(error.message, /was not found|domain was not found/);
      observations[capability] = { supported: false, method, error: error.message };
    }
  };
  await command('performance-metrics', session, 'Performance.getMetrics', {});
  const proto = await session.send('Runtime.evaluate', { expression: 'Node.prototype', returnByValue: false });
  await command('query-objects', session, 'Runtime.queryObjects', { prototypeObjectId: proto.result.objectId });
  await page.locator('#ime').focus();
  await command('native-ime', input, 'Input.imeSetComposition', { text: '', selectionStart: 0, selectionEnd: 0 });
  await command('native-drag', input, 'Input.setInterceptDrags', { enabled: false });

  // WPE's binding is global: the CDP executionContextName constraint is not a
  // parameter of its native Runtime.addBinding. Record this precise distinction.
  await session.send('Runtime.addBinding', { name: '__argoScopedCapability', executionContextName: 'uncreated-audit-world' });
  const globalBinding = await page.evaluate(() => typeof window.__argoScopedCapability);
  observations['scoped-binding'] = { supported: globalBinding === 'undefined', globalBinding };
  if (engine === 'webkit') {
    const protocol = JSON.parse(fs.readFileSync(path.join(path.dirname(pw.webkit.executablePath()), 'protocol.json'), 'utf8'));
    const bootstrap = protocol.find(d => d.domain === 'Page').commands.find(c => c.name === 'setBootstrapScript');
    assert.equal(bootstrap.parameters.some(p => p.name === 'worldName'), false);
    observations['scoped-binding'].bootstrapParameters = bootstrap.parameters.map(p => p.name);
  }
  let description;
  if (engine === 'webkit') {
    const element = await page.$('#ax');
    description = (await impl.accessibility.snapshot({ root: page._connection.toImpl(element), interestingOnly: false })).description;
  } else {
    const { root } = await session.send('DOM.getDocument');
    const { nodeId } = await session.send('DOM.querySelector', { nodeId: root.nodeId, selector: '#ax' });
    description = (await session.send('Accessibility.getPartialAXTree', { nodeId, fetchRelatives: false })).nodes[0].description?.value;
  }
  observations['ax-description'] = { supported: description === 'Native description', description: description ?? null };
  observations.webgl2 = await page.evaluate(() => ({ supported: !!document.createElement('canvas').getContext('webgl2'), webgl1: !!document.createElement('canvas').getContext('webgl') }));
  await context.grantPermissions(engine === 'webkit' ? ['clipboard-read'] : ['clipboard-read', 'clipboard-write'], { origin });
  await page.locator('#copy').click();
  await page.waitForFunction(() => window.copied);
  assert.equal(await page.evaluate(() => window.read instanceof HTMLButtonElement), true, 'a named element is not the async clipboard receipt');
  await page.locator('#read').click();
  await page.waitForFunction(() => window.clipboardReceipt !== undefined);
  const read = await page.evaluate(() => window.clipboardReceipt);
  assert.ok(read && typeof read === 'object' && (typeof read.value === 'string' || read.error === 'NotAllowedError'), 'native clipboard receipt completed with text or NotAllowedError');
  observations['clipboard-read'] = { supported: read.value === 'capability-audit', ...read };
  console.log('NATIVE_OBSERVATIONS', JSON.stringify(observations));
  const limitations = [];
  for (const [capability, reason] of Object.entries(WPE_UNSUPPORTED)) {
    assert.equal(observations[capability].supported, engine !== 'webkit', `${engine} ${capability}: update declarations when native support changes`);
    const result = { capability, result: observations[capability].supported ? 'SUPPORTED' : 'UNSUPPORTED', reason: observations[capability].supported ? '' : reason, observation: observations[capability] };
    limitations.push(result); console.log('NATIVE_CAPABILITY', JSON.stringify(result));
  }
  assert.deepEqual(unsupportedCapabilities('webkit', 'unknown-scenario.mjs'), []);
  assert.deepEqual(unsupportedCapabilities('chromium', 'e2e-input.mjs'), []);
  assert.deepEqual(unsupportedCapabilities('webkit', 'e2e-input.mjs', 'darwin'), []);
  fs.writeFileSync(path.join(out, 'native-capabilities.json'), JSON.stringify({ engine, limitations }, null, 2));
  console.log('Native capability declaration audit passed; unsupported scenarios are not counted green.');
} finally {
  await browser?.close();
  server.closeAllConnections();
  await new Promise(resolve => server.close(resolve));
}

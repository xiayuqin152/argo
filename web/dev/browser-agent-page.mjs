// Real-Chromium harness for the Mac browser scripts (mac/Resources/browser):
// playwright-injected.js + loom-agent.js run in a CDP isolated world named
// "loom-agent" in every frame, like Loom's WKContentWorld, driven by
// browser-frames.mjs the way BrowserAutomation drives them on the Mac;
// page-world scripts (netidle.js, loom-observe.js) are added at document
// start, like WKUserScripts. Clicks and text use CDP Input, which the page
// sees as trusted, like NSEvents.
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { connectPage as connectChromePage, launchChrome } from './cdp.mjs';
import { attachFrames, FRAME_FLAGS } from './browser-frames.mjs';

const here = path.dirname(fileURLToPath(import.meta.url));
export const resources = path.join(here, '..', '..', 'mac', 'Resources', 'browser');
export const script = (name) => fs.readFileSync(path.join(resources, name), 'utf8');

// Serves { '/path': html | {status, type, body, delay} } on a random loopback port.
export async function serve(routes) {
  const srv = http.createServer(async (req, res) => {
    const url = new URL(req.url, 'http://x');
    let r = routes[url.pathname];
    if (typeof r === 'function') r = await r(req, url);
    if (r === undefined) { res.writeHead(404); res.end('missing'); return; }
    if (typeof r === 'string') r = { body: r };
    if (r.delay) await new Promise((d) => setTimeout(d, r.delay));
    if (r.destroy) { req.socket.destroy(); return; }
    res.writeHead(r.status || 200, { 'content-type': r.type || 'text/html; charset=utf-8', 'cache-control': 'no-store', ...(r.headers || {}) });
    // hold: send the body so far and never end it (a stalled stream).
    if (r.hold) { res.write(r.body || ''); return; }
    // cut: send the body so far, then drop the connection mid-body.
    if (r.cut) { res.write(r.body || ''); setTimeout(() => req.socket.destroy(), 30); return; }
    res.end(r.body || '');
  });
  await new Promise((resolve, reject) => {
    srv.once('error', reject);
    srv.listen(0, '127.0.0.1', () => { srv.off('error', reject); resolve(); });
  });
  return {
    origin: `http://127.0.0.1:${srv.address().port}`,
    // close() waits for open connections; close them so keep-alive clients
    // cannot hold the test open, and bound the wait.
    close: () => new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error('测试 HTTP 服务 5 s 内未关闭')), 5000);
      srv.closeAllConnections?.();
      srv.close(() => { clearTimeout(timer); resolve(); });
    }),
  };
}

export const agentSource = () => script('playwright-injected.js') + '\n;' + script('loom-agent.js') + '\n;' + script('loom-demo.js') + '\n;__loomAgent.configure({browserName: "chromium"});0';

// One headless page with CDP. page.agent() calls __loomAgent in the main
// frame's isolated world; page.frames composes frames like the Mac.
export async function openPage({ width = 1000, height = 700, pageScripts = [], frameOptions = {}, launchEnv = process.env } = {}) {
  const chrome = await launchChrome([`--window-size=${width},${height}`, ...FRAME_FLAGS], launchEnv);
  try {
    // connectPage owns the /json/list fetch and the WebSocket open, each with
    // its own deadline, so a stuck Chrome fails by name instead of hanging.
    const session = await connectChromePage(chrome.port);
    const close = async () => { try { session.close(); } catch { /* closed */ } await chrome.close(); };
    return { ...await wrapPage({ send: session.send, on: session.on, close, width, height, pageScripts, frameOptions }), debugPort: chrome.port };
  } catch (error) {
    try { await chrome.close(); } catch { /* keep the original failure */ }
    throw error;
  }
}

// The page API over any CDP session ({send, on}: a raw WebSocket here, a
// Playwright CDPSession in mac/Tests/BrowserJS/run.mjs).
export async function wrapPage({ send, on, close, width = 1000, height = 700, scale = 1, pageScripts = [], frameOptions = {} }) {
  await send('Page.enable');
  await send('Runtime.enable');
  await send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: scale, mobile: false });
  for (const source of pageScripts) await send('Page.addScriptToEvaluateOnNewDocument', { source });
  const frames = await attachFrames({ send, on }, { agentSource: agentSource(), beaconSource: script('loom-frame.js'), ...frameOptions });

  const evalIn = async (expression, contextId) => {
    const r = await send('Runtime.evaluate', { expression, contextId, awaitPromise: true, returnByValue: true, userGesture: true });
    if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description || r.exceptionDetails.text);
    return r.result.value;
  };
  return {
    send, on, frames, close,
    // Navigates and waits for load (frame documents report themselves). The
    // load event may never arrive (a stalled document), so the wait is bounded.
    async goto(url, timeout = 30000) {
      const loaded = new Promise((r) => on('Page.loadEventFired', r));
      let timer;
      const guard = new Promise((_, reject) => {
        timer = setTimeout(() => reject(new Error(`页面 ${url} 在 ${timeout / 1000} s 内没有触发 load`)), timeout);
      });
      try {
        await send('Page.navigate', { url });
        await Promise.race([loaded, guard]);
      } finally {
        clearTimeout(timer);
      }
    },
    // Main (page) world.
    evaluate: (expression) => evalIn(expression),
    // __loomAgent.<method>(...args) in the main frame; page errors reject
    // with the script's own message.
    agent: (method, ...args) => frames.main(method, ...args),
    snapshot: (opts) => frames.snapshot(opts),
    find: (q) => frames.find(q),
    // One actionability attempt for a ref in any frame (main viewport point).
    actionable: async (ref, action) => frames.attempt(frames.route(ref), action),
    pickAt: (x, y) => frames.pickAt(x, y),
    pickInfo: (x, y) => frames.pickInfo(x, y),
    // __loomAgent.<method>(ref, ...args) in the frame that owns ref.
    async call(ref, method, ...args) {
      if (['fillPrepare', 'select', 'focus', 'scrollBy'].includes(method)) await frames.commitWrite({ ref });
      return frames.refCall(ref, method, ...args);
    },
    async click(point) {
      const { x, y, ref, relocated } = point;
      await frames.commitWrite(ref ? { ref, from: relocated?.from } : { x, y });
      await send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y });
      for (const type of ['mousePressed', 'mouseReleased']) await send('Input.dispatchMouseEvent', { type, x, y, button: 'left', clickCount: 1 });
    },
    async hover(point) {
      const { x, y, ref, relocated } = point;
      await frames.commitWrite(ref ? { ref, from: relocated?.from } : { x, y });
      await send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y });
    },
    async insertText(text) {
      await frames.commitWrite({ focused: true });
      return send('Input.insertText', { text });
    },
  };
}

// The shell's retry loop (BrowserAutomation.actionPoint) over one attempt.
export const actionPoint = (page, ref, action, timeout = 5000) => page.frames.actionPoint(ref, action, timeout);

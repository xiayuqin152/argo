#!/usr/bin/env node
// Test-only bridge for the existing CDP scenarios. The renderer is real
// Playwright WebKit; unsupported Chromium instrumentation fails explicitly.
// run-e2e.sh supplies the WPE environment and a private persistent profile.
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { createRequire } from 'node:module';
import { pathToFileURL } from 'node:url';

const args = process.argv.slice(2);
const arg = (name) => args.find((a) => a.startsWith(name + '='))?.slice(name.length + 1);
const port = Number(arg('--remote-debugging-port'));
if (!port || !arg('--user-data-dir')) throw Error('WebKit test bridge requires a private profile and debug port');
const modulePath = process.env.LOOM_PLAYWRIGHT;
if (!modulePath || !fs.existsSync(modulePath)) throw Error('WebKit test bridge requires LOOM_PLAYWRIGHT');
const mod = await import(pathToFileURL(modulePath).href);
const pw = mod.default?.webkit ? mod.default : mod;
const { wsServer } = createRequire(modulePath)('./lib/utilsBundle.js');
const { macEditingCommands } = createRequire(modulePath)('./lib/server/macEditingCommands.js');
const size = (arg('--window-size') || '1280,800').split(',').map(Number);
const context = await pw.webkit.launchPersistentContext(arg('--user-data-dir'), {
  headless: true, acceptDownloads: true, viewport: { width: size[0], height: size[1] }, timeout: 60000,
});
const pages = new Map();
let seq = 0;
let observerSeq = 0;
const addPage = (page) => { const id = String(++seq); pages.set(id, page); page.on('close', () => pages.delete(id)); return id; };
for (const page of context.pages()) addPage(page);
if (!pages.size) addPage(await context.newPage());
const target = (id, page) => ({ id, type: 'page', title: 'WebKit E2E', url: page.url(), webSocketDebuggerUrl: `ws://127.0.0.1:${port}/devtools/page/${id}` });
const server = http.createServer(async (req, res) => {
  try {
    const u = new URL(req.url, 'http://localhost');
    let data;
    if (u.pathname === '/json/version') data = { Browser: 'Playwright WebKit E2E', 'Protocol-Version': 'test-adapter' };
    else if (u.pathname === '/json/list') data = [...pages].map(([id, page]) => target(id, page));
    else if (u.pathname === '/json/new') {
      const page = await context.newPage(), id = addPage(page);
      await page.goto(decodeURIComponent(u.search.slice(1)) || 'about:blank'); data = target(id, page);
    } else { res.writeHead(404); res.end(); return; }
    res.writeHead(200, { 'Content-Type': 'application/json' }); res.end(JSON.stringify(data));
  } catch (e) { res.writeHead(500); res.end(e.message); }
});
const sockets = new wsServer({ server });
sockets.on('connection', (socket, req) => {
  const page = pages.get(req.url.split('/').at(-1));
  if (!page) { socket.close(); return; }
  const emit = (method, params) => { if (socket.readyState === 1) socket.send(JSON.stringify({ method, params })); };
  const listeners = [];
  const listen = (event, fn) => { page.on(event, fn); listeners.push([event, fn]); };
  // Playwright WebKit's pageerror also includes caught network diagnostics
  // from Console.messageAdded. Observe actual uncaught browser events for
  // Runtime.exceptionThrown; console/network entries keep their own channel.
  const binding = '__argoE2EObserver' + (++observerSeq);
  const instrumented = (async () => {
    await page.exposeBinding(binding, (_source, { method, params }) => emit(method, params));
    await page.addInitScript(({ binding }) => {
      const send = (method, params) => void window[binding]({ method, params });
      const exception = (error, url = '') => send('Runtime.exceptionThrown', { exceptionDetails: {
        text: error?.message || String(error), url,
        exception: { description: error?.stack ? String(error) + '\n' + error.stack : String(error) },
      } });
      window.addEventListener('error', (event) => { if (event.error || event.message) exception(event.error || event.message, event.filename); });
      window.addEventListener('unhandledrejection', (event) => exception(event.reason, location.href));
      let socketSeq = 0;
      window.WebSocket = new Proxy(window.WebSocket, { construct(Target, args) {
        const socket = new Target(...args), requestId = performance.timeOrigin + ':' + (++socketSeq);
        send('Network.webSocketCreated', { requestId, url: socket.url });
        socket.addEventListener('open', () => send('Network.webSocketHandshakeResponseReceived', { requestId, response: { status: 101 } }), { once: true });
        return socket;
      } });
    }, { binding });
  })();
  const networkConsole = (text) => /^(Failed to load resource:|WebSocket connection to |Fetch API cannot load )/.test(text);
  listen('console', (m) => {
    // WebKit surfaces HTTP errors as console messages too; CDP reports those
    // through Log, while Runtime.consoleAPICalled is JavaScript console.*.
    if (!networkConsole(m.text())) emit('Runtime.consoleAPICalled', { type: m.type(), args: [{ type: 'string', value: m.text() }] });
    emit('Log.entryAdded', { entry: { level: m.type(), text: m.text(), source: networkConsole(m.text()) ? 'network' : 'javascript', ...m.location() } });
  });
  listen('load', () => emit('Page.loadEventFired', { timestamp: Date.now() / 1000 }));
  const requestIds = new WeakMap();
  let requestSeq = 0;
  const requestId = (r) => {
    if (!requestIds.has(r)) requestIds.set(r, String(++requestSeq));
    return requestIds.get(r);
  };
  const resourceType = (r) => ({ xhr: 'XHR', eventsource: 'EventSource', websocket: 'WebSocket' })[r.resourceType()]
    || r.resourceType()[0].toUpperCase() + r.resourceType().slice(1);
  listen('request', (r) => emit('Network.requestWillBeSent', { requestId: requestId(r), request: { url: r.url(), method: r.method(), headers: r.headers(), postData: r.postData() ?? undefined }, type: resourceType(r) }));
  listen('response', (r) => emit('Network.responseReceived', { requestId: requestId(r.request()), type: resourceType(r.request()), response: { url: r.url(), status: r.status(), headers: r.headers(), mimeType: (r.headers()['content-type'] || '').split(';')[0] } }));
  listen('requestfinished', (r) => emit('Network.loadingFinished', { requestId: requestId(r), timestamp: Date.now() / 1000 }));
  listen('requestfailed', (r) => emit('Network.loadingFailed', { requestId: requestId(r), type: resourceType(r), errorText: r.failure()?.errorText || 'Request failed', timestamp: Date.now() / 1000 }));
  const routes = new Map(), handles = new Map();
  const nodes = new Map();
  let nodeSeq = 0, fileChooserListener = null;
  const node = (handle) => { const id = ++nodeSeq; nodes.set(id, handle); return id; };
  const frameIds = new WeakMap();
  let frameSeq = 0, downloadPath = null, downloadBehavior = null, downloadEvents = false;
  const frameTree = (frame) => {
    if (!frameIds.has(frame)) frameIds.set(frame, String(++frameSeq));
    return { frame: { id: frameIds.get(frame), url: frame.url() }, childFrames: frame.childFrames().map(frameTree) };
  };
  listen('download', (download) => {
    if (!downloadPath) return;
    // The real native artifact UUID is also the allowAndName filename.
    const guid = path.basename(page._connection.toImpl(download._artifact).localPath());
    const destination = path.join(downloadPath, downloadBehavior === 'allowAndName' ? guid : download.suggestedFilename());
    if (downloadEvents) emit('Browser.downloadWillBegin', { guid, url: download.url(), suggestedFilename: download.suggestedFilename() });
    void download.saveAs(destination).then(() => {
      const bytes = fs.statSync(destination).size;
      if (downloadEvents) emit('Browser.downloadProgress', { guid, state: 'completed', totalBytes: bytes, receivedBytes: bytes });
    }, (e) => {
      if (downloadEvents) emit('Browser.downloadProgress', { guid, state: 'canceled', totalBytes: 0, receivedBytes: 0 });
      emit('Log.entryAdded', { entry: { level: 'error', source: 'javascript', text: e.message } });
    });
  });
  let routeSeq = 0, handleSeq = 0, initSeq = 0;
  const scripts = new Map();
  // The pinned in-process Playwright exposes its own server page. Use the
  // actual WebKit protocol for capabilities absent from Playwright's public
  // page API, rather than changing the browser's JavaScript globals.
  const nativePage = () => page._connection.toImpl(page);
  const nativeSend = (method, params = {}) => nativePage().delegate._session.send(method, params);
  const nativeInput = (method, params) => nativePage().delegate._pageProxySession.send(method, params);
  const inputModifiers = (mask = 0) => ((mask & 1) ? 4 : 0) | (mask & 2) | ((mask & 4) ? 8 : 0) | ((mask & 8) ? 1 : 0);
  let mouseButtons = 0;
  let intercept = null;
  const object = async (handle, byValue) => {
    if (byValue) {
      try { return { type: 'object', value: await handle.jsonValue() }; }
      finally { await handle.dispose(); }
    }
    const id = String(++handleSeq); handles.set(id, handle); return { type: 'object', objectId: id };
  };
  async function send(method, p) {
    await instrumented;
    switch (method) {
      case 'Runtime.enable': case 'Page.enable': case 'Log.enable': case 'Network.enable': return {};
      case 'Runtime.evaluate': {
        if (p.contextId !== undefined) throw Error('WebKit test adapter does not support isolated context evaluation');
        try {
          if (p.awaitPromise === false && p.returnByValue === true) {
            // Playwright awaits a top-level Promise. Keep it inside an object
            // when CDP explicitly asks to return before it settles (dialogs).
            const wrapped = await page.evaluate((expression) => ({ value: (0, eval)(expression) }), p.expression);
            return { result: { type: typeof wrapped.value, value: wrapped.value } };
          }
          const h = await page.evaluateHandle(p.expression);
          return { result: await object(h, p.returnByValue === true) };
        } catch (e) { return { exceptionDetails: { text: e.message, exception: { description: e.message } } }; }
      }
      case 'Page.addScriptToEvaluateOnNewDocument': {
        if (p.worldName) throw Error('WebKit test adapter does not support named-world init scripts');
        const id = String(++initSeq);
        const script = await nativePage().addInitScript({ race: (promise) => promise }, p.source);
        scripts.set(id, script); return { identifier: id };
      }
      case 'Page.removeScriptToEvaluateOnNewDocument': {
        const script = scripts.get(p.identifier);
        if (!script) throw Error('Unknown init script ' + p.identifier);
        await nativePage().removeInitScripts([script]); scripts.delete(p.identifier); return {};
      }
      case 'Page.navigate':
        // CDP returns errorText for failed or download navigations, while
        // Playwright rejects goto(). Preserve that protocol result.
        try { await page.goto(p.url, { waitUntil: 'commit' }); return {}; }
        catch (e) { return { errorText: e.message }; }
      case 'Page.reload': await page.reload({ waitUntil: 'commit' }); return {};
      case 'Page.bringToFront': await page.bringToFront(); return {};
      case 'Page.getFrameTree': return { frameTree: frameTree(page.mainFrame()) };
      case 'Page.setDownloadBehavior': case 'Browser.setDownloadBehavior':
        if (!['allow','allowAndName'].includes(p.behavior)) throw Error(`WebKit test adapter does not support download behavior ${p.behavior}`);
        downloadPath = p.downloadPath; downloadBehavior = p.behavior; downloadEvents = p.eventsEnabled === true; return {};
      case 'Page.setInterceptFileChooserDialog':
        if (fileChooserListener) page.off('filechooser', fileChooserListener);
        fileChooserListener = p.enabled ? (chooser) => emit('Page.fileChooserOpened', { backendNodeId: node(chooser.element()), mode: chooser.isMultiple() ? 'selectMultiple' : 'selectSingle' }) : null;
        if (fileChooserListener) { page.on('filechooser', fileChooserListener); listeners.push(['filechooser', fileChooserListener]); }
        return {};
      case 'DOM.setFileInputFiles': {
        const input = nodes.get(p.backendNodeId || p.nodeId) || handles.get(p.objectId)?.asElement();
        if (!input) throw Error('Unknown file input');
        await input.setInputFiles(p.files); return {};
      }
      case 'DOM.getDocument': return { root: { nodeId: node(await page.$('html')) } };
      case 'DOM.requestNode': {
        const handle = handles.get(p.objectId)?.asElement();
        if (!handle) throw Error('Object is not an element');
        return { nodeId: node(handle) };
      }
      case 'Accessibility.getPartialAXTree': {
        const root = nodes.get(p.nodeId);
        if (!root) throw Error('Unknown accessibility root');
        const ax = await nativePage().accessibility.snapshot({ root: page._connection.toImpl(root), interestingOnly: false });
        if (!ax) return { nodes: [] };
        return { nodes: [{ role: { value: ax.role }, name: { value: ax.name }, ...(ax.description ? { description: { value: ax.description } } : {}) }] };
      }
      case 'Page.close': await page.close(); return {};
      case 'Browser.grantPermissions': {
        const permissions = p.permissions.map((permission) => {
          if (permission === 'clipboardReadWrite' || permission === 'clipboardSanitizedWrite') throw Error('WPE native clipboard read is unavailable: real reads remain NotAllowedError after native permission grant');
          if (permission === 'geolocation') return permission;
          throw Error('WebKit does not support permission ' + permission);
        });
        await context.grantPermissions(permissions, { origin: p.origin }); return {};
      }
      case 'HeapProfiler.collectGarbage': await nativeSend('Heap.gc'); return {};
      case 'Emulation.setTimezoneOverride': await nativeSend('Page.setTimeZone', { timeZone: p.timezoneId }); return {};
      case 'Browser.close': setTimeout(() => void shutdown(), 10); return {};
      case 'Target.createTarget': { const next = await context.newPage(), id = addPage(next); await next.goto(p.url || 'about:blank'); return { targetId: id }; }
      case 'Page.captureScreenshot': return { data: (await page.screenshot({ type: 'png', ...(p.clip ? { clip: p.clip } : {}) })).toString('base64') };
      case 'Emulation.setDeviceMetricsOverride': await page.setViewportSize({ width: p.width, height: p.height }); return {};
      case 'Emulation.setFocusEmulationEnabled': if (p.enabled) await page.bringToFront(); return {};
      case 'Emulation.setEmulatedMedia': await page.emulateMedia({ reducedMotion: p.features?.find((f) => f.name === 'prefers-reduced-motion')?.value }); return {};
      case 'Emulation.setUserAgentOverride':
        if (p.platform) await context.addInitScript((platform) => Object.defineProperty(navigator, 'platform', { configurable: true, value: platform }), p.platform);
        if (p.userAgent) await context.addInitScript((ua) => Object.defineProperty(navigator, 'userAgent', { configurable: true, value: ua }), p.userAgent);
        return {};
      case 'Network.emulateNetworkConditions': throw Error('WebKit test adapter cannot emulate page-scoped offline: WPE affects other pages and leaves WebSockets online; use a private transport proxy');
      case 'Network.setCookie': { const { url, domain, path: cookiePath, ...cookie } = p; await context.addCookies([{ ...cookie, ...(url ? { url } : { domain, path: cookiePath || '/' }) }]); return { success: true }; }
      case 'Input.insertText': await page.keyboard.insertText(p.text); return {};
      case 'Input.dispatchKeyEvent': {
        if (p.type === 'char') { await page.keyboard.insertText(p.text); return {}; }
        // Forward the layout-produced key, physical code and text together.
        // Playwright keyboard.down(key) loses right/left Option and rejects
        // layout characters such as ∫, which are valid native key values.
        const modifiers = ['Shift', 'Control', 'Alt', 'Meta'].filter((name) => p.modifiers & ({ Shift: 8, Control: 2, Alt: 1, Meta: 4 }[name]));
        const editing = macEditingCommands[[...modifiers, p.code].join('+')];
        await nativeInput('Input.dispatchKeyEvent', {
          type: p.type === 'keyUp' ? 'keyUp' : 'keyDown', key: p.key, code: p.code,
          windowsVirtualKeyCode: p.windowsVirtualKeyCode, nativeVirtualKeyCode: p.nativeVirtualKeyCode,
          modifiers: inputModifiers(p.modifiers), text: p.type === 'rawKeyDown' ? undefined : p.text,
          unmodifiedText: p.unmodifiedText, autoRepeat: p.autoRepeat, isKeypad: p.isKeypad || p.location === 3,
          macCommands: p.type === 'keyUp' ? undefined : (typeof editing === 'string' ? [editing] : editing),
        });
        return {};
      }
      case 'Input.dispatchMouseEvent': {
        const mask = { left: 1, right: 2, middle: 4 }[p.button] || 0;
        if (p.type === 'mousePressed') mouseButtons |= mask;
        else if (p.type === 'mouseReleased') mouseButtons &= ~mask;
        if (p.buttons !== undefined) mouseButtons = p.buttons;
        const at = { x: p.x, y: p.y, modifiers: inputModifiers(p.modifiers) };
        if (p.type === 'mouseWheel') {
          await nativeSend('Page.updateScrollingState');
          await page.evaluate(() => new Promise(requestAnimationFrame));
          await nativeInput('Input.dispatchWheelEvent', { ...at, deltaX: p.deltaX || 0, deltaY: p.deltaY || 0 });
        } else {
          const type = { mouseMoved: 'move', mousePressed: 'down', mouseReleased: 'up' }[p.type];
          if (!type) throw Error('Unsupported mouse event ' + p.type);
          await nativeInput('Input.dispatchMouseEvent', { ...at, type, button: p.button || 'none', buttons: mouseButtons, clickCount: p.clickCount });
        }
        return {};
      }
      case 'Fetch.enable': {
        if (intercept) await page.unroute('**/*', intercept);
        const patterns = (p.patterns || [{ urlPattern: '*' }]).map((pat) => ({ stage: pat.requestStage || 'Request', url: new RegExp('^' + (pat.urlPattern || '*').split('*').map((s) => s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).join('.*') + '$') }));
        if (patterns.some((p) => !['Request', 'Response'].includes(p.stage))) throw Error('Unsupported Fetch requestStage');
        intercept = async (route) => {
          const r = route.request();
          const pattern = patterns.find((pat) => pat.url.test(r.url()));
          if (!pattern) { await route.continue(); return; }
          const response = pattern.stage === 'Response' ? await route.fetch() : null;
          const id = String(++routeSeq); routes.set(id, { route, response });
          emit('Fetch.requestPaused', { requestId: id, request: { url: r.url(), method: r.method(), headers: r.headers(), postData: r.postData() }, resourceType: r.resourceType(), ...(response ? { responseStatusCode: response.status(), responseHeaders: Object.entries(response.headers()).map(([name, value]) => ({ name, value })) } : {}) });
        };
        await page.route('**/*', intercept); return {};
      }
      case 'Fetch.disable': if (intercept) await page.unroute('**/*', intercept); intercept = null; return {};
      case 'Fetch.continueRequest': { const { route, response } = routes.get(p.requestId); routes.delete(p.requestId); if (response) await route.fulfill({ response }); else await route.continue(); return {}; }
      case 'Fetch.fulfillRequest': { const { route } = routes.get(p.requestId); routes.delete(p.requestId); await route.fulfill({ status: p.responseCode, headers: Object.fromEntries((p.responseHeaders || []).map((h) => [h.name, h.value])), body: Buffer.from(p.body || '', 'base64') }); return {}; }
      default: throw Error(`WebKit test adapter does not support ${method}`);
    }
  }
  socket.on('message', (data) => {
    const { id, method, params = {} } = JSON.parse(data.toString());
    void send(method, params).then((result) => {
      if (socket.readyState === 1) socket.send(JSON.stringify({ id, result }));
    }, (e) => { if (socket.readyState === 1) socket.send(JSON.stringify({ id, error: { message: e.message } })); });
  });
  socket.on('close', () => { for (const [event, fn] of listeners) page.off(event, fn); });
});
let stopping = false;
async function shutdown() {
  if (stopping) return;
  stopping = true;
  for (const socket of sockets.clients) socket.close();
  await context.close(); server.close(); process.exit(0);
}
process.on('SIGTERM', () => void shutdown());
process.on('SIGINT', () => void shutdown());
context.on('close', () => { if (!stopping) void shutdown(); });
server.listen(port, '127.0.0.1', () => console.error(`WebKit E2E bridge listening on ${port}`));

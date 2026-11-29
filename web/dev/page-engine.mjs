// Run an existing CDP-driven e2e page on Playwright WebKit without changing
// its scenario. Chromium keeps the dependency-free CDP driver in cdp.mjs.
import fs from 'node:fs';
import { pathToFileURL } from 'node:url';
import { launchChrome, connectPage } from './cdp.mjs';

async function loadPlaywright() {
  for (const candidate of [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean)) {
    if (!fs.existsSync(candidate)) continue;
    const mod = await import(pathToFileURL(candidate).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw new Error('找不到 playwright-core（设置 LOOM_PLAYWRIGHT）');
}

export async function observePageExceptions(page, report) {
  // WPE pageerror includes handled network diagnostics. Forward the native
  // uncaught error/rejection events, including message-only cross-origin errors.
  const binding = '__argoPageEngineException';
  await page.exposeBinding(binding, (_source, params) => report(params));
  await page.addInitScript(({ binding }) => {
    const report = (error) => void window[binding]({ exceptionDetails: {
      text: error?.message || String(error),
      exception: { description: error?.stack ? String(error) + '\n' + error.stack : String(error) },
    } });
    window.addEventListener('error', event => { if (event.error || event.message) report(event.error || event.message); });
    window.addEventListener('unhandledrejection', event => report(event.reason));
  }, { binding });
}

async function webkitPage(context, page) {
  const errorListeners = new Set();
  await observePageExceptions(page, (params) => {
    for (const fn of errorListeners) fn(params);
  });
  return {
    on(method, fn) {
      if (method !== 'Runtime.exceptionThrown') throw new Error(`WebKit 适配层不支持事件 ${method}`);
      errorListeners.add(fn);
      return () => errorListeners.delete(fn);
    },
    evaluate: (expression) => page.evaluate(expression),
    async send(method, params = {}) {
      switch (method) {
        case 'Runtime.enable':
        case 'Page.enable':
          return {};
        case 'Page.addScriptToEvaluateOnNewDocument':
          await context.addInitScript(params.source);
          return {};
        case 'Emulation.setDeviceMetricsOverride':
          await page.setViewportSize({ width: params.width, height: params.height });
          return {};
        case 'Emulation.setFocusEmulationEnabled':
          if (params.enabled) await page.bringToFront();
          return {};
        case 'Page.navigate':
          await page.goto(params.url, { waitUntil: 'domcontentloaded' });
          return {};
        case 'Page.captureScreenshot': {
          const shot = await page.screenshot({ type: 'png', ...(params.clip ? { clip: params.clip } : {}) });
          return { data: shot.toString('base64') };
        }
        case 'Input.dispatchKeyEvent':
          if (params.type === 'keyDown') await page.keyboard.down(params.key);
          else if (params.type === 'keyUp') await page.keyboard.up(params.key);
          else throw new Error(`WebKit 适配层不支持键盘事件 ${params.type}`);
          return {};
        case 'Input.dispatchMouseEvent':
          if (params.type === 'mouseMoved') await page.mouse.move(params.x, params.y);
          else if (params.type === 'mousePressed') await page.mouse.down({ button: params.button, clickCount: params.clickCount });
          else if (params.type === 'mouseReleased') await page.mouse.up({ button: params.button, clickCount: params.clickCount });
          else throw new Error(`WebKit 适配层不支持鼠标事件 ${params.type}`);
          return {};
        default:
          throw new Error(`WebKit 适配层不支持 CDP ${method}`);
      }
    },
    close: () => page.close(),
  };
}

export async function launchEngine(engine, args = [], env = process.env) {
  if (engine === 'chromium') {
    const browser = await launchChrome(args, env);
    return { ...browser, connect: () => connectPage(browser.port) };
  }
  if (engine !== 'webkit') throw new Error(`--engine 需要 chromium 或 webkit，收到 ${engine}`);
  const pw = await loadPlaywright();
  let browser;
  try { browser = await pw.webkit.launch({ headless: true, timeout: 60000, env }); }
  catch (e) { throw new Error(`WebKit 环境不可用：${e.message.split('\n')[0]}`); }
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 }, deviceScaleFactor: 1 });
  const page = await context.newPage();
  return {
    browser,
    async close() { await browser.close(); },
    connect: () => webkitPage(context, page),
  };
}

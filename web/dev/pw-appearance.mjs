// playwright-core with the appearance probe on every browser context: point
// LOOM_PLAYWRIGHT at this file (and LOOM_PLAYWRIGHT_REAL at the real
// playwright-core, when it is not in the default place) and an e2e script runs
// unchanged with its pages in the 界面外观 that LOOM_E2E_APPEARANCE names, a
// light run scanned for what a reader could not read (appearance-probe.mjs).
import fs from 'node:fs';
import { pathToFileURL } from 'node:url';
import { ACTIVE, probeSource, record } from './appearance-probe.mjs';

const REAL = [process.env.LOOM_PLAYWRIGHT_REAL, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean).find((f) => fs.existsSync(f));
if (!REAL) throw new Error('找不到 playwright-core（设置 LOOM_PLAYWRIGHT_REAL）');
const mod = await import(pathToFileURL(REAL).href);
const real = mod.default?.webkit ? mod.default : mod;

async function instrument(context, engine) {
  if (!ACTIVE || context.__argoProbe) return context;
  context.__argoProbe = true;
  await context.addInitScript(probeSource());
  const watch = (page) => {
    page.on('console', (msg) => { if (msg.type() === 'debug') record(engine, msg.text()); });
    const screenshot = page.screenshot.bind(page);
    page.screenshot = async (...args) => {
      await page.evaluate('window.__argoProbeScan?.(); window.__argoProbeCollect?.()');
      return screenshot(...args);
    };
  };
  context.on('page', watch);
  for (const page of context.pages()) watch(page);
  return context;
}

function wrapBrowser(browser, engine) {
  const newContext = browser.newContext.bind(browser);
  browser.newContext = async (...args) => instrument(await newContext(...args), engine);
  const newPage = browser.newPage.bind(browser);
  browser.newPage = async (...args) => {
    const page = await newPage(...args);
    await instrument(page.context(), engine);
    return page;
  };
  return browser;
}

const wrapType = (type, engine) => new Proxy(type, {
  get(target, prop) {
    if (prop === 'launch') return async (...args) => wrapBrowser(await target.launch(...args), engine);
    const value = target[prop];
    return typeof value === 'function' ? value.bind(target) : value;
  },
});

export const chromium = wrapType(real.chromium, 'chromium');
export const webkit = wrapType(real.webkit, 'webkit');
export const firefox = real.firefox;
export default { chromium, webkit, firefox };

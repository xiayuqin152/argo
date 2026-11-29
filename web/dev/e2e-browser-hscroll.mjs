#!/usr/bin/env node
// source the same WPE environment as run-e2e.sh --webkit, then run this script.
// LOOM_SWIFTC must name a native Swift compiler. The page is entirely local.
// CSS viewport resizing models pageZoom's relayout; AppKit gesture arbitration
// and native pageZoom itself still require the Mac trackpad checklist.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { REPO, shotsDir, opt, chromePath } from './e2e-args.mjs';
import { ownedTempDir, trackTestEnv, registerDisposer, finishResources, disposeAll } from './test-resources.mjs';
import { serve } from './browser-agent-page.mjs';

const argv = process.argv.slice(2);
const shots = shotsDir(argv, '/tmp/argo-browser-hscroll');
const engine = opt(argv, '--engine', 'webkit');
assert.ok(['webkit', 'chromium'].includes(engine), '--engine must be webkit or chromium');
const home = ownedTempDir('browser-hscroll-');
const dir = path.dirname(fileURLToPath(import.meta.url));
let runner = opt(argv, '--fit-runner');
const env = { ...process.env, HOME: home };
for (const key of ['XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_STATE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR']) {
  env[key] = path.join(home, key);
  fs.mkdirSync(env[key], { mode: 0o700 });
}
trackTestEnv(env, { root: home });
function run(command, args, input, timeout = 60000) {
  const r = spawnSync(command, args, { input, encoding: 'utf8', env, timeout });
  if (r.error) throw r.error;
  assert.equal(r.status, 0, `${command} ${args.join(' ')}\n${r.stdout}\n${r.stderr}`);
  return r.stdout;
}

let browser, closeBrowser;
const results = [];
try {
  // Link the actual LoomKit module, including its dependencies. A supplied runner
  // lets the two engines share the same source-bound native fixture.
  if (!runner) {
    const swiftc = process.env.LOOM_SWIFTC || 'swiftc';
    const swift = path.join(path.dirname(swiftc), 'swift');
    const build = ['build', '--package-path', path.join(REPO, 'mac'), '--scratch-path', path.join(home, 'swift-build'), '--jobs', '4'];
    run(swift, [...build, '--target', 'LoomKit'], undefined, 180000);
    const bin = run(swift, [...build, '--show-bin-path']).trim();
    const objects = fs.readdirSync(path.join(bin, 'LoomKit.build')).filter(f => f.endsWith('.o')).map(f => path.join(bin, 'LoomKit.build', f));
    runner = path.join(home, 'browser-fit');
    run(swiftc, ['-parse-as-library', '-I', path.join(bin, 'Modules'), path.join(dir, 'fixtures/browser-fit.swift'), ...objects, '-o', runner]);
  }
  const measureScript = run(runner, ['--script']);
  const pw = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
  browser = await pw[engine].launch({ headless: true, env, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}) });
  closeBrowser = registerDisposer(() => browser.close());
  const html = fs.readFileSync(path.join(dir, 'fixtures/browser-hscroll.html'), 'utf8');
  const scenarios = [
    { name: 'body-hidden', root: '', body: 'hidden', min: 1120, clipped: true, levels: [1, 0.9, 0.8] },
    { name: 'root-hidden', root: 'hidden', body: 'visible', min: 1120, clipped: true, levels: [1, 0.9, 0.8] },
    { name: 'body-clip', root: '', body: 'clip', min: 1120, clipped: true, levels: [1, 0.9, 0.8] },
    { name: 'small-hidden', root: '', body: 'hidden', min: 1015, clipped: true, levels: [1, 0.9] },
    { name: 'small-scrollable', root: '', body: 'visible', min: 1015, clipped: false, levels: [1] },
    { name: 'root-auto-body-hidden', root: 'auto', body: 'hidden', min: 1120, clipped: true, levels: [1, 0.9, 0.8] },
    { name: 'root-hidden-body-hidden', root: 'hidden', body: 'hidden', min: 1120, clipped: true, levels: [1, 0.9, 0.8] },
    { name: 'root-clip-body-clip', root: 'clip', body: 'clip', min: 1120, clipped: true, levels: [1, 0.9, 0.8] },
    { name: 'floor-scrollable', root: '', body: 'visible', min: 1600, clipped: false, levels: [1, 0.9, 0.67] },
    { name: 'floor-clipped', root: '', body: 'hidden', min: 1600, clipped: true, complete: false, levels: [1, 0.9, 0.67] },
    { name: 'viewport-clipped', root: '', body: 'clip', min: 'calc(100vw + 15px)', clipped: true, complete: false, levels: [1, 0.9, 1] },
  ];

  async function metrics(page) {
    return page.evaluate(() => {
      const root = document.scrollingElement, port = document.querySelector('.table-scroll');
      const left = port.querySelector('tbody td:first-child').getBoundingClientRect();
      const right = port.querySelector('tbody td:last-child').getBoundingClientRect();
      return { rootScrollWidth: root.scrollWidth, rootClientWidth: document.documentElement.clientWidth,
        rootLeft: root.scrollLeft, tableScrollWidth: port.scrollWidth, tableClientWidth: port.clientWidth,
        tableLeft: port.scrollLeft, tableTop: port.scrollTop, middleWidth: right.left - left.right,
        rightActionEdge: document.querySelector('#right-action').getBoundingClientRect().right };
    });
  }
  async function wheel(page, x, y, dx, dy, condition, target = page) {
    await page.mouse.move(x, y);
    await page.mouse.wheel(dx, dy);
    await target.waitForFunction(condition);
  }

  for (const s of scenarios) {
    const page = await browser.newPage({ viewport: { width: 1000, height: 700 } });
    const errors = [];
    page.on('pageerror', (e) => errors.push(e.message));
    await page.setContent(html);
    await page.evaluate(({ root, body, min }) => {
      document.documentElement.style.overflowX = root;
      document.body.style.overflowX = body;
      document.querySelector('#layout').style.minWidth = typeof min === 'number' ? `${min}px` : min;
    }, s);
    const cssBefore = await page.evaluate(() => [document.documentElement.style.cssText, document.body.style.cssText]);
    const samples = [];
    for (const level of [1, 0.9, 0.8, 0.75, 0.67]) {
      await page.setViewportSize({ width: Math.round(1000 / level), height: Math.round(700 / level) });
      const [contentWidth, viewportWidth, clipsHorizontally] = await page.evaluate(`(() => { ${measureScript} })()`);
      assert.equal(clipsHorizontally, s.clipped, `${s.name}: viewport overflow propagation`);
      samples.push({ level, contentWidth, viewportWidth, clipsHorizontally });
    }
    let at90;
    if (s.name === 'body-hidden') {
      await page.setViewportSize({ width: 1111, height: 778 });
      await page.mouse.move(500, 30);
      await page.mouse.wheel(300, 0);
      await page.waitForFunction(() => window.wheels.length > 0);
      at90 = await metrics(page);
      assert.equal(at90.rootLeft, 0, '90%: hidden root cannot scroll to its clipped content');
      assert.ok(at90.rootScrollWidth > at90.rootClientWidth + 1, '90%: root content is still clipped');
      assert.ok(at90.middleWidth < 25, '90%: fixed columns squeeze the middle');
      await page.screenshot({ path: path.join(shots, 'before-fit-90.png') });
    }
    const levels = JSON.parse(run(runner, [], JSON.stringify(samples)));
    assert.deepEqual(levels, s.levels, `${s.name}: production fit levels`);
    const level = levels.at(-1);
    await page.setViewportSize({ width: Math.round(1000 / level), height: Math.round(700 / level) });
    const before = await metrics(page);
    if (s.clipped && s.complete !== false) {
      assert.ok(before.rootScrollWidth <= before.rootClientWidth + 1, `${s.name}: fixed content fits`);
      assert.ok(before.rightActionEdge <= before.rootClientWidth, `${s.name}: right edge action visible`);
    } else if (s.clipped) {
      assert.ok(before.rootScrollWidth > before.rootClientWidth + 1, `${s.name}: readable floor or viewport-bound layout remains clipped`);
      await page.mouse.move(500, 30);
      await page.mouse.wheel(200, 0);
      await page.waitForFunction(() => window.wheels.length > 0);
      assert.equal((await metrics(page)).rootLeft, 0, `${s.name}: site CSS still owns root scrolling`);
    }
    assert.ok(before.tableScrollWidth > before.tableClientWidth, `${s.name}: internal table has overflow`);
    const rect = await page.locator('.table-scroll').boundingBox();
    const middle = await page.locator('tbody tr').first().evaluate((row) => {
      const left = row.firstElementChild.getBoundingClientRect(), right = row.lastElementChild.getBoundingClientRect();
      return { x: (left.right + right.left) / 2, y: left.top + left.height / 2 };
    });
    // A trusted horizontal wheel over the central region scrolls a nested table
    // while the root stays put, including body overflow-x:hidden.
    await wheel(page, middle.x, middle.y, 320, 0, () => document.querySelector('.table-scroll').scrollLeft > 100);
    const after = await metrics(page);
    assert.equal(after.rootLeft, before.rootLeft, `${s.name}: nested table owns the horizontal wheel`);
    assert.equal(after.middleWidth, before.middleWidth, `${s.name}: both fixed columns stay fixed`);
    await page.screenshot({ path: path.join(shots, `${s.name}-right.png`) });
    await wheel(page, middle.x, middle.y, -320, 0, () => document.querySelector('.table-scroll').scrollLeft < 10);
    // Sticky columns retain the same scroll ancestor, so they also pass the wheel through.
    await wheel(page, rect.x + 30, middle.y, 220, 0, () => document.querySelector('.table-scroll').scrollLeft > 100);
    await wheel(page, rect.x + 30, middle.y, -220, 0, () => document.querySelector('.table-scroll').scrollLeft < 10);
    await wheel(page, rect.x + rect.width - 30, middle.y, 220, 0, () => document.querySelector('.table-scroll').scrollLeft > 100);
    await wheel(page, rect.x + 30, middle.y, 0, 180, () => document.querySelector('.table-scroll').scrollTop > 50);
    const wheels = await page.evaluate(() => window.wheels);
    assert.ok(wheels.some((e) => e.trusted && e.dx > 0));
    assert.ok(wheels.some((e) => e.trusted && e.dx < 0));
    assert.deepEqual(errors, [], `${s.name}: page errors`);
    let rootAfter;
    if (before.rootScrollWidth > before.rootClientWidth + 1 && !s.clipped) {
      await wheel(page, 500, 30, 200, 0, () => document.scrollingElement.scrollLeft > 0);
      rootAfter = (await metrics(page)).rootLeft;
    }
    let manual;
    if (s.name === 'floor-clipped') {
      // The user can go below the adaptive readable floor with the existing manual controls.
      await page.setViewportSize({ width: 2000, height: 1400 });
      manual = await metrics(page);
      assert.ok(manual.rootScrollWidth <= manual.rootClientWidth + 1, 'manual 50% reveals the fixed content');
      assert.ok(manual.rightActionEdge <= manual.rootClientWidth, 'manual 50% reveals the right action');
    }
    assert.deepEqual(await page.evaluate(() => [document.documentElement.style.cssText, document.body.style.cssText]), cssBefore, 'measurement does not rewrite page overflow');
    results.push({ name: s.name, levels, samples, at90, before, after, rootAfter, manual, wheelEvents: wheels.length });
    console.log(`PASS ${s.name}: ${levels.join(' -> ')}, table scrollLeft ${before.tableLeft} -> ${after.tableLeft}`);
    await page.close();
  }
  // Frames have their own scrollers. Root fitting never imports a child frame's
  // width, and both same-origin and cross-origin frame tables retain real wheels.
  const childHTML = html.replace('body { overflow-x: hidden; }', 'body { overflow-x: visible; }');
  const childServer = await serve({ '/child': childHTML });
  registerDisposer(() => childServer.close());
  const framePage = src => `<!doctype html><style>html,body{margin:0}iframe{display:block;width:100%;height:650px;border:0}</style><iframe src="${src}"></iframe>`;
  const frameServer = await serve({ '/child': childHTML, '/same': framePage('/child'), '/cross': framePage(childServer.origin + '/child') });
  registerDisposer(() => frameServer.close());
  const page = await browser.newPage({ viewport: { width: 1000, height: 700 } });
  for (const name of ['same', 'cross']) {
    await page.goto(frameServer.origin + '/' + name);
    const frame = page.frames().find(f => f.parentFrame());
    assert.ok(frame, `${name}: child frame loaded`);
    await frame.waitForSelector('.table-scroll');
    const [contentWidth, viewportWidth, clipsHorizontally] = await page.evaluate(`(() => { ${measureScript} })()`);
    assert.equal(contentWidth, viewportWidth, `${name}: child width does not zoom the parent`);
    assert.equal(clipsHorizontally, false);
    const rect = await frame.locator('.table-scroll').boundingBox();
    await wheel(page, rect.x + 30, rect.y + 80, 320, 0, () => document.querySelector('.table-scroll').scrollLeft > 100, frame);
    const tableLeft = await frame.evaluate(() => document.querySelector('.table-scroll').scrollLeft);
    await wheel(page, 500, 30, 300, 0, () => document.scrollingElement.scrollLeft > 0, frame);
    assert.equal(await page.evaluate(() => document.scrollingElement.scrollLeft), 0, `${name}: root frame stays still`);
    results.push({ name: `${name}-origin-frame`, contentWidth, viewportWidth, tableLeft,
      frameRootLeft: await frame.evaluate(() => document.scrollingElement.scrollLeft) });
    console.log(`PASS ${name}-origin-frame: nested table and frame root scroll independently`);
  }
  await page.goBack();
  assert.equal(new URL(page.url()).pathname, '/same', 'back history remains available');
  await page.goForward();
  assert.equal(new URL(page.url()).pathname, '/cross', 'forward history remains available');
  await page.close();
  fs.writeFileSync(path.join(shots, 'results.json'), JSON.stringify({
    engine, pageZoomModel: 'CSS viewport relayout at paneWidth / zoom; native AppKit gestures require Mac', results,
  }, null, 2));
} finally {
  await disposeAll([
    () => closeBrowser?.(),
    async () => fs.writeFileSync(path.join(shots, 'resource-exit.json'), JSON.stringify(await finishResources(), null, 2)),
  ]);
}

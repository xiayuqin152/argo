#!/usr/bin/env node
// Real renderer regression. Atlas merges must not draw cached glyphs using
// their previous texture coordinates. No daemon, PTY or user session is used.
// --addon accepts the original 0.19.0 bundle for the same failing pixel check.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { createHash } from 'node:crypto';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { opt, chromePath } from './e2e-args.mjs';
import { ownedTempDir, trackTestEnv, registerDisposer, disposeAll, finishResources } from './test-resources.mjs';

const argv = process.argv.slice(2), engine = opt(argv, '--engine', 'both');
const engines = engine === 'both' ? ['chromium', 'webkit'] : [engine];
assert.ok(engines.every(value => ['chromium', 'webkit'].includes(value)));
const out = path.resolve(opt(argv, '--shots', '/tmp/argo-xterm-atlas'));
fs.mkdirSync(out, { recursive: true });
const vendor = fileURLToPath(new URL('../vendor/xterm/', import.meta.url));
const addon = path.resolve(opt(argv, '--addon', path.join(vendor, 'addon-webgl.mjs')));
const base = ownedTempDir('xterm-atlas-');
const env = { ...process.env };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_CACHE_HOME: 'cache', XDG_RUNTIME_DIR: 'runtime' })) {
  env[key] = path.join(base, dir); fs.mkdirSync(env[key], { mode: 0o700 });
}
trackTestEnv(env, { root: base });
const html = `<!doctype html><meta charset="utf-8"><link rel="stylesheet" href="/xterm.css">
<style>body{margin:0;background:#111;display:flex;gap:12px}.host{width:760px;height:920px}.xterm{letter-spacing:normal}</style>
<div id="host" class="host"></div><div id="peer" class="host"></div><script type="module">
import { Terminal } from '/xterm.mjs';
import { WebglAddon } from '/addon-webgl.mjs';
// Exercise the real merge algorithm at WebGL2's minimum 16 texture units,
// including on GPUs that expose 32. The shader/uploads still use WebGL2.
const getContext = HTMLCanvasElement.prototype.getContext;
HTMLCanvasElement.prototype.getContext = function(kind, ...args) {
  const context = getContext.call(this, kind, ...args);
  if (kind === 'webgl2' && context) {
    const getParameter = context.getParameter.bind(context);
    context.getParameter = value => value === context.MAX_TEXTURE_IMAGE_UNITS ? 16 : getParameter(value);
  }
  return context;
};
window.panes = ['host', 'peer'].map(id => {
  const term = new Terminal({cols:76,rows:56,scrollback:3000,fontSize:14,cursorBlink:false,
    theme:{background:'#111111',foreground:'#dddddd'}});
  term.open(document.getElementById(id));
  let addon = new WebglAddon(true), webgl = false;
  try { term.loadAddon(addon); webgl = true; } catch { addon = null; }
  const passes = [];
  if (webgl) {
    const renderer = addon._renderer, update = renderer._updateModel.bind(renderer);
    renderer._updateModel = (start, end) => {
      const before = renderer._charAtlas?._layoutVersion;
      update(start, end);
      passes.push({start,end,before,after:renderer._charAtlas?._layoutVersion});
    };
  }
  return {term,addon,webgl,passes};
});
window.nextGlyph = 0;
window.write = (pane, text) => new Promise(resolve => pane.term.write(text, resolve));
window.painted = () => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
window.model = pane => {
  const term = pane.term, buffer = term.buffer.active;
  return {lines:Array.from({length:buffer.length},(_,i)=>buffer.getLine(i).translateToString(true)),
    viewport:buffer.viewportY,base:buffer.baseY,cursorX:buffer.cursorX,cursorY:buffer.cursorY,
    selection:term.getSelection(),cols:term.cols,rows:term.rows};
};
window.image = pane => pane.addon?._renderer._canvas.toDataURL();
window.ready = true;
</script>`;
const files = {
  '/xterm.mjs': path.join(vendor, 'xterm.mjs'),
  '/deferred-reflow.mjs': path.join(vendor, 'deferred-reflow.mjs'),
  '/xterm.css': path.join(vendor, 'xterm.css'),
  '/addon-webgl.mjs': addon,
};
const server = http.createServer((req, res) => {
  if (req.url === '/') { res.setHeader('Content-Type', 'text/html'); res.end(html); return; }
  const file = files[req.url];
  if (!file) { res.statusCode = 404; res.end(); return; }
  res.setHeader('Content-Type', file.endsWith('.css') ? 'text/css' : 'text/javascript'); res.end(fs.readFileSync(file));
});
registerDisposer(() => new Promise(resolve => server.close(resolve)));
const digest = value => createHash('sha256').update(JSON.stringify(value)).digest('hex');
const saveImage = (name, data) => { if (data) fs.writeFileSync(path.join(out, name + '.png'), Buffer.from(data.split(',')[1], 'base64')); };
const results = {}, failures = [];
let browser;
try {
  await new Promise((resolve, reject) => { server.once('error', reject); server.listen(0, '127.0.0.1', resolve); });
  const mod = await import(process.env.LOOM_PLAYWRIGHT ? pathToFileURL(process.env.LOOM_PLAYWRIGHT).href : 'playwright-core');
  const pw = mod.default || mod;
  for (const engine of engines) {
    browser = await pw[engine].launch({ headless: true, env, ...(engine === 'chromium' ? {
      executablePath: chromePath(), args: ['--no-sandbox', '--use-gl=angle', '--use-angle=swiftshader', '--enable-unsafe-swiftshader'],
    } : {}) });
    for (const dpr of [1, 2]) {
      const key = `${engine}-dpr${dpr}`, records = [], errors = [];
      const context = await browser.newContext({ viewport: { width: 1600, height: 1100 }, deviceScaleFactor: dpr });
      const page = await context.newPage();
      page.on('pageerror', error => errors.push(error.message));
      await page.goto(`http://127.0.0.1:${server.address().port}`);
      await page.waitForFunction(() => window.ready);
      const rendering = await page.evaluate(async () => {
        await write(panes[0], '\x1b[?25l');
        await write(panes[1], '\x1b[?25lChinese 中文 and ASCII remain intact\r\n');
        await painted();
        return {webgl:panes[0].webgl,sharedAtlas:panes[0].addon?._renderer._charAtlas === panes[1].addon?._renderer._charAtlas};
      });
      if (engine === 'chromium') assert.ok(rendering.webgl, 'Chromium exercises real WebGL2');
      let merges = 0, saved = false, partial = false, partialMerge = false;
      for (let round = 0; round < (rendering.webgl ? 180 : 4) && merges < 12; round++) {
        const record = await page.evaluate(async ({round,partial}) => {
          const pane = panes[0], atlas = pane.addon?._renderer._charAtlas;
          const layout = () => atlas?.pages.map(page => page.canvas.width);
          const previousLayout = layout();
          pane.passes.length = 0;
          let text = partial ? '\x1b[20;1H' : '\x1b[?25l';
          for (let i = 0; i < (partial ? 30 : 200); i++) {
            if (i % 30 === 0) text += '\r\n';
            text += String.fromCodePoint(0x4e00 + nextGlyph++ % 20900);
          }
          await write(pane, text); await painted();
          const before = model(pane), frame = image(pane), currentLayout = layout();
          const passes = [...pane.passes];
          pane.term.refresh(0, pane.term.rows - 1); await painted();
          const refreshed = image(pane), after = model(pane);
          await write(panes[1], '\x1b[1;1Hpeer ' + round); await painted();
          const peerFrame = image(panes[1]);
          panes[1].term.refresh(0, panes[1].term.rows - 1); await painted();
          return {round,before,after,frame,refreshed,peerSame:peerFrame === image(panes[1]),
            previousLayout,currentLayout,passes,sharedAtlas:pane.addon?._renderer._charAtlas === panes[1].addon?._renderer._charAtlas};
        }, {round,partial});
        assert.deepEqual(record.before, record.after, `${key}: redraw preserves buffer, cursor, selection and viewport`);
        const merged = record.currentLayout?.some(width => width > 512) || false;
        if (merged) merges++;
        if (!merged && record.currentLayout?.length === 16) partial = true;
        if (merged && partial) {
          partialMerge = true; partial = false;
          assert.ok(record.passes.some(pass => pass.start > 0 || pass.end < 55), `${key}: first merge starts in a partial-row update`);
        }
        const same = record.frame === record.refreshed;
        records.push({round,same,peerSame:record.peerSame,bufferBefore:digest(record.before),bufferAfter:digest(record.after),
          previousLayout:record.previousLayout,currentLayout:record.currentLayout,sharedAtlas:record.sharedAtlas,passes:record.passes});
        const finalPass = record.passes.at(-1);
        if (finalPass?.before !== finalPass?.after) failures.push(`${key} round ${round}: unstable final atlas layout`);
        if ((!same || merged) && !saved) {
          saveImage(`${key}-round${round}-frame`, record.frame); saveImage(`${key}-round${round}-refreshed`, record.refreshed); saved = true;
        }
        if (!same || !record.peerSame) failures.push(`${key} round ${round}`);
        if (rendering.webgl) assert.ok(record.sharedAtlas, `${key}: terminals retain their shared atlas`);
      }
      // Scrolling and narrower split grids keep both text and rendered glyphs
      // stable; the root fix must never reset the live terminal to repaint it.
      const resized = await page.evaluate(async () => {
        const pane = panes[0]; pane.term.resize(60, 40); pane.term.scrollLines(-5); pane.term.select(0, pane.term.buffer.active.viewportY, 8);
        await painted(); const before = model(pane), frame = image(pane);
        pane.term.refresh(0, pane.term.rows - 1); await painted();
        return {before,after:model(pane),same:frame === image(pane),dimensions:pane.term._core._renderService.dimensions.css.cell};
      });
      assert.deepEqual(resized.before, resized.after, `${key}: split resize and scroll survive repaint`);
      assert.ok(resized.same, `${key}: resized/scrolled frame already has correct glyphs`);
      if (rendering.webgl) {
        assert.ok(merges > 0, `${key}: fixture reached atlas page merges`);
        assert.ok(partialMerge, `${key}: fixture merges during a partial-row update`);
      } else {
        const before = await page.locator('#host').screenshot();
        await page.evaluate(async () => { panes[0].term.refresh(0, panes[0].term.rows - 1); await painted(); });
        assert.deepEqual(await page.locator('#host').screenshot(), before, `${key}: DOM control pixels remain stable`);
      }
      assert.deepEqual(errors, [], `${key}: no uncaught page errors`);
      results[key] = {rendering,merges,partialMerge,records,resize:{same:resized.same,bufferBefore:digest(resized.before),bufferAfter:digest(resized.after),dimensions:resized.dimensions},errors};
      console.log(key, JSON.stringify({webgl:rendering.webgl,merges,mismatches:records.filter(record => !record.same || !record.peerSame).length,
        bufferUnchanged:records.every(record => record.bufferBefore === record.bufferAfter),resize:resized.same}));
      await context.close();
    }
    await browser.close(); browser = null;
  }
} finally {
  fs.writeFileSync(path.join(out, 'atlas.json'), JSON.stringify(results, null, 2));
  await disposeAll([
    async () => { await browser?.close(); browser = null; },
    async () => { const receipt = await finishResources(); fs.writeFileSync(path.join(out, 'resources-closed.json'), JSON.stringify(receipt, null, 2)); },
  ]);
}
assert.deepEqual(failures, [], 'atlas merges draw correct glyphs in their first frame');
console.log('PASS atlas merge rendering, shared atlas, buffer preservation, split resize and scroll');

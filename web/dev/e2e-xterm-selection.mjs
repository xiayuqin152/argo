#!/usr/bin/env node
// Real DOM-renderer regression: hidden scrolling/selection must not redraw
// rows, and a selection changed while hidden must paint on reveal and clear.
// --xterm accepts the original bundle for the same before/after check.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { opt, chromePath } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { seed } from './seed.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { ownedTempDir, trackTestEnv, registerProcess, registerDisposer, disposeAll, finishResources } from './test-resources.mjs';

const argv = process.argv.slice(2), engine = opt(argv, '--engine', 'chromium');
const engines = engine === 'both' ? ['chromium', 'webkit'] : [engine];
assert.ok(engines.every(e => ['chromium', 'webkit'].includes(e)));
const out = path.resolve(opt(argv, '--shots', '/tmp/argo-xterm-selection'));
fs.mkdirSync(out, { recursive: true });
const bundle = path.resolve(opt(argv, '--xterm', fileURLToPath(new URL('../vendor/xterm/xterm.mjs', import.meta.url))));
const css = fs.readFileSync(new URL('../vendor/xterm/xterm.css', import.meta.url));
const base = ownedTempDir('xterm-selection-');
const env = { ...process.env, PATH: safePath() };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_CACHE_HOME: 'cache', XDG_RUNTIME_DIR: 'runtime' })) {
  env[key] = path.join(base, dir); fs.mkdirSync(env[key], { mode: 0o700 });
}
trackTestEnv(env, { root: base });
const html = `<!doctype html><link rel="stylesheet" href="/xterm.css"><div id="host" style="width:800px;height:360px"></div><script type="module">
import { Terminal } from '/xterm.mjs';
window.term = new Terminal({ cols: 80, rows: 20, scrollback: 1000 });
term.open(document.querySelector('#host'));
window.ready = true;
</script>`;
const server = http.createServer((req, res) => {
  if (req.url === '/') { res.setHeader('Content-Type', 'text/html'); res.end(html); }
  else if (req.url === '/xterm.mjs') { res.setHeader('Content-Type', 'text/javascript'); res.end(fs.readFileSync(bundle)); }
  else if (req.url === '/xterm.css') { res.setHeader('Content-Type', 'text/css'); res.end(css); }
  else { res.statusCode = 404; res.end(); }
});
async function selectionGestures(page, info, ws, root, engine) {
  const checks = [], pass = text => { checks.push(text); console.log('PASS', engine, text); };
  await page.setViewportSize({ width: 1600, height: 1000 });
  await page.addInitScript(() => {
    Object.defineProperty(navigator, 'platform', { configurable: true, get: () => 'MacIntel' });
    window.__copies = []; window.__copyResults = [];
    const write = navigator.clipboard.writeText.bind(navigator.clipboard);
    navigator.clipboard.writeText = text => {
      window.__copies.push({ text, active: navigator.userActivation?.isActive });
      const result = write(text);
      result.then(() => window.__copyResults.push('sent'), error => window.__copyResults.push(error.message));
      return result;
    };
  });
  await page.goto(`http://127.0.0.1:${info.port}/?t=${info.token}`);
  if (engine === 'chromium') await page.context().grantPermissions(['clipboard-read', 'clipboard-write'], { origin: `http://127.0.0.1:${info.port}` });
  await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
  assert.equal(await page.evaluate(async () => (await import('/js/state.js')).DEFAULT_SETTINGS.termCopyOnSelect), false);
  const ids = await page.evaluate(async ({ ws, root }) => {
    await __loom.switchWorkspace(ws); await __loom.switchContext('root:' + root);
    await __loom.term.newTerminal(); await __loom.term.splitFocused('h');
    __loom.app.settings.termCopyOnSelect = true;
    return [...document.querySelectorAll('.term-tabview:not([hidden]) .pane-term')].map(el => el.dataset.term);
  }, { ws: ws.id, root });
  assert.equal(ids.length, 2);
  await page.waitForFunction(ids => ids.every(id => {
    const p = __loom.term.paneOf(id); return p?.opened && !p.syncing;
  }), ids);
  await page.evaluate(async () => {
    await document.fonts.ready;
    await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
  });
  const [a, b] = ids;
  const state = id => page.evaluate(id => {
    const p = __loom.term.paneOf(id);
    return { text: p.term.getSelection(), held: p.pointerHeld, dragging: !!p.term._core._selectionService._dragScrollIntervalTimer };
  }, id);
  const point = (id, col, row) => page.evaluate(({ id, col, row }) => {
    const p = __loom.term.paneOf(id), r = p.host.querySelector('.xterm-screen').getBoundingClientRect();
    return { x: r.x + (col + 0.5) * r.width / p.term.cols, y: r.y + (row + 0.5) * r.height / p.term.rows };
  }, { id, col, row });
  const reset = async () => {
    await page.evaluate(async ids => {
      for (const id of ids) {
        const p = __loom.term.paneOf(id); p.endPointerDrag(); p.term.reset();
        await new Promise(resolve => p.term.write('ROW-ZERO-TEXT\r\nROW-ONE-TEXT-abcdefghijklmnopqrstuvwxyz\r\nROW-TWO-TEXT-abcdefghijklmnopqrstuvwxyz\r\nROW-THREE-TEXT-abcdefghijklmnopqrstuvwxyz\r\n问题出在广告请求的缓存命中率，建议先看指标\r\n', resolve));
      }
      window.__copies = []; window.__copyResults = [];
    }, ids);
  };
  const press = async (id = a, col = 2, row = 1) => { const p = await point(id, col, row); await page.mouse.move(p.x, p.y); await page.mouse.down(); };
  const move = async (id = a, col = 12, row = 1) => { const p = await point(id, col, row); await page.mouse.move(p.x, p.y, { steps: 3 }); };
  const copies = () => page.evaluate(() => __copies.map(copy => copy.text));
  const sent = async count => {
    await page.waitForFunction(count => __copyResults.length === count, count);
    assert.deepEqual(await page.evaluate(() => __copyResults), Array(count).fill('sent'), 'native clipboard writes succeed in the release/click gesture');
    assert.ok(await page.evaluate(() => __copies.every(copy => copy.active)), 'clipboard calls retain trusted user activation');
  };

  await reset(); await press(); await move(); await page.mouse.up();
  const normal = await state(a); assert.equal(normal.text, 'W-ONE-TEXT');
  assert.deepEqual(await copies(), [normal.text]); await sent(1);
  await move(b, 20, 3); assert.deepEqual(await state(a), normal);
  pass('dragging in an unfocused pane copies once and later hover keeps the completed selection');
  await press(); await move(); await page.mouse.up();
  assert.deepEqual(await copies(), [normal.text, normal.text]); await sent(2);
  pass('repeating the same selection copies it again');

  await reset(); await page.evaluate(id => __loom.term.paneOf(id).term.select(0, 1, 8), b);
  await press(); await move(b, 20, 3); await page.mouse.up();
  assert.deepEqual(await copies(), []); assert.equal((await state(b)).text, 'ROW-ONE-');
  assert.equal((await state(a)).held, false); assert.equal((await state(a)).dragging, false);
  pass('releasing in another pane never copies its old selection and stops the source drag');

  await reset(); await page.evaluate(id => {
    const p = __loom.term.paneOf(id); p.term.select(0, 1, 8);
    p.host.dispatchEvent(new MouseEvent('mouseup', { bubbles: true, button: 0 }));
  }, b);
  assert.deepEqual(await copies(), []);
  pass('a release without an owned selection gesture leaves the clipboard alone');

  await reset(); await press(); await move(); const beforeLost = (await state(a)).text;
  await page.evaluate(() => window.addEventListener('mouseup', event => event.stopImmediatePropagation(), { capture: true, once: true }));
  await page.mouse.up(); await move(a, 24, 3);
  assert.deepEqual(await state(a), { text: beforeLost, held: false, dragging: false }); assert.deepEqual(await copies(), []);
  pass('a lost mouseup is cancelled on the next real button-free move without extending or copying');

  for (const [name, cancel] of [
    ['window blur', async () => {
      await page.evaluate(() => {
        window.__selectionWindowBlur = null;
        window.addEventListener('blur', event => { window.__selectionWindowBlur = event.isTrusted; }, { once: true });
        const frame = document.createElement('iframe'); frame.id = 'selection-focus-frame';
        document.body.append(frame); frame.contentWindow.focus();
      });
      await page.waitForFunction(() => __selectionWindowBlur !== null);
      assert.equal(await page.evaluate(() => __selectionWindowBlur), true, 'focus transfer raises a real browser window blur');
      await page.evaluate(() => document.getElementById('selection-focus-frame').remove());
    }],
    ['pane focus transfer', async () => {
      await page.evaluate(id => __loom.term.focusTerminal(id), b);
      await page.waitForFunction(id => document.activeElement?.closest('.pane')?.dataset.term === id, b);
    }],
    ['pointer cancellation', () => page.evaluate(id => __loom.term.paneOf(id).host.dispatchEvent(new PointerEvent('pointercancel', { bubbles: true, pointerType: 'mouse' })), a)],
  ]) {
    await reset(); await press(); await move(); const selected = (await state(a)).text;
    await cancel(); await page.mouse.up(); await move(a, 24, 3);
    assert.deepEqual(await state(a), { text: selected, held: false, dragging: false }); assert.deepEqual(await copies(), []);
    pass(`${name} preserves the selection, stops autoscroll and cancels any later release copy`);
  }

  await reset(); const chinese = await point(a, 22, 4);
  await page.mouse.dblclick(chinese.x, chinese.y);
  assert.equal((await state(a)).text, '命中率'); assert.deepEqual(await copies(), ['命中率']); await sent(1);
  await page.mouse.dblclick(chinese.x, chinese.y);
  assert.deepEqual(await copies(), ['命中率', '命中率']); await sent(2);
  pass('Chinese double-click selection and repeated copies keep the word boundary');

  await reset(); await page.keyboard.down('Alt');
  await press(); await move(a, 8, 3); await page.mouse.up(); await page.keyboard.up('Alt');
  const column = (await state(a)).text;
  assert.deepEqual(column.split(/\r?\n/), ['W-ONE-', 'W-TWO-', 'W-THRE']);
  assert.deepEqual(await copies(), [column]); await sent(1);
  pass('Option-drag retains rectangular selection and native clipboard delivery');

  await reset(); await page.evaluate(async id => { await new Promise(resolve => __loom.term.paneOf(id).term.write('\x1b[?1000h', resolve)); }, a);
  await page.keyboard.down('Alt'); await press(); await move(); await page.mouse.up(); await page.keyboard.up('Alt');
  assert.equal((await state(a)).text, 'W-ONE-TEXT'); assert.deepEqual(await copies(), ['W-ONE-TEXT']); await sent(1);
  pass('Option still forces native selection in a mouse-reporting TUI');

  for (const sgr of [true, false]) {
    await reset();
    await page.evaluate(async ({ id, sgr }) => {
      const { classifyInput } = await import('/js/broadcast.js');
      const p = __loom.term.paneOf(id); window.__mouseReports = [];
      const takeInput = p.takeInput;
      p.takeInput = function (data, user, source) { __mouseReports.push({ data, user, kind: classifyInput(data, { user, source }) }); return takeInput.call(this, data, user, source); };
      const binary = p.term.onBinary(data => __mouseReports.push({ data, user: true, kind: classifyInput(data) }));
      window.__restoreMouseInput = () => { p.takeInput = takeInput; binary.dispose(); };
      await new Promise(resolve => p.term.write('\x1b[?1002h' + (sgr ? '\x1b[?1006h' : ''), resolve));
    }, { id: a, sgr });
    await press(); await move(b, 20, 3);
    assert.equal((await state(a)).held, true, 'child-TUI drag source remains tracked across panes');
    await move(a, 20, 2); await page.mouse.up();
    const reports = await page.evaluate(() => { __restoreMouseInput(); return __mouseReports; });
    assert.ok(reports.length >= 3, 'native press, drag and release reach the child');
    assert.ok(reports.every(report => report.user && report.kind === 'mouse'), 'every native report remains mouse input: ' + JSON.stringify(reports));
    assert.ok(reports.every(report => sgr ? /^\x1b\[<\d+;\d+;\d+[Mm]$/.test(report.data) : /^\x1b\[M[\s\S]{3}$/.test(report.data)));
    assert.equal((await state(a)).held, false); assert.deepEqual(await copies(), []);
    pass(`${sgr ? 'SGR' : 'classic'} child-TUI dragging stays mouse input across panes through release`);
  }

  await reset(); await page.evaluate(() => { __loom.app.settings.termCopyOnSelect = false; });
  await press(); await move(); await page.mouse.up();
  assert.equal((await state(a)).text, 'W-ONE-TEXT'); assert.deepEqual(await copies(), []);
  const manual = await point(a, 5, 1); await page.mouse.click(manual.x, manual.y, { button: 'right' });
  await page.getByRole('menuitem', { name: '复制选中内容', exact: true }).click();
  assert.deepEqual(await copies(), ['W-ONE-TEXT']); await sent(1);
  pass('the existing setting disables automatic copy and the explicit menu copy still works');
  return checks;
}

let browser, mock;
registerDisposer(() => browser?.close());
registerDisposer(async () => {
  if (mock?.exitCode === null) { const exited = new Promise(resolve => mock.once('exit', resolve)); mock.kill('SIGTERM'); await exited; }
});
registerDisposer(() => new Promise((resolve, reject) => server.close(error => error ? reject(error) : resolve())));
const results = {};
try {
  await new Promise((resolve, reject) => { server.once('error', reject); server.listen(0, '127.0.0.1', resolve); });
  const port = server.address().port;
  assert.notEqual(port, 3432);
  const roots = seed(env.HOME);
  mock = spawn(process.execPath, [fileURLToPath(new URL('./mock.mjs', import.meta.url)), '--home', env.HOME, '--fast'], { env, stdio: ['ignore', 'pipe', 'inherit'] });
  registerProcess(mock, env);
  const info = await new Promise((resolve, reject) => {
    let output = '';
    mock.stdout.on('data', data => { output += data; const match = output.match(/LOOM_MOCK (.+)/); if (match) resolve(JSON.parse(match[1])); });
    mock.once('error', reject); mock.once('exit', code => reject(new Error('private selection mock exited ' + code)));
  });
  const request = async (url, body, method = 'POST') => {
    const response = await fetch(`http://127.0.0.1:${info.port}${url}`, { method, headers: { authorization: 'Bearer ' + info.token, 'content-type': 'application/json' }, body: JSON.stringify(body) });
    assert.ok(response.ok, url + ': ' + response.status); return response.json();
  };
  const workspace = await createProjectFixture(request, 'Terminal selection gestures', [roots.api]);
  const mod = await import(process.env.LOOM_PLAYWRIGHT ? pathToFileURL(process.env.LOOM_PLAYWRIGHT).href : 'playwright-core');
  const pw = mod.default || mod;
  for (const engine of engines) {
    browser = await pw[engine].launch({ headless: true, env, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}) });
    const page = await browser.newPage({ viewport: { width: 1000, height: 700 } });
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    await page.goto(`http://127.0.0.1:${port}`);
    await page.waitForFunction(() => window.ready);
    await page.evaluate(async () => {
      await new Promise(resolve => term.write(Array.from({ length: 80 }, (_, i) => `warm ${i}\r\n`).join(''), resolve));
      document.querySelector('#host').hidden = true;
    });
    // Wait for xterm's actual IntersectionObserver pause before probing the
    // bypass that originally repainted a hidden screen on every scroll.
    await page.waitForFunction(() => term._core._renderService._isPaused);
    const hidden = await page.evaluate(async () => {
      let redraws = 0;
      const observer = new MutationObserver(records => { redraws += records.length; });
      observer.observe(document.querySelector('.xterm-rows'), { childList: true, subtree: true, characterData: true });
      await new Promise(resolve => term.write(Array.from({ length: 40 }, (_, i) => `hidden ${i} \x1b[31m终端 Ω\x1b[0m\r\n`).join(''), resolve));
      await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      const noSelectionRedraws = redraws;
      term.select(0, term.buffer.active.baseY, 6);
      const selected = term.getSelection();
      await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      observer.disconnect();
      return { noSelectionRedraws, redraws, selected };
    });
    await page.evaluate(() => { document.querySelector('#host').hidden = false; });
    await page.waitForFunction(() => !term._core._renderService._isPaused && document.querySelector('.xterm-selection').childElementCount > 0);
    const revealed = await page.evaluate(() => ({ selected: term.getSelection(), text: document.querySelector('.xterm-rows').textContent, selections: document.querySelector('.xterm-selection').childElementCount }));
    await page.evaluate(() => term.clearSelection());
    await page.waitForFunction(() => !term.hasSelection() && document.querySelector('.xterm-selection').childElementCount === 0);
    await page.evaluate(() => term.select(0, term.buffer.active.baseY, 6));
    await page.waitForFunction(() => document.querySelector('.xterm-selection').childElementCount > 0);
    await page.evaluate(() => { document.querySelector('#host').hidden = true; });
    await page.waitForFunction(() => term._core._renderService._isPaused);
    await page.evaluate(() => term.clearSelection());
    await page.evaluate(() => { document.querySelector('#host').hidden = false; });
    await page.waitForFunction(() => !term._core._renderService._isPaused && !term.hasSelection() && document.querySelector('.xterm-selection').childElementCount === 0);
    const gestures = await selectionGestures(page, info, workspace, roots.api, engine);
    results[engine] = { hidden, revealed, clearedWhileHidden: true, gestures, errors };
    await browser.close(); browser = null;
    console.log(engine, JSON.stringify({ hidden, selectionsOnReveal: revealed.selections, clear: true, clearedWhileHidden: true, errors }));
  }
  for (const [engine, result] of Object.entries(results)) {
    assert.equal(result.hidden.noSelectionRedraws, 0, `${engine}: hidden output with no selection does not redraw rows`);
    assert.equal(result.hidden.redraws, 0, `${engine}: hidden selection redraw waits for reveal`);
    assert.ok(result.hidden.selected.length > 0 && result.revealed.selected === result.hidden.selected, `${engine}: selection survives reveal`);
    assert.ok(result.revealed.text.includes('hidden 39'), `${engine}: hidden output is rendered on reveal`);
    assert.deepEqual(result.errors, [], `${engine}: no page errors`);
  }
} finally {
  fs.writeFileSync(path.join(out, 'selection.json'), JSON.stringify(results, null, 2));
  await disposeAll([
    async () => { await browser?.close(); browser = null; },
    async () => { const receipt = await finishResources(); fs.writeFileSync(path.join(out, 'resources-closed.json'), JSON.stringify(receipt, null, 2)); },
  ]);
}
console.log('PASS hidden terminal selection and output');

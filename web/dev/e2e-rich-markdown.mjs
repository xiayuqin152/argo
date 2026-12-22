#!/usr/bin/env node
// Real file writes, private HOME/daemon, Chromium and WebKit. No user daemon.
// node web/dev/e2e-rich-markdown.mjs --engine both [--loomd PATH] [--shots DIR]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { opt, flag, runMarker, trackTestEnv, recordOwned, stopOwned, loomdBinary, shotsDir, chromePath } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2), requested = opt(argv, '--engine', 'chromium');
const engines = requested === 'both' ? ['chromium', 'webkit'] : [requested];
if (engines.some((e) => !['chromium', 'webkit'].includes(e))) throw Error('--engine needs chromium|webkit|both');
const shots = shotsDir(argv, '/tmp/argo-verify-1110/feat-rich-markdown-editor/shots');
const pause = (ms) => new Promise((r) => setTimeout(r, ms));
let pw;
for (const candidate of [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean)) {
  if (fs.existsSync(candidate)) { const m = await import(pathToFileURL(candidate).href); pw = m.default || m; break; }
}
if (!pw) throw Error('Set LOOM_PLAYWRIGHT to playwright-core/index.mjs');
const original = '\ufeff---\r\ntitle: Do not normalize\r\n---\r\n\r\n# Title\r\n\r\n+ one\r\n  * nested\r\n+ [X] done\r\n\r\n| A    | B |\r\n|:-----|--:|\r\n| left | right |\r\n\r\n~~~~js\r\nconst x = 1;\r\n~~~~\r\n\r\n```mermaid\r\ngraph LR\r\n  A --> B\r\n```\r\n\r\n$$\r\nx^2 + y^2\r\n$$\r\n\r\n![relative](pixel.png)\r\n\r\n<div><script>window.__markdownPwned = 1</script></div>\r\n\r\nTail\r\n';

async function run(engine) {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-rich-' + engine + '-'));
  const env = { ...process.env, PATH: safePath(), ...runMarker(), HOME: root + '/home', XDG_CONFIG_HOME: root + '/config', XDG_STATE_HOME: root + '/state', XDG_CACHE_HOME: root + '/cache', XDG_RUNTIME_DIR: root + '/runtime', XDG_DATA_HOME: root + '/data', SHELL: '/bin/bash', LANG: 'C.UTF-8' };
  for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|CLAUDE_CONFIG_DIR$|CODEX_HOME$|HTTP_PROXY$|HTTPS_PROXY$|ALL_PROXY$|http_proxy$|https_proxy$|all_proxy$)/.test(k)) delete env[k];
  for (const dir of ['home', 'config', 'state', 'cache', 'runtime', 'data', 'project', 'other']) fs.mkdirSync(path.join(root, dir), { recursive: true });
  trackTestEnv(env);
  const project = path.join(root, 'project'), file = path.join(project, 'guide.md');
  fs.writeFileSync(file, original);
  const alias = path.join(project, 'CLAUDE.md');
  fs.linkSync(file, alias); fs.chmodSync(file, 0o640);
  const metadata = fs.statSync(file);
  fs.writeFileSync(path.join(project, 'pixel.png'), Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jS1kAAAAASUVORK5CYII=', 'base64'));
  const port = await freePort(), binary = loomdBinary(argv, root);
  const log = fs.openSync(path.join(root, 'server.log'), 'w');
  const server = spawn(binary, ['serve', '--local', '--daemon', '--port', String(port)], { env, stdio: ['ignore', log, log] });
  fs.closeSync(log);
  let browser, page;
  const until = async (fn, label, timeout = 20000) => {
    const end = Date.now() + timeout;
    while (Date.now() < end) { if (await fn()) return; await pause(80); }
    throw Error(`[${engine}] Timed out: ${label}`);
  };
  const ok = (value, label) => { if (!value) throw Error(`[${engine}] ${label}`); console.log(`✓ [${engine}] ${label}`); };
  try {
    const tokenFile = root + '/state/loom/token';
    await until(() => fs.existsSync(tokenFile), 'private token');
    const token = fs.readFileSync(tokenFile, 'utf8').trim(), base = 'http://127.0.0.1:' + port;
    const api = async (p, body, method = 'POST') => {
      const r = await fetch(base + p, { method, headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
      if (!r.ok) throw Error(`${method} ${p}: ${r.status} ${await r.text()}`);
      return r.json();
    };
    await until(async () => { try { return (await fetch(base + '/api/health', { headers: { Authorization: 'Bearer ' + token } })).ok; } catch { return false; } }, 'private daemon');
    const ws = await createProjectFixture(api, 'rich-markdown', [project]), other = await createProjectFixture(api, 'other', [path.join(root, 'other')]);
    browser = engine === 'webkit' ? await pw.webkit.launch({ headless: true, timeout: 60000 }) : await pw.chromium.launch({ executablePath: chromePath(), headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
    page = await browser.newPage({ viewport: { width: 1440, height: 1000 } });
    const errors = [], external = [];
    page.on('pageerror', (e) => errors.push(e.message));
    page.on('request', (r) => { if (/^https?:/.test(r.url()) && !r.url().startsWith(base)) external.push(r.url()); });
    await page.goto(base + '/?t=' + token);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
    const open = async () => {
      await page.evaluate(async ({ ws, file, ctx }) => { const m = await import('/js/file-view.js'); m.openFileView({ ws, path: file, ctx }); }, { ws: ws.id, file, ctx: 'root:' + project });
      await page.waitForSelector('.file-source-input');
    };
    const pane = () => page.locator('.file-view-pane').filter({ has: page.locator('.file-source-input, .rich-markdown-editor, .file-markdown') }).last();
    const state = () => page.evaluate((file) => {
      const p = __loom.term.allPanes().map((g) => g.files?.get?.(file)?.doc || (g.file?.path === file ? g : null)).find(Boolean);
      return p && { text: p.edit?.draft, dirty: p.edit?.dirty, remote: p.edit?.remote?.text, saving: !!p.edit?.saving };
    }, file);
    const save = async () => { await pane().getByRole('button', { name: '保存', exact: true }).click(); await until(async () => !(await state()).dirty && !(await state()).saving, 'save receipt'); };
    const source = () => pane().getByRole('textbox', { name: 'Markdown 源文', exact: true });
    const sourceMode = async () => { if (await pane().getByRole('button', { name: '源文', exact: true }).count()) await pane().getByRole('button', { name: '源文', exact: true }).click(); await page.waitForSelector('.file-source-input'); };
    const richMode = async () => { await pane().getByRole('button', { name: '所见即所得', exact: true }).click(); await page.waitForSelector('.rmd-document'); };
    const command = (id) => pane().locator(`[data-command="${id}"]`).click();
    const paragraphEnd = async () => {
      // Selection is fixture setup; input and commands below are native events.
      // Explicitly set it after scrolling, so pending WebKit/Chromium native
      // selectionchange events cannot leave the cursor at an earlier heading.
      await pane().locator('.rmd-document > p').last().evaluate(async (el) => {
        const { TextSelection } = await import('/vendor/rich-markdown/rich-markdown.mjs');
        const docs = __loom.term.allPanes().flatMap((g) => g.files ? [...g.files.values()].map((f) => f.doc).filter(Boolean) : [g]);
        const p = docs.find((d) => d.richEditor?.view.dom.contains(el));
        const view = p.richEditor.view, pos = view.posAtDOM(el, el.childNodes.length);
        view.dispatch(view.state.tr.setSelection(TextSelection.create(view.state.doc, pos))); view.focus();
      });
    };
    await open();
    ok((await state()).text === original && !(await state()).dirty, 'source is the default; original BOM/CRLF are retained');
    await richMode();
    await page.waitForSelector('.rmd-block-preview[data-rendered=true] svg', { timeout: 30000 });
    await until(() => pane().locator('img.rmd-image').evaluate((img) => img.naturalWidth === 1), 'relative image');
    ok(await pane().locator('.rmd-block-preview math').count() === 1, 'local MathML and the shared loom-bridge Mermaid render');
    ok(await pane().locator('.rmd-preserved').count() === 2 && await page.evaluate(() => window.__markdownPwned === undefined), 'front matter/HTML stay editable source blocks; document scripts never run');
    await sourceMode(); ok((await state()).text === original, 'source → rich → source is byte-exact without edits');
    await richMode();
    await pane().locator('.rmd-document h1').evaluate((el) => { el.focus(); const r = document.createRange(); r.selectNodeContents(el); r.collapse(false); const s = getSelection(); s.removeAllRanges(); s.addRange(r); });
    await page.keyboard.type('!');
    await until(async () => (await state()).dirty, 'rich input');
    ok((await state()).text === original.replace('# Title', '# Title!'), 'editing a heading leaves every other byte intact');
    await page.keyboard.press('Control+s');
    await until(() => fs.readFileSync(file, 'utf8') === original.replace('# Title', '# Title!'), 'keyboard save');
    ok(fs.readFileSync(alias, 'utf8') === original.replace('# Title', '# Title!') && fs.statSync(alias).ino === metadata.ino && fs.statSync(file).ino === metadata.ino, 'keyboard save updates every hard link and retains the shared inode');

    // Use the real slash menu and table commands, keeping PM selection in a cell.
    await paragraphEnd();
    await page.keyboard.press('End'); await page.keyboard.press('Enter');
    await page.keyboard.type('/table');
    await page.waitForSelector('#overlays .rmd-menu[data-native-overlay]');
    await page.keyboard.press('Control+w');
    await until(async () => await page.locator('.rmd-menu').count() === 0, 'Mod+W closes .rmd-menu without closing the file tab');
    ok(await pane().locator('.rmd-document').count() === 1, 'file tab remains open after Mod+W on .rmd-menu');
    for (let i = 0; i < 6; i++) await page.keyboard.press('Backspace');
    await page.keyboard.type('/table');
    await page.waitForSelector('#overlays .rmd-menu[data-native-overlay]');
    await page.screenshot({ path: path.join(shots, engine + '-slash-menu.png') });
    if (process.env.LOOM_E2E_APPEARANCE !== 'dark') {
      const originalLook = await page.evaluate(() => __loom.app.settings.uiAppearance);
      const beforeShadow = await page.locator('.rmd-menu').evaluate((el) => getComputedStyle(el).boxShadow);
      await page.evaluate(async (mode) => {
        const { applyAppearance } = await import('/js/appearance.js');
        __loom.app.settings.uiAppearance = mode === 'light' ? 'dark' : 'light'; applyAppearance();
      }, originalLook);
      const afterShadow = await page.locator('.rmd-menu').evaluate((el) => getComputedStyle(el).boxShadow);
      ok(beforeShadow !== afterShadow && beforeShadow !== 'none' && afterShadow !== 'none', 'open slash menu shadow follows the appearance');
      await page.evaluate(async (mode) => {
        const { applyAppearance } = await import('/js/appearance.js');
        __loom.app.settings.uiAppearance = mode; applyAppearance();
      }, originalLook);
    }
    await page.keyboard.press('Enter');
    await until(async () => await pane().locator('table').count() === 2, 'slash table insertion');
    const tableIndex = await pane().locator('table').evaluateAll((tables) => tables.findIndex((t) => t.textContent.includes('列 1')));
    const table = pane().locator('table').nth(tableIndex);
    ok(await table.locator('tr').count() === 3 && await table.locator('tr').first().locator('th').count() === 3, 'slash inserts a 3×3 Markdown table');
    for (const [label, rows, cols] of [['增加行', 4, 3], ['增加列', 4, 4], ['删除行', 3, 4], ['删除列', 3, 3]]) {
      await command('table-menu');
      if (label === '增加行') { await page.keyboard.press('ArrowDown'); await page.keyboard.press('Enter'); }
      else await page.getByRole('menuitem', { name: label, exact: true }).click();
      ok(await table.locator('tr').count() === rows && await table.locator('tr').first().locator('th,td').count() === cols, 'table: ' + label);
    }
    await paragraphEnd();
    await page.keyboard.press('Enter');
    await page.keyboard.type('/task'); await page.waitForSelector('.rmd-menu'); await page.keyboard.press('Enter');
    await page.keyboard.type('New task'); await page.keyboard.press('Enter'); await page.keyboard.press('Tab'); await page.keyboard.type('Nested item');
    ok(await pane().locator('.rmd-document ul ul').count() > 0, 'task/list editing supports nesting with Tab');
    await pane().locator('.rmd-task').filter({ hasText: 'New task' }).first().locator(':scope > input[type=checkbox]').check();
    ok((await state()).text.includes('[x] New task'), 'task checkbox updates persisted Markdown');

    // Toolbar image/link commands use the existing native-overlay dialogs.
    await command('image');
    await page.waitForSelector('.backdrop[data-native-overlay] .dialog');
    await page.locator('.dialog input').fill('pixel.png'); await page.locator('.dialog footer .primary').click();
    await command('link'); await page.locator('.dialog input').fill('https://example.com/docs'); await page.locator('.dialog footer .primary').click();
    ok((await state()).text.includes('https://example.com/docs') && (await state()).text.includes('![pixel.png](pixel.png)'), 'toolbar inserts an image and a safe link');
    await command('math'); await command('mermaid');
    await until(async () => await pane().locator('.rmd-block-preview math').count() === 2 && await pane().locator('.rmd-block-preview[data-rendered=true] svg').count() === 2, 'new math and Mermaid previews', 30000);
    await command('code'); await page.locator('.dialog input').fill('go'); await page.locator('.dialog footer .primary').click();
    ok((await state()).text.includes('```go'), 'toolbar inserts a language-tagged code block');
    await pane().getByRole('searchbox', { name: '在文件中查找', exact: true }).fill('Tail');
    await until(async () => await pane().locator('.rmd-search-hit').count() === 1, 'rich search highlights');
    await pane().getByRole('textbox', { name: '替换为', exact: true }).fill('Tail changed');
    await pane().getByRole('button', { name: '全部替换', exact: true }).click();
    await page.waitForSelector('.rmd-document');
    ok((await state()).text.includes('Tail changed'), 'find/replace changes the Markdown draft');
    const originalAppearance = await page.evaluate(() => __loom.app.settings.uiAppearance);
    const looks = process.env.LOOM_E2E_APPEARANCE === 'dark' ? [] : ['dark', 'light'];
    if (!looks.length) await page.screenshot({ path: path.join(shots, engine + '-dark.png') });
    for (const look of looks) {
      await page.evaluate(async (mode) => {
        const { applyAppearance } = await import('/js/appearance.js');
        __loom.app.settings.uiAppearance = mode; applyAppearance();
      }, look);
      await pause(300);
      ok(await pane().locator('.rmd-document').evaluate((el) => getComputedStyle(el).color === getComputedStyle(document.body).color), look + ' editor uses the page foreground');
      ok(await pane().locator('.rmd-toolbar').evaluate((el) => getComputedStyle(el).backgroundColor === getComputedStyle(document.body).backgroundColor), look + ' toolbar uses the page canvas');
      await page.screenshot({ path: path.join(shots, engine + '-' + look + '.png') });
    }
    if (looks.length) await page.evaluate(async (mode) => {
      const { applyAppearance } = await import('/js/appearance.js');
      __loom.app.settings.uiAppearance = mode; applyAppearance();
    }, originalAppearance);
    await save();
    let disk = fs.readFileSync(file, 'utf8');
    ok(disk.includes('|:-----|--:|\r\n') && disk.includes('~~~~js\r\nconst x = 1;\r\n~~~~') && disk.includes('+ one\r\n  * nested'), 'rich toolbar edits retain original alignment/fences/list symbols');
    await sourceMode();

    // Clean reload and independent three-way merge.
    disk += '\r\nexternal marker\r\n'; fs.writeFileSync(alias, disk);
    await until(async () => (await state()).text === disk, 'clean external refresh', 12000);
    ok(!(await state()).dirty, 'clean external update refreshes automatically');
    await source().fill((await source().inputValue()).replace('# Title!', '# Local Title!'));
    const remote = disk.replace('external marker', 'remote marker'); fs.writeFileSync(alias, remote);
    await page.waitForSelector('.file-conflict:not([hidden])', { timeout: 12000 });
    ok((await state()).text.includes('# Local Title!') && fs.readFileSync(file, 'utf8') === remote, 'dirty external update keeps both draft and disk');
    await pane().getByRole('button', { name: '合并', exact: true }).click();
    ok((await state()).text.includes('# Local Title!') && (await state()).text.includes('remote marker'), 'three-way merge keeps independent local and disk edits');
    await save();
    disk = fs.readFileSync(file, 'utf8');
    await source().fill((await source().inputValue()).replace('# Local Title!', '# My Title!'));
    const overlapping = disk.replace('# Local Title!', '# Remote Title!'); fs.writeFileSync(file, overlapping);
    await page.waitForSelector('.file-conflict:not([hidden])', { timeout: 12000 });
    await pane().getByRole('button', { name: '合并', exact: true }).click();
    ok((await state()).text.includes('<<<<<<< Argo') && await pane().getByRole('button', { name: '保存', exact: true }).isDisabled(), 'overlapping merge is editable and save stays blocked until markers are resolved');
    await source().fill(overlapping.replace('# Remote Title!', '# Resolved Title!')); await save();

    // Force a disk change after PUT starts: tests the server version check and
    // the page's actual ApiError.body.current path, independent of watch timing.
    disk = fs.readFileSync(file, 'utf8');
    await source().fill((await source().inputValue()).replace('Resolved Title!', 'Race local!'));
    let release, arrived;
    const gate = new Promise((r) => { release = r; }), sent = new Promise((r) => { arrived = r; });
    await page.route('**/api/files/content?*', async (route) => {
      if (route.request().method() === 'PUT') { arrived(); await gate; }
      await route.continue();
    });
    await pane().getByRole('button', { name: '保存', exact: true }).click(); await sent;
    const raceRemote = disk.replace('Resolved Title!', 'Race remote!'); fs.writeFileSync(alias, raceRemote); release();
    await page.waitForSelector('.file-conflict:not([hidden])'); await page.unroute('**/api/files/content?*');
    ok(fs.readFileSync(file, 'utf8') === raceRemote && (await state()).text.includes('Race local!'), '409 from a concurrent save never overwrites disk or loses the draft');
    await pane().getByRole('button', { name: '覆盖磁盘', exact: true }).click();
    await page.locator('.dialog footer').getByRole('button', { name: '覆盖磁盘', exact: true }).click();
    await until(async () => !(await state()).dirty && !(await state()).remote, 'explicit overwrite');
    ok(fs.readFileSync(file, 'utf8').includes('Race local!'), 'explicit overwrite saves against the observed remote revision');

    // Draft lifetime crosses workspace DOM disposal and protects page exit.
    await source().fill((await source().inputValue()) + '\nparked draft\n');
    const parked = (await state()).text;
    await page.evaluate((id) => __loom.switchWorkspace(id), other.id);
    ok(await page.evaluate(() => { const e = new Event('beforeunload', { cancelable: true }); window.dispatchEvent(e); return e.defaultPrevented; }), 'a detached dirty file still protects page exit');
    await page.evaluate((id) => __loom.switchWorkspace(id), ws.id); await open();
    ok((await state()).text === parked && (await state()).dirty, 'workspace navigation restores the exact dirty draft');
    await page.evaluate((file) => { const p = __loom.term.allPanes().find((g) => g.files?.has?.(file) || g.file?.path === file); void __loom.term.closePane(p.key); }, file);
    await page.waitForSelector('.dialog');
    await page.locator('.dialog footer').getByRole('button', { name: '继续编辑', exact: true }).click();
    ok((await state()).text === parked, 'canceling close keeps the draft');
    await page.evaluate((file) => { const p = __loom.term.allPanes().find((g) => g.files?.has?.(file) || g.file?.path === file); void __loom.term.closePane(p.key); }, file);
    await page.locator('.dialog footer').getByRole('button', { name: '保存', exact: true }).click();
    await until(async () => !(await state()), 'save before close');
    ok(fs.readFileSync(file, 'utf8') === parked, 'save-before-close writes the exact draft');
    await open();
    await source().fill((await source().inputValue()) + '\nthrow away\n');
    fs.writeFileSync(file, parked + '\r\nlatest disk\r\n');
    await page.waitForSelector('.file-conflict:not([hidden])', { timeout: 12000 });
    await pane().getByRole('button', { name: '放弃草稿', exact: true }).click();
    fs.writeFileSync(file, parked + '\r\nnewer disk\r\n');
    await page.locator('.dialog footer').getByRole('button', { name: '放弃草稿', exact: true }).click();
    await until(async () => !(await state()).dirty, 'discard reload');
    ok((await state()).text.endsWith('newer disk\r\n'), 'discard reloads the disk version after confirmation');
    const beforeReadonly = fs.readFileSync(alias, 'utf8');
    fs.chmodSync(alias, 0o444);
    await source().fill((await source().inputValue()) + '\nreadonly draft\n');
    await pane().getByRole('button', { name: '保存', exact: true }).click();
    await until(async () => !(await state()).saving, 'read-only save refusal');
    ok((await state()).dirty && (await state()).text.includes('readonly draft') && fs.readFileSync(alias, 'utf8') === beforeReadonly && (await pane().locator('.file-status').innerText()).includes('只读'), 'read-only failure preserves the browser draft and linked disk content');
    fs.chmodSync(alias, 0o640); await save();
    const savedMetadata = fs.statSync(file), aliasMetadata = fs.statSync(alias);
    ok(savedMetadata.ino === metadata.ino && aliasMetadata.ino === metadata.ino && savedMetadata.nlink === 2 && savedMetadata.uid === metadata.uid && savedMetadata.gid === metadata.gid && savedMetadata.mode === metadata.mode && fs.readFileSync(alias, 'utf8') === (await state()).text, 'all saves and conflicts preserve hard links, owner, permissions and exact alias bytes');
    ok(fs.readdirSync(project).every((name) => !name.startsWith('.argo-markdown-')), 'successful and rejected saves clean unused staging files');
    ok(external.length === 0, 'editor/diagrams/math/images work without public network requests');
    ok(errors.length === 0, 'no page errors: ' + JSON.stringify(errors));
    console.log(`[${engine}] ALL RICH MARKDOWN CHECKS PASSED`);
  } catch (e) {
    if (page) fs.writeFileSync(path.join(shots, engine + '-state.json'), JSON.stringify(await page.evaluate(() => __loom.term.allPanes().flatMap((g) => g.files ? [...g.files.values()].map((f) => f.doc).filter(Boolean) : [g]).filter((p) => p.edit).map((p) => ({ draft: p.edit.draft, doc: p.richEditor?.view.state.doc.toJSON(), selection: p.richEditor?.view.state.selection.toJSON() }))).catch(() => []), null, 2));
    if (page) { await page.screenshot({ path: path.join(shots, engine + '-failure.png') }).catch(() => {}); fs.writeFileSync(path.join(shots, engine + '-failure.txt'), await page.locator('body').innerText().catch(() => 'unavailable')); }
    throw e;
  } finally {
    await page?.close().catch(() => {}); await browser?.close().catch(() => {});
    await stopOwned(recordOwned(env), env); server.kill();
    if (!flag(argv, '--keep')) fs.rmSync(root, { recursive: true, force: true });
  }
}
let failed = false;
for (const engine of engines) { try { await run(engine); } catch (e) { failed = true; console.error(e.stack || e.message); } }
if (failed) process.exitCode = 1;

// FT65-02: Resources/browser/loom-sleep.js, the page probe the shell runs
// (callAsyncJavaScript, page world, main frame) before it releases a hidden
// tab. Runs on Playwright WebKit (the Mac shell's engine) and Chromium: each
// way a page keeps the user, each kind of edited field, an untouched form
// that must not count, and the scroll position the wake restores.
//   LOOM_PLAYWRIGHT=/path/to/playwright-core/index.mjs [PLAYWRIGHT_BROWSERS_PATH=…] \
//     node mac/Tests/BrowserJS/sleep-probe.mjs [--engine webkit|chromium|both]
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const here = dirname(fileURLToPath(import.meta.url));
const probe = readFileSync(join(here, '../../Resources/browser/loom-sleep.js'), 'utf8');
const pw = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
const at = process.argv.indexOf('--engine');
const engine = at > 0 ? process.argv[at + 1] : 'both';
const engines = engine === 'both' ? ['webkit', 'chromium'] : [engine];

const form = `<form><input id=t value="draft"><textarea id=a>note</textarea>
  <select id=s><option>one</option><option>two</option></select>
  <select id=d><option>one</option><option selected>two</option></select>
  <input id=c type=checkbox><input id=f type=file><input type=hidden id=h value=x></form>
  <div style="height:5000px;width:5000px"></div>`;
// [name, html, script run before the probe, unsaved?]
const cases = [
  ['untouched form, default selects', form, '', false],
  ['onbeforeunload returns a message', '<p>x', "window.onbeforeunload = () => 'leave?'", true],
  ['beforeunload listener preventDefault', '<p>x', "addEventListener('beforeunload', (e) => e.preventDefault())", true],
  ['beforeunload listener sets returnValue', '<p>x', "addEventListener('beforeunload', (e) => { e.returnValue = 'leave?'; })", true],
  ['beforeunload listener that allows leaving', '<p>x', "addEventListener('beforeunload', () => {})", false],
  ['typed into an input', form, "document.getElementById('t').value = 'draft 2'", true],
  ['typed into a textarea', form, "document.getElementById('a').value = 'note 2'", true],
  ['picked another option', form, "document.getElementById('s').selectedIndex = 1", true],
  ['picked away from the default selected', form, "document.getElementById('d').selectedIndex = 0", true],
  ['ticked a checkbox', form, "document.getElementById('c').checked = true", true],
  ['hidden field changed by script', form, "document.getElementById('h').value = 'y'", false],
];

let failed = 0;
for (const name of engines) {
  const browser = await pw[name].launch(name === 'chromium' ? { executablePath: process.env.LOOM_CHROME || undefined, args: ['--no-sandbox'] } : {});
  try {
    const page = await browser.newPage();
    const run = () => page.evaluate((body) => new Function(`return (async () => {\n${body}\n})()`)(), probe);
    for (const [label, html, setup, unsaved] of cases) {
      try {
        await page.setContent(html);
        if (setup) await page.evaluate(setup);
        const got = await run();
        assert.equal(got.unsaved, unsaved);
        console.log('ok  ', name, label);
      } catch (e) { failed++; console.log('FAIL', name, label, '\n', e.message); }
    }
    try {
      await page.setContent(form);
      await page.evaluate(() => window.scrollTo(120, 2400));
      const got = await run();
      assert.deepEqual({ x: got.x, y: got.y }, { x: 120, y: 2400 });
      console.log('ok  ', name, 'scroll position');
    } catch (e) { failed++; console.log('FAIL', name, 'scroll position', '\n', e.message); }
    try {
      await page.setContent(form);
      await page.setInputFiles('#f', { name: 'a.txt', mimeType: 'text/plain', buffer: Buffer.from('a') });
      assert.equal((await run()).unsaved, true);
      console.log('ok  ', name, 'chose a file');
    } catch (e) { failed++; console.log('FAIL', name, 'chose a file', '\n', e.message); }
  } finally {
    await browser.close();
  }
}
if (failed) { console.log(`${failed} failed`); process.exit(1); }
console.log('all passed');

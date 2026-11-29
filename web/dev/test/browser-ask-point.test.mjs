// `ask-user --point @eN` keeps an outline on the control for as long as the
// request waits (mac BrowserTabs.askUser → BrowserAutomation.pointSample). The
// Mac reads the control's box with __loomAgent.cueOf every few tenths of a
// second and moves the outline; these cases run that read in real headless
// Chromium (loom-agent.js in an isolated world, like the Mac's content world)
// against what a person does to the page while the request waits: scrolls it,
// makes it lay out again, navigates away.
import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, serve } from '../browser-agent-page.mjs';

const fixture = `<!doctype html><meta charset="utf-8"><title>设置</title>
<style>
  body { margin: 0; font: 14px sans-serif; overflow-anchor: none; }
  #spacer { height: 1500px; }
  #owner { display: block; margin-left: 40px; width: 160px; height: 32px; }
  #banner { height: 80px; background: #fee; }
  #pane { width: 300px; height: 120px; overflow: auto; border: 1px solid #999; margin-left: 40px; }
  #pane div { height: 600px; }
</style>
<div id="spacer">上面的内容</div>
<button id="owner">责任人</button>
<div id="pane"><div><button id="inner">面板内按钮</button></div></div>
<div style="height:1500px"></div>`;

let page, server, ref;
const refOf = (snap, re) => { const m = re.exec(snap); assert.ok(m, `${re} not in\n${snap}`); return m[1]; };
const cue = () => page.call(ref, 'cueOf');

test.before(async () => {
  server = await serve({ '/': fixture, '/other': '<!doctype html><title>别处</title><button>别的按钮</button>' });
  page = await openPage();
  await page.goto(server.origin + '/');
  ref = refOf((await page.snapshot()).text, /button "责任人" \[ref=(e\d+)\]/);
});
test.after(async () => { await page?.close(); await server?.close(); });

test('the box is read where the control is, without scrolling to it', async () => {
  assert.equal(await page.evaluate('scrollY'), 0);
  const at = await cue();
  assert.equal(at.name, '责任人');
  // Below the 700 px viewport: the Mac says "out of sight", it does not scroll there.
  assert.ok(at.rect.y > 1400, JSON.stringify(at));
  assert.deepEqual([at.rect.x, at.rect.width, at.rect.height], [40, 160, 32]);
  assert.equal(await page.evaluate('scrollY'), 0, 'reading the box must not scroll the page');
});

test('the box follows a scroll, then the control comes into view', async () => {
  const before = await cue();
  await page.evaluate('scrollTo(0, 1200)');
  const after = await cue();
  assert.equal(before.rect.y - after.rect.y, 1200);
  assert.ok(after.rect.y >= 0 && after.rect.y + after.rect.height <= 700, `in the viewport now: ${JSON.stringify(after)}`);
  assert.equal(await page.evaluate('scrollY'), 1200, 'only the user scrolled');
  await page.evaluate('scrollTo(0, 1300)');
  assert.equal((await cue()).rect.y, after.rect.y - 100);
});

test('the box follows a layout change', async () => {
  await page.evaluate('scrollTo(0, 1200)');
  const before = await cue();
  await page.evaluate(`(() => { const b = document.createElement('div'); b.id = 'banner'; document.body.prepend(b); })()`);
  const pushed = await cue();
  assert.equal(pushed.rect.y - before.rect.y, 80, 'a banner above pushes the control down');
  await page.evaluate(`document.getElementById('owner').style.marginLeft = '200px'`);
  assert.equal((await cue()).rect.x, 200);
  await page.evaluate(`document.getElementById('owner').style.width = '240px'`);
  assert.equal((await cue()).rect.width, 240);
  await page.evaluate(`document.getElementById('banner').remove(); document.getElementById('owner').removeAttribute('style')`);
  assert.deepEqual((await cue()).rect, before.rect, 'back where it was');
});

// The Mac draws nothing for a control with no box and tells the Agent why; it
// never fails the request.
test('a hidden control has no box; a removed one is gone', async () => {
  await page.evaluate(`document.getElementById('owner').style.display = 'none'`);
  const hidden = await cue();
  assert.equal(hidden.rect, null);
  await page.evaluate(`document.getElementById('owner').style.display = ''`);
  assert.ok((await cue()).rect, 'shown again, outlined again');
  await page.evaluate(`document.getElementById('owner').remove()`);
  await assert.rejects(cue(), /找不到 e\d+.*页面已变化/);
});

test('a ref of the old document is gone after the page navigates', async () => {
  const other = refOf((await page.snapshot()).text, /button "面板内按钮" \[ref=(e\d+)\]/);
  assert.ok((await page.call(other, 'cueOf')).rect, 'known before');
  await page.goto(server.origin + '/other');
  await assert.rejects(page.call(other, 'cueOf'), /找不到 e\d+/);
});

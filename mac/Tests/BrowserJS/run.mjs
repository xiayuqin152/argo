// Runs Resources/browser/{playwright-injected,loom-agent,loom-frame,netidle}.js
// in headless Chromium against agent.html (TESTPLAN B-CMD-04/05/09/14, v1.8
// LNA), shots.html (v1.24 element boxes, fixed-bar hiding, --wait-idle
// counters) and the iframe/drag fixtures of web/dev (v1.42: same- and
// cross-origin frames on two loopback ports, nested; dnd-kit style pointer,
// HTML5 DnD and slider pages; scrolled, bordered and scaled frames). The
// scripts run in a CDP isolated world in every frame, like Loom's
// WKContentWorld; web/dev/browser-frames.mjs composes the frames the way
// BrowserPageFrames does on the Mac; clicks, drags and text go through CDP
// Input (trusted), like the shell's NSEvents. WKWebView itself is only
// testable on a Mac.
//   PLAYWRIGHT_CORE=/path/to/playwright-core CHROMIUM=/path/to/chrome node mac/Tests/BrowserJS/run.mjs
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { inflateSync } from 'node:zlib';
import { createRequire } from 'node:module';
import { dirname, join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { wrapPage, script } from '../../../web/dev/browser-agent-page.mjs';
import { FRAME_FLAGS } from '../../../web/dev/browser-frames.mjs';
import { serveTwo } from '../../../web/dev/browser-fixtures.mjs';
import { frameCases, dragCases } from '../../../web/dev/browser-scenarios.mjs';
import { historyCases, historyPages } from '../../../web/dev/browser-history-scenarios.mjs';
import { demoCases, demoPages } from '../../../web/dev/browser-demo-scenarios.mjs';
import { testPages } from '../../../web/dev/browser-fixtures.mjs';
import { ariaCases, ariaPages } from '../../../web/dev/browser-aria-scenarios.mjs';

const here = dirname(fileURLToPath(import.meta.url));
const require = createRequire(import.meta.url);
const { chromium } = require(process.env.PLAYWRIGHT_CORE || 'playwright-core');
const netidle = script('netidle.js');

// Minimal PNG decoder (8-bit RGB/RGBA, non-interlaced) for pixel checks.
function decodePNG(buf) {
  let pos = 8, width = 0, height = 0, channels = 0;
  const idat = [];
  while (pos < buf.length) {
    const len = buf.readUInt32BE(pos), type = buf.toString('latin1', pos + 4, pos + 8);
    const data = buf.subarray(pos + 8, pos + 8 + len);
    if (type === 'IHDR') {
      width = data.readUInt32BE(0); height = data.readUInt32BE(4);
      assert.equal(data[8], 8, 'bit depth'); assert.equal(data[12], 0, 'interlace');
      channels = { 2: 3, 6: 4 }[data[9]];
    } else if (type === 'IDAT') idat.push(data);
    pos += 12 + len;
  }
  const raw = inflateSync(Buffer.concat(idat));
  const stride = width * channels, out = Buffer.alloc(stride * height);
  for (let y = 0; y < height; y++) {
    const f = raw[y * (stride + 1)], line = raw.subarray(y * (stride + 1) + 1, (y + 1) * (stride + 1));
    for (let i = 0; i < stride; i++) {
      const a = i >= channels ? out[y * stride + i - channels] : 0, b = y ? out[(y - 1) * stride + i] : 0;
      const c = y && i >= channels ? out[(y - 1) * stride + i - channels] : 0;
      let v = line[i];
      if (f === 1) v += a; else if (f === 2) v += b; else if (f === 3) v += (a + b) >> 1;
      else if (f === 4) { const p = a + b - c, pa = Math.abs(p - a), pb = Math.abs(p - b), pc = Math.abs(p - c); v += pa <= pb && pa <= pc ? a : pb <= pc ? b : c; }
      out[y * stride + i] = v & 255;
    }
  }
  return { width, height, px: (x, y) => Array.from(out.subarray(y * stride + x * channels, y * stride + x * channels + 3)) };
}

const browser = await chromium.launch({ executablePath: process.env.CHROMIUM || undefined, args: ['--no-sandbox', ...FRAME_FLAGS] });
let failed = 0;
async function test(name, fn) {
  try { await fn(); console.log('ok  ', name); } catch (e) { failed++; console.log('FAIL', name, '\n', e); }
}
// A Playwright page driven over its CDPSession like web/dev/test's pages.
async function framePage(context, opts = {}) {
  const pw = await context.newPage();
  const cdp = await context.newCDPSession(pw);
  const vp = pw.viewportSize() || { width: 1000, height: 700 };
  const page = await wrapPage({
    send: (method, params) => cdp.send(method, params), on: (event, fn) => cdp.on(event, fn), close: () => pw.close(),
    width: vp.width, height: vp.height, ...opts,
  });
  return { pw, page };
}
try {
  const { pw, page } = await framePage(await browser.newContext({ viewport: { width: 1000, height: 700 } }));
  await page.goto(pathToFileURL(join(here, 'agent.html')).href);
  await pw.waitForFunction(() => document.getElementById('frame').contentDocument?.getElementById('inner'));
  const events = () => pw.evaluate(() => window.events.splice(0));

  let snap;
  await test('isolated world: page cannot see the agent', async () => {
    assert.equal(await pw.evaluate(() => typeof window.__loomAgent + typeof window.__loomPW), 'undefinedundefined');
  });
  await test('snapshot has refs, shadow DOM and same-origin iframe content', async () => {
    snap = (await page.snapshot()).text;
    assert.match(snap, /button "提交" \[ref=e\d+\]/);
    assert.match(snap, /button "影子按钮" \[ref=e\d+\]/);
    assert.match(snap, /- iframe \[ref=e\d+\] \[frame f\d+ [^\]]+\]:\n\s+- button "框内按钮" \[ref=f\d+e\d+\]/);
    assert.match(snap, /textbox "姓名"/);
    assert.match(snap, /你好，世界/);
  });
  const ref = (re) => re.exec(snap)[1];
  await test('snapshot -i lists only interactive elements', async () => {
    const i = (await page.snapshot({ interactive: true })).text;
    assert.match(i, /^- button "提交" \[ref=e\d+\]/m);
    assert.doesNotMatch(i, /你好，世界/);
    assert.doesNotMatch(i, /heading/);
  });
  await test('refs are stable across snapshots', async () => {
    const again = (await page.snapshot()).text;
    assert.equal(/button "提交" \[ref=(e\d+)\]/.exec(again)[1], ref(/button "提交" \[ref=(e\d+)\]/));
    assert.equal(/button "框内按钮" \[ref=(f\d+e\d+)\]/.exec(again)[1], ref(/button "框内按钮" \[ref=(f\d+e\d+)\]/));
  });
  await test('click by ref: @eN, eN and ref=eN, trusted', async () => {
    const r = ref(/button "提交" \[ref=(e\d+)\]/);
    for (const form of ['@' + r, r, 'ref=' + r]) await page.click(await page.actionable(form, 'click'));
    assert.deepEqual(await events(), ['click b1 true', 'click b1 true', 'click b1 true']);
  });
  await test('click scrolls an off-screen element into view first', async () => {
    const p = await page.actionable(ref(/button "底部按钮" \[ref=(e\d+)\]/), 'click');
    assert.ok(p.y > 0 && p.y < 700, `y=${p.y}`);
    await page.click(p);
    assert.deepEqual(await events(), ['click far true']);
  });
  await test('click in shadow DOM and in the iframe (offset by border and padding)', async () => {
    await page.click(await page.actionable(ref(/button "影子按钮" \[ref=(e\d+)\]/), 'click'));
    await page.click(await page.frames.actionPoint(ref(/button "框内按钮" \[ref=(f\d+e\d+)\]/), 'click'));
    assert.deepEqual(await events(), ['click shadow true', 'click inner true']);
  });
  await test('fill: focus + select, then native text input replaces the value', async () => {
    const r = ref(/textbox "姓名" \[ref=(e\d+)\]/);
    assert.deepEqual(await page.call(r, 'fillPrepare', '新值😀'), { mode: 'needsinput', empty: false, before: '旧值', focused: true });
    await page.insertText('新值😀');
    assert.equal(await page.call(r, 'valueOf'), '新值😀');
    assert.deepEqual(await events(), ['input 新值😀']);
  });
  await test('fill refuses a button', async () => {
    await assert.rejects(page.actionable(ref(/button "提交" \[ref=(e\d+)\]/), 'fill'), /不是可输入的元素/);
  });
  await test('select by value or label fires change; unknown value is an error', async () => {
    const r = ref(/combobox "城市" \[ref=(e\d+)\]/);
    assert.deepEqual(await page.call(r, 'select', '重庆'), ['cq']);
    assert.deepEqual(await events(), ['change cq']);
    await assert.rejects(page.call(r, 'select', '上海'), /没有值或文字为「上海」的选项/);
  });
  await test('find has the semantics of Playwright getByRole/getByText/getByLabel/getByPlaceholder', async () => {
    await pw.evaluate(() => { document.getElementById('name').placeholder = '请输入姓名'; });
    const cases = [
      [{ role: 'button' }, pw.getByRole('button')],
      [{ role: 'button', name: '按钮' }, pw.getByRole('button', { name: '按钮' })],
      [{ role: 'button', name: '提交', exact: true }, pw.getByRole('button', { name: '提交', exact: true })],
      [{ role: 'button', name: '提', exact: true }, pw.getByRole('button', { name: '提', exact: true })],
      [{ role: 'link' }, pw.getByRole('link')],
      [{ text: '你好' }, pw.getByText('你好')],
      [{ text: '中文文本：你好，世界', exact: true }, pw.getByText('中文文本：你好，世界', { exact: true })],
      [{ label: '姓名' }, pw.getByLabel('姓名')],
      [{ label: '城' }, pw.getByLabel('城')],
      [{ placeholder: '姓名' }, pw.getByPlaceholder('姓名')],
      [{ placeholder: '姓名', exact: true }, pw.getByPlaceholder('姓名', { exact: true })],
    ];
    for (const [q, locator] of cases) {
      // Playwright locators stop at iframes; find also searches frames (f2e…).
      const ours = (await page.find({ ...q, limit: 200 })).matches.filter(m => !m.ref.startsWith('f'));
      assert.equal(ours.length, await locator.count(), JSON.stringify(q));
    }
  });
  await test('bad and stale refs are readable errors', async () => {
    await assert.rejects(page.actionable('xyz', 'click'), /不是有效的元素引用/);
    await assert.rejects(page.actionable('e99999', 'click'), /找不到 e99999/);
    await assert.rejects(page.actionable('f99e1', 'click'), /先执行 snapshot/);
  });
  await test('ordinary page keeps native permissions/scripts (no LNA override)', async () => {
    const native = await pw.evaluate(() => String(navigator.permissions.query).includes('[native code]'));
    assert.equal(native, true);
  });
  await test('synthetic hover emits pointer/mouse enter+moves once, leaves old target, and hovers disabled controls', async () => {
    await pw.evaluate(() => {
      window.hoverLog = [];
      const types = ['click', 'pointerover', 'pointerenter', 'pointermove', 'pointerout', 'pointerleave',
        'mouseover', 'mouseenter', 'mousemove', 'mouseout', 'mouseleave'];
      const track = (el, name) => { for (const t of types) el.addEventListener(t, e => window.hoverLog.push(`${name}:${t}:${e.isTrusted}`)); };
      const b1 = document.getElementById('b1');
      track(b1, 'b1');
      const add = (id, text, disabled) => {
        const b = document.createElement('button');
        b.id = id; b.disabled = disabled;
        const label = document.createElement('span');
        label.textContent = text;
        b.appendChild(label);
        b.style.cssText = 'display:block;width:120px;height:30px';
        b1.after(b); track(b, id);
      };
      add('hover-b2', '第二个按钮', false);
      add('hover-b3', '禁用按钮', true);
      document.getElementById('hover-b3').addEventListener('mouseover', e => { window.hoverChild = e.target.localName; });
    });
    const b1 = ref(/button "提交" \[ref=(e\d+)\]/);
    const at1 = await page.actionable(b1, 'hover');
    await page.frames.commitWrite({ ref: b1 });
    assert.equal(at1.hidden, false, 'visible pages keep the native hover path');
    await page.call(b1, 'syntheticHover', at1.x, at1.y);
    assert.deepEqual(await pw.evaluate(() => window.hoverLog.splice(0)), [
      'b1:pointerover:false', 'b1:pointerenter:false', 'b1:mouseover:false', 'b1:mouseenter:false',
      'b1:pointermove:false', 'b1:mousemove:false',
    ]);
    await page.call(b1, 'syntheticHover', at1.x, at1.y);
    assert.deepEqual(await pw.evaluate(() => window.hoverLog.splice(0)),
      ['b1:pointermove:false', 'b1:mousemove:false'], 'same element does not repeat enter/over');

    const b2 = (await page.find({ role: 'button', name: '第二个按钮', exact: true })).matches[0].ref;
    const at2 = await page.actionable(b2, 'hover');
    await page.frames.commitWrite({ ref: b2 });
    await page.call(b2, 'syntheticHover', at2.x, at2.y);
    assert.deepEqual(await pw.evaluate(() => window.hoverLog.splice(0)), [
      'b1:pointerout:false', 'b1:pointerleave:false', 'b1:mouseout:false', 'b1:mouseleave:false',
      'hover-b2:pointerover:false', 'hover-b2:pointerenter:false', 'hover-b2:mouseover:false', 'hover-b2:mouseenter:false',
      'hover-b2:pointermove:false', 'hover-b2:mousemove:false',
    ]);

    const b3 = (await page.find({ role: 'button', name: '禁用按钮', exact: true })).matches[0].ref;
    const at3 = await page.actionable(b3, 'hover');
    assert.equal(at3.ok, true, 'disabled controls stay hoverable');
    await page.frames.commitWrite({ ref: b3 });
    await page.call(b3, 'syntheticHover', at3.x, at3.y);
    assert.equal(await pw.evaluate(() => window.hoverChild), 'span', 'mouseover bubbles from the rendered label');
    const log3 = await pw.evaluate(() => window.hoverLog.splice(0));
    assert.deepEqual(log3.filter(x => x.startsWith('hover-b3:')), [
      'hover-b3:pointerover:false', 'hover-b3:pointerenter:false', 'hover-b3:mouseover:false', 'hover-b3:mouseenter:false',
      'hover-b3:pointermove:false', 'hover-b3:mousemove:false',
    ]);
    // A moving target after actionability must not dispatch to its replacement.
    await pw.evaluate(() => { document.getElementById('hover-b3').style.transform = 'translateX(200px)'; });
    await assert.rejects(page.call(b3, 'syntheticHover', at3.x, at3.y), /悬停位置已变化或被遮挡/);
    assert.deepEqual(await pw.evaluate(() => window.hoverLog), []);
    await pw.evaluate(() => {
      document.getElementById('hover-b2')?.remove();
      document.getElementById('hover-b3')?.remove();
      window.hoverLog = [];
    });
  });

  await test('text, hasText, pageSize, boxes', async () => {
    assert.match(await page.frames.text(), /你好，世界/);
    assert.equal(await page.frames.hasText('你好'), true);
    assert.equal(await page.frames.hasText('框内按钮'), true, 'frame text counts');
    assert.equal(await page.frames.hasText('不存在的字'), false);
    const s = await page.agent('pageSize');
    assert.ok(s.height > 2400 && s.viewportHeight === 700);
    const b = await page.agent('boxes', 300);
    assert.ok(b.length > 0 && b.every(x => /^(f\d+)?e\d+$/.test(x.ref) && x.width > 0));
  });
  // v1.24: screenshot --ref/--selector boxes, fixed bars, --wait-idle.
  const ctx2 = await browser.newContext({ viewport: { width: 800, height: 600 }, deviceScaleFactor: 2 });
  // netidle.js in the page world at document start, like the WKUserScript.
  const { pw: shots, page: shotPage } = await framePage(ctx2, { scale: 2, pageScripts: [netidle] });
  let release, releaseImage;
  const slowGate = new Promise(r => { release = r; });
  const imageGate = new Promise(r => { releaseImage = r; });
  await shots.route('http://loom.test/**', async route => {
    const url = new URL(route.request().url());
    if (url.pathname === '/shots.html') return route.fulfill({ contentType: 'text/html', body: readFileSync(join(here, 'shots.html')) });
    if (url.pathname === '/slow') { await slowGate; return route.fulfill({ body: 'ok' }); }
    if (url.pathname === '/fail') return route.abort();
    if (url.pathname === '/slow.png') { await imageGate; return route.fulfill({ status: 404, body: '' }); }
    return route.fulfill({ status: 404, body: '' });
  });
  await shots.goto('http://loom.test/shots.html');
  const agent2 = (method, ...args) => shotPage.agent(method, ...args);
  const pending = () => shots.evaluate(() => globalThis[Symbol.for('loom.netPending')]());
  // Viewport pixels of a page-coordinate box, as the shell maps them (dpr 2).
  async function viewportShot() { return decodePNG(await shots.screenshot()); }
  const same = (a, b) => a.every((v, i) => Math.abs(v - b[i]) <= 8);

  await test('selectorBox: scrolls into view, page coordinates, matches, pixels line up at dpr 2', async () => {
    const b = await agent2('selectorBox', '#target');
    assert.deepEqual([b.x, b.y, b.width, b.height, b.matches, b.devicePixelRatio], [100, 1500, 300, 120, 1, 2]);
    const scroll = await shots.evaluate(() => [scrollX, scrollY]);
    assert.ok(scroll[1] > 1000, `scrolled to ${scroll}`);
    const img = await viewportShot();
    const vx = (b.x - scroll[0]) * 2, vy = (b.y - scroll[1]) * 2, w = b.width * 2, h = b.height * 2;
    const red = [255, 0, 0];
    for (const [x, y] of [[vx + 1, vy + 1], [vx + w - 2, vy + 1], [vx + 1, vy + h - 2], [vx + w - 2, vy + h - 2], [vx + w / 2, vy + h / 2]])
      assert.ok(same(img.px(x, y), red), `inside ${x},${y} = ${img.px(x, y)}`);
    for (const [x, y] of [[vx - 3, vy + h / 2], [vx + w + 2, vy + h / 2], [vx + w / 2, vy + h + 2]])
      assert.ok(!same(img.px(x, y), red), `outside ${x},${y} = ${img.px(x, y)}`);
    assert.equal((await agent2('selectorBox', '.dup')).matches, 2);
    await assert.rejects(agent2('selectorBox', '[['), /不是合法的 CSS 选择器/);
    await assert.rejects(agent2('selectorBox', '#missing'), /找不到选择器对应的元素/);
  });
  await test('elementBox: a ref inside a same-origin iframe includes the frame border and padding', async () => {
    const snap2 = (await shotPage.snapshot()).text;
    const r = /button "绿块" \[ref=(f\d+e\d+)\]/.exec(snap2);
    assert.ok(r, snap2);
    const b = await shotPage.frames.elementBox(r[1]);
    // iframe at 50,400 + 4px border + 6px padding, block at 20,10 inside.
    assert.deepEqual([b.x, b.y, b.width, b.height], [80, 420, 100, 40]);
    const scroll = await shots.evaluate(() => [scrollX, scrollY]);
    const img = await viewportShot();
    const cx = (b.x - scroll[0] + b.width / 2) * 2, cy = (b.y - scroll[1] + b.height / 2) * 2;
    assert.ok(same(img.px(cx, cy), [0, 255, 0]), `center ${img.px(cx, cy)}`);
    assert.ok(same(img.px((b.x - scroll[0]) * 2 + 1, (b.y - scroll[1]) * 2 + 1), [0, 255, 0]));
    await assert.rejects(shotPage.frames.elementBox('e99999'), /找不到 e99999/);
  });
  await test('hideFixed hides fixed and sticky bars (beating !important) and restoreFixed puts them back', async () => {
    await shots.evaluate(() => { document.getElementById('header').style.setProperty('visibility', 'visible'); });
    assert.equal(await agent2('hideFixed'), 2);
    assert.deepEqual(await shots.evaluate(() => ['header', 'bar'].map(id => getComputedStyle(document.getElementById(id)).visibility)), ['hidden', 'hidden']);
    assert.equal(await agent2('hideFixed'), 2, 'idempotent');
    assert.equal(await agent2('restoreFixed'), 2);
    assert.deepEqual(await shots.evaluate(() => ['header', 'bar'].map(id => document.getElementById(id).style.visibility)), ['visible', '']);
    assert.deepEqual(await shots.evaluate(() => ['header', 'bar'].map(id => getComputedStyle(document.getElementById(id)).visibility)), ['visible', 'visible']);
  });
  await test('netidle counts unfinished fetch and XHR in the page world and looks native', async () => {
    assert.equal(await pending(), 0);
    assert.equal(await shots.evaluate(() => String(fetch).includes('[native code]') && String(XMLHttpRequest.prototype.send).includes('[native code]')), true);
    await shots.evaluate(() => {
      window.done = [];
      fetch('/slow').then(r => r.text()).then(t => done.push('fetch ' + t));
      const x = new XMLHttpRequest(); x.open('GET', '/slow'); x.onloadend = () => done.push('xhr ' + x.status); x.send();
    });
    assert.equal(await pending(), 2);
    assert.equal(await shotPage.frames.world(`typeof globalThis[Symbol.for('loom.netPending')]`), 'undefined', 'Agent world has its own globals');
    release();
    await shots.waitForFunction(() => window.done.length === 2);
    assert.equal(await pending(), 0);
    await shots.evaluate(() => fetch('/fail').catch(() => 0));
    assert.equal(await pending(), 0, 'a failed fetch is no longer pending');
  });
  await test('idleState: load, fonts, loading images, resource count', async () => {
    const s1 = await agent2('idleState');
    assert.equal(s1.ready, true);
    assert.equal(s1.fonts, 'loaded');
    assert.equal(s1.images, 0);
    await shots.evaluate(() => { const i = new Image(); i.id = 'late'; i.src = '/slow.png'; document.body.prepend(i); });
    assert.equal((await agent2('idleState')).images, 1, 'an image still loading blocks idle');
    releaseImage();
    await shots.waitForFunction(() => document.getElementById('late').complete);
    const s2 = await agent2('idleState');
    assert.equal(s2.images, 0);
    assert.ok(s2.resources > s1.resources, `${s2.resources} > ${s1.resources}`);
  });


  // Document-scoped refs: after navigation the new document must not resolve
  // a ref string from the old document by coincidence.
  const navContext = await browser.newContext({ viewport: { width: 1000, height: 700 } });
  try {
    const { pw: navPw, page: nav } = await framePage(navContext);
    const agentURL = pathToFileURL(join(here, 'agent.html')).href;
    await nav.goto(agentURL);
    await navPw.waitForFunction(() => document.getElementById('frame').contentDocument?.getElementById('inner'));
    const oldSnap = (await nav.snapshot()).text;
    const oldRef = /button "提交" \[ref=(e\d+)\]/.exec(oldSnap)?.[1];
    const oldFrameRef = /button "框内按钮" \[ref=(f\d+e\d+)\]/.exec(oldSnap)?.[1];
    assert.ok(oldRef && oldFrameRef, oldSnap);
    await nav.goto(agentURL + '?second-document');
    await navPw.waitForFunction(() => document.getElementById('frame').contentDocument?.getElementById('inner'));
    await test('refs are document-scoped and do not silently retarget after navigation', async () => {
      await assert.rejects(nav.actionable(oldRef, 'click'), /先执行 snapshot/);
      await assert.rejects(nav.actionable(oldFrameRef, 'click'), new RegExp(`@${oldFrameRef} 所在的 iframe 已(重新加载|移除)，请重新 snapshot`));
      assert.deepEqual(await navPw.evaluate(() => window.events), []);
    });
  } finally {
    await navContext.close();
  }

  // v1.42 iframes and drag: the web/dev scenarios on two loopback origins.
  const servers = await serveTwo(other => ({ ...testPages(other), ...demoPages(other), ...historyPages(other), ...ariaPages(other) }));
  const contexts = [];
  async function contextPage(viewport, opts) {
    const context = await browser.newContext({ viewport });
    contexts.push(context);
    const { page: p } = await framePage(context, opts);
    return { ...p, close: () => context.close() };
  }
  try {
    const env = {
      A: servers.A, B: servers.B,
      openPage: ({ width = 1000, height = 700, ...opts } = {}) => contextPage({ width, height }, opts),
    };
    env.page = await env.openPage();
    for (const [name, fn] of [...frameCases(env), ...dragCases(env), ...demoCases(env), ...historyCases(env), ...ariaCases(env)]) await test(name, fn);
  } finally {
    for (const c of contexts) await c.close().catch(() => {});
    await servers.close();
  }
  await ctx2.close();
} finally {
  await browser.close();
}
if (failed) { console.log(`${failed} failed`); process.exit(1); }
console.log('all passed');

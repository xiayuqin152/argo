// iframes in real headless Chromium (api.md v1.42): one agent instance per
// frame document, composed the way the Mac does it (browser-frames.mjs).
// Two loopback ports give real cross-origin frames: main (A) > same-origin
// frame (A) > cross-origin login (B) > frame back on A, plus a
// document.write frame with no frame script (local to its parent). The
// cases live in browser-scenarios.mjs (also run by mac/Tests/BrowserJS).
import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, serve } from '../browser-agent-page.mjs';
import { serveTwo } from '../browser-fixtures.mjs';
import { frameCases, refOf } from '../browser-scenarios.mjs';

const env = { openPage };
let servers;
test.before(async () => {
  servers = await serveTwo();
  Object.assign(env, { A: servers.A, B: servers.B, page: await openPage({ width: 1000, height: 700 }) });
});
test.after(async () => { await env.page?.close(); await servers?.close(); });
for (const [name, fn] of frameCases(env)) test(name, fn);

test('BUG-09: shadow-DOM-hosted and slotted iframes support actions, localFrames order, frameFocused and focusedIn', async () => {
  const remoteSrv = await serve({
    '/shadow-child': `<!doctype html><meta charset="utf-8"><style>body{margin:0;padding:8px}</style>
      <button id="rbtn" type="button">插槽跨源按钮</button>
      <input id="rinp" aria-label="插槽跨源输入">
      <script>
        document.getElementById('rbtn').addEventListener('click', (e) => {
          top.postMessage('remote-click:' + e.isTrusted, '*');
        });
      </script>`,
  });
  const hostSrv = await serve({
    '/': `<!doctype html><meta charset="utf-8"><style>body{margin:0;padding:12px}</style>
      <button id="top-btn" type="button">顶层外按钮</button>
      <div id="slot-host">
        <iframe id="slotted-remote" title="插槽跨源框" src="${remoteSrv.origin}/shadow-child" style="width:240px;height:70px;border:1px solid #888"></iframe>
        <iframe id="slotted-local" title="插槽本地框" style="width:220px;height:60px;border:1px solid #888"></iframe>
      </div>
      <div id="outer-host"></div>
      <iframe id="light-local" title="普通本地框" style="width:220px;height:60px;border:1px solid #888"></iframe>
      <script>
        window.events = [];
        window.addEventListener('message', (e) => window.events.push(String(e.data)));

        // Slotted iframes inside shadow root between two shadow iframes (checks ariaSnapshot order).
        const slotHost = document.getElementById('slot-host');
        const slotShadow = slotHost.attachShadow({ mode: 'open' });
        const slotBefore = document.createElement('iframe');
        slotBefore.title = '插槽前本地框';
        slotBefore.style.cssText = 'width:220px;height:60px;border:1px solid #888';
        const slotEl = document.createElement('slot');
        const slotAfter = document.createElement('iframe');
        slotAfter.title = '插槽后本地框';
        slotAfter.style.cssText = 'width:220px;height:60px;border:1px solid #888';
        slotShadow.append(slotBefore, slotEl, slotAfter);

        // Nested open shadow roots hosting a document.write local iframe.
        const outerHost = document.getElementById('outer-host');
        const outerShadow = outerHost.attachShadow({ mode: 'open' });
        const innerHost = document.createElement('div');
        outerShadow.append(innerHost);
        const innerShadow = innerHost.attachShadow({ mode: 'open' });

        const shadowLocal = document.createElement('iframe');
        shadowLocal.title = '影子本地框';
        shadowLocal.style.cssText = 'width:260px;height:70px;border:1px solid #888;display:block';
        innerShadow.append(shadowLocal);

        function fillLocal(frame, label, tag) {
          const d = frame.contentDocument;
          d.open();
          d.write('<!doctype html><meta charset="utf-8"><body style="margin:0;padding:6px">'
            + '<button id="b" type="button">' + label + '</button>'
            + '<input id="i" aria-label="' + label + '输入">'
            + '<script>document.getElementById("b").addEventListener("click", (e) => top.postMessage("' + tag + ':" + e.isTrusted, "*"));</' + 'script>'
            + '</body>');
          d.close();
        }
        fillLocal(slotBefore, '插槽前按钮', 'slot-before');
        fillLocal(document.getElementById('slotted-local'), '插槽内按钮', 'slotted');
        fillLocal(slotAfter, '插槽后按钮', 'slot-after');
        fillLocal(shadowLocal, '影子本地按钮', 'shadow-local');
        fillLocal(document.getElementById('light-local'), '普通本地按钮', 'light-local');
      </script>`,
  });
  const page = await openPage({ width: 1000, height: 700 });
  try {
    await page.goto(hostSrv.origin + '/');
    await page.frames.waitFrames(1);

    const snap = (await page.snapshot()).text;
    assert.match(snap, /button "插槽跨源按钮" \[ref=(f\d+e\d+)\]/);
    assert.match(snap, /button "影子本地按钮" \[ref=(f\d+e\d+)\]/);

    // localFrames discovers shadow-hosted & slotted local frames in Playwright ariaSnapshot order.
    const foundButtons = await page.find({ role: 'button' });
    assert.deepEqual(
      foundButtons.matches.map((m) => m.name),
      ['顶层外按钮', '插槽前按钮', '插槽内按钮', '插槽后按钮', '影子本地按钮', '普通本地按钮', '插槽跨源按钮'],
    );

    const waitEvent = async (want) => {
      const start = Date.now();
      while (Date.now() - start < 3000) {
        const list = await page.evaluate('window.events.slice()');
        if (list.includes(want)) return list;
        await new Promise((r) => setTimeout(r, 20));
      }
      assert.fail(`missing event ${want}: ${JSON.stringify(await page.evaluate('window.events.slice()'))}`);
    };

    // Click and focus inside slotted cross-origin iframe: iframeAt & frameFocused succeed.
    const remoteBtn = refOf(snap, /button "插槽跨源按钮" \[ref=(f\d+e\d+)\]/);
    const remotePt = await page.frames.actionPoint(remoteBtn, 'click');
    assert.equal(remotePt.ok, true, JSON.stringify(remotePt));
    await page.click(remotePt);
    await waitEvent('remote-click:true');

    const remoteInp = refOf(snap, /textbox "插槽跨源输入" \[ref=(f\d+e\d+)\]/);
    assert.equal(await page.call(remoteInp, 'focus'), true);
    const remoteDoc = [...page.frames.docs.values()].find((d) => d.alive && !d.isMain && d.url.endsWith('/shadow-child'));
    assert.ok(remoteDoc && remoteDoc.path?.length === 1);
    assert.equal(await page.frames.main('frameFocused', [], remoteDoc.path[0]), true);

    await page.evaluate('document.getElementById("top-btn").focus()');
    assert.equal(await page.frames.main('frameFocused', [], remoteDoc.path[0]), false);

    // Click and focus inside nested-shadow local iframe: focusedIn walks nested ShadowRoot.host chains.
    const localBtn = refOf(snap, /button "影子本地按钮" \[ref=(f\d+e\d+)\]/);
    const localPt = await page.frames.actionPoint(localBtn, 'click');
    assert.equal(localPt.ok, true, JSON.stringify(localPt));
    await page.click(localPt);
    await waitEvent('shadow-local:true');

    const localInp = refOf(snap, /textbox "影子本地按钮输入" \[ref=(f\d+e\d+)\]/);
    assert.equal(await page.call(localInp, 'focus'), true, 'focusedIn must return true for nested-shadow local iframe');
    const prep = await page.call(localInp, 'fillPrepare', 'abc');
    assert.equal(prep.focused, true, 'fillPrepare.focused must be true for nested-shadow local iframe');
  } finally {
    await page.close();
    await hostSrv.close();
    await remoteSrv.close();
  }
});

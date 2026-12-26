// Stage 62: browser agent glue fixes in real headless Chromium (loom-agent.js):
// - user/agent facing errors name argo-cli browser (not the retired loomd name)
// - root/empty hit targets and parent-overflow clipping are not false overlays
// - shadow-DOM clipping, nested scrollports, and sticky/fixed bar avoidance
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { openPage, serve, resources } from '../browser-agent-page.mjs';

const here = path.dirname(fileURLToPath(import.meta.url));
const agentPath = path.join(resources, 'loom-agent.js');

const pages = {
  '/messages': `<!doctype html><meta charset="utf-8"><title>提示</title>
    <button id="plain" type="button">普通按钮</button>`,
  '/clip-frame': `<!doctype html><meta charset="utf-8"><title>父层裁剪</title>
    <style>body{margin:0}</style>
    <div id="clipper" style="position:relative;width:200px;height:100px;overflow:hidden">
      <iframe id="f" src="/clip-child" style="position:absolute;left:150px;top:10px;width:200px;height:80px;border:0"></iframe>
    </div>
    <script>
      window.events = [];
      addEventListener('message', (e) => events.push(String(e.data)));
    </script>`,
  '/clip-child': `<!doctype html><meta charset="utf-8"><style>body{margin:0}</style>
    <button id="c" type="button" style="position:absolute;left:120px;top:20px;width:60px;height:30px;border:0;padding:0"
      onclick="parent.postMessage('clip-click:' + event.isTrusted, '*')">裁切按钮</button>`,
  '/sticky': `<!doctype html><meta charset="utf-8"><title>吸顶</title>
    <style>
      body{margin:0;font:14px sans-serif}
      #scroller{position:relative;width:400px;height:100px;overflow:auto;margin:20px 0 0 20px;border:1px solid #ccc}
      #header{position:sticky;top:0;height:85px;background:#dde;z-index:5}
      #filler{height:400px}
      #target{display:block;width:160px;height:40px;border:0;margin-left:20px}
    </style>
    <div id="scroller">
      <div id="header">吸顶栏</div>
      <div id="filler"></div>
      <button id="target" type="button">吸顶目标</button>
      <div style="height:400px"></div>
    </div>
    <script>
      window.events = [];
      document.getElementById('target').addEventListener('click', () => events.push('sticky-click'));
    </script>`,
  '/fixed-footer': `<!doctype html><meta charset="utf-8"><title>底栏</title>
    <style>
      body{margin:0;font:14px sans-serif}
      #scroller{position:fixed;left:20px;bottom:0;width:400px;height:200px;overflow:auto;border:1px solid #ccc}
      #filler{height:500px}
      #target{display:block;width:160px;height:40px;border:0;margin-left:20px}
      #footer{position:fixed;left:0;right:0;bottom:0;height:150px;background:#eed;z-index:9}
    </style>
    <div id="scroller">
      <div id="filler"></div>
      <button id="target" type="button">底栏目标</button>
      <div style="height:400px"></div>
    </div>
    <div id="footer">底栏</div>
    <script>
      window.events = [];
      document.getElementById('target').addEventListener('click', () => events.push('footer-click'));
    </script>`,
  '/nested-scroll': `<!doctype html><meta charset="utf-8"><title>嵌套滚动</title>
    <style>
      body{margin:0;font:14px sans-serif}
      #outer{position:relative;width:400px;height:180px;overflow:auto;margin:10px;border:1px solid #ccc}
      #outer-spacer{height:700px}
      #inner{position:relative;width:300px;height:120px;overflow:auto;border:1px solid #999}
      #inner-spacer{height:700px}
      #nested{display:block;width:140px;height:30px;border:0;margin-left:10px}
    </style>
    <div id="outer">
      <div id="outer-spacer"></div>
      <div id="inner">
        <div id="inner-spacer"></div>
        <button id="nested" type="button">嵌套滚动</button>
        <div style="height:300px"></div>
      </div>
      <div style="height:300px"></div>
    </div>
    <script>
      window.events = [];
      document.getElementById('nested').addEventListener('click', () => events.push('nested-click'));
    </script>`,
  '/pe-none': `<!doctype html><meta charset="utf-8"><title>指针穿透</title>
    <style>body{margin:0}</style>
    <button id="b" type="button" style="width:120px;height:40px;border:0;padding:0">无指针目标</button>`,
  '/self-pe-none': `<!doctype html><meta charset="utf-8"><title>自身指针穿透</title>
    <style>body{margin:0}</style>
    <button id="b" type="button" style="width:120px;height:40px;border:0;padding:0">自身穿透目标</button>`,
  '/pseudo-mask': `<!doctype html><meta charset="utf-8"><title>伪元素遮罩</title>
    <style>
      body{margin:0}
      html::before{content:'';position:fixed;inset:0;background:rgba(0,0,0,.2);z-index:999}
    </style>
    <button id="b" type="button" style="width:120px;height:40px;border:0;padding:0">伪元素遮罩目标</button>`,
  '/hidden-local': `<!doctype html><meta charset="utf-8"><title>隐藏裁剪</title>
    <style>body{margin:0}</style>
    <div id="clip" style="position:relative;width:200px;height:100px;overflow:hidden">
      <iframe id="f" style="position:absolute;left:150px;top:10px;width:200px;height:80px;border:0"></iframe>
    </div>
    <script>
      const d = document.getElementById('f').contentDocument;
      d.open();
      d.write('<!doctype html><meta charset="utf-8"><style>body{margin:0}</style>'
        + '<div id="innerHidden" style="position:relative;width:150px;height:60px;overflow:hidden">'
        + '<button id="t" type="button" style="position:absolute;left:120px;top:40px;width:60px;height:20px;border:0;padding:0">隐藏容器</button>'
        + '<div style="height:300px"></div></div>');
      d.close();
    </script>`,
  '/scaled-clip': `<!doctype html><meta charset="utf-8"><title>缩放裁剪</title>
    <style>body{margin:0}</style>
    <div style="transform:scale(0.5);transform-origin:0 0;width:400px;height:200px">
      <div id="clipper" style="position:relative;width:200px;height:100px;overflow:hidden">
        <button id="sb" type="button" style="position:absolute;left:160px;top:20px;width:160px;height:40px;border:0;padding:0">缩放裁剪</button>
      </div>
    </div>
    <script>
      window.events = [];
      document.getElementById('sb').addEventListener('click', () => events.push('scaled-click'));
    </script>`,
  '/shadow-fallback': `<!doctype html><meta charset="utf-8"><title>影子裁剪</title>
    <style>body{margin:0}</style>
    <div id="host" style="position:relative;width:50px;height:40px;overflow:hidden;margin:20px"></div>
    <script>
      window.events = [];
      const sr = document.getElementById('host').attachShadow({ mode: 'open' });
      const btn = document.createElement('button');
      btn.id = 'shadow-btn';
      btn.type = 'button';
      btn.textContent = '影子裁切按钮';
      btn.style.cssText = 'position:absolute;left:0;top:0;width:120px;height:40px;border:0;padding:0';
      btn.addEventListener('click', () => events.push('shadow-click'));
      sr.appendChild(btn);
    </script>`,
};

let page, server;
const refOf = (snap, re) => { const m = re.exec(snap); assert.ok(m, `${re} not in\n${snap}`); return m[1]; };
const waitEvents = async (done, timeout = 2000) => {
  const start = Date.now();
  for (;;) {
    const list = await page.evaluate('window.events.slice()');
    if (done(list)) return list;
    if (Date.now() - start > timeout) return list;
    await new Promise((r) => setTimeout(r, 20));
  }
};

test.before(async () => {
  server = await serve(pages);
  page = await openPage({ width: 1000, height: 700 });
});
test.after(async () => { await page?.close(); await server?.close(); });

test('user-facing errors name argo-cli browser and no loomd browser remains', async () => {
  const source = fs.readFileSync(agentPath, 'utf8');
  assert.doesNotMatch(source, /loomd browser/);
  assert.match(source, /argo-cli browser snapshot/);

  await page.goto(server.origin + '/messages');
  const snap = (await page.snapshot()).text;
  const ref = refOf(snap, /button "普通按钮" \[ref=(e\d+)\]/);
  await assert.rejects(page.agent('select', ref, ['x']), (e) => {
    assert.match(e.message, /argo-cli browser snapshot --root/);
    assert.match(e.message, /argo-cli browser find/);
    assert.doesNotMatch(e.message, /loomd browser/);
    return true;
  });
});

test('frameHit treats parent overflow clipping as not covered, real overlays still covered', async () => {
  await page.goto(server.origin + '/clip-frame');
  await page.frames.waitFrames(1);
  // (280, 50) lies on the iframe but outside its 200px-wide overflow:hidden parent.
  assert.equal(await page.agent('frameHit', [], 0, 280, 50), null);
  await page.evaluate(`document.body.insertAdjacentHTML('beforeend',
    '<div id="overlay" style="position:fixed;left:250px;top:0;width:100px;height:100px;z-index:9"></div>')`);
  try {
    const covered = await page.agent('frameHit', [], 0, 280, 50);
    assert.equal(typeof covered, 'string');
    assert.match(covered, /<div id="overlay"/);
  } finally {
    await page.evaluate(`document.getElementById('overlay')?.remove()`);
  }
});

test('iframe clipped by parent overflow reveals and clicks instead of reporting <html> covered', async () => {
  await page.goto(server.origin + '/clip-frame');
  await page.frames.waitFrames(1);
  const snap = (await page.snapshot()).text;
  const ref = refOf(snap, /button "裁切按钮" \[ref=(f\d+e\d+)\]/);
  const at = await page.frames.actionPoint(ref, 'click', 3000);
  assert.equal(at.ok, true, JSON.stringify(at));
  await page.click(at);
  const events = await waitEvents((list) => list.includes('clip-click:true'));
  assert.ok(events.includes('clip-click:true'), JSON.stringify(events));
  assert.ok(await page.evaluate(`document.getElementById('clipper').scrollLeft`) > 0);
});

test('sticky header covering the center is avoided in one attempt', async () => {
  await page.goto(server.origin + '/sticky');
  const snap = (await page.snapshot()).text;
  const ref = refOf(snap, /button "吸顶目标" \[ref=(e\d+)\]/);
  const at = await page.actionable(ref, 'click');
  assert.equal(at.ok, true, JSON.stringify(at));
  const below = await page.evaluate(`(() => {
    const h = document.getElementById('header').getBoundingClientRect();
    const s = document.getElementById('scroller').getBoundingClientRect();
    return { headerBottom: h.bottom, scrollerTop: s.top, scrollerBottom: s.bottom };
  })()`);
  assert.ok(at.y >= below.headerBottom - 0.5 && at.y <= below.scrollerBottom, JSON.stringify([at, below]));
  await page.click(at);
  assert.deepEqual(await waitEvents((list) => list.length > 0), ['sticky-click']);
});

test('fixed footer covering the center is avoided by alternate alignment', async () => {
  await page.goto(server.origin + '/fixed-footer');
  const snap = (await page.snapshot()).text;
  const ref = refOf(snap, /button "底栏目标" \[ref=(e\d+)\]/);
  const at = await page.actionable(ref, 'click');
  assert.equal(at.ok, true, JSON.stringify(at));
  const footerTop = await page.evaluate(`document.getElementById('footer').getBoundingClientRect().top`);
  assert.ok(at.y < footerTop, JSON.stringify([at, footerTop]));
  await page.click(at);
  assert.deepEqual(await waitEvents((list) => list.length > 0), ['footer-click']);
});

test('nested scrollports are scrolled into view and clicked', async () => {
  await page.goto(server.origin + '/nested-scroll');
  const snap = (await page.snapshot()).text;
  const ref = refOf(snap, /button "嵌套滚动" \[ref=(e\d+)\]/);
  const at = await page.actionable(ref, 'click');
  assert.equal(at.ok, true, JSON.stringify(at));
  const scroll = await page.evaluate(`({
    outer: document.getElementById('outer').scrollTop,
    inner: document.getElementById('inner').scrollTop,
  })`);
  assert.ok(scroll.outer > 0 && scroll.inner > 0, JSON.stringify(scroll));
  await page.click(at);
  assert.deepEqual(await waitEvents((list) => list.length > 0), ['nested-click']);
});

test('geometric fallback penetrates shadow hosts and picks a visible point', async () => {
  await page.goto(server.origin + '/shadow-fallback');
  await page.frames.world(`(() => {
    window.__realIO = window.IntersectionObserver;
    window.IntersectionObserver = class { observe() {} disconnect() {} };
    return true;
  })()`);
  try {
    const snap = (await page.snapshot()).text;
    const ref = refOf(snap, /button "影子裁切按钮" \[ref=(e\d+)\]/);
    const at = await page.actionable(ref, 'click');
    assert.equal(at.ok, true, JSON.stringify(at));
    assert.ok(at.x >= 20 && at.x <= 70, `click point must stay inside the 50px visible host: ${at.x}`);
    await page.click(at);
    assert.deepEqual(await waitEvents((list) => list.length > 0), ['shadow-click']);
  } finally {
    await page.frames.world(`(() => {
      if (window.__realIO) { window.IntersectionObserver = window.__realIO; delete window.__realIO; }
      return true;
    })()`);
  }
});

test('target pointer-events, body pointer-events and pseudo-element masks stay covered', async () => {
  // body pointer-events: none makes the hit land on <html>, an ancestor of the target.
  await page.goto(server.origin + '/pe-none');
  await page.evaluate(`document.body.style.pointerEvents = 'auto'`);
  let snap = (await page.snapshot()).text;
  let ref = refOf(snap, /button "无指针目标" \[ref=(e\d+)\]/);
  await page.evaluate(`document.body.style.pointerEvents = 'none'`);
  let a = await page.actionable(ref, 'click');
  assert.equal(a.ok, false, JSON.stringify(a));
  assert.equal(a.reason, 'covered');
  assert.match(a.detail, /<html|<body/);

  // The target itself not receiving pointer events also lands on an ancestor.
  await page.goto(server.origin + '/self-pe-none');
  snap = (await page.snapshot()).text;
  ref = refOf(snap, /button "自身穿透目标" \[ref=(e\d+)\]/);
  await page.evaluate(`document.getElementById('b').style.pointerEvents = 'none'`);
  a = await page.actionable(ref, 'click');
  assert.equal(a.ok, false, JSON.stringify(a));
  assert.equal(a.reason, 'covered');
  assert.match(a.detail, /<html|<body/);

  // A full-screen html::before pseudo-element covers the target while hitting <html>.
  await page.goto(server.origin + '/pseudo-mask');
  snap = (await page.snapshot()).text;
  ref = refOf(snap, /button "伪元素遮罩目标" \[ref=(e\d+)\]/);
  a = await page.actionable(ref, 'click');
  assert.equal(a.ok, false, JSON.stringify(a));
  assert.equal(a.reason, 'covered');
  assert.match(a.detail, /<html/);
});

test('overflow: hidden layout clipping is never treated as a scrollport', async () => {
  await page.goto(server.origin + '/hidden-local');
  await new Promise((r) => setTimeout(r, 100));
  const snap = (await page.snapshot()).text;
  const ref = refOf(snap, /button "隐藏容器" \[ref=(f\d+e\d+)\]/);
  const a = await page.actionable(ref, 'click');
  assert.equal(a.ok, false, JSON.stringify(a));
  assert.equal(a.reason, 'outside_viewport');
  const scroll = await page.evaluate(`(() => {
    const d = document.getElementById('f').contentDocument;
    const hidden = d.getElementById('innerHidden');
    return { top: hidden.scrollTop, left: hidden.scrollLeft, page: scrollY };
  })()`);
  assert.deepEqual(scroll, { top: 0, left: 0, page: 0 });
});

test('scaled ancestor clipping in geometric fallback stays exact', async () => {
  await page.goto(server.origin + '/scaled-clip');
  await page.frames.world(`(() => {
    window.__realIO = window.IntersectionObserver;
    window.IntersectionObserver = class { observe() {} disconnect() {} };
    return true;
  })()`);
  try {
    const snap = (await page.snapshot()).text;
    const ref = refOf(snap, /button "缩放裁剪" \[ref=(e\d+)\]/);
    const at = await page.actionable(ref, 'click');
    assert.equal(at.ok, true, JSON.stringify(at));
    assert.ok(at.x > 80 && at.x < 100, `x must stay inside the 100px rendered clip: ${at.x}`);
    assert.ok(at.y > 10 && at.y < 30, `y must stay inside the 50px rendered clip: ${at.y}`);
    await page.click(at);
    assert.deepEqual(await waitEvents((list) => list.length > 0), ['scaled-click']);
  } finally {
    await page.frames.world(`(() => {
      if (window.__realIO) { window.IntersectionObserver = window.__realIO; delete window.__realIO; }
      return true;
    })()`);
  }
});

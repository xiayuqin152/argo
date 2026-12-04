// Actionability and fill in real headless Chromium (loom-agent.js in an
// isolated world, trusted CDP input): covered, disabled, animating, hidden and
// off-screen targets; React-style controlled inputs; contenteditable.
import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, serve, actionPoint } from '../browser-agent-page.mjs';

const fixture = `<!doctype html><meta charset="utf-8"><title>动作</title>
<style>
  body { margin: 0; font: 14px sans-serif; }
  #mask { position: fixed; left: 0; top: 0; width: 300px; height: 120px; background: rgba(0,0,0,.3); }
  #mover { position: absolute; left: 0; top: 200px; }
  .moving { animation: slide .4s linear infinite; }
  @keyframes slide { from { transform: translateX(0); } to { transform: translateX(200px); } }
</style>
<button id="under" style="position:absolute;left:20px;top:20px">被遮挡</button>
<div id="mask" class="modal-mask"></div>
<button id="dis" disabled style="position:absolute;left:20px;top:150px">禁用按钮</button>
<button id="mover" class="moving">移动按钮</button>
<div style="position:absolute;top:260px;left:20px">
  <label>姓名 <input id="name" value="旧值"></label>
  <input id="react" aria-label="受控输入">
  <div id="ce" contenteditable="true" role="textbox" aria-label="富文本">旧内容</div>
  <input id="date" type="date" aria-label="日期">
  <input id="ro" readonly value="只读" aria-label="只读框">
  <button id="pressme">按键目标</button>
</div>
<div style="height:3000px"></div>
<button id="far">远处按钮</button>
<script>
  window.events = [];
  for (const id of ['under', 'mover', 'far', 'pressme']) document.getElementById(id).addEventListener('click', (e) => events.push('click ' + id + ' ' + e.isTrusted));
  document.getElementById('pressme').addEventListener('keydown', (e) => events.push('key ' + e.key + ' ' + (document.activeElement && document.activeElement.id)));
  document.getElementById('name').addEventListener('input', (e) => events.push('input ' + e.target.value + ' ' + e.isTrusted));
  // React's inputValueTracking: an own "value" property on the node records
  // the value React last rendered; onChange fires only when an input event
  // sees the DOM value differ from it.
  const input = document.getElementById('react');
  const desc = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value');
  let tracked = input.value;
  Object.defineProperty(input, 'value', { configurable: true, get() { return desc.get.call(this); }, set(v) { tracked = String(v); desc.set.call(this, v); } });
  input.addEventListener('input', () => { const now = desc.get.call(input); if (now !== tracked) { tracked = now; events.push('react onChange ' + now); } });
  input.addEventListener('change', () => events.push('change ' + desc.get.call(input)));
  document.getElementById('ce').addEventListener('input', (e) => events.push('ce input ' + e.target.textContent));
  document.getElementById('date').addEventListener('change', (e) => events.push('date change ' + e.target.value));
</script>`;

let page, server;
const events = () => page.evaluate('window.events.splice(0)');
const refOf = (snap, re) => { const m = re.exec(snap); assert.ok(m, `${re} not in\n${snap}`); return m[1]; };
let snap;

test.before(async () => {
  server = await serve({ '/': fixture });
  page = await openPage();
  await page.goto(server.origin + '/');
  snap = await page.snapshot().then((s) => s.text);
});
test.after(async () => { await page?.close(); await server?.close(); });

test('covered element: reason names the covering element, then succeeds once it is gone', async () => {
  const ref = refOf(snap, /button "被遮挡" \[ref=(e\d+)\]/);
  const a = await page.actionable(ref, 'click');
  assert.equal(a.ok, false);
  assert.equal(a.reason, 'covered');
  assert.match(a.detail, /<div id="mask" class="modal-mask"><\/div>/);
  setTimeout(() => page.evaluate('document.getElementById("mask").remove()'), 300);
  const b = await actionPoint(page, ref, 'click', 3000);
  assert.equal(b.ok, true, JSON.stringify(b));
  await page.click(b);
  assert.deepEqual(await events(), ['click under true']);
});

test('disabled element is not clickable; hover does not need enabled', async () => {
  const ref = refOf(snap, /button "禁用按钮" \[disabled\] \[ref=(e\d+)\]/);
  assert.deepEqual(await page.actionable(ref, 'click'), { ok: false, reason: 'disabled' });
  assert.equal((await page.actionable(ref, 'hover')).ok, true);
});

test('animating element is not stable until the animation stops', async () => {
  const ref = refOf(snap, /button "移动按钮" \[ref=(e\d+)\]/);
  assert.deepEqual(await page.actionable(ref, 'click'), { ok: false, reason: 'not_stable' });
  setTimeout(() => page.evaluate('document.getElementById("mover").classList.remove("moving")'), 300);
  const b = await actionPoint(page, ref, 'click', 3000);
  assert.equal(b.ok, true, JSON.stringify(b));
  await page.click(b);
  assert.deepEqual(await events(), ['click mover true']);
});

test('hidden element is not visible; off-screen element scrolls into view', async () => {
  const far = refOf(snap, /button "远处按钮" \[ref=(e\d+)\]/);
  const a = await page.actionable(far, 'click');
  assert.equal(a.ok, true);
  assert.ok(a.y > 0 && a.y < 700, `y=${a.y}`);
  await page.click(a);
  assert.deepEqual(await events(), ['click far true']);
  await page.evaluate('document.getElementById("far").style.visibility = "hidden"');
  assert.deepEqual(await page.actionable(far, 'click'), { ok: false, reason: 'not_visible' });
  await page.evaluate('document.getElementById("far").style.visibility = ""; scrollTo(0, 0)');
});

test('fill: trusted native text input replaces the selected value', async () => {
  const ref = refOf(snap, /textbox "姓名" \[ref=(e\d+)\]/);
  assert.equal((await page.actionable(ref, 'fill')).ok, true);
  const prep = await page.agent('fillPrepare', ref, '新值😀');
  assert.deepEqual(prep, { mode: 'needsinput', empty: false, before: '旧值', focused: true });
  await page.insertText('新值😀');
  assert.deepEqual(await page.agent('fillVerify', ref, '新值😀', prep.before), { value: '新值😀', method: 'native' });
  assert.deepEqual(await events(), ['input 新值😀 true']);
});

test('fill: React-style controlled input gets onChange when native input did not land', async () => {
  const ref = refOf(snap, /textbox "受控输入" \[ref=(e\d+)\]/);
  const prep = await page.agent('fillPrepare', ref, 'abc');
  // No native input arrived (e.g. focus moved away): the script path sets the
  // value past the page's tracker and fires input + change.
  assert.deepEqual(await page.agent('fillVerify', ref, 'abc', prep.before), { value: 'abc', method: 'script' });
  assert.deepEqual(await events(), ['react onChange abc', 'change abc']);
  // A page that reformats native input keeps its own value.
  await page.agent('fillPrepare', ref, 'x');
  await page.insertText('x');
  await page.evaluate('document.getElementById("react").value = "X-formatted"');
  assert.deepEqual(await page.agent('fillVerify', ref, 'x', 'abc'), { value: 'X-formatted', method: 'native' });
  await page.evaluate('document.activeElement.blur()');
  assert.deepEqual(await events(), ['react onChange x', 'change X-formatted']);
});

test('fill: contenteditable, natively and through the script path', async () => {
  const ref = refOf(snap, /textbox "富文本" \[ref=(e\d+)\]/);
  assert.equal((await page.actionable(ref, 'fill')).ok, true);
  const prep = await page.agent('fillPrepare', ref, '新内容');
  assert.equal(prep.mode, 'needsinput');
  await page.insertText('新内容');
  assert.deepEqual(await page.agent('fillVerify', ref, '新内容', prep.before), { value: '新内容', method: 'native' });
  assert.deepEqual(await events(), ['ce input 新内容']);
  const again = await page.agent('fillPrepare', ref, '脚本内容');
  assert.deepEqual(await page.agent('fillVerify', ref, '脚本内容', again.before), { value: '脚本内容', method: 'script' });
  assert.deepEqual(await events(), ['ce input 脚本内容']);
});

test('fill: value-typed input is set page-side with change; readonly and buttons are refused', async () => {
  const date = refOf(snap, /textbox "日期" \[ref=(e\d+)\]/);
  assert.equal((await page.agent('fillPrepare', date, '2026-11-02')).mode, 'done');
  assert.deepEqual(await events(), ['date change 2026-11-02']);
  const ro = refOf(snap, /textbox "只读框" \[ref=(e\d+)\]/);
  assert.deepEqual(await page.actionable(ro, 'fill'), { ok: false, reason: 'readonly' });
  const button = refOf(snap, /button "按键目标" \[ref=(e\d+)\]/);
  await assert.rejects(page.actionable(button, 'fill'), /不是可输入的元素/);
});

test('press with a ref focuses the element first', async () => {
  const ref = refOf(snap, /button "按键目标" \[ref=(e\d+)\]/);
  assert.equal((await page.actionable(ref, 'press')).ok, true);
  assert.equal(await page.agent('focus', ref), true);
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
  const ev = await events();
  assert.ok(ev.includes('key Enter pressme'), JSON.stringify(ev));
});

test('stale and malformed refs are readable errors', async () => {
  await assert.rejects(page.actionable('xyz', 'click'), /不是有效的元素引用/);
  await assert.rejects(page.actionable('e1', 'click'), /找不到 e1/);
  const ref = refOf(snap, /button "按键目标" \[ref=(e\d+)\]/);
  await page.evaluate('document.getElementById("pressme").remove()');
  await assert.rejects(page.actionable(ref, 'click'), /页面已变化/);
});

// B-04: the shell's outline and top bar get the element's box and accessible
// name (never its value); cueOf never scrolls, cueFocused reads the focus.
test('action cues: actionable names its target; cueOf/cueFocused give box and name without scrolling', async () => {
  const name = refOf(snap, /textbox "姓名" \[ref=(e\d+)\]/);
  const a = await page.actionable(name, 'fill');
  assert.equal(a.ok, true, JSON.stringify(a));
  assert.equal(a.name, '姓名');
  await page.evaluate('scrollTo(0, 0)');
  const far = refOf(snap, /button "远处按钮" \[ref=(e\d+)\]/);
  const cue = await page.call(far, 'cueOf');
  assert.equal(cue.name, '远处按钮');
  assert.ok(cue.rect && cue.rect.y >= 3000, JSON.stringify(cue));
  assert.equal(await page.evaluate('scrollY'), 0, 'cueOf must not scroll the page');
  await page.evaluate('document.getElementById("name").focus()');
  const focused = await page.agent('cueFocused');
  assert.equal(focused.name, '姓名');
  assert.ok(focused.rect.width > 0, JSON.stringify(focused));
  assert.ok(!JSON.stringify(focused).includes('旧值'), 'the field value never reaches the cue');
  await page.evaluate('document.activeElement.blur()');
  assert.equal(await page.agent('cueFocused'), null);
});

test('occluded / display-asleep IntersectionObserver stall falls back to geometric intersection without timing out', async () => {
  await page.evaluate(`
    window.__realIO = window.IntersectionObserver;
    window.IntersectionObserver = class {
      observe() {}
      disconnect() {}
    };
    const wrap = document.createElement('div');
    wrap.id = 'occluded-clip-wrap';
    wrap.style.cssText = 'width:1px;height:1px;overflow:hidden;position:relative;';
    const fixedBtn = document.createElement('button');
    fixedBtn.id = 'occluded-fixed-btn';
    fixedBtn.textContent = '锁屏悬浮按钮';
    fixedBtn.style.cssText = 'position:fixed;left:24px;top:24px;width:120px;height:36px;z-index:9999;';
    wrap.appendChild(fixedBtn);
    document.body.appendChild(wrap);
  `);
  try {
    const s = await page.snapshot();
    const fixedRef = refOf(s.text, /button "锁屏悬浮按钮" \[ref=(e\d+)\]/);
    const t0 = Date.now();
    const a = await page.actionable(fixedRef, 'click');
    const elapsed = Date.now() - t0;
    assert.equal(a.ok, true, JSON.stringify(a));
    assert.ok(elapsed < 600, `expected fast geometric fallback when IntersectionObserver is paused, took ${elapsed}ms`);
  } finally {
    await page.evaluate(`
      if (window.__realIO) { window.IntersectionObserver = window.__realIO; delete window.__realIO; }
      document.getElementById('occluded-clip-wrap')?.remove();
    `);
  }
});

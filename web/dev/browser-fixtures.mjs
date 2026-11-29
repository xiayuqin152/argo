// Fixture pages for the browser Agent tests (web/dev/test and
// mac/Tests/BrowserJS): two loopback servers give real cross-origin frames.
// Pages log with log(): into window.events, and from a frame also to the
// top window, so a test reads one list.
import { serve } from './browser-agent-page.mjs';

const post = (what) => `top.postMessage({ ev: ${what} }, '*')`;
const LOG = `<script>window.events = []; function log(x) { events.push(x); if (top !== window) top.postMessage({ ev: x }, '*'); }
addEventListener('message', (e) => { if (e.data && e.data.ev && top === window) events.push(e.data.ev); });</script>`;

export const framePages = (other) => ({
  '/': `<!doctype html><meta charset="utf-8"><title>多层</title>
<style>body{margin:0;font:14px sans-serif} iframe{display:block}</style>
<button id="top">顶层按钮</button>
<iframe id="same" title="同源" src="/same" style="width:640px;height:300px;border:3px solid #333;padding:5px"></iframe>
<iframe id="blank" title="空白编辑器" style="width:300px;height:60px"></iframe>
<script>
  window.events = [];
  addEventListener('message', (e) => { if (e.data && e.data.ev) events.push(e.data.ev); });
  const d = document.getElementById('blank').contentDocument;
  d.open(); d.write('<button onclick="parent.events.push(\\'click local \\' + event.isTrusted)">本地按钮</button>'); d.close();
</script>`,
  '/same': `<!doctype html><meta charset="utf-8"><style>body{margin:0}</style><p>同源内容</p>
<iframe id="cross" title="登录" src="${other()}/login" style="width:560px;height:200px;border:4px solid #888;padding:6px"></iframe>`,
  '/login': `<!doctype html><meta charset="utf-8"><title>登录页</title><style>body{margin:0;font:14px sans-serif}</style>
<label>账号 <input id="user" oninput="${post("'input ' + this.value + ' ' + event.isTrusted")}"></label>
<select id="city" aria-label="城市" onchange="${post("'change ' + this.value")}"><option value="bj">北京</option><option value="sh">上海</option></select>
<button id="go" onclick="${post("'click go ' + event.isTrusted")}" onmouseover="${post("'hover go'")}" onkeydown="${post("'key ' + event.key")}">跨源登录按钮</button>
<input type="file" id="file" aria-label="附件">
<iframe id="deep" title="深层" src="${other()}/deep" style="width:300px;height:60px;border:2px solid red"></iframe>
<div style="height:400px"></div><p id="end">登录页底部</p>`,
  '/deep': `<!doctype html><meta charset="utf-8"><style>body{margin:0}</style>
<button id="deep" style="margin:10px" onclick="${post("'click deep ' + event.isTrusted")}">最深按钮</button>`,
  // Coordinates: the main page is scrolled, the frame sits in a scale(0.5)
  // wrapper with a border and padding and is itself scrolled; inside it a
  // scale(2) frame.
  '/coords': `<!doctype html><meta charset="utf-8"><style>body{margin:0;height:3000px}</style>
<div style="height:900px"></div>
<div style="transform:scale(0.5);transform-origin:0 0;margin-left:40px">
  <iframe id="scaled" src="${other()}/scaled" style="width:800px;height:400px;border:10px solid #000;padding:15px"></iframe>
</div>
<script>window.events = []; addEventListener('message', (e) => { if (e.data && e.data.ev) events.push(e.data.ev); });</script>`,
  '/scaled': `<!doctype html><meta charset="utf-8"><style>body{margin:0;height:2000px}</style>
<div style="height:600px"></div>
<button id="t" style="margin-left:200px;width:120px;height:40px;border:0;padding:0" onclick="${post("'click t ' + event.isTrusted + ' ' + (event.offsetX | 0) + ',' + (event.offsetY | 0)")}">缩放目标</button>
<iframe id="nested" src="${other()}/nested" style="display:block;transform:scale(2);transform-origin:0 0;width:200px;height:100px;border:5px solid blue;padding:3px"></iframe>`,
  '/nested': `<!doctype html><meta charset="utf-8"><style>body{margin:0}</style>
<button id="n" style="margin:20px;width:60px;height:20px;border:0;padding:0" onclick="${post("'click n ' + event.isTrusted + ' ' + (event.offsetX | 0) + ',' + (event.offsetY | 0)")}">嵌套</button>`,
  // A frame much taller than the viewport, and one covered by the parent.
  '/tall': `<!doctype html><meta charset="utf-8"><style>body{margin:0}</style>
<iframe id="long" src="${other()}/long" style="width:500px;height:2400px;border:0"></iframe>
<div id="cover" style="position:fixed;left:0;top:0;width:520px;height:120px;background:rgba(0,0,0,.3)"></div>
<script>window.events = []; addEventListener('message', (e) => { if (e.data && e.data.ev) events.push(e.data.ev); });</script>`,
  '/long': `<!doctype html><meta charset="utf-8"><style>body{margin:0}</style>
<button id="head" style="margin:20px" onclick="${post("'click head'")}">顶部按钮</button>
<div style="height:1900px"></div>
<button id="low" onclick="${post("'click low ' + event.isTrusted")}">底部按钮</button>`,
});


// Drag: a dnd-kit style pointer list, a react-beautiful-dnd style mouse
// list, HTML5 DnD, a list that turns draggable on at mousedown (SortableJS
// native mode), sliders, and the same inside a cross-origin frame.
export const dragPages = (other) => ({
  '/dnd-kit': `<!doctype html><meta charset="utf-8"><title>指针拖拽</title>${LOG}
<style>body{margin:0;font:14px sans-serif} .item{width:200px;height:40px;margin:6px;background:#def;touch-action:none;user-select:none}
.zone{width:240px;min-height:150px;margin:10px;border:2px dashed #888;padding:4px;display:inline-block;vertical-align:top}</style>
<div class="zone" id="todo" role="region" aria-label="待办"><div class="item" id="a" role="button">任务甲</div><div class="item" id="b" role="button">任务乙</div></div>
<div class="zone" id="done" role="region" aria-label="已完成"></div>
<script>
// PointerSensor: activation after 5px, pointer capture, drop on pointerup over a zone.
let drag = null;
for (const item of document.querySelectorAll('.item')) item.addEventListener('pointerdown', (e) => { drag = { item, x: e.clientX, y: e.clientY, active: false }; item.setPointerCapture(e.pointerId); });
document.addEventListener('pointermove', (e) => {
  if (!drag) return;
  if (!drag.active && Math.hypot(e.clientX - drag.x, e.clientY - drag.y) >= 5) { drag.active = true; log('activate ' + drag.item.id); }
  if (drag.active) drag.item.style.transform = 'translate(' + (e.clientX - drag.x) + 'px,' + (e.clientY - drag.y) + 'px)';
});
document.addEventListener('pointerup', (e) => {
  if (!drag) return;
  const d = drag; drag = null; d.item.style.transform = '';
  if (!d.active) return;
  const zone = [...document.querySelectorAll('.zone')].find((z) => { const r = z.getBoundingClientRect(); return e.clientX >= r.left && e.clientX <= r.right && e.clientY >= r.top && e.clientY <= r.bottom; });
  if (zone) { zone.appendChild(d.item); log('drop ' + d.item.id + ' ' + zone.id + ' ' + e.isTrusted); }
});
</script>`,
  '/mouse-list': `<!doctype html><meta charset="utf-8"><title>鼠标排序</title>${LOG}
<style>body{margin:0;font:14px sans-serif} li{height:40px;margin:4px;background:#efe;list-style:none;user-select:none}</style>
<ul id="list" style="padding:10px"><li>一</li><li>二</li><li>三</li></ul>
<script>
// react-beautiful-dnd: mousedown, a 5px "sloppy click" threshold, window mousemove/mouseup.
let d = null;
list.addEventListener('mousedown', (e) => { const li = e.target.closest('li'); if (li && e.button === 0) d = { li, y: e.clientY, x: e.clientX, active: false }; });
addEventListener('mousemove', (e) => { if (d && !d.active && Math.hypot(e.clientX - d.x, e.clientY - d.y) > 5) d.active = true; });
addEventListener('mouseup', (e) => {
  if (!d) return; const cur = d; d = null; if (!cur.active) return;
  const after = [...list.children].filter((li) => li !== cur.li && li.getBoundingClientRect().top + 20 < e.clientY).pop();
  list.insertBefore(cur.li, after ? after.nextSibling : list.firstChild);
  log('order ' + [...list.children].map((li) => li.textContent).join(''));
});
</script>`,
  '/html5': `<!doctype html><meta charset="utf-8"><title>原生拖放</title>${LOG}
<style>body{margin:0;font:14px sans-serif} .card{width:160px;height:40px;margin:8px;background:#fed} .bin{width:200px;height:100px;margin:8px;border:2px dashed red}</style>
<div id="src1" class="card" draggable="true" role="button" aria-label="卡片一"><span>卡片一</span></div>
<div id="src2" class="card" draggable="true" role="button" aria-label="卡片二">卡片二</div>
<div id="bin" class="bin" role="region" aria-label="回收站">回收站</div>
<div id="nodrop" class="bin" role="region" aria-label="不接收">不接收</div>
<script>
for (const c of document.querySelectorAll('[draggable]')) c.addEventListener('dragstart', (e) => { e.dataTransfer.setData('text/plain', c.id); e.dataTransfer.effectAllowed = 'move'; log('dragstart ' + c.id + ' ' + e.isTrusted); });
bin.addEventListener('dragenter', () => log('dragenter bin'));
bin.addEventListener('dragover', (e) => { e.preventDefault(); e.dataTransfer.dropEffect = 'move'; });
bin.addEventListener('drop', (e) => { e.preventDefault(); const id = e.dataTransfer.getData('text/plain'); bin.appendChild(document.getElementById(id)); log('drop ' + id + ' at ' + Math.round(e.clientX) + ',' + Math.round(e.clientY)); });
document.addEventListener('dragend', (e) => log('dragend ' + e.target.id + ' ' + e.dataTransfer.dropEffect));
</script>`,
  '/sortable': `<!doctype html><meta charset="utf-8"><title>原生排序</title>${LOG}
<style>body{margin:0;font:14px sans-serif} li{height:40px;margin:4px;background:#eef;list-style:none}</style>
<ul id="list" style="padding:10px"><li>一</li><li>二</li><li>三</li></ul>
<script>
// SortableJS native mode: draggable is set at mousedown, the list reorders on dragover.
let dragging = null;
list.addEventListener('mousedown', (e) => { const li = e.target.closest('li'); if (li) li.draggable = true; });
list.addEventListener('dragstart', (e) => { dragging = e.target; e.dataTransfer.setData('text/plain', e.target.textContent); log('dragstart ' + e.target.textContent + ' ' + e.isTrusted); });
list.addEventListener('dragover', (e) => {
  e.preventDefault(); const li = e.target.closest && e.target.closest('li');
  if (li && dragging && li !== dragging) { const r = li.getBoundingClientRect(); list.insertBefore(dragging, e.clientY > r.top + r.height / 2 ? li.nextSibling : li); }
});
list.addEventListener('drop', (e) => { e.preventDefault(); log('drop ' + [...list.children].map((l) => l.textContent).join('')); });
list.addEventListener('dragend', () => { if (dragging) dragging.draggable = false; dragging = null; });
</script>`,
  '/slider': `<!doctype html><meta charset="utf-8"><title>滑块</title>${LOG}
<style>body{margin:0;font:14px sans-serif}</style>
<div id="track" style="position:relative;width:300px;height:8px;background:#ccc;margin:40px"><div id="thumb" role="slider" aria-label="音量" aria-valuenow="0" tabindex="0" style="position:absolute;left:-8px;top:-6px;width:16px;height:20px;background:#08f;touch-action:none"></div></div>
<input type="range" id="range" aria-label="亮度" min="0" max="100" value="0" style="width:300px;margin:40px;display:block">
<script>
let moving = false;
thumb.addEventListener('pointerdown', (e) => { thumb.setPointerCapture(e.pointerId); moving = true; });
thumb.addEventListener('pointermove', (e) => {
  if (!moving) return; const r = track.getBoundingClientRect();
  const v = Math.round(Math.max(0, Math.min(1, (e.clientX - r.left) / r.width)) * 100);
  thumb.style.left = (v * 3 - 8) + 'px'; thumb.setAttribute('aria-valuenow', v);
});
thumb.addEventListener('pointerup', () => { moving = false; log('volume ' + thumb.getAttribute('aria-valuenow')); });
range.addEventListener('change', () => log('range ' + range.value));
</script>`,
  // The slider and the HTML5 page inside cross-origin frames.
  '/drag-frames': `<!doctype html><meta charset="utf-8"><title>框内拖放</title>${LOG}
<style>body{margin:0} iframe{display:block;border:3px solid #444}</style>
<iframe title="滑块框" src="${other()}/slider" style="width:420px;height:220px;transform:scale(0.8);transform-origin:0 0"></iframe>
<iframe title="拖放框" src="${other()}/html5" style="width:420px;height:300px"></iframe>
<div id="outside" role="region" aria-label="框外" style="width:200px;height:60px;background:#ddd">框外</div>`,
});

export const testPages = (other) => ({ ...framePages(other), ...dragPages(other) });

// Two servers on random loopback ports; each page is built per request (the
// other server's origin is known only after both start).
export async function serveTwo(pages = testPages) {
  let bOrigin = '';
  const routes = (other) => Object.fromEntries(Object.keys(pages(other)).map((k) => [k, () => pages(other)[k]]));
  const A = await serve(routes(() => bOrigin));
  const B = await serve(routes(() => A.origin));
  bOrigin = B.origin;
  return { A, B, close: async () => { await A.close(); await B.close(); } };
}

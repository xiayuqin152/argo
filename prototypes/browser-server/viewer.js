const $ = s => document.querySelector(s);
const canvas=$('#screen'), stage=$('#stage'), ime=$('#ime'), ctx=canvas.getContext('2d');
const base=location.pathname;
let session, generation=0, ack=0, paint, inputId=0, composing=false, compositionCommit=null;
let paused=false, pumpRunning=false, inputTail=Promise.resolve();
let presence;
const pendingInputs=new Map();
const stats=window.__viewer={ frames:0, bytes:0, latencies:[], decodePaintMs:[], pixelWidth:0, pixelHeight:0, dpr:0, visible:true };
async function api(route,value) {
  const r=await fetch(base+route,value === undefined ? {} : {method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(value)});
  if (!r.ok) throw new Error(`${route}: ${r.status} ${await r.text()}`);
  return r;
}
function error(e) { $('#error').textContent=e.message; }
function size() { return { width:Math.max(320,Math.min(1600,Math.floor(innerWidth-24))), height:Math.max(240,Math.min(1000,Math.floor(innerHeight-stage.getBoundingClientRect().top-20))), dpr:devicePixelRatio }; }
function applySize(v) { stage.style.width=canvas.style.width=`${v.width}px`; stage.style.height=canvas.style.height=`${v.height}px`; }
function sendInput(value) {
  const id=++inputId, submitted=performance.now(), captured=session;
  pendingInputs.set(id,submitted);
  inputTail=inputTail.then(async () => {
    if (captured !== session) return;
    await api('input',{session:captured,inputId:id,...value});
  }).catch(error);
  return inputTail;
}
async function pump() {
  if (pumpRunning || !session || !stats.visible) return;
  pumpRunning=true;
  const gen=generation;
  try {
    while (session && stats.visible && gen === generation) {
      const r=await api('frame',{session,ack,paint});
      if (r.status === 204) break;
      const blob=await r.blob(), decodeStart=performance.now();
      const bitmap=await createImageBitmap(blob);
      if (gen !== generation) { bitmap.close(); break; }
      canvas.width=bitmap.width; canvas.height=bitmap.height;
      ctx.drawImage(bitmap,0,0); bitmap.close();
      // A rendering opportunity precedes the ACK; this is a viewer paint proxy,
      // not a measurement of Mac display scanout.
      await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      const now=performance.now(), input=Number(r.headers.get('X-Input-Id'));
      let inputToPaintMs;
      for (const [id,start] of pendingInputs) if (id <= input) { const ms=now-start; stats.latencies.push(ms); inputToPaintMs=ms; pendingInputs.delete(id); }
      ack=Number(r.headers.get('X-Frame-Id'));
      paint={decodePaintMs:now-decodeStart,...(inputToPaintMs === undefined ? {} : {inputToPaintMs})};
      stats.decodePaintMs.push(paint.decodePaintMs); stats.frames++; stats.bytes+=blob.size;
      stats.pixelWidth=canvas.width; stats.pixelHeight=canvas.height; stats.dpr=Number(r.headers.get('X-DPR'));
      $('#status').textContent=`DPR ${stats.dpr} · ${canvas.width}×${canvas.height} PNG · ${stats.frames} frames · ${(stats.bytes/1024).toFixed(0)} KiB`;
    }
  } catch(e) { error(e); } finally { pumpRunning=false; }
}
async function attach(tab) {
  generation++;
  if (session) await api('detach',{session});
  presence?.abort();
  while (pumpRunning) await new Promise(resolve => setTimeout(resolve,10));
  const v=size(); applySize(v);
  session=(await (await api('attach',{tab,viewport:v})).json()).session;
  presence=new AbortController();
  const stream=await fetch(base+'presence?session='+encodeURIComponent(session),{signal:presence.signal});
  if (!stream.ok) throw new Error('Presence connection failed');
  (async () => { const reader=stream.body.getReader(); while (!(await reader.read()).done) {} })().catch(e => { if (e.name !== 'AbortError') error(e); });
  stats.session=session; stats.tab=tab; stats.viewport=v; ack=0; paint=undefined;
  pendingInputs.clear(); inputId=0; $('#error').textContent='';
  await visibility();
}
async function visibility() {
  stats.visible=!document.hidden && !paused;
  if (!session) return;
  await api('visibility',{session,visible:stats.visible});
  if (stats.visible) pump();
}
async function refresh() {
  const data=await (await api('tabs')).json();
  $('#tabs').replaceChildren(...data.tabs.map(t => { const o=document.createElement('option'); o.value=t.id; o.textContent=`${t.id} ${t.url}`; return o; }));
  $('#tabs').value=data.active || data.tabs[0]?.id || '';
  if ($('#tabs').value) await attach($('#tabs').value);
}
function point(e) { const r=canvas.getBoundingClientRect(); return {x:e.clientX-r.left,y:e.clientY-r.top}; }
canvas.addEventListener('pointerdown',e => {
  e.preventDefault(); const p=point(e); ime.style.left=`${p.x}px`; ime.style.top=`${p.y}px`; ime.focus({preventScroll:true});
  sendInput({kind:'mouse',event:'mousePressed',...p,button:['left','middle','right'][e.button] || 'left'});
});
canvas.addEventListener('pointerup',e => sendInput({kind:'mouse',event:'mouseReleased',...point(e),button:['left','middle','right'][e.button] || 'left'}));
canvas.addEventListener('pointermove',e => { if (e.buttons) sendInput({kind:'mouse',event:'mouseMoved',...point(e),button:'left'}); });
canvas.addEventListener('contextmenu',e => e.preventDefault());
canvas.addEventListener('wheel',e => { e.preventDefault(); sendInput({kind:'scroll',...point(e),dx:e.deltaX,dy:e.deltaY}); },{passive:false});
for (const [name,event] of [['keydown','keyDown'],['keyup','keyUp']]) ime.addEventListener(name,e => {
  if (e.isComposing || composing || e.key === 'Process') return;
  const modifiers=(e.altKey?1:0)|(e.ctrlKey?2:0)|(e.metaKey?4:0)|(e.shiftKey?8:0);
  sendInput({kind:'key',event,key:e.key,code:e.code,modifiers});
  if (e.key.length !== 1 || e.ctrlKey || e.metaKey || e.altKey) e.preventDefault();
});
ime.addEventListener('beforeinput',e => {
  if (e.isComposing || composing) return;
  if (['insertText','insertFromComposition'].includes(e.inputType) && e.data) {
    e.preventDefault(); if (e.data !== compositionCommit) sendInput({kind:'text',text:e.data});
  }
});
ime.addEventListener('paste',e => { e.preventDefault(); sendInput({kind:'text',text:e.clipboardData.getData('text/plain')}); });
ime.addEventListener('compositionstart',() => { composing=true; });
ime.addEventListener('compositionupdate',e => sendInput({kind:'composition',text:e.data}));
ime.addEventListener('compositionend',e => {
  composing=false; compositionCommit=e.data;
  sendInput(e.data ? {kind:'text',text:e.data} : {kind:'composition',text:''});
  setTimeout(() => { ime.value=''; compositionCommit=null; },0);
});
$('#tabs').onchange=() => attach($('#tabs').value).catch(error);
$('#refresh').onclick=() => refresh().catch(error);
$('#takeover').onclick=() => api('takeover',{session,active:false}).catch(error);
$('#zoom').onchange=() => sendInput({kind:'zoom',scale:Number($('#zoom').value)});
$('#pause').onclick=() => { paused=!paused; $('#pause').textContent=paused?'恢复画面':'暂停画面'; visibility().catch(error); };
document.addEventListener('visibilitychange',() => visibility().catch(error));
let resizeTimer;
window.addEventListener('resize',() => { clearTimeout(resizeTimer); resizeTimer=setTimeout(() => { const v=size(); applySize(v); stats.viewport=v; sendInput({kind:'viewport',viewport:v}); },150); });
window.addEventListener('pagehide',() => { if (session) navigator.sendBeacon(base+'detach',JSON.stringify({session})); });
refresh().catch(error);

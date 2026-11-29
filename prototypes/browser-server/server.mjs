import http from 'node:http';
import fs from 'node:fs';
import path from 'node:path';
import { randomBytes, randomUUID, timingSafeEqual } from 'node:crypto';
import { setTimeout as sleep } from 'node:timers/promises';
import { launchChromium, evaluate } from './chromium.mjs';

const token = () => randomBytes(32).toString('hex');
function fail(status, message) { throw Object.assign(new Error(message), { status }); }
function check(ok, message) { if (!ok) fail(400, message); }
function sameToken(a, b) { return typeof a === 'string' && /^[a-f0-9]{64}$/.test(a) && timingSafeEqual(Buffer.from(a), Buffer.from(b)); }
function keys(obj, allowed) { check(obj && typeof obj === 'object' && !Array.isArray(obj) && Object.keys(obj).every(k => allowed.includes(k)), `Allowed keys: ${allowed.join(', ')}`); }
function validURL(url) {
  if (url === 'about:blank') return url;
  check(typeof url === 'string','url required');
  let u; try { u=new URL(url); } catch { fail(400,'Invalid URL'); }
  check(['http:', 'https:'].includes(u.protocol), 'Only http(s) and about:blank'); return u.href;
}
function viewport(v) {
  keys(v, ['width', 'height', 'dpr']);
  check(Number.isInteger(v.width) && v.width >= 320 && v.width <= 2560 && Number.isInteger(v.height) && v.height >= 240 && v.height <= 1600 && Number.isFinite(v.dpr) && v.dpr >= 1 && v.dpr <= 3, 'Viewport: CSS 320..2560 x 240..1600; DPR 1..3');
  return v;
}
async function body(req) {
  const chunks = []; let n = 0;
  for await (const c of req) { n += c.length; if (n > 65536) fail(413, 'Body limit 64 KiB'); chunks.push(c); }
  try { return JSON.parse(Buffer.concat(chunks).toString() || '{}'); } catch { fail(400, 'Invalid JSON'); }
}
const json = (res, value, status = 200) => { res.writeHead(status, { 'Content-Type': 'application/json; charset=utf-8' }); res.end(JSON.stringify(value)); };
// Native focus is shared by targets of one Chromium process. Keep selection,
// input and captures ordered in that browser, including concurrent Agent runs.
const serial = (tab, f) => { const p = tab.lane.tail.then(f); tab.lane.tail = p.catch(() => {}); return p; };

// Deliberately a subset of internal/browser/browser.go's op/key allowlist.
const ops = { tabs: [], use: [], open: ['url'], goto: ['url'], reload: ['hard'], eval: ['script'], text: [],
  screenshot: [], click: ['x','y'], type: ['text'], press: ['key'], scroll: ['dx','dy'], close: [] };
const readOnly = new Set(['tabs', 'use', 'text', 'screenshot']);

export async function startServer({ stateDir, fixtureURL }) {
  fs.mkdirSync(stateDir, { recursive: true, mode: 0o700 });
  const lock = path.join(stateDir, 'server.lock');
  fs.writeFileSync(lock, String(process.pid), { flag: 'wx', mode: 0o600 });
  const stateFile = path.join(stateDir, 'tabs.json');
  const fresh = !fs.existsSync(stateFile);
  const state = fresh ? { version: 1, nextTab: 1, workspaces: Object.fromEntries(['alpha','beta'].map(w => [w, { active: null, current: {}, tabs: [] }])) } : JSON.parse(fs.readFileSync(stateFile));
  const browsers = new Map(), tabs = new Map(), sessions = new Map();
  const credentials = Object.fromEntries(['alpha','beta'].map(w => [w, { viewer: token(), agents: {
    first: { token: token(), run: `${w}-first` }, second: { token: token(), run: `${w}-second` },
  } }]));
  const metrics = { frames: 0, pngBytes: 0, acks: 0, capturesMs: [], viewerPaint: [], inputs: 0 };
  let server, origin, stopping = false, closed = false;
  const runtimeFile = path.join(stateDir, 'runtime.json');
  function runtime() {
    if (!origin) return;
    fs.writeFileSync(runtimeFile, JSON.stringify({ origin, pid: process.pid, stateDir, sandbox: true, credentials,
      browsers: Object.fromEntries([...browsers].map(([w,b]) => [w, { pid: b.proc.pid, port: b.port, profile: b.profile, args: b.args }])),
      targets: [...tabs.values()].map(t => ({ workspace: t.workspace, tab: t.saved.id, targetId: t.targetId,
        devtools: `devtools://devtools/bundled/inspector.html?ws=127.0.0.1:${browsers.get(t.workspace).port}/devtools/page/${t.targetId}` })),
    }, null, 2), { mode: 0o600 });
  }
  function save() {
    const tmp = `${stateFile}.tmp`;
    fs.writeFileSync(tmp, JSON.stringify(state, null, 2), { mode: 0o600 }); fs.renameSync(tmp, stateFile);
    runtime();
  }
  const savedWorkspace = w => state.workspaces[w];
  const workspaceTabs = w => savedWorkspace(w).tabs.map(t => ({ ...t, active: savedWorkspace(w).active === t.id }));
  const send = async (t, method, params = {}) => {
    const c=browsers.get(t.workspace).cdp;
    if (method.startsWith('Input.')) await c.send('Page.bringToFront',{},t.sessionId);
    return c.send(method, params, t.sessionId);
  };
  const ev = (t, script) => evaluate(browsers.get(t.workspace).cdp, t.sessionId, script);
  function tabFor(w, id) { const t = tabs.get(id); if (!t || t.workspace !== w) fail(404, 'Tab is outside this workspace'); return t; }
  async function resize(t, v) { t.viewport = viewport(v); await send(t, 'Emulation.setDeviceMetricsOverride', { width: v.width, height: v.height, deviceScaleFactor: v.dpr, mobile: false }); }
  async function createTarget(w, saved) {
    const c = browsers.get(w).cdp;
    const { targetId } = await c.send('Target.createTarget', { url: 'about:blank' });
    let t;
    try {
    const { sessionId } = await c.send('Target.attachToTarget', { targetId, flatten: true });
    t = { workspace: w, saved, targetId, sessionId, lane:browsers.get(w).lane, viewer: null, lastInput: 0 };
    tabs.set(saved.id, t);
    t.unsubscribe=c.on(m => {
      if (m.sessionId !== sessionId) return;
      const top=m.method === 'Page.frameNavigated' && !m.params.frame.parentId;
      if (top) t.mainFrameId=m.params.frame.id;
      const url = top ? m.params.frame.url : m.method === 'Page.navigatedWithinDocument' && m.params.frameId === t.mainFrameId ? m.params.url : null;
      if (url && !stopping && (url === 'about:blank' || /^https?:\/\//.test(url))) { saved.url = url; save(); }
    });
    await send(t, 'Page.enable'); await resize(t, { width: 960, height: 640, dpr: 2 });
    const r = await send(t, 'Page.navigate', { url: saved.url });
    if (r.errorText) throw new Error(`Navigation failed: ${r.errorText}`);
    return t;
    } catch(e) {
      t?.unsubscribe(); tabs.delete(saved.id);
      try { await c.send('Target.closeTarget',{targetId}); }
      catch(cleanupError) { throw new AggregateError([e,cleanupError],'Navigation and target cleanup failed'); }
      throw e;
    }
  }
  async function open(w, url, owner) {
    const ws = savedWorkspace(w), saved = { id: `t${state.nextTab++}`, order: ws.tabs.length, url: validURL(url), owner };
    ws.tabs.push(saved);
    try { const t = await createTarget(w, saved); if (!ws.active) ws.active = saved.id; save(); return t; }
    catch (e) { ws.tabs = ws.tabs.filter(s => s !== saved); save(); throw e; }
  }
  function viewer(w, b) {
    const s = sessions.get(b.session);
    if (!s || s.workspace !== w || tabFor(w, s.tab).viewer !== s) fail(409, 'Viewer session replaced or detached');
    return s;
  }
  function releaseViewer(s) {
    s.visible=false; s.takeover=false; sessions.delete(s.id);
    const t=tabs.get(s.tab);
    if (t?.viewer === s) t.viewer=null;
    clearInterval(s.heartbeat); s.heartbeat=null;
    const presence=s.presence; s.presence=null;
    presence?.end();
  }
  function acknowledge(s, b) {
    if (b.ack !== s.sequence) fail(409, 'ACK the previous painted frame before requesting another');
    if (s.outstanding) {
      metrics.acks++; s.outstanding = false;
      if (b.paint) {
        keys(b.paint, ['decodePaintMs','inputToPaintMs']);
        for (const v of Object.values(b.paint)) check(Number.isFinite(v) && v >= 0, 'Invalid paint measurement');
        metrics.viewerPaint.push({ ...b.paint, session: s.id, frame: s.sequence });
      }
    }
  }
  async function input(t, b) {
    switch (b.kind) {
      case 'mouse':
        keys(b, ['session','kind','x','y','event','button','inputId']);
        check(['mouseMoved','mousePressed','mouseReleased'].includes(b.event) && Number.isFinite(b.x) && Number.isFinite(b.y) && b.x >= 0 && b.y >= 0 && b.x <= t.viewport.width && b.y <= t.viewport.height, 'Invalid mouse input');
        check(['none','left','middle','right'].includes(b.button), 'Invalid mouse button');
        await send(t, 'Input.dispatchMouseEvent', { type: b.event, x: b.x, y: b.y, button: b.button, clickCount: b.event === 'mouseMoved' ? 0 : 1 }); break;
      case 'key':
        keys(b, ['session','kind','event','key','code','modifiers','inputId']);
        check(['keyDown','keyUp'].includes(b.event) && typeof b.key === 'string' && typeof b.code === 'string' && Number.isInteger(b.modifiers) && b.modifiers >= 0 && b.modifiers <= 15, 'Invalid key input');
        await send(t, 'Input.dispatchKeyEvent', { type: b.event, key: b.key, code: b.code, modifiers: b.modifiers,
          ...(b.event === 'keyDown' && b.key === 'Enter' ? {text:'\r'} : {}),
          windowsVirtualKeyCode: { Backspace:8, Tab:9, Enter:13, Escape:27, Delete:46, ArrowLeft:37, ArrowUp:38, ArrowRight:39, ArrowDown:40 }[b.key] || (b.key.length === 1 ? b.key.toUpperCase().charCodeAt(0) : 0) }); break;
      case 'text':
        keys(b, ['session','kind','text','inputId']); check(typeof b.text === 'string', 'Text required');
        await send(t, 'Input.insertText', { text: b.text }); break;
      case 'composition':
        keys(b, ['session','kind','text','inputId']); check(typeof b.text === 'string', 'Composition text required');
        await send(t, 'Input.imeSetComposition', { text: b.text, selectionStart: b.text.length, selectionEnd: b.text.length }); break;
      case 'scroll':
        keys(b, ['session','kind','x','y','dx','dy','inputId']); check([b.x,b.y,b.dx,b.dy].every(Number.isFinite), 'Finite scroll values required');
        await send(t, 'Input.dispatchMouseEvent', { type:'mouseWheel', x:b.x, y:b.y, deltaX:b.dx, deltaY:b.dy }); break;
      case 'zoom':
        keys(b, ['session','kind','scale','inputId']); check(Number.isFinite(b.scale) && b.scale >= 1 && b.scale <= 3, 'Zoom 1..3');
        await send(t, 'Emulation.setPageScaleFactor', { pageScaleFactor:b.scale }); break;
      case 'viewport':
        keys(b, ['session','kind','viewport','inputId']); await resize(t, b.viewport); break;
      default: fail(400, 'Unsupported input kind');
    }
    check(Number.isInteger(b.inputId) && b.inputId > 0, 'Positive inputId required');
    t.lastInput = b.inputId; metrics.inputs++;
  }
  async function agent(w, identity, b) {
    keys(b, ['op','tab','args']); check(Object.hasOwn(ops, b.op), 'Unsupported browser op'); keys(b.args || {}, ops[b.op]);
    const ws = savedWorkspace(w), owner = `agent:${identity.run}`, a = b.args || {};
    if (b.op === 'tabs') return { tabs: workspaceTabs(w).filter(t => t.owner === owner), current: ws.current[identity.run] || null };
    if (b.op === 'open') return serial({lane:browsers.get(w).lane},async () => {
      const t = await open(w, a.url, owner); ws.current[identity.run] = t.saved.id;
      if (ws.active) await send(tabFor(w,ws.active),'Page.bringToFront');
      save(); return { tab:t.saved };
    });
    const t = tabFor(w, b.tab || ws.current[identity.run]);
    if (t.saved.owner !== owner) fail(403, 'Agent run does not own this tab');
    if (b.op === 'use') { ws.current[identity.run] = t.saved.id; save(); return { tab:t.saved.id }; }
    return serial(t, async () => {
      if (!readOnly.has(b.op) && t.viewer?.takeover) fail(409, 'User has taken over this tab');
      switch (b.op) {
        case 'goto': { const url = validURL(a.url); const r = await send(t, 'Page.navigate', { url }); if (r.errorText) fail(502, r.errorText); t.saved.url = url; save(); return {}; }
        case 'reload':
          check(a.hard === undefined || typeof a.hard === 'boolean', 'hard 应为布尔值');
          await send(t, 'Page.reload', { ignoreCache: a.hard === true });
          return {};
        case 'eval': check(typeof a.script === 'string', 'script required'); return { value:await ev(t, a.script) };
        case 'text': return { text:await ev(t, 'document.body.innerText') };
        case 'screenshot': return send(t, 'Page.captureScreenshot', { format:'png', fromSurface:true });
        case 'type': check(typeof a.text === 'string', 'text required'); await send(t, 'Input.insertText', { text:a.text }); return {};
        case 'press': check(['Enter','Tab','Escape','Backspace'].includes(a.key), 'Prototype press: Enter/Tab/Escape/Backspace'); await send(t, 'Input.dispatchKeyEvent', { type:'keyDown', key:a.key, ...(a.key === 'Enter' ? {text:'\r'} : {}), windowsVirtualKeyCode:{ Enter:13,Tab:9,Escape:27,Backspace:8 }[a.key] }); await send(t, 'Input.dispatchKeyEvent', { type:'keyUp', key:a.key }); return {};
        case 'click': check(Number.isFinite(a.x) && Number.isFinite(a.y), 'x/y required'); for (const type of ['mousePressed','mouseReleased']) await send(t, 'Input.dispatchMouseEvent', { type, x:a.x, y:a.y, button:'left', clickCount:1 }); return {};
        case 'scroll': check([a.dx,a.dy].every(Number.isFinite), 'dx/dy required'); await send(t, 'Input.dispatchMouseEvent', { type:'mouseWheel', x:100,y:100,deltaX:a.dx,deltaY:a.dy }); return {};
        case 'close':
          await browsers.get(w).cdp.send('Target.closeTarget', { targetId:t.targetId });
          t.unsubscribe();
          if (t.viewer) releaseViewer(t.viewer);
          tabs.delete(t.saved.id); ws.tabs = ws.tabs.filter(s => s.id !== t.saved.id); ws.tabs.forEach((s,i) => { s.order=i; });
          if (ws.active === t.saved.id) ws.active = ws.tabs[0]?.id || null;
          for (const run of Object.keys(ws.current)) if (ws.current[run] === t.saved.id) delete ws.current[run];
          save(); return {};
      }
    });
  }
  async function handle(req, res) {
    res.setHeader('Cache-Control', 'no-store'); res.setHeader('Referrer-Policy','no-referrer');
    res.setHeader('X-Content-Type-Options','nosniff'); res.setHeader('X-Frame-Options','DENY');
    if (!/^(127\.0\.0\.1|localhost):\d+$/.test(req.headers.host || '')) fail(403, 'Loopback Host required');
    const requestOrigin = `http://${req.headers.host}`;
    if (req.headers.origin && req.headers.origin !== requestOrigin) fail(403, 'Cross-origin request rejected');
    const url = new URL(req.url, requestOrigin), match = /^\/w\/(alpha|beta)\/(.*)$/.exec(url.pathname);
    if (!match) fail(404, 'Use a workspace URL');
    const [,w,route] = match, creds = credentials[w], cookieName = `loom_proto_${req.headers.host.split(':')[1]}_${w}`;
    const bearer = req.headers.authorization?.startsWith('Bearer ') ? req.headers.authorization.slice(7) : '';
    const cookie = req.headers.cookie?.split(';').map(s => s.trim()).find(s => s.startsWith(cookieName+'='))?.slice(cookieName.length+1);
    if (route === '' && req.method === 'GET' && url.searchParams.has('t')) {
      if (!sameToken(url.searchParams.get('t'), creds.viewer)) fail(401, 'Viewer token required');
      res.writeHead(303, { Location:`/w/${w}/`, 'Set-Cookie':`${cookieName}=${creds.viewer}; HttpOnly; SameSite=Strict; Path=/w/${w}/` }); res.end(); return;
    }
    const identity = Object.values(creds.agents).find(a => sameToken(bearer, a.token));
    const viewerAuth = sameToken(bearer, creds.viewer) || sameToken(cookie, creds.viewer);
    if (!viewerAuth && !identity) fail(401, 'Authorization: Bearer or workspace session cookie required');
    if (req.method !== 'GET' && !bearer && !req.headers.origin) fail(403, 'Cookie writes require same Origin');
    if (route === 'agent' && req.method === 'POST') {
      if (!identity) fail(403, 'Agent credential required'); json(res, await agent(w, identity, await body(req))); return;
    }
    if (!viewerAuth) fail(403, 'Viewer credential required');
    if (req.method === 'GET') {
      if (route === 'presence') {
        const s=viewer(w,{session:url.searchParams.get('session')});
        if (s.presence) fail(409,'Presence connection already attached');
        s.presence=res;
        res.writeHead(200,{'Content-Type':'text/event-stream'}); res.write(': connected\n\n');
        s.heartbeat=setInterval(() => res.write(': presence\n\n'),1000);
        res.on('close',() => releaseViewer(s));
        return;
      }
      if (route === 'tabs') { json(res, { tabs:workspaceTabs(w), active:savedWorkspace(w).active }); return; }
      const files = { '':'viewer.html', 'viewer.js':'viewer.js', 'viewer.css':'viewer.css' };
      if (Object.hasOwn(files,route)) {
        res.setHeader('Content-Type', route.endsWith('.js') ? 'text/javascript' : route.endsWith('.css') ? 'text/css' : 'text/html; charset=utf-8');
        res.end(fs.readFileSync(new URL(files[route], import.meta.url))); return;
      }
    }
    if (req.method !== 'POST') fail(404, 'No such route');
    const b = await body(req);
    if (route === 'attach') {
      keys(b, ['tab','viewport']); const t = tabFor(w,b.tab);
      await serial(t, async () => { await resize(t,b.viewport); await send(t,'Page.bringToFront'); });
      if (t.viewer) releaseViewer(t.viewer);
      const s = { id:randomUUID(), workspace:w, tab:b.tab, visible:true, sequence:0, outstanding:false, busy:false, takeover:false, lastCapture:0 };
      t.viewer=s; t.lastInput=0; sessions.set(s.id,s); savedWorkspace(w).active=b.tab; save();
      json(res, { session:s.id, viewport:t.viewport }); return;
    }
    if (route === 'order') {
      keys(b, ['tabs','active']); const ws = savedWorkspace(w);
      check(Array.isArray(b.tabs) && b.tabs.length === ws.tabs.length && new Set(b.tabs).size === ws.tabs.length && b.tabs.every(id => ws.tabs.some(t => t.id === id)) && b.tabs.includes(b.active), 'Order must contain precisely this workspace tabs');
      ws.tabs=b.tabs.map((id,i) => { const t=tabFor(w,id).saved; t.order=i; return t; }); ws.active=b.active; save(); json(res,{}); return;
    }
    const s=viewer(w,b), t=tabFor(w,s.tab);
    switch (route) {
      case 'detach': keys(b,['session']); releaseViewer(s); json(res,{}); return;
      case 'visibility': keys(b,['session','visible']); check(typeof b.visible === 'boolean','visible required'); s.visible=b.visible; if (!s.visible) s.takeover=false; json(res,{}); return;
      case 'takeover': keys(b,['session','active']); check(typeof b.active === 'boolean','active required'); s.takeover=b.active; json(res,{}); return;
      case 'input':
        check(s.visible, 'Hidden viewer cannot send input');
        check(Number.isInteger(b.inputId) && b.inputId > 0,'Positive inputId required');
        await serial(t, async () => { if (t.viewer !== s) fail(409,'Viewer replaced'); await input(t,b); s.takeover=true; }); json(res,{}); return;
      case 'ack': keys(b,['session','ack','paint']); acknowledge(s,b); json(res,{}); return;
      case 'frame': {
        keys(b,['session','ack','paint']);
        if (s.busy) fail(409,'Only one in-flight capture per viewer');
        if (!s.visible) { res.writeHead(204); res.end(); return; }
        acknowledge(s,b); s.busy=true;
        try {
          // Pull/ACK bounds the queue to one PNG. Never encode for a missing viewer.
          await sleep(Math.max(0, 1000/15-(performance.now()-s.lastCapture)));
          if (!s.visible || t.viewer !== s) { res.writeHead(204); res.end(); return; }
          const captureStart=performance.now();
          const frame = await serial(t, async () => {
            const inputId=t.lastInput;
            return { ...await send(t,'Page.captureScreenshot',{ format:'png', fromSurface:true, captureBeyondViewport:false }), inputId };
          });
          if (!s.visible || t.viewer !== s) { res.writeHead(204); res.end(); return; }
          const png=Buffer.from(frame.data,'base64'), ms=performance.now()-captureStart;
          s.lastCapture=performance.now(); s.sequence++; s.outstanding=true;
          metrics.frames++; metrics.pngBytes+=png.length; metrics.capturesMs.push(ms);
          res.writeHead(200, { 'Content-Type':'image/png', 'Content-Length':png.length, 'X-Frame-Id':s.sequence,
            'X-Input-Id':frame.inputId, 'X-Capture-Ms':ms.toFixed(2), 'X-Pixel-Width':png.readUInt32BE(16), 'X-Pixel-Height':png.readUInt32BE(20), 'X-DPR':t.viewport.dpr });
          res.end(png); return;
        } finally { s.busy=false; }
      }
      default: fail(404, 'No such route');
    }
  }
  async function close() {
    if (closed) return; closed=true; stopping=true;
    for (const s of sessions.values()) releaseViewer(s);
    if (server) { server.closeAllConnections(); await new Promise(resolve => server.close(resolve)); }
    save();
    const receipts = [];
    for (const [workspace,b] of browsers) receipts.push({ workspace, ...await b.stop() });
    fs.writeFileSync(path.join(stateDir,'cleanup.json'),JSON.stringify({ at:new Date().toISOString(), serverPid:process.pid, browsers:receipts },null,2),{mode:0o600});
    fs.rmSync(lock); return receipts;
  }
  try {
    for (const w of Object.keys(state.workspaces)) {
      const b=await launchChromium({ profile:path.join(stateDir,'profiles',w), logDir:stateDir,name:w });
      b.lane={tail:Promise.resolve()};
      browsers.set(w,b);
      const initial=await b.cdp.send('Target.getTargets');
      for (const t of initial.targetInfos.filter(t => t.type === 'page')) await b.cdp.send('Target.closeTarget',{targetId:t.targetId});
      for (const saved of savedWorkspace(w).tabs) await createTarget(w,saved);
      if (fresh && fixtureURL) {
        const t=await open(w,fixtureURL,`agent:${w}-first`); savedWorkspace(w).current[`${w}-first`]=t.saved.id;
      }
      if (savedWorkspace(w).active) await send(tabFor(w,savedWorkspace(w).active),'Page.bringToFront');
    }
    server=http.createServer((req,res) => { handle(req,res).catch(e => { if (!res.destroyed) json(res,{ error:e.message },e.status || 500); }); });
    await new Promise(resolve => server.listen(0,'127.0.0.1',resolve)); origin=`http://127.0.0.1:${server.address().port}`; save();
    return { origin, stateDir, credentials, browsers, tabs, metrics, sessions, close };
  } catch (e) { await close(); throw e; }
}

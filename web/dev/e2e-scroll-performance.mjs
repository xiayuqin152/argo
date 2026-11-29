#!/usr/bin/env node
// Real private PTYs and native transcripts, using deterministic, account-free
// Python fixtures. Run both revisions with the same arguments and workload.
import fs from 'node:fs';
import path from 'node:path';
import assert from 'node:assert/strict';
import { spawn, execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { createHash } from 'node:crypto';
import { chromePath, disposeAll, finishResources, loomdBinary, opt, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { registerDisposer } from './test-resources.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';
import { freePort } from './cdp.mjs';

const argv = process.argv.slice(2), engine = opt(argv, '--engine', 'chromium');
const out = path.resolve(opt(argv, '--out', '/tmp/argo-scroll-performance'));
fs.mkdirSync(out, { recursive: true });
const seconds = Number(opt(argv, '--seconds', '8'));
const frontend = opt(argv, '--frontend');
const frontendHashes = {};
const scrollCounters = argv.includes('--scroll-counters') || argv.includes('--expect-coalesced');
const base = fs.mkdtempSync('/tmp/argo-scroll-perf-'), env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|ARGO_|VSCODE_|ELECTRON_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|https?_proxy$|all_proxy$|HTTPS?_PROXY$|ALL_PROXY$)/.test(k)) delete env[k];
Object.assign(env, { HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`, SHELL: '/bin/bash', LANG: 'C.UTF-8', GOMAXPROCS: '4', PATH: safePath(`${base}/bin`), LOOM_CLI_PATH: `${base}/bin` });
for (const d of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, `${base}/bin`, `${base}/project`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
trackTestEnv(env);
const bin = loomdBinary(argv, base), port = await freePort(), root = `${base}/project`;
const python = '/usr/bin/python3'; assert.ok(fs.existsSync(python));
fs.writeFileSync(`${base}/bin/terminal.py`, String.raw`import os, sys, time, select, tty
tty.setraw(0)
line=('\x1b[36mReading\x1b[0m src/main.go -- '+('abcdef0123456789 '*32)+' 中文读取性能\r\n').encode()
for i in range(5000):os.write(1, ('HISTORY-%05d '%i).encode()+line)
counter=0
while True:
 if os.path.exists(os.environ['HOME']+'/storm'):
  os.write(1,b''.join(('ROW-%07d '%(counter+i)).encode()+line for i in range(20)))
  counter+=20
 if select.select([0],[],[],.01)[0]:
  data=os.read(0,1024)
  with open(os.environ['HOME']+'/terminal-input-'+sys.argv[1],'ab') as f:f.write(data)
  if data==b'ALT-STATUS-ENTER':os.write(1,b'\x1b[?1049h\x1b[?1000h\x1b[?1006hALT-STATUS')
  elif data==b'ALT-STATUS-LEAVE':os.write(1,b'\x1b[?1000l\x1b[?1006l\x1b[?1049l')
  else:os.write(1,b'\r\n'+data+b'\r\n\x1b]777;'+data+b'\x07')
`);
fs.writeFileSync(`${base}/bin/fake-chat`, `#!${python}\n` + String.raw`import os,sys,json,time,re,select,tty,datetime
if not os.isatty(0):print('Private fixture');sys.exit(0)
sid=sys.argv[sys.argv.index('--session-id')+1]
cwd=os.getcwd();home=os.environ['HOME']
d=home+'/.claude/projects/'+re.sub('[^A-Za-z0-9]','-',cwd);os.makedirs(d,exist_ok=True)
f=open(d+'/'+sid+'.jsonl','a',buffering=1)
def record(i,role,text):
 f.write(json.dumps({'type':role,'uuid':str(i),'sessionId':sid,'cwd':cwd,'timestamp':datetime.datetime.now(datetime.timezone.utc).isoformat(),'message':{'role':role,'stop_reason':'end_turn','content':text if role=='user' else [{'type':'text','text':text}]}},ensure_ascii=False)+'\n')
for i in range(180):
 record(i*2,'user','Review scroll workload '+str(i))
 record(i*2+1,'assistant','## Answer '+str(i)+'\n'+('\n'.join('Paragraph %d: **reading** src/main.go and preserving the visible message.'%k for k in range(6)))+'\n\n'+chr(96)*3+'go\n'+'\n'.join(('func row%d() string { return "'+('wide code '*8)+'" }')%k for k in range(80))+'\n'+chr(96)*3)
f.flush();open(home+'/chat-path','w').write(f.name)
tty.setraw(0);os.write(1,b'CHAT-FIXTURE-READY\r\n')
i=360;seen=''
while True:
 p=home+'/chat-command'
 if os.path.exists(p):
  command=open(p).read()
  if command!=seen:
   seen=command
   record(i,'assistant','Live answer '+command+'\n\n'+chr(96)*3+'go\n'+'\n'.join('func live%d() {}'%k for k in range(60))+'\n'+chr(96)*3);i+=1
 if os.path.exists(home+'/chat-terminal-storm'):os.write(1,b'BACKGROUND-CLI-ROW '+b'xy'*200+b'\r\n')
 if select.select([0],[],[],.005)[0]:os.write(1,os.read(0,1024))
`, { mode: 0o700 });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ ext: false, gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Scroll chat fixture', engine: 'claude', command: `${base}/bin/fake-chat` }] }));
const log = fs.openSync(`${out}/daemon.log`, 'a'), checks = [], scenarios = [], errors = [];
let browser, page, auth, cdp;
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
async function until(fn, label, timeout = 30000) { const end = Date.now() + timeout; let last; while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(50); } throw Error(`${label}: ${JSON.stringify(last)}`); }
async function api(method, url, body) { const r = await fetch(`http://127.0.0.1:${port}${url}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) }); const text = await r.text(); assert.ok(r.ok, `${url}: ${r.status} ${text}`); return text ? JSON.parse(text) : null; }
const check = (value, message) => { assert.ok(value, message); checks.push(message); console.log('PASS', message); };
const dispose = registerDisposer(async () => { await disposeAll([
  () => browser?.close(),
  async () => { const owned = recordOwned(env); try { execFileSync(bin, ['stop'], { env, stdio: 'ignore', timeout: 10000 }); } catch { /* exact ownership cleanup follows */ } assert.deepEqual(await stopOwned(owned, env), []); },
  () => fs.closeSync(log),
]); });
async function measure(name, selector, duration = seconds * 1000, action, follow = false) {
  const box = await page.locator(selector).boundingBox(); assert.ok(box, selector);
  await page.mouse.move(box.x + box.width / 2, box.y + Math.min(180, box.height / 2));
  if (cdp) { await cdp.send('Profiler.enable'); await cdp.send('Profiler.start'); await cdp.send('Performance.enable'); }
  const start = cdp ? await cdp.send('Performance.getMetrics') : null;
  await page.evaluate(() => window.__scrollPerf.start());
  const end = Date.now() + duration; let tick = 0;
  while (Date.now() < end) { if(!follow)await page.mouse.wheel(0, tick % 80 < 40 ? -96 : 96); if (action) await action(tick); tick++; await sleep(16); }
  const result = await page.evaluate(() => window.__scrollPerf.stop());
  result.terminalQueue=await page.evaluate(()=>__loom.term.termBatchStats());
  if (cdp) {
    const { profile } = await cdp.send('Profiler.stop'); fs.writeFileSync(`${out}/${name}.cpuprofile`, JSON.stringify(profile));
    const end = await cdp.send('Performance.getMetrics'), from = new Map(start.metrics.map(x => [x.name, x.value]));
    result.metrics = Object.fromEntries(end.metrics.filter(x => /Duration$/.test(x.name)).map(x => [x.name, Math.round((x.value - (from.get(x.name) || 0)) * 10000) / 10]));
    const nodes = new Map(profile.nodes.map(n => [n.id, n])), hits = new Map();
    for (const [i, id] of (profile.samples || []).entries()) { const f = nodes.get(id).callFrame, key = `${f.functionName || '(anonymous)'} ${f.url?.replace(/^.*\/js\//, '')}:${f.lineNumber + 1}`; hits.set(key, (hits.get(key) || 0) + (profile.timeDeltas[i] || 0)); }
    result.top = [...hits].sort((a, b) => b[1] - a[1]).slice(0, 18).map(([name, us]) => ({ name, ms: Math.round(us / 100) / 10 }));
  }
  const deltas = result.frames.filter(x => x > 0), sorted = [...deltas].sort((a,b) => a-b);
  Object.assign(result, { name, seconds: duration / 1000, wheelEvents: tick, frames: deltas.length, frameP95: sorted[Math.floor(sorted.length * .95)], frameMax: sorted.at(-1), slowFrames: deltas.filter(x => x > 25).length });
  scenarios.push(result); console.log('MEASURE', name, JSON.stringify({ frames: result.frames, p95: result.frameP95, max: result.frameMax, slow: result.slowFrames, calls: result.calls, metrics: result.metrics, top: result.top?.slice(0, 7) }));
}
let failure;
try {
  spawn(bin, ['serve', '--daemon', '--local', '--port', String(port)], { env, stdio: ['ignore', log, log] });
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim(); auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private server');
  const ws = await createProjectFixture((p,b,m) => api(m,p,b), 'Scroll performance fixture', [root]);
  const terminals = [];
  for (let i = 0; i < 4; i++) terminals.push(await api('POST', '/api/terminals', { ws: ws.id, cwd: root, context: `root:${root}`, cols: 110, rows: 32, command: [python, `${base}/bin/terminal.py`, String(i)] }));
  const agent = await api('POST', '/api/agents', { ws: ws.id, cwd: root, context: `root:${root}`, cols: 110, rows: 32, profile: 'Scroll chat fixture' });
  const mod = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href), pw = mod.default || mod;
  browser = await pw[engine].launch({ env, headless: true, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu', '--disable-software-rasterizer'] } : {}) });
  page = await browser.newPage({ viewport: { width: 1440, height: 960 } });
  await page.exposeFunction('__scrollError', text => errors.push(text));
  if (frontend) for (const name of ['terminals', 'agentrail']) {
    const source = fs.readFileSync(path.resolve(frontend, 'web/js', name + '.js'), 'utf8');
    frontendHashes[name] = createHash('sha256').update(source).digest('hex');
    await page.route(`**/js/${name}.js*`, async route => {
      const response = await route.fetch(), served = await response.text();
      const versions = new Map([...served.matchAll(/(['"])([^'"]+\.m?js)(\?v=[^'"]+)\1/g)].map(m => [m[2], m[2] + m[3]]));
      // Retain the daemon's module identities when serving this tree's body.
      const body = source.replace(/(['"])([^'"]+\.m?js)\1/g, (match, quote, specifier) => versions.has(specifier) ? quote + versions.get(specifier) + quote : match);
      await route.fulfill({ status: 200, contentType: 'text/javascript; charset=utf-8', body });
    });
  }
  await page.addInitScript(() => {
    window.addEventListener('error', e => { if (e.error || e.message) void window.__scrollError(e.error?.stack || e.message); }); window.addEventListener('unhandledrejection', e => void window.__scrollError(e.reason?.stack || String(e.reason)));
    window.__scrollPerf = { active: false, frames: [], calls: {}, long: [], start() { this.frames = []; this.calls = {}; this.long = []; this.parseBytes=0; this.last = performance.now(); this.active = true; }, stop() { this.active = false; return { frames: this.frames, calls: this.calls, long: this.long, parseBytes:this.parseBytes }; }, add(name, ms) { if (!this.active) return; const x = this.calls[name] ||= { n: 0, ms: 0, max: 0 }; x.n++; x.ms += ms; x.max = Math.max(x.max, ms); } };
    const frame = t => { const p = __scrollPerf; if (p.active) { p.frames.push(t - p.last); p.last = t; } requestAnimationFrame(frame); }; requestAnimationFrame(frame);
    try { new PerformanceObserver(list => { if (__scrollPerf.active) __scrollPerf.long.push(...list.getEntries().map(x => ({ duration: x.duration, at: x.startTime }))); }).observe({ entryTypes: ['longtask'] }); } catch { /* WebKit has frame and call timings */ }
  });
  await page.goto(`http://127.0.0.1:${port}/?t=${token}`); await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
  await page.evaluate(id => __loom.switchWorkspace(id), ws.id);
  await page.evaluate(async scrollCounters => {
    const { AgentChat } = await import('/js/agent-chat.js'), { TermBatch } = await import('/js/termbatch.js');
    for (const [proto, names] of [[AgentChat.prototype, ['renderItems', 'renderTurn', 'syncNodes', 'resizeInput', 'showWindow']], [TermBatch.prototype, ['push', '_flush', '_drain']]]) for (const name of names) {
      const original = proto[name]; proto[name] = function(...args) { const start = performance.now(); try { return original.apply(this,args); } finally { __scrollPerf.add(`${proto.constructor.name}.${name}`, performance.now()-start); } };
    }
    if (scrollCounters) {
      const panes = __loom.term.allPanes(), proto = Object.getPrototypeOf(panes.find(p => p.kind === 'terminal'));
      for (const name of ['setNewOutput', 'setTopNote']) {
        const original = proto[name];
        proto[name] = function(...args) { const start = performance.now(); try { return original.apply(this,args); } finally { __scrollPerf.add(`TerminalPane.${name}`,performance.now()-start); } };
      }
    }
    for(const pane of __loom.term.allPanes()) {
      if (scrollCounters) {
        pane.term?.onScroll(() => __scrollPerf.add('xterm.onScroll', 0));
        pane.term?.onWriteParsed(() => __scrollPerf.add('xterm.onWriteParsed', 0));
        pane.term?.onRender(() => __scrollPerf.add('xterm.onRender', 0));
      }
      const original=pane.writeStream;
      pane.writeStream=function(bytes,cb){const start=performance.now();return original.call(this,bytes,()=>{if(__scrollPerf.active)__scrollPerf.parseBytes+=bytes.length;__scrollPerf.add('xterm.parse',performance.now()-start);cb?.();});};
    }
  }, scrollCounters);
  if (engine === 'chromium') cdp = await page.context().newCDPSession(page);
  const terminal = terminals[0].id;
  await page.evaluate(id => __loom.term.focusTerminal(id), terminal);
  await until(() => page.evaluate(id => { const p = __loom.term.paneOf(id); return p?.term?.buffer.active.baseY > 1000 && !p.syncing; }, terminal), 'terminal scrollback');
  await until(()=>page.evaluate(ids=>ids.every(id=>{const p=__loom.term.paneOf(id);return p?.term&&!p.syncing;})&&__loom.term.termBatchStats().queued===0,terminals.map(t=>t.id)),'all initial replays drained');
  await until(()=>page.evaluate(ids=>ids.every(id=>{const b=__loom.term.paneOf(id).term.buffer.active;return Array.from({length:Math.min(40,b.length)},(_,i)=>b.getLine(b.length-1-i)?.translateToString(true)).some(s=>s?.includes('HISTORY-04999'));}),terminals.map(t=>t.id)),'all four terminal fixtures reached their final startup row');
  await sleep(400);
  await measure('terminal-static', `.pane[data-term="${terminal}"] .xterm-screen`, 4000);
  fs.writeFileSync(`${env.HOME}/storm`, '1'); await sleep(700);
  await measure('terminal-storm', `.pane[data-term="${terminal}"] .xterm-screen`);
  await page.evaluate(id => { const p=__loom.term.paneOf(id); p.term.scrollLines(-200); window.__terminalAnchor = p.term.buffer.active.getLine(p.term.buffer.active.viewportY)?.translateToString(true); }, terminal);
  await sleep(400);
  check(await page.evaluate(id => { const p=__loom.term.paneOf(id); return p.term.buffer.active.viewportY < p.term.buffer.active.baseY && !p.newOut.hidden; }, terminal), 'terminal stays detached from output and offers jump to bottom');
  const echo = [];
  for (let i = 0; i < 12; i++) {
    const marker = `ECHO${i}X`;
    const ms = await page.evaluate(async ({ id, marker }) => { const p=__loom.term.paneOf(id), start=performance.now(); return new Promise(resolve => { let timeout; const subscription=p.term.parser.registerOscHandler(777,text=>{if(text!==marker)return false;subscription.dispose();clearTimeout(timeout);resolve(performance.now()-start);return true;});p.sendInput(new TextEncoder().encode(marker),true);timeout=setTimeout(()=>{subscription.dispose();resolve(null);},4000); }); }, { id:terminal,marker }); echo.push(ms); await sleep(50);
  }
  check(echo.every(Number.isFinite), 'terminal input echo arrives during output'); scenarios.push({ name:'terminal-echo',ms:echo });
  fs.unlinkSync(`${env.HOME}/storm`);
  const anchorTerminal=terminals[1].id;
  await page.evaluate(id=>__loom.term.focusTerminal(id),anchorTerminal);await sleep(700);
  await page.evaluate(async id=>{const p=__loom.term.paneOf(id);p.flushOutbox();await new Promise(r=>p.term.write('',r));p.term.scrollToBottom();p.term.scrollLines(-100);window.__terminalAnchor={text:p.term.buffer.active.getLine(p.term.buffer.active.viewportY)?.translateToString(true),marker:p.term.registerMarker(p.term.buffer.active.viewportY-p.term.buffer.active.baseY-p.term.buffer.active.cursorY)};},anchorTerminal);
  await api('POST',`/api/terminals/${anchorTerminal}/input`,{data:'ANCHOR-LOW-VOLUME'});await sleep(250);
  const anchorResult=await page.evaluate(id=>{const p=__loom.term.paneOf(id),a=__terminalAnchor,b=p.term.buffer.active;return {marker:a.marker.line,viewport:b.viewportY,before:a.text,after:b.getLine(b.viewportY)?.translateToString(true)};},anchorTerminal);scenarios.push({name:'terminal-anchor',...anchorResult});
  check(anchorResult.marker===anchorResult.viewport&&anchorResult.before===anchorResult.after,'terminal preserves the actual visible history line across low-volume output');
  if (argv.includes('--status-checks')) {
    const coalesced = argv.includes('--expect-coalesced');
    const storm = scenarios.find(s => s.name === 'terminal-storm');
    if (coalesced) check(storm.calls['xterm.onScroll'].n > 1000 && storm.calls['TerminalPane.setTopNote'].n < storm.calls['xterm.onScroll'].n / 20, 'output scroll notifications coalesce into frame status checks');
    await page.evaluate(id => __loom.term.focusTerminal(id), terminal);
    const settle = () => page.evaluate(() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r))));
    await page.evaluate(id => __loom.term.paneOf(id).term.scrollToTop(), terminal);
    await settle();
    check(await page.evaluate(id => !__loom.term.paneOf(id).topNote.hidden, terminal), 'full scrollback shows the trimmed-top notice');
    await page.evaluate(id => { const p = __loom.term.paneOf(id); p.term.scrollToBottom(); p.term.scrollToTop(); p.term.scrollToBottom(); }, terminal);
    await settle();
    check(await page.evaluate(id => { const p = __loom.term.paneOf(id); return p.topNote.hidden && p.newOut.hidden && p.term.buffer.active.viewportY === p.term.buffer.active.baseY; }, terminal), 'rapid top/bottom changes use the final viewport');
    await page.evaluate(id => __loom.term.paneOf(id).term.scrollLines(-100), terminal);
    await settle();
    check(await page.evaluate(id => __loom.term.paneOf(id).newOut.hidden, terminal), 'scrolling upward alone does not claim new output');
    await api('POST', `/api/terminals/${terminal}/input`, { data: 'STATUS-NEW-OUTPUT' });
    await until(() => page.evaluate(id => !__loom.term.paneOf(id).newOut.hidden, terminal), 'new output status');
    check(true, 'new output while reading history shows the bottom action');
    await page.locator(`.pane[data-term="${terminal}"] .term-newout`).click();
    await settle();
    check(await page.evaluate(id => { const p = __loom.term.paneOf(id); return p.newOut.hidden && p.topNote.hidden && p.term.buffer.active.viewportY === p.term.buffer.active.baseY; }, terminal), 'bottom action returns to output and clears both hints');
    check(await page.evaluate(id => {
      const p = __loom.term.paneOf(id), b = p.term.buffer.active;
      p.term.select(0, b.viewportY, 7); const selected = p.term.getSelection(); p.term.scrollLines(-1);
      return selected.length > 0 && p.term.getSelection() === selected;
    }, terminal), 'history scrolling retains the terminal selection');
    await api('POST', `/api/terminals/${terminal}/input`, { data: 'ALT-STATUS-ENTER' });
    await until(() => page.evaluate(id => __loom.term.paneOf(id).term.buffer.active.type === 'alternate', terminal), 'alternate screen');
    await settle();
    check(await page.evaluate(id => { const p = __loom.term.paneOf(id); return p.newOut.hidden && p.topNote.hidden; }, terminal), 'alternate screen clears normal-buffer hints');
    const screen = await page.locator(`.pane[data-term="${terminal}"] .xterm-screen`).boundingBox();
    await page.mouse.move(screen.x + screen.width / 2, screen.y + screen.height / 2);
    await page.mouse.wheel(0, 96);
    await until(() => /\x1b\[<6[45];/.test(fs.readFileSync(`${env.HOME}/terminal-input-0`, 'utf8')), 'TUI mouse wheel report');
    check(true, 'alternate-screen wheel input reaches the private TUI');
    await api('POST', `/api/terminals/${terminal}/input`, { data: 'ALT-STATUS-LEAVE' });
    await until(() => page.evaluate(id => __loom.term.paneOf(id).term.buffer.active.type === 'normal', terminal), 'normal screen restored');
    await settle();
    check(await page.evaluate(id => { const p = __loom.term.paneOf(id), b = p.term.buffer.active; return p.topNote.hidden === !(b.viewportY === 0 && b.baseY > 0 && b.length >= p.term.rows + p.term.options.scrollback); }, terminal), 'returning from alternate screen reflects the current normal viewport');
    const rail = await page.evaluate(async id => {
      const p = __loom.term.paneOf(id), rail = p.rail;
      await new Promise(r => p.term.write('RAIL-HISTORY\r\n'.repeat(200), r));
      rail.syncTermHooks(); p.term.scrollToBottom(); rail.showHint(); p.term.scrollLines(-1);
      const dismissed = rail.hintEl.hidden;
      const changes = []; const observer = new MutationObserver(records => changes.push(...records));
      observer.observe(rail.hintEl, { attributes: true, attributeFilter: ['hidden'] });
      for (let i = 0; i < 100; i++) p.term.scrollLines(i % 2 ? 1 : -1);
      await Promise.resolve(); observer.disconnect();
      rail.armHint(); p.term.scrollLines(-1);
      return { dismissed, hiddenWrites: changes.length, armedCancelled: rail.hintUntil === 0 };
    }, agent.id);
    scenarios.push({ name: 'inactive-rail-hint', ...rail });
    check(rail.dismissed && rail.armedCancelled, 'scrolling cancels both visible and armed read hints');
    if (coalesced) check(rail.hiddenWrites === 0, 'inactive rail hints cause no redundant hidden attribute writes');
    const released = await page.evaluate(id => {
      const p = __loom.term.paneOf(id), old = p.term;
      p.term.scrollToBottom(); p.term.scrollLines(-10); p.release();
      const cancelled = !p.scrollStatusFrame && p.term === null;
      p.revive(); p.ensureOpen();
      return { cancelled, replaced: old !== p.term };
    }, terminal);
    await until(() => page.evaluate(id => { const p = __loom.term.paneOf(id); return !p.syncing && !p.released; }, terminal), 'released terminal reopens');
    await settle();
    check(released.cancelled && released.replaced, 'release cancels the old status frame before terminal revival');
    check(await page.evaluate(id => {
      const p = __loom.term.paneOf(id); p.term.scrollLines(-1); p.dispose();
      return !p.scrollStatusFrame && p.term === null;
    }, terminals[3].id), 'dispose cancels pending scroll status work');
    await settle();
  }
  if(!argv.includes('--terminal-only')) {
  await page.evaluate(id => __loom.term.focusTerminal(id), agent.id);
  await until(() => fs.existsSync(`${env.HOME}/chat-path`), 'native transcript fixture');
  await page.evaluate(id => __loom.term.paneOf(id).chat.setActive(true,true), agent.id);
  await until(() => page.evaluate(id => { const c=__loom.term.paneOf(id).chat; return c.identity && c.items.size>100 && !c.loading; }, agent.id), 'long Chat history');
  await page.evaluate(id => { const c=__loom.term.paneOf(id).chat; c.input.value='draft must survive'; c.input.setSelectionRange(2,7); c.saveDraft(); }, agent.id);
  await measure('chat-static', `.pane[data-term="${agent.id}"] .chat-scroll`, 4000);
  fs.writeFileSync(`${env.HOME}/chat-terminal-storm`,'1');
  await measure('chat-hidden-terminal-storm', `.pane[data-term="${agent.id}"] .chat-scroll`,4000);
  const refresh = await page.evaluate(async id => { const c=__loom.term.paneOf(id).chat; const durations=[]; for(let i=0;i<30;i++){const start=performance.now();c.renderItems(false);durations.push(performance.now()-start);}return {ms:durations,items:c.items.size,nodes:c.list.querySelectorAll('*').length}; },agent.id);
  scenarios.push({name:'chat-unchanged-projection',...refresh}); console.log('MEASURE chat-unchanged-projection',JSON.stringify(refresh));
  let lastAppend=0;
  await measure('chat-live', `.pane[data-term="${agent.id}"] .chat-scroll`, seconds*1000, async tick => { if(Date.now()-lastAppend>300){lastAppend=Date.now();fs.writeFileSync(`${env.HOME}/chat-command`,String(tick));} });
  await page.evaluate(id=>__loom.term.paneOf(id).chat.latest(),agent.id);
  const beforeLive=await page.evaluate(id=>__loom.term.paneOf(id).chat.end,agent.id);
  await measure('chat-follow-live', `.pane[data-term="${agent.id}"] .chat-scroll`,seconds*1000,async tick=>{if(Date.now()-lastAppend>300){lastAppend=Date.now();fs.writeFileSync(`${env.HOME}/chat-command`,'follow-'+tick);}},true);
  await until(()=>page.evaluate(({id,before})=>{const c=__loom.term.paneOf(id).chat;return c.end>before&&[...c.items.values()].some(it=>it.text?.includes('Live answer follow-'));},{id:agent.id,before:beforeLive}),'new live native records applied');
  check(true,'live Chat applies new native records while following bottom');
  check(await page.evaluate(id => {const c=__loom.term.paneOf(id).chat;return c.input.value==='draft must survive'&&c.input.selectionStart===2&&c.input.selectionEnd===7;},agent.id),'Chat draft and caret selection survive live projection and scrolling');
  await page.evaluate(id => {const c=__loom.term.paneOf(id).chat;c.scroller.scrollTop=250;c.stuck=false;},agent.id);await sleep(80);
  const readAnchor=await page.evaluate(id=>{const c=__loom.term.paneOf(id).chat;return {top:c.scroller.scrollTop,text:c.list.firstElementChild.textContent};},agent.id);
  fs.writeFileSync(`${env.HOME}/chat-command`,'anchor-check');await sleep(1500);
  check(await page.evaluate(({id,anchor})=>{const c=__loom.term.paneOf(id).chat;return Math.abs(c.scroller.scrollTop-anchor.top)<2&&c.list.firstElementChild.textContent===anchor.text;},{id:agent.id,anchor:readAnchor}),'reading old Chat messages retains viewport when new records arrive');
  await page.evaluate(id=>__loom.term.paneOf(id).chat.latest(),agent.id);await sleep(300);
  check(await page.evaluate(id=>{const c=__loom.term.paneOf(id).chat;return c.stuck&&c.scroller.scrollHeight-c.scroller.clientHeight-c.scroller.scrollTop<2;},agent.id),'Chat latest view follows bottom');
  fs.unlinkSync(`${env.HOME}/chat-terminal-storm`);
  await api('POST',`/api/terminals/${agent.id}/input`,{data:'CHAT-RETURN-MARKER'});
  await sleep(100);
  await page.evaluate(id=>__loom.term.paneOf(id).chat.setActive(false,true),agent.id);
  await until(()=>page.evaluate(id=>{const p=__loom.term.paneOf(id),b=p.term.buffer.active;return Array.from({length:Math.min(200,b.length)},(_,i)=>b.getLine(b.length-1-i)?.translateToString(true)).some(s=>s?.includes('CHAT-RETURN-MARKER'));},agent.id),'latest PTY output on return');
  check(await page.evaluate(id=>{const p=__loom.term.paneOf(id);return !p.chat.active&&p.term.element.offsetWidth>0;},agent.id),'returning from Chat immediately reveals the retained terminal output');
  await page.evaluate(id=>__loom.term.paneOf(id).chat.setActive(true),agent.id);
  const agentTab=await page.evaluate(id=>__loom.app.ui.contexts[__loom.app.ui.ctx].tabs.find(t=>t.tree.k==='terminal'&&t.tree.id===id)?.id,agent.id);
  assert.ok(agentTab,'Agent has an independent tab before docking');
  await page.evaluate(id=>__loom.term.focusTerminal(id),terminal);
  await page.locator(`.tab[data-tab="${agentTab}"]`).click({button:'right'});
  await page.getByText('拆分到当前标签右侧',{exact:true}).click();
  await until(()=>page.locator(`.pane[data-term="${agent.id}"] .agent-chat`).isVisible(),'Chat beside terminal');
  fs.writeFileSync(`${env.HOME}/chat-terminal-storm`,'1');
  await measure('terminal-beside-chat-cli-output',`.pane[data-term="${terminal}"] .xterm-screen`,seconds*1000);
  fs.unlinkSync(`${env.HOME}/chat-terminal-storm`);
  check(await page.evaluate(id=>{const c=__loom.term.paneOf(id).chat,node=c.list.querySelector('.chat-message .sv-text');const text=document.createTreeWalker(node,NodeFilter.SHOW_TEXT).nextNode(),range=document.createRange();range.setStart(text,0);range.setEnd(text,Math.min(5,text.length));const selection=getSelection();selection.removeAllRanges();selection.addRange(range);const before=selection.toString();c.renderItems(false);c.renderQuestion();return node.isConnected&&selection.toString()===before&&before.length>0;},agent.id),'unchanged Chat projection retains the selected message text');
  }
  await page.screenshot({ path:`${out}/${engine}.png` });
  assert.deepEqual(errors,[]);
} catch(e) {failure=e;console.error(e.stack||e);if(page)try{await page.screenshot({path:`${out}/failure.png`});}catch{/* original failure */}}
finally {try{await dispose();}finally{const resources=await finishResources();fs.writeFileSync(`${out}/result.json`,JSON.stringify({engine,binary:bin,frontend,frontendHashes,base,seconds,checks,scenarios,errors,resources,passed:!failure,error:failure?.stack},null,2));}}
if(failure)process.exitCode=1;

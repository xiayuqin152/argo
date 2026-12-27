#!/usr/bin/env node
// Private PTY + real xterm: a queued resize and the bytes on either side
// survive a resumed connection together. No user terminal or model is used.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { loomdBinary, opt } from './e2e-args.mjs';
import { freePort } from './cdp.mjs';
import { safePath } from './safe-path.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { launchEngine } from './page-engine.mjs';
import { ownedTempDir, trackTestEnv, registerProcess, registerDisposer, recordOwned, stopOwned, finishResources } from './test-resources.mjs';

const argv = process.argv.slice(2), engine = opt(argv, '--engine', 'chromium');
const alternate = !argv.includes('--normal');
const out = path.resolve(opt(argv, '--out', opt(argv, '--shots', '/tmp/argo-terminal-resume-order')));
fs.mkdirSync(out, { recursive: true });
const base = ownedTempDir('terminal-resume-order-'), env = { ...process.env };
for (const key of Object.keys(env)) if (/^(LOOM_|ORCA_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|https?_proxy$|all_proxy$|HTTPS?_PROXY$|ALL_PROXY$)/.test(key)) delete env[key];
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_STATE_HOME: 'state', XDG_CONFIG_HOME: 'config', XDG_DATA_HOME: 'data', XDG_CACHE_HOME: 'cache', XDG_RUNTIME_DIR: 'runtime' })) {
  env[key] = path.join(base, dir); fs.mkdirSync(env[key], { recursive: true, mode: 0o700 });
}
fs.mkdirSync(path.join(base, 'bin'), { mode: 0o700 });
env.PATH = safePath(path.join(base, 'bin')); env.LOOM_CLI_PATH = path.join(base, 'bin'); env.GOMAXPROCS = '2'; env.SHELL = '/bin/bash';
trackTestEnv(env);
fs.mkdirSync(path.join(env.XDG_CONFIG_HOME, 'loom'), { recursive: true, mode: 0o700 });
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom/config.json'), '{"ext":false,"gateway":{"listen":"127.0.0.1:0"}}');
const root = path.join(base, 'project'); fs.mkdirSync(root, { mode: 0o700 });
const fake = path.join(base, 'bin/fake-terminal.py');
fs.writeFileSync(fake, `#!/usr/bin/python3
import os,sys,tty
tty.setraw(0)
os.write(1,b'${alternate ? '\\x1b[?1049h\\x1b[2J\\x1b[H' : ''}PRIVATE-PTY-READY\\r\\n')
pending=b''
while True:
 data=os.read(0,4096)
 if not data: break
 pending+=data
 while b'\\n' in pending:
  line,pending=pending.split(b'\\n',1)
  os.write(1,line+b'\\r\\n')
`, { mode: 0o700 });
const binary = loomdBinary(argv, path.join(base, 'bin'));
const port = await freePort(), log = fs.openSync(path.join(out, 'daemon.log'), 'w');
let browser, auth, passed = false;
const checks = [], errors = [];
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
async function until(fn, label) {
  const end = Date.now() + 30000; let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (error) { last = error.message; } await sleep(25); }
  throw Error(`${label}: ${JSON.stringify(last)}`);
}
async function api(method, url, body) {
  const response = await fetch(`http://127.0.0.1:${port}${url}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body), signal: AbortSignal.timeout(10000) });
  assert.ok(response.ok, `${url}: ${response.status} ${await response.clone().text()}`);
  const text = await response.text(); return text ? JSON.parse(text) : null;
}
registerDisposer(() => stopOwned(recordOwned(env), env));
try {
  const server = spawn(binary, ['serve', '--local', '--port', String(port)], { env, stdio: ['ignore', log, log] }); registerProcess(server, env);
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
  const token = fs.readFileSync(`${env.XDG_STATE_HOME}/loom/token`, 'utf8').trim();
  auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private serve');
  const workspace = await createProjectFixture((url, body, method) => api(method, url, body), 'Resume geometry', [root]);
  const terminal = await api('POST', '/api/terminals', { ws: workspace.id, cwd: root, command: [fake], cols: 100, rows: 30, context: 'root:' + root });
  browser = await launchEngine(engine, [], env);
  const page = await browser.connect();
  page.on('Runtime.exceptionThrown', value => errors.push(value.exceptionDetails.exception?.description || value.exceptionDetails.text));
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1500, height: 1100, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.navigate', { url: `http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}` });
  const ref = `__loom.term.paneOf(${JSON.stringify(terminal.id)})`;
  await until(() => page.evaluate(`!!${ref}?.opened && !${ref}.syncing`), 'real terminal ready');
  await page.evaluate(`(async()=>{
    const p=${ref}; window.__resumePane=p; window.__resumeWire=[]; window.__heldWrites=[]; window.__resumeSizes=[];
    p.canClaimGeometry=()=>false;
    const write=p.writeStream.bind(p); window.__resumeWrite=write;
    p.writeStream=(b,cb)=>{__heldWrites.push({b,cb})};
    window.__resumeOp=p.writeOp.bind(p);
    p.writeOp=(fn,cb)=>{__heldWrites.push({fn,cb})};
    p.isOnScreen=()=>false;
    const resize=p.term.resize.bind(p.term);
    p.term.resize=(cols,rows)=>{__resumeSizes.push([cols,rows]);return resize(cols,rows)};
    const binary=p.sock.h.onBinary, text=p.sock.h.onText;
    p.sock.h.onBinary=b=>{__resumeWire.push({type:'bytes',bytes:Array.from(b)});binary(b)};
    p.sock.h.onText=m=>{__resumeWire.push(m);text(m)};
  })()`);
  const old = await api('GET', `/api/terminals/${terminal.id}`);
  const target = { cols: Math.max(20, old.cols - 19), rows: old.rows };
  const before = 'C04-BEFORE-中文-🙂-' + 'A'.repeat(Math.max(150, old.cols * 2));
  const after = 'C04-AFTER-中文-🙂-' + 'B'.repeat(Math.max(150, old.cols * 2));
  await api('POST', `/api/terminals/${terminal.id}/input`, { data: before + '\n', user: true });
  await until(() => page.evaluate(`__resumeWire.some(x=>x.type==='bytes' && new TextDecoder().decode(new Uint8Array(x.bytes)).includes('C04-BEFORE'))`), 'hidden pre-resize output');
  // A different viewer resizes the PTY while our parser is paused. Use a
  // separate, ungrouped connection, exactly as a legacy client would.
  await page.evaluate(`(async () => {
    const url = new URL(__resumePane.sock.ws.url);
    url.searchParams.delete('focusGroup');
    url.searchParams.delete('since');
    const viewer = new WebSocket(url);
    await new Promise((resolve, reject) => {
      viewer.onerror = () => reject(new Error('second viewer failed to attach'));
      viewer.onopen = () => {
        viewer.send(JSON.stringify({type:'resize',cols:${target.cols},rows:${target.rows}}));
        viewer.close();
        resolve();
      };
    });
  })()`);
  await until(() => page.evaluate(`__resumeWire.some(x=>x.type==='resize'&&x.cols===${target.cols})`), 'split resize queued');
  await api('POST', `/api/terminals/${terminal.id}/input`, { data: after + '\n', user: true });
  await until(() => page.evaluate(`__resumeWire.some(x=>x.type==='bytes' && new TextDecoder().decode(new Uint8Array(x.bytes)).includes('C04-AFTER'))`), 'hidden post-resize output');
  const resumed = await page.evaluate(`__resumePane.flow.stats.resumes`);
  await page.evaluate(`__resumePane.sock.ws.close()`);
  await until(() => page.evaluate(`__resumePane.sock.open && __resumePane.flow.stats.resumes>${resumed}`), 'real resumed connection');
  const result = await page.evaluate(String.raw`(async()=>{
    const p=__resumePane;
    const ref=document.createElement('div');ref.style.cssText='position:absolute;left:0;top:0;width:1200px;height:1000px;visibility:hidden';document.body.append(ref);
    const {Terminal}=await import('/vendor/xterm/xterm.mjs');
    const {Unicode11Addon}=await import('/vendor/xterm/addon-unicode11.mjs');
    const expected=new Terminal({cols:${old.cols},rows:${old.rows},scrollback:20000,allowProposedApi:true});expected.open(ref);
    expected.loadAddon(new Unicode11Addon());expected.unicode.activeVersion='11';
    const write=b=>new Promise(resolve=>expected.write(b,resolve));
    // Both parsers start at the same existing screen. No fixture bytes have
    // parsed yet in the live view, so replay its current buffer via text.
    const initial=p.term.buffer.active;
    if(initial.type==='alternate')await write('\x1b[?1049h');
    await write(Array.from({length:initial.length},(_,i)=>initial.getLine(i).translateToString(true)).join('\r\n')+'\x1b['+(initial.cursorY+1)+';'+(initial.cursorX+1)+'H');
    for(const item of __resumeWire){
      if(item.type==='bytes')await write(new Uint8Array(item.bytes));
      else if(item.type==='resize'||item.type==='snapshot')expected.resize(item.cols,item.rows);
    }
    const read=t=>{const b=t.buffer.active;return {lines:Array.from({length:b.length},(_,i)=>({text:b.getLine(i).translateToString(true),wrapped:b.getLine(i).isWrapped})),cols:t.cols,rows:t.rows,cursorX:b.cursorX,cursorY:b.cursorY,baseY:b.baseY}};
    // Reveal flushes the pane's TermBatch queue. Feed held bytes one parser
    // callback at a time, retaining intervening resize operations.
    p.isOnScreen=()=>true;p.flushOutbox();
    while(__heldWrites.length){const item=__heldWrites.shift();await new Promise(resolve=>(item.fn?__resumeOp(item.fn,()=>{item.cb?.();resolve()}):__resumeWrite(item.b,()=>{item.cb?.();resolve()})))}
    await new Promise(resolve=>p.term.write('',resolve));
    const actual=read(p.term),reference=read(expected),sizes=[...__resumeSizes];
    // A non-resumable snapshot really replaces the screen. Operations already
    // handed to the parser still need to reject that old screen generation.
    p.isOnScreen=()=>false;p.resizeScreen(${old.cols + 7},${old.rows});p.flushOutbox();
    const resetAt=__resumeSizes.length;
    p.flow.snapshot({offset:0,end:0,cols:${target.cols - 3},rows:${target.rows},resume:false});p.flushOutbox();
    while(__heldWrites.length){const item=__heldWrites.shift();await new Promise(resolve=>(item.fn?__resumeOp(item.fn,()=>{item.cb?.();resolve()}):__resumeWrite(item.b,()=>{item.cb?.();resolve()})))}
    const result={actual,reference,sizes,resetSizes:__resumeSizes.slice(resetAt),wire:__resumeWire.map(x=>x.type==='bytes'?{type:'bytes',length:x.bytes.length}:x),flow:p.flow.stats,target:${JSON.stringify(target)}};
    expected.dispose();ref.remove();return result;
  })()`);
  fs.writeFileSync(path.join(out, 'resume-order.json'), JSON.stringify(result, null, 2));
  assert.deepEqual(result.actual, result.reference, 'resumed view matches a continuously parsed PTY stream across the split resize');
  const text = result.actual.lines.map(line => line.text).join('');
  assert.equal(text.split('C04-BEFORE').length - 1, 1); assert.equal(text.split('C04-AFTER').length - 1, 1);
  assert.ok(text.includes('中文-🙂')); assert.ok(!text.includes('\ufffd'));
  assert.ok(result.sizes.filter(([cols]) => cols === target.cols).length >= 2, 'queued resize and resume snapshot both retain their ordered grid');
  assert.deepEqual(result.resetSizes, [[target.cols - 3, target.rows]], 'a fresh screen rejects the old queued resize');
  checks.push('real reconnect resumes without resetting or duplicating bytes', 'queued split resize stays before its new-width bytes', 'hidden output reaches the revealed xterm intact, including CJK/emoji', 'fresh snapshot rejects geometry queued for the old screen');
  assert.deepEqual(errors, []);
  passed = true;
  console.log('PASS', engine, checks.join('; '));
} catch (error) {
  errors.push(error.stack || String(error));
  throw error;
} finally {
  await browser?.close();
  const resources = await finishResources();
  fs.writeFileSync(path.join(out, 'result.json'), JSON.stringify({ engine, alternate, passed, checks, errors, resources }, null, 2));
}

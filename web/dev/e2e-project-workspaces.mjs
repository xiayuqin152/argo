#!/usr/bin/env node
// Real loomd + ptyd + Chromium. Private HOME/XDG, fake CLIs, random loopback.
// Usage: node web/dev/e2e-project-workspaces.mjs [--loomd <path>] [--shots <dir>]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import net from 'node:net';
import assert from 'node:assert/strict';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { runMarker, trackTestEnv, loomdBinary, shotsDir } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-project-workspaces');
const runtime = fs.mkdtempSync(path.join(os.tmpdir(), 'lpw-ui-'));
const env = { ...runMarker(), PATH: safePath(`${runtime}/bin`), HOME: `${runtime}/h`, SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color' };
for (const [key, suffix] of Object.entries({ XDG_CONFIG_HOME: 'c', XDG_STATE_HOME: 's', XDG_DATA_HOME: 'd', XDG_CACHE_HOME: 'k', XDG_RUNTIME_DIR: 'r' })) env[key] = `${runtime}/${suffix}`;
for (const d of [...Object.values(env).filter(p => p.startsWith(runtime) && !p.includes(':')), `${runtime}/bin`]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
for (const name of ['claude', 'codex', 'gemcc', 'altcc', 'extcli', 'traexcc', 'code', 'openvscode-server']) {
  fs.writeFileSync(`${runtime}/bin/${name}`, '#!/bin/sh\nif [ "$1" = agents ]; then echo "[]"; exit; fi\necho "isolated fake CLI"\nexit 0\n', { mode: 0o700 });
}
const fake = `${runtime}/bin/fixture-agent`;
fs.writeFileSync(fake, '#!/bin/sh\necho "fixture-agent waiting"\nexec /usr/bin/sleep 600\n', { mode: 0o700 });
const backgroundScript = '#!/bin/sh\ncase "$1" in\n--version) echo "2.1.289 (Claude Code)";;\nagents) exec /bin/cat "$0.json";;\nattach) echo "fixture attached $2"; exec /usr/bin/sleep 600;;\n*) echo "unexpected fake CLI call" >&2; exit 97;;\nesac\n';
for (const name of ['claude', 'gemcc']) {
  fs.writeFileSync(`${runtime}/bin/${name}`, backgroundScript, {mode: 0o700});
  fs.writeFileSync(`${runtime}/bin/${name}.json`, '[]');
}
const config = `${env.XDG_CONFIG_HOME}/loom`;
fs.mkdirSync(config, { recursive: true, mode: 0o700 });
fs.writeFileSync(`${config}/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false, profiles: [
  { name: 'Fixture Agent', engine: 'other', command: fake },
  { name: 'Fixture Background', engine: 'claude', command: `${runtime}/bin/claude` },
  { name: 'Fixture Wrapper', engine: 'claude', command: `${runtime}/bin/gemcc` },
] }), { mode: 0o600 });
const write = (p, text) => { fs.mkdirSync(path.dirname(p), { recursive: true }); fs.writeFileSync(p, text); };
const folder = `${env.HOME}/ordinary-parent`;
const other = `${env.HOME}/other-location`;
const third = `${env.HOME}/third-location`;
for (const p of [folder, other, third]) fs.mkdirSync(p, { recursive: true });
const git = (cwd, ...argv) => execFileSync('/usr/bin/git', ['-c', 'user.name=fixture', '-c', 'user.email=fixture@example.com', ...argv], { cwd, env: { ...env, GIT_CONFIG_NOSYSTEM: '1' }, stdio: 'pipe' }).toString().trim();
const checkout = `${folder}/sample-checkout`;
write(`${checkout}/readme.md`, '# fixture\n'); git(checkout, 'init', '-qb', 'main'); git(checkout, 'add', '.'); git(checkout, 'commit', '-qm', 'fixture');
const checkoutB = `${folder}/another-checkout`;
write(`${checkoutB}/file.txt`, 'second fixture\n'); git(checkoutB, 'init', '-qb', 'main'); git(checkoutB, 'add', '.'); git(checkoutB, 'commit', '-qm', 'fixture');
let wsId;
const wsFile = `${config}/workspaces.json`;
const now = new Date().toISOString();
const token = 'b'.repeat(64); // throwaway token; never written to evidence
const tokenFile = `${runtime}/token`;
fs.writeFileSync(tokenFile, token, { mode: 0o600 });
let port = 0;
let base = '';
const socket = `${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`;
const children = [];
const allPids = new Set();
let serve, ptyd, chrome, page;
let pageLoads = 0;
const checks = [];
const errors = [];
let expectedHttpErrors = false;
const sleep = ms => new Promise(r => setTimeout(r, ms));
const ok = (condition, label) => { assert.ok(condition, label); checks.push(label); console.log('✓ ' + label); };
const wait = async (fn, label, ms = 15000) => {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(80); }
  throw new Error(`timeout ${label}: ${JSON.stringify(last)}`);
};
const api = async (method, url, body, expected = 200) => {
  const r = await fetch(base + url, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });
  const text = await r.text();
  assert.equal(r.status, expected, `${method} ${url}: ${text}`);
  return text ? JSON.parse(text) : null;
};
trackTestEnv(env);
function start(argv, name) {
  const log = fs.openSync(`${out}/${name}.log`, 'a', 0o600);
  const child = spawn(binary, argv, { env, stdio: ['ignore', log, log], detached: true });
  fs.closeSync(log); children.push(child); allPids.add(child.pid); return child;
}
async function stop(child) {
  if (!child || child.exitCode !== null) return;
  child.kill('SIGTERM');
  await wait(() => child.exitCode !== null || child.signalCode !== null, 'process stops', 10000);
}
// Start serve on a fresh ephemeral port. A lost freePort() race makes the
// child exit with EADDRINUSE; retry with another port. A slow-but-alive child
// is a loaded machine, not a collision: wait for health with a generous
// startup bound and include the daemon log in the error.
async function startDaemon(name = 'loomd', tries = 3) {
  let last;
  for (let attempt = 1; attempt <= tries; attempt++) {
    port = await freePort();
    base = `http://127.0.0.1:${port}`;
    serve = start(['serve', '--port', String(port), '--token-file', tokenFile], name);
    const deadline = Date.now() + 60000;
    while (Date.now() < deadline) {
      if (serve.exitCode !== null || serve.signalCode !== null) break;
      try { await api('GET', '/api/health'); return serve; } catch { /* starting */ }
      await sleep(100);
    }
    const exited = serve.exitCode !== null || serve.signalCode !== null;
    try { serve.kill('SIGTERM'); } catch { /* gone */ }
    let tail = '';
    try { tail = fs.readFileSync(`${out}/${name}.log`, 'utf8').slice(-3000); } catch { /* no log */ }
    last = new Error(`private daemon ${exited ? `exited (${serve.exitCode})` : 'did not answer /api/health in 60s'} on port ${port}${tail ? `; log: ${tail}` : ''}`);
    if (!exited) break;
  }
  throw last;
}
async function pty(req) {
  const conn = net.createConnection(socket);
  const frame = obj => { const data = Buffer.from(JSON.stringify(obj)); const head = Buffer.alloc(5); head[0] = 74; head.writeUInt32BE(data.length, 1); return Buffer.concat([head, data]); };
  let buf = Buffer.alloc(0), phase = 0;
  return new Promise((resolve, reject) => {
    conn.on('error', reject);
    conn.on('connect', () => conn.write(frame({ op: 'hello', version: 1 })));
    conn.on('data', data => {
      buf = Buffer.concat([buf, data]);
      while (buf.length >= 5 && buf.length >= 5 + buf.readUInt32BE(1)) {
        const n = buf.readUInt32BE(1); const obj = JSON.parse(buf.subarray(5, n + 5)); buf = buf.subarray(n + 5);
        if (!obj.ok) { conn.end(); reject(new Error(obj.error)); return; }
        if (phase++ === 0) conn.write(frame(req)); else { conn.end(); resolve(obj); }
      }
    });
  });
}
const ev = js => page.evaluate(js);
const until = (js, label) => wait(() => ev(`!!(${js})`), label);
const q = sel => `document.querySelector(${JSON.stringify(sel)})`;
const byText = (sel, text) => `[...document.querySelectorAll(${JSON.stringify(sel)})].find(e => e.textContent.includes(${JSON.stringify(text)}))`;
async function click(expr, clickCount = 1) {
  const r = await ev(`(() => { const el = ${expr}; if (!el) throw new Error('missing click target'); el.scrollIntoView({block:'nearest'}); const b = el.getBoundingClientRect(); return {x:b.x + Math.min(b.width/2,40), y:b.y+b.height/2}; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', button: 'left', clickCount, ...r });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', button: 'left', clickCount, ...r });
  await sleep(80);
}
async function key(key, modifiers = 0) {
  const codes = { Enter: 13, Escape: 27, Tab: 9, ArrowDown: 40, ArrowUp: 38, ArrowLeft: 37, ArrowRight: 39, F10: 121, ' ': 32 };
  const code = codes[key] || key.toUpperCase().charCodeAt(0);
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key, windowsVirtualKeyCode: code, modifiers, ...(key === 'Enter' ? { text: '\r' } : key === ' ' ? {text:' '} : {}) });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key, windowsVirtualKeyCode: code, modifiers });
  await sleep(80);
}
const fill = (selector, text) => ev(`(() => {const i = document.querySelector(${JSON.stringify(selector)}); i.value=${JSON.stringify(text)}; i.dispatchEvent(new Event('input',{bubbles:true})); i.focus();})()`);
const row = id => q(`.t-row[data-id="ws:${id}"]`);
const projectRow = id => q(`.t-row[data-id="project:${id}"]`);
const snapshot = async name => {
  const r = await page.send('Page.captureScreenshot', { format: 'png' }); fs.writeFileSync(`${out}/${name}.png`, Buffer.from(r.data, 'base64'));
};
async function reload() {
  const before = pageLoads;
  await page.send('Page.reload');
  await wait(() => pageLoads > before, 'new document loaded');
  await until(`document.documentElement.dataset.ready === '1'`, 'reload ready');
}
async function openRowMenu(selector, what) {
  // A coordinate click can land while a sidebar/row re-render moves the
  // target under load. Retry until the menu is observably open.
  for (let i = 0; i < 20; i++) {
    await click(selector);
    try { await wait(() => ev(`!!document.querySelector('.menu')`), what, 800); return; } catch { /* retry */ }
  }
  await until(q('.menu'), what);
}
async function wsMenu(id, label) {
  const projectID = await ev(`__loom.app.workspaces.find(w=>w.id===${JSON.stringify(id)})?.projectId`);
  if (await ev(`${projectRow(projectID)}?.getAttribute('aria-expanded') === 'false'`)) await click(projectRow(projectID));
  const target = q(`.t-row[data-id="ws:${id}"] .row-more`);
  await until(target, 'workspace menu target in refreshed sidebar');
  await openRowMenu(target, 'workspace menu');
  await click(byText('.menu [role=menuitem]', label));
}
async function pMenu(id, label) {
  await openRowMenu(q(`.t-row[data-id="project:${id}"] .row-more`), 'project menu');
  await click(byText('.menu [role=menuitem]', label));
}

try {
  ptyd = start(['ptyd'], 'ptyd');
  await wait(() => fs.existsSync(socket), 'private ptyd');
  await startDaemon('loomd');
  const project = await api('POST','/api/projects',{name:'示例开发项目 · 多目录',path:folder});
  wsId=project.workspace.id;
  const twin=await api('POST','/api/workspaces',{projectId:project.project.id,name:'需求 B · 独立会话'});
  const unrelated=await api('POST','/api/projects',{name:'另一个项目',path:other});
  const beforeGit=git(checkout,'worktree','list','--porcelain');
  const third=await api('POST','/api/workspaces',{projectId:project.project.id,name:'需求 C'});
  ok(third.path===folder&&third.roots.length===1&&git(checkout,'worktree','list','--porcelain')===beforeGit,'Workspace only creates a name/projectId identity; ordinary parent does not discover either child Git repo');
  await api('PUT',`/api/workspaces/${wsId}`,{name:'需求 A · 终端布局独立'});
  const terms=[];
  for(const ws of [wsId,wsId,twin.id]){
    const t=await api('POST','/api/terminals',{ws,cwd:folder,context:'root:'+folder,command:['/bin/bash','--noprofile','--norc','-i'],cols:100,rows:30});terms.push(t);allPids.add(t.pid);
  }
  const ui={ctx:'root:'+folder,codeHidden:true,editorState:1,editorTabs:{tabs:[],active:null,manual:true},contexts:{
    ['root:'+folder]:{tabs:[{id:'original-split',tree:{d:'h',r:0.37,a:{k:'terminal',id:terms[0].id},b:{k:'terminal',id:terms[1].id}},focus:'terminal:'+terms[0].id}],active:'original-split'}
  },sizes:{sidebar:300,code:0.46},selected:[],collapsed:[]};
  chrome=await launchChrome([],env);page=await connectPage(chrome.port);
  page.on('Page.loadEventFired',()=>pageLoads++);
  page.on('Runtime.exceptionThrown',p=>errors.push(p.exceptionDetails.exception?.description||p.exceptionDetails.text));
  page.on('Runtime.consoleAPICalled',p=>{if(p.type==='error'&&!expectedHttpErrors)errors.push(p.args.map(a=>a.value||a.description).join(' '));});
  page.on('Log.entryAdded',p=>{if(p.entry.level==='error'&&!expectedHttpErrors)errors.push(p.entry.text);});
  const mutations=[];
  page.on('Network.requestWillBeSent',({request})=>{if(request.method!=='GET'&&request.url.includes('/api/'))mutations.push({method:request.method,path:new URL(request.url).pathname,body:request.postData?JSON.parse(request.postData):null});});
  await page.send('Network.enable');await page.send('Runtime.enable');await page.send('Log.enable');await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride',{width:1120,height:900,deviceScaleFactor:1,mobile:false});
  await page.send('Page.addScriptToEvaluateOnNewDocument',{source:`if(!localStorage.getItem('loom.ws.self.${wsId}')){localStorage.setItem('loom.ws.self.${wsId}',${JSON.stringify(JSON.stringify(ui))});localStorage.setItem('loom.lastWs.self',${JSON.stringify(JSON.stringify(wsId))});}`});
  await page.send('Page.navigate',{url:`${base}/?t=${token}`});await until(`document.documentElement.dataset.ready==='1'`,'ready');
  ok(await ev(`__loom.app.ui.ctx===${JSON.stringify('root:'+folder)}&&!document.querySelector('#sidebar .bg-controls')&&document.querySelectorAll('#sidebar .project-row').length===2`),'compact Project → demand Workspace sidebar; no empty background block');
  const layout=await ev(`JSON.stringify(__loom.app.ui.contexts[${JSON.stringify('root:'+folder)}].tabs)`);
  await ev(`__loom.switchWorkspace(${JSON.stringify(twin.id)})`);
  ok(await ev(`!JSON.stringify(__loom.app.ui.contexts).includes(${JSON.stringify(terms[0].id)})&&JSON.stringify(__loom.app.ui.contexts).includes(${JSON.stringify(terms[2].id)})`),'same-path Workspace terminal/layout identity stays separate');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsId)})`);
  ok(await ev(`JSON.stringify(__loom.app.ui.contexts[${JSON.stringify('root:'+folder)}].tabs)===${JSON.stringify(layout)}`),'returning restores exact original split/tab/terminal IDs');
  const context=await ev('__loom.app.ui.ctx');
  await click(projectRow(project.project.id));await key('Enter');await key(' ');
  ok(await ev('__loom.app.ui.ctx')===context,'Project click/Enter/Space only toggle; they never select a directory');
  await ev(`__loom.sidebar.revealWorkspace(${JSON.stringify(wsId)});__loom.sidebar.render()`);
  await click(q(`.project-row[data-id="project:${project.project.id}"] .project-add`));
  await until(q('#nw-name'),'name composer');
  ok(await ev(`document.querySelectorAll('.dialog input').length===1&&!document.querySelector('#nw-path')&&!document.querySelector('#nw-project')&&document.querySelector('.dialog').textContent.includes('共用项目目录，会话与布局独立')`),'new Workspace composer contains only a name and shared-directory explanation');
  await fill('#nw-name','需求 D · 中文键盘创建');
  const beforeFailure=fs.readFileSync(wsFile,'utf8');fs.chmodSync(config,0o500);expectedHttpErrors=true;await key('Enter');
  await until(`document.querySelector('.dialog .error-text')?.textContent.includes('permission denied')`,'real create error');
  ok(fs.readFileSync(wsFile,'utf8')===beforeFailure&&await ev(`document.querySelector('#nw-name').value==='需求 D · 中文键盘创建'`),'failed GUI create shows the real save error, retains the draft and preserves all existing data');
  await snapshot('workspace-create-rejected');fs.chmodSync(config,0o700);expectedHttpErrors=false;
  await key('Enter');await until('!document.querySelector(".dialog")','created');
  const created=await ev('__loom.app.wsId');
  ok(mutations.some(m=>m.path==='/api/workspaces'&&Object.keys(m.body).sort().join(',')==='name,projectId')&&created!==wsId,'GUI POST Workspace sends only name/projectId with an independent wsID');
  await pMenu(project.project.id,'项目目录');
  ok(await ev(`document.querySelector('.dialog').textContent.includes('默认目录')&&!!document.querySelector('.dialog button[aria-label^="解除登记"]')`),'Project directory manager exposes registered/default directories and an unregistration action');
  const picked=`${runtime}/outside HOME, shared `;fs.mkdirSync(picked);fs.mkdirSync(picked+'/nested git');git(picked+'/nested git','init','-q');
  await click(byText('.dialog button','添加目录'));
  await until(q('input[aria-label="路径"]'),'directory picker');await fill('input[aria-label="路径"]',picked);await key('Enter');
  await until(`document.querySelector('.browse-path')?.textContent.includes('outside HOME')`,'outside path');
  await click(byText('.dialog footer .btn','选择此文件夹'));
  await until(`document.querySelector(${JSON.stringify('.project-directory[data-root='+JSON.stringify(picked)+']')})`,'shared root row');
  ok(await ev(`__loom.app.workspaces.filter(w=>w.projectId===${JSON.stringify(project.project.id)}).every(w=>w.roots.length===2&&w.roots[1].path===${JSON.stringify(picked)})&&__loom.app.workspaces.find(w=>w.id===${JSON.stringify(unrelated.workspace.id)}).roots.length===1`),'Project append updates every demand Workspace view; unrelated Project stays unchanged');
  // 只解除登记：先看清影响，活跃写入者拒绝；取消和失败都不改登记。
  const removable=`${runtime}/removable`;fs.mkdirSync(removable);fs.writeFileSync(`${removable}/keep.txt`,'keep\n');
  await api('POST',`/api/projects/${project.project.id}/roots`,{path:removable});
  await api('PUT',`/api/projects/${project.project.id}`,{path:removable});
  await api('PUT',`/api/workspaces/${wsId}`,{focus:[removable,picked]});
  await ev(`(async()=>{await (await import('/js/state.js')).refreshProjectViews();})()`);
  await key('Escape');await pMenu(project.project.id,'项目目录');
  const removeRootButton=root=>q(`.project-directory[data-root=${JSON.stringify(root)}] button[aria-label=${JSON.stringify('解除登记 '+root)}]`);
  const removeDialog=root=>byText('.dialog',`解除登记「${root}」？`);
  const removeWrites=()=>mutations.filter(m=>m.path===`/api/projects/${project.project.id}/roots/remove`);
  let beforeRemoveWrites=removeWrites().length;
  await click(removeRootButton(folder));await until(removeDialog(folder),'active writer removal plan');
  ok(await ev(`${removeDialog(folder)}.textContent.includes('活跃写入者')&&${removeDialog(folder)}.textContent.includes('不能解除登记')&&!${removeDialog(folder)}.querySelector('.btn.danger')`),'active terminals make unregistration read-only and name the writers');
  await key('Escape');await until(`!${removeDialog(folder)}`,'active writer plan closed');
  ok(removeWrites().length===beforeRemoveWrites&&await ev(`document.activeElement===${removeRootButton(folder)}`),'closing an active plan sends no write and restores row focus');

  await click(removeRootButton(removable));await until(removeDialog(removable),'removal impact plan');
  ok(await ev(`${removeDialog(removable)}.textContent.includes(${JSON.stringify(`默认目录将从 ${removable} 改为 ${folder}`)})&&${removeDialog(removable)}.textContent.includes('关注目录')&&${removeDialog(removable)}.textContent.includes(${JSON.stringify('root:'+removable)})&&${removeDialog(removable)}.textContent.includes('物理目录、文件和 Git 不会删除或修改')`),'confirmation names default/focus/context changes and preserves files, Git and history');
  beforeRemoveWrites=removeWrites().length;await key('Escape');await until(`!${removeDialog(removable)}`,'cancelled removal');
  ok(removeWrites().length===beforeRemoveWrites&&await ev(`document.activeElement===${removeRootButton(removable)}`),'Escape cancels without a write and restores the initiating button');

  await click(removeRootButton(removable));await until(removeDialog(removable),'removal before save failure');
  fs.chmodSync(config,0o500);expectedHttpErrors=true;
  await click(`${removeDialog(removable)}.querySelector('footer .btn.danger')`);
  await until(`${removeDialog(removable)}.querySelector('.error-text')?.textContent.includes('permission denied')`,'real unregistration save error');
  ok(await ev(`document.activeElement===${removeDialog(removable)}.querySelector('footer .btn.danger')&&__loom.app.projects.find(p=>p.id===${JSON.stringify(project.project.id)}).roots.length===3`),'save failure keeps the dialog, focused action and registration unchanged');
  fs.chmodSync(config,0o700);expectedHttpErrors=false;await key('Escape');await until(`!${removeDialog(removable)}`,'failed removal closed');

  await click(removeRootButton(removable));await until(removeDialog(removable),'fresh removal confirmation');
  ok(await ev(`document.activeElement===${removeDialog(removable)}.querySelector('footer .btn:not(.danger)')`),'danger confirmation starts keyboard focus on Cancel');
  await key('Tab');
  ok(await ev(`document.activeElement===${removeDialog(removable)}.querySelector('footer .btn.danger')`),'Tab reaches the unregistration action');
  await key('Enter');await until(`!${removeDialog(removable)}&&__loom.app.projects.find(p=>p.id===${JSON.stringify(project.project.id)}).roots.length===2`,'keyboard unregistration committed');
  ok(await ev(`__loom.app.projects.find(p=>p.id===${JSON.stringify(project.project.id)}).path===${JSON.stringify(folder)}&&__loom.app.workspaces.find(w=>w.id===${JSON.stringify(wsId)}).focus.length===1&&__loom.app.workspaces.find(w=>w.id===${JSON.stringify(wsId)}).focus[0]===${JSON.stringify(picked)}&&document.activeElement===${removeRootButton(picked)}`),'confirmed removal updates default/focus atomically and moves focus to the next row');
  ok(fs.readFileSync(`${removable}/keep.txt`,'utf8')==='keep\n'&&removeWrites().length===beforeRemoveWrites+2&&typeof removeWrites().at(-1).body.plan==='string','failed and confirmed requests are distinct; physical directory remains after unregistration');
  const beforeCtx=await ev('__loom.app.ui.ctx');
  await click(q(`.project-directory[data-root=${JSON.stringify(picked)}] button`));
  await until(`__loom.app.ws.path===${JSON.stringify(picked)}`,'default changed');await key('Escape');
  ok(await ev('__loom.app.ui.ctx')===beforeCtx,'changing default leaves the current context untouched');
  const t=await api('POST','/api/terminals',{ws:wsId,command:['/bin/bash','--noprofile','--norc','-i']});allPids.add(t.pid);
  ok(t.cwd===picked,'bare new session cwd uses Project.path');
  await click(q(`.project-row[data-id="project:${project.project.id}"] .project-add`));
  await until(q('#nw-name'),'new default Workspace composer');await fill('#nw-name','新默认目录需求');await key('Enter');
  // The workspace switch renders the default context and its empty state on
  // the same task, but the terminal-list response that follows can re-render
  // the pane. Wait for the observable end state instead of sampling two
  // separate instants (a fresh Workspace must open the Project default with
  // no focus selection).
  await until(`!document.querySelector('.dialog')&&__loom.app.ws.name==='新默认目录需求'&&__loom.app.ws.focus.length===0&&__loom.app.ui.ctx===${JSON.stringify('root:'+picked)}&&!!document.querySelector('#center .ctx-empty .btn')`,'fresh Workspace default directory');
  ok(await ev(`__loom.app.ws.focus.length===0 && __loom.app.ui.ctx===${JSON.stringify('root:'+picked)} && !!document.querySelector('#center .ctx-empty .btn')`),'a fresh Workspace opens the Project default directory without any focus selection');
  const agentInfo=await ev(`__loom.term.newAgent('Fixture Background')`);
  allPids.add(agentInfo.pid);
  await until(`[...__loom.app.terms.values()].some(t=>t.agent&&t.cwd===${JSON.stringify(picked)})`,'new Agent in an unfocused Workspace');
  ok(agentInfo.cwd===picked && agentInfo.agent && agentInfo.context===('root:'+picked),'new Agent is usable in the Project shared directory with cwd=Project.path');
  await ev(`(async()=>{__loom.sidebar.openFocusPicker(__loom.app.ws);})()`);
  const focusRowSel=`.focus-row[data-root=${JSON.stringify(picked)}]`;
  await until(q(focusRowSel),'focus picker lists the shared Project directory');
  await click(q(focusRowSel+' input'));
  await click(byText('.dialog footer .btn','保存关注'));
  await until(`!document.querySelector('.dialog')&&__loom.app.ws.focus.length===1`,'focus selected');
  ok(await ev(`__loom.app.ui.ctx===${JSON.stringify('root:'+picked)}&&__loom.app.ws.focus[0]===${JSON.stringify(picked)}`),'explicit focus on the Project default keeps the current directory and Agent');
  await ev(`__loom.switchWorkspace(${JSON.stringify(created)})`);
  for(const old of terms){const now=await api('GET','/api/terminals/'+old.id);ok(now.cwd===old.cwd&&now.context===old.context&&now.pid===old.pid,'default change retains existing PTY cwd/context/PID '+old.id);}
  await api('GET',`/api/stat?ws=${unrelated.workspace.id}&path=${encodeURIComponent(picked)}`,undefined,403);
  const refused=await api('POST','/api/workspaces',{projectId:project.project.id,name:'forbidden',roots:[checkout],worktree:{branch:'must-not-exist'}},400);
  ok(/不支持的字段/.test(refused.error)&&git(checkout,'branch','--list','must-not-exist')==='','Workspace create rejects directory overrides (400 naming the field) and never creates a Git branch or worktree');
  await pMenu(project.project.id,'编辑项目');await fill('#ep-name','示例项目 · 统一目录');await key('Enter');
  await until(`!document.querySelector('.dialog') && __loom.app.projects.find(p=>p.id===${JSON.stringify(project.project.id)})?.name==='示例项目 · 统一目录'`,'project renamed');
  ok(await ev(`__loom.app.ws.name==='需求 D · 中文键盘创建'&&__loom.app.projects.find(p=>p.id===${JSON.stringify(project.project.id)}).name==='示例项目 · 统一目录'`),'Project rename is independent from demand Workspace names');
  await api('DELETE',`/api/workspaces/${unrelated.workspace.id}`);
  await ev(`(async()=>{await (await import('/js/state.js')).refreshProjectViews();})()`);
  ok(await ev(`${projectRow(unrelated.project.id)}.nextElementSibling.classList.contains('project-empty')`),'an empty Project stays visible with its explicit add Workspace action');
  await click(`${projectRow(unrelated.project.id)}.nextElementSibling.querySelector('button')`);await until(q('#nw-name'),'empty project composer');await fill('#nw-name','空项目的新需求');await key('Enter');await until('!document.querySelector(".dialog")','empty project restored');
  ok(await ev(`__loom.app.ws.projectId===${JSON.stringify(unrelated.project.id)}&&__loom.app.ws.path===${JSON.stringify(other)}`),'empty Project creates another name-only Workspace with its own directories');
  // FT15-01: 删除工作区 names the running terminal; one started while the
  // dialog is open makes the server refuse the confirmed plan and the page
  // asks again; both end, land in 最近关闭, and 恢复 brings the workspace back.
  await wsMenu(twin.id,'删除工作区');
  await until(`${byText('.dialog','还有 1 个终端在运行')}&&${byText('.dialog button','结束 1 个终端并删除')}`,'delete dialog lists the running terminal');
  await snapshot('workspace-delete-dialog');
  const late=await api('POST','/api/terminals',{ws:twin.id,cwd:picked,context:'root:'+picked,command:['/bin/bash','--noprofile','--norc','-i']});allPids.add(late.pid);
  expectedHttpErrors=true;
  await click(byText('.dialog button','结束 1 个终端并删除'));
  await until(byText('.dialog button','结束 2 个终端并删除'),'changed plan asks again');
  ok(!!(await api('GET','/api/terminals/'+terms[2].id)).alive,'a plan that changed after the confirmation ends nothing');
  await click(byText('.dialog button','结束 2 个终端并删除'));
  await until(`!document.querySelector('.dialog')&&!__loom.app.workspaces.some(w=>w.id===${JSON.stringify(twin.id)})`,'workspace deleted');
  expectedHttpErrors=false;
  const gone=async id=>{const r=await fetch(`${base}/api/terminals/${id}`,{headers:{Authorization:`Bearer ${token}`}});return r.status===404||!(await r.json()).alive;};
  ok(await gone(terms[2].id)&&await gone(late.id)&&(await ev(`(()=>{const l=JSON.parse(localStorage.getItem('loom.closed.'+__loom.activeHostID()+'.${twin.id}'));return l.length===2&&!!l[0].batch&&l[0].batch===l[1].batch&&l.every(r=>r.why==='workspace');})()`)),'confirmed delete ends both terminals and records them in 最近关闭 as one 删除工作区 batch');
  // BG175-01: an unreadable backup is listed with why and where, not restorable.
  write(`${env.XDG_STATE_HOME}/loom/deleted-workspaces/20000101T000000.000000000Z-broken/workspace.json`,'{not json');
  await ev(`__loom.sidebar.openDeletedWorkspaces()`);
  await until(byText('.dialog .session-row','无法读取的备份'),'unreadable backup listed');
  ok(await ev(`${byText('.dialog .session-row','无法读取的备份')}.textContent.includes('deleted-workspaces/20000101T000000.000000000Z-broken')`),'an unreadable backup is listed with its path, not offered for restore');
  // A backup gone between listing and the click: the failure shows loomd's summary through toastError.
  const backups=`${env.XDG_STATE_HOME}/loom/deleted-workspaces`;
  const twinBackup=fs.readdirSync(backups).find(n=>n.endsWith('-'+twin.id));
  fs.renameSync(`${backups}/${twinBackup}`,`${backups}/.away`);
  expectedHttpErrors=true;
  await click(await wait(()=>ev(`!!${byText('.dialog .session-row','需求 B · 独立会话')}`),'deleted workspace listed').then(()=>byText('.dialog .session-row','需求 B · 独立会话')));
  await until(byText('.toast .err-view .err-summary','恢复失败：备份不存在'),'restore failure toast');
  expectedHttpErrors=false;
  fs.renameSync(`${backups}/.away`,`${backups}/${twinBackup}`);
  await ev(`__loom.sidebar.openDeletedWorkspaces()`);
  await click(await wait(()=>ev(`!!${byText('.dialog .session-row','需求 B · 独立会话')}`),'deleted workspace listed').then(()=>byText('.dialog .session-row','需求 B · 独立会话')));
  await until(`__loom.app.workspaces.some(w=>w.id===${JSON.stringify(twin.id)})&&!document.querySelector('.dialog')`,'workspace restored');
  ok((await api('GET','/api/workspaces')).some(w=>w.id===twin.id),'恢复已删除的工作区 brings the workspace back under its own id');
  const repoProject=await api('POST','/api/projects',{name:'检查点项目',path:checkout});
  const rws=repoProject.workspace.id;
  const cp=(await api('POST',`/api/checkpoints?ws=${rws}`,{trigger:'manual'})).checkpoint;
  await api('POST',`/api/browser/demos?ws=${rws}`,{id:'d1234abcd',name:'结算',markdown:'m',demo:{version:1,url:'https://a.test/',steps:[{action:'click',target:{role:'button',name:'登录',framePath:[]}}]}});
  const delPlan=await api('GET',`/api/workspaces/${rws}/delete-plan`);
  const refs=()=>git(checkout,'for-each-ref','--format=%(refname)','refs/argo/');
  ok(delPlan.data.checkpoints.count===1&&delPlan.data.checkpoints.bytes>=0&&delPlan.data.downloads.count===0&&delPlan.data.demos.count===1,'the real daemon plans the checkpoint, download and demo owners');
  const del=await api('DELETE',`/api/workspaces/${rws}?plan=${delPlan.token}`);
  ok(refs()===`refs/argo/deleted/${del.backup}/${cp.id}`,'deleting moves the checkpoint ref into the backup namespace');
  await api('POST',`/api/workspaces/deleted/${del.backup}/restore`);
  ok(refs()===`refs/argo/checkpoints/${rws}/${cp.id}`&&(await api('GET',`/api/checkpoints?ws=${rws}`)).length===1,'restoring puts the checkpoint ref and record back');
  ok((await api('GET',`/api/browser/demos?ws=${rws}`)).demos.map(d=>d.name).join()==='结算','restoring puts the browser demo library back');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsId)})`);
  // The sidebar no longer renames on a name double-click; use the two-step menu.
  await wsMenu(wsId,'重命名工作区');
  await until(q('.ws-rename'),'inline rename');
  await page.send('Input.imeSetComposition',{text:'zhongwen',selectionStart:8,selectionEnd:8});
  await ev(`window.imeInput=document.querySelector('.ws-rename');window.renamePuts=0;`);
  const beforePuts=mutations.filter(m=>m.method==='PUT'&&m.path===`/api/workspaces/${wsId}`).length;
  await ev(`(async()=>{(await import('/js/util.js')).bus.emit('agents');})()`);
  ok(await ev('document.querySelector(".ws-rename")===imeInput&&document.activeElement===imeInput&&imeInput.value.includes("zhongwen")'),'real IME composition keeps its exact input node and focus through passive agents refresh');
  await page.send('Input.insertText',{text:'中文需求 A'});await key('Enter');
  await until(`__loom.app.ws.name.includes('中文需求 A')&&!document.querySelector('.ws-rename')`,'IME saved');
  ok(mutations.filter(m=>m.method==='PUT'&&m.path===`/api/workspaces/${wsId}`).length===beforePuts+1,'IME completion submits exactly one full name');
  await wsMenu(wsId,'重命名工作区');await until(q('.ws-rename'),'menu rename');await fill('.ws-rename','取消草稿');await key('Escape');
  ok(await ev('__loom.app.ws.name.includes("中文需求 A")'),'menu inline rename Escape preserves the saved name');
  await snapshot('project-demand-workspaces-narrow');
  const persisted=fs.readFileSync(wsFile,'utf8');const saved=JSON.parse(persisted);
  // Notes/links and user-owned status require v4 so older writers cannot
  // discard them (docs/api.md, Workspace storage / statefile downgrade guard).
  ok(saved.version===5&&saved.workspaces.every(w=>!('roots'in w)&&!('container'in w)&&!('path'in w)),'schema 5 preserves Project directory membership plus user-owned groups and pins');
  await reload();
  ok(await ev(`__loom.app.ws.path===${JSON.stringify(picked)}&&__loom.app.ui.ctx===${JSON.stringify('root:'+folder)}`),'reload retains the shared default and saved current context');
  expectedHttpErrors=true;page.close();page=null;await stop(serve);
  await startDaemon('argo-restart', 2);
  ok(fs.readFileSync(wsFile,'utf8')===persisted&&(await api('GET','/api/workspaces')).find(w=>w.id===wsId).path===picked,'real daemon restart preserves canonical schema bytes and derived Workspace default');
  assert.deepEqual(errors,[]);
  fs.writeFileSync(`${out}/assertions.json`,JSON.stringify({checks,errors,count:checks.length},null,2));
  console.log(`PASS ${checks.length} shared Project / demand Workspace assertions; Chromium errors 0`);

} catch (e) {
  console.error(e.stack);
  if (page) { try {await snapshot('failure'); fs.writeFileSync(`${out}/failure-dom.txt`,await ev('document.body.innerText'));} catch {} }
  fs.writeFileSync(`${out}/assertions.json`,JSON.stringify({checks,errors,failure:String(e),count:checks.length},null,2));
  process.exitCode=1;
} finally {
  try { fs.chmodSync(config,0o700); } catch {}
  if (page) page.close();
  if (chrome) await chrome.close();
  try {const list=(await pty({op:'list'})).terminals; for (const t of list) {allPids.add(t.pid); await pty({op:'kill',id:t.id});}} catch {}
  await sleep(3300);
  for (const child of children.reverse()) {try {await stop(child);} catch {try {process.kill(-child.pid,'SIGKILL');} catch {}}}
  await sleep(350);
  // Every recorded process belongs to this harness; close any delayed PTY child.
  for (const pid of allPids) { try { process.kill(pid,'SIGTERM'); } catch {} }
  await sleep(400);
  const alive=[];
  for (const pid of allPids) {try {process.kill(pid,0); const stat=fs.readFileSync(`/proc/${pid}/stat`,'utf8'); if (!stat.includes(') Z ')) alive.push(pid);} catch {}}
  fs.rmSync(runtime,{recursive:true,force:true});
  const cleanup={runtimePath:runtime,runtimeRemoved:!fs.existsSync(runtime),checkedPids:[...allPids],remainingPids:alive,profilesRemoved:!chrome||!fs.existsSync(chrome.profile)};
  fs.writeFileSync(`${out}/cleanup.json`,JSON.stringify(cleanup,null,2));
  console.log('CLEANUP '+JSON.stringify(cleanup));
  if (alive.length) process.exitCode=1;
}

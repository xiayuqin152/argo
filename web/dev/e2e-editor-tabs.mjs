// Real loomd + Chromium + native VS Code with a private recording PTY fixture.
// No real Agent CLI, model, credentials, or user service is invoked.
//   LOOM_CHROME=/absolute/chrome [LOOM_VSCODE_LANGPACK=/absolute/read-only-language-pack] \
//     node web/dev/e2e-editor-tabs.mjs [--loomd <path>] [--cold-open-only]
import assert from 'node:assert/strict';
import { createProjectFixture } from './project-fixture.mjs';
import fs from 'node:fs/promises';
import path from 'node:path';
import net from 'node:net';
import { spawn, execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { runMarker, trackTestEnv, loomdBinary } from './e2e-args.mjs';
import { writeLangpackFixture } from './vscode-langpack-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const binary = loomdBinary(argv);
const coldOpenOnly = argv.includes('--cold-open-only');
const scratch = process.env.LOOM_CONTEXT_SCRATCH || '/tmp/argo-agent-code-context-20261101';
await fs.mkdir(scratch, { recursive: true });
const base = await fs.mkdtemp('/tmp/u083-ed-');
const env = { ...runMarker(), PATH: safePath(), SHELL: '/bin/bash', LANG: 'C.UTF-8' };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime', XDG_CONFIG_DIRS: 'config-dirs', XDG_DATA_DIRS: 'data-dirs', GOCACHE: 'gocache', GOTMPDIR: 'gotmp', TMPDIR: 'tmp' })) {
  env[key] = path.join(base, dir); await fs.mkdir(env[key], { mode: 0o700 });
}
trackTestEnv(env);
const bin = path.join(base, 'bin'); await fs.mkdir(bin);
for (const name of ['claude', 'codex', 'gemcc', 'dscc', 'altcc', 'context-fixture']) await fs.writeFile(path.join(bin, name), '#!/bin/sh\nexit 127\n', { mode: 0o700 });
env.PATH = bin + ':' + env.PATH;
const state = path.join(env.XDG_STATE_HOME, 'loom'), config = path.join(env.XDG_CONFIG_HOME, 'loom');
await fs.mkdir(path.join(state, 'vscode'), { recursive: true }); await fs.mkdir(config);
await fs.writeFile(path.join(config, 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: [{ name: 'Context fixture', engine: 'claude', command: 'context-fixture' }] }));

const inputs = [], terms = new Map(), clients = new Set(), subscribers = new Set(), attachedPeers = new Map(), logs = [], nativeEvents = [], results = [], actionShots = {}, errors = [];
let nextTerm = 0, daemon, chrome, page, ptyFixture, api;
const pause = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(label, fn, timeout = 15000) {
  const end = Date.now() + timeout;
  while (Date.now() < end) { const r = await fn(); if (r) return r; await pause(40); }
  throw new Error('Timed out: ' + label);
}
function frame(kind, payload) {
  const body = kind === 'J' ? Buffer.from(JSON.stringify(payload)) : Buffer.from(payload), head = Buffer.alloc(5);
  head[0] = kind.charCodeAt(0); head.writeUInt32BE(body.length, 1); return Buffer.concat([head, body]);
}
function fixturePTY(socket) {
  clients.add(socket); socket.on('close', () => { clients.delete(socket); subscribers.delete(socket); attachedPeers.delete(socket); });
  // loomd may drop a connection while a reply is on its way (a request it
  // gave up on, its own shutdown): an EPIPE then is its business, and an
  // unhandled one would kill this script before its cleanup (int44).
  socket.on('error', (e) => logs.push(`fixture ptyd socket: ${e.code || e.message}\n`));
  let buffer = Buffer.alloc(0), attached;
  const reply = (v) => socket.write(frame('J', v));
  socket.on('data', (chunk) => {
    buffer = Buffer.concat([buffer, chunk]);
    while (buffer.length >= 5 && buffer.length >= 5 + buffer.readUInt32BE(1)) {
      const kind = String.fromCharCode(buffer[0]), size = buffer.readUInt32BE(1), body = buffer.subarray(5, 5 + size); buffer = buffer.subarray(5 + size);
      if (attached) {
        if (kind === 'D') inputs.push({ id: attached, text: body.toString(), source: 'terminal' });
        else if (kind === 'J') {
          const message = JSON.parse(body), term = terms.get(attached);
          if (message.type === 'resize' && term) { term.cols = message.cols; term.rows = message.rows; }
        }
        continue;
      }
      const req = JSON.parse(body);
      if (req.op === 'hello') { reply({ ok: true, version: 1, pid: process.pid }); continue; }
      if (req.op === 'subscribe') { subscribers.add(socket); reply({ ok: true }); continue; }
      if (req.op === 'list') { reply({ ok: true, terminals: [...terms.values()] }); continue; }
      if (req.op === 'create') {
        const s = req.spec, info = { id: 'context-fixture-' + ++nextTerm, ws: s.ws, cwd: s.cwd, cwdNow: s.cwd, context: s.context,
          command: s.command || ['/bin/bash'], title: s.title || 'Shell fixture', agent: s.agent, cols: s.cols || 100, rows: s.rows || 30, alive: true, pid: 0, created: new Date().toISOString() };
        terms.set(info.id, info); reply({ ok: true, terminal: info });
        for (const sub of subscribers) sub.write(frame('J', { type: 'created', id: info.id }));
        continue;
      }
      const term = terms.get(req.id);
      if (!term) { reply({ ok: false, error: 'fixture terminal not found' }); continue; }
      if (req.op === 'get') reply({ ok: true, terminal: term });
      else if (req.op === 'input') {
        const text = Buffer.from(req.data, 'base64').toString();
        inputs.push({ id: req.id, text, source: 'delivery' }); reply({ ok: true });
        // The private input fixture displays received paste text as a native
        // prompt would; product code never synthesizes terminal output.
        const visible = text.replace(/\x1b\[(?:200|201)~/g, '').replace(/\r?\n/g, '\r\n');
        for (const [peer, id] of attachedPeers) if (id === req.id) peer.write(frame('D', visible));
      }
      else if (req.op === 'attach') {
        attached = req.id; attachedPeers.set(socket, attached); reply({ ok: true, terminal: term });
        const replay = '\x1b[?2004hIsolated Agent input fixture\r\n> ';
        reply({ type: 'snapshot', cols: term.cols, rows: term.rows, modes: { '2004': true }, offset: 0, end: Buffer.byteLength(replay), sizes: [], prefix: 0, resume: false });
        socket.write(frame('D', replay));
      } else if (req.op === 'rename') { term.title = req.title; reply({ ok: true }); }
      else if (req.op === 'resize') { term.cols = req.cols; term.rows = req.rows; reply({ ok: true }); }
      else if (req.op === 'kill') { terms.delete(req.id); reply({ ok: true }); }
      else reply({ ok: true, allowed: false });
    }
  });
}

const bounded = (promise, label, timeout = 25000) => {
  let timer;
  return Promise.race([promise, new Promise((_, reject) => { timer = setTimeout(() => reject(new Error('Timed out: ' + label)), timeout); })]).finally(() => clearTimeout(timer));
};
const ev = (js) => bounded(page.evaluate(js), js);
const waitDOM = (js) => until(js, () => ev(js));
const selector = (id, child = '') => `[data-term="${id}"] ${child}`.trim();
const terminalIdentity = ({id,ws,cwd,context,command,title}) => ({id,ws,cwd,context,command,title});
const dom = (id, child) => `document.querySelector(${JSON.stringify(selector(id, child))})`;
async function click(query, clickCount = 1) {
  const point = await ev(`(() => { const e=${query}; if(!e) throw Error('missing click target'); const b=e.getBoundingClientRect(); return {x:b.x+b.width/2,y:b.y+b.height/2}; })()`);
  for (const type of ['mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, ...point, button: 'left', clickCount });
}
async function key(key, code, number, text, modifiers = 0) {
  for (const type of ['keyDown', 'keyUp']) await page.send('Input.dispatchKeyEvent', { type, key, code, windowsVirtualKeyCode: number, text: type === 'keyDown' ? text : undefined, modifiers });
}
async function screenshot(name) {
  const { data } = await page.send('Page.captureScreenshot', { format: 'png' });
  const output = path.join(base, name + '.png'); await fs.writeFile(output, Buffer.from(data, 'base64')); return path.join(scratch, name + '.png');
}
const nativeDocument = `document.querySelector('.code-frame:not([hidden]) iframe')?.contentDocument`;
const nativeHas = js => `(() => {const d=${nativeDocument};return !!d && (${js});})()`;
async function clickNative(label) {
  const point = await ev(`(() => {const f=document.querySelector('.code-frame:not([hidden]) iframe'); const d=f?.contentDocument; const e=[...d.querySelectorAll('.monaco-dialog-box button,.monaco-dialog-box .monaco-button')].find(e=>new RegExp(${JSON.stringify(label)},'i').test(e.textContent.trim())); if(!e)throw Error('native dialog button missing'); const a=f.getBoundingClientRect(),b=e.getBoundingClientRect();return {x:a.x+b.x+b.width/2,y:a.y+b.y+b.height/2};})()`);
  for(const type of ['mousePressed','mouseReleased']) await page.send('Input.dispatchMouseEvent',{type,...point,button:'left',clickCount:1});
}
async function nativeFocus() {
  const point = await ev(`(() => {const f=document.querySelector('.code-frame:not([hidden]) iframe');const e=f.contentDocument.querySelector('.monaco-editor .view-lines');if(!e)throw Error('native editor content missing');const a=f.getBoundingClientRect(),b=e.getBoundingClientRect();return {x:a.x+b.x+8,y:a.y+b.y+8};})()`);
  for(const type of ['mousePressed','mouseReleased']) await page.send('Input.dispatchMouseEvent',{type,...point,button:'left',clickCount:1});
  await waitDOM(nativeHas("!!d.querySelector('.monaco-editor.focused')"));
}
async function nativeStatus() { return api('/api/vscode/editor', 'POST', {...await ev('__loom.code.source()'),action:'status'}); }
async function closeThroughNative(id, decision) {
  await ev(`window.nativeClose=__loom.code.closeTab(${JSON.stringify(id)});true`);
  await waitDOM(nativeHas("!!d.querySelector('.monaco-dialog-box')"));
  actionShots[decision] = await screenshot('native-close-' + decision);
  await clickNative(decision === 'cancel' ? '^Cancel$|^取消$' : decision === 'save' ? '^Save$|^保存$' : 'Don.t Save|不保存');
  return ev('window.nativeClose');
}
async function pickEditorDirectory(directory) {
  await click('document.querySelector("#code .code-add")');
  // E-03: 「＋」 lists the current context first; another directory is last.
  await waitDOM(`!!document.querySelector('.menu[aria-label="打开编辑器标签"]')`);
  await click(`[...document.querySelectorAll('.menu[aria-label="打开编辑器标签"] [role=menuitem]')].find((b) => b.textContent.startsWith('其他目录'))`);
  await waitDOM('!!document.querySelector("input[aria-label=路径]")?.value');
  await ev(`(()=>{const input=document.querySelector('input[aria-label=路径]');input.value=${JSON.stringify(directory)};input.focus();})()`);
  await key('Enter','Enter',13);
  await waitDOM(`document.querySelector('.browse-path')?.textContent.includes(${JSON.stringify(path.basename(directory))})`);
  await click("[...document.querySelectorAll('.dialog footer .btn')].find(e=>e.textContent.includes('选择此文件夹'))");
  await waitDOM('!document.querySelector(".dialog")');
}

// Focused regression: directory metadata updates must not act like a new
// Workspace/source identity. Exercise real native selection, dirty snapshots,
// Project dialogs and the actual Agent delivery path in one private lifecycle.
async function projectReferenceRefresh({ ws, otherWS, a, rootA, rootB, fileB, textB }) {
  const cases = [], failed = [];
  await ev(`(async()=>{window.referenceModule=await import('/js/code-context.js');window.referenceEvents=[];nativeBus.on('workspace',()=>referenceEvents.push('workspace'));nativeBus.on('workspace-updated',()=>referenceEvents.push('workspace-updated'));})()`);
  await nativeFocus(); await key('Home','Home',36,undefined,2);
  const unsaved = '/* unsaved native B */';
  await page.send('Input.insertText', { text: unsaved });
  await until('focused native B dirty buffer', async () => (await nativeStatus()).dirty === 1);
  const snapshot = () => ev(`(() => {
    const entry=referenceModule.codeContextFor(${JSON.stringify(a.id)}), input=${dom(a.id, '.dq-input')};
    return {source:__loom.code.source(),entry:entry&&{source:entry.source,ws:entry.ws,context:entry.context,terminal:entry.terminal,run:entry.run,ref:entry.ref,mode:entry.mode},
      text:input?.value,selection:[input?.selectionStart,input?.selectionEnd],sameEntry:entry===window.refreshEntry,sameInput:input===window.refreshInput,focused:document.activeElement===input,
      sameFrame:document.querySelector('.code-frame:not([hidden]) iframe')===window.refreshFrame,sameDocument:document.querySelector('.code-frame:not([hidden]) iframe')?.contentDocument===window.refreshDocument,
      context:__loom.app.ui.ctx,tab:__loom.code.editorTab(),layout:JSON.stringify(__loom.app.ui.contexts),events:referenceEvents.slice()};
  })()`);
  for (const mode of ['selection', 'file']) for (const action of ['append', 'default']) {
    const label = `${mode}-${action}`, question = `请检查 ${label} 的中文问题草稿`;
    await api('/api/agents/'+a.agent.run+'/reset','POST');
    await nativeFocus(); await key('Home','Home',36,undefined,2); await key('ArrowDown','ArrowDown',40);
    await key('ArrowDown','ArrowDown',40,undefined,8); await key('ArrowDown','ArrowDown',40,undefined,8);
    await key('l','KeyL',76,undefined,2);
    await waitDOM(`referenceModule.codeContextFor(${JSON.stringify(a.id)})?.ref.hasSelection === true`);
    // The range dropdown is gone. Whole-file drafts come from an explicit
    // send; reuse the current source/ref so the reference stays native-bound.
    if (mode === 'file') await ev(`(async()=>{const e=referenceModule.codeContextFor(${JSON.stringify(a.id)});await referenceModule.stageCodeContext({...e.ref,hasSelection:false,text:''},true);})()`);
    await waitDOM(`referenceModule.codeContextFor(${JSON.stringify(a.id)})?.mode === ${JSON.stringify(mode)}`);
    await ev(`${dom(a.id,'.dq-input')}.value='';${dom(a.id,'.dq-input')}.focus()`);
    await page.send('Input.insertText', {text:question});
    await ev(`window.refreshEntry=referenceModule.codeContextFor(${JSON.stringify(a.id)});window.refreshInput=${dom(a.id,'.dq-input')};window.refreshFrame=document.querySelector('.code-frame:not([hidden]) iframe');window.refreshDocument=refreshFrame.contentDocument;window.referenceEvents=[]`);
    const before = await snapshot(), terminal = terminalIdentity(await api('/api/terminals/'+a.id)), inputCount = inputs.length;
    if (mode === 'selection') { assert.equal(before.entry.ref.startLine,2); assert.equal(before.entry.ref.endLine,3); }
    assert.equal(before.entry.ref.hasSelection, mode === 'selection');
    assert.equal(before.entry.ref.dirty,true); assert.equal(before.entry.mode,mode); assert.equal(before.text,question);
    await ev(`void import('/js/sidebar.js').then(m=>m.projectDirectories(__loom.app.projects.find(p=>p.id===${JSON.stringify(ws.projectId)})));true`);
    await waitDOM(`!!document.querySelector('.project-directory')`);
    if (action === 'append') {
      const directory = path.join(base, 'explicit project directory ' + mode); await fs.mkdir(directory);
      await click("[...document.querySelectorAll('.dialog .btn')].find(e=>e.textContent.includes('添加目录'))");
      await waitDOM('!!document.querySelector("input[aria-label=路径]")?.value');
      await ev(`(()=>{const input=document.querySelector('input[aria-label=路径]');input.value=${JSON.stringify(directory)};input.focus();})()`);
      await key('Enter','Enter',13);
      await waitDOM(`document.querySelector('.browse-path')?.textContent.includes(${JSON.stringify(path.basename(directory))})`);
      await click("[...document.querySelectorAll('.dialog footer .btn')].find(e=>e.textContent.includes('选择此文件夹'))");
      await waitDOM(`__loom.app.ws.roots.some(r=>r.path===${JSON.stringify(directory)}) && document.querySelectorAll('.dialog').length===1`);
    } else {
      const directory = mode === 'selection' ? rootB : rootA;
      await click(`[...document.querySelectorAll('.project-directory')].find(e=>e.dataset.root===${JSON.stringify(directory)}).querySelector('button')`);
      await waitDOM(`__loom.app.ws.path===${JSON.stringify(directory)}`);
    }
    await click("document.querySelector('.dialog footer .btn')"); await waitDOM('!document.querySelector(".dialog")');
    const after = await snapshot();
    const checks = {
      entry: after.sameEntry && JSON.stringify(after.entry)===JSON.stringify(before.entry),
      source: JSON.stringify(after.source)===JSON.stringify(before.source),
      text: after.text===question && JSON.stringify(after.selection)===JSON.stringify(before.selection),
      composer: after.sameInput && after.focused,
      native: after.sameFrame && after.sameDocument && (await nativeStatus()).dirty===1 && await fs.readFile(fileB,'utf8')===textB,
      navigation: after.context===before.context && JSON.stringify(after.tab)===JSON.stringify(before.tab) && after.layout===before.layout,
      terminal: JSON.stringify(terminalIdentity(await api('/api/terminals/'+a.id)))===JSON.stringify(terminal),
      events: after.events.includes('workspace-updated') && !after.events.includes('workspace'),
      noInput: inputs.length===inputCount,
    };
    cases.push({label,before,after,checks});
    actionShots[label]=await screenshot('pending-reference-'+label);
    const failures = Object.keys(checks).filter(k=>!checks[k]);
    if (failures.length) {
      failed.push({label,failures});
      // Baseline evidence collects all four paths without sending a question
      // after its intended attachment was invalidated.
      await ev(`${dom(a.id,'.dq-input')}.value=''`);
      await fs.writeFile(path.join(scratch,'project-reference-refresh.json'),JSON.stringify({cases,failed},null,2));
      continue;
    }
    const callsBefore = await ev('nativeLifecycle.length');
    await key('Enter','Enter',13,'\r');
    await until('pending '+label+' delivered to original Agent A',()=>inputs.length===inputCount+2);
    const upload = await ev(`nativeLifecycle.slice(${callsBefore}).find(r=>r.name==='upload')?.result[0]`);
    assert.ok(upload?.path,'dirty native buffer is captured using the existing upload path');
    const range = mode==='selection'?'#2-3':'';
    const mention = '@'+JSON.stringify(fileB)+range+'（未保存快照：@'+JSON.stringify(upload.path)+range+'）';
    assert.deepEqual(inputs[inputCount],{id:a.id,source:'delivery',text:'\x1b[200~'+question+'\n\n'+mention+'\x1b[201~'});
    assert.equal(inputs[inputCount+1].text,'\r');
    assert.equal(await fs.readFile(upload.path,'utf8'),unsaved+textB);
    await waitDOM(`${dom(a.id,'.ac-chip')} === null && ${dom(a.id,'.dq-input')}.value === ''`);
    cases.at(-1).delivery={input:inputs[inputCount],snapshotText:await fs.readFile(upload.path,'utf8')};
  }
  await fs.writeFile(path.join(scratch,'project-reference-refresh.json'),JSON.stringify({cases,failed},null,2));
  assert.deepEqual(failed,[],'Project data refresh preserves pending native references and composer input');
  await nativeFocus(); await key('l','KeyL',76,undefined,2);
  await waitDOM(`!!referenceModule.codeContextFor(${JSON.stringify(a.id)})`);
  await ev(`window.oldPending=referenceModule.codeContextFor(${JSON.stringify(a.id)});window.oldSource=__loom.code.source()`);
  const invalidated = () => ev(`(async()=>{const m=await import('/js/vscode.js');let error;try{await referenceModule.prepareCodeContext(${JSON.stringify(a.id)},oldPending);}catch(e){error=e.message;}return {sourceCurrent:m.sourceCurrent(oldSource),entry:referenceModule.codeContextFor(${JSON.stringify(a.id)}),error};})()`);
  await ev(`__loom.switchWorkspace(${JSON.stringify(otherWS.id)})`);
  const switched = await invalidated();
  assert.equal(switched.sourceCurrent,false); assert.equal(switched.entry,null); assert.match(switched.error,/已变化/);
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until('original source window restored',()=>ev('__loom.code.source()?.window===oldSource.window'));
  await nativeFocus(); await key('l','KeyL',76,undefined,2);
  await waitDOM(`!!referenceModule.codeContextFor(${JSON.stringify(a.id)})`);
  await ev(`window.oldPending=referenceModule.codeContextFor(${JSON.stringify(a.id)});window.oldSource=__loom.code.source()`);
  assert.equal(await closeThroughNative(await ev('__loom.code.editorTab().id'),'discard'),true);
  const closed = await invalidated();
  assert.equal(closed.sourceCurrent,false); assert.equal(closed.entry,null); assert.match(closed.error,/已变化/);
  await fs.writeFile(path.join(scratch,'identity-invalidation.json'),JSON.stringify({switched,closed},null,2));
  await fs.writeFile(path.join(scratch,'native-lifecycle.json'),JSON.stringify(await ev('nativeLifecycle'),null,2));
  results.push('selection/whole-file pending references and typed questions survive Project append/default edits with the exact source/target, dirty window, composer focus, PTY, context, tab and layout; all four deliver compact dirty snapshots to Agent A; real Workspace switch/source close still invalidate the original identities');
}
try {
  const tarball = process.env.LOOM_VSCODE_TARBALL || '/tmp/orca-openvscode-server-v1.109.5-linux-x64.tar.gz';
  // Read an existing SDK archive into a disposable fixture; no install command,
  // download or shared SDK mutation is part of this native regression.
  const sdk = path.join(env.XDG_DATA_HOME,'loom/vscode'); await fs.mkdir(sdk,{recursive:true});
  execFileSync('/usr/bin/tar',['--no-same-owner','-xzf',tarball,'-C',sdk],{env,stdio:'pipe',timeout:60000});
  // A real unpacked pack when given; otherwise the private minimal fixture.
  const langpack = process.env.LOOM_VSCODE_LANGPACK || writeLangpackFixture(path.join(base, 'langpack-fixture'));
  assert.ok(path.isAbsolute(langpack),'LOOM_VSCODE_LANGPACK must be an absolute language pack directory');
  const manifest = JSON.parse(await fs.readFile(path.join(langpack,'package.json'),'utf8'));
  await fs.cp(langpack,path.join(env.XDG_DATA_HOME,'loom/vscode-data/extensions',`${manifest.publisher}.${manifest.name}-${manifest.version}`.toLowerCase()),{recursive:true});
  await fs.writeFile(path.join(scratch,'environment.json'),JSON.stringify({base,env,uid:process.getuid(),sdkArchive:tarball,langpack},null,2));
  const machine=path.join(env.XDG_DATA_HOME,'loom/vscode-data/user/Machine');await fs.mkdir(machine,{recursive:true});
  await fs.writeFile(path.join(machine,'settings.json'),JSON.stringify({'files.autoSave':'off','workbench.startupEditor':'none','editor.minimap.enabled':false,'workbench.editor.enablePreview':false}));
  const legacyDirectory=path.join(env.HOME,'legacy directory'),legacyRoot=legacyDirectory+'/./',legacyFile=path.join(legacyDirectory,'legacy.js');
  await fs.mkdir(legacyDirectory);await fs.writeFile(legacyFile,'const legacy = 1;\n');
  await fs.writeFile(path.join(config,'workspaces.json'),JSON.stringify({version:3,projects:[{id:'literal-project',name:'显式路径身份项目',path:legacyRoot,roots:[{path:legacyRoot,name:'Saved literal root',repo:'',kind:'folder'}]}],workspaces:[{id:'legacy-native',projectId:'literal-project',name:'路径身份需求',updated:new Date().toISOString()}]}));
  ptyFixture=net.createServer(fixturePTY);await new Promise(r=>ptyFixture.listen(path.join(state,'ptyd-v1.sock'),r));
  const port=await freePort(),url=`http://127.0.0.1:${port}`;
  daemon=spawn(binary,['serve','--port',String(port)],{env,detached:true,stdio:['ignore','pipe','pipe']});
  for(const stream of [daemon.stdout,daemon.stderr])stream.on('data',b=>logs.push(b.toString()));
  const token=await until('private token',async()=>{try{return(await fs.readFile(path.join(state,'token'),'utf8')).trim();}catch{return false;}});
  api=async(p,method='GET',body,expected=200)=>{const r=await fetch(url+p,{method,headers:{Authorization:`Bearer ${token}`,'Content-Type':'application/json'},body:body===undefined?undefined:JSON.stringify(body)});const data=await r.json();assert.equal(r.status,expected,`${p}: ${r.status} ${JSON.stringify(data)}`);return data;};
  await until('private argo health',async()=>{try{return await api('/api/health');}catch{return false;}});
  const rootA=path.join(env.HOME,'directory-a'),rootB=path.join(base,'outside HOME, B ');await fs.mkdir(rootA);await fs.mkdir(rootB);
  const nested=path.join(rootB,'nested checkout');await fs.mkdir(nested);execFileSync('/usr/bin/git',['init','-q'],{cwd:nested,env});
  const fileA=path.join(rootA,'first.js'),fileB=path.join(rootB,'选中 code.js');
  const textA='const a = 1;\nconst aTail = 2;\n',textB='const first = 1;\nconst selected = "native B";\nconst last = 3;\n';
  await fs.writeFile(fileA,textA);await fs.writeFile(fileB,textB);
  const ws=await createProjectFixture((p,b,m)=>api(p,m,b),'需求 A · 编辑器与会话隔离',[rootA]);
  await api('/api/projects/'+ws.projectId,'PUT',{name:'示例开发项目'});
  const otherWS=await api('/api/workspaces','POST',{projectId:ws.projectId,name:'需求 B · 独立草稿'});
  const thirdRoot=path.join(base,'third-project');await fs.mkdir(thirdRoot);
  const third=await api('/api/projects','POST',{name:'另一个项目',path:thirdRoot});
  const a=await api('/api/agents','POST',{ws:ws.id,cwd:rootA,context:'root:'+rootA,profile:'Context fixture'});
  await api('/api/agents/'+a.agent.run+'/reset','POST');
  chrome=await launchChrome(['--headless=new','--window-size=1440,920'],env);page=await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown',p=>errors.push(p.exceptionDetails));
  page.on('Network.webSocketFrameReceived',p=>{let m;try{m=JSON.parse(p.response.payloadData);}catch{return;}if(['windows','code_context','selection'].includes(m.type)){nativeEvents.push(m);if(nativeEvents.length>30)nativeEvents.shift();}});
  await page.send('Runtime.enable');await page.send('Page.enable');await page.send('Network.enable');
  if (coldOpenOnly) await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(${function () {
    const timing = window.__coldOpen = { started: null, resolved: null, emitted: null, sent: [] };
    const originalFetch = window.fetch;
    window.fetch = async function (...args) {
      const first = String(args[0]).includes('/api/vscode/url?') && timing.started === null;
      if (first) timing.started = performance.now();
      const response = await originalFetch.apply(this, args);
      if (first && response.ok) {
        await new Promise(resolve => setTimeout(resolve, 35000));
        timing.resolved = performance.now();
      }
      return response;
    };
    const originalSend = WebSocket.prototype.send;
    WebSocket.prototype.send = function (data) {
      if (typeof data === 'string') {
        let message; try { message = JSON.parse(data); } catch {}
        if (message?.type === 'open') timing.sent.push({ at: performance.now(), ...message });
      }
      return originalSend.call(this, data);
    };
  }.toString()})();` });
  await page.send('Page.navigate',{url:url+'/?t='+token});
  await waitDOM('document.documentElement?.dataset.ready === "1"');
  // BG69-02: a page saved before editor keys has only its page key. Drop the
  // editor key and reload without the link: the first editor below must still
  // open (the page asks loomd for the key) instead of answering 401.
  await ev(`localStorage.removeItem('loom.editorKey')`);
  const reloaded = new Promise((resolve) => { const off = page.on('Page.loadEventFired', () => { off(); resolve(); }); });
  await page.send('Page.reload');
  await reloaded;
  await waitDOM('document.documentElement?.dataset.ready === "1" && !localStorage.getItem("loom.editorKey")');
  await ev(`(async()=>{window.nativeBus=(await import('/js/util.js')).bus;await __loom.switchWorkspace(${JSON.stringify(ws.id)});__loom.term.focusTerminal(${JSON.stringify(a.id)});if(window.__coldOpen)__coldOpen.emitted=performance.now();nativeBus.emit('open-path',{ctx:${JSON.stringify('root:'+rootA)},path:${JSON.stringify(fileA)},line:1,column:1});})()`);
  await until('native A workbench online',()=>ev(nativeHas("!!d.querySelector('.monaco-workbench .part.editor')")+' && !!__loom.code.source()?.window'),60000);
  await waitDOM(nativeHas("d.querySelector('.tab.active .label-name')?.textContent === 'first.js'"));
  assert.match(await ev(`localStorage.getItem('loom.editorKey')`), /^[0-9a-f]{64}$/, 'the editor key was fetched again (BG69-02)');
  if (coldOpenOnly) {
    const timing = await ev('window.__coldOpen'), source = await ev('__loom.code.source()');
    assert.ok(timing.resolved - timing.started >= 35000);
    assert.equal(timing.sent.length, 1);
    assert.ok(timing.sent[0].at - timing.emitted >= 35000);
    assert.equal(timing.sent[0].window, source.window);
    assert.equal(timing.sent[0].context, 'root:' + rootA);
    assert.equal(timing.sent[0].path, fileA);
    assert.deepEqual(timing.sent[0].folders, [rootA]);
    assert.equal(await fs.readFile(fileA, 'utf8'), textA);
    assert.deepEqual(inputs, []);
    assert.deepEqual(errors, []);
    actionShots.cold = await screenshot('native-cold-first-open-35s');
    results.push('first open survives 35 seconds of native URL latency and reaches its exact window once, without PTY input or source writes');
  } else {
  const tabA=await ev('__loom.code.editorTab()');
  const buttonA=`document.querySelector(${JSON.stringify(`[data-editor-tab="${tabA.id}"]`)})`;
  await click(buttonA,2);await waitDOM('!!document.querySelector(".code-tab-rename")');
  await ev('document.querySelector(".code-tab-rename").value="My source";document.querySelector(".code-tab-rename").dispatchEvent(new KeyboardEvent("keydown",{key:"Enter",bubbles:true}))');
  await waitDOM(`${buttonA}?.textContent === 'My source'`);
  const beforeReload=await ev('__loom.code.source()');
  await ev(`(async()=>{const {api,apiFor}=await import('/js/api.js');window.nativeLifecycle=[];const tables=[...new Set([api,apiFor(__loom.activeHostID())])];for(const table of tables)for(const name of ['editorWindow','manualCodeContext','addProjectRoot','codeContext','upload']){const call=table[name];table[name]=async(...args)=>{try{const result=await call(...args);nativeLifecycle.push({name,args,result});return result;}catch(e){nativeLifecycle.push({name,args,error:e.message});throw e;}}}})()`);
  assert.equal(await ev('__loom.code.reload()'),true);
  console.log('Native clean reload completed');
  await until('native A reload owns a fresh connection',async()=>{const s=await ev('__loom.code.source()');return s?.window&&s.token!==beforeReload.token&&s.window!==beforeReload.window;},60000);
  assert.equal(await ev('__loom.code.editorTab().id'),tabA.id);assert.equal(await ev('__loom.code.editorTab().title'),'My source');
  const projectsBefore=(await api('/api/projects')).map(p=>({id:p.id,name:p.name,path:p.path}));
  await pickEditorDirectory(rootB);
  await until('picked external directory has its exact native connection',async()=>{const s=await ev('__loom.code.source()');return s?.window&&s.folders.length===1&&s.folders[0]===rootB;},60000);
  const pickedTab=await ev('__loom.code.editorTab()'),pickedSource=await ev('__loom.code.source()');
  assert.deepEqual(await ev('__loom.app.ws.roots.map(r=>r.path)'),[rootA,rootB]);
  assert.equal(await ev('__loom.app.ui.ctx'),'root:'+rootA);
  assert.equal(await ev('__loom.app.ws.projectId'),ws.projectId);assert.equal(await ev('__loom.app.ws.name'),ws.name);
  assert.deepEqual(await ev('__loom.app.ws.roots[0]'),ws.roots[0]);assert.deepEqual(await ev('__loom.app.ws.tasks'),ws.tasks);
  assert.equal(await ev('Object.hasOwn(__loom.app.ws,"selectedRoot")'),false);
  assert.deepEqual((await api('/api/projects')).map(p=>({id:p.id,name:p.name,path:p.path})),projectsBefore);
  assert.equal(await ev('nativeLifecycle.filter(r=>r.name==="addProjectRoot").length'),1);
  assert.equal(await ev('nativeLifecycle.find(r=>r.name==="addProjectRoot").result.selectedRoot'),rootB);
  await pickEditorDirectory(rootB);
  await until('idempotent Project append finishes',()=>ev('nativeLifecycle.filter(r=>r.name==="addProjectRoot").length === 2'));
  assert.equal(await ev('__loom.code.editorTab().id'),pickedTab.id);assert.equal(await ev('__loom.code.source().token'),pickedSource.token);
  assert.equal(await ev('nativeLifecycle.filter(r=>r.name==="addProjectRoot").length'),2,'an idempotent POST still reuses the exact editor identity');
  assert.equal(await ev('__loom.app.ui.editorTabs.tabs.length'),2);
  const sharedViews=await api('/api/workspaces');
  assert.deepEqual(sharedViews.find(w=>w.id===otherWS.id).roots,sharedViews.find(w=>w.id===ws.id).roots);
  await api('/api/stat?ws='+third.workspace.id+'&path='+encodeURIComponent(fileB),'GET',undefined,403);
  actionShots.picker=await screenshot('native-outside-HOME-comma-trailing-space-directory');
  results.push('real + picker appends one directory outside HOME and the initial roots, preserving comma/trailing-space identity, existing workspace/project metadata and left context; no nested checkout scan; reopening is idempotent');
  await ev(`nativeBus.emit('open-path',{ctx:${JSON.stringify('root:'+rootA)},path:${JSON.stringify(fileB)},line:2,column:1})`);
  await until('native B workbench online',()=>ev(nativeHas("!!d.querySelector('.monaco-workbench .part.editor')")+' && !!__loom.code.source()?.window'),60000);
  await waitDOM(nativeHas("d.querySelector('.tab.active .label-name')?.textContent === '选中 code.js'"));
  const tabB=await ev('__loom.code.editorTab()');
  console.log('Native second directory opened');
  const buttonB=`document.querySelector(${JSON.stringify(`[data-editor-tab="${tabB.id}"]`)})`;
  assert.notEqual(tabA.id,tabB.id);assert.equal(await ev('__loom.app.ui.ctx'),'root:'+rootA);
  await nativeFocus();await key('Home','Home',36,undefined,2);await key('ArrowDown','ArrowDown',40);await key('ArrowDown','ArrowDown',40,undefined,8);await key('ArrowDown','ArrowDown',40,undefined,8);
  await waitDOM(`${dom(a.id,'.ac-name')}?.textContent === ${JSON.stringify('@'+JSON.stringify(fileB)+'#2-3')}`);
  assert.equal(await ev(`${dom(a.id,'.ac-add')}`),null);
  assert.equal(inputs.length,0,'native selection automatically stages a draft without writing the Agent input');
  assert.equal(await ev('document.activeElement?.tagName'),'IFRAME','automatic draft leaves focus in the native editor');
  assert.equal(await ev(`(()=>{const r=${dom(a.id,'.ac-range')}.getBoundingClientRect(),p=${dom(a.id)}.getBoundingClientRect();return r.width>0&&r.left>=p.left&&r.right<=p.right;})()`),true,'the long cross-cwd path keeps #2-3 visible');
  actionShots.selected=await screenshot('native-source-B-selection');
  if (process.argv.includes('--project-reference-refresh')) {
    await projectReferenceRefresh({ws,otherWS,a,rootA,rootB,fileB,textB});
  } else {
  const before=inputs.length;
  await ev(`${dom(a.id,'.dq-input')}.value='检查选区';${dom(a.id,'.dq-input')}.focus()`);await key('Enter','Enter',13,'\r');
  // E-04: B's file is outside A's directories; the first Enter only asks.
  await waitDOM(`${dom(a.id,'.dq-notice')}.textContent.includes('再按一次发送')`);
  assert.equal(inputs.length,before,'the first send of a cross-context reference writes nothing');
  await ev(`${dom(a.id,'.dq-input')}.focus()`);await key('Enter','Enter',13,'\r');
  await until('real B compact selection sent to Agent A',()=>inputs.length===before+2);
  assert.deepEqual(inputs[before],{id:a.id,source:'delivery',text:'\x1b[200~检查选区\n\n@'+JSON.stringify(fileB)+'#2-3\x1b[201~'});
  assert.equal(inputs[before+1].text,'\r');
  await waitDOM(`${dom(a.id,'.ac-chip')} === null`);await pause(450);assert.equal(inputs.length,before+2);
  actionShots.pasted=await screenshot('native-source-B-pasted-into-A');
  await nativeFocus();await key('l','KeyL',76,undefined,2);
  await waitDOM(`!!${dom(a.id,'.ac-chip')}`);
  await ev(`(async()=>{const m=await import('/js/code-context.js'),e=m.codeContextFor(${JSON.stringify(a.id)});await m.stageCodeContext({...e.ref,hasSelection:false,text:''},true);})()`);
  await waitDOM(`${dom(a.id,'.ac-name')}?.textContent === ${JSON.stringify('@'+JSON.stringify(fileB))}`);
  assert.equal(await ev(`${dom(a.id,'.ac-range')}.textContent`),'');
  assert.equal(await ev(`${dom(a.id,'.ac-mode')}`),null,'the whole-file range dropdown is removed');
  await api('/api/agents/'+a.agent.run+'/reset','POST');
  await ev(`${dom(a.id,'.dq-input')}.value='检查整个文件';${dom(a.id,'.dq-input')}.focus()`);await key('Enter','Enter',13,'\r');
  await until('whole B compact reference sent',()=>inputs.length===before+4);
  assert.equal(inputs[before+2].text,'\x1b[200~检查整个文件\n\n@'+JSON.stringify(fileB)+'\x1b[201~');
  await pause(450);assert.equal(inputs.length,before+4);
  assert.ok(inputs.every(i=>!i.text.includes('```')));
  results.push('real native VS Code A/B tabs, inline rename and fresh-scope reload; B selection automatically stages one compact draft without focus/input writes; explicit questions send compact selection and whole-file references to Agent A');
  console.log('Native cross-context selection and whole-file reference completed');
  await ev(`(async()=>{await __loom.switchWorkspace('legacy-native');nativeBus.emit('open-path',{ctx:${JSON.stringify('root:'+legacyRoot)},path:${JSON.stringify(legacyFile)},line:1,column:1});})()`);
  await until('legacy literal identity maps to actual native folders',async()=>{const s=await ev('__loom.code.source()');return s?.window&&s.context==='root:'+legacyRoot&&s.folders.length===1&&s.folders[0]===legacyDirectory;},60000);
  await waitDOM(nativeHas("d.querySelector('.tab.active .label-name')?.textContent === 'legacy.js'"));
  assert.deepEqual(await ev('__loom.code.editorTab().roots'),[legacyRoot]);
  assert.equal(await ev('__loom.code.editorTab().context'),'root:'+legacyRoot);
  actionShots.legacy=await screenshot('native-legacy-literal-identity-and-native-folders');
  results.push('a saved /a/./ identity and context remain exact while server-issued native folders are canonical; the initial queued file open reaches that native window');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  if (!process.argv.includes('--picker-only')) {
  await ev(`nativeBus.emit('open-path',{ctx:${JSON.stringify('root:'+rootA)},path:${JSON.stringify(fileA)},line:1,column:1})`);
  await waitDOM(nativeHas("d.querySelector('.tab.active .label-name')?.textContent === 'first.js'"));
  await nativeFocus();await key('Home','Home',36,undefined,2);await page.send('Input.insertText',{text:'/* keep unsaved A */'});
  await until('real native dirty A',async()=>(await nativeStatus()).dirty===1);
  const sourceA=await ev('__loom.code.source()');assert.equal(await fs.readFile(fileA,'utf8'),textA);
  const terminalBefore=(await api('/api/terminals?ws='+ws.id)).map(terminalIdentity);
  const layoutBefore=await ev('JSON.stringify(__loom.app.ui.contexts)');
  await api('/api/projects/'+ws.projectId,'PUT',{name:'示例开发项目 · 共享目录',path:rootB});
  await ev(`(async()=>{await (await import('/js/state.js')).refreshProjectViews();})()`);
  assert.equal(await ev('__loom.code.source().window'),sourceA.window);assert.equal((await nativeStatus()).dirty,1);
  assert.equal(await ev('__loom.app.ui.ctx'),'root:'+rootA);
  assert.deepEqual((await api('/api/terminals?ws='+ws.id)).map(terminalIdentity),terminalBefore);
  assert.equal(await ev('JSON.stringify(__loom.app.ui.contexts)'),layoutBefore);
  results.push('Project name/default edits preserve real dirty iframe/window, existing PTY cwd/context, tab identity and Agent target');
  await click(buttonB);await click(buttonA);
  assert.equal(await ev('__loom.code.source().window'),sourceA.window);
  await waitDOM(nativeHas("d.querySelector('.view-lines')?.textContent.replaceAll('\\u00a0',' ').includes('keep unsaved A')"));
  await ev(`__loom.switchWorkspace(${JSON.stringify(otherWS.id)})`);
  assert.equal(await ev('__loom.app.ui.editorTabs.tabs.length'),0);
  await ev(`__loom.code.selectRoot(${JSON.stringify('root:'+rootA)},${JSON.stringify(rootA)});__loom.code.show()`);
  await until('same shared directory owns another Workspace window',async()=>{const s=await ev('__loom.code.source()');return s?.window&&s.ws===otherWS.id&&s.window!==sourceA.window;},60000);
  await ev(`nativeBus.emit('open-path',{ctx:${JSON.stringify('root:'+rootA)},path:${JSON.stringify(fileA)},line:1,column:1})`);
  await waitDOM(nativeHas("d.querySelector('.tab.active .label-name')?.textContent === 'first.js'"));
  await nativeFocus();await key('Home','Home',36,undefined,2);await page.send('Input.insertText',{text:'/* B independent draft */'});
  await until('other Workspace native dirty draft',async()=>(await nativeStatus()).dirty===1);
  assert.equal(await fs.readFile(fileA,'utf8'),textA);
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until('dirty original native identity restored',async()=>(await ev('__loom.code.source()?.window'))===sourceA.window);
  assert.equal((await nativeStatus()).dirty,1);
  assert.deepEqual(await ev('__loom.app.ui.editorTabs.tabs.map(t=>[t.id,t.title])'),[[tabA.id,'My source'],[tabB.id,path.basename(rootB)]]);
  assert.equal(await closeThroughNative(tabA.id,'cancel'),false);
  assert.equal(await ev('__loom.code.source().token'),sourceA.token);assert.equal((await nativeStatus()).dirty,1);
  assert.equal(await fs.readFile(fileA,'utf8'),textA);
  assert.equal(await closeThroughNative(tabA.id,'save'),true);
  assert.equal(await fs.readFile(fileA,'utf8'),'/* keep unsaved A */'+textA);
  await waitDOM(nativeHas("d.querySelector('.tab.active .label-name')?.textContent === '选中 code.js'"));
  await nativeFocus();await key('Home','Home',36,undefined,2);await page.send('Input.insertText',{text:'/* discard B */'});
  await until('real native dirty B',async()=>(await nativeStatus()).dirty===1);
  assert.equal(await closeThroughNative(tabB.id,'discard'),true);
  assert.equal(await fs.readFile(fileB,'utf8'),textB);assert.equal(await ev('__loom.app.ui.editorTabs.tabs.length'),0);
  results.push('real dirty buffer survives tab/workspace switches with exact identity; actual native Cancel retains it, Save writes disk before eviction, and Don’t Save discards only the unsaved buffer');
  }
  const repo=path.join(rootA,'explicit-git'),repo2=path.join(rootA,'explicit-git-two');
  for(const directory of [repo,repo2]){
    await fs.mkdir(directory);await fs.writeFile(path.join(directory,'task.js'),'const task = 1;\n');
    const g=(...args)=>execFileSync('/usr/bin/git',['-c','user.name=fixture','-c','user.email=fixture@example.com',...args],{cwd:directory,env,stdio:'pipe'});
    g('init','-qb','main');g('add','.');g('commit','-qm','fixture');
    await api('/api/projects/'+ws.projectId+'/roots','POST',{path:directory});
  }
  const taskName='shared-task',taskContext='task:'+taskName;
  const createdTask=await api('/api/workspaces/'+ws.id+'/tasks','POST',{name:taskName,repos:[repo]});
  const taskRoot=createdTask.repos[0].path,taskFile=path.join(taskRoot,'task.js');
  await api('/api/workspaces/'+otherWS.id+'/tasks/'+taskName+'/repos','POST',{repo:repo2});
  const taskTerms=[];
  for(const workspace of [ws,otherWS])taskTerms.push(await api('/api/agents','POST',{ws:workspace.id,cwd:taskRoot,context:taskContext,profile:'Context fixture'}));
  assert.notEqual(taskTerms[0].agent.run,taskTerms[1].agent.run);
  assert.notEqual(taskTerms[0].id,taskTerms[1].id);
  await ev(`(async()=>{await (await import('/js/state.js')).refreshProjectViews();})()`);
  const taskSources=[];
  for(const [i,workspace] of [ws,otherWS].entries()){
    await ev(`__loom.switchWorkspace(${JSON.stringify(workspace.id)},${JSON.stringify(taskContext)})`);
    await ev(`__loom.code.selectRoot(${JSON.stringify(taskContext)},${JSON.stringify(taskRoot)});__loom.code.show()`);
    await until('task native window '+i,async()=>{const s=await ev('__loom.code.source()');return s?.window&&s.ws===workspace.id&&s.context===taskContext;},60000);
    await ev(`(async()=>{(await import('/js/vsbridge.js')).sendToCode({type:'open',context:${JSON.stringify(taskContext)},path:${JSON.stringify(taskFile)},line:1,column:1});})()`);
    await waitDOM(nativeHas("d.querySelector('.tab.active .label-name')?.textContent === 'task.js'"));
    await nativeFocus();await key('Home','Home',36,undefined,2);await page.send('Input.insertText',{text:i?'/* task B dirty */':'/* task A dirty */'});
    await until('task dirty '+i,async()=>(await nativeStatus()).dirty===1);
    taskSources.push(await ev('__loom.code.source()'));
  }
  const beforeRetire=await api('/api/workspaces');
  await api('/api/workspaces/'+ws.id+'/tasks/'+taskName,'DELETE');
  await ev(`(async()=>{await (await import('/js/state.js')).refreshProjectViews();})()`);
  assert.equal(await ev('__loom.code.source().window'),taskSources[1].window);assert.equal((await nativeStatus()).dirty,1);
  const afterRetire=await api('/api/workspaces');
  for(const workspace of [ws,otherWS]){
    const view=afterRetire.find(w=>w.id===workspace.id);assert.deepEqual(view.roots,beforeRetire.find(w=>w.id===workspace.id).roots);assert.equal(view.tasks.find(t=>t.name===taskName).retired,true);
    await api('/api/workspaces/'+workspace.id+'/tasks/'+taskName+'/changes','GET',undefined,404);
    await api('/api/workspaces/'+workspace.id+'/tasks/'+taskName+'/repos','POST',{repo:repo2},404);
  }
  await api('/api/workspaces/'+otherWS.id+'/tasks/'+taskName,'DELETE',undefined,404);
  for(const term of taskTerms){
    assert.deepEqual(terminalIdentity(await api('/api/terminals/'+term.id)),terminalIdentity(term));
    const card=(await api('/api/agents?ws='+term.ws)).find(a=>a.run===term.agent.run);
    assert.equal(card.context,taskContext);assert.equal(card.terminal,term.id);assert.equal(card.ws,term.ws);
  }
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)},${JSON.stringify(taskContext)})`);
  await until('retired task A exact native source',async()=>(await ev('__loom.code.source()?.window'))===taskSources[0].window);
  assert.equal((await nativeStatus()).dirty,1);assert.equal(await ev('__loom.app.ui.ctx'),taskContext);
  await waitDOM(nativeHas("d.querySelector('.view-lines')?.textContent.replaceAll('\\u00a0',' ').includes('task A dirty')"));
  assert.equal(await fs.readFile(taskFile,'utf8'),'const task = 1;\n');
  assert.equal(await ev(`(async()=>{const {currentTree}=await import('/js/sidebar.js');return currentTree(__loom.app.ws).tasks.some(t=>t.name===${JSON.stringify(taskName)});})()`),false);
  assert.equal(await ev(`(async()=>{const {contextRoots}=await import('/js/contexts.js');return contextRoots(__loom.app.ws,${JSON.stringify(taskContext)}).length;})()`),2);
  await page.send('Emulation.setDeviceMetricsOverride',{width:1120,height:900,deviceScaleFactor:1,mobile:false});
  actionShots.shared=await screenshot('native-shared-project-demand-workspaces-narrow');
  results.push('real shared-project Workspace A/B task buffers, independent managed Agent runs, exact task contexts, PTY IDs/cwd and private windows survive Project-wide retirement; addRepo/changes/repeated DELETE return 404 and active navigation hides the group');
  }
  }
  await fs.writeFile(path.join(scratch,'latest-native.json'),JSON.stringify({base,results,actionShots,inputs,pageErrors:errors,coldOpen:coldOpenOnly?await ev('window.__coldOpen'):undefined},null,2));
  console.log('PASS '+results.join('\nPASS '));console.log('Native evidence: '+base);
} catch(e) {
  console.error('Page errors: '+JSON.stringify(errors));
  await fs.writeFile(path.join(base,'daemon.log'),logs.join(''));
  await fs.writeFile(path.join(base,'fixture-inputs.json'),JSON.stringify(inputs,null,2));
  await fs.writeFile(path.join(base,'native-events.json'),JSON.stringify(nativeEvents,null,2));
  if(coldOpenOnly&&page)console.error('Cold open: '+JSON.stringify(await ev('window.__coldOpen').catch(()=>null)));
  if(page){await bounded(screenshot('failure'),'failure screenshot',3000).catch(()=>{});console.error('Native lifecycle: '+JSON.stringify(await ev('window.nativeLifecycle').catch(()=>null)));console.error('Native source: '+JSON.stringify(await ev('__loom.code.source()').catch(()=>null)));console.error(await ev('document.body.innerText').catch(()=>''));console.error(await ev(nativeHas('d.body.innerText')).catch(()=>''));}
  console.error('Native evidence: '+base);throw e;
} finally {
  page?.close();await chrome?.close();
  try{execFileSync(binary,['vscode','stop'],{env,stdio:'pipe',timeout:20000});}catch{}
  if(daemon){const ended=daemon.exitCode!==null||daemon.signalCode!==null?Promise.resolve():once(daemon,'exit');try{process.kill(-daemon.pid,'SIGTERM');}catch{}await ended;}
  for(const socket of clients)socket.destroy();
  if(ptyFixture)await new Promise(r=>ptyFixture.close(r));
  await fs.copyFile(path.join(state,'vscode/vscode.log'),path.join(scratch,'vscode.log')).catch(e=>{if(e.code!=='ENOENT')throw e;});
  await fs.writeFile(path.join(base,'daemon.log'),logs.join(''));
  for(const name of await fs.readdir(base))if(/\.(png|json|log)$/.test(name))await fs.copyFile(path.join(base,name),path.join(scratch,name));
  const pids=[daemon?.pid,chrome?.proc?.pid].filter(Boolean),remaining=[];
  for(const pid of pids){try{process.kill(pid,0);const state=await fs.readFile('/proc/'+pid+'/stat','utf8');if(!state.includes(') Z '))remaining.push(pid);}catch{}}
  await fs.rm(base,{recursive:true,force:true});
  await fs.writeFile(path.join(scratch,'cleanup.json'),JSON.stringify({runtime:base,runtimeRemoved:true,profileRemoved:!chrome||!await fs.stat(chrome.profile).then(()=>true,()=>false),checkedPids:pids,remainingPids:remaining},null,2));
  assert.equal(remaining.length,0);
}

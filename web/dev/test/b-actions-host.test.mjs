// The production callbacks run with controlled waits and identical ids on two hosts.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { execFileSync } from 'node:child_process';
import { HostScopedMap, setHostDirectory, setActiveHost, activeHostID } from '../../js/host-client.js';
import { newAttemptID } from '../../js/link.js';

const src = (file) => process.env.ARGO_REVIEW_BASE
  ? execFileSync('git', ['show', `${process.env.ARGO_REVIEW_BASE}:web/js/${file}`], { encoding: 'utf8' })
  : fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const part = (s, start, end) => { const a = s.indexOf(start), b = s.indexOf(end, a + start.length); assert.ok(a >= 0 && b > a, start); return s.slice(a, b); };
const deferred = () => { let resolve; const promise = new Promise(r => { resolve = r; }); return { promise, resolve }; };
function hosts() {
  setHostDirectory([{id:'A'}, {id:'B'}]); setActiveHost('A');
}

test('image upload cannot deliver to a same-id pane on the host or workspace selected during await', async () => {
  hosts();
  const upload = deferred(), sent = [], warnings = [], copied = [], origins = [], app = { wsId: 'same' };
  const identity = { engine: 'claude', session: 'one', pid: 123, start: '456', started: '2026-11-14T00:00:00Z' };
  const terminalChat = async (id, query) => {
    assert.equal(id, 'term'); assert.equal(query.session, 'one');
    return { identity };
  };
  let visible;
  const pane = { hostID:'A', id:'term', key:'terminal:term', term:{}, info:{ws:'same', alive:true, unmanaged:{engine:'claude', session:{id:'one'}}}, isAgentPane:true, fanOut: () => sent.push('fanout') };
  visible = pane;
  const code = part(src('terminals.js'), "  async pasteImages(files, text = '') {", '\n  // Resolve the raw http');
  const bind = context => {
    const methods = vm.runInNewContext(`(class {${code}}).prototype`, {
      newAttemptID, copyText: text => copied.push(text),
      toastError: (_message, error) => { throw error; }, ...context,
    });
    for (const name of ['pasteImages', 'deliverPastedMessage', 'recoverPastedMessage']) pane[name] = methods[name];
    return methods.pasteImage;
  };
  const fn = bind({ activeHostID, app, panes:{get:() => visible}, apiFor: host => ({terminalChat: (...args) => { origins.push(host); return terminalChat(...args); }, pasteImage: () => { sent.push(`upload:${host}`); return upload.promise; }}), agentDeliver: o => { assert.equal(o.hostID, 'A'); assert.deepEqual(JSON.parse(JSON.stringify(o.target)), identity); sent.push(`agent:${activeHostID()}:${o.terminal}`); return {ok:true}; }, toast: (message, kind, options) => warnings.push({message, kind, ...options}) });
  const p = fn.call(pane, {size:1});
  setActiveHost('B'); visible = { ...pane, hostID:'B' };
  upload.resolve({path:'/A/image.png'}); await p;
  assert.deepEqual(sent, ['upload:A']); assert.equal(warnings.length, 1);
  assert.match(warnings[0].message, /页面、终端或 Agent 已切换/);
  assert.equal(warnings[0].action.label, '复制待发内容');
  assert.deepEqual(copied, [], 'recovery waits for an explicit copy');
  warnings[0].action.run(); assert.deepEqual(copied, ['/A/image.png ']);
  // A normal paste still reaches the originating terminal.
  setActiveHost('A'); visible = pane; const normal = fn.call(pane, {size:1}); await normal;
  assert.equal(sent.at(-1), 'agent:A:term');
  assert.deepEqual(origins, ['A', 'A'], 'both pastes captured the authoritative origin on A');
  // Even on A, moving to a different workspace cancels the callback.
  const next = deferred(); const sent2 = [];
  const fn2 = bind({activeHostID, app, panes:{get:()=>pane}, apiFor:()=>({terminalChat, pasteImage:()=>next.promise}), agentDeliver:()=>sent2.push('sent'), toast:()=>{}});
  const q = fn2.call(pane,{size:1}); app.wsId = 'other'; next.resolve({path:'/A/image.png'}); await q;
  assert.deepEqual(sent2, []);
  app.wsId = 'same'; pane.isAgentPane = false;
  const plainUpload = deferred();
  const plain = bind({activeHostID, app, panes:{get:()=>visible}, apiFor:()=>({pasteImage:()=>plainUpload.promise, terminalWrite:()=>{sent2.push('write'); return true;}}), orderedWrite: (_id, send) => send({}), agentDeliver:()=>sent2.push('agent'), toast:()=>{}});
  visible = pane; const plainResult = plain.call(pane,{size:1});
  setActiveHost('B'); visible = {...pane,hostID:'B'}; plainUpload.resolve({path:'/A/image.png'}); await plainResult;
  assert.deepEqual(sent2, []);
  // An unknown or replacement Agent identity offers recovery, never a send.
  setActiveHost('A'); visible = pane; pane.isAgentPane = true;
  for (const target of [null, {...identity, session:'replacement'}]) {
    const feedback = [];
    const unconfirmed = bind({activeHostID, app, panes:{get:()=>pane}, apiFor:()=>({terminalChat:async()=>({identity:target}), pasteImage:async()=>({path:'/A/unconfirmed.png'})}), agentDeliver:()=>sent2.push('agent'), toast:(message, _kind, options)=>feedback.push({message, ...options})});
    await unconfirmed.call(pane, {size:1});
    assert.deepEqual(sent2, [], 'an unconfirmed origin cannot receive uploaded text');
    assert.equal(feedback.length, 1); assert.equal(feedback[0].action.label, '复制待发内容');
    assert.match(feedback[0].message, target ? /原 Agent 会话已切换/ : /无法确认原 Agent 会话身份/);
  }
});

test('Agent image delivery respects handed confirmation and cancels when host changes while waiting', async () => {
  hosts(); const choice = deferred(), sent = [], pane = {info:{}, isAgentPane:true};
  const app = { ui:{ctx:'c'}, terms:new Map([['term', {}]]), agents:new Map([['run',{handedTo:{name:'fork'}}]]) };
  const code = part(src('delivery.js'), 'export async function deliver(', '\n// Where a target Agent').replace('export async', 'async');
  const fn = vm.runInNewContext(`${code}; deliver`, {activeHostID, apiFor: host => ({enqueue:async()=>{sent.push(host);return {delivered:true};}}), M:{resolveTarget:()=>({terminal:'term',run:'run'}),cleanText:x=>x,queuedPosition:()=>0}, app, paneOf:()=>pane, targetTerminal:()=>{}, confirmHanded:()=>choice.promise, toast:()=>{}, toastError:()=>{}, focusTerminal:()=>sent.push('focus'), setQueued:()=>sent.push('queue'),agentName:()=>'',errorLine:e=>String(e)});
  const p = fn({terminal:'term',text:'image',valid:()=>activeHostID()==='A'});
  setActiveHost('B'); choice.resolve(true); const result = await p;
  assert.equal(result.ok, false); assert.deepEqual(sent, []);
});

test('handed confirmation remains required and its delayed answer cannot clear another host', async () => {
  hosts(); const choice = deferred(), cleared = [], app = {agents:new Map([['run',{handedTo:{name:'fork'}}]])};
  const code = part(src('handed.js'), 'export function confirmHanded(', '\n// Keystrokes').replace('export function','function');
  const fn = vm.runInNewContext(`const asking = new HostScopedMap(); ${code}; confirmHanded`, {HostScopedMap,activeHostID,app,modal:()=>choice.promise,handedText:()=>'',h:()=>({}),cliLabel:()=>'',apiFor:host=>({clearHanded:async()=>cleared.push(host)}),api:{clearHanded:async()=>cleared.push(activeHostID())},toastError:()=>{},bus:{emit:()=>{}}});
  const p = fn('run'); setActiveHost('B'); choice.resolve(true);
  assert.equal(await p, false); assert.deepEqual(cleared, []);
});

test('pending demo is kept by host and workspace, and a delayed save resumes only at its origin', async () => {
  hosts(); const save = deferred(), choice = deferred(), requests = [], copied = [], calls = [], app = {wsId:'same'};
  const code = src('browser.js');
  const on = part(code, 'function onDemo(ev) {', '\n// FT127-01 ②');
  const review = part(code, 'async function reviewDemo() {', '\n// FT127-02 ②');
  const toggle = part(code, '  toggleRecord() {', '\n  toggleGrant()');
  const sandbox = {HostScopedMap,activeHostID,app,workspaceHost:'A',recording:null,liveSteps:null,renderAll:()=>{},findPane:()=>null,pickTarget:()=>null,tabById:()=>({title:'x'}),defaultDemoName:()=> 'demo',stepDescription:()=> 'step',canVariable:()=>false,modal:()=>choice.promise,h:(_tag,attrs)=>typeof attrs==='object'&&attrs!==null?{...attrs,replaceChildren(){},querySelectorAll(){return []}}:{replaceChildren(){},querySelectorAll(){return []}},toast:()=>{},toastError:e=>{throw Error(e)}, editDemo:x=>x,demoMarkdown:()=>'',demoDraft:()=> 'draft',newDemoId:()=> 'id',apiFor:host=>({saveDemo:async(ws)=>{requests.push([host,ws]);return save.promise;}}),hostFocused:host=>activeHostID()===host,paneOf:()=>null,visiblePane:()=>false,draftInsert:()=>false,navigator:{clipboard:{writeText:async x=>copied.push(x)}},nativeBrowser:(...args)=>calls.push(args),stopRecording:()=>{}};
  const state = code.includes('let pendingDemo = null;') ? 'let pendingDemo = null; let reviewing = false; let deliveringDemo = false; const pendingDemos = null;' : 'const pendingDemos = new HostScopedMap(); const pendingDemo = () => pendingDemos.get(app.wsId);';
  const vmcode = `${state} ${on}\n${review}\nconst toggle = ({${toggle}}).toggleRecord; ({onDemo,reviewDemo,sendDemo,toggle,pendingDemos})`;
  const f = vm.runInNewContext(vmcode,sandbox);
  f.onDemo({active:false,ws:'same',tab:'tab',demo:{steps:[{action:'click'}]}}); await Promise.resolve();
  setActiveHost('B'); sandbox.workspaceHost='B';
  f.toggle.call({cur:()=>({id:'tab'})}); assert.equal(calls.length,1,'B can start recording despite A review');
  choice.resolve('send'); await Promise.resolve(); await Promise.resolve();
  const a = f.pendingDemos.bound('A').get('same'); assert.ok(a?.edited); assert.deepEqual(requests,[],'A review cannot save on B');
  sandbox.modal=async()=>null;
  f.onDemo({active:false,ws:'same',tab:'tab',demo:{steps:[{action:'click'}]}}); await Promise.resolve();
  const b = f.pendingDemos.bound('B').get('same'); assert.ok(b); assert.notEqual(a,b);
  b.edited=b.demo; b.mode='copy'; const sending=f.sendDemo();
  setActiveHost('A'); sandbox.workspaceHost='A'; save.resolve({name:'demo',markdown:'m',json:'j'}); await sending;
  assert.deepEqual(requests,[['B','same']]); assert.deepEqual(copied,[]); assert.equal(f.pendingDemos.bound('B').get('same'),b);
  setActiveHost('B'); sandbox.workspaceHost='B'; await f.sendDemo();
  assert.deepEqual(copied,['draft']); assert.equal(f.pendingDemos.bound('B').get('same'),undefined); assert.equal(f.pendingDemos.bound('A').get('same'),a);
  setActiveHost('A'); sandbox.workspaceHost='A'; app.wsId='other';
  f.toggle.call({cur:()=>({id:'tab'})}); assert.equal(calls.length,2,'another workspace on A can also record');
});

test('terminal.new toast navigates to its source host even with identical ids and stops after another navigation', async () => {
  hosts(); const create=deferred(), move=deferred(), opened=deferred(), focused=[], app={wsId:'same',workspaces:[{id:'same',name:'x'}],projects:[]}; let action;
  const main=src('main.js'); const hook=part(main, '  showTerminal: async ', '\n  paneCtx:');
  const ui=src('uievents.js'); const perform=part(ui,'async function perform(ev, hostID) {','\nfunction openUrl(ev)');
  const sandbox={activeHostID,app,toast:(_m,_k,o)=>{if(o?.action)action=o.action.run},term:{openTerminal:(id,o)=>{focused.push([activeHostID(),id,o.hostID,o.ws]);return opened.promise}},switchWorkspace:async()=>{},openWorkspace:async(_ws,_ctx,host)=>{setActiveHost(host);await move.promise},hostFocused:h=>activeHostID()===h,stillFocused:ref=>activeHostID()===ref.hostID&&app.wsId===ref.wsID,apiFor:()=>({createTerminal:()=>create.promise}),eventWorkspace:()=>({ws:'same'}),switchesWorkspace:()=>false,ctxFor:()=> 'ctx',str:x=>typeof x==='string'&&!!x,wsLabel:()=> 'x'};
  const f=vm.runInNewContext(`const hooks = {${hook}\nsize:()=>({}), addTerminal:()=>{}}; ${perform}; ({perform,hooks})`,sandbox);
  const p=f.perform({op:'terminal.new',cwd:'/x'},'A'); setActiveHost('B'); create.resolve({id:'term'}); await p;
  assert.ok(action); const navigation=action(); assert.equal(activeHostID(),'A'); setActiveHost('B'); move.resolve(); await navigation;
  assert.deepEqual(focused,[]);
  // The shared open path receives the toast's source host/workspace, not the
  // host on screen when 「查看」 was pressed.
  const direct=action(); let settled=false; direct.then(()=>{settled=true});
  await new Promise(setImmediate); assert.deepEqual(focused,[['A','term','A','same']]);
  assert.equal(settled,false,'「查看」 waits for the shared open path'); opened.resolve(true); await direct; assert.equal(settled,true);
});

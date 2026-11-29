#!/usr/bin/env node
// Private real loomd + paired-Mac protocol fixture. Never runs xcrun or
// touches a real Mac/Simulator. Chromium and WebKit exercise the shipped UI.
import fs from 'node:fs';
import path from 'node:path';
import { randomUUID } from 'node:crypto';
import { opt, finishResources } from './e2e-args.mjs';
import { createFixture, sleep, token } from './multihost-fixture.mjs';
import { RawWebSocket } from './raw-ws.mjs';
import { launchEngine } from './page-engine.mjs';

const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!ENGINES.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
const shots = path.resolve(opt(argv, '--shots', '/tmp/argo-verify-1110/feat-ios-simulator/e2e'));
fs.mkdirSync(shots, { recursive: true });
const binary = path.resolve(opt(argv, '--loomd', '/tmp/argo-verify-1110/feat-ios-simulator/argo'));
const udid = '11111111-1111-4111-8111-111111111111';
// A 180x360 phone fixture is generated with native PNG chunks, not a desktop
// screenshot. This also checks real PNG validation and image aspect ratio.
import { deflateSync } from 'node:zlib';
import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
const crc32 = data => { let c = 0xffffffff; for (const b of data) { c ^= b; for (let i=0;i<8;i++) c = (c >>> 1) ^ ((c & 1) ? 0xedb88320 : 0); } return (c ^ 0xffffffff) >>> 0; };
const chunk = (kind, data) => { const name = Buffer.from(kind), size = Buffer.alloc(4), crc = Buffer.alloc(4); size.writeUInt32BE(data.length); crc.writeUInt32BE(crc32(Buffer.concat([name,data]))); return Buffer.concat([size,name,data,crc]); };
const ihdr = Buffer.alloc(13); ihdr.writeUInt32BE(180); ihdr.writeUInt32BE(360,4); ihdr[8]=8; ihdr[9]=2;
const pixels = Buffer.alloc((180*3+1)*360);
for(let y=0;y<360;y++) for(let x=0;x<180;x++) { const p=y*(180*3+1)+1+x*3; const card=x>12&&x<168&&y>70&&y<290; pixels[p]=card?230:30; pixels[p+1]=card?240:90; pixels[p+2]=card?255:180; }
const png = Buffer.concat([Buffer.from([137,80,78,71,13,10,26,10]),chunk('IHDR',ihdr),chunk('IDAT',deflateSync(pixels)),chunk('IEND',Buffer.alloc(0))]).toString('base64');
const results = [];
for (const engine of ENGINES) {
  console.log(`— ${engine} —`);
  const fixture = createFixture({ binary, out: shots, prefix: 'argo-simulator-' });
  const { ok, wait, call, project, track } = fixture;
  const boundaries = [];
  const boundary = (passed, label, detail) => { boundaries.push({ passed: !!passed, label, detail }); console.log(`${passed ? 'PASS' : 'FAIL'} ${label}`, detail === undefined ? '' : JSON.stringify(detail)); };
  let mode = 'ready', deviceState = 'Booted', peer, records = [], bindings = new Map(), holdFrame = null, holdStatus = null, bootReply = null, holdOperation = null, operationFailure = null;
  const device = () => ({ udid, name: 'iPhone 测试设备', version: '18.5', runtime: 'com.apple.CoreSimulator.SimRuntime.iOS-18-5', state: deviceState, available: mode !== 'unavailable' });
  const mac = async host => {
    peer = track(new RawWebSocket(host.base.replace('http:', 'ws:')+'/api/mac/host', { headers: { Authorization: 'Bearer '+host.token, Origin: host.base } }));
    peer.onmessage = event => {
      const msg = JSON.parse(event.data);
      if (!msg.id || !msg.op) return;
      records.push(msg);
      const { workspace: ws, session } = msg.args;
      const reply = result => { if (peer.readyState === 1) peer.send(JSON.stringify({ id: msg.id, result, effect: 'L0' })); };
      const fail = (error, code = 'failed') => { if (peer.readyState === 1) peer.send(JSON.stringify({ id: msg.id, error, code })); };
      if (msg.op === 'simulator.devices') return reply({ available: ['ready','boot-failure','slow-boot'].includes(mode), code: mode, message: mode === 'no-xcode' ? '请安装完整 Xcode。xcrun: unable to find utility simctl' : mode === 'no-runtime' ? '请在 Xcode 设置安装 iOS runtime 并添加设备。' : mode === 'unavailable' ? 'iOS 设备不可用，请检查 runtime。' : '选择设备后连接。', devices: mode === 'no-xcode' || mode === 'no-runtime' ? [] : [device()] });
      if (msg.op === 'simulator.status') {
        const state = { available: true, session: bindings.get(ws) || null };
        if (holdStatus) { const release = holdStatus; holdStatus = null; release(() => reply(state), () => fail('fixture health verification unavailable')); return; }
        return reply(state);
      }
      if (msg.op === 'simulator.connect') {
        if (mode === 'boot-failure') return fail('simctl boot: fixture error 42');
        if (!bindings.has(ws)) bindings.set(ws, { id: msg.args.session || randomUUID(), device: device(), state: 'ready', workspace: ws });
        if (mode === 'slow-boot') { bootReply = () => reply({ session: bindings.get(ws) }); return; }
        return reply({ session: bindings.get(ws) });
      }
      if (holdOperation?.op === msg.op) { const holding = holdOperation; holdOperation = null; holding.run({ reply, fail }); return; }
      if (operationFailure?.op === msg.op) { const error = operationFailure; operationFailure = null; return fail(error.message, error.code); }
      if (session !== bindings.get(ws)?.id) return fail('此工作区的模拟器连接已失效，未发送操作', 'not_found');
      if (msg.op === 'simulator.screenshot') {
        const frame = { session, udid, png, width: 180, height: 360 };
        if (holdFrame) { const release = holdFrame; holdFrame = null; release(() => reply(frame), () => fail('late screenshot fixture failure')); return; }
        return reply(frame);
      }
      if (msg.op === 'simulator.disconnect') { bindings.delete(ws); return reply({ disconnected: true }); }
      if (msg.op === 'simulator.install') return reply({ ok: true, bundleId: 'com.example.fixture' });
      return reply({ ok: true });
    };
    await wait(() => peer.readyState === 1, 'paired Mac protocol');
  };

  try {
      const host = await fixture.startHost({ ...fixture.envFor('linux-workspace'), token: token('a') }, { local: true });
      const remote = await fixture.startHost({ ...fixture.envFor('other-linux'), token: token('b') }, { local: false });
      const localID='aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa', remoteID='bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
      const registration = await fixture.openRegister(host);
      await fixture.command(registration, { op: 'register', hostID: localID, name: '当前远程', kind: 'local', endpoint: `127.0.0.1:${host.port}`, bearer: host.token });
      await fixture.command(registration, { op: 'register', hostID: remoteID, name: '另一台远程', kind: 'remote', endpoint: `127.0.0.1:${remote.port}`, bearer: remote.token, capabilities: ['projects', 'terminals.flow'] });
      const a = await project(host, 'iOS 开发', path.join(fixture.runtime,'ios-project'), { terminal: true });
      const b = await project(host, '另一个工作区', path.join(fixture.runtime,'other-project'));
      const c = await project(remote, '其他远程的工作区', path.join(fixture.runtime,'remote-project'));
      const browserEnv = { ...process.env, ...fixture.envFor('browser').env };
      const browser = track(await launchEngine(engine, [], browserEnv)); const page = track(await browser.connect());
      const errors = []; page.on('Runtime.exceptionThrown', p => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
      await page.send('Runtime.enable'); await page.send('Page.enable');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
      const ev = js => page.evaluate(js);
      const until = (js, label) => wait(() => ev(js), label);
      const click = async selector => { await ev(`document.querySelector(${JSON.stringify(selector)}).click()`); await sleep(100); };
      const button = async text => { await ev(`(()=>{const b=[...document.querySelectorAll('.simulator-pane button')].find(b=>b.textContent===${JSON.stringify(text)});if(!b)throw Error('missing '+${JSON.stringify(text)});b.click()})()`); await sleep(100); };
      const open = async ws => {
        await ev(`__loom.switchWorkspace(${JSON.stringify(ws)})`);
        await ev(`import('/js/simulator.js').then(m=>m.newSimulatorPane())`);
        await until(`!!document.querySelector('.simulator-pane')`, 'Simulator pane');
      };
      const shot = async name => { const r = await page.send('Page.captureScreenshot', { format: 'png' }); fs.writeFileSync(path.join(shots, engine+'-'+name+'.png'), Buffer.from(r.data,'base64')); };
      await page.send('Page.navigate', { url: host.base+'/?t='+host.token });
      await until(`document.documentElement.dataset.ready === '1'`, 'Argo boot');
      const originalHost = await ev(`__loom.activeHostID()`);
      await ev(`__loom.switchWorkspace(${JSON.stringify(a.workspace.id)})`);
      await click('.tab-new');
      await until(`[...document.querySelectorAll('.menu [role="menuitem"]')].some(e=>e.textContent.includes('iOS 模拟器'))`, 'new menu Simulator entry');
      ok(await ev(`[...document.querySelectorAll('.menu [role="menuitem"]')].some(e=>e.textContent.includes('浏览器'))`), 'iOS 模拟器和浏览器同层出现在已有新建菜单');
      await ev(`[...document.querySelectorAll('.menu [role="menuitem"]')].find(e=>e.textContent.includes('iOS 模拟器')).click()`);
      await until(`document.querySelector('.simulator-status').textContent.includes('尚未连接 Mac')`, 'Linux without paired Mac has remedy');
      ok(true, 'Linux 工作区没有 Mac 通道时显示具体连接指引');
      await mac(host);
      for (const [state,text] of [['no-xcode','unable to find utility simctl'],['no-runtime','安装 iOS runtime'],['unavailable','设备不可用']]) {
        mode=state; await button('刷新设备'); await until(`document.querySelector('.simulator-status').textContent.includes(${JSON.stringify(text)})`, state);
        ok(await ev(`document.querySelector('.simulator-toolbar .primary').disabled`), state+' 禁用连接且显示真实处理指引');
      }
      mode='boot-failure'; await button('刷新设备'); await button('连接');
      await until(`document.querySelector('.simulator-status').textContent.includes('fixture error 42')`, 'raw boot failure');
      ok(await ev(`document.querySelector('.simulator-screen').hidden`), '启动失败保留原始错误并且没有黑屏假就绪');
      mode='ready'; await button('连接');
      await until(`document.querySelector('.simulator-screen').naturalWidth === 180`, 'real fixture frame decoded');
      let firstSession=bindings.get(a.workspace.id).id;
      const cli=promisify(execFile);
      const discovery=JSON.parse((await cli(binary,['cli','agent-context','--group','simulator'],{env:host.env})).stdout);
      ok(JSON.stringify(discovery).includes('simulator connect') && JSON.stringify(discovery).includes('--udid'),'Agent 机器可读 schema 可发现 Simulator 命令和设备参数');
      // Run scoped operations inside this private workspace's real terminal.
      // The test runner itself can live in an Agent scope without a workspace.
      const quote = value => "'" + value.replaceAll("'", "'\\''") + "'";
      const statusFile = path.join(fixture.runtime, 'cli-status.json'), statusCode = statusFile + '.code', statusError = statusFile + '.error';
      await call(host, 'POST', `/api/terminals/${a.terminal.id}/input`, { data: `${quote(binary)} cli simulator status ${quote(a.workspace.id)} >${quote(statusFile)} 2>${quote(statusError)}; printf '%s' "$?" >${quote(statusCode)}\r` });
      await wait(() => fs.existsSync(statusCode), 'workspace-scoped CLI status');
      ok(fs.readFileSync(statusCode, 'utf8') === '0', '私有工作区 CLI 读取成功：' + fs.readFileSync(statusError, 'utf8'));
      const cliStatus = JSON.parse(fs.readFileSync(statusFile, 'utf8'));
      ok(cliStatus.session.id===firstSession,'外部 CLI 复用真实控制 socket 读取同一工作区绑定');
      await ev(`import('/js/simulator.js').then(m=>{m.newSimulatorPane();m.newSimulatorPane()})`);
      ok(await ev(`document.querySelectorAll('.simulator-pane').length===1`), '重复新建复用同一标签');
      const connectedAgain = await call(host,'POST',`/api/workspaces/${a.workspace.id}/simulator/connect`,{udid});
      ok(connectedAgain.session.id===firstSession, '重复连接沿用会话');
      const rect = await ev(`(()=>{const r=document.querySelector('.simulator-screen').getBoundingClientRect();return {x:r.x,y:r.y,width:r.width,height:r.height}})()`);
      const mouse = (type,x,y) => page.send('Input.dispatchMouseEvent',{type,x,y,button:'left',clickCount:1});
      for (const type of ['mouseMoved','mousePressed','mouseReleased']) await mouse(type,rect.x+rect.width*.3,rect.y+rect.height*.4);
      await wait(()=>records.some(r=>r.op==='simulator.input'&&r.args.kind==='tap'),'tap');
      const tap=records.find(r=>r.op==='simulator.input'&&r.args.kind==='tap');
      ok(Math.abs(tap.args.x-.3)<.02&&Math.abs(tap.args.y-.4)<.02, '真实指针点按归一化为 Simulator 设备坐标');
      await sleep(120);
      await mouse('mouseMoved',rect.x+rect.width*.5,rect.y+rect.height*.8); await mouse('mousePressed',rect.x+rect.width*.5,rect.y+rect.height*.8);
      await mouse('mouseMoved',rect.x+rect.width*.5,rect.y+rect.height*.2); await sleep(100); await mouse('mouseReleased',rect.x+rect.width*.5,rect.y+rect.height*.2);
      await wait(()=>records.some(r=>r.op==='simulator.input'&&r.args.kind==='swipe'),'swipe');
      await until(`!document.querySelector('.simulator-text input').disabled`, 'swipe complete');
      await ev(`document.querySelector('[aria-label="输入到模拟器"]').value='Hello 123';document.querySelector('.simulator-text').requestSubmit()`);
      await wait(()=>records.some(r=>r.args.text==='Hello 123'),'text'); await until(`!document.querySelector('.simulator-text input').disabled`, 'text complete'); await button('主屏幕');
      await wait(()=>records.some(r=>r.args.button==='home'),'home');
      await until(`!document.querySelector('.simulator-text input').disabled`, 'home complete'); await click('.simulator-development summary');
      await ev(`document.querySelector('[aria-label="Mac 上的 .app 路径"]').value='/Apps/Fixture.app'`); await button('安装 App');
      await until(`document.querySelector('[aria-label="App 标识"]').value==='com.example.fixture' && !document.querySelector('[aria-label="App 标识"]').disabled`,'installed app bundle'); await button('启动 App');
      await wait(()=>records.some(r=>r.op==='simulator.launch'&&r.args.bundleId==='com.example.fixture'),'launch');
      ok(true,'安装指定 .app → 获取 bundleId → 启动 → 点按/滑动/输入/主屏幕闭环');
      await until(`!document.querySelector('.simulator-text input').disabled`, 'launch complete');
      await ev(`(()=>{const original=URL.createObjectURL;URL.createObjectURL=function(blob){window.__simulatorDownload={type:blob.type,size:blob.size};blob.arrayBuffer().then(b=>window.__simulatorDownload.header=Array.from(new Uint8Array(b).slice(0,8)));return original.call(this,blob)}})()`);
      await button('截图');
      await until(`window.__simulatorDownload?.header?.join(',')==='137,80,78,71,13,10,26,10'`, 'screenshot PNG download');
      ok(await ev(`__simulatorDownload.type==='image/png' && __simulatorDownload.size>100`),'截图产生可保存的真实 PNG，沿用原生 Blob 下载通道');
      const simulator = `__loom.term.allPanes().find(p=>p.kind==='simulator')`;
      const stopPolling = async () => { await ev(`${simulator}.poller.stop()`); await until(`!${simulator}.poller.pending`, 'frame polling drained'); };
      const frameReady = `(()=>{const p=${simulator};return !!p?.frame&&!p.image.hidden&&!p.busy&&!p.input.disabled})()`;
      await stopPolling();
      let healthReads = records.filter(r => /simulator\.(status|devices)$/.test(r.op)).length;
      await ev(`${simulator}.action('launch',{bundleId:'invalid bundle id'})`);
      boundary(await ev(frameReady) && records.filter(r => /simulator\.(status|devices)$/.test(r.op)).length === healthReads, '业务参数拒绝保留有效画面和输入且不额外核验');
      healthReads = records.filter(r => /simulator\.(status|devices)$/.test(r.op)).length;
      operationFailure = { op: 'simulator.launch', message: 'fixture App is not installed', code: 'failed' };
      await button('启动 App'); await until(`!${simulator}.busy`, 'native app error settled');
      boundary(await ev(`${frameReady}&&${simulator}.statusEl.textContent==='fixture App is not installed'`) && records.filter(r => /simulator\.(status|devices)$/.test(r.op)).length === healthReads + 2, '原生 App 业务错误核验一次并保留画面及原始错误');
      operationFailure = { op: 'simulator.install', message: 'fixture App path is not authorized', code: 'failed' };
      await button('安装 App'); await until(`!${simulator}.busy`, 'native install error settled');
      boundary(await ev(`${frameReady}&&${simulator}.statusEl.textContent==='安装失败：fixture App path is not authorized'`), '安装业务错误保留有效画面及原始错误');
      deviceState = 'Shutdown'; operationFailure = { op: 'simulator.input', message: 'fixture device is shut down', code: 'failed' };
      await button('主屏幕'); await until(`!${simulator}.busy`, 'shut down device action settled');
      boundary(await ev(`(()=>{const p=${simulator};return !p.frame&&p.image.hidden&&p.input.disabled&&!!p.session&&!p.poller.live})()`), '操作失败核验已关闭设备后清除画面并保留释放凭证');
      deviceState = 'Booted'; await button('刷新设备'); await until(frameReady, 'device state refresh recovered'); await stopPolling();
      holdStatus = (_reply, reject) => reject();
      operationFailure = { op: 'simulator.launch', message: 'fixture original App error', code: 'failed' };
      await button('启动 App'); await until(`!${simulator}.busy`, 'failed health check settled');
      boundary(await ev(`(()=>{const p=${simulator};return !p.frame&&p.image.hidden&&p.input.disabled&&!!p.session&&!p.poller.live&&p.statusEl.textContent==='fixture original App error'})()`), '健康核验失败清除目标且保留原始 App 错误和释放凭证');
      await button('刷新设备'); await until(frameReady, 'health read refresh recovered'); await stopPolling();
      let releaseHealth; holdStatus = release => { releaseHealth = release; };
      operationFailure = { op: 'simulator.launch', message: 'fixture stale App error', code: 'failed' };
      await button('启动 App'); await wait(() => !!releaseHealth, 'operation health check held');
      await open(b.workspace.id); releaseHealth(); await sleep(150);
      boundary(await ev(`(()=>{const p=${simulator};return !p.session&&!p.frame&&p.image.hidden&&!p.statusEl.textContent.includes('fixture stale App error')})()`), '切工作区后迟到的健康核验不恢复旧目标或覆盖新页面');
      await open(a.workspace.id); await until(frameReady, 'operation health check workspace restored');
      await stopPolling(); bindings.delete(a.workspace.id);
      await button('主屏幕'); await until(`!${simulator}.busy`, 'stale lease action settled');
      boundary(await ev(`(()=>{const p=${simulator};return !p.frame&&p.image.hidden&&p.input.disabled})()`), '失效 session 的操作失败清除旧交互目标');
      await button('刷新设备'); await until(`!${simulator}.loading`, 'stale lease refresh'); await button('连接'); await until(frameReady, 'fresh lease after action error');
      await stopPolling();
      let pendingInstall; holdOperation = { op: 'simulator.install', run: handlers => { pendingInstall = handlers; } };
      await ev(`${simulator}.path.value='/Apps/Fixture.app'`); await button('安装 App');
      await wait(() => !!pendingInstall, 'installation held by fake Mac');
      peer.close(); bindings.clear(); await until(`!${simulator}.busy`, 'installation channel loss settled');
      boundary(await ev(`(()=>{const p=${simulator};return !p.frame&&p.image.hidden&&p.input.disabled&&p.launchButton.disabled})()`), '安装期间 Mac 通道断开清除旧交互目标');
      await mac(host); await button('刷新设备'); await until(`!${simulator}.loading`, 'installation recovery refresh'); await button('连接'); await until(frameReady, 'installation error recovered');
      firstSession = bindings.get(a.workspace.id).id;
      await stopPolling();
      operationFailure = { op: 'simulator.screenshot', message: 'fixture screenshot live failure', code: 'failed' };
      await button('截图');
      await until(`[...document.querySelectorAll('.toasts .toast')].some(t=>t.textContent.includes('截图失败')&&t.textContent.includes('fixture screenshot live failure'))`, 'live manual screenshot failure toast');
      boundary(true, '当前页面真实截图失败保留全局错误提示');
      for (const leaving of ['workspace', 'close']) {
        await stopPolling();
        await ev(`document.querySelectorAll('.toasts .toast').forEach(t=>{if(t.textContent.includes('截图失败'))t.querySelector('.toast-close')?.click()});(()=>{const p=${simulator},take=p.screenshot.bind(p);window.__manualShotDone=false;p.screenshot=async()=>{try{return await take()}finally{window.__manualShotDone=true}}})()`);
        let pendingShot; holdFrame = release => { pendingShot = release; };
        await button('截图'); await wait(() => !!pendingShot, 'manual screenshot pending');
        if (leaving === 'workspace') await open(b.workspace.id);
        else {
          await ev(`import('/js/terminals.js').then(m=>m.closePane('simulator:'+${JSON.stringify(a.workspace.id)}))`);
          await wait(() => !bindings.has(a.workspace.id), 'closed screenshot lease released');
        }
        await until(`window.__manualShotDone`, 'manual screenshot abort settled');
        boundary(await ev(`![...document.querySelectorAll('.toasts .toast')].some(t=>t.textContent.includes('截图失败'))`), `${leaving} 主动取消截图不产生全局失败提示`);
        pendingShot(); await open(a.workspace.id); await until(`!${simulator}.loading`, 'pane reopened');
        if (!bindings.has(a.workspace.id)) await button('连接');
        await until(frameReady, 'reopened current frame');
        firstSession = bindings.get(a.workspace.id).id;
      }
      // A refresh can snapshot the old lease before disconnect finishes. Its
      // late status must not reattach the page after the explicit disconnect.
      let releaseStatus; holdStatus = release => { releaseStatus = release; };
      await button('刷新设备'); await wait(() => !!releaseStatus, 'held old lease status');
      ok(await ev(`document.querySelector('.simulator-toolbar .primary').disabled`), '设备状态读取期间连接按钮保持禁用');
      await button('断开'); await wait(() => !bindings.has(a.workspace.id), 'explicit disconnect completed');
      releaseStatus(); await sleep(450);
      ok(await ev(`(()=>{const p=__loom.term.allPanes().find(p=>p.kind==='simulator');return !p.session&&p.image.hidden&&!p.connect.disabled&&p.disconnect.disabled})()`), '刷新期间断开后，迟到状态不会重新绑定旧会话');
      await button('连接'); await until(`document.querySelector('.simulator-screen').naturalWidth===180`, 'reconnected after stale status');
      await ev(`window.__oldSimulatorDecodeError=__loom.term.allPanes().find(p=>p.kind==='simulator').image.onerror`);
      // The native lease may also be replaced while an old frame is pending.
      // Refresh must invalidate both old frame successes and failures.
      let rejectOldFrame; holdFrame = (_resolve, reject) => { rejectOldFrame = reject; };
      await wait(() => !!rejectOldFrame, 'held old screenshot error');
      bindings.set(a.workspace.id, { ...bindings.get(a.workspace.id), id: randomUUID() });
      firstSession = bindings.get(a.workspace.id).id;
      await button('刷新设备');
      await until(`__loom.term.allPanes().find(p=>p.kind==='simulator')?.session?.id===${JSON.stringify(firstSession)}`, 'new native lease status');
      rejectOldFrame();
      await until(`document.querySelector('.simulator-screen').naturalWidth===180`, 'new lease frame after old error');
      ok(await ev(`document.querySelector('.simulator-status').textContent.includes('就绪')`), '刷新恢复新绑定后，迟到旧截图失败不会覆盖就绪状态');
      await ev(`window.__oldSimulatorDecodeError?.(new Event('error'))`);
      ok(await ev(`(()=>{const p=__loom.term.allPanes().find(p=>p.kind==='simulator');return !p.image.hidden&&!!p.frame&&p.statusEl.textContent.includes('就绪')})()`), '旧画面的解码错误回调不会清除新绑定的画面');
      // Hiding the pane clears its input target and cancels the polling timer;
      // revealing it recovers the current lease without creating a connection.
      await ev(`__loom.term.allPanes().find(p=>p.kind==='simulator').el.style.display='none'`);
      await until(`(()=>{const p=__loom.term.allPanes().find(p=>p.kind==='simulator');return p.image.hidden&&!p.poller.live&&!p.poller.scheduled})()`, 'hidden pane polling stopped');
      const hiddenFrames = records.filter(r => r.op === 'simulator.screenshot').length;
      await sleep(500);
      ok(records.filter(r => r.op === 'simulator.screenshot').length === hiddenFrames, '隐藏模拟器页面后没有新的截图轮询');
      await ev(`__loom.term.allPanes().find(p=>p.kind==='simulator').el.style.removeProperty('display')`);
      await until(`document.querySelector('.simulator-screen').naturalWidth===180`, 'revealed pane current frame');
      ok(bindings.get(a.workspace.id).id === firstSession, '重新显示后恢复当前画面并保留原连接');
      await ev(`__loom.term.splitPane('simulator:'+${JSON.stringify(a.workspace.id)}, 'h')`);
      await until(`!!document.querySelector('.term-tabview:not([hidden]) .split') && !!document.querySelector('.simulator-pane')`, 'Simulator split with terminal');
      ok(await ev(`document.querySelectorAll('.term-tabview:not([hidden]) .pane').length>=2`),'模拟器沿用已有分栏，与私有终端同屏');
      await ev(`__loom.term.splitPane('simulator:'+${JSON.stringify(a.workspace.id)},'v')`);
      await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 600, deviceScaleFactor: 1, mobile: false });
      await ev(`document.querySelector('.simulator-development').open=true`); await sleep(100);
      const smallBefore = await ev(`(()=>{const p=${simulator},r=p.el.getBoundingClientRect(),b=p.launchButton.getBoundingClientRect();return {width:r.width,height:r.height,top:r.top,bottom:r.bottom,buttonBottom:b.bottom,scrollTop:p.el.scrollTop,scrollHeight:p.el.scrollHeight,clientHeight:p.el.clientHeight}})()`);
      const smallPoint = await ev(`(()=>{const r=${simulator}.el.getBoundingClientRect();return {x:r.x+r.width/2,y:r.y+r.height/2}})()`);
      await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', ...smallPoint });
      if (engine === 'webkit') await browser.browser.contexts()[0].pages()[0].mouse.wheel(0, 1000);
      else await page.send('Input.dispatchMouseEvent', { type: 'mouseWheel', ...smallPoint, deltaX: 0, deltaY: 1000 });
      await sleep(750);
      const smallAfter = await ev(`(()=>{const p=${simulator},r=p.el.getBoundingClientRect(),b=p.launchButton.getBoundingClientRect(),i=p.installButton.getBoundingClientRect();return {scrollTop:p.el.scrollTop,reachable:b.top>=r.top&&b.bottom<=r.bottom&&document.elementFromPoint(b.x+b.width/2,b.y+b.height/2)===p.launchButton,installReachable:i.top>=r.top&&i.bottom<=r.bottom&&document.elementFromPoint(i.x+i.width/2,i.y+i.height/2)===p.installButton,x:b.x+b.width/2,y:b.y+b.height/2,installX:i.x+i.width/2,installY:i.y+i.height/2}})()`);
      boundary(smallBefore.width < 400 && smallBefore.height < 300 && smallAfter.scrollTop > 0 && smallAfter.reachable, '窄矮分栏能用实际滚轮到达底部启动控件', { before: smallBefore, after: smallAfter });
      await shot('small-controls');
      boundary(smallAfter.installReachable, '窄矮分栏滚动后安装按钮可实际命中');
      if (smallAfter.installReachable) {
        const installs = records.filter(r => r.op === 'simulator.install').length;
        await ev(`${simulator}.path.value='/Apps/Fixture.app'`);
        for (const type of ['mouseMoved','mousePressed','mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x: smallAfter.installX, y: smallAfter.installY, button: 'left', clickCount: 1 });
        await wait(() => records.filter(r => r.op === 'simulator.install').length > installs, 'reachable install actual click');
        await until(`!${simulator}.busy`, 'small pane installation completed');
        boundary(true, '滚动后的安装按钮实际安装 App');
      }
      if (smallAfter.reachable) {
        const launches = records.filter(r => r.op === 'simulator.launch').length;
        await ev(`${simulator}.bundle.value='com.example.fixture'`);
        // Installation changes the wrapped status text and WebKit's scroll
        // position. Scroll and measure the current layout before clicking.
        await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', ...smallPoint });
        if (engine === 'webkit') await browser.browser.contexts()[0].pages()[0].mouse.wheel(0, 1000);
        else await page.send('Input.dispatchMouseEvent', { type: 'mouseWheel', ...smallPoint, deltaX: 0, deltaY: 1000 });
        await sleep(750);
        const launchPoint = await ev(`(()=>{const p=${simulator},r=p.el.getBoundingClientRect(),b=p.launchButton.getBoundingClientRect();return {x:b.x+b.width/2,y:b.y+b.height/2,reachable:b.top>=r.top&&b.bottom<=r.bottom&&document.elementFromPoint(b.x+b.width/2,b.y+b.height/2)===p.launchButton,disabled:p.launchButton.disabled,scrollTop:p.el.scrollTop}})()`);
        boundary(launchPoint.reachable && !launchPoint.disabled, '安装完成后的启动按钮仍可滚动到达', launchPoint);
        await shot('small-after-install');
        for (const type of ['mouseMoved','mousePressed','mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x: launchPoint.x, y: launchPoint.y, button: 'left', clickCount: 1 });
        await wait(() => records.filter(r => r.op === 'simulator.launch').length > launches, 'reachable launch actual click');
        boundary(true, '滚动后的底部按钮实际启动 App');
      }
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
      await ev(`__loom.term.unsplitPane('simulator:'+${JSON.stringify(a.workspace.id)})`);
      await ev(`${simulator}.el.scrollTop=0`);
      await until(`document.querySelector('.simulator-screen')?.naturalWidth===180`, 'Simulator separated tab');
      ok(bindings.get(a.workspace.id).id===firstSession,'分栏移回独立标签时保持原有设备连接');
      ok(await ev(`!Object.values(localStorage).some(value=>String(value).includes(${JSON.stringify(png.slice(0,70))}))`),'页面布局没有持久化画面');
      await ev(`document.documentElement.dataset.theme='light';document.documentElement.style.colorScheme='light'`); await shot('light');
      await ev(`document.documentElement.dataset.theme='dark';document.documentElement.style.colorScheme='dark'`); await shot('dark');
      // Switch with a frame in flight. Its result may arrive after the switch;
      // the old image and pointer must never become input in workspace B.
      let releaseOld; holdFrame=release=>{ releaseOld=release; };
      await wait(()=>!!releaseOld,'held old frame');
      const before=records.filter(r=>r.op==='simulator.input').length;
      await open(b.workspace.id); releaseOld(); await sleep(400);
      ok(await ev(`document.querySelector('.simulator-screen').hidden`), '切工作区后的迟到旧帧被丢弃');
      await ev(`document.querySelector('.simulator-screen').dispatchEvent(new PointerEvent('pointerup',{pointerId:1,clientX:100,clientY:100,bubbles:true}))`);
      ok(records.filter(r=>r.op==='simulator.input').length===before,'切工作区后输入没有误投原设备');
      await open(a.workspace.id); await until(`document.querySelector('.simulator-screen').naturalWidth===180`,'workspace restored');
      const inputsBeforeHost=records.filter(r=>r.op==='simulator.input').length;
      await ev(`__loom.focusHost(${JSON.stringify(remoteID)}, {ws:${JSON.stringify(c.workspace.id)}})`);
      await ev(`import('/js/simulator.js').then(m=>m.newSimulatorPane())`);
      await until(`document.querySelector('.simulator-status')?.textContent.includes('尚未连接 Mac')`,'other host without Mac');
      ok(await ev(`document.querySelector('.simulator-screen').hidden`) && records.filter(r=>r.op==='simulator.input').length===inputsBeforeHost,'切换到没有 Mac 通道的另一台远程时，旧帧和设备输入均隔离');
      await ev(`__loom.hosts.refresh()`);
      await ev(`__loom.focusHost(${JSON.stringify(originalHost)}, {ws:${JSON.stringify(a.workspace.id)}})`);
      await until(`document.querySelector('.simulator-screen')?.naturalWidth===180`,'original host restored');
      peer.close(); bindings.clear();
      await until(`document.querySelector('.simulator-status').textContent.includes('连接中断')`,'channel disconnected');
      ok(await ev(`document.querySelector('.simulator-screen').hidden`),'Mac 通道断开立即清除旧画面和输入目标');
      await button('刷新设备');
      await until(`document.querySelector('.simulator-status').textContent.includes('尚未连接 Mac')`, 'offline refresh');
      ok(await ev(`(()=>{const p=__loom.term.allPanes().find(p=>p.kind==='simulator');return !p.session&&!p.loading&&p.disconnect.disabled&&p.image.hidden})()`), '离线刷新清除过期绑定且结束加载，恢复后可以重连');
      await mac(host); await button('刷新设备'); await button('连接');
      await until(`document.querySelector('.simulator-screen').naturalWidth===180`,'channel recovered');
      ok(bindings.get(a.workspace.id).id!==firstSession,'恢复后建立新会话，旧 token 不复用');
      await ev(`import('/js/terminals.js').then(m=>m.closePane('simulator:'+${JSON.stringify(a.workspace.id)}))`);
      await wait(()=>!bindings.has(a.workspace.id),'close releases owned connection');
      ok(!records.some(r=>/shutdown|erase|delete/.test(r.op)),'关闭只释放当前连接，没有关闭/擦除/删除设备');
      mode='slow-boot'; await open(a.workspace.id);
      await until(`!document.querySelector('.simulator-toolbar .primary').disabled`, 'new device choices ready');
      await button('连接');
      await wait(()=>!!bootReply,'slow boot started');
      await ev(`import('/js/terminals.js').then(m=>m.closePane('simulator:'+${JSON.stringify(a.workspace.id)}))`);
      await wait(()=>!bindings.has(a.workspace.id),'close while booting releases requested connection');
      bootReply();
      ok(true,'启动中关闭也按本次请求标识清理，不发布残留连接');
      ok(errors.length===0,engine+' 无未捕获页面错误：'+errors.join('\n'));
      if (boundaries.some(check => !check.passed)) throw new Error('Simulator boundary failures: ' + boundaries.filter(check => !check.passed).map(check => check.label).join('; '));
      fs.writeFileSync(path.join(shots, engine+'-protocol.json'),JSON.stringify(records,null,2));
    results.push({ engine, ok: true });
  } catch (e) {
    results.push({ engine, ok: false, error: e.stack });
    process.exitCode = 1;
  } finally {
    await fixture.cleanup();
    fs.writeFileSync(path.join(shots, engine+'-protocol.json'), JSON.stringify(records, null, 2));
    fs.writeFileSync(path.join(shots, engine+'-result.json'), JSON.stringify({ ...results.at(-1), checks: fixture.checks, boundaries, noDeviceMutation: !records.some(r => /shutdown|erase|delete/.test(r.op)) }, null, 2));
  }
}
const resources = await finishResources();
fs.writeFileSync(path.join(shots, 'resources.json'), JSON.stringify(resources, null, 2));
if (resources.errors.length) process.exitCode = 1;
console.log(JSON.stringify(results, null, 2));

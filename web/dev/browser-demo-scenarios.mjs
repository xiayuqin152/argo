import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { DemoRecording, normalizeTarget, redactURL } from './browser-demo-model.mjs';

export function demoPages(other) {
  return {
    '/demo-controls': `<!doctype html><meta charset="utf-8"><title>演示控件</title>
      <label>姓名<input id="user" data-testid="user"></label><label>密码<input id="pw" type="password"></label>
      <label>验证码<input id="otp" autocomplete="section-login one-time-code"></label>
      <label>新密码<input id="new" autocomplete="new-password"></label>
      <label>当前密码<input id="current" autocomplete="current-password"></label>
      <label>卡号<input id="cc" autocomplete="billing cc-number"></label>
      <label>安全码<input id="csc" autocomplete="cc-csc"></label><select id="cc-month" aria-label="卡片月份" autocomplete="billing cc-exp-month"><option value="11">11</option><option value="12">12</option></select>
      <label>城市<select id="city" aria-label="城市"><option value="sh">上海</option><option value="cq">重庆</option></select></label>
      <label>记住我<input id="remember" type="checkbox"></label><label>甲<input type="radio" name="r" id="r1"></label>
      <label>附件<input id="file" type="file"></label><button id="save" data-testid="save">保存</button>
      <button id="other">其他</button><div role="region" aria-label="终点" id="zone" style="margin-top:20px;height:80px;background:#ddd"></div>
      <button id="card" aria-label="任务甲">任务甲</button><iframe title="跨源" src="${other()}/demo-frame"></iframe>
      <div id="secret-shadow"></div><script>document.getElementById("secret-shadow").attachShadow({mode:"open"}).innerHTML='<select aria-label="影子卡片年份" autocomplete="cc-exp-year"><option value="2030">2030</option><option value="2031">2031</option></select>';window.events=[]; save.onclick=()=>{const s=document.createElement('div');s.role='status';s.textContent='保存成功';document.body.append(s)};
      card.onpointerdown=e=>{card.setPointerCapture(e.pointerId)};card.onpointerup=e=>{events.push('dropped '+e.isTrusted)};</script>`,
    '/demo-frame': '<!doctype html><meta charset="utf-8"><label>跨源输入<input id="frame-name" data-testid="frame-name"></label><button id="frame-save">框内保存</button>',
    '/demo-login': `<!doctype html><meta charset="utf-8"><title>登录</title><form id="login">
      <label>账号<input id="username" autocomplete="username"></label><label>密码<input id="password" type="password" autocomplete="current-password"></label>
      <button type="submit" id="login-button">登录</button></form><script>
      login.onsubmit=e=>{e.preventDefault();if(password.value==='demo-secret-148') location.href='/demo-search';};</script>`,
    '/demo-search': `<!doctype html><meta charset="utf-8"><title>搜索</title><form id="search-form"><label>搜索<input id="search" type="search"></label><button>搜索</button></form>
      <div id="results"></div><script>document.querySelector('form').onsubmit=e=>{e.preventDefault();results.innerHTML='<a href="/demo-detail">演示详情</a>'}</script>`,
    '/demo-detail': '<!doctype html><meta charset="utf-8"><title>详情</title><a href="/report.csv" id="download">下载报表</a>',
  };
}
const pause = ms => new Promise(r => setTimeout(r, ms));
export async function untilDemo(fn) {
  for (let i = 0; i < 100; i++) { const v = await fn(); if (v) return v; await pause(20); }
  throw new Error('演示事件等待超时');
}
export async function userFill(page, q, text) {
  const r = (await page.find({ ...q, exact: true })).matches[0]?.ref;
  assert.ok(r, JSON.stringify(q));
  await page.frames.actionPoint(r, 'fill');
  await page.call(r, 'fillPrepare', text);
  await page.insertText(text);
  return r;
}
export async function userClick(page, q) {
  const r = (await page.find({ ...q, exact: true })).matches[0]?.ref;
  assert.ok(r, JSON.stringify(q));
  const p = await page.frames.actionPoint(r, 'click');assert.ok(p.ok, JSON.stringify(p));
  await page.click(p);return r;
}
export function demoCases(env) {
  return [
    ['v1.48: trusted recording, final input, passwords/OTP/cards and isolated world', async () => {
      const p = env.page; await p.goto(env.A.origin + '/demo-controls');await p.frames.waitFrames(1);
      const rec = new DemoRecording(await p.evaluate('location.href')), rawMessages=[];
      await p.frames.startDemo(m => {rawMessages.push(m);rec.append(m)});
      try {
        assert.equal(await p.evaluate('typeof __loomDemo'), 'undefined');
        await p.evaluate(`user.value='synthetic-secret'; user.dispatchEvent(new Event('input',{bubbles:true})); save.click();`);
        assert.equal(rec.demo.steps.length, 0, 'synthetic events ignored');
        // Show-password controls and page updates must not make a field
        // that was sensitive at recording start start leaking its value.
        await p.evaluate(`pw.type='text'; pw.autocomplete='off'; otp.autocomplete='off';`);
        const r = await userFill(p, { label: '姓名' }, '小');await p.insertText('王');
        for (const [label, value] of [['密码','pw-secret-148'],['验证码','654321'],['新密码','new-secret-148'],['当前密码','old-secret-148'],['卡号','4111111111111111'],['安全码','982']]) await userFill(p, { label }, value);
        const month=(await p.find({role:'combobox',name:'卡片月份',exact:true})).matches[0].ref;await p.call(month,'focus');for(const type of ['keyDown','keyUp']) await p.send('Input.dispatchKeyEvent',{type,key:'ArrowDown',code:'ArrowDown',windowsVirtualKeyCode:40});
        const shadow=(await p.find({role:'combobox',name:'影子卡片年份',exact:true})).matches[0].ref;await p.call(shadow,'focus');for(const type of ['keyDown','keyUp']) await p.send('Input.dispatchKeyEvent',{type,key:'ArrowDown',code:'ArrowDown',windowsVirtualKeyCode:40});
        await p.frames.stopDemo();
        assert.equal(rec.demo.steps.length, 9, JSON.stringify(rec.demo));
        assert.equal(rec.demo.steps[0].text, '小王');assert.equal(rec.demo.steps[0].target.testId, 'user');
        assert.deepEqual(rec.demo.steps.slice(1,7).map(s => s.text), ['{{password}}','{{otp}}','{{password}}','{{password}}','{{cc_number}}','{{cc_csc}}']);
        assert.deepEqual(rec.demo.steps[7].values,['{{cc_exp_month}}']);
        assert.deepEqual(rec.demo.steps[8].values,['{{cc_exp_year}}']);
        assert.deepEqual(rawMessages.filter(m=>m.step.action==='select').map(m=>m.step.values),[['{{cc_exp_month}}'],['{{cc_exp_year}}']],'原始消息不含信用卡选择值');
        assert.deepEqual(rawMessages.filter(m=>m.step.action==='fill' && m.step.secret).map(m=>m.step.text),['{{password}}','{{otp}}','{{password}}','{{password}}','{{cc_number}}','{{cc_csc}}']);
        const saved = JSON.stringify(rec.demo);
        for (const v of ['pw-secret-148','654321','new-secret-148','old-secret-148','4111111111111111','982','synthetic-secret']) assert.ok(!saved.includes(v), v);
        assert.match(r, /^e\d+$/);
      } finally { await p.frames.stopDemo(); }
    }],
    ['v1.48: testid then role/name then CSS, renamed identity fails', async () => {
      const p=env.page;await p.goto(env.A.origin+'/demo-controls');await p.frames.waitFrames(1);
      await p.snapshot();
      const t=normalizeTarget(await p.frames.world('__loomAgent.demoTarget(document.getElementById("save"))'));
      assert.equal((await p.frames.locate(t)).via,'testid');
      await p.evaluate('save.removeAttribute("data-testid")');assert.equal((await p.frames.locate(t)).via,'role+名称');
      const css={...t,role:'',name:undefined,testId:''};assert.equal((await p.frames.locate(css)).via,'CSS');
      await p.evaluate('save.textContent="改名的按钮"');await assert.rejects(p.frames.locate(t,'visible',0),/找不到演示目标.*role\+名称.*CSS/);
    }],
    ['v1.48: cross-origin frame path survives document reload and drag has two targets', async () => {
      const p=env.page;await p.goto(env.A.origin+'/demo-controls');await p.frames.waitFrames(1);
      const rec=new DemoRecording(await p.evaluate('location.href'));await p.frames.startDemo(m=>rec.append(m));
      try {
        await userFill(p,{label:'跨源输入'},'框内值');
        await p.evaluate(`{ const f=document.createElement('iframe');document.body.append(f);f.contentDocument.open();f.contentDocument.write('<label>动态编辑<input id="late-input"></label>');f.contentDocument.close(); }`);
        await userFill(p,{label:'动态编辑'},'动态框值');
        const from=(await p.find({role:'button',name:'任务甲',exact:true})).matches[0].ref;
        const to=(await p.find({role:'region',name:'终点',exact:true})).matches[0].ref;
        await p.frames.drag(from,{to});
        await untilDemo(()=>rec.demo.steps.some(s=>s.action==='drag'));
      } finally {await p.frames.stopDemo()}
      const fill=rec.demo.steps.find(s=>s.action==='fill');assert.deepEqual(fill.target.framePath,[0]);
      const late=rec.demo.steps.find(s=>s.action==='fill' && s.target.name==='动态编辑');assert.ok(late,JSON.stringify(rec.demo));assert.deepEqual(late.target.framePath,[1]);
      const drag=rec.demo.steps.find(s=>s.action==='drag');assert.equal(drag.target.name,'任务甲');
      // Pointer capture retargets pointerup to the source; recorder must use
      // hit testing at release, not the event's captured target.
      assert.equal(drag.to.name,'终点');assert.equal(drag.offset.length,2);assert.ok(drag.offset.every(Number.isFinite));
      await p.evaluate('document.querySelector("iframe").src += "?reload"');await pause(100);await p.frames.waitFrames(1);
      await assert.rejects(p.frames.locate(fill.target,'visible',0),/frame 地址已变化/);
      await p.evaluate('document.querySelector("iframe").src = document.querySelector("iframe").src.split("?")[0]');await pause(100);await p.frames.waitFrames(1);
      assert.match((await p.frames.locate(fill.target)).ref,/^f\d+e\d+$/);
    }],
    ['v1.48: select/check/keys/file names, double/right click and optional wait hints', async () => {
      const p=env.page;await p.goto(env.A.origin+'/demo-controls');await p.frames.waitFrames(1);
      const rec=new DemoRecording(await p.evaluate('location.href'));await p.frames.startDemo(m=>rec.append(m));
      const dir=fs.mkdtempSync(path.join(os.tmpdir(),'loom-demo-file-'));const file=path.join(dir,'附件.csv');fs.writeFileSync(file,'x');
      try {
        const options=await p.find({label:'城市',exact:true});assert.ok(options.matches.length,JSON.stringify([options,await p.snapshot()]));const select=options.matches[0].ref;await p.call(select,'select','cq'); // synthetic: excluded
        await p.call(select,'focus');
        for (const type of ['keyDown','keyUp']) await p.send('Input.dispatchKeyEvent',{type,key:'ArrowUp',code:'ArrowUp',windowsVirtualKeyCode:38});
        await userClick(p,{label:'记住我'});
        await userFill(p,{label:'姓名'},'甲');
        for(const [key,code,n] of [['Tab','Tab',9],['Escape','Escape',27],['Enter','Enter',13]]) for(const type of ['keyDown','keyUp']) await p.send('Input.dispatchKeyEvent',{type,key,code,windowsVirtualKeyCode:n});
        const root=await p.send('DOM.getDocument');const node=await p.send('DOM.querySelector',{nodeId:root.root.nodeId,selector:'#file'});await p.send('DOM.setFileInputFiles',{nodeId:node.nodeId,files:[file]});
        const r=(await p.find({role:'button',name:'保存',exact:true})).matches[0].ref;const pt=await p.frames.actionPoint(r,'click');
        await p.click(pt);
        for(const type of ['mousePressed','mouseReleased']) await p.send('Input.dispatchMouseEvent',{type,x:pt.x,y:pt.y,button:'left',clickCount:2});
        for(const type of ['mousePressed','mouseReleased']) await p.send('Input.dispatchMouseEvent',{type,x:pt.x,y:pt.y,button:'right',clickCount:1});
        await untilDemo(()=>rec.demo.steps.some(s=>s.action==='wait'));
      } finally {await p.frames.stopDemo();fs.rmSync(dir,{recursive:true,force:true})}
      const actions=rec.demo.steps.map(s=>s.action);
      for(const action of ['select','check','press','upload','dblclick','contextmenu','wait']) assert.ok(actions.includes(action),JSON.stringify(rec.demo));
      assert.ok(!JSON.stringify(rec.demo).includes(dir));
      assert.deepEqual(rec.demo.steps.find(s=>s.action==='upload').files,['附件.csv']);
      assert.ok(rec.demo.steps.filter(s=>s.action==='wait').every(s=>s.optional && !('ms' in s)));
      assert.ok(rec.demo.steps.some(s=>s.action==='wait' && s.text==='保存成功' && s.target.name===''),'普通 status 文本也生成等待提示');
      assert.equal(redactURL('https://u:pw@a.test/x?token=secret&page=2#otp=12'),'https://a.test/x?token=***&page=2#otp=***');
    }],
  ];
}

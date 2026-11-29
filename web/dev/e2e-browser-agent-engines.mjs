#!/usr/bin/env node
// What a write returns about the page and how stale refs are handled
// (loom-agent.js: effectsFinish, role+name recovery) on both engines: real
// Chromium and real WebKit (Playwright; the Mac shell's engine is WKWebView).
// The popup-form fixture (web/dev/browser-form-fixture.mjs) is driven through
// the page script's own API the way BrowserAutomation calls it: observers on,
// one actionability attempt + a real pointer event / insertText, then the
// effect. Both engines must produce the same facts (compared at the end).
//
// WebKit is required for --engine webkit|both: when Playwright/WebKit is not
// installed the script exits 3 (「WebKit 环境不可用」), never a silent skip.
// Source /tmp/mac_perf-wk/wk-env.sh for the WPE EGL/lib paths.
//
//   node web/dev/e2e-browser-agent-engines.mjs [--engine chromium|webkit|both]
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import assert from 'node:assert/strict';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { serveTwo } from './browser-fixtures.mjs';
import { formPages } from './browser-form-fixture.mjs';
import { consolePages } from './browser-console-fixture.mjs';
import { estTokens, cost } from './browser-token-estimate.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const RES = path.join(DIR, '..', '..', 'mac', 'Resources', 'browser');
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const ENGINE = opt('--engine', 'both');
if (!['chromium', 'webkit', 'both'].includes(ENGINE)) throw new Error('--engine 应为 chromium、webkit 或 both');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  try {
    const { createRequire } = await import('node:module');
    return createRequire(import.meta.url)('playwright-core');
  } catch {
    throw Object.assign(new Error(`找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`), { kind: 'unavailable' });
  }
}

async function launch(pw, engine) {
  if (engine === 'chromium') {
    const exec = process.env.LOOM_CHROME;
    if (!exec || !fs.existsSync(exec)) throw Object.assign(new Error('LOOM_CHROME 没有指向 Chromium'), { kind: 'unavailable' });
    return pw.chromium.launch({ executablePath: exec, headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
  }
  const cache = process.env.PLAYWRIGHT_BROWSERS_PATH || path.join(process.env.REAL_HOME || os.homedir(), '.cache/ms-playwright');
  if (!fs.existsSync(cache) || !fs.readdirSync(cache).some((n) => /^webkit/.test(n))) {
    throw Object.assign(new Error(`没有找到 Playwright WebKit（${cache}）`), { kind: 'unavailable' });
  }
  try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); }
  catch (e) { throw Object.assign(new Error(`Playwright WebKit 启动失败：${e.message.split('\n')[0]}`), { kind: 'unavailable' }); }
}

const agentSource = (engine) => ['playwright-injected.js', 'loom-agent.js', 'loom-demo.js'].map((f) => fs.readFileSync(path.join(RES, f), 'utf8')).join('\n;')
  + `\n;__loomAgent.configure({browserName: ${JSON.stringify(engine)}});0`;

// One engine's run. Returns the facts it observed.
async function run(pw, engine, origin) {
  const browser = await launch(pw, engine);
  const facts = {};
  const checks = [];
  const ok = (cond, msg) => { if (!cond) throw new Error(`[${engine}] 断言失败：${msg}`); checks.push(msg); console.log(`  ✓ [${engine}]`, msg); };
  try {
    const context = await browser.newContext({ viewport: { width: 1000, height: 700 } });
    await context.addInitScript({ content: agentSource(engine) });
    const page = await context.newPage();
    const agent = (method, ...args) => page.evaluate(async ([m, a]) => globalThis.__loomAgent[m](...a), [method, args]);
    const find = async (q) => {
      const r = await agent('find', q, { key: '', prefix: '' });
      assert.equal(r.matches.length, 1, JSON.stringify(r));
      return r.matches[0].ref;
    };
    const settle = () => sleep(120);
    const write = async (act, skipRef = '') => {
      const token = await agent('feedbackStart', '');
      await act();
      await settle();
      const effect = await agent('effectsFinish', token, '', skipRef);
      const notices = await agent('feedbackFinish', token);
      return { effect, notices };
    };
    const click = async (ref, allowRelocate = false) => {
      const at = await agent('actionable', ref, 'click', null, allowRelocate);
      assert.equal(at.ok, true, JSON.stringify(at));
      await agent('commitWrite', { ref: at.relocated?.to || ref, from: at.relocated?.from }, { key: '', prefix: '' });
      await page.mouse.click(at.x, at.y);
      return at;
    };
    const fill = async (ref, text) => {
      const at = await agent('actionable', ref, 'fill', null, false);
      assert.equal(at.ok, true, JSON.stringify(at));
      const state = await agent('fillPrepare', ref, text);
      await agent('commitWrite', { focused: true }, { key: '', prefix: '' });
      await page.keyboard.insertText(text);
      return agent('fillVerify', ref, text, state.before);
    };
    const named = (list, role, name) => (list || []).find((x) => x.role === role && x.name === name);
    const open = async (query) => {
      await page.goto(`${origin}/form${query}`);
      const { effect } = await write(async () => { await click(await find({ role: 'button', name: '新建任务', exact: true })); });
      return effect.dialogs.opened[0];
    };

    // 1. dialog: fields and buttons with live refs
    let dialog = await open('?bulk=20');
    facts.dialog = [dialog.role, dialog.name, dialog.fields.map((f) => [f.role, f.name]), dialog.buttons.map((b) => b.name)];
    ok(dialog.role === 'dialog' && dialog.name === '新建任务' && dialog.fields.length === 5 && dialog.buttons.length === 2, `打开弹窗：${JSON.stringify(facts.dialog)}`);
    const name = named(dialog.fields, 'textbox', '任务名称').ref;
    ok((await fill(name, '汇总')).value === '汇总', 'fill 用返回的 ref 直接可用');

    // 2. custom dropdown
    const type = named(dialog.fields, 'combobox', '任务类型').ref;
    const opened = (await write(() => click(type))).effect;
    facts.dropdown = [opened.options.items.map((o) => o.name), named(opened.changed, 'combobox', '任务类型')?.expanded];
    ok(opened.options.total === 3 && facts.dropdown[1] === true, `自定义下拉：选项 ${facts.dropdown[0].join('/')}，展开状态`);
    const chosen = (await write(() => click(opened.options.items[1].ref))).effect;
    facts.chosen = [named(chosen.changed, 'combobox', '任务类型')?.value, named(chosen.changed, 'combobox', '任务类型')?.expanded];
    ok(facts.chosen[0] === '流式' && facts.chosen[1] === false, '选项选中后返回控件当前显示的值');

    // 3. native select
    const region = named(dialog.fields, 'combobox', '区域').ref;
    const picked = (await write(() => agent('select', region, ['华东']))).effect;
    facts.select = named(picked.changed, 'combobox', '区域')?.selected;
    ok(JSON.stringify(facts.select) === '["华东"]', 'select 返回页面真正选中的项');

    // 4. validation error and the form's buttons
    const submit = dialog.buttons.find((b) => b.name === '提交').ref;
    const failed = (await write(() => click(submit))).effect;
    facts.error = [failed.errors[0].name, failed.errors[0].message, failed.buttons.map((b) => b.name)];
    ok(facts.error[0] === '任务名称' && facts.error[1] === '名称至少 4 个字符' && failed.buttons.length === 2, `校验错误与表单按钮：${JSON.stringify(facts.error)}`);

    // 5. a re-rendered form: live refs in the error, consumed ref refused with candidates, unused ref relocated
    dialog = await open('?rerender=1');
    const stale = { name: named(dialog.fields, 'textbox', '任务名称').ref, submit: dialog.buttons.find((b) => b.name === '提交').ref, cancel: dialog.buttons.find((b) => b.name === '取消').ref };
    await fill(stale.name, '汇总');
    const rerendered = (await write(() => click(stale.submit))).effect;
    ok(rerendered.errors[0].ref !== stale.name && rerendered.buttons.find((b) => b.name === '提交').ref !== stale.submit, '重渲染后，错误行与按钮给的是新元素的 ref');
    const dead = await agent('actionable', stale.name, 'fill', null, false).then(() => '', (e) => e.message);
    ok(/页面已变化，请重新 snapshot/.test(dead) && new RegExp(`textbox "任务名称" \\[ref=${rerendered.errors[0].ref}\\]`).test(dead), 'fill 的旧 ref 报错并列出新的候选 ref');
    const consumed = await agent('actionable', stale.submit, 'click', null, true).then(() => '', (e) => e.message);
    ok(/已提交过写操作，不重定位/.test(consumed) && /button "提交" \[ref=/.test(consumed), '已提交过写操作的 ref 不重定位，但列出现有同名控件');
    const moved = await agent('actionable', stale.cancel, 'click', null, true);
    facts.relocated = [moved.relocated?.via, moved.relocated?.role, moved.relocated?.name];
    ok(moved.ok && moved.relocated.via === 'role+name' && moved.relocated.name === '取消', '从未用过的按钮按 role+name 重新定位');
    await fill(rerendered.errors[0].ref, '每日汇总任务');
    await click(rerendered.buttons.find((b) => b.name === '提交').ref);
    await settle();
    ok(JSON.stringify(await page.evaluate('submits.map(s => s.name)')) === '["每日汇总任务"]', '用返回的新 ref 修正后提交成功');

    // 6. twins are not "the one left"
    await open('?rerender=1');
    await page.evaluate(`document.getElementById('buttons').append(Object.assign(document.createElement('button'), { type: 'button', id: 'submit2', textContent: '提交' }))`);
    const twins = await agent('find', { role: 'button', name: '提交', exact: true }, { key: '', prefix: '' });
    ok(twins.matches.length === 2, '页面上有两个“提交”');
    await page.evaluate("document.getElementById('submit').remove()");
    const twin = await agent('actionable', twins.matches[0].ref, 'click', null, true).then(() => '', (e) => e.message);
    ok(/不重定位/.test(twin), '有孪生控件的 ref 不重定位也不点击');
    ok(await page.evaluate('submits.length') === 0, '没有点击任何东西');

    // 7. secrets are never echoed
    await open('');
    await page.evaluate(`const i = Object.assign(document.createElement('input'), { type: 'password' }); i.setAttribute('aria-label', '登录密码'); document.getElementById('fields').append(i)`);
    const secret = (await write(() => page.evaluate("document.querySelector('#fields input[type=password]').value = 'hunter2-secret'"))).effect;
    ok(!JSON.stringify(secret).includes('hunter2') && secret.changed?.[0]?.masked === true, '密码类控件只报告已变化，不回显');

    // 8. token round: a snapshot read again points at --diff; a diff of a page that was replaced
    // is a re-read the way the last read went; a local change stays a diff
    await page.goto(`${origin}/console?route=instances`);
    const snap = async (opts) => {
      const r = await agent('frameLines', { key: '', prefix: '', remote: [] }, { root: null, viewport: false });
      return agent('snapshotFinish', r.lines, [], opts, '');
    };
    const before = await snap({ interactive: true });
    ok(!/与上次快照相同/.test(before.text), '第一份快照没有重复提示');
    const repeat = await snap({ interactive: true });
    const hint = /\n\[与上次快照相同的行占 (\d+)%（共 (\d+) 行）；操作后只想看变化，用 --diff\]$/.exec(repeat.text);
    facts.repeat = [Number(hint?.[1]), repeat.lines === before.lines];
    ok(hint && facts.repeat[0] === 100 && facts.repeat[1], '同一页再拍一次 -i：末尾提示相同的行占 100%，提示行不计入行数');
    await click(await find({ role: 'menuitem', name: '任务开发', exact: true }));
    await settle();
    const replaced = await snap({ diff: true });
    facts.routeDiff = [replaced.diff, /^\[变化太多，返回完整快照；上次是 -i，这次同样只列可交互元素/.test(replaced.text), /^\+ /m.test(replaced.text), /heading|tablist|目录_/.test(replaced.text)];
    ok(JSON.stringify(facts.routeDiff) === '[false,true,false,false]', `换了路由后 --diff：按 -i 重读，没有 +/- 行，没有非交互文字（${JSON.stringify(facts.routeDiff)}）`);
    await click(await find({ role: 'button', name: '新建任务', exact: true }));
    await settle();
    const local = await snap({ diff: true });
    facts.localDiff = [local.diff, /^\[与上次快照相比：\+\d+ -\d+ 行\]/.test(local.text), /textbox "任务名称"/.test(local.text)];
    ok(JSON.stringify(facts.localDiff) === '[true,true,true]', `打开抽屉后 --diff 仍是 diff，带出新字段（${JSON.stringify(facts.localDiff)}）`);

    // 9. what the snapshot reads of the console task cost on this engine: after each step that
    // changes the page, the whole interactive list again (the measured habit) or the changes
    // (guided). The numbers are printed per engine; the claim is the same on both.
    const snapReads = async (policy) => {
      await page.goto(`${origin}/console?route=instances&p=${policy}`);
      const reads = [await snap({ interactive: true, max: 180 })];
      const after = async (act) => { await act(); await settle(); reads.push(await snap(policy === 'habit' ? { interactive: true, max: 180 } : { diff: true })); };
      await after(async () => click(await find({ role: 'menuitem', name: '任务开发', exact: true })));
      await after(async () => click(await find({ role: 'button', name: '新建任务', exact: true })));
      await after(async () => click(await find({ role: 'combobox', name: '任务类型', exact: true })));
      await after(async () => click(await find({ role: 'combobox', name: '数据来源', exact: true })));
      const tokens = reads.reduce((n, r) => n + estTokens(r.text), 0);
      return { reads: reads.length, tokens: Math.round(tokens), cost: cost(tokens, reads.length) };
    };
    const habit = await snapReads('habit');
    const guided = await snapReads('guided');
    console.log(`    [${engine}] 快照读取：习惯用法 ${habit.reads} 次 ${habit.tokens} token（成本 ${(habit.cost / 1e6).toFixed(2)}M），新用法 ${guided.reads} 次 ${guided.tokens} token（成本 ${(guided.cost / 1e6).toFixed(2)}M）`);
    ok(guided.reads === habit.reads && guided.tokens < habit.tokens * 0.7 && guided.cost < habit.cost, `快照读取：${habit.tokens} → ${guided.tokens} token（少 30% 以上）`);
    return facts;
  } finally {
    await browser.close();
  }
}

const servers = await serveTwo(() => ({ ...formPages(), ...consolePages() }));
let failed = null;
try {
  const pw = await loadPlaywright();
  const engines = ENGINE === 'both' ? ['chromium', 'webkit'] : [ENGINE];
  const all = {};
  for (const engine of engines) {
    console.log(`— ${engine}`);
    all[engine] = await run(pw, engine, servers.A.origin);
  }
  if (engines.length === 2) {
    assert.deepEqual(all.webkit, all.chromium, 'WebKit 与 Chromium 返回的事实一致');
    console.log('  ✓ WebKit 与 Chromium 返回的事实逐项一致');
  }
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  await servers.close();
}
if (failed) process.exit(failed.kind === 'unavailable' ? 3 : 1);

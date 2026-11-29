#!/usr/bin/env node
// OR-026 e2e: ⌃⌘J 「下一个等你处理的 Agent」 across three workspaces, on
// Playwright WebKit (the Mac shell's engine) and Chromium, against a private
// mock (web/dev/mock.mjs).
//
// Fixture: workspaces A, B, C; A and B have two Agents, C one, plus a plain
// terminal in A. c1, a1, a2 start waiting in that order, b1 errors, b2
// finishes unseen. From A's plain terminal the key must focus c1 → a1 → a2 →
// b1 → b2 → c1 (D81: waiting > error > finished unseen; b2 is seen once
// focused and leaves the queue): each press switches the workspace when
// needed and leaves the keyboard in that Agent's terminal, so typed text
// reaches its PTY. A same-workspace jump
// must land within a frame or two; a cross-workspace jump is timed against
// clicking the same Agent's sidebar row. With nothing waiting the key shows a
// short toast and opens no panel.
//
// Unit tests cover the queue order (attention.test.mjs) and the shared key
// (shortcut-conflicts.test.mjs); this script covers what only a real engine
// shows: focus and typing after a workspace switch, frames, and rapid presses.
//
//   node web/dev/e2e-next-attention.mjs [--engine chromium|webkit|both] [--shots <dir>]
//
// WebKit needs the private Playwright/WPE tree (see e2e-webkit.mjs): source
// LOOM_WEBKIT_ENV and set LOOM_PLAYWRIGHT. When it cannot launch, the script
// prints `WebKit 环境不可用：…` and exits 3; it never silently skips.
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { seed } from './seed.mjs';
import { opt, shotsDir, chromePath } from './e2e-args.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const engineArg = argv.includes('--both') ? 'both' : opt(argv, '--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['webkit', 'chromium'] : [engineArg];
if (!ENGINES.every((e) => e === 'webkit' || e === 'chromium')) throw Error(`--engine 需要 webkit|chromium|both，收到 ${engineArg}`);
const SHOTS = shotsDir(argv, path.join(os.tmpdir(), 'loom-next-attention'));
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const tagged = (kind, message) => Object.assign(new Error(message), { kind });
const median = (xs) => { const s = [...xs].sort((a, b) => a - b); return s[Math.floor(s.length / 2)]; };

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
    throw tagged('unavailable', `找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`);
  }
}

async function launch(pw, engine) {
  if (engine === 'webkit') {
    const cache = process.env.PLAYWRIGHT_BROWSERS_PATH || path.join(process.env.REAL_HOME || os.homedir(), '.cache/ms-playwright');
    if (!fs.existsSync(cache) || !fs.readdirSync(cache).some((n) => /^webkit/.test(n))) throw tagged('unavailable', `没有找到 Playwright WebKit（${cache}）`);
    try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); }
    catch (e) { throw tagged('unavailable', `Playwright WebKit 启动失败：${e.message.split('\n')[0]}`); }
  }
  let chrome;
  try { chrome = chromePath(); } catch (e) { throw tagged('unavailable', e.message); }
  return pw.chromium.launch({ executablePath: chrome, headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
}

async function startMock(home) {
  const roots = seed(home);
  const proc = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'pipe'], env: { ...process.env } });
  let out = '', err = '';
  const info = await new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('mock 15s 未就绪')), 15000);
    proc.stdout.on('data', (d) => { out += d; const m = out.match(/LOOM_MOCK (.*)/); if (m) { clearTimeout(timer); resolve(JSON.parse(m[1])); } });
    proc.stderr.on('data', (d) => { err += d; });
    proc.once('exit', (c) => { clearTimeout(timer); reject(new Error(`mock 退出 ${c}: ${err}`)); });
  });
  const base = `http://127.0.0.1:${info.port}`;
  const headers = { Authorization: `Bearer ${info.token}`, 'Content-Type': 'application/json' };
  const api = async (method, route, body) => {
    const r = await fetch(base + route, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await r.text();
    if (!r.ok) throw new Error(`${method} ${route}: ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  const stop = async () => {
    if (proc.exitCode !== null || proc.signalCode !== null) return;
    const exited = new Promise((r) => proc.once('exit', r));
    proc.kill('SIGKILL');
    await Promise.race([exited, sleep(3000)]);
  };
  return { roots, info, api, stop };
}

const results = [];
const timings = {};
async function runEngine(pw, engine) {
  console.log(`\n===== ${engine} =====`);
  const home = fs.mkdtempSync(path.join(os.tmpdir(), `loom-na-${engine}-`));
  let mock = null, browser = null;
  const check = async (name, fn) => {
    try { await fn(); results.push({ engine, name, ok: true }); console.log(`  ✓ ${engine}.${name}`); }
    catch (e) { results.push({ engine, name, ok: false, error: e.message }); console.log(`  ✗ ${engine}.${name}: ${e.message}`); }
  };
  try {
    mock = await startMock(home);
    const { roots, info, api } = mock;
    const { project, workspace: A } = await api('POST', '/api/projects', { name: 'Attn', path: roots.container });
    for (const p of [roots.api, roots.web, roots.tools]) await api('POST', `/api/projects/${project.id}/roots`, { path: p });
    await api('PUT', `/api/workspaces/${A.id}`, { name: 'A', focus: [roots.api] });
    const B = await api('POST', '/api/workspaces', { name: 'B', projectId: project.id });
    await api('PUT', `/api/workspaces/${B.id}`, { focus: [roots.web] });
    const C = await api('POST', '/api/workspaces', { name: 'C', projectId: project.id });
    await api('PUT', `/api/workspaces/${C.id}`, { focus: [roots.tools] });
    const ctx = { [A.id]: 'root:' + roots.api, [B.id]: 'root:' + roots.web, [C.id]: 'root:' + roots.tools };
    const cwd = { [A.id]: roots.api, [B.id]: roots.web, [C.id]: roots.tools };
    const plain = await api('POST', '/api/terminals', { ws: A.id, cwd: roots.api, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'plain', context: ctx[A.id] });
    const agent = async (ws) => {
      const t = await api('POST', '/api/agents', { ws, cwd: cwd[ws], profile: 'claude', context: ctx[ws] });
      const card = (await api('GET', `/api/agents?ws=${encodeURIComponent(ws)}`)).find((a) => a.terminal === t.id);
      if (!card) throw new Error('mock 没有返回 Agent 卡片');
      return { ws, terminal: t.id, run: card.run };
    };
    const a1 = await agent(A.id), a2 = await agent(A.id), b1 = await agent(B.id), b2 = await agent(B.id), c1 = await agent(C.id);
    const names = new Map([[a1.run, 'a1'], [a2.run, 'a2'], [b1.run, 'b1'], [b2.run, 'b2'], [c1.run, 'c1']]);
    // Distinct wait start times, in an order that is not the workspace order.
    for (const [x, state] of [[c1, 'waiting'], [a1, 'waiting'], [a2, 'waiting'], [b1, 'error'], [b2, 'done']]) {
      await api('POST', `/__mock/agents/${x.run}/state`, { state });
      await sleep(30);
    }

    browser = await launch(pw, engine);
    const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    await context.addInitScript(() => {
      try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
    });
    const page = await context.newPage();
    const errors = [];
    page.on('pageerror', (e) => errors.push(String(e)));
    const ev = (js) => page.evaluate(js);
    const until = async (js, what, timeout = 12000) => {
      const end = Date.now() + timeout;
      let last;
      while (Date.now() < end) {
        try { last = await page.evaluate(js); if (last) return last; } catch (e) { last = e.message; }
        await sleep(25);
      }
      throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)?.slice(0, 300)}）`);
    };
    const shot = (name) => page.screenshot({ path: path.join(SHOTS, `${engine}-${name}.png`) }).catch(() => {});
    const focusedTerm = `(document.querySelector('.pane.focused')?.dataset.term ?? null)`;
    // The keyboard is in that terminal's xterm input, ready for typing.
    const typingIn = (id) => `(() => { const pane = document.querySelector('.pane[data-term=${JSON.stringify(id)}]');
      const el = document.activeElement; return !!pane && !!el && pane.contains(el) && !!el.closest('.xterm'); })()`;
    const inputOf = async (id) => (await api('GET', `/__mock/terminals/${id}/input-log`)).data;

    await page.goto(info.url);
    await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
    await until(`__loom.app.wsId === ${JSON.stringify(A.id)}`, '工作区 A');
    await until(`[...__loom.app.agentsByWs.values()].flat().filter((a) => a.state === 'waiting' || a.state === 'error' || (a.state === 'done' && a.unread)).length === 5`, '5 个需要处理的 Agent 摘要');
    await until(`__loom.term.focusTerminal(${JSON.stringify(plain.id)})`, '普通终端挂载');
    await until(typingIn(plain.id), '起点：A 的普通终端有键盘焦点');

    const press = () => page.keyboard.press('Control+Meta+KeyJ');
    const expected = [c1, a1, a2, b1, b2, c1];
    await check('连按 ⌃⌘J 依次聚焦 c1 → a1 → a2 → b1 → b2 → c1（等你 > 出错 > 做完未看），跨工作区切换，焦点可直接输入', async () => {
      const seen = [];
      for (const [i, x] of expected.entries()) {
        await press();
        await until(`__loom.app.wsId === ${JSON.stringify(x.ws)} && ${focusedTerm} === ${JSON.stringify(x.terminal)}`, `第 ${i + 1} 次跳到 ${names.get(x.run)}`);
        await until(typingIn(x.terminal), `${names.get(x.run)} 的终端获得键盘焦点`);
        seen.push(names.get(x.run));
        const word = `na${i}${engine.slice(0, 2)}`;
        await page.keyboard.type(word);
        const end = Date.now() + 5000;
        while (!(await inputOf(x.terminal)).includes(word)) {
          if (Date.now() > end) {
            const scene = await ev(`({ ws: __loom.app.wsId, focused: ${focusedTerm}, typing: ${typingIn(x.terminal)}, active: (document.activeElement?.className || document.activeElement?.tagName || '').toString().slice(0, 60), sock: !!__loom.term.paneOf(${JSON.stringify(x.terminal)})?.sock?.open, screen: (() => { const t = __loom.term.paneOf(${JSON.stringify(x.terminal)})?.term; if (!t) return ''; const b = t.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true).trimEnd() + '|'; return s.slice(-200); })() })`);
            throw new Error(`${names.get(x.run)} 的 PTY 没有收到键入的 ${word}；PTY 输入 ${JSON.stringify((await inputOf(x.terminal)).slice(-80))}；现场 ${JSON.stringify(scene)}`);
          }
          await sleep(25);
        }
        await shot(`${i + 1}-${names.get(x.run)}`);
      }
      if (seen.join() !== 'c1,a1,a2,b1,b2,c1') throw new Error(`顺序错误：${seen.join(' → ')}`);
      if (await ev(`!document.getElementById('overview')?.hidden`)) throw new Error('不应打开总览');
    });

    await check('同工作区跳转在按键后的第一帧内聚焦（a1 → a2）', async () => {
      await ev(`__loom.switchWorkspace(${JSON.stringify(A.id)})`);
      await ev(`__loom.term.focusTerminal(${JSON.stringify(a1.terminal)})`);
      await until(typingIn(a1.terminal), 'a1 有焦点');
      const frames = [];
      for (let n = 0; n < 3; n++) {
        // Frames that began between the key and the moment the keyboard
        // lands in a2's terminal: 0 = before the next frame, 1 = inside the
        // first frame's callbacks (painted in that frame).
        const f = await ev(`new Promise((done) => {
          const pane = document.querySelector('.pane[data-term=${JSON.stringify(a2.terminal)}]');
          let frames = 0, live = true;
          const loop = () => { if (!live) return; frames++; if (frames > 30) { live = false; done(-1); } else requestAnimationFrame(loop); };
          requestAnimationFrame(loop);
          document.addEventListener('focusin', function on(e) {
            if (!pane?.contains(e.target)) return;
            document.removeEventListener('focusin', on, true); live = false; done(frames);
          }, true);
          window.dispatchEvent(new KeyboardEvent('keydown', { key: 'j', code: 'KeyJ', metaKey: true, ctrlKey: true, bubbles: true, cancelable: true }));
        })`);
        frames.push(f);
        await ev(`__loom.term.focusTerminal(${JSON.stringify(a1.terminal)})`);
        await until(typingIn(a1.terminal), 'a1 有焦点');
      }
      timings[`${engine}.sameWsFrames`] = frames;
      if (frames.some((f) => f < 0 || f > 1)) throw new Error(`同工作区跳转没有在下一帧内聚焦：${frames.join('/')}`);
    });

    await check('跨工作区跳转不慢于点击侧栏 Agent 行（a2 → b1）', async () => {
      // Hold only the destination's terminal-list reply. Both inputs revisit
      // the same live panes: focus must precede list confirmation (N4), so
      // network response/refresh timing cannot bias one sample over the other.
      let listGate = null;
      const listRoute = async (route) => {
        if (new URL(route.request().url()).searchParams.get('ws') !== B.id || !listGate) return route.continue();
        await listGate;
        await route.continue();
      };
      await page.route(/\/api\/terminals\?/, listRoute);
      const samples = [];
      const once = async (how) => {
        let release;
        listGate = new Promise((r) => { release = r; });
        try {
          const sample = await ev(`new Promise((done) => requestAnimationFrame(() => {
            const t0 = performance.now(), before = __loom.perf.snapshot();
            const want = ${JSON.stringify(b1.terminal)};
            const fire = ${JSON.stringify(how)} === 'key'
              ? () => window.dispatchEvent(new KeyboardEvent('keydown', { key: 'j', code: 'KeyJ', metaKey: true, ctrlKey: true, bubbles: true, cancelable: true }))
              : () => document.querySelector('.agent-row[data-id="agent:' + want + '"]').click();
            fire();
            requestAnimationFrame(() => {
              const p = document.querySelector('.pane.focused'), after = __loom.perf.snapshot();
              done({ how: ${JSON.stringify(how)}, ms: performance.now() - t0,
                focused: __loom.app.wsId === ${JSON.stringify(B.id)} && p?.dataset.term === want && p.contains(document.activeElement),
                pendingList: __loom.term.workspaceSettling(),
                renders: Object.fromEntries(Object.keys(after).filter(k => k.startsWith('render.')).map(k => [k, after[k] - (before[k] || 0)])) });
            });
          }))`);
          samples.push(sample);
          if (!sample.focused || !sample.pendingList) throw new Error(`${how} 必须在列表待确认的第一帧聚焦 b1：${JSON.stringify(sample)}`);
          return sample.ms;
        } finally {
          release(); listGate = null;
          await until(`!__loom.term.workspaceSettling()`, 'b1 终端列表已确认');
        }
      };
      const back = async () => {
        await ev(`__loom.switchWorkspace(${JSON.stringify(A.id)})`);
        await until(`__loom.term.focusTerminal(${JSON.stringify(a2.terminal)})`, 'a2 挂载');
        await until(typingIn(a2.terminal), 'a2 有焦点');
        await until(`!!document.querySelector('.agent-row[data-id="agent:${b1.terminal}"]') && !__loom.term.workspaceSettling()`, '起点列表已确认且侧栏 b1 行可用');
        await ev(`new Promise(done => requestAnimationFrame(() => requestAnimationFrame(done)))`);
      };
      const key = [], click = [];
      try {
        // Counterbalance order; both inputs start at the same frame boundary.
        for (let n = 0; n < 4; n++) {
          for (const how of n % 2 ? ['click', 'key'] : ['key', 'click']) {
            await back(); (how === 'key' ? key : click).push(await once(how));
          }
        }
      } finally {
        await page.unroute(/\/api\/terminals\?/, listRoute);
        timings[`${engine}.crossWsSamples`] = samples;
      }
      timings[`${engine}.crossWsMs`] = { key: key.map(Math.round), click: click.map(Math.round) };
      if ([...key, ...click].some((t) => t < 0)) throw new Error(`有一次没有聚焦到 b1：key ${key} click ${click}`);
      // Same code path (switchWorkspace + focusTerminal) as the row click; the
      // bound only guards against an added wait, not machine noise.
      if (median(key) > median(click) * 1.5 + 50) throw new Error(`快捷键中位 ${median(key).toFixed(0)} ms，侧栏点击中位 ${median(click).toFixed(0)} ms`);
    });

    await check('快速连按两次：游标在按下时前进，先发起的跳转不抢焦点也不误报', async () => {
      await ev(`__loom.switchWorkspace(${JSON.stringify(A.id)})`);
      await until(`__loom.term.focusTerminal(${JSON.stringify(plain.id)})`, '普通终端挂载');
      await until(typingIn(plain.id), 'A 的普通终端有焦点');
      await ev(`document.querySelectorAll('.toast').forEach((t) => t.remove())`);
      // The last jump was b1, so the next two are c1 (workspace C) and a1 (A).
      await ev(`(() => { for (let n = 0; n < 2; n++) window.dispatchEvent(new KeyboardEvent('keydown', { key: 'j', code: 'KeyJ', metaKey: true, ctrlKey: true, bubbles: true, cancelable: true })); })()`);
      await until(`__loom.app.wsId === ${JSON.stringify(A.id)} && ${focusedTerm} === ${JSON.stringify(a1.terminal)}`, '停在 a1');
      await until(typingIn(a1.terminal), 'a1 有键盘焦点');
      await sleep(800);
      const state = await ev(`({ ws: __loom.app.wsId, term: ${focusedTerm}, toasts: [...document.querySelectorAll('.toast')].map((t) => t.textContent) })`);
      if (state.ws !== A.id || state.term !== a1.terminal) throw new Error(`被先发起的跳转抢走：${JSON.stringify(state)}`);
      if (state.toasts.length) throw new Error(`不应有提示：${state.toasts.join('；')}`);
    });

    // FT62-01: a notification / panel 「打开 Agent」 enters through loom.attention.
    await check('从通知进入等你回答的 Agent：落在它的终端，可直接按键，不打开会话信息（FT62-01）', async () => {
      await ev(`__loom.switchWorkspace(${JSON.stringify(A.id)})`);
      await until(`__loom.term.focusTerminal(${JSON.stringify(plain.id)})`, '普通终端挂载');
      await until(typingIn(plain.id), 'A 的普通终端有焦点');
      await ev(`window.loom.attention({ ...${JSON.stringify({ ws: c1.ws, run: c1.run, terminal: c1.terminal })}, hostID: __loom.activeHostID() })`);
      await until(`__loom.app.wsId === ${JSON.stringify(C.id)} && ${focusedTerm} === ${JSON.stringify(c1.terminal)}`, '切到 c1 的终端');
      await sleep(300); // the session tab, if opened, would take the next frames
      if (!(await ev(typingIn(c1.terminal)))) throw new Error('键盘焦点不在 c1 的终端');
      if (await ev(`__loom.term.allPanes().some((p) => p.kind === 'agent-session' && p.run === ${JSON.stringify(c1.run)})`)) throw new Error('打开了会话信息标签');
      await page.keyboard.type('ok1');
      const end = Date.now() + 5000;
      while (!(await inputOf(c1.terminal)).includes('ok1')) { if (Date.now() > end) throw new Error('c1 的 PTY 没收到按键'); await sleep(25); }
    });

    await check('批完一条后提示「已处理」并能「回到」刚才的终端（FT62-04）', async () => {
      await ev(`__loom.switchWorkspace(${JSON.stringify(A.id)})`);
      await until(`__loom.term.focusTerminal(${JSON.stringify(plain.id)})`, '普通终端挂载');
      await until(typingIn(plain.id), 'A 的普通终端有焦点');
      await ev(`document.querySelectorAll('.toast').forEach((t) => t.remove())`);
      // c1 (workspace C) is the only question; b1 (error) may come first.
      for (const y of [a1, a2]) await api('POST', `/__mock/agents/${y.run}/state`, { state: 'working' });
      await until(`[...__loom.app.agentsByWs.values()].flat().filter((a) => a.state === 'waiting').length === 1`, '只剩 c1 在等');
      const x = c1;
      for (let i = 0; i < 3 && (await ev(focusedTerm)) !== c1.terminal; i++) { await press(); await sleep(400); }
      if (await ev(focusedTerm) !== c1.terminal) throw new Error('没有跳到 c1');
      await until(typingIn(x.terminal), '目标终端有焦点');
      await api('POST', `/__mock/agents/${x.run}/state`, { state: 'working' }); // answered in the terminal
      const toastSel = `[...document.querySelectorAll('.toast')].find((t) => t.textContent.startsWith('已处理'))`;
      await until(`!!${toastSel}`, '「已处理」提示');
      const text = await ev(`${toastSel}.textContent`);
      if (!/还剩 \d+/.test(text) || !text.includes('回到「A」')) throw new Error(`提示内容：${text}`);
      await ev(`${toastSel}.querySelector('.toast-action').click()`);
      await until(`__loom.app.wsId === ${JSON.stringify(A.id)} && ${focusedTerm} === ${JSON.stringify(plain.id)}`, '回到 A 的普通终端');
    });

    await check('没有等你处理的 Agent 时只给短提示，不弹面板', async () => {
      for (const x of [a1, a2, b1, b2, c1]) await api('POST', `/__mock/agents/${x.run}/state`, { state: 'working' });
      await until(`[...__loom.app.agentsByWs.values()].flat().every((a) => a.state === 'working')`, '摘要全部变成运行中');
      const before = await ev(`({ ws: __loom.app.wsId, term: ${focusedTerm} })`);
      await press();
      await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent === '没有等你处理的 Agent')`, '短提示');
      await shot('none');
      const after = await ev(`({ ws: __loom.app.wsId, term: ${focusedTerm}, overview: !document.getElementById('overview')?.hidden, dialog: !!document.querySelector('.dialog, .palette') })`);
      if (after.overview || after.dialog) throw new Error('不应打开总览或对话框');
      if (after.ws !== before.ws || after.term !== before.term) throw new Error(`焦点不应移动：${JSON.stringify(before)} → ${JSON.stringify(after)}`);
    });

    await check('Mac 壳拥有队列时：⌃⌘J 交给壳，壳回的 loom.jump 聚焦目标或提示空队列（D81）', async () => {
      await ev(`__loom.switchWorkspace(${JSON.stringify(A.id)})`);
      await until(`__loom.term.focusTerminal(${JSON.stringify(a2.terminal)})`, 'a2 挂载');
      await until(typingIn(a2.terminal), 'a2 有焦点');
      // The shell's bridge and its caps, as LoomWindow injects them.
      await ev(`(() => { window.__posted = []; window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posted.push(m) } } };
        window.__plainLoom = window.loom; window.loom = { ...window.loom, shell: { build: 1, caps: ['attention.next'] } }; })()`);
      try {
        await press();
        const posted = await until(`window.__posted.find((m) => m.type === 'nextAttention')`, '页面把 ⌃⌘J 交给壳');
        if (posted.current !== a2.run) throw new Error(`current 应是正看着的 a2：${JSON.stringify(posted)}`);
        if (await ev(focusedTerm) !== a2.terminal) throw new Error('壳回话之前焦点不该动');
        await ev(`window.loom.jump({ ...${JSON.stringify({ ws: b1.ws, run: b1.run, terminal: b1.terminal })}, hostID: __loom.activeHostID() })`);
        await until(`__loom.app.wsId === ${JSON.stringify(B.id)} && ${focusedTerm} === ${JSON.stringify(b1.terminal)}`, 'loom.jump 跳到壳选中的 b1');
        await until(typingIn(b1.terminal), 'b1 的终端获得键盘焦点');
        await ev(`document.querySelectorAll('.toast').forEach((t) => t.remove())`);
        await ev(`window.loom.jump(null)`);
        await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent === '没有等你处理的 Agent')`, '壳队列为空时的提示');
      } finally {
        await ev(`(() => { delete window.webkit; window.loom = window.__plainLoom; })()`);
      }
    });

    if (errors.length) results.push({ engine, name: '页面无 JS 错误', ok: false, error: errors.join(' | ').slice(0, 500) });
    else results.push({ engine, name: '页面无 JS 错误', ok: true });
  } finally {
    await browser?.close().catch(() => {});
    await mock?.stop();
    fs.rmSync(home, { recursive: true, force: true });
  }
}

let pw;
try { pw = await loadPlaywright(); }
catch (e) { console.log(`WebKit 环境不可用：${e.message}`); process.exit(3); }
for (const engine of ENGINES) {
  try { await runEngine(pw, engine); }
  catch (e) {
    if (e.kind === 'unavailable') { console.log(`${engine === 'webkit' ? 'WebKit' : 'Chromium'} 环境不可用：${e.message}`); process.exit(3); }
    results.push({ engine, name: 'fixture', ok: false, error: e.stack || e.message });
    console.log(`  ✗ ${engine}.fixture: ${e.message}`);
  }
}
console.log('\ntimings', JSON.stringify(timings));
console.log(`shots: ${SHOTS}`);
const failed = results.filter((r) => !r.ok);
console.log(`${results.length - failed.length}/${results.length} 通过（${ENGINES.join(' + ')}）`);
process.exit(failed.length ? 1 : 0);

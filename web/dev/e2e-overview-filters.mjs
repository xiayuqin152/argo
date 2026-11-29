#!/usr/bin/env node
// OVF E2E: 「总览」 project / state / MR filters against a real private loomd +
// fake extcli (no real Codebase, no request). Covers:
//   - project chips (one per workspace with cards), five state chips and five
//     MR chips (from the sidebar's existing badge batch, no extra read);
//   - faceted hit counts: each chip shows what clicking it would show;
//   - any combination of them plus the text query;
//   - managed cards and a hand-started CLI filter alike;
//   - the choice survives a reload of this window (sessionStorage), 「清除过滤」
//     and Esc clear it, and Tab + Enter/Space toggle chips;
//   - opening the wall and toggling chips issues no Codebase MR request.
// Private HOME/XDG, random loopback port, fake CLI only.
//
//   node web/dev/e2e-overview-filters.mjs [--engine chromium|webkit|both] [--loomd <path>] [--shots <dir>]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { createProjectFixture } from './project-fixture.mjs';
import { startExtRuntime } from './ext-runtime.mjs';
import { launchEngine } from './page-engine.mjs';
import { opt } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!ENGINES.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
const SHOTS = path.resolve(opt(argv, '--shots', '/tmp/argo-verify-1110/feat-overview-filters'));
fs.mkdirSync(SHOTS, { recursive: true });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const runtime = await startExtRuntime(argv);
const { home, roots, fake, info, base: BASE } = runtime;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json', Origin: BASE };
const api = async (method, p, body) => {
  const r = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};

// A branch with an internal remote but no MR at all is the honest 「无 MR」.
const addRemote = (root, repo) => {
  const env = { PATH: safePath(), HOME: home, GIT_CONFIG_NOSYSTEM: '1' };
  const r = spawnSync('git', ['remote', 'add', 'origin', `git@code.example.com:${repo}.git`], { cwd: root, env, encoding: 'utf8' });
  if (r.status !== 0 && !/already exists/.test(r.stderr || '')) throw new Error('git remote add 失败：' + r.stderr);
};

let failed = null;
const errors = [];
try {
  // Fixture: api main/master = merged MR; api feat-billing = open;
  // web main/main = draft; web feat-billing = closed; tools dev = no MR;
  // container is not a repository; the second workspace is unknown (not read).
  fake.patch((s) => {
    const closed = s.mrs.find((m) => m.Number === 12);
    if (!closed) throw new Error('缺少 MR 12');
    closed.Status = 'closed';
    closed.CheckRunSummaryStatus = null;
    s.mrs.push({
      Id: '9010', Number: 20, Status: 'open', SourceBranchName: 'main', TargetBranchName: 'master',
      Title: 'feat(web): 草稿版', CreatedBy: { Id: '1', Username: 'loom', DisplayName: { Content: '织机' } },
      URL: 'https://code.example.com/demo/svc-web/merge_requests/20', TargetRepository: { Path: 'demo/svc-web' },
      CheckRunSummaryStatus: 'passed', ReviewStatus: null, Reviewers: null, Draft: true,
      UpdatedAt: '2026-11-09T08:00:00Z', MergeInProgress: false, MergeError: '', _reviewer: false,
    });
  });
  addRemote(roots.tools, 'demo/svc-tools');
  await runtime.pageApi('POST', '/api/ext/example/switch', { ext: true });

  const FOCUS = [roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools];
  const fixture = (p, body, method) => api(method || 'POST', p, body);
  const wsA = (await createProjectFixture(fixture, 'demo', [roots.container, ...FOCUS], { focus: FOCUS })).id;
  const wsB = (await createProjectFixture(fixture, 'other', [roots.notes], { focus: [roots.notes] })).id;
  // OVF-ALL: a project chip is host + workspace. This page is its own daemon
  // (`self`), so its project keys carry that host.
  const pkey = (wsId) => 'self/' + wsId;

  // Cards appended to GET /api/agents (no ws) and one hand-started CLI in
  // GET /api/terminals: the wall must filter both kinds. States follow
  // internal/agent/state + agentstate.js: waiting, working, done, idle (done
  // without a start time), error, and an unknown state that no chip counts.
  const card = (run, ws, cwd, state, extra = {}) => ({
    run, ws, cwd, terminal: 't-' + run, profile: 'codex', engine: 'codex', title: run, state, stateText: state,
    attention: 1, activity: '', members: [], usage: { context: 0, window: 0, percent: -1, compactions: 0 },
    stateStartedAt: '0001-01-01T00:00:00Z', ...extra,
  });
  const started = new Date(Date.now() - 5 * 60_000).toISOString();
  const fakeAgents = [
    card('ov-merged', wsA, roots.api, 'working', { attention: 1, title: 'api 合并' }),
    card('ov-open', wsA, roots.apiWt, 'waiting', { attention: 5, title: 'api worktree', ask: { text: '继续吗？' }, stateStartedAt: started }),
    card('ov-draft', wsA, roots.web, 'done', { attention: 0, title: 'web 草稿', stateStartedAt: started }),
    card('ov-closed', wsA, roots.webWt, 'done', { attention: 0, title: 'web worktree' }), // 空闲
    card('ov-none', wsA, roots.tools, 'error', { attention: 4, title: 'tools 出错' }),
    card('ov-unknown-mr', wsA, roots.container, 'done', { attention: 0, title: '目录内完成', stateStartedAt: started }),
    card('ov-other', wsB, roots.notes, 'waiting', { attention: 5, title: 'other 等待', ask: { text: '看下？' }, stateStartedAt: started }),
  ];
  const fakeTerminals = [{
    id: 't-manual', ws: wsA, alive: true, context: 'root:' + roots.api, cwd: roots.api, title: '手动 worker',
    unmanaged: { engine: 'codex', state: 'working', cwd: roots.api, title: '手动 worker' },
  }];
  const initSource = `(() => {
    const agents = ${JSON.stringify(fakeAgents)}, terminals = ${JSON.stringify(fakeTerminals)};
    const json = (v) => new Response(JSON.stringify(v), { headers: { 'Content-Type': 'application/json' } });
    const real = window.fetch.bind(window);
    window.__ovFake = { agents, terminals };
    window.fetch = async (u, o) => {
      const s = String(u), method = (o?.method || 'GET').toUpperCase();
      if (method !== 'GET') return real(u, o);
      if (/\\/api\\/agents(\\?|$)/.test(s) && !/[?&]ws=/.test(s)) return json([...(await (await real(u, o)).json()), ...window.__ovFake.agents]);
      if (/\\/api\\/terminals(\\?|$)/.test(s) && !/[?&]ws=/.test(s)) return json([...(await (await real(u, o)).json()), ...window.__ovFake.terminals]);
      return real(u, o);
    };
    localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(wsA))});
  })();`;

  for (const engine of ENGINES) {
    const results = [];
    const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
    const shots = [];
    let browser = null;
    try {
      browser = await launchEngine(engine);
      const page = await browser.connect();
      // The WebKit adapter exposes pageerror only; a thrown page error fails
      // both engines the same way.
      page.on('Runtime.exceptionThrown', (p) => errors.push(`[${engine}] exception: ` + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
      await page.send('Runtime.enable');
      await page.send('Page.enable');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
      await page.send('Page.addScriptToEvaluateOnNewDocument', { source: initSource });
      const ev = (js) => page.evaluate(js);
      const until = async (js, msg, timeout = 20000) => {
        const t0 = Date.now();
        let last;
        while (Date.now() - t0 < timeout) {
          try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
          await sleep(100);
        }
        throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
      };
      const shot = async (name) => {
        const r = await page.send('Page.captureScreenshot', { format: 'png' });
        const file = path.join(SHOTS, `${engine}-${name}.png`);
        fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
        shots.push(file);
        console.log('  📷', file);
      };
      const VK = { Tab: 9, Enter: 13, Escape: 27, ArrowDown: 40, ArrowUp: 38, ArrowLeft: 37, ArrowRight: 39, ' ': 32 };
      async function key(k) {
        const code = k === ' ' ? 'Space' : (/^[a-z]$/i.test(k) ? 'Key' + k.toUpperCase() : k);
        const vk = VK[k] ?? k.toUpperCase().charCodeAt(0);
        const base = { key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: 0 };
        const text = k === 'Enter' ? '\r' : k === ' ' ? ' ' : (k.length === 1 ? k : undefined);
        await page.send('Input.dispatchKeyEvent', { ...base, type: 'keyDown', text });
        await page.send('Input.dispatchKeyEvent', { ...base, type: 'keyUp' });
        await sleep(80);
      }
      const chip = (facet, key) => `document.querySelector('#overview .ov-chip[data-facet="${facet}"][data-key="${key}"]')`;
      const chipCount = (facet, key) => `Number((${chip(facet, key)})?.dataset.count)`;
      const pressed = (facet, key) => `(${chip(facet, key)})?.getAttribute('aria-pressed') === 'true'`;
      const runs = `[...document.querySelectorAll('#overview .ov-card')].map((c) => c.dataset.run).sort()`;
      const click = async (js) => { const done = await ev(`(() => { const e = ${js}; if (!e) return false; e.click(); return true; })()`); if (!done) throw new Error('找不到元素：' + js); await sleep(120); };
      const clear = async () => {
        const has = await ev(`!!document.querySelector('#overview .ov-clear')`);
        if (has) await click(`document.querySelector('#overview .ov-clear')`);
        await sleep(120);
      };
      // The sidebar's badge batch is the only MR source; wait until every
      // focused root has an answer before asserting counts.
      const badgesReady = `(async () => { const m = await import('/js/ext/mr.js');
        const roots = ${JSON.stringify(FOCUS)};
        return roots.every((p) => m.badgeForPath(p) !== null); })()`;

      await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
      await until(`document.documentElement.dataset.ready === '1' && document.documentElement.dataset.ext === 'on'`, '页面就绪且 ext 打开', 30000);
      await until(badgesReady, '徽标批次读到所有聚焦根');
      await until(`__loom.app.workspaces.length >= 2`, '两个工作区');

      await ev(`window.loom.command('overview')`);
      await until(`document.querySelectorAll('#overview .ov-card').length === 8`, '总览显示 8 张卡片（7 托管 + 1 手动）');
      ok(await ev(`!!document.querySelector('#overview .ov-filters')`), '总览有过滤栏');
      ok(await ev(`!!${chip('state', 'waiting')}`), '状态过滤项存在');

      // Facet counts from all eight cards.
      ok(await ev(`${chipCount('project', pkey(wsA))} === 7 && ${chipCount('project', pkey(wsB))} === 1`), '项目计数：demo 7、other 1');
      for (const [s, n] of [['waiting', 2], ['working', 2], ['done', 2], ['idle', 1], ['error', 1]]) {
        ok(await ev(`${chipCount('state', s)} === ${n}`), `状态计数 ${s}=${n}`);
      }
      for (const [m, n] of [['open', 1], ['draft', 1], ['merged', 2], ['closed', 1], ['none', 1]]) {
        ok(await ev(`${chipCount('mr', m)} === ${n}`), `MR 计数 ${m}=${n}`);
      }
      ok(await ev(`!document.querySelector('#overview .ov-clear')`), '没有过滤条件时不显示「清除过滤」');
      await shot('overview');

      // State filter: both waiting cards, including the other workspace.
      await click(chip('state', 'waiting'));
      ok((await ev(runs)).join(',') === 'ov-open,ov-other', '状态=等你回答：只留两张等待卡片');
      ok(await ev(`${pressed('state', 'waiting')}`), '等待 chip 为按下态');
      ok(await ev(`!document.querySelector('[data-run="unmanaged:t-manual"]')`), '手动 Agent 的状态不匹配');
      // Faceted counts keep the text query and the other dimensions only.
      ok(await ev(`${chipCount('project', pkey(wsA))} === 1 && ${chipCount('project', pkey(wsB))} === 1`), '选中状态后项目计数只保留命中数');

      // Project + state: only the api worktree card.
      await click(chip('project', pkey(wsA)));
      ok((await ev(runs)).join(',') === 'ov-open', '项目=demo 且状态=等你回答：只剩一张');
      ok(await ev(`${chipCount('mr', 'open')} === 1 && ${chipCount('mr', 'merged')} === 0`), '项目+状态后 MR 计数只剩 open=1');

      // MR on top: still the same card, but all three conditions now apply.
      await click(chip('mr', 'open'));
      ok((await ev(runs)).join(',') === 'ov-open', '项目+状态+MR=进行中：仍只剩这张');
      ok(await ev(`${pressed('project', pkey(wsA))} && ${pressed('state', 'waiting')} && ${pressed('mr', 'open')}`), '三个过滤项都处于按下态');
      ok(await ev(`!!document.querySelector('#overview .ov-clear')`), '有过滤条件时出现「清除过滤」');
      await shot('filtered');

      // Text query combines with the structured ones.
      await ev(`(() => { const i = document.querySelector('#overview .ov-filter'); i.focus(); })()`);
      await key('z');
      await until(`document.querySelectorAll('#overview .ov-card').length === 0`, '搜索叠加后没有卡片');
      ok(await ev(`document.querySelector('#overview .ov-empty h3').textContent.includes('没有匹配')`), '空状态说明搜索没有命中');
      await clear();
      ok((await ev(runs)).length === 8, '清除过滤后恢复全部 8 张卡片');
      ok(await ev(`!document.querySelector('#overview .ov-chip[aria-pressed="true"]')`), '清除后所有 chip 恢复未选');

      // A hand-started CLI participates: 运行中 includes it.
      await click(chip('state', 'working'));
      ok((await ev(runs)).includes('unmanaged:t-manual'), '状态=运行中：手动启动的 Agent 也参与过滤');
      ok((await ev(runs)).includes('ov-merged'), '状态=运行中：托管的运行中卡片也在');
      await clear();

      // Keyboard: Tab reaches a chip and Enter/Space toggle it.
      await ev(`document.querySelector('#overview').focus()`);
      let landed = false;
      for (let i = 0; i < 20 && !landed; i++) { await key('Tab'); landed = await ev(`document.activeElement?.classList?.contains('ov-chip')`); }
      ok(landed, 'Tab 能走到过滤 chip 上');
      const focused = await ev(`({ facet: document.activeElement.dataset.facet, key: document.activeElement.dataset.key })`);
      const before = await ev(`${pressed(focused.facet, focused.key)}`);
      await key('Enter');
      ok((await ev(`${pressed(focused.facet, focused.key)}`)) !== before, 'Enter 切换 chip');
      await key(' ');
      ok((await ev(`${pressed(focused.facet, focused.key)}`)) === before, '空格再切回');
      ok((await ev(`document.querySelectorAll('#overview .ov-card').length`)) === 8, '键盘切换 cancellation 后恢复全部卡片');
      await clear();

      // Reload keeps the choice in this window (sessionStorage), not the text.
      await click(chip('state', 'waiting'));
      await click(chip('project', pkey(wsA)));
      ok(await ev(`JSON.parse(sessionStorage.getItem('loom.overview.filters')).states[0] === 'waiting'`), '过滤条件写入本窗口的 sessionStorage');
      await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
      await until(`document.documentElement.dataset.ready === '1'`, '重载后页面就绪', 30000);
      await until(badgesReady, '重载后徽标批次读到所有聚焦根');
      await until(`document.querySelector('#overview')?.hidden === true`, '重载后总览是关着的');
      await ev(`window.loom.command('overview')`);
      await until(`document.querySelectorAll('#overview .ov-card').length === 1`, '重载后过滤条件仍生效');
      ok(await ev(`${pressed('state', 'waiting')} && ${pressed('project', pkey(wsA))}`), '重载后 chip 仍为按下态');
      ok((await ev(runs)).join(',') === 'ov-open', '重载后仍只剩匹配的一张卡片');
      ok(await ev(`document.querySelector('#overview .ov-filter').value === ''`), '文本搜索不跨重载保留');
      await shot('reloaded-filtered');

      // Esc clears the structured chips before it closes the wall.
      await ev(`document.querySelector('#overview .ov-filter').blur(); document.querySelector('#overview').focus()`);
      await key('Escape');
      ok((await ev(runs)).length === 8, '第一次 Esc 清除结构化过滤');
      ok(await ev(`!document.querySelector('#overview').hidden`), '清除过滤后总览仍打开');
      await key('Escape');
      ok(await ev(`document.querySelector('#overview').hidden`), '第二次 Esc 关闭总览');

      // The wall reuses the sidebar's badge data: opening it and switching
      // filters must not add Codebase MR reads.
      const mrCalls = () => fake.calls().filter((a) => a.join(' ').includes('codebase mr list') || a.join(' ').includes('codebase checks list')).length;
      // Let the reload's debounced badge refreshes settle first: the page's
      // own workspace/git events may still be reading.
      for (let quiet = 0, last = -1; quiet < 6;) { const n = mrCalls(); if (n === last) quiet++; else { quiet = 0; last = n; } await sleep(500); }
      const c0 = mrCalls();
      await ev(`window.loom.command('overview')`);
      await until(`document.querySelectorAll('#overview .ov-card').length === 8`, '再次打开总览');
      await click(chip('state', 'done'));
      await click(chip('mr', 'merged'));
      await sleep(1200);
      ok(mrCalls() === c0, '打开总览和切换过滤没有新增 Codebase 请求');
      await clear();
      await shot('after-clear');
    } finally {
      await browser?.close?.();
    }
    console.log(`  ✓ ${engine}：${results.length} 项断言`);
  }
  if (errors.length) throw new Error('页面错误：\n' + errors.join('\n'));
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  await runtime.close();
  const real = errors.filter((e) => !/status of 404/.test(e));
  if (real.length) { failed ||= new Error('页面错误：\n' + real.join('\n')); console.error(real.join('\n')); }
  console.log(failed ? 'E2E（总览过滤）失败' : 'E2E（总览过滤）通过');
  process.exit(failed ? 1 : 0);
}

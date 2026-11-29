#!/usr/bin/env node
// OVF-ALL E2E: 「总览」 当前主机 / 全部主机 with the real page and a private
// loomd. The page's own daemon is a `serve --local` router; `/api/hosts` is
// answered with two registered-looking hosts, one online and one offline, and
// every host-prefixed read is served from this script (no second daemon, no
// real Codebase). Covers:
//   - 当前主机 is the default and shows only this host's cards (unchanged);
//   - 全部主机 aggregates the online hosts concurrently, and the same run id
//     (and the same workspace id) on two hosts stays two distinct cards;
//   - the offline host gets its own row with the reason and is never asked for
//     anything, while the online hosts' cards stay;
//   - the 主机 facet filters the wall; project keys are host-scoped;
//   - a response from an older request generation is dropped (the refresh
//     button starts a newer generation while the remote answer is held);
//   - 「打断」 on a remote card POSTs through /api/hosts/<id>/… (the card's own
//     host), never to the focused host;
//   - clicking a remote card moves the page to that host first (activeHostID).
// Private HOME/XDG, random loopback ports, fake CLIs only.
//
//   node web/dev/e2e-overview-hosts.mjs [--engine chromium|webkit|both] [--loomd <path>] [--shots <dir>]
import fs from 'node:fs';
import path from 'node:path';
import { createFixture } from './multihost-fixture.mjs';
import { launchEngine } from './page-engine.mjs';
import { loomdBinary, shotsDir, opt, recordOwned, trackTestEnv } from './e2e-args.mjs';
import { startupDiagnosticsSource, startupSnapshot } from './startup-diagnostics.mjs';

const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!ENGINES.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
const binary = loomdBinary(argv);
const SHOTS = shotsDir(argv, '/tmp/loom-overview-hosts');
const { runtime: fixtureRoot, ok, wait, envFor, startHost, project, cleanup, token } = createFixture({ binary, out: SHOTS });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// Logical ids for the two mocked hosts; UUID-shaped like the shell's.
const REMOTE = '22222222-2222-4222-8222-222222222222';
const OFFLINE = '33333333-3333-4333-8333-333333333333';
const REMOTE_DIR = '/srv/remote/demo';
const DUP = 'dup';
const failures = [];

function initSource({ localWs, remoteWs, localTitle, remoteTitle }) {
  return `(() => {
    const REMOTE = ${JSON.stringify(REMOTE)};
    const OFFLINE = ${JSON.stringify(OFFLINE)};
    const LOCAL_WS = ${JSON.stringify(localWs)};
    const REMOTE_WS = ${JSON.stringify(remoteWs)};
    const remoteWorkspace = { id: REMOTE_WS, name: 'demo', projectId: 'remote-project', status: 'todo', roots: [{ path: ${JSON.stringify(REMOTE_DIR)}, name: 'demo' }] };
    const remoteProject = { id: 'remote-project', name: 'demo', roots: [${JSON.stringify(REMOTE_DIR)}], path: ${JSON.stringify(REMOTE_DIR)} };
    const card = (host, run, ws, terminal, title, cwd) => ({
      run, ws, cwd, terminal, profile: 'codex', engine: 'codex', title, state: 'working', stateText: '运行中',
      attention: 1, activity: 'npm test', members: [],
      usage: { context: 1200, window: 200000, percent: 1, compactions: 0 },
      stateStartedAt: new Date(Date.now() - 60000).toISOString(), host,
    });
    const localCard = card('self', ${JSON.stringify(DUP)}, LOCAL_WS, 't-local', ${JSON.stringify(localTitle)}, ${JSON.stringify('/tmp/local/demo')});
    const remoteCard = card(REMOTE, ${JSON.stringify(DUP)}, REMOTE_WS, 't-remote', ${JSON.stringify(remoteTitle)}, ${JSON.stringify(REMOTE_DIR)});
    const log = window.__ovHostLog = { calls: [], offlineHits: 0, remoteAgentCalls: 0, remoteStatusWrites: [], localStatusWrites: 0 };
    window.__remoteReleases = [];
    window.__holdRemote = 0;
    const json = (v, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });
    const real = window.fetch.bind(window);
    const pathOf = (u) => { const s = String(u); try { return new URL(s, location.origin).pathname + new URL(s, location.origin).search; } catch { return s; } };
    window.fetch = async (u, o) => {
      const p = pathOf(u);
      const method = (o?.method || 'GET').toUpperCase();
      log.calls.push(method + ' ' + p);
      // The router: one online remote and one offline host. The page's own
      // daemon is added by the page itself.
      if (p === '/api/hosts') return json([
        { id: REMOTE, name: '远程 B', kind: 'remote', state: 'online', capabilities: [] },
        { id: OFFLINE, name: '离线 C', kind: 'remote', state: 'offline', capabilities: [] },
      ]);
      if (p.startsWith('/api/hosts/' + OFFLINE + '/')) { log.offlineHits++; return new Response('{}', { status: 503 }); }
      if (p.startsWith('/api/hosts/' + REMOTE + '/')) {
        const rest = p.slice(('/api/hosts/' + REMOTE).length);
        if (method === 'GET' && /^\\/agents(\\?|$)/.test(rest)) {
          if (/[?&]ws=/.test(rest)) return json([]);
          log.remoteAgentCalls++;
          if (window.__holdRemote > 0) {
            window.__holdRemote--;
            return new Promise((resolve) => window.__remoteReleases.push((payload) => resolve(json(payload))));
          }
          return json(window.__remotePayload || [remoteCard]);
        }
        if (method === 'GET' && /^\\/terminals(\\?|$)/.test(rest)) return json([]);
        if (method === 'GET' && /^\\/health(\\?|$)/.test(rest)) return json({ home: '/home/remote', capabilities: [], timezone: 'UTC' });
        if (method === 'GET' && /^\\/timezone(\\?|$)/.test(rest)) return json({ timezone: 'UTC' });
        if (method === 'GET' && /^\\/workspaces(\\?|$)/.test(rest)) return json([remoteWorkspace]);
        if (method === 'GET' && /^\\/projects(\\?|$)/.test(rest)) return json([remoteProject]);
        // After the page moves to the mocked host its file explorer and repo
        // menu read these; empty shapes keep the page from reporting errors.
        if (method === 'GET' && /^\\/files\\/tree(\\?|$)/.test(rest)) return json({ items: [] });
        if (method === 'GET' && /^\\/browse(\\?|$)/.test(rest)) return json([]);
        if (method === 'POST' && /^\\/agents\\/[^/]+\\/interrupt$/.test(rest)) { log.remoteInterrupts = (log.remoteInterrupts || 0) + 1; return json({ sent: true, stopped: true }); }
        if (method === 'PUT' && /^\\/workspaces\\/[^/]+\\/status$/.test(rest)) {
          const body = JSON.parse(o.body || '{}');
          log.remoteStatusWrites.push(p);
          remoteWorkspace.status = body.status || '';
          return json({ ...remoteWorkspace });
        }
        if (method !== 'GET') return json({});
        return json({});
      }
      // This host's wall reads. Other page requests (workspaces, health, the
      // focused workspace's terminals) keep going to the real daemon.
      if (method === 'GET' && /^\\/api\\/agents(\\?|$)/.test(p) && !/[?&]ws=/.test(p)) return json([localCard]);
      if (method === 'GET' && /^\\/api\\/terminals(\\?|$)/.test(p) && !/[?&]ws=/.test(p)) return json([]);
      if (method === 'POST' && /^\\/api\\/agents\\/[^/]+\\/interrupt$/.test(p)) { log.localInterrupts = (log.localInterrupts || 0) + 1; return json({ sent: true, stopped: true }); }
      if (method === 'PUT' && /^\\/api\\/workspaces\\/[^/]+\\/status$/.test(p)) log.localStatusWrites++;
      return real(u, o);
    };
    try { sessionStorage.removeItem('loom.overview.filters'); sessionStorage.removeItem('loom.overview.hostScope'); } catch {}
    try { localStorage.setItem('loom.lastWs', JSON.stringify(LOCAL_WS)); } catch {}
    // A cached catalog for the offline host: its workspace must stay out of
    // the board's lanes and be explained by the host row instead.
    try {
      localStorage.setItem('loom.hostCatalog.' + OFFLINE, JSON.stringify({
        v: 1, hostID: OFFLINE, fetchedAt: Date.now(),
        projects: [{ id: 'offline-project', name: '离线项目', roots: [] }],
        workspaces: [{ id: 'offline-ws', name: '离线工作区', projectId: 'offline-project', status: 'todo', roots: [] }],
      }));
    } catch {}
  })();`;
}

let runtime = null;
try {
  const local = envFor('local');
  local.token = token('a');
  local.env.GOMAXPROCS = '4';
  trackTestEnv(local.env, { root: fixtureRoot });
  await startHost(local, { local: true });
  runtime = local;
  const made = await project(local, 'demo', path.join(local.work, 'demo'));
  const localWs = made.workspace.id;
  fs.writeFileSync(path.join(SHOTS, 'fixture.json'), JSON.stringify({
    gomaxprocs: local.env.GOMAXPROCS,
    paths: Object.fromEntries(['HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_STATE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR'].map((key) => [key, local.env[key]])),
    socket: path.join(local.env.XDG_STATE_HOME, 'loom/ptyd-v1.sock'),
    processes: [...recordOwned(local.env).values()],
  }, null, 2));
  // The mocked remote reports the SAME workspace id: identity must be host + id.
  const remoteWs = localWs;

  const results = [];
  const check = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };

  for (const engine of ENGINES) {
    console.log(`— ${engine} —`);
    results.length = 0;
    const browser = await launchEngine(engine);
    const pageErrors = [];
    let page;
    try {
      page = await browser.connect();
      page.on('Runtime.exceptionThrown', (p) => pageErrors.push(p.exceptionDetails?.exception?.description || p.exceptionDetails?.text || 'exception'));
      await page.send('Runtime.enable');
      await page.send('Page.enable');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
      await page.send('Page.addScriptToEvaluateOnNewDocument', { source: initSource({ localWs, remoteWs, localTitle: '本机 dup', remoteTitle: '远程 dup' }) + '\n' + startupDiagnosticsSource });
      const ev = (js) => page.evaluate(js);
      const until = async (js, msg, timeout = 25000) => {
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
        fs.writeFileSync(path.join(SHOTS, `${engine}-${name}.png`), Buffer.from(r.data, 'base64'));
      };

      await page.send('Page.navigate', { url: `${local.base}/?t=${local.token}` });
      await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
      fs.writeFileSync(path.join(SHOTS, `${engine}-startup.json`), JSON.stringify(await startupSnapshot(page, { pageErrors }), null, 2));
      await until(`__loom.hostDirectory().list().length === 3`, '宿主目录包含本机、远程 B 与离线 C');
      check(await ev(`__loom.activeHostID() === 'self'`), '默认在本机');

      const openWall = async () => {
        if (await ev(`document.querySelector('#overview')?.hidden !== false`)) await ev(`window.loom.command('overview')`);
        await sleep(200);
      };
      const cards = `[...document.querySelectorAll('#overview .ov-card')].map((c) => ({ run: c.dataset.run, host: c.dataset.host, title: c.querySelector('.ov-card-title')?.textContent || '' }))`;
      const scope = `document.querySelector('#overview select.ov-scope')`;
      const setScope = async (value) => {
        await ev(`(() => { const s = document.querySelector('#overview select.ov-scope'); s.value = ${JSON.stringify(value)}; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
        await sleep(150);
      };
      const chip = (facet, key) => `document.querySelector('#overview .ov-chip[data-facet="${facet}"][data-key="${key}"]')`;

      // ---- 1. the default: this host only, exactly as before ----
      await openWall();
      await until(`document.querySelectorAll('#overview .ov-card').length === 1`, '当前主机总览有一张本机卡片');
      check(await ev(`!!${scope}`) && await ev(`!${scope}.hidden`), '有多台主机时出现主机范围选择');
      check(await ev(`${scope}.value === 'current'`), '主机范围默认是当前主机');
      let list = await ev(cards);
      check(list.length === 1 && list[0].host === 'self' && list[0].run === DUP, '当前主机只显示本机卡片（行为不变）');
      check(!(await ev(`!!document.querySelector('#overview .ov-chip[data-facet="host"]')`)), '当前主机下没有主机过滤 chip');
      await shot('current-host');

      // ---- 2. 全部主机: concurrent aggregation, same run id twice ----
      await setScope('all');
      await until(`document.querySelectorAll('#overview .ov-card').length === 2`, '全部主机显示两张卡片');
      list = await ev(cards);
      check(list.filter((c) => c.run === DUP).length === 2, '两台主机返回同一个 run id，仍是两张卡片');
      check(new Set(list.map((c) => c.host)).size === 2 && list.some((c) => c.host === 'self') && list.some((c) => c.host === REMOTE), '卡片带各自的主机身份');
      check(list.some((c) => c.title === '远程 dup') && list.some((c) => c.title === '本机 dup'), '两张卡片的内容各自来自自己的主机');
      check(await ev(`document.querySelector('#overview .ov-host-row[data-host="${OFFLINE}"] .ov-host-reason')?.textContent.includes('离线')`), '离线主机单独一行写明原因');
      check(await ev(`__ovHostLog.offlineHits === 0`), '离线主机没有被请求过');
      check(await ev(`__ovHostLog.calls.filter((c) => c.startsWith('GET /api/hosts/${REMOTE}/agents')).length >= 1`), '在线远程通过 /api/hosts/<id>/ 路由聚合');
      await shot('all-hosts');

      // ---- 3. the host facet; project keys are host-scoped ----
      check(await ev(`!!${chip('host', REMOTE)} && !!${chip('host', 'self')}`), '主机过滤 chip 同时列出本机与远程');
      const projectChips = `[...document.querySelectorAll('#overview .ov-chip[data-facet="project"]')]`;
      const projects = await ev(`${projectChips}.map((c) => c.dataset.key)`);
      check(projects.length === 2 && projects.some((k) => k.startsWith('self')) && projects.some((k) => k.startsWith(REMOTE)), '相同 workspace id 在两个主机上是两个项目 chip');
      await ev(`${chip('host', REMOTE)}.click()`);
      await sleep(150);
      list = await ev(cards);
      check(list.length === 1 && list[0].host === REMOTE, '主机过滤只留远程卡片');
      check(await ev(`${chip('state', 'working')}?.dataset.count === '1'`), '主机过滤下状态计数只算该主机');
      await ev(`document.querySelector('#overview .ov-clear')?.click()`);
      await sleep(150);
      check((await ev(cards)).length === 2, '清除过滤后恢复全部卡片');

      // ---- 4. a late response from an older generation is dropped ----
      const refresh = `document.querySelector('#overview .ov-head button[aria-label="刷新总览"]')`;
      await ev(`__holdRemote = 2; __remoteReleases = []`);
      await ev(`${refresh}.click()`);
      await until(`__remoteReleases.length === 1`, '第一代请求被挂起');
      await ev(`${refresh}.click()`); // newer generation while the first is in flight
      await sleep(150);
      await ev(`__remoteReleases.shift()([{ run: 'stale-run', host: '${REMOTE}', ws: '${remoteWs}', terminal: 't-stale', profile: 'codex', engine: 'codex', title: '迟到的旧结果', state: 'working', attention: 1, usage: { context: 0, window: 0, percent: -1, compactions: 0 }, stateStartedAt: new Date().toISOString() }])`);
      await until(`__remoteReleases.length === 1`, '刷新后的新一代请求被挂起');
      await sleep(400);
      check(await ev(`!document.querySelector('#overview .ov-card[data-run="stale-run"]')`), '旧代次响应被丢弃，没有画出迟到卡片');
      await ev(`__remoteReleases.shift()([{ run: '${DUP}', host: '${REMOTE}', ws: '${remoteWs}', terminal: 't-remote', profile: 'codex', engine: 'codex', title: '远程 fresh', state: 'working', attention: 1, usage: { context: 0, window: 0, percent: -1, compactions: 0 }, stateStartedAt: new Date().toISOString() }])`);
      await until(`[...document.querySelectorAll('#overview .ov-card')].some((c) => c.dataset.host === '${REMOTE}' && c.querySelector('.ov-card-title')?.textContent === '远程 fresh')`, '最新一代响应正常落地');
      check((await ev(cards)).length === 2, '迟到响应没有清空其他主机的数据');

      // ---- 5. the workspace board in 全部主机: host + ws identity and writes ----
      await ev(`document.querySelector('#overview .ov-view[data-view="board"]').click()`);
      await until(`document.querySelectorAll('#overview .ov-ws-card').length === 2`, '看板显示两台主机的两个工作区');
      const boardCard = (host) => `document.querySelector('#overview .ov-ws-card[data-host="${host}"][data-ws="${localWs}"]')`;
      const board = await ev(`[...document.querySelectorAll('#overview .ov-ws-card')].map((c) => ({ ws: c.dataset.ws, host: c.dataset.host, status: c.dataset.status }))`);
      check(board.filter((c) => c.ws === localWs).length === 2 && new Set(board.map((c) => c.host)).size === 2, '相同 workspace id 在两台主机上是两张看板卡片');
      check(!(await ev(`!!document.querySelector('#overview .ov-ws-card[data-host="${OFFLINE}"]')`)), '离线主机的工作区不出现在 lane 里');
      check(await ev(`document.querySelector('#overview .ov-host-row[data-host="${OFFLINE}"] .ov-host-reason')?.textContent.includes('离线')`), '离线主机只在主机错误行说明');
      check(await ev(`document.querySelectorAll('#overview .ov-lane').length === 5`), '五个 lane 都在');
      check(await ev(`${boardCard(REMOTE)}?.dataset.status === 'todo'`), '远程工作区带自己的初始人工状态');

      // The host choice and the manual-status filter stack on the board.
      await ev(`document.querySelector('#overview .ov-chip[data-facet="workspace-status"][data-key="todo"]').click()`);
      await sleep(150);
      check(await ev(`document.querySelectorAll('#overview .ov-ws-card').length === 1 && !!${boardCard(REMOTE)}`), '人工状态=待办只剩远程工作区');
      await ev(`document.querySelector('#overview .ov-chip[data-facet="host"][data-key="self"]').click()`);
      await sleep(150);
      check(await ev(`document.querySelectorAll('#overview .ov-ws-card').length === 0`), '状态过滤叠加主机=self：没有工作区');
      await ev(`document.querySelector('#overview .ov-clear').click()`);
      await sleep(150);
      check(await ev(`document.querySelectorAll('#overview .ov-ws-card').length === 2`), '清除过滤后看板恢复两个工作区');

      // The native select is the keyboard alternative to dragging; it must
      // write to the card's own host.
      await ev(`(() => { const s = ${boardCard(REMOTE)}.querySelector('.ov-ws-status'); s.value = 'in-review'; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
      await until(`${boardCard(REMOTE)}?.dataset.status === 'in-review'`, '远程卡片人工状态改为待审');
      check(await ev(`__ovHostLog.remoteStatusWrites.length === 1 && __ovHostLog.remoteStatusWrites[0].startsWith('/api/hosts/${REMOTE}/workspaces/')`), '状态修改 PUT 发到卡片所属主机');
      check(await ev(`__ovHostLog.localStatusWrites === 0`), '状态修改没有发到当前主机');

      // Dragging the remote card to another lane writes to that same host.
      await ev(`(() => {
        const card = ${boardCard(REMOTE)};
        const lane = document.querySelector('#overview .ov-lane[data-status="completed"]');
        const dt = new DataTransfer();
        card.dispatchEvent(new DragEvent('dragstart', { bubbles: true, cancelable: true, dataTransfer: dt }));
        lane.dispatchEvent(new DragEvent('dragover', { bubbles: true, cancelable: true, dataTransfer: dt }));
        lane.dispatchEvent(new DragEvent('drop', { bubbles: true, cancelable: true, dataTransfer: dt }));
        card.dispatchEvent(new DragEvent('dragend', { bubbles: true, dataTransfer: dt }));
        return true;
      })()`);
      await until(`${boardCard(REMOTE)}?.dataset.status === 'completed'`, '拖拽把远程卡片移到已完成');
      check(await ev(`__ovHostLog.remoteStatusWrites.length === 2`), '拖拽换 lane 也发到远程主机');
      await shot('board-all-hosts');

      // Back to the Agent wall for the remaining sections.
      await ev(`document.querySelector('#overview .ov-view[data-view="agents"]').click()`);
      await until(`document.querySelectorAll('#overview .ov-card').length === 2`, '切回 Agent 卡片墙');

      // ---- 6. a card action writes to the card's own host ----
      await ev(`document.querySelector('#overview .ov-card[data-host="${REMOTE}"][data-run="${DUP}"]').parentElement.querySelector('.ov-stop').click()`);
      await sleep(300);
      check(await ev(`__ovHostLog.remoteInterrupts === 1`), '远程卡片的「打断」发到 /api/hosts/<远程>/agents/dup/interrupt');
      check(await ev(`!__ovHostLog.localInterrupts`), '它有 host 身份，没有被发到当前主机');

      // ---- 7. opening a remote card moves the page to that host ----
      await ev(`document.querySelector('#overview .ov-card[data-host="${REMOTE}"][data-run="${DUP}"]').click()`);
      await until(`__loom.activeHostID() === '${REMOTE}'`, '点击远程卡片先切到目标主机');
      check(await ev(`__ovHostLog.calls.some((c) => c.startsWith('GET /api/hosts/${REMOTE}/workspaces'))`), '切换后在该主机上读取工作区');
      check(await ev(`document.querySelector('#overview').hidden === true`), '切到目标主机后总览关闭');
      await sleep(300);
      await shot('moved-to-remote');
      check(await ev(`__loom.app.wsId === ${JSON.stringify(localWs)}`), '目标主机上的同 id 工作区被打开');
    } catch (error) {
      if (page) fs.writeFileSync(path.join(SHOTS, `${engine}-startup-failure.json`), JSON.stringify(await startupSnapshot(page, { error, pageErrors }), null, 2));
      throw error;
    } finally {
      await browser?.close?.();
    }
    if (pageErrors.length) throw new Error(`页面错误（${engine}）：\n` + pageErrors.join('\n'));
    console.log(`  ✓ ${engine}：${results.length} 项断言`);
  }
  console.log('E2E（总览全部主机）通过');
} catch (e) {
  failures.push(e);
  console.error('✗', e.message);
} finally {
  await cleanup();
  process.exitCode = failures.length ? 1 : 0;
}

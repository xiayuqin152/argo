#!/usr/bin/env node
// Machine monitor (U164) and the status bar's one machine item (D71) on
// Chromium and WebKit against the dev mock (web/dev/mock.mjs, mock-extra's
// /api/host/* fixture):
//   - the bar has one machine item (CPU%), none of the OR-027 numbers, a
//     one-line hover summary, --status-bad past the threshold;
//   - clicking it shows the frame in the same task (< 1 frame) and data after
//     one metrics request; 6 KPI cards, 2×2 charts, no tab bar (one tab);
//   - hover crosshair + readout (time and every series), keyboard readout;
//   - the 5 s refresh asks only for newer points, the DOM does not grow, Esc
//     closes and no request follows;
//   - narrow windows (900/720 px) keep the item and the Agent item whole;
//   - inside an emulated Mac shell the monitor switches to another host,
//     read through the shell bridge (hostMetrics), with 「不支持」 fields.
// Screenshots per engine in --shots.
//
//   node web/dev/e2e-hostmon.mjs [--engine chromium|webkit|both] [--shots <dir>]
// Default chromium (the run-e2e mock suite). WebKit: source
// /tmp/mac_perf-wk/wk-env.sh, LOOM_PLAYWRIGHT=…/playwright-core/index.mjs, --engine both.
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { seed } from './seed.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = path.resolve(opt('--shots', '/tmp/loom-hostmon-e2e'));
const ENGINES = opt('--engine', 'chromium') === 'both' ? ['chromium', 'webkit'] : [opt('--engine', 'chromium')];
fs.mkdirSync(SHOTS, { recursive: true });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function loadPlaywright() {
  for (const c of [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean)) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw new Error('找不到 playwright-core（设置 LOOM_PLAYWRIGHT）');
}

function chromePath() {
  const home = process.env.REAL_HOME || os.homedir();
  const found = process.env.LOOM_CHROME || path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell');
  if (!fs.existsSync(found)) throw new Error('LOOM_CHROME 没有指向 Chromium');
  return found;
}

async function launch(pw, engine) {
  if (engine === 'webkit') {
    try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); }
    catch (e) { console.error(`WebKit 环境不可用：${e.message.split('\n')[0]}`); process.exit(3); }
  }
  return pw.chromium.launch({ headless: true, executablePath: chromePath(), args: ['--no-sandbox'] });
}

async function startMock() {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-hostmon-home-'));
  const roots = seed(home);
  const proc = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
  const info = await new Promise((resolve, reject) => {
    let out = '';
    const timer = setTimeout(() => reject(new Error('mock 15s 未就绪')), 15000);
    proc.stdout.on('data', (d) => { out += d; const m = out.match(/LOOM_MOCK (.*)/); if (m) { clearTimeout(timer); resolve(JSON.parse(m[1])); } });
    proc.once('exit', (c) => reject(new Error('mock 退出 ' + c)));
  });
  const base = `http://127.0.0.1:${info.port}`;
  const headers = { Authorization: `Bearer ${info.token}`, 'Content-Type': 'application/json' };
  const api = async (method, route, body) => {
    const r = await fetch(base + route, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
    if (!r.ok) throw new Error(`${method} ${route}: ${r.status}`);
    return r.json();
  };
  return {
    info, api, roots,
    stop: () => { proc.kill('SIGKILL'); fs.rmSync(home, { recursive: true, force: true }); },
  };
}

const results = [];
async function runEngine(pw, engine) {
  const mock = await startMock();
  const browser = await launch(pw, engine);
  const dir = path.join(SHOTS, engine);
  fs.mkdirSync(dir, { recursive: true });
  let shotN = 0;
  try {
    // ---------- plain browser: this page's own loomd ----------
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2 });
    const page = await ctx.newPage();
    const errors = [];
    page.on('pageerror', (e) => errors.push(String(e)));
    // WebKit logs a socket closed while connecting (a workspace switch) as an error; other scripts filter it too.
    page.on('console', (m) => { if (m.type() === 'error' && !/WebSocket connection to .* failed: WebSocket is closed before the connection is established/.test(m.text())) errors.push('console: ' + m.text()); });
    const ev = (fn, arg) => page.evaluate(fn, arg);
    const until = async (fn, what, arg, timeout = 12000) => {
      const end = Date.now() + timeout;
      let last;
      while (Date.now() < end) {
        try { last = await page.evaluate(fn, arg); if (last) return last; } catch (e) { last = e.message; }
        await sleep(50);
      }
      throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)?.slice(0, 300)}）`);
    };
    const check = async (name, fn) => {
      try { await fn(); results.push({ engine, name, ok: true }); console.log(`  ✓ ${engine} ${name}`); }
      catch (e) { results.push({ engine, name, ok: false, error: e.message }); console.log(`  ✗ ${engine} ${name}: ${e.message}`); }
    };
    const shot = async (p, name) => { await p.screenshot({ path: path.join(dir, `${String(++shotN).padStart(2, '0')}-${name}.png`) }); };
    const requests = async () => (await mock.api('GET', '/__mock/host')).requests;
    const refreshBar = (p) => p.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));

    // A project with two workspaces: the 资源 tab lists the first, and
    // switching to the second is the U165 「follow the project」 trigger.
    const { project } = await mock.api('POST', '/api/projects', { name: 'Demo', path: mock.roots.container });
    await mock.api('POST', '/api/workspaces', { name: 'Second', projectId: project.id });
    await page.goto(mock.info.url);
    await until(() => document.documentElement.dataset.ready === '1', '页面就绪');

    await check('bar.one-item', async () => {
      const bar = await until(() => {
        const items = [...document.querySelectorAll('#statusbar .sb-item.hostmon')];
        return items.length === 1 && /^CPU \d+%$/.test(items[0].textContent) ? { text: items[0].textContent, title: items[0].title, all: document.querySelector('#statusbar').textContent } : null;
      }, '底栏机器项');
      if (await ev(() => document.querySelectorAll('#statusbar .hostres, #statusbar .localres').length)) throw new Error('旧的主机资源项还在');
      if (/负载|内存 \d|磁盘 \d|loomd|ptyd|索引内存/.test(bar.all)) throw new Error('OR-027 的数字仍在底栏：' + bar.all);
      if (!/^mock-devbox · CPU \d+% · 负载 [\d.]+\/64 · 内存 \d+% · 磁盘 62%（状态目录、临时目录、1 个仓库，剩余 372 GB） · loomd 96 MB · ptyd 31 MB · 点击打开监控$/.test(bar.title)) throw new Error('悬停摘要：' + bar.title);
    });

    await check('bar.threshold-color', async () => {
      await mock.api('POST', '/__mock/host', { cpu: 95 });
      await refreshBar(page);
      const st = await until(() => {
        const el = document.querySelector('#statusbar .sb-item.hostmon');
        return el?.classList.contains('bad') ? { text: el.textContent, color: getComputedStyle(el).color, bad: getComputedStyle(document.documentElement).getPropertyValue('--status-bad').trim(), label: el.getAttribute('aria-label') } : null;
      }, '超阈值着色');
      if (st.text !== 'CPU 95%' || st.color !== 'rgb(255, 101, 104)' || st.bad !== '#ff6568' || !/过高/.test(st.label)) throw new Error(JSON.stringify(st));
      await shot(page, 'bar-bad');
      // FT25-02: CPU 42% looks fine, memory 61% is over the 50% dispatch
      // limit loomd sends: the one reading is memory, in --status-warn.
      await mock.api('POST', '/__mock/host', { cpu: 42, memUsed: 0.61 * 125 * 1024 ** 3 });
      await refreshBar(page);
      const mem = await until(() => {
        const el = document.querySelector('#statusbar .sb-item.hostmon');
        return el?.classList.contains('warn') ? { text: el.textContent, color: getComputedStyle(el).color, warn: getComputedStyle(document.documentElement).getPropertyValue('--status-warn').trim() } : null;
      }, '内存超过派活上限');
      if (mem.text !== '内存 61%' || mem.color !== 'rgb(249, 248, 113)' || mem.warn !== '#f9f871') throw new Error(JSON.stringify(mem));
      await mock.api('POST', '/__mock/host', { cpu: 23.4, memUsed: 40 * 1024 ** 3 });
      await refreshBar(page);
      await until(() => document.querySelector('#statusbar .sb-item.hostmon')?.className === 'sb-item hostmon', '恢复正常颜色');
    });

    await check('bar.lowest-disk-wins', async () => {
      // FT47-01: /srv/data (the repos) has 3 GB left while / looks fine.
      const GB = 1024 ** 3;
      const disks = [
        { path: '/srv/data', totalBytes: 3000 * GB, usedBytes: 2997 * GB, availableBytes: 3 * GB, usedPercent: 99.9, users: ['2 个仓库'], low: true },
        { path: '/', totalBytes: 984 * GB, usedBytes: 612 * GB, availableBytes: 372 * GB, usedPercent: 62.2, users: ['状态目录', '临时目录'] },
      ];
      await mock.api('POST', '/__mock/host', { disks });
      await refreshBar(page);
      const bar = await until(() => {
        const el = document.querySelector('#statusbar .sb-item.hostmon');
        return el?.classList.contains('bad') ? { text: el.textContent, title: el.title } : null;
      }, '剩余最少的那块盘');
      if (bar.text !== '磁盘 /srv/data 100%' || !/磁盘 \/srv\/data 100%（2 个仓库，剩余 3 GB）/.test(bar.title)) throw new Error(JSON.stringify(bar));
      await page.locator('#statusbar .sb-item.hostmon').click();
      const card = await until(() => {
        const k = document.querySelector('.hm-kpi[data-key="disk"]');
        return document.querySelector('.hm-status')?.textContent.startsWith('当前值') && k?.querySelector('.hm-kpi-extra')?.textContent
          ? { extra: k.querySelector('.hm-kpi-extra').textContent, title: k.title } : null;
      }, '完整指标到达后显示其它盘');
      // WOW-07: the mount point on the card, the other disk in its hover.
      if (card.extra !== '挂载点 /srv/data · 另 1 块' || !card.title.includes('另一块 /：62%（状态目录、临时目录）')) throw new Error('其它盘 ' + JSON.stringify(card));
      await page.keyboard.press('Escape');
      await mock.api('POST', '/__mock/host', { disks: null });
      await refreshBar(page);
      await until(() => document.querySelector('#statusbar .sb-item.hostmon')?.className === 'sb-item hostmon', '恢复');
    });

    let before;
    await check('monitor.frame-same-task-then-one-request', async () => {
      before = await requests();
      const opened = await ev(() => {
        const t0 = performance.now();
        document.querySelector('#statusbar .sb-item.hostmon').click();
        // Same task as the click: no frame has been painted in between.
        const panel = document.querySelector('.monitor-panel');
        return {
          ms: performance.now() - t0,
          frame: !!panel && panel.querySelectorAll('.hm-kpi').length === 6 && panel.querySelectorAll('.hm-chart').length === 4,
          prefilled: panel?.querySelector('.hm-kpi[data-key="cpu"] .hm-kpi-value')?.textContent,
          heights: panel ? [...panel.querySelectorAll('.hm-kpi, .hm-chart')].map((c) => c.getBoundingClientRect().height) : [],
        };
      });
      if (!opened.frame) throw new Error('点击同一任务内没有框架：' + JSON.stringify(opened));
      if (!/^\d+%$/.test(opened.prefilled)) throw new Error('KPI 没有用底栏已有读数预填：' + opened.prefilled);
      await until(() => document.querySelector('.hm-status')?.textContent.startsWith('当前值每 5 秒更新'), '数据到达');
      const heights = await ev(() => [...document.querySelectorAll('.monitor-panel .hm-kpi, .monitor-panel .hm-chart')].map((c) => c.getBoundingClientRect().height));
      if (JSON.stringify(heights) !== JSON.stringify(opened.heights)) throw new Error(`数据到达后卡片高度变了：${opened.heights} → ${heights}`);
      const after = await requests();
      if (after.metrics - before.metrics !== 1 || after.since.at(-1) !== 0) throw new Error(`打开时应只有 1 次全量请求：${JSON.stringify(after.since.slice(before.since.length))}`);
      console.log(`    frame in ${opened.ms.toFixed(1)} ms (same task as the click)`);
    });

    await check('monitor.layout', async () => {
      const lay = await ev(() => {
        const panel = document.querySelector('.monitor-panel');
        // WOW-07: every secondary line is one line, not cut, at 1440 px.
        const oneLine = (el) => el.getClientRects().length <= 1 && el.scrollWidth <= el.clientWidth && el.scrollHeight <= el.clientHeight && el.getBoundingClientRect().height <= 16;
        const kpis = [...panel.querySelectorAll('.hm-kpi')].map((k) => ({ label: k.querySelector('.hm-kpi-label').textContent, value: k.querySelector('.hm-kpi-value').textContent, sub: k.querySelector('.hm-kpi-sub').textContent, extra: k.querySelector('.hm-kpi-extra').textContent, title: k.title, fit: oneLine(k.querySelector('.hm-kpi-sub')) && oneLine(k.querySelector('.hm-kpi-extra')), spark: Math.round(k.querySelector('.hm-spark').getBoundingClientRect().top), top: Math.round(k.getBoundingClientRect().top), path: !!k.querySelector('path.chart-line')?.getAttribute('d') }));
        const charts = [...panel.querySelectorAll('.hm-chart')].map((c) => ({ title: c.querySelector('h3').textContent, legend: [...c.querySelectorAll('.chart-legend-item')].map((x) => x.textContent), aria: c.querySelector('.chart').getAttribute('aria-label'), rect: c.getBoundingClientRect().toJSON(), lines: c.querySelectorAll('path.chart-line').length, ref: c.querySelector('.chart-ref-label')?.textContent || '' }));
        return { tabs: [...panel.querySelectorAll('.monitor-tab')].map((t) => t.textContent + (t.getAttribute('aria-selected') === 'true' ? '*' : '')), kpis, charts, title: panel.querySelector('.monitor-hosttitle')?.textContent, select: !!panel.querySelector('.monitor-host:not([hidden])'), dialog: panel.getAttribute('role') };
      });
      if (lay.tabs.join() !== '机器*,资源') throw new Error('标签 ' + lay.tabs);
      if (lay.title !== 'mock-devbox' || lay.select) throw new Error(`浏览器里只有这一台主机，标题写主机名：${lay.title} select=${lay.select}`);
      if (lay.dialog !== 'dialog') throw new Error('role');
      const labels = lay.kpis.map((k) => k.label).join(',');
      if (labels !== 'CPU,内存,磁盘用量,网络入站,网络出站,磁盘 I/O') throw new Error(labels);
      if (new Set(lay.kpis.map((k) => k.top)).size !== 1) throw new Error('1440 px 下 6 张卡片应在一行');
      if (!lay.kpis.every((k) => k.path)) throw new Error('迷你曲线缺失');
      const by = Object.fromEntries(lay.kpis.map((k) => [k.label, k]));
      if (!/^负载 [\d.]+ · 64\s核$/.test(by.CPU.sub) || !/^平均负载：1 分钟 [\d.]+ · 5 分钟 [\d.]+ · 15 分钟 [\d.]+（64 核）$/.test(by.CPU.title)) throw new Error(by.CPU.sub + ' / ' + by.CPU.title);
      if (!/^已用 [\d.]+ \/ 125 GB$/.test(by['内存'].sub)) throw new Error(by['内存'].sub);
      if (by['磁盘用量'].sub !== '已用 612 / 984 GB' || by['磁盘用量'].extra !== '挂载点 /' || by['磁盘用量'].title !== '/：已用 612 GB / 984 GB，剩余 372 GB\n放着：状态目录、临时目录、1 个仓库') throw new Error('磁盘卡 ' + JSON.stringify(by['磁盘用量']));
      if (!/^读 .+ · 写 .+\/s$/.test(by['磁盘 I/O'].sub) || !/^\d+\sIOPS$/.test(by['磁盘 I/O'].extra)) throw new Error(by['磁盘 I/O'].sub + ' / ' + by['磁盘 I/O'].extra);
      const cut = lay.kpis.filter((k) => !k.fit).map((k) => k.label);
      if (cut.length) throw new Error('副信息折行或截断：' + cut.join('、'));
      if (new Set(lay.kpis.map((k) => k.spark)).size !== 1) throw new Error('迷你曲线没有对齐：' + lay.kpis.map((k) => k.spark));
      const titles = lay.charts.map((c) => c.title).join(',');
      if (titles !== 'CPU,平均负载,内存,网络') throw new Error(titles);
      const [cpu, load, mem, net] = lay.charts;
      if (cpu.legend.join() !== '占用,I/O 等待' || load.legend.join() !== '1 分钟,5 分钟,15 分钟' || net.legend.join() !== '入站,出站' || mem.legend.length) throw new Error('图例 ' + JSON.stringify(lay.charts.map((c) => c.legend)));
      if (load.ref !== '64 核') throw new Error('平均负载没有标核数');
      // FT25-02: the dispatch limits as lines, and how far away they are.
      if (cpu.ref !== '派活上限 75%' || mem.ref !== '派活上限 50%') throw new Error(`派活上限线 ${cpu.ref} / ${mem.ref}`);
      if (!/^距派活上限 \d+%$/.test(by.CPU.extra) || !/^距派活上限 \d+%$/.test(by['内存'].extra) || by['磁盘用量'].extra.startsWith('距')) throw new Error(`距派活上限 ${by.CPU.extra} / ${by['内存'].extra}`);
      if (Math.abs(cpu.rect.top - load.rect.top) > 1 || Math.abs(mem.rect.top - net.rect.top) > 1 || mem.rect.top <= cpu.rect.top) throw new Error('不是 2×2');
      for (const c of lay.charts) if (!c.aria.startsWith(c.title + '，') || !/最新 .+，最高 .+，平均 /.test(c.aria)) throw new Error('文字摘要：' + c.aria);
    });
    await shot(page, 'monitor');

    await check('monitor.levels-config-error-is-said', async () => {
      const levels = { cpu: { warn: 75, bad: 90 }, mem: { warn: 50, bad: 95 }, disk: { warn: 85, bad: 95 } };
      await mock.api('POST', '/__mock/host', { levels: { ...levels, error: 'tasks.maxMem 必须在 0 到 1 之间' } });
      await until(() => document.querySelector('.hm-status')?.textContent.includes('派活上限读取失败（tasks.maxMem 必须在 0 到 1 之间），按 CPU 75% / 内存 50% 显示'), '配置错误写在状态行', undefined, 9000);
      await mock.api('POST', '/__mock/host', { levels });
      await until(() => !document.querySelector('.hm-status')?.textContent.includes('派活上限读取失败'), '恢复', undefined, 9000);
    });

    await check('chart.hover-readout', async () => {
      const plot = page.locator('.hm-chart[data-key="cpu"] .chart-plot');
      const box = await plot.boundingBox();
      await page.mouse.move(box.x + box.width * 0.5, box.y + box.height * 0.5);
      const tip = await until(() => {
        const c = document.querySelector('.hm-chart[data-key="cpu"]');
        const t = c.querySelector('.chart-tip');
        return t && !t.hidden && !c.querySelector('.chart-cross').hidden ? { time: t.querySelector('.chart-tip-time').textContent, rows: [...t.querySelectorAll('.chart-tip-row')].map((r) => r.textContent), dots: c.querySelectorAll('.chart-dot').length } : null;
      }, '悬停浮层');
      if (!/^\d\d:\d\d$/.test(tip.time) || tip.rows.length !== 2 || !/^[\d.]+%占用$/.test(tip.rows[0]) || !/I\/O 等待$/.test(tip.rows[1]) || tip.dots !== 2) throw new Error(JSON.stringify(tip));
      await shot(page, 'hover');
      // Far right: the readout flips to the left of the line and stays inside.
      await page.mouse.move(box.x + box.width - 2, box.y + 10);
      const flip = await until(() => {
        const t = document.querySelector('.hm-chart[data-key="cpu"] .chart-tip');
        const card = t.closest('.hm-chart').getBoundingClientRect();
        const r = t.getBoundingClientRect();
        return t.classList.contains('flip') ? { inside: r.left >= card.left && r.right <= card.right } : null;
      }, '浮层翻到左侧');
      if (!flip.inside) throw new Error('浮层出了卡片');
      await page.mouse.move(5, 5);
      await until(() => document.querySelector('.hm-chart[data-key="cpu"] .chart-tip').hidden, '移出后隐藏');
    });

    await check('chart.top-users-in-readout', async () => {
      // FT25-03: the readout names who used the CPU in that minute.
      const plot = page.locator('.hm-chart[data-key="cpu"] .chart-plot');
      const box = await plot.boundingBox();
      await page.mouse.move(box.x + box.width * 0.6, box.y + box.height * 0.5);
      const note = await until(() => document.querySelector('.hm-chart[data-key="cpu"] .chart-tip-note')?.textContent, '主要占用');
      if (!/^主要占用：mock · go test \d+%、chrome 3%$/.test(note)) throw new Error(note);
      await page.mouse.move(5, 5);
    });

    await check('monitor.range-24h', async () => {
      // FT25-01: 24 hours as 5-minute buckets, mean and highest.
      const r0 = await requests();
      await page.locator('.hm-range', { hasText: '24 小时' }).click();
      const got = await until(() => {
        const legend = [...document.querySelectorAll('.hm-chart[data-key="cpu"] .chart-legend-item')].map((x) => x.textContent);
        return legend.includes('占用（最高）') ? { legend, status: document.querySelector('.hm-status').textContent, mem: [...document.querySelectorAll('.hm-chart[data-key="mem"] .chart-legend-item')].map((x) => x.textContent) } : null;
      }, '24 小时曲线');
      const r1 = await requests();
      const asked = r1.steps.slice(r0.steps?.length || 0);
      if (!asked.includes(300)) throw new Error('没有按 5 分钟取 ' + asked);
      if (!/^每分钟更新 · 曲线每 5 分钟一点（均值与最高），近 24 小时/.test(got.status) || got.mem.join() !== '已用（均值）,已用（最高）') throw new Error(JSON.stringify(got));
      await shot(page, 'range-24h');
      await page.locator('.hm-range', { hasText: '1 小时' }).click();
      await until(() => document.querySelector('.hm-status')?.textContent.startsWith('当前值每 5 秒更新'), '回到 1 小时');
    });

    await check('chart.keyboard-readout', async () => {
      await page.locator('.hm-chart[data-key="load"] .chart').focus();
      const last = await until(() => { const t = document.querySelector('.hm-chart[data-key="load"] .chart-tip'); return !t.hidden && t.querySelector('.chart-tip-time').textContent; }, '聚焦显示最新点');
      await page.keyboard.press('ArrowLeft');
      const prev = await ev(() => document.querySelector('.hm-chart[data-key="load"] .chart-tip-time').textContent);
      const rows = await ev(() => document.querySelectorAll('.hm-chart[data-key="load"] .chart-tip-row').length);
      if (prev === last || rows !== 3) throw new Error(`${last} → ${prev}, rows ${rows}`);
    });

    await check('monitor.refresh-5s-since-and-bounded-dom', async () => {
      const r0 = await requests();
      const nodes0 = await ev(() => document.querySelector('.monitor-panel').querySelectorAll('*').length);
      await sleep(11_500);
      const r1 = await requests();
      const polls = r1.since.slice(r0.since.length);
      if (polls.length < 2 || polls.length > 3) throw new Error('11.5 s 内应有 2 次 5 s 轮询：' + polls.length);
      if (!polls.every((s) => s > 0)) throw new Error('轮询应只要新点（since）：' + JSON.stringify(polls));
      const nodes1 = await ev(() => document.querySelector('.monitor-panel').querySelectorAll('*').length);
      // Polls must not add nodes. A new minute point may remove some: the
      // lone-point dots go once a series has two points (WebKit hit 328 → 324).
      if (nodes1 > nodes0) throw new Error(`DOM 节点 ${nodes0} → ${nodes1}`);
    });

    await check('resources.tab', async () => {
      const r0 = await requests();
      await page.locator('.monitor-tab', { hasText: '资源' }).click();
      const first = await until(() => {
        const rows = [...document.querySelectorAll('.rs-row .rs-toggle')];
        return rows.length >= 3 && document.querySelector('.rs-space-line')?.textContent.startsWith('worktree') ? {
          rows: rows.map((r) => [...r.querySelectorAll('.rs-name, .rs-num')].map((x) => x.textContent).join('|')),
          total: document.querySelector('.rs-total').textContent, status: document.querySelector('.hm-status').textContent,
          notes: document.querySelector('.rs-notes').textContent, space: document.querySelector('.rs-space-line').textContent,
        } : null;
      }, '资源行与空间');
      if (!/^.+mock\|—\|/.test(first.rows[0]) || !/^共用/.test(first.rows[1]) || !/^其他/.test(first.rows[2])) throw new Error('行 ' + first.rows);
      if (!/CPU 在 5 秒后/.test(first.status) || !/合计 CPU —/.test(first.total)) throw new Error('第一次读取只有内存：' + first.status + first.total);
      if (!/浏览器标签页由你的浏览器渲染/.test(first.notes)) throw new Error('未统计说明 ' + first.notes);
      if (first.space !== 'worktree 3 个（linked 2）· 共 4 GB（1 个未计算） · 检查点 0 B（0 个） · 陈旧可删 1 个 · 扫描于 ' + first.space.slice(-5)) throw new Error('空间 ' + first.space);
      // Expand the workspace, then the 5 s rebuild keeps the keyboard there.
      await page.locator('.rs-row').first().locator('.rs-toggle').focus();
      await page.keyboard.press('Enter');
      await ev(() => { window.__resourceRow = document.querySelector('.rs-row'); window.__resourceToggle = document.activeElement; });
      const open = await until(() => {
        const items = [...document.querySelectorAll('.rs-row:first-child .rs-item')].map((i) => i.textContent);
        return items.length && /\d/.test(document.querySelector('.rs-total b').textContent) ? { items, total: document.querySelector('.rs-total').textContent } : null;
      }, '展开并有 CPU', undefined, 9000);
      if (!/^Agent.*Claude/.test(open.items[0]) || !/^终端.*bash/.test(open.items[1])) throw new Error('明细按占用排序 ' + open.items);
      if (!await ev(() => document.querySelector('.rs-row') === window.__resourceRow && document.activeElement === window.__resourceToggle)) throw new Error('刷新替换了行节点或丢失焦点');
      const kept = await ev(() => document.activeElement?.closest('.rs-row') === document.querySelector('.rs-row') && document.activeElement.getAttribute('aria-expanded'));
      if (kept !== 'true') throw new Error('刷新后焦点不在展开的行上：' + kept);
      await shot(page, 'resources');
      const r1 = await requests();
      if (r1.worktrees - r0.worktrees !== 1) throw new Error('空间只在打开时扫描一次：' + (r1.worktrees - r0.worktrees));
      // 清理工作区 → worktree manager on 「陈旧可删」, the monitor closed.
      await page.locator('.rs-space-actions button', { hasText: '清理工作区' }).click();
      const wt = await until(() => !document.querySelector('.monitor-panel') && document.querySelector('.wt-dialog [data-filter="stale"]')?.getAttribute('aria-pressed'), '工作树管理陈旧可删');
      if (wt !== 'true') throw new Error('筛选 ' + wt);
      const p0 = (await requests()).processes;
      await sleep(6_000);
      if ((await requests()).processes !== p0) throw new Error('关闭后仍在读进程');
      await page.keyboard.press('Escape');
      await until(() => !document.querySelector('.wt-dialog'), '关闭工作树管理');
      await page.locator('#statusbar .sb-item.hostmon').click();
      await until(() => document.querySelector('.hm-status')?.textContent.startsWith('当前值'), '重新打开机器标签');
    });

    await check('monitor.command-entries', async () => {
      // Every entry opens the popover on its tab: the palette commands too.
      await page.keyboard.press('Escape');
      await until(() => !document.querySelector('.monitor-panel'), '先关闭');
      for (const [cmd, tab] of [['hostResources', '资源'], ['hostMonitor', '机器']]) {
        await ev((c) => window.loom.command(c), cmd);
        const sel = await until(() => document.querySelector('.monitor-tab[aria-selected="true"]')?.textContent, cmd);
        if (sel !== tab) throw new Error(`${cmd} 打开了 ${sel}`);
        if (cmd !== 'hostMonitor') { await page.keyboard.press('Escape'); await until(() => !document.querySelector('.monitor-panel'), '关闭'); }
      }
    });

    await check('monitor.esc-closes-and-stops', async () => {
      await page.keyboard.press('Escape');
      await until(() => !document.querySelector('.monitor-panel'), 'Esc 关闭');
      const focus = await ev(() => document.activeElement?.closest('[data-key]')?.dataset.key || document.activeElement?.className || '');
      const r0 = await requests();
      await sleep(6_500);
      const r1 = await requests();
      if (r1.metrics !== r0.metrics) throw new Error(`关闭后仍有 ${r1.metrics - r0.metrics} 次请求`);
      console.log(`    focus after close: ${focus}`);
    });

    for (const width of [900, 720]) {
      await check(`bar.narrow-${width}`, async () => {
        await page.setViewportSize({ width, height: 700 });
        await sleep(300);
        const m = await ev(() => {
          const bar = document.querySelector('#statusbar').getBoundingClientRect();
          const item = document.querySelector('#statusbar .sb-item.hostmon');
          const agents = document.querySelector('#statusbar [data-key="agents"]');
          const r = item.getBoundingClientRect();
          return { item: r.right <= bar.right && r.width >= item.scrollWidth - 1 && r.width > 0, noAgents: agents === null };
        });
        if (!m.item || !m.noAgents) throw new Error(JSON.stringify(m));
        await shot(page, `bar-${width}`);
        await page.locator('#statusbar .sb-item.hostmon').click();
        await until(() => document.querySelectorAll('.monitor-panel .hm-kpi').length === 6, '窄窗打开');
        const fit = await ev(() => { const p = document.querySelector('.monitor-panel').getBoundingClientRect(); return p.left >= 0 && p.right <= innerWidth && p.top >= 0; });
        if (!fit) throw new Error('弹层超出窗口');
        await until(() => document.querySelector('.hm-status')?.textContent.startsWith('当前值'), '窄窗数据');
        // WOW-07: a narrower card may wrap to a second line but never cuts it.
        const cut = await ev(() => [...document.querySelectorAll('.monitor-panel .hm-kpi-sub')].filter((el) => el.scrollHeight > el.clientHeight + 1).map((el) => el.textContent));
        if (cut.length) throw new Error('窄窗副信息被截断：' + cut.join(' | '));
        await shot(page, `monitor-${width}`);
        await page.keyboard.press('Escape');
      });
    }
    await check('resources.argo-parts-release', async () => {
      // FT65-05: three editors (one shown, two hidden; one hidden has unsaved
      // changes). 「释放后台的」 frees only the clean hidden one.
      await page.setViewportSize({ width: 1440, height: 900 });
      await mock.api('POST', `/api/projects/${project.id}/roots`, { paths: [mock.roots.api, mock.roots.web, mock.roots.tools] });
      await page.reload();
      await until(() => document.documentElement.dataset.ready === '1', '页面就绪');
      // The right panel now defaults to files. Open the editor explicitly
      // before measuring its live/hidden resources (docs/api.md, file panes).
      await ev(() => window.loom.command('toggleCode'));
      const paths = [mock.roots.api, mock.roots.web, mock.roots.tools];
      for (const p of paths) await ev(async (p) => { await __loom.code.selectRoot('root:' + p, p); await __loom.code.show(); return true; }, p);
      const wsId = await ev(() => __loom.app.wsId);
      const wins = await until(async (n) => {
        const log = await (await fetch(location.origin + '/__mock/bridge/log?ws=' + n.ws, { headers: { Authorization: 'Bearer ' + n.token } })).json();
        return log.windows?.filter((w) => w.workspaceFile).length >= 3 ? log.windows : null;
      }, '三个编辑器窗口连上', { ws: wsId, token: mock.info.token });
      const dirty = wins.find((w) => w.context === 'root:' + mock.roots.api);
      await mock.api('POST', '/__mock/bridge/inject', { ws: wsId, msg: { type: 'selection', context: dirty.context, window: dirty.window, folders: dirty.folders, path: path.join(mock.roots.api, 'a.txt'), dirty: true } });
      // E-01: the frame asks its own connection, never an older iframe's one
      // of the same scope that openvscode keeps for hours (here: clean).
      await mock.api('POST', '/__mock/bridge/windows', { ws: wsId, context: dirty.context, window: dirty.window, host: 'host-now', seq: 10 });
      await mock.api('POST', '/__mock/bridge/windows', { ws: wsId, context: dirty.context, window: 'window-orphan', workspaceFile: dirty.workspaceFile, folders: dirty.folders, host: 'host-old', seq: 5 });
      await page.locator('#statusbar .sb-item.hostmon').click();
      await page.locator('.monitor-tab', { hasText: '资源' }).click();
      const line = await until(() => document.querySelector('.rs-argo-parts')?.textContent, 'Argo 自身一行');
      if (!/^编辑器 3 个（隐藏 2 个） · 实时终端 \d+ 个$/.test(line)) throw new Error('计数 ' + line);
      const label = await ev(() => document.querySelector('.rs-argo .rs-kind').textContent);
      if (label !== '本页面') throw new Error('浏览器里的标签 ' + label);
      await page.locator('.rs-argo button', { hasText: '释放后台的' }).click();
      const t = await until(() => [...document.querySelectorAll('.toast')].map((x) => x.textContent).find((x) => x.includes('已释放')), '释放提示');
      if (!t.includes('已释放 1 个编辑器；1 个编辑器有未保存的改动或在使用中，保留')) throw new Error('提示 ' + t);
      const after = await until(() => /^编辑器 2 个（隐藏 1 个）/.test(document.querySelector('.rs-argo-parts')?.textContent) && __loom.code.frameKeys(), '释放后计数');
      const kept = await ev((ctx) => __loom.code.frameKeys().length === 2 && !!__loom.code.source() && document.querySelectorAll(`.code-frame[data-ctx="${CSS.escape(ctx)}"]`).length === 1, dirty.context);
      if (!kept) throw new Error('有未保存改动的编辑器应保留：' + JSON.stringify(after));
      // BG103-01: the released tab is known clean, so the 12-tab cap may close it.
      const clean = await ev(() => __loom.code.cleanUnloadedKeys());
      if (clean.length !== 1 || after.includes(clean[0])) throw new Error('释放的编辑器应记为已知无改动：' + JSON.stringify({ clean, after }));
      await shot(page, 'resources-argo');
      await page.keyboard.press('Escape');
    });
    await check('browser.remote-workspace-binds-its-own-host', async () => {
      const fixture = await mock.api('GET', '/api/host/metrics');
      const procs = await mock.api('GET', '/api/host/processes');
      const reads = [];
      await ctx.route('**/api/hosts/browser-dev/**', async (route) => {
        const url = new URL(route.request().url()), p = url.pathname;
        reads.push(p);
        const data = p.endsWith('/host/processes') ? { ...procs, total: { cpu: 64, rss: 2 * 1024 ** 3, processes: 9 } }
          : p.endsWith('/host/metrics') ? { ...fixture, cpus: 96, current: { ...fixture.current, cpu: 64 } }
            : await mock.api('GET', p.replace('/api/hosts/browser-dev/', '/api/') + url.search);
        await route.fulfill({ json: data });
      });
      await page.evaluate(async () => {
        const host = await import('/js/host-client.js');
        host.setHostDirectory([{ id: 'browser-dev', name: '浏览器开发机', kind: 'remote' }]);
        host.setActiveHost('browser-dev');
      });
      await page.locator('#statusbar .sb-item.hostmon').click();
      await page.waitForFunction(() => document.querySelector('.hm-kpi[data-key="cpu"] .hm-kpi-value')?.textContent === '64%');
      const title = await page.locator('.monitor-hosttitle').textContent();
      if (title !== '浏览器开发机') throw new Error(title);
      await page.locator('.monitor-tab', { hasText: '资源' }).click();
      await page.waitForFunction(() => document.querySelector('.rs-total')?.textContent.includes('2 GB'));
      if (!reads.includes('/api/hosts/browser-dev/host/metrics') || !reads.includes('/api/hosts/browser-dev/host/processes')) throw new Error(reads.join());
      await page.evaluate(async () => {
        const host = await import('/js/host-client.js'); host.setActiveHost(host.pageHostID()); __loom.bus.emit('workspace');
      });
      await page.locator('.monitor-tab', { hasText: '机器' }).click();
      await page.waitForFunction(() => !document.querySelector('.hm-kpi[data-key="cpu"] .hm-kpi-sub')?.textContent.includes('96'));
      await page.keyboard.press('Escape');
    });
    if (errors.length) results.push({ engine, name: 'page.errors', ok: false, error: errors.join('\n') });
    await ctx.close();

    // ---------- emulated Mac shell: another host through the bridge ----------
    const nctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2 });
    await nctx.addInitScript(() => {
      window.__posts = [];
      window.webkit = { messageHandlers: { loom: { postMessage(m) { window.__posts.push(m); try { window.__toHost?.(m); } catch {} } } } };
      window.loomNative = { hostID: 'h-main' };
      window.loom = { shell: { build: 3708, caps: ['host.metrics.request-id'] } };
    });
    const npage = await nctx.newPage();
    const nerrors = [];
    npage.on('pageerror', (e) => nerrors.push(String(e)));
    const push = (detail) => npage.evaluate((d) => window.dispatchEvent(new CustomEvent('loom:native', { detail: d })), detail);
    await nctx.exposeBinding('__toHost', async (_src, msg) => {
      if (msg?.type === 'hostResources') {
        const own = await mock.api('GET', '/api/host/resources');
        const other = { ...own, host: 'sg-mac', cpu: { percent: 64, iowait: null, spanSec: 30 } };
        await push({ type: 'hostResources', hosts: [
          { id: 'h-main', name: '主开发机', current: true, connected: true, resources: own },
          { id: 'h-sg', name: 'SG 开发机', current: false, connected: true, resources: other },
          { id: 'h-mac', name: '本地', current: false, connected: true, local: true, resources: null },
        ], local: { cpu: { percent: 12 }, memory: { usedPercent: 40, usedBytes: 6 * 1024 ** 3, totalBytes: 16 * 1024 ** 3 }, argo: { cpuPercent: 3, rssBytes: 120 * 1024 ** 2 } } });
      } else if (msg?.type === 'hostMetrics') {
        // h-sg and the local Mac answer like a Darwin loomd; anything else is not connected.
        const known = msg.host === 'h-sg' || msg.host === 'h-mac';
        let data = null;
        if (known && msg.what === 'processes') {
          // A Darwin loomd: RSS only, no process CPU.
          // What the shell relays from a host that is not this window's
          // (BG46-01): numbers only, no ids or names.
          const bare = (g) => ({ cpu: null, rss: g.rss, processes: g.processes, items: g.items.map((it) => ({ kind: it.kind, cpu: null, rss: it.rss, processes: it.processes })) });
          const p = await mock.api('GET', '/api/host/processes');
          data = { at: p.at, spanSec: p.spanSec, cpus: p.cpus, total: { cpu: null, rss: p.total.rss, processes: p.total.processes }, workspaces: p.workspaces.map(bare), shared: bare(p.shared), other: bare(p.other), unsupported: ['browser', 'processCPU'] };
        }
        else if (known) {
          const m = await mock.api('GET', `/api/host/metrics${msg.since ? `?since=${msg.since}` : ''}`);
          // h-sg is an older Darwin loomd (no network yet); the Mac's has it.
          const sg = msg.host === 'h-sg';
          data = { ...m, host: msg.host, unsupported: sg ? ['iowait', 'net', 'diskio'] : ['iowait', 'diskio'] };
          data.current = { ...m.current, cpu: sg ? 64 : 12, diskRead: null, diskWrite: null, iowait: null, ...(sg ? { netIn: null, netOut: null } : {}) };
          if (!sg) {
            const localPoint = (p) => ({ ...p, cpu: 12, iowait: null, spanSec: 30,
              load: { one: 1.2, five: 1.1, fifteen: 1, cpus: 10 },
              memUsed: 6 * 1024 ** 3, memTotal: 16 * 1024 ** 3, memPercent: 37.5,
              diskUsed: 200 * 1024 ** 3, diskTotal: 512 * 1024 ** 3, diskPercent: 39.1,
              diskRead: null, diskWrite: null, diskReadOps: null, diskWriteOps: null });
            data = { ...data, cpus: 10, intervalSec: 30, refreshSec: 30, stepSec: 30, keep: 2880,
              current: localPoint(data.current), history: data.history.flatMap((p) => [localPoint(p), localPoint({ ...p, at: new Date(Date.parse(p.at) + 30_000).toISOString() })]) };
          }
        }
        await push({ type: 'hostMetrics', host: msg.host, what: msg.what || 'metrics', requestID: msg.requestID, metrics: data, error: known ? null : '这台主机没有连接' });
      }
    });
    await npage.goto(mock.info.url);
    const nuntil = async (fn, what, arg, timeout = 12000) => {
      const end = Date.now() + timeout;
      let last;
      while (Date.now() < end) { last = await npage.evaluate(fn, arg).catch((e) => e.message); if (last) return last; await sleep(50); }
      throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)?.slice(0, 300)}）`);
    };
    await nuntil(() => document.documentElement.dataset.ready === '1', '页面就绪');
    await check('shell.bar-reads-this-window', async () => {
      const t = await nuntil(() => { const el = document.querySelector('#statusbar .sb-item.hostmon'); return el && /^CPU \d+%$/.test(el.textContent) && el.title; }, '壳内底栏');
      if (!/^主开发机 · CPU .* · 另有 2 台主机 · 点击打开监控$/.test(t)) throw new Error(t);
      if (await npage.evaluate(() => document.querySelector('#statusbar .localres'))) throw new Error('本地项仍在底栏');
    });
    await check('shell.bar-follows-workspace-host', async () => {
      // One Mac window, the page host is 主开发机. Moving the page to SG's
      // workspace must move the bar's reading to SG — the same host the
      // 「监控」 popover selects — instead of keeping the page host's numbers.
      const hosts = [
        { id: 'h-main', name: '主开发机', kind: 'local', state: 'online' },
        { id: 'h-sg', name: 'SG 开发机', kind: 'remote', state: 'online' },
        { id: 'h-mac', name: '本地', kind: 'local', state: 'online' },
      ];
      await nctx.route(/\/api\/hosts$/, (route) => route.fulfill({ json: hosts }));
      await push({ type: 'hosts', hosts });
      await npage.evaluate(() => __loom.bus.emit('focus-host', { hostID: 'h-sg', wsID: null }));
      const bar = await nuntil(() => {
        const el = document.querySelector('#statusbar .sb-item.hostmon');
        return el?.textContent === 'CPU 64%' ? { title: el.title } : null;
      }, '底栏跟随 SG 的工作区');
      if (!/^SG 开发机 · CPU 64%/.test(bar.title)) throw new Error(bar.title);
      // Opening the monitor on the same workspace shows that same machine.
      await npage.locator('#statusbar .sb-item.hostmon').click();
      await npage.waitForFunction(() => document.querySelector('.monitor-host')?.value === 'h-sg');
      await npage.waitForFunction(() => document.querySelector('.hm-kpi[data-key="cpu"] .hm-kpi-value')?.textContent === '64%');
      if (await npage.evaluate(() => document.querySelector('.monitor-hosttitle').textContent) !== '远程 · SG 开发机') throw new Error('监控标题');
      await shot(npage, 'bar-workspace-host');
      await npage.keyboard.press('Escape');
      // Back on the page host's workspace the reading follows again.
      await npage.evaluate(() => __loom.bus.emit('focus-host', { hostID: 'h-main' }));
      await nuntil(() => /^主开发机/.test(document.querySelector('#statusbar .sb-item.hostmon')?.title || ''), '切回主开发机');
    });
    await check('shell.rtt-jitter', async () => {
      // FT37-03: mostly 85 ms, now and then 260–290: 「抖」 in --status-warn,
      // the hover gives median / p95 / max, the monitor draws the samples.
      for (const ms of [...Array(18).fill(85), 260, 290]) await push({ type: 'rtt', ms });
      const rtt = await nuntil(() => { const el = document.querySelector('#statusbar .sb-item.rtt'); return el?.textContent === '290 ms 抖' ? { text: el.textContent, cls: el.className, title: el.title, color: getComputedStyle(el).color } : null; }, '抖');
      if (rtt.text !== '290 ms 抖' || !/\bwarn\b/.test(rtt.cls) || rtt.color !== 'rgb(249, 248, 113)' || !/近 10 分钟：中位 85 ms · p95 260 ms · 最大 290 ms · 抖动大/.test(rtt.title)) throw new Error(JSON.stringify(rtt));
      await npage.locator('#statusbar .sb-item.rtt').click();
      const card = await nuntil(() => { const c = document.querySelector('.hm-rtt'); return c && !c.hidden && c.querySelector('path.chart-line')?.getAttribute('d') ? c.querySelector('.hm-rtt-note').textContent : null; }, 'RTT 曲线');
      if (!/中位 85 ms.*Wi-Fi 信号、代理软件的 TUN 模式/.test(card)) throw new Error(card);
      await shot(npage, 'rtt');
      await npage.keyboard.press('Escape');
    });

    await check('shell.local-window-bar-uses-own-levels', async () => {
      // A local-project window: no remote row of its own, the Mac sample at
      // 91% CPU, coloured with this page's own loomd levels (FT25-02).
      await push({ type: 'hostResources', hosts: [{ id: 'h-mac', name: '本地', current: true, connected: true, local: true, resources: null }],
        local: { cpu: { percent: 91 }, memory: { usedPercent: 40, usedBytes: 6 * 1024 ** 3, totalBytes: 16 * 1024 ** 3 } } });
      const bar = await nuntil(() => { const el = document.querySelector('#statusbar .sb-item.hostmon'); return el?.textContent === 'CPU 91%' ? { cls: el.className, title: el.title } : null; }, '本地项目窗口的底栏');
      if (bar.cls !== 'sb-item hostmon bad' || !/^本地 Mac · 系统 CPU 91%/.test(bar.title)) throw new Error(JSON.stringify(bar));
      // Back to the remote window rows for the next checks.
      await npage.evaluate(() => window.__toHost({ type: 'hostResources' }));
      await nuntil(() => /^主开发机/.test(document.querySelector('#statusbar .sb-item.hostmon')?.title || ''), '恢复远程窗口');
    });
    await check('shell.switch-host-through-bridge', async () => {
      await npage.locator('#statusbar .sb-item.hostmon').click();
      await nuntil(() => document.querySelector('.hm-status')?.textContent.startsWith('当前值'), '本窗口主机数据');
      const opts = await npage.evaluate(() => [...document.querySelectorAll('.monitor-host option')].map((o) => o.textContent));
      if (opts.join() !== '远程 · 主开发机,远程 · SG 开发机,本地 Mac') throw new Error('主机列表 ' + opts);
      const title = await npage.evaluate(() => document.querySelector('.monitor-hosttitle').textContent);
      if (title !== '远程 · 主开发机') throw new Error('标题 ' + title);
      const details = await npage.evaluate(() => document.querySelector('.hm-details').textContent);
      if (!/loomd96 MB/.test(details) || /本地 CPU/.test(details) || !/索引~6.2 MB/.test(details)) throw new Error('明细 ' + details);
      // 1ca12d42: VS Code is not running in the mock, so it is left out.
      if (/VS Code|未运行/.test(details)) throw new Error('不存在的进程仍显示：' + details);
      await npage.selectOption('.monitor-host', { index: 1 });
      const sg = await nuntil(() => {
        const v = (k) => document.querySelector(`.hm-kpi[data-key="${k}"] .hm-kpi-value`)?.textContent;
        return v('netIn') === '不支持' && v('cpu') === '64%' ? { net: v('netIn'), disk: v('diskio'), charts: [...document.querySelectorAll('.hm-chart h3')].map((h) => h.textContent), cpuLegend: [...document.querySelectorAll('.hm-chart[data-key="cpu"] .chart-legend-item')].map((x) => x.textContent) } : null;
      }, '切到 SG 开发机');
      if (sg.disk !== '不支持' || sg.charts.join() !== 'CPU,平均负载,内存' || sg.cpuLegend.length) throw new Error(JSON.stringify(sg));
      if (await npage.evaluate(() => document.querySelector('.monitor-hosttitle').textContent) !== '远程 · SG 开发机') throw new Error('切换后标题');
      const posts = await npage.evaluate(() => window.__posts.filter((m) => m.type === 'hostMetrics').map((m) => m.host));
      if (!posts.includes('h-sg') || posts.some((h) => h !== 'h-sg')) throw new Error('桥请求 ' + posts);
      await shot(npage, 'monitor-other-host');
      // FT65-05: another dev machine does not run this window's parts.
      await npage.locator('.monitor-tab', { hasText: '资源' }).click();
      await nuntil(() => document.querySelectorAll('.rs-row').length > 0, 'SG 资源行');
      if (await npage.evaluate(() => document.querySelector('.rs-argo').textContent)) throw new Error('别的主机下不应列本窗口各部分');
      await npage.locator('.monitor-tab', { hasText: '机器' }).click();
    });
    await check('shell.local-mac-and-follow-project', async () => {
      // The Mac: its loomd through the relay, network measured, disk I/O 不支持.
      await npage.selectOption('.monitor-host', { index: 2 });
      const mac = await nuntil(() => {
        const v = (k) => document.querySelector(`.hm-kpi[data-key="${k}"] .hm-kpi-value`)?.textContent;
        return v('cpu') === '12%' ? { title: document.querySelector('.monitor-hosttitle').textContent, net: v('netIn'), disk: v('diskio'), charts: [...document.querySelectorAll('.hm-chart h3')].map((h) => h.textContent),
          cpuSub: document.querySelector('.hm-kpi[data-key="cpu"] .hm-kpi-sub').textContent,
          mem: document.querySelector('.hm-kpi[data-key="mem"] .hm-kpi-sub').textContent,
          status: document.querySelector('.hm-status').textContent,
          cpuCurve: document.querySelector('.hm-chart[data-key="cpu"] .chart').getAttribute('aria-label'),
          cpuLine: document.querySelector('.hm-chart[data-key="cpu"] path.chart-line')?.getAttribute('d') } : null;
      }, '切到本地 Mac');
      if (mac.title !== '本地 Mac' || mac.net === '不支持' || mac.disk !== '不支持' || mac.charts.join() !== 'CPU,平均负载,内存,网络') throw new Error(JSON.stringify(mac));
      if (!/10\s核/.test(mac.cpuSub) || !/6 \/ 16 GB/.test(mac.mem) || !/每 30 秒更新.*每 30 秒一点/.test(mac.status) || !/最新 12%/.test(mac.cpuCurve) || !/L/.test(mac.cpuLine || '')) throw new Error('本地曲线/核数/内存 ' + JSON.stringify(mac));
      await shot(npage, 'monitor-local-mac');
      // 资源 on the Mac: memory only, the shell's own process listed, WebKit named.
      await npage.locator('.monitor-tab', { hasText: '资源' }).click();
      const res = await nuntil(() => {
        const notes = document.querySelector('.rs-notes')?.textContent || '';
        return /WebKit/.test(notes) ? { notes, space: document.querySelector('.rs-space-line')?.textContent, rows: [...document.querySelectorAll('.rs-row .rs-name')].map((x) => x.textContent) } : null;
      }, '本地资源');
      if (!/macOS.*不提供进程 CPU/.test(res.notes) || !/只统计本窗口的主机/.test(res.space)) throw new Error(JSON.stringify(res));
      // BG46-01: another host's rows have no names; the tab says why.
      if (res.rows[0] !== '工作区 1' || !/另一台主机只经 Mac 壳转来数字/.test(res.notes)) throw new Error('无名字的行 ' + JSON.stringify(res));
      await npage.locator('.rs-row', { hasText: '共用' }).locator('.rs-toggle').click();
      const argo = await nuntil(() => [...document.querySelectorAll('.rs-item')].some((i) => /Argo（Mac 壳主进程，不含网页进程）/.test(i.textContent)), 'Argo 行');
      if (!argo) throw new Error('Argo');
      // FT65-05: under the Mac, this window's parts, web tabs included.
      const parts = await nuntil(() => document.querySelector('.rs-argo')?.textContent, 'Argo 本窗口一行');
      if (!/^Argo 本窗口编辑器 \d+ 个.* · 网页标签 \d+ 个 · 实时终端 \d+ 个释放后台的$/.test(parts)) throw new Error('本窗口 ' + parts);
      const whats = await npage.evaluate(() => [...new Set(window.__posts.filter((m) => m.type === 'hostMetrics' && m.host === 'h-mac').map((m) => m.what))].join());
      if (whats !== 'metrics,processes') throw new Error('本地读取 ' + whats);
      await shot(npage, 'resources-mac');
      // Switching project goes back to the project's host (this window's).
      const ws2 = await npage.evaluate(() => __loom.app.workspaces.find((w) => w.name === 'Second')?.id);
      await npage.evaluate((id) => __loom.switchWorkspace(id), ws2);
      const back = await nuntil(() => {
        const t = document.querySelector('.monitor-hosttitle')?.textContent;
        return t === '远程 · 主开发机' ? { t, index: document.querySelector('.monitor-host').selectedIndex } : null;
      }, '切项目后回到项目所在主机');
      if (back.index !== 0) throw new Error('选择框 ' + back.index);
      await npage.keyboard.press('Escape');
      const n0 = await npage.evaluate(() => window.__posts.filter((m) => m.type === 'hostMetrics').length);
      await sleep(6_000);
      const n1 = await npage.evaluate(() => window.__posts.filter((m) => m.type === 'hostMetrics').length);
      if (n1 !== n0) throw new Error('关闭后壳仍被请求');
    });
    if (nerrors.length) results.push({ engine, name: 'shell.page.errors', ok: false, error: nerrors.join('\n') });
    await nctx.close();

    // The shipped Mac layout: the document comes from the local daemon,
    // while the selected workspace belongs to a development machine.
    const localPoint = (p) => ({ ...p, cpu: 12, load: { one: 1.2, five: 1.1, fifteen: 1, cpus: 10 },
      memUsed: 6 * 1024 ** 3, memTotal: 16 * 1024 ** 3, memPercent: 37.5, iowait: null,
      diskRead: null, diskWrite: null, diskReadOps: null, diskWriteOps: null });
    const remoteMetrics = await mock.api('GET', '/api/host/metrics');
    const localMetrics = { ...remoteMetrics, host: 'Mac', cpus: 10, intervalSec: 30, refreshSec: 30, stepSec: 30,
      current: localPoint(remoteMetrics.current), history: Array.from({ length: 21 }, (_, i) => localPoint({ ...remoteMetrics.current,
        at: new Date(Date.parse(remoteMetrics.current.at) - (20 - i) * 30_000).toISOString() })), unsupported: ['iowait', 'diskio'] };
    const remoteProcs = await mock.api('GET', '/api/host/processes');
    const localProcs = { ...remoteProcs, cpus: 10, total: { cpu: null, rss: 1024 ** 3, processes: 7 }, unsupported: ['processCPU'] };
    const rctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    const routing = JSON.parse(fs.readFileSync(path.join(DIR, '../../mac/Tests/LoomKitTests/Fixtures/host-resource-routing.json'), 'utf8'));
    const hostRows = routing.resources;
    await rctx.addInitScript(({ rows, pageHostID }) => {
      window.webkit = { messageHandlers: { loom: { postMessage(m) { window.__toHost?.(m); } } } };
      window.loomNative = { hostID: pageHostID, hostResources: rows, localResources: { cpu: { percent: 12 } } };
      window.loom = { shell: { build: 3708, caps: ['local.ports', 'host.metrics.request-id'] } };
    }, { rows: hostRows, pageHostID: routing.pageHostID });
    const routeReads = [];
    let localReadError = false;
    let remoteReadError = false;
    const bridgeReads = [];
    await rctx.route(new RegExp('/api/(?:hosts/' + routing.remoteHostID + '/)?host/(metrics|processes)(?:\\?.*)?$'), async (route) => {
      const p = new URL(route.request().url()).pathname;
      routeReads.push(p);
      const remote = p.startsWith('/api/hosts/');
      if (!remote && localReadError) {
        await route.fulfill({ status: 503, json: { error: '本地采样暂不可用' } });
        return;
      }
      const data = p.endsWith('processes') ? (remote ? remoteProcs : localProcs) : (remote ? remoteMetrics : localMetrics);
      await route.fulfill({ json: data });
    });
    const channelReads = [];
    await rctx.route(/\/api\/(?:hosts\/[^/]+\/)?channels$/, async (route) => {
      channelReads.push(new URL(route.request().url()).pathname);
      await route.fulfill({ json: { channels: [], bridges: [], listeners: [] } });
    });
    const rpage = await rctx.newPage();
    const rerrors = [];
    rpage.on('pageerror', (e) => rerrors.push(String(e)));
    await rctx.exposeBinding('__toHost', async (_src, m) => {
      if (m.type === 'localPorts') {
        await rpage.evaluate((detail) => window.dispatchEvent(new CustomEvent('loom:native', { detail })),
          { type: 'localPorts', hostID: m.hostID, ports: [{ port: 7788, service: '页面隧道' }, { port: 17777, service: 'SOCKS 出网' }] });
        return;
      }
      if (m.type !== 'hostMetrics') return;
      bridgeReads.push(m.host);
      await rpage.evaluate((detail) => window.dispatchEvent(new CustomEvent('loom:native', { detail })),
        { type: 'hostMetrics', host: m.host, what: m.what || 'metrics', requestID: m.requestID,
          metrics: remoteReadError ? null : m.what === 'processes' ? remoteProcs : remoteMetrics,
          error: remoteReadError ? '远程主机暂不可用' : null });
    });
    await rpage.goto(mock.info.url);
    await rpage.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await check('shell.open-monitor-discovers-new-host-without-restarting-current-feed', async () => {
      await rpage.evaluate(async (routing) => {
        const host = await import('/js/host-client.js');
        host.setHostDirectory(routing.directory.filter((r) => r.id === routing.pageHostID));
        host.setActiveHost(routing.pageHostID);
        (await import('/js/hostres.js')).applyHostResources({ hosts: routing.resources.filter((r) => r.id === routing.pageHostID) });
      }, routing);
      await rpage.locator('#statusbar .sb-item.hostmon').click();
      await rpage.waitForFunction(() => document.querySelector('.hm-kpi[data-key="cpu"] .hm-kpi-value')?.textContent === '12%');
      if (await rpage.locator('.monitor-host').isVisible()) throw new Error('单台主机不应显示切换器');
      await rpage.evaluate(async (routing) => {
        const host = await import('/js/host-client.js');
        host.setHostDirectory(routing.directory);
        __loom.bus.emit('hosts');
        host.setActiveHost(routing.remoteHostID);
        __loom.bus.emit('workspace');
      }, routing);
      await rpage.waitForFunction((id) => document.querySelector('.monitor-host')?.value === id
        && !document.querySelector('.monitor-host').hidden && document.querySelector('.hm-status')?.textContent.startsWith('当前值'), routing.remoteHostID);
      const before = bridgeReads.length + routeReads.length;
      await rpage.evaluate(async (routing) => {
        (await import('/js/host-client.js')).setHostDirectory(routing.directory);
        (await import('/js/hostres.js')).applyHostResources({ hosts: routing.resources });
        __loom.bus.emit('workspace');
      }, routing);
      await sleep(200);
      if (bridgeReads.length + routeReads.length !== before) throw new Error('重复资源推送重启了当前主机的请求');
      await rpage.keyboard.press('Escape');
      routeReads.length = 0;
    });
    await rpage.evaluate(async (routing) => {
      const host = await import('/js/host-client.js');
      host.setHostDirectory(routing.directory);
      host.setActiveHost(routing.remoteHostID);
    }, routing);
    await check('shell.footer-mac-ports-without-channel', async () => {
      await rpage.evaluate(async () => (await import('/js/channels.js')).channelsItem());
      const entry = rpage.locator('#statusbar .sb-item.channels');
      await entry.waitFor({ state: 'visible' });
      await rpage.waitForFunction(() => document.querySelector('.sb-item.channels')?.title.includes('Mac 2 个本地监听'));
      if (!(await entry.locator('svg').count())) throw new Error('底部缺少双向箭头');
      if (!channelReads.includes('/api/hosts/' + routing.remoteHostID + '/channels')) throw new Error(channelReads.join());
      await entry.click();
      // Ports and Mac channels share one footer entry and one popover, and the
      // channel group is shown immediately without a second click.
      await rpage.waitForFunction(() => document.querySelector('.ports-pop .channels-group .channel-status')?.textContent.includes('17777'));
      const text = await rpage.locator('.channel-status').textContent();
      if (!text.includes('7788') || !text.includes('SOCKS 出网')) throw new Error(text);
      await shot(rpage, 'footer-mac-ports');
      await rpage.keyboard.press('Escape');
    });
    await check('shell.local-page-remote-workspace-machine', async () => {
      await rpage.locator('#statusbar .sb-item.hostmon').click();
      await rpage.selectOption('.monitor-host', routing.pageHostID);
      await rpage.waitForFunction(() => document.querySelector('.hm-kpi[data-key="cpu"] .hm-kpi-value')?.textContent === '12%');
      const text = await rpage.locator('.monitor-panel').textContent();
      if (!/10\s核/.test(text) || !/6 \/ 16 GB/.test(text)) throw new Error(text);
      await rpage.waitForFunction(() => document.querySelector('.hm-chart[data-key="cpu"] path.chart-line')?.getAttribute('d')?.includes('L'));
      if (routeReads.some((p) => p.startsWith('/api/hosts/'))) throw new Error('Mac selection read dev machine: ' + routeReads.join());
      await shot(rpage, 'local-page-remote-workspace-machine');
    });
    await check('shell.local-page-remote-workspace-processes', async () => {
      await rpage.locator('.monitor-tab', { hasText: '资源' }).click();
      await rpage.waitForFunction(() => document.querySelector('.rs-total')?.textContent.includes('1 GB'));
      const text = await rpage.locator('.rs-total').textContent();
      if (!/7 个进程/.test(text)) throw new Error(text);
      if (!routeReads.includes('/api/host/processes') || routeReads.some((p) => p.startsWith('/api/hosts/'))) throw new Error(routeReads.join());
      const space = await rpage.locator('.rs-space-line').textContent();
      if (!/只统计本窗口的主机/.test(space)) throw new Error(space);
      await shot(rpage, 'local-page-remote-workspace-processes');
      // A workspace change follows its host, and switching back starts a
      // fresh local feed; neither tab can retain the other machine's values.
      await rpage.evaluate(() => __loom.bus.emit('workspace'));
      await rpage.waitForFunction((id) => document.querySelector('.monitor-host').value === id, routing.remoteHostID);
      await rpage.selectOption('.monitor-host', routing.pageHostID);
      await rpage.waitForFunction(() => document.querySelector('.rs-total')?.textContent.includes('1 GB'));
      await rpage.keyboard.press('Escape');
    });
    await check('shell.failed-host-switch-clears-previous-sparklines', async () => {
      await rpage.locator('#statusbar .sb-item.hostmon').click();
      await rpage.selectOption('.monitor-host', routing.remoteHostID);
      await rpage.waitForFunction(() => !!document.querySelector('.hm-spark path.chart-line')?.getAttribute('d'));
      localReadError = true;
      await rpage.selectOption('.monitor-host', routing.pageHostID);
      await rpage.waitForFunction(() => document.querySelector('.hm-status')?.textContent.includes('读取失败'));
      const oldCurves = await rpage.locator('.hm-spark path.chart-line').count();
      if (oldCurves) throw new Error('切换后残留另一台主机的 ' + oldCurves + ' 条小曲线');
      await shot(rpage, 'failed-local-host-cleared-sparklines');
      await rpage.keyboard.press('Escape');
      localReadError = false;
    });
    await check('shell.failed-process-switch-clears-totals-notes-and-mac-actions', async () => {
      await rpage.locator('#statusbar .sb-item.hostmon').click();
      await rpage.selectOption('.monitor-host', routing.pageHostID);
      await rpage.locator('.monitor-tab', { hasText: '资源' }).click();
      await rpage.waitForFunction(() => document.querySelector('.rs-total')?.textContent.includes('1 GB')
        && document.querySelector('.rs-argo')?.textContent.includes('Argo 本窗口') && document.querySelector('.rs-notes')?.textContent);
      remoteReadError = true;
      await rpage.selectOption('.monitor-host', routing.remoteHostID);
      await rpage.waitForFunction(() => document.querySelector('.hm-status')?.textContent.includes('远程主机暂不可用'));
      const state = await rpage.evaluate(() => ({
        totals: [...document.querySelectorAll('.rs-total b')].map((n) => n.textContent),
        count: document.querySelector('.rs-total > span:last-child')?.textContent,
        notes: document.querySelector('.rs-notes')?.textContent, argo: document.querySelector('.rs-argo')?.textContent,
        rows: document.querySelectorAll('.rs-row').length,
      }));
      if (state.totals.join() !== '—,—' || state.count !== '— 个进程' || state.notes || state.argo || state.rows) throw new Error(JSON.stringify(state));
      await shot(rpage, 'failed-process-host-cleared');
      await rpage.keyboard.press('Escape');
      remoteReadError = false;
    });
    if (rerrors.length) results.push({ engine, name: 'shell.local-page.errors', ok: false, error: rerrors.join('\n') });
    await rctx.close();
  } finally {
    await browser.close().catch(() => {});
    mock.stop();
  }
}

const pw = await loadPlaywright();
for (const e of ENGINES) await runEngine(pw, e);
const failed = results.filter((r) => !r.ok);
console.log(`\nhostmon e2e: ${results.length - failed.length}/${results.length} ok · shots ${SHOTS}`);
for (const f of failed) console.log(`FAIL ${f.engine} ${f.name}: ${f.error}`);
process.exit(failed.length ? 1 : 0);

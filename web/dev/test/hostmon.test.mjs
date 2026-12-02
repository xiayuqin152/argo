// Machine monitor (U164) and the status bar's one machine reading (D71):
// bar text/levels, KPI cards, the four charts, the OR-027 details that moved
// out of the bar, host choices, and the 5 s subscription (merge, bounded
// history, no timer once closed or while hidden).
// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { barReading, kpis, charts, processDetails, localDetails, hostChoices, hostChoicesForPage, hostChoiceFor, lastHour, lastWindow, level, levelsNote, needsOwnLevels, RANGES } from '../../js/hostmon-model.js';
import { createMetricsFeed, createRangeFeed, mergeHistory, subscribeHostMetrics, subscribeHostProcesses } from '../../js/hostmetrics.js';
import { activeHostID, pageHostID, hostDirectory, setPageHost, setHostDirectory, setActiveHost } from '../../js/host-client.js';

const GB = 1024 ** 3, MB = 1024 ** 2;
const flush = () => new Promise((r) => setImmediate(r));

test('native metrics and process responses belong to their request across range switches and reopen', async (t) => {
  const previous = globalThis.window, handlers = {}, sent = [], offs = [];
  globalThis.window = {
    loom: { shell: { caps: ['host.metrics.request-id'] } },
    webkit: { messageHandlers: { loom: { postMessage: (m) => sent.push(m) } } },
    addEventListener: (name, fn) => { handlers[name] = fn; },
  };
  t.after(() => { offs.forEach((off) => off()); globalThis.window = previous; });
  const reply = (m, data) => handlers['loom:native']({ detail: { ...m, type: 'hostMetrics', metrics: data } });
  const source = { kind: 'native', host: 'dev' };
  offs.push(subscribeHostMetrics(source, () => {}));
  const old = sent.at(-1); offs.at(-1)();
  let latest = null;
  offs.push(subscribeHostMetrics(source, (s) => { latest = s.metrics; }, RANGES[2]));
  const current = sent.at(-1);
  reply(old, { host: 'old-hour', history: [], keep: 120 }); await flush();
  assert.equal(latest, null, 'old 1h response cannot satisfy the new 24h request');
  reply(current, { host: 'new-day', history: [], keep: 288 }); await flush();
  assert.equal(latest?.host, 'new-day');
  assert.ok(current.requestID && current.requestID !== old.requestID);
  offs.at(-1)();

  const procFeed = { initial: {}, reduce: (_s, data) => ({ value: data.value }) };
  offs.push(subscribeHostProcesses(source, procFeed, () => {}));
  const oldProc = sent.at(-1); offs.at(-1)();
  let value;
  offs.push(subscribeHostProcesses(source, procFeed, (s) => { value = s.value; }));
  const newProc = sent.at(-1);
  reply(oldProc, { value: 'old' }); await flush();
  assert.equal(value, undefined);
  reply(newProc, { value: 'new' }); await flush();
  assert.equal(value, 'new');
});

test('Mac page resource feeds stay on the selected host while a remote workspace is active', async (t) => {
  const before = { page: pageHostID(), active: activeHostID(), hosts: hostDirectory().list() };
  const offs = [];
  t.after(() => {
    offs.forEach((off) => off());
    setPageHost(before.page); setHostDirectory(before.hosts); setActiveHost(before.active);
  });
  setPageHost('mac');
  setHostDirectory([{ id: 'mac', kind: 'local' }, { id: 'dev', kind: 'remote' }]);
  setActiveHost('dev');
  const calls = [];
  t.mock.method(globalThis, 'fetch', async (url) => {
    calls.push(url);
    const local = !url.startsWith('/api/hosts/');
    return new Response(JSON.stringify({ host: local ? 'mac' : 'dev', cpus: local ? 10 : 64,
      current: { memTotal: (local ? 16 : 125) * 1024 ** 3 }, history: [], keep: 2880 }), { status: 200 });
  });
  const sources = [hostChoices({ hosts: [{ id: 'mac', current: true, local: true }] })[0].source, { kind: 'api' }];
  for (const source of sources) {
    for (const range of [null, RANGES[1]]) {
      let data;
      offs.push(subscribeHostMetrics(source, (s) => { data = s.metrics; }, range));
      await flush();
      assert.equal(data?.cpus, 10);
      assert.equal(data.current.memTotal, 16 * 1024 ** 3);
    }
    let procs;
    offs.push(subscribeHostProcesses(source, { initial: {}, reduce: (_s, answer) => answer }, (s) => { procs = s.data; }));
    await flush();
    assert.equal(procs?.host, 'mac');
  }
  assert.equal(calls.length, 6);
  assert.ok(calls.every((url) => url.startsWith('/api/host/')), calls.join('\n'));
  let remote;
  offs.push(subscribeHostMetrics({ kind: 'api', host: 'dev' }, (s) => { remote = s.metrics; }));
  setActiveHost('mac');
  await flush();
  assert.equal(remote?.cpus, 64, 'an explicit selected remote host is bound too');
  assert.equal(calls.at(-1), '/api/hosts/dev/host/metrics');
});

// What loomd sends (hostres.Levels): 偏高 = the dispatch limits.
const LEVELS = { cpu: { warn: 75, bad: 90 }, mem: { warn: 50, bad: 95 }, disk: { warn: 85, bad: 95 } };
const snap = (over = {}) => ({
  host: 'devbox',
  load: { one: 26, five: 20, fifteen: 18, cpus: 64 },
  cpu: { percent: 23.4, iowait: 1.2, spanSec: 30 },
  memory: { totalBytes: 125 * GB, usedBytes: 40 * GB, availableBytes: 85 * GB, usedPercent: 32 },
  disk: { path: '/', totalBytes: 984 * GB, usedBytes: 612 * GB, availableBytes: 372 * GB, usedPercent: 62.2 },
  processes: [
    { name: 'argo', pid: 100, rssBytes: 96 * MB, processCount: 1, running: true },
    { name: 'ptyd', pid: 0, rssBytes: 0, processCount: 0, running: false },
    { name: 'vscode', pid: 300, rssBytes: 1.5 * GB, processCount: 4, running: true },
  ],
  index: { sharedProcess: true, rssBytes: null, roots: 2, files: 12, symbols: 345, estimatedBytes: 34567, estimate: '公式估算' },
  levels: LEVELS,
  ...over,
});

test('FT25-02: levels come from argo (the dispatch limits), none are built in', () => {
  assert.deepEqual([74.9, 75, 90, null].map((v) => level('cpu', v, LEVELS)), ['', 'warn', 'bad', '']);
  assert.equal(level('cpu', 99, undefined), '', 'an old argo without levels: no colour, not a guess');
  // The case from the backlog: CPU 42% looks fine, memory 61% is over the
  // user's 50% dispatch limit, so the one reading is memory, in warn.
  const r = barReading(snap({ cpu: { percent: 42 }, memory: { usedPercent: 61 } }));
  assert.deepEqual([r.text, r.level], ['内存 61%', 'warn']);
  assert.equal(barReading(snap({ cpu: { percent: 93 } })).level, 'bad');
  const ok = barReading(snap({ memory: { usedPercent: 32 } }));
  assert.deepEqual([ok.text, ok.level], ['CPU 23%', '']);
  // 1ca12d42 moved here: process memory by name, a process that is not running left out.
  assert.equal(ok.title, 'devbox · CPU 23% · 负载 26.00/64 · 内存 32% · 磁盘 62% · argo 96 MB · VS Code 1.5 GB · 点击打开监控');
  assert.equal(barReading(snap({ levels: undefined, memory: { usedPercent: 99 } })).level, '');
  assert.equal(barReading(snap({ cpu: null, memory: { usedPercent: 10 } })).text, 'CPU —');
  // A broken config is said, with the numbers it falls back to.
  assert.equal(levelsNote({ ...LEVELS, error: 'tasks.maxMem 必须在 0 到 1 之间' }), '派活上限读取失败（tasks.maxMem 必须在 0 到 1 之间），按 CPU 75% / 内存 50% 显示');
  assert.equal(levelsNote(LEVELS), '');
});

test('FT47-01: the bar reads the disk with the least room, low space is 过高 whatever its percentage', () => {
  const srvData = { path: '/srv/data', totalBytes: 3000 * GB, usedBytes: 2997 * GB, availableBytes: 3 * GB, usedPercent: 99.9, users: ['2 个仓库'], low: true };
  const root = { path: '/', totalBytes: 1000 * GB, usedBytes: 730 * GB, availableBytes: 270 * GB, usedPercent: 73, users: ['状态目录'] };
  const r = barReading(snap({ disk: srvData, disks: [srvData, root] }));
  assert.deepEqual([r.text, r.level], ['磁盘 /srv/data 100%', 'bad']);
  assert.match(r.title, / · 磁盘 \/srv\/data 100%（2 个仓库，剩余 3 GB） · /);
  // A small disk at 60% but under 5 GiB free is still flagged.
  const small = { ...root, path: '/home', usedPercent: 60, availableBytes: 2 * GB, low: true, users: ['临时目录'] };
  assert.equal(barReading(snap({ disk: small, disks: [small] })).level, 'bad');
  // One disk: no mount point in the short text.
  assert.equal(barReading(snap({ disk: { ...root, usedPercent: 97 }, disks: [{ ...root, usedPercent: 97 }] })).text, '磁盘 97%');
  const cards = Object.fromEntries(kpis(metrics({ diskPath: '/srv/data', disks: [srvData, root], current: pt(80, { diskUsed: 2997 * GB, diskTotal: 3000 * GB, diskPercent: 99.9 }) }), []).map((c) => [c.key, c]));
  assert.equal(cards.disk.value, '100%');
  assert.equal(cards.disk.level, 'bad');
  // WOW-07: one short line each; what is on the disk and the other disks are in the hover.
  assert.equal(cards.disk.sub, '已用 2.9 / 2.9 TB');
  assert.equal(cards.disk.extra, '挂载点 /srv/data · 另 1 块');
  assert.equal(cards.disk.title, '/srv/data：已用 2.9 TB / 2.9 TB，剩余 3 GB\n放着：2 个仓库\n另一块 /：73%（状态目录）');
  // A mount point is shown as it is: spaces, CJK and glob characters untouched.
  const odd = { ...root, path: '/Volumes/工作 盘[1]*?' };
  const oddCard = kpis(metrics({ diskPath: odd.path, disks: [odd] }), []).find((c) => c.key === 'disk');
  assert.equal(oddCard.extra, '挂载点 /Volumes/工作 盘[1]*?');
  assert.equal(oddCard.title.split('\n')[0], '/Volumes/工作 盘[1]*?：已用 612 GB / 984 GB，剩余 270 GB');
});

test('inside the Mac shell the bar reads the workspace host and counts the others', () => {
  const hr = {
    hosts: [
      { id: 'a', name: '主远程', current: false, connected: true, resources: snap({ cpu: { percent: 99 } }) },
      { id: 'b', name: 'SP 看板机', current: true, connected: true, resources: snap({ host: 'sp' }) },
      { id: 'c', name: 'SG 远程', current: false, connected: false, resources: null },
    ],
    local: { cpu: { percent: 5 }, memory: { usedPercent: 40 } },
  };
  const pick = (activeHost) => hostChoiceFor(hostChoicesForPage(hr, { pageHost: 'b', activeHost }), activeHost);
  const r = barReading(hr, null, pick('b'));
  assert.equal(r.text, 'CPU 23%', 'another host being busy does not color this window');
  assert.match(r.title, /^SP 看板机 · CPU 23%.* · 另有 1 台主机 · 点击打开监控$/);
  // A connected host whose read failed is unknown, not zero.
  const failedHr = { hosts: [{ id: 'b', name: 'SP 看板机', current: true, connected: true, resources: null }] };
  const failed = barReading(failedHr, null, hostChoiceFor(hostChoicesForPage(failedHr, { pageHost: 'b', activeHost: 'b' }), 'b'));
  assert.deepEqual([failed.text, failed.level], ['CPU —', '']);
  assert.match(failed.title, /SP 看板机 机器状态未知/);
  // A local-host window has no remote row: the Mac's own sample.
  // Its levels are its own loomd's (the page reads them directly).
  const local = barReading({ hosts: [], local: { cpu: { percent: 91 }, memory: { usedPercent: 40 } } }, LEVELS);
  assert.deepEqual([local.text, local.level], ['CPU 91%', 'bad']);
  assert.equal(barReading({ hosts: [], local: { cpu: { percent: 91 }, memory: { usedPercent: 40 } } }).level, '');
  for (const [hr, want] of [
    [null, true], [{ hosts: [] }, true], [{ hosts: [{ current: true, local: true }] }, true],
    [{ hosts: [{ current: false }, { current: true }] }, false], [snap(), true],
  ]) assert.equal(needsOwnLevels(hr), want, JSON.stringify(hr));
  assert.equal(barReading(null).text, 'CPU —');
});

const T0 = Date.UTC(2026, 10, 6, 0, 0);
const pt = (i, over = {}) => ({
  at: new Date(T0 + i * 60_000).toISOString(), spanSec: 60, cpu: 20 + i % 5, iowait: 1,
  load: { one: 10, five: 9, fifteen: 8, cpus: 64 }, memUsed: 40 * GB, memTotal: 125 * GB, memPercent: 32,
  diskUsed: 612 * GB, diskTotal: 984 * GB, diskPercent: 62.2,
  netIn: 2 * MB, netOut: MB, diskRead: MB, diskWrite: 3 * MB, diskReadOps: 10, diskWriteOps: 30, ...over,
});
const metrics = (over = {}) => ({
  levels: LEVELS, host: 'devbox', cpus: 64, diskPath: '/', intervalSec: 60, refreshSec: 5, keep: 90,
  current: pt(80, { cpu: 23.4, spanSec: 5, netIn: 850 * 1024 }), history: [], ...over,
});

test('six KPI cards with big value, secondary line and a sparkline', () => {
  const history = Array.from({ length: 80 }, (_, i) => pt(i, i === 50 ? { netIn: 9 * MB } : {}));
  const cards = kpis(metrics(), history);
  assert.deepEqual(cards.map((c) => c.label), ['CPU', '内存', '磁盘用量', '网络入站', '网络出站', '磁盘 I/O']);
  const by = Object.fromEntries(cards.map((c) => [c.key, c]));
  assert.equal(by.cpu.value, '23%');
  assert.equal(by.cpu.sub, '负载 10.0 · 64\u00a0核');
  assert.equal(by.cpu.title, '平均负载：1 分钟 10.0 · 5 分钟 9.0 · 15 分钟 8.0（64 核）');
  assert.deepEqual([by.cpu.extra, by.mem.extra, by.disk.extra], ['距派活上限 52%', '距派活上限 18%', '挂载点 /']);
  const over = Object.fromEntries(kpis(metrics({ current: pt(80, { cpu: 80, memPercent: 61 }) }), history).map((c) => [c.key, c]));
  assert.deepEqual([over.cpu.extra, over.mem.extra], ['超过派活上限 5%', '超过派活上限 11%']);
  assert.deepEqual([over.cpu.level, over.mem.level], ['warn', 'warn']);
  assert.equal(by.mem.sub, '已用 40 / 125 GB');
  assert.equal(by.disk.value, '62%');
  assert.equal(by.netIn.value, '850 KB/s');
  assert.equal(by.netIn.sub, '近 1 小时峰值 9 MB/s');
  assert.equal(by.diskio.value, '4 MB/s');
  assert.equal(by.diskio.sub, '读 1 · 写 3 MB/s');
  assert.equal(by.diskio.extra, '40\u00a0IOPS');
  // Different units keep both.
  assert.equal(kpis(metrics({ current: pt(80, { diskRead: 800, diskWrite: 3 * MB }) }), history)[5].sub, '读 800 B/s · 写 3 MB/s');
  // Sparklines cover the last hour only (60 of the 80 points).
  assert.equal(by.cpu.spark.x.length, 60);
  assert.equal(by.cpu.spark.series[0].color, 'var(--data-1)');
});

test('fields the platform cannot measure say 不支持, never 0', () => {
  const cards = kpis(metrics({ unsupported: ['iowait', 'net', 'diskio'], current: pt(1, { netIn: null, diskRead: null }) }), [pt(0)]);
  const by = Object.fromEntries(cards.map((c) => [c.key, c]));
  for (const k of ['netIn', 'netOut', 'diskio']) {
    assert.equal(by[k].value, '不支持');
    assert.equal(by[k].unsupported, true);
    assert.equal(by[k].spark, undefined);
  }
  const list = charts(metrics({ unsupported: ['iowait', 'net', 'diskio'] }), [pt(0)]);
  assert.deepEqual(list.map((c) => c.key), ['cpu', 'load', 'mem'], 'no network chart');
  assert.deepEqual(list[0].series.map((s) => s.key), ['cpu'], 'no I/O wait series');
});

test('four charts: CPU busy + I/O wait, load 1/5/15 against the cores, memory, network', () => {
  const history = Array.from({ length: 70 }, (_, i) => pt(i));
  const list = charts(metrics(), history);
  assert.deepEqual(list.map((c) => c.title), ['CPU', '平均负载', '内存', '网络']);
  const [cpu, load, mem, net] = list;
  assert.deepEqual(cpu.series.map((s) => s.label), ['占用', 'I/O 等待']);
  assert.equal(cpu.yMax, 100);
  assert.deepEqual(load.series.map((s) => s.label), ['1 分钟', '5 分钟', '15 分钟']);
  assert.deepEqual(load.series.map((s) => s.color), ['var(--data-1)', 'var(--data-2)', 'var(--data-3)']);
  assert.deepEqual(load.refs, [{ value: 64, label: '64 核' }]);
  assert.deepEqual(cpu.refs, [{ value: 75, label: '派活上限 75%' }]);
  assert.deepEqual(mem.refs, [{ value: 125 * GB * 0.5, label: '派活上限 50%' }]);
  const withLoad = charts(metrics({ levels: { ...LEVELS, maxLoad: 0.7 } }), history)[1];
  assert.deepEqual(withLoad.refs.map((r) => r.label), ['64 核', '派活上限 负载 44.8']);
  assert.deepEqual(charts(metrics({ levels: undefined }), history)[0].refs, [], 'no levels, no line');
  assert.equal(mem.yMax, 125 * GB);
  assert.deepEqual(net.series.map((s) => s.label), ['入站', '出站']);
  // One point a minute, the last hour, window ending at the newest point.
  assert.equal(cpu.x.length, 60);
  assert.equal(cpu.to - cpu.from, 3600_000);
  assert.equal(cpu.to, Date.parse(history[69].at));
  assert.equal(cpu.gap, 90_000);
  // No status color is a series color.
  for (const c of list) for (const s of c.series) assert.match(s.color, /^var\(--data-\d\)$/);
  assert.equal(lastHour([]).length, 0);
});

test('FT25-01: 6 / 24 hours are 5-minute buckets drawn as mean and highest', () => {
  assert.deepEqual(RANGES.map((r) => [r.label, r.hours, r.stepSec]), [['1 小时', 1, 60], ['6 小时', 6, 300], ['24 小时', 24, 300]]);
  const bucket = (i) => ({ ...pt(i * 5), at: new Date(T0 + i * 300_000).toISOString(), spanSec: 300, max: { cpu: 90, memUsed: 60 * GB, netIn: 5 * MB, netOut: 2 * MB } });
  const history = Array.from({ length: 288 }, (_, i) => bucket(i + 1));
  const m = metrics({ stepSec: 300, history });
  const [cpu, load, mem] = charts(m, history, RANGES[2]);
  assert.equal(cpu.to - cpu.from, 24 * 3600_000);
  assert.equal(cpu.x.length, 288);
  assert.equal(cpu.gap, 450_000, '1.5 steps: one missing bucket breaks the line');
  assert.deepEqual(cpu.series.map((s) => s.label), ['占用（均值）', '占用（最高）', 'I/O 等待']);
  assert.deepEqual(cpu.series[1].values.slice(0, 2), [90, 90]);
  assert.deepEqual(mem.series.map((s) => s.label), ['已用（均值）', '已用（最高）']);
  assert.deepEqual(load.series.map((s) => s.label), ['1 分钟', '5 分钟', '15 分钟']);
  // The hour view keeps its one series per measure.
  assert.deepEqual(charts(metrics(), Array.from({ length: 70 }, (_, i) => pt(i)))[0].series.map((s) => s.label), ['占用', 'I/O 等待']);
});

test('the long-range feed asks for its window and step and replaces the history each minute', async () => {
  const clock = fakeClock();
  const asks = [];
  let n = 0;
  const feed = createRangeFeed({
    range: RANGES[1], now: () => T0 + 6 * 3600_000,
    load: async (q) => { asks.push(q); n++; return metrics({ stepSec: 300, history: [pt(n), pt(n + 1)] }); },
    onData: () => {}, ...clock,
  });
  feed.start();
  await flush();
  assert.deepEqual(asks, [{ since: T0, step: 300 }]);
  assert.deepEqual(clock.delays(), [60_000], 'a 5-minute bucket view refreshes once a minute');
  clock.fire();
  await flush();
  assert.deepEqual(feed.state.history.map((p) => p.at), [pt(2).at, pt(3).at], 'replaced, not merged');
  feed.stop();
  assert.equal(clock.count(), 0);
});

test('FT25-03: the CPU chart says who used the CPU at each point', () => {
  const history = [pt(1, { top: [{ name: 'loom/fix-xxx · go test', cpu: 41 }, { name: 'chrome', cpu: 5 }] }), pt(2)];
  const cpu = charts(metrics(), history)[0];
  assert.deepEqual(cpu.notes, ['主要占用：loom/fix-xxx · go test 41%、chrome 5%', '']);
  assert.equal(charts(metrics(), history)[1].notes, undefined, 'only the CPU chart');
  // BG46-01: from another host the names are stripped; a nameless top says nothing.
  assert.deepEqual(charts(metrics(), [pt(1, { top: [{ cpu: 41 }] })])[0].notes, ['']);
});

test('OR-027 details (RSS, index, local Mac) live in the monitor', () => {
  const rows = processDetails(snap());
  // 1ca12d42: a process that does not exist is left out, not a dash.
  assert.deepEqual(rows.map((r) => `${r.label} ${r.value}`), ['argo 96 MB', 'VS Code 1.5 GB', '索引 ~33.8 KB']);
  assert.match(rows[1].title, /4 个进程/);
  assert.match(rows[2].title, /2 个根、12 个文件、345 个符号；与 Argo 同进程/);
  assert.deepEqual(processDetails(null), []);
  assert.deepEqual(localDetails(undefined), [], 'a plain browser never invents Mac numbers');
  assert.equal(localDetails(null)[0].value, '读取失败');
  const local = localDetails({ cpu: { percent: 12.6 }, memory: { usedPercent: 37.5, usedBytes: 6 * GB, totalBytes: 16 * GB }, argo: { cpuPercent: 2.5, rssBytes: 120 * MB } });
  assert.deepEqual(local.map((r) => `${r.label} ${r.value}`), ['本地 CPU 13%', '本地内存 38%', 'Argo 120 MB']);
  // 8300ac1b wording: system CPU/memory, Argo main process without web
  // processes, the update cadence; no sampling formula.
  const titles = local.map((r) => r.title).join('\n');
  assert.match(titles, /系统 CPU（全部核心）/);
  assert.match(titles, /系统内存 已用 6 GB \/ 16 GB/);
  assert.match(titles, /Argo 主进程 CPU 2\.5%（可超过 100%）/);
  assert.match(titles, /不含网页进程/);
  assert.match(titles, /页面可见时每 30 秒更新；隐藏时暂停/);
  assert.doesNotMatch(titles, /free|inactive|speculative|Mach|Foundation|公开 API/);
  assert.equal(localDetails({ memory: { usedPercent: 10 } })[0].value, '采样中');
  assert.equal(localDetails({ cpu: { percent: 1 } })[1].value, '读取失败');
  const barHr = { hosts: [{ id: 'm', name: '本地', current: true, local: true, connected: true }], local: { cpu: { percent: 12.6 }, memory: { usedPercent: 37.5 }, argo: { cpuPercent: 2.5, rssBytes: 120 * MB } } };
  const bar = barReading(barHr, LEVELS, hostChoiceFor(hostChoicesForPage(barHr, { pageHost: 'm', activeHost: 'm' }), 'm'));
  assert.equal(bar.title, '本地 Mac · 系统 CPU 13% · 系统内存 38% · Argo 120 MB（不含网页进程） · 点击打开监控');
});

test('U165 host choices: the project\'s host first, labelled 本地 Mac / 远程 · 名字', () => {
  const row = (id, name, current, local = false, connected = true) => ({ id, name, current, local, connected });
  const pick = (hr, own) => hostChoices(hr, own).map((c) => [c.label, c.source.kind, c.source.host]);
  for (const [name, hr, want] of [
    ['plain browser: one host, its name', snap(), [['devbox', 'api', undefined]]],
    ['remote window lists the Mac and other hosts', { hosts: [row('a', '主远程', false), row('m', '本地', false, true), row('b', 'SP 看板机', true), row('c', 'SG', false, false, false)] },
      [['远程 · SP 看板机', 'api', 'b'], ['远程 · 主远程', 'native', 'a'], ['本地 Mac', 'native', 'm']]],
    ['local window reads the Mac directly', { hosts: [row('m', '本地', true, true), row('a', '主远程', false)] },
      [['本地 Mac', 'api', 'm'], ['远程 · 主远程', 'native', 'a']]],
  ]) assert.deepEqual(pick(hr, 'devbox'), want, name);
  // The bar of a local-project window is the Mac's own sample, not 「状态未知」.
  const localHr = { hosts: [row('m', '本地', true, true)], local: { cpu: { percent: 12 }, memory: { usedPercent: 40 } } };
  const bar = barReading(localHr, null, hostChoiceFor(hostChoicesForPage(localHr, { pageHost: 'm', activeHost: 'm' }), 'm'));
  assert.equal(bar.text, 'CPU 12%');
  assert.match(bar.title, /^本地 Mac · 系统 CPU 12%/);
});

test('the bar reads the host of the workspace shown, not the host serving the page', () => {
  // A Mac window (its page host is the Mac) showing first the Mac's own
  // workspace and then one on the dev machine: the reading must follow the
  // workspace, exactly as the monitor's choice does.
  const dev = snap({ host: 'devbox', cpu: { percent: 91 }, memory: { usedPercent: 32 },
    disk: { path: '/', usedPercent: 60, totalBytes: 100 * GB, usedBytes: 60 * GB, availableBytes: 40 * GB } });
  const hr = { hosts: [
    { id: 'mac-local', name: '本地', current: true, connected: true, local: true, resources: null },
    { id: 'dev-box', name: '开发机', current: false, connected: true, resources: dev },
  ], local: { cpu: { percent: 12 }, memory: { usedPercent: 40 } } };
  const directory = [
    { id: 'mac-local', name: '本地', kind: 'local', state: 'online' },
    { id: 'dev-box', name: '开发机', kind: 'remote', state: 'online' },
  ];
  const read = (activeHost) => {
    const choices = hostChoicesForPage(hr, { directory, pageHost: 'mac-local', pageHostName: 'Mac mini', activeHost });
    const choice = hostChoiceFor(choices, activeHost);
    return { choice, bar: barReading(hr, LEVELS, choice) };
  };
  // The Mac's workspace: the Mac's own sample, still called 本地 Mac.
  assert.equal(read('mac-local').choice.id, 'mac-local');
  assert.equal(read('mac-local').bar.text, 'CPU 12%');
  assert.match(read('mac-local').bar.title, /^本地 Mac · 系统 CPU 12%/);
  // Switching the workspace to the dev machine: its CPU and level, its name,
  // and the Mac counted as the other machine — not the Mac's numbers.
  assert.equal(read('dev-box').choice.id, 'dev-box');
  assert.deepEqual([read('dev-box').bar.text, read('dev-box').bar.level], ['CPU 91%', 'bad']);
  assert.match(read('dev-box').bar.title, /^开发机 · CPU 91%.* · 另有 1 台主机 · 点击打开监控$/);
  // Switching back follows immediately (the bar has no timer of its own).
  assert.equal(read('mac-local').bar.text, 'CPU 12%');
});

test('a host known before its first sample is unknown by name, never another machine\'s reading', () => {
  const hr = {
    hosts: [{ id: 'mac-local', name: '本地', current: true, connected: true, local: true, resources: null }],
    local: { cpu: { percent: 12 }, memory: { usedPercent: 40 } },
  };
  const directory = [
    { id: 'mac-local', name: '本地', kind: 'local', state: 'online' },
    { id: 'dev-box', name: '开发机', kind: 'remote', state: 'online' },
  ];
  const choices = hostChoicesForPage(hr, { directory, pageHost: 'mac-local', activeHost: 'dev-box' });
  assert.deepEqual(choices.map((c) => c.id), ['mac-local', 'dev-box'], 'the directory lists it before its first sample');
  const bar = barReading(hr, LEVELS, hostChoiceFor(choices, 'dev-box'));
  assert.deepEqual([bar.text, bar.level], ['CPU —', '']);
  assert.match(bar.title, /^开发机 机器状态未知/);
  // Host ids are UUIDs written lowercased by the shell and the registry; a
  // focus request or saved value in another case names the same host and row.
  assert.equal(hostChoiceFor(choices, 'DEV-BOX').id, 'dev-box');
  const upper = { ...hr, hosts: [...hr.hosts, { id: 'DEV-BOX', name: '开发机', connected: true, resources: snap({ host: 'devbox', cpu: { percent: 91 } }) }] };
  const mixed = hostChoicesForPage(upper, { pageHost: 'mac-local', activeHost: 'dev-box' });
  assert.deepEqual(mixed.map((c) => c.id), ['mac-local', 'DEV-BOX'], 'one row, not a duplicate under the other case');
  assert.equal(barReading(upper, LEVELS, hostChoiceFor(mixed, 'dev-box')).text, 'CPU 91%');
});

test('history merges by time and never grows past keep', () => {
  const held = [pt(0), pt(1), pt(2)];
  assert.deepEqual(mergeHistory(held, [pt(2), pt(3)], 90).map((p) => p.at), [pt(0), pt(1), pt(2), pt(3)].map((p) => p.at));
  assert.equal(mergeHistory(held, [], 90), held);
  let h = [];
  for (let i = 0; i < 1000; i++) h = mergeHistory(h, [pt(i)], 90);
  assert.equal(h.length, 90);
  assert.equal(h[89].at, pt(999).at);
});

function fakeClock() {
  let next = 1;
  const timers = new Map();
  return {
    setTimer(fn, ms) { const id = next++; timers.set(id, { fn, ms }); return id; },
    clearTimer(id) { timers.delete(id); },
    fire() { const all = [...timers.values()]; timers.clear(); for (const t of all) t.fn(); },
    count() { return timers.size; },
    delays() { return [...timers.values()].map((t) => t.ms); },
  };
}

test('subscription: one full read, then 5 s polls for newer points; stop leaves nothing running', async () => {
  const clock = fakeClock();
  const calls = [];
  const states = [];
  let n = 3;
  const feed = createMetricsFeed({
    load: async (since) => { calls.push(since); const hist = since ? [pt(n)] : [pt(0), pt(1), pt(2)]; n++; return metrics({ history: hist }); },
    onData: (s) => states.push(s), ...clock,
  });
  feed.start();
  await flush();
  assert.deepEqual(calls, [undefined], 'the first read asks for the whole history');
  assert.equal(states.at(-1).history.length, 3);
  assert.deepEqual(clock.delays(), [5000], 'refreshSec from the server');
  clock.fire();
  await flush();
  assert.deepEqual(calls, [undefined, Date.parse(pt(2).at)], 'later polls ask only for newer points');
  assert.equal(states.at(-1).history.length, 4);
  feed.stop();
  assert.equal(clock.count(), 0, 'closing the monitor cancels the timer');
  clock.fire();
  await flush();
  assert.equal(calls.length, 2, 'no request after stop');
});

test('subscription pauses while the page is hidden and keeps the last numbers on error', async () => {
  const clock = fakeClock();
  let visible = true, fail = false, calls = 0;
  const states = [];
  const feed = createMetricsFeed({
    load: async () => { calls++; if (fail) throw new Error('网络断开'); return metrics({ history: [pt(0)] }); },
    onData: (s) => states.push(s), isVisible: () => visible, ...clock,
  });
  feed.start();
  await flush();
  assert.equal(calls, 1);
  visible = false;
  feed.pause();
  assert.equal(clock.count(), 0);
  clock.fire();
  await flush();
  assert.equal(calls, 1, 'hidden: no request');
  visible = true;
  fail = true;
  feed.resume();
  await flush();
  assert.equal(calls, 2, 'visible again: reads at once');
  const last = states.at(-1);
  assert.equal(last.error, '网络断开');
  assert.equal(last.history.length, 1, 'the previous points stay on screen');
  assert.equal(last.metrics.host, 'devbox');
  // The next poll after the failure retries and clears the error.
  fail = false;
  clock.fire();
  await flush();
  assert.equal(calls, 3);
  assert.equal(states.at(-1).error, '');
  feed.stop();
});

test('a reply that lands after stop is dropped', async () => {
  const clock = fakeClock();
  let resolve;
  const states = [];
  const feed = createMetricsFeed({ load: () => new Promise((r) => { resolve = r; }), onData: (s) => states.push(s), ...clock });
  feed.start();
  feed.stop();
  resolve(metrics({ history: [pt(0)] }));
  await flush();
  assert.equal(states.length, 1, 'only the initial loading state');
  assert.equal(clock.count(), 0);
});

test('PERF-05: pointTime / lastWindow cache is safe under point.at mutation and in-place array push', () => {
  const p0 = pt(0), p1 = pt(30), p2 = pt(59);
  const history = [p0, p1, p2];
  assert.deepEqual(lastWindow(history, 60 * 60_000).map((p) => p.at), [p0.at, p1.at, p2.at]);

  // Mutate an array in place with a newer point 90 minutes after p0.
  const p3 = pt(90);
  history.push(p3);
  assert.deepEqual(lastWindow(history, 60 * 60_000), [p2, p3], 'in-place push updates cutoff and excludes expired points');

  // Mutate p0.at in place so it now falls inside the last hour before p3.
  p0.at = new Date(T0 + 85 * 60_000).toISOString();
  assert.deepEqual(lastWindow(history, 60 * 60_000), [p0, p2, p3], 'mutating point.at invalidates cached timestamp');
});

test('PERF-05: kpis with { spark: false } preserves all non-spark fields and peaks while omitting spark', () => {
  const history = Array.from({ length: 80 }, (_, i) => pt(i, i === 50 ? { netIn: 9 * MB, netOut: 7 * MB } : {}));
  const m = metrics();
  const full = kpis(m, history);
  const noSpark = kpis(m, history, { spark: false });
  assert.equal(noSpark.length, full.length);
  for (let i = 0; i < full.length; i++) {
    assert.equal(noSpark[i].spark, undefined, `${noSpark[i].key} omits spark`);
    const { spark: _a, ...wantRest } = full[i];
    const { spark: _b, ...gotRest } = noSpark[i];
    assert.deepEqual(gotRest, wantRest, `${noSpark[i].key} preserves all non-spark fields including net peaks`);
  }
  // When net is unsupported and spark: false, windowing is skipped cleanly.
  const noNet = kpis(metrics({ unsupported: ['net', 'diskio'] }), history, { spark: false });
  assert.equal(noNet.find((c) => c.key === 'netIn').unsupported, true);
  assert.equal(noNet.find((c) => c.key === 'cpu').spark, undefined);
});

test('PERF-05: lastHour and charts parity on 1440-point history and empty history', () => {
  const fullDay = Array.from({ length: 1440 }, (_, i) => pt(i));
  const hour = lastHour(fullDay);
  assert.equal(hour.length, 60);
  assert.equal(hour[0].at, fullDay[1380].at);
  assert.equal(hour[59].at, fullDay[1439].at);

  const dayCharts = charts(metrics({ current: pt(1439) }), fullDay, RANGES[2]);
  assert.equal(dayCharts[0].x.length, 1440);
  assert.equal(dayCharts[0].to, Date.parse(fullDay[1439].at));
  assert.equal(dayCharts[0].from, Date.parse(fullDay[1439].at) - 24 * 3600_000);

  const curAt = new Date(T0 + 500 * 60_000).toISOString();
  const emptyCharts = charts(metrics({ current: pt(500, { at: curAt }) }), []);
  assert.equal(emptyCharts[0].x.length, 0);
  assert.equal(emptyCharts[0].to, Date.parse(curAt));
  assert.equal(emptyCharts[0].from, Date.parse(curAt) - 3600_000);
});

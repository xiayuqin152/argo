// Machine monitor (U164) and its one status bar item (D71), without DOM:
// KPI cards, the four time-series charts, the process/index details that used
// to sit in the status bar (OR-027), and the bar's one reading with its level.
import { formatValue } from './chart-model.js';
import { normHostID, sameHostID } from './host-client.js';

export const WINDOW_MS = 60 * 60_000;

// FT25-01: the chart ranges. Longer than an hour comes from loomd as
// 5-minute buckets (mean, with the bucket's highest reading in `max`).
export const RANGES = [
  { label: '1 小时', hours: 1, stepSec: 60 },
  { label: '6 小时', hours: 6, stepSec: 300 },
  { label: '24 小时', hours: 24, stepSec: 300 },
];

// Levels come from loomd with every answer (hostres.Levels, FT25-02): the
// 偏高 line of CPU and memory is the dispatch limit from the tasks config, so
// the bar, the monitor and the task queue use one set of numbers. None are
// built in here; an older loomd without levels gets no colour. CPU is the
// bar's default reading; memory or disk replaces it only when it is at a
// worse level, so the one number shown is the most critical one.
export function level(kind, v, levels) {
  const t = levels?.[kind];
  if (!t || !Number.isFinite(v)) return '';
  return v >= t.bad ? 'bad' : v >= t.warn ? 'warn' : '';
}

// levelsNote says when the dispatch limits could not be read, and which
// numbers are shown instead.
export function levelsNote(levels) {
  if (!levels?.error) return '';
  return `派活上限读取失败（${levels.error}），按 CPU ${levels.cpu?.warn ?? '—'}% / 内存 ${levels.mem?.warn ?? '—'}% 显示`;
}

// The KPI line about the dispatch limit: room left, or how far over.
function limitText(v, l) {
  if (!Number.isFinite(v) || !Number.isFinite(l?.warn)) return '';
  const d = Math.round(Math.abs(l.warn - v));
  return v >= l.warn ? `超过派活上限 ${d}%` : `距派活上限 ${d}%`;
}
const RANK = { '': 0, warn: 1, bad: 2 };

const pct = (v) => formatValue(v, 'percent');
const bytes = (v) => formatValue(v, 'bytes');
const rate = (v) => formatValue(v, 'rate');
const num = (v, d = 2) => (Number.isFinite(v) ? v.toFixed(d) : '—');
// pair is 「612 / 984 GB」: the unit once when both sides share it.
function pair(a, b, unit, sep = ' / ') {
  const x = formatValue(a, unit), y = formatValue(b, unit);
  const ux = x.split(' '), uy = y.split(' ');
  return ux.length === 2 && uy.length === 2 && ux[1] === uy[1] ? `${ux[0]}${sep}${y}` : `${x}${sep}${y}`;
}

// The page's own host row: the shell's current row, or a plain browser's
// single snapshot. This marks the host that serves the page (U133 — read
// directly through the page's own daemon), not the host whose workspace the
// page shows, which is a separate choice (hostChoiceFor).
function ownRow(hr) {
  if (!hr) return null;
  if (!Array.isArray(hr.hosts)) return { name: '', resources: hr };
  return hr.hosts.find((x) => x && x.current) || null;
}

// The selected host's row in the shell's push. A host the directory knows but
// the last push does not (just connected, or its read failed) is described as
// unknown under its own name — never replaced by another machine's numbers.
function rowOfChoice(rows, choice) {
  if (!choice) return null;
  const found = rows.find((x) => x && sameHostID(x.id, choice.id));
  if (found) return found;
  return { id: choice.id, name: choice.name || choice.id, local: choice.kind === 'local', connected: true, resources: null };
}

// needsOwnLevels: the shell push has no remote row for this window (a local
// project, or an old shell), so the bar's levels must come from the page's
// own loomd.
export function needsOwnLevels(hr) {
  return !Array.isArray(hr?.hosts) || !hr.hosts.some((x) => x?.current && !x.local);
}

// barReading is the status bar item: text, level ('' | 'warn' | 'bad') and a
// one-line summary for the hover. `choice` is the host whose workspace the page
// shows, from hostChoicesForPage + hostChoiceFor — the same selection the
// 「监控」 popover makes, so the two never describe different machines. `own` is
// this page's own loomd levels: the Mac's local sample carries none (a
// local-project window reads them from the page's own loomd).
export function barReading(hr, own, choice = null) {
  const rows = Array.isArray(hr?.hosts) ? hr.hosts : null;
  const row = rows ? rowOfChoice(rows, choice) : ownRow(hr);
  const s = row?.resources;
  const others = rows ? rows.filter((x) => x && x.connected !== false && !(row && sameHostID(x.id, row.id))).length : 0;
  const more = others ? ` · 另有 ${others} 台主机` : '';
  if (!s) {
    const local = hr && Object.prototype.hasOwnProperty.call(hr, 'local') ? hr.local : undefined;
    // The Mac's numbers are a local sample, not a server row (U165): shown when
    // the chosen row is the Mac, or when the shell pushed no rows at all (an
    // old shell, whose only machine is this page's).
    if ((row?.local || (rows && rows.length === 0)) && local) {
      const cpu = local.cpu?.percent;
      const lv = level('cpu', cpu, own);
      return {
        text: `CPU ${Number.isFinite(cpu) ? pct(cpu) : '—'}`, level: lv,
        title: [
          '本地 Mac', `系统 CPU ${Number.isFinite(cpu) ? pct(cpu) : '采样中'}`, `系统内存 ${pct(local.memory?.usedPercent)}`,
          local.argo ? `Argo ${bytes(local.argo.rssBytes)}（不含网页进程）` : '',
        ].filter(Boolean).join(' · ') + `${more} · 点击打开监控`,
      };
    }
    return { text: 'CPU —', level: '', title: `${row ? `${row.name} ` : ''}机器状态未知${more} · 点击打开监控` };
  }
  const cpu = s.cpu?.percent;
  const mem = s.memory?.usedPercent;
  // FT47-01: s.disk is the disk with the least room of all Argo writes to;
  // under 5 % / 5 GiB free (low) is 过高 whatever its percentage.
  const disk = s.disk?.usedPercent;
  const many = (s.disks?.length || 0) > 1;
  const diskName = many && s.disk?.path ? `磁盘 ${s.disk.path}` : '磁盘';
  const lvs = s.levels;
  const diskLv = s.disk?.low ? 'bad' : level('disk', disk, lvs);
  let pick = { label: 'CPU', v: cpu, lv: level('cpu', cpu, lvs) };
  for (const c of [{ label: '内存', v: mem, lv: level('mem', mem, lvs) }, { label: diskName, v: disk, lv: diskLv }]) {
    if (RANK[c.lv] > RANK[pick.lv]) pick = c;
  }
  const load = s.load ? `负载 ${num(s.load.one)}${s.load.cpus ? `/${s.load.cpus}` : ''}` : '';
  // 1ca12d42: process memory by name; a process that is not running is left out.
  const procs = (s.processes || []).filter((p) => p?.running).map((p) => `${procName(p)} ${bytes(p.rssBytes)}`);
  const parts = [
    row.name || s.host || '',
    `CPU ${Number.isFinite(cpu) ? pct(cpu) : '采样中'}`,
    load, `内存 ${pct(mem)}`,
    `磁盘 ${s.disk?.path && many ? `${s.disk.path} ` : ''}${pct(disk)}${s.disk?.users?.length ? `（${s.disk.users.join('、')}，剩余 ${bytes(s.disk.availableBytes)}）` : ''}`,
    ...procs,
  ].filter(Boolean);
  return {
    text: `${pick.label} ${Number.isFinite(pick.v) ? pct(pick.v) : '—'}`,
    level: pick.lv,
    title: `${parts.join(' · ')}${more} · 点击打开监控`,
  };
}

function peak(history, key) {
  let m = null;
  for (const p of history) if (Number.isFinite(p[key]) && (m === null || p[key] > m)) m = p[key];
  return m;
}

function sum(a, b) {
  return Number.isFinite(a) && Number.isFinite(b) ? a + b : null;
}

const parsedAt = new WeakMap();
function pointTime(p) {
  if (!p || typeof p !== 'object') return NaN;
  const cached = parsedAt.get(p);
  if (cached && cached.at === p.at) return cached.ts;
  const ts = Date.parse(p.at);
  parsedAt.set(p, { at: p.at, ts });
  return ts;
}

function windowWithTimes(history, ms) {
  if (!history.length) return { points: [], xs: [] };
  const end = pointTime(history[history.length - 1]);
  const cutoff = end - ms;
  const points = [], xs = [];
  for (let i = 0; i < history.length; i++) {
    const p = history[i];
    const t = pointTime(p);
    if (t > cutoff) { points.push(p); xs.push(t); }
  }
  return { points, xs };
}

// window keeps the points of the last hour that ends at the newest point.
export function lastHour(history) { return lastWindow(history, WINDOW_MS); }

// lastWindow keeps the points of the `ms` that end at the newest point.
export function lastWindow(history, ms) {
  return windowWithTimes(history, ms).points;
}

// kpis are the six cards: label, big value, secondary line, level, and the
// sparkline series. An unsupported field says so instead of showing 0.
// WOW-07: sub and extra are one short line each at the 1440 px six-column
// width; what does not fit (the three load averages, what is on the disk,
// the other disks) is in `title`, the card's hover and accessible name.
export function kpis(metrics, history, { spark: includeSpark = true } = {}) {
  const c = metrics?.current || {};
  const disks = metrics?.disks || [];
  const lv = metrics?.levels;
  const no = new Set(metrics?.unsupported || []);
  const { points: h, xs } = (includeSpark || !no.has('net')) ? windowWithTimes(history, WINDOW_MS) : { points: [], xs: [] };
  const spark = (key, unit, color, yMax) => (includeSpark ? { x: xs, unit, yMax, series: [{ key, label: key, color, area: true, values: h.map((p) => p[key] ?? null) }] } : undefined);
  const cpus = metrics?.cpus || c.load?.cpus;
  const unsupported = '本平台不提供此计数';
  const ioSum = includeSpark ? h.map((p) => sum(p.diskRead, p.diskWrite)) : null;
  const iops = sum(c.diskReadOps, c.diskWriteOps);
  const mount = metrics?.diskPath || disks[0]?.path || '';
  const diskTitle = [
    `${mount ? `${mount}：` : ''}已用 ${bytes(c.diskUsed)} / ${bytes(c.diskTotal)}${Number.isFinite(disks[0]?.availableBytes) ? `，剩余 ${bytes(disks[0].availableBytes)}` : ''}`,
    disks[0]?.users?.length ? `放着：${disks[0].users.join('、')}` : '',
    ...disks.slice(1).map((d) => `另一块 ${d.path}：${pct(d.usedPercent)}${d.users?.length ? `（${d.users.join('、')}）` : ''}`),
  ].filter(Boolean).join('\n');
  return [
    {
      key: 'cpu', label: 'CPU', value: Number.isFinite(c.cpu) ? pct(c.cpu) : '—', level: level('cpu', c.cpu, lv),
      sub: `负载 ${num(c.load?.one, 1)}${cpus ? ` · ${cpus}\u00a0核` : ''}`,
      title: `平均负载：1 分钟 ${num(c.load?.one, 1)} · 5 分钟 ${num(c.load?.five, 1)} · 15 分钟 ${num(c.load?.fifteen, 1)}${cpus ? `（${cpus} 核）` : ''}`,
      extra: limitText(c.cpu, lv?.cpu),
      spark: spark('cpu', 'percent', 'var(--data-1)', 100),
    },
    {
      key: 'mem', label: '内存', value: pct(c.memPercent), level: level('mem', c.memPercent, lv),
      sub: `已用 ${pair(c.memUsed, c.memTotal, 'bytes')}`,
      extra: limitText(c.memPercent, lv?.mem),
      spark: spark('memUsed', 'bytes', 'var(--data-1)', c.memTotal || undefined),
    },
    {
      // FT47-01: the disk with the least room; its mount point on the third line.
      key: 'disk', label: '磁盘用量', value: pct(c.diskPercent),
      level: disks[0]?.low ? 'bad' : level('disk', c.diskPercent, lv),
      sub: `已用 ${pair(c.diskUsed, c.diskTotal, 'bytes')}`,
      extra: mount ? `挂载点 ${mount}${disks.length > 1 ? ` · 另 ${disks.length - 1} 块` : ''}` : undefined,
      title: diskTitle,
      spark: spark('diskUsed', 'bytes', 'var(--data-1)', c.diskTotal || undefined),
    },
    no.has('net')
      ? { key: 'netIn', label: '网络入站', value: '不支持', sub: unsupported, unsupported: true }
      : { key: 'netIn', label: '网络入站', value: rate(c.netIn), sub: `近 1 小时峰值 ${rate(peak(h, 'netIn'))}`, spark: spark('netIn', 'rate', 'var(--data-1)') },
    no.has('net')
      ? { key: 'netOut', label: '网络出站', value: '不支持', sub: unsupported, unsupported: true }
      : { key: 'netOut', label: '网络出站', value: rate(c.netOut), sub: `近 1 小时峰值 ${rate(peak(h, 'netOut'))}`, spark: spark('netOut', 'rate', 'var(--data-2)') },
    no.has('diskio')
      ? { key: 'diskio', label: '磁盘 I/O', value: '不支持', sub: unsupported, unsupported: true }
      : {
        key: 'diskio', label: '磁盘 I/O', value: rate(sum(c.diskRead, c.diskWrite)),
        sub: `读 ${pair(c.diskRead, c.diskWrite, 'rate', ' · 写 ')}`,
        extra: `${Number.isFinite(iops) ? Math.round(iops) : '—'}\u00a0IOPS`,
        title: `读 ${rate(c.diskRead)} · 写 ${rate(c.diskWrite)}`,
        spark: includeSpark ? { x: xs, unit: 'rate', series: [{ key: 'diskio', label: '读写', color: 'var(--data-1)', area: true, values: ioSum }] } : undefined,
      },
  ];
}

// charts are the 2×2 time series of the last hour, one point a minute.
export function charts(metrics, history, range = RANGES[0]) {
  const span = range.hours * 3600_000;
  const { points: h, xs } = windowWithTimes(history, span);
  // Aggregated buckets also carry the highest reading of each bucket.
  const agg = h.some((p) => p.max);
  const maxCol = (key) => h.map((p) => p.max?.[key] ?? null);
  const end = xs.length ? xs[xs.length - 1] : Date.parse(metrics?.current?.at || '') || 0;
  const from = end - span;
  const gap = (metrics?.stepSec || metrics?.intervalSec || 60) * 1000 * 1.5;
  const no = new Set(metrics?.unsupported || []);
  const col = (key) => h.map((p) => p[key] ?? null);
  const base = { x: xs, from, to: end, gap };
  const cpus = metrics?.cpus;
  // FT25-02: the dispatch limits as dashed lines (「离放行还差多少」).
  const lv = metrics?.levels;
  const memTotal = metrics?.current?.memTotal;
  const limit = (v, label) => (Number.isFinite(v) && v > 0 ? [{ value: v, label }] : []);
  const out = [
    {
      ...base, key: 'cpu', title: 'CPU', unit: 'percent', yMax: 100,
      // FT25-03: who used the CPU in that minute (a bucket: its busiest one).
      // From another host the names are stripped (BG46-01): nothing to say.
      notes: h.map((p) => (p.top?.some((t) => t.name) ? `主要占用：${p.top.filter((t) => t.name).map((t) => `${t.name} ${t.cpu}%`).join('、')}` : '')),
      refs: limit(lv?.cpu?.warn, `派活上限 ${lv?.cpu?.warn}%`),
      series: [
        { key: 'cpu', label: agg ? '占用（均值）' : '占用', color: 'var(--data-1)', area: true, values: col('cpu') },
        ...(agg ? [{ key: 'cpuMax', label: '占用（最高）', color: 'var(--data-3)', values: maxCol('cpu') }] : []),
        ...(no.has('iowait') ? [] : [{ key: 'iowait', label: 'I/O 等待', color: 'var(--data-2)', values: col('iowait') }]),
      ],
    },
    {
      ...base, key: 'load', title: '平均负载', unit: 'number',
      series: [
        { key: 'one', label: '1 分钟', color: 'var(--data-1)', values: h.map((p) => p.load?.one ?? null) },
        { key: 'five', label: '5 分钟', color: 'var(--data-2)', values: h.map((p) => p.load?.five ?? null) },
        { key: 'fifteen', label: '15 分钟', color: 'var(--data-3)', values: h.map((p) => p.load?.fifteen ?? null) },
      ],
      refs: [
        ...(cpus ? [{ value: cpus, label: `${cpus} 核` }] : []),
        ...(cpus && lv?.maxLoad > 0 ? limit(+(lv.maxLoad * cpus).toFixed(1), `派活上限 负载 ${+(lv.maxLoad * cpus).toFixed(1)}`) : []),
      ],
    },
    {
      ...base, key: 'mem', title: '内存', unit: 'bytes', yMax: memTotal || undefined,
      refs: memTotal ? limit(lv?.mem?.warn > 0 ? memTotal * lv.mem.warn / 100 : NaN, `派活上限 ${lv?.mem?.warn}%`) : [],
      series: [
        { key: 'memUsed', label: agg ? '已用（均值）' : '已用', color: 'var(--data-1)', area: true, values: col('memUsed') },
        ...(agg ? [{ key: 'memMax', label: '已用（最高）', color: 'var(--data-2)', values: maxCol('memUsed') }] : []),
      ],
    },
  ];
  if (!no.has('net')) {
    out.push({
      ...base, key: 'net', title: '网络', unit: 'rate',
      series: [
        { key: 'netIn', label: '入站', color: 'var(--data-1)', area: true, values: col('netIn') },
        { key: 'netOut', label: '出站', color: 'var(--data-2)', values: col('netOut') },
      ],
    });
  }
  return out;
}

const procName = (p) => (p.name === 'vscode' ? 'VS Code' : p.name);

// processDetails are the numbers OR-027 had put into the status bar: the
// RSS of loomd/ptyd/VS Code by name and the code index, from
// /api/host/resources. A process that does not exist is left out (1ca12d42).
export function processDetails(s) {
  if (!s) return [];
  const out = [];
  for (const p of s.processes || []) {
    if (!p?.running) continue;
    const name = procName(p);
    out.push({ label: name, value: bytes(p.rssBytes), title: `${name}（pid ${p.pid}${p.processCount > 1 ? `，${p.processCount} 个进程` : ''}）常驻内存` });
  }
  if (s.index?.roots) {
    const ix = s.index;
    out.push({
      label: '索引', value: `~${bytes(ix.estimatedBytes)}`,
      title: `${ix.roots} 个根、${ix.files} 个文件、${ix.symbols} 个符号；${ix.sharedProcess ? '与 Argo 同进程，无法单列真实 RSS；' : ''}${ix.estimate || ''}`,
    });
  }
  return out;
}

// localDetails is the Mac shell's own sample (LocalResources.swift), in the
// user-facing words of 8300ac1b: system CPU/memory, the Argo main process
// without web processes, the cadence; the formulas are in
// docs/local-resources.md, not here.
const CADENCE = '页面可见时每 30 秒更新；隐藏时暂停';
export function localDetails(local) {
  if (local === undefined) return [];
  if (!local) return [{ label: '本地 Mac', value: '读取失败', title: '本地资源暂时不可用（读取失败）' }];
  const cpu = local.cpu?.percent, m = local.memory, a = local.argo;
  const out = [
    { label: '本地 CPU', value: Number.isFinite(cpu) ? pct(cpu) : '采样中', title: `${Number.isFinite(cpu) ? `系统 CPU（全部核心）` : '系统 CPU：采样中，下一次刷新显示'}\n${CADENCE}` },
    { label: '本地内存', value: m ? pct(m.usedPercent) : '读取失败', title: `${m ? `系统内存 已用 ${bytes(m.usedBytes)} / ${bytes(m.totalBytes)}` : '系统内存：读取失败'}\n${CADENCE}` },
  ];
  if (a) out.push({ label: 'Argo', value: bytes(a.rssBytes), title: `Argo 主进程 CPU ${Number.isFinite(a.cpuPercent) ? `${a.cpuPercent.toFixed(1)}%（可超过 100%）` : '—'} · 内存 ${bytes(a.rssBytes)}（不含网页进程）\n${CADENCE}` });
  else out.push({ label: 'Argo', value: '读取失败', title: 'Argo 主进程：读取失败' });
  return out;
}

// hostChoices lists what the monitor can switch between: this page's own
// loomd first (read directly), then every other connected host the Mac shell
// knows (read through the shell). A plain browser has exactly one.
// U165: each choice says which machine it is. `label` is what the title and
// the switcher show: 「本地 Mac」 for the Mac's own runtime, 「远程 · 名字」 for
// a dev machine the Mac shell connects to, the host name in a plain browser.
export function hostLabel(choice) {
  if (choice.kind === 'local') return '本地 Mac';
  if (choice.kind === 'remote') return `远程 · ${choice.name}`;
  return choice.name;
}

export function hostChoices(hr, ownName = '', ownID = '') {
  const rows = Array.isArray(hr?.hosts) ? hr.hosts.filter((x) => x && x.connected !== false && x.id) : [];
  const native = Array.isArray(hr?.hosts);
  const kind = (r) => (r.local ? 'local' : 'remote');
  // This window's host is read directly. Inside the shell a window with no
  // row of its own (an old shell) is still one of its hosts: say 本地 only
  // when the shell marked the row.
  const own = rows.find((x) => x.current);
  const id = own?.id || ownID;
  const out = [{ id, name: own?.name || ownName || '本窗口主机', kind: own ? kind(own) : native ? 'remote' : '', source: { kind: 'api', ...(id ? { host: id } : {}) } }];
  for (const r of rows) if (!r.current) out.push({ id: r.id, name: r.name || r.id, kind: kind(r), source: { kind: 'native', host: r.id } });
  return out.map((c) => ({ ...c, label: hostLabel(c) }));
}

// hostChoicesForPage is the one host list the 「监控」 popover and the status
// bar work from: the shell's pushed rows, merged with the connection directory
// so a just-connected host is selectable before its first sample, then
// hostChoices' order (this page's host first, labelled 本地 Mac / 远程 · 名字).
// A plain browser's single snapshot stays that page's own host.
export function hostChoicesForPage(hr, { directory = [], pageHost = '', pageHostName = '', activeHost = '' } = {}) {
  if (Array.isArray(hr?.hosts)) {
    const known = new Map(directory.map((k) => [normHostID(k.id), k]));
    const rows = new Map(hr.hosts.filter((r) => r && r.id).map((r) => {
      const k = known.get(normHostID(r.id));
      return [normHostID(r.id), k ? { ...r, connected: k.state === 'online' } : r];
    }));
    for (const k of directory) {
      if (k.state !== 'online' || rows.has(normHostID(k.id))) continue;
      rows.set(normHostID(k.id), { id: k.id, name: k.name, local: k.kind === 'local',
        current: sameHostID(k.id, pageHost), connected: true });
    }
    hr = { ...hr, hosts: [...rows.values()] };
  }
  const ownID = Array.isArray(hr?.hosts) ? pageHost : activeHost;
  const name = sameHostID(ownID, pageHost) ? pageHostName : directory.find((k) => sameHostID(k.id, ownID))?.name || ownID;
  return hostChoices(hr, name, ownID);
}

// hostChoiceFor is the host whose workspace the page shows (activeHostID), out
// of those choices. The bar and the monitor both call it, so they cannot
// disagree about which machine the numbers describe. A host the page cannot
// offer falls back to the first choice, the page's own host.
export function hostChoiceFor(choices, activeHost) {
  return choices.find((c) => sameHostID(c.id, activeHost)) || choices[0] || null;
}

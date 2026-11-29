// Pure parts of 性能诊断 (perfdiag.js): percentile summaries, counter deltas and
// the shape of the report that loomd stores. No DOM, so node tests cover it.

export const SAMPLE_MS = 20000;
export const TIMER_MS = 20;      // setTimeout cadence of the lateness probe
export const NATIVE_PING_MS = 2000;

const round = (x) => Math.round(x * 10) / 10;
const rowCount = (n) => Number.isInteger(n) && n >= 0 ? n : null;

// One O(1), content-free projection of xterm's public API. Always read the
// normal buffer, even while an alternate-screen program is active. These are
// physical buffer rows (including wrapped rows), not logical lines or bytes.
export function terminalBufferSnapshot(pane, settingsScrollback) {
  const state = {
    hostID: pane.hostID, id: pane.id, key: pane.key, ws: pane.ws ?? null,
    visible: pane.visible, opened: !!pane.opened, released: !!pane.released,
    settingsScrollback: rowCount(settingsScrollback),
    scrollback: null, normal: { baseY: null, length: null }, rows: null, activeBuffer: null,
    unavailableReason: null,
  };
  if (state.released || !pane.term) {
    state.unavailableReason = state.released ? 'released' : 'not-initialized';
    return state;
  }
  const term = pane.term, normal = term.buffer?.normal;
  state.scrollback = rowCount(term.options?.scrollback);
  state.normal = { baseY: rowCount(normal?.baseY), length: rowCount(normal?.length) };
  state.rows = rowCount(term.rows);
  const active = term.buffer?.active?.type;
  state.activeBuffer = active === 'normal' || active === 'alternate' ? active : null;
  if (state.scrollback === null || state.normal.baseY === null || state.normal.length === null || state.rows === null || state.activeBuffer === null) {
    state.unavailableReason = state.opened ? 'public-values-unavailable' : 'not-opened';
  }
  return state;
}

function terminalBufferNumbers(buffers) {
  if (!buffers?.length) return [];
  const rows = (n) => n === null ? '不可用' : `${n} 行`;
  const reasons = {
    released: '实例已释放',
    'not-initialized': '实例未初始化',
    'not-opened': '实例未打开，部分公共数值不可用',
    'public-values-unavailable': '部分公共数值不可用',
  };
  return [
    ['普通终端池口径', '采样结束时的普通终端池实例（含隐藏缓存，不含任务过程窗格）；物理缓冲行含自动折行。回看上限约束 normal 历史区，屏幕行单列。'],
    ...buffers.map((b) => [
      `终端 ${b.hostID} / ${b.id}`,
      [
        b.visible ? '可见' : '隐藏缓存', b.opened ? '已打开' : '未打开', b.released ? '已释放' : '未释放',
        `设置目标 ${rows(b.settingsScrollback)}`, `实例回看上限 ${rows(b.scrollback)}`,
        `normal 历史区 baseY ${rows(b.normal.baseY)}`, `屏幕 rows ${rows(b.rows)}`,
        `normal 总行数 length ${rows(b.normal.length)}`,
        `当前屏 ${b.activeBuffer === 'normal' ? 'normal（普通屏）' : b.activeBuffer === 'alternate' ? 'alternate（备用屏）' : '不可用'}`,
        ...(b.unavailableReason ? [reasons[b.unavailableReason]] : []),
      ].join('；'),
    ]),
  ];
}

// n / mean / p50 / p95 / p99 / max of the finite values (nearest rank).
export function summarize(values) {
  const v = values.filter(Number.isFinite).sort((a, b) => a - b);
  if (!v.length) return { n: 0 };
  const at = (p) => v[Math.min(v.length - 1, Math.max(0, Math.ceil(p * v.length) - 1))];
  return {
    n: v.length,
    mean: round(v.reduce((a, b) => a + b, 0) / v.length),
    p50: round(at(0.5)), p95: round(at(0.95)), p99: round(at(0.99)), max: round(v[v.length - 1]),
  };
}

// How many values exceed each limit: {gt50: 3, gt100: 1, ...}.
export function over(values, limits = [50, 100, 500, 1000]) {
  const v = values.filter(Number.isFinite);
  return Object.fromEntries(limits.map((l) => [`gt${l}`, v.filter((x) => x > l).length]));
}

// Counters that moved between two snapshots (after - before), zero ones left out.
export function deltaOf(before = {}, after = {}) {
  const out = {};
  for (const k of new Set([...Object.keys(before), ...Object.keys(after)])) {
    const d = (after[k] || 0) - (before[k] || 0);
    if (d) out[k] = d;
  }
  return out;
}

// Per-terminal traffic during the sample; a terminal opened or closed in the
// window is reported with what it has/had.
export function termDelta(before = {}, after = {}) {
  const out = {};
  for (const id of Object.keys(after)) out[id] = deltaOf(before[id] || {}, after[id]);
  return out;
}

export const perSecond = (delta, ms) => Object.fromEntries(Object.entries(delta).map(([k, v]) => [k, round(v / (ms / 1000))]));

// What a reader should look at first. Wording states what was measured.
export function findings({ inner, native, mainThread }) {
  const out = [];
  const w = native?.webView;
  if (w && inner && (Math.abs(w.w - inner.w) > 2 || Math.abs(w.h - inner.h) > 2)) {
    out.push(`页面内部尺寸 ${inner.w}×${inner.h} 与原生 WKWebView ${w.w}×${w.h} 不一致：页面没有跟上窗口尺寸`);
  }
  // A page is fitted to its pane (U148): a tab below 100% is what that looks like when the page needs
  // more width than the pane has. Each one is named with why. A pinch/smart zoom is the user's (the
  // adaptive fit pauses for it); an adaptive pageZoom outside 67–100% is what the fit cannot produce.
  for (const v of native?.browserViews || []) {
    const pageZoom = Number(v.pageZoom) || 1, magnification = Number(v.magnification) || 1;
    const factor = pageZoom * magnification;
    if (Math.abs(factor - 1) <= 0.01 && Math.abs(magnification - 1) <= 0.01) continue;
    const manual = v.mode === 'manual';
    const magnified = Math.abs(magnification - 1) > 0.01;
    const why = magnified ? '用户触控板捏合/智能缩放，自适应暂停'
      : manual ? '用户为这个站点设的缩放'
      : `自适应窗格宽度${v.fitMin ? `，页面最小宽度约 ${v.fitMin} px` : ''}`;
    const odd = !manual && !magnified && (pageZoom > 1.005 || pageZoom < 0.665);
    out.push(`浏览器标签 ${v.tab} 的页面缩放是 ${Math.round(factor * 100)}%（${why}；pageZoom ${v.pageZoom} × magnification ${v.magnification}）${odd ? '：不是自适应（67%–100%）能产生的缩放' : ''}`);
  }
  const rtt = mainThread?.nativeRtt;
  if (rtt && rtt.sent > rtt.answered) out.push(`原生壳 ${rtt.sent} 次探测只回了 ${rtt.answered} 次：壳的主线程或消息通道被占满`);
  // The shell's own notes (e.g. a local preference that failed to decode and
  // was backed up as <key>.corrupt) belong here, not only in the system log.
  for (const note of native?.diagnostics || []) if (typeof note === 'string' && note) out.push(note);
  const t = mainThread?.timers?.lateness;
  if (t?.n && (t.p95 > 100 || t.max > 1000)) out.push(`页面主线程抖动明显：定时器迟到 p95 ${t.p95} ms，最大 ${t.max} ms`);
  return out;
}

// What the result dialog shows (FT155-01): the findings, or that nothing stood
// out, and a few numbers a reader asks for first.
export function resultOf(report) {
  const seconds = Math.round((report?.durationMs || 0) / 1000);
  const t = report?.mainThread?.timers?.lateness;
  const lt = report?.mainThread?.longtasks;
  const panes = report?.panes || [];
  const count = (kind) => `${panes.filter((p) => p.kind === kind).length} 个`;
  return {
    seconds,
    findings: report?.findings?.length ? report.findings : [`这 ${seconds} 秒里没发现明显问题`],
    numbers: [
      ['定时器迟到 p95 / 最大', t?.n ? `${t.p95} ms / ${t.max} ms` : '—'],
      ['长任务', lt?.supported ? `${lt.n} 次，最长 ${lt.maxMs} ms` : '这个浏览器不提供'],
      ['普通终端池（不含任务过程窗格）', report?.terminalBuffers ? `${report.terminalBuffers.length} 个` : '未采集'],
      ['浏览器窗格', count('browser')],
      ...terminalBufferNumbers(report?.terminalBuffers),
    ],
  };
}

export function buildReport({ startedAt, ms, page, layout, timers, frames, longtasks, nativeRtt, native, counters, terminals, dom, heap, local, panes, terminalBuffers, clicks }) {
  const delta = deltaOf(counters?.before, counters?.after);
  const mainThread = {
    timers: { intervalMs: TIMER_MS, lateness: summarize(timers), ...over(timers) },
    frames: { count: frames.length + 1, interval: summarize(frames), ...over(frames) },
    longtasks,
    nativeRtt: nativeRtt ? { ...nativeRtt, rtt: summarize(nativeRtt.rtt) } : null,
  };
  return {
    schema: 1,
    startedAt: new Date(startedAt).toISOString(),
    durationMs: Math.round(ms),
    findings: findings({ inner: layout?.inner, native, mainThread }),
    page,
    layout: { ...layout, native: native || null },
    mainThread,
    counters: { delta, perSecond: perSecond(delta, ms) },
    terminals: termDelta(terminals?.before, terminals?.after),
    terminalBuffers: terminalBuffers || [],
    panes,
    dom,
    heap: heap || null,
    hostResourcesLocal: local || null,
    clicks: clicks || null,
  };
}

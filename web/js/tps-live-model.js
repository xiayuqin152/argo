// Pure model for the usage popover's 「实时」 section (U162): the throughput
// curve, the first-token latency of the calls whose transcript records it,
// the recorded usage, and the status bar's speed suffix. No DOM here, so the
// node tests drive every rule directly.
//
// The server (GET /api/tps/history?range=1h&step=60s) answers one value per
// minute for the last hour: `total` is the completed output rate the TPS
// meter has always served, `usage` is the native token accounting of the
// calls that completed in that minute (input, output, cache read, cache
// write, requests, and Codex's first-token time). A call contributes its
// whole counters to the minute it completed in; the throughput chart is that
// minute's tokens, and its TPS variant is the same figure over 60 seconds.
import { clockText, formatValue } from './chart-model.js';
import { formatTokens } from './usage.js';

// The four throughput switches, in the order the reference dashboard uses.
export const THROUGHPUT_METRICS = [
  { id: 'tpm', label: 'TPM', unit: 'tokens', unitLabel: 'tok/分', field: 'total' },
  { id: 'tps', label: 'TPS', unit: 'number', unitLabel: 'tok/s', field: 'total', perSecond: true },
  { id: 'outTpm', label: '输出 TPM', unit: 'tokens', unitLabel: 'tok/分', field: 'output' },
  { id: 'outTps', label: '输出 TPS', unit: 'number', unitLabel: 'tok/s', field: 'output', perSecond: true },
];

export const DEFAULT_THROUGHPUT = 'tpm';
export const DEFAULT_RECORDED = 'tokens';
export const DEFAULT_MODE = 'cum';

export function throughputMetric(id) {
  return THROUGHPUT_METRICS.find((m) => m.id === id) || THROUGHPUT_METRICS[0];
}

// usageAvailable is false for an older server (or a remote host still on an
// older Argo) that answers the history without the token accounting: the
// section then says so instead of drawing zeros.
export function usageAvailable(history) {
  const u = history?.usage;
  return !!u && Array.isArray(u.output) && Array.isArray(history.total) && u.output.length === history.total.length;
}

// buckets is the minute grid the history covers: x is each bucket's start in
// milliseconds, ascending. A history without a usable start or step has none.
export function buckets(history) {
  const n = history?.total?.length || 0;
  const start = Date.parse(history?.start || '');
  const step = (history?.step || 0) * 1000;
  if (!n || !Number.isFinite(start) || !(step > 0)) return [];
  return Array.from({ length: n }, (_, i) => start + i * step);
}

// partialLast marks the final bucket, which covers the current, unfinished
// minute: its value still grows.
const lastNote = (xs) => xs.map((_, i) => (i === xs.length - 1 ? '这一分钟还没结束，数值还会增长' : ''));

function usageArray(history, key, n) {
  const list = history?.usage?.[key];
  if (!Array.isArray(list)) return new Array(n).fill(0);
  return Array.from({ length: n }, (_, i) => Number.isFinite(list[i]) ? list[i] : 0);
}

// totalTokens is one bucket's four-counter total: input + output + cache read
// + cache write. It is the same figure the status bar's 「今日 Token」 counts.
export function totalTokens(history, i) {
  const u = history?.usage;
  if (!u) return 0;
  return (u.input?.[i] || 0) + (u.output?.[i] || 0) + (u.cacheRead?.[i] || 0) + (u.cacheWrite?.[i] || 0);
}

// throughputValues is the selected metric per bucket.
export function throughputValues(history, id) {
  const m = throughputMetric(id);
  const n = history?.total?.length || 0;
  const values = Array.from({ length: n }, (_, i) => (m.field === 'total' ? totalTokens(history, i) : (history?.usage?.output?.[i] || 0)));
  const seconds = history?.step;
  if (!Number.isFinite(seconds) || !(seconds > 0)) return values.map(() => null);
  return values.map((v) => v * (m.perSecond ? 1 : 60) / seconds);
}

// The headline is the chart's current bucket in the selected metric. Both
// use the full bucket window, including the unfinished current minute; the
// separate 10 s output-only rate belongs to the status bar, not this figure.
export function throughputHeadline(history, id) {
  const m = throughputMetric(id);
  const seconds = history?.step;
  const window = seconds === 60 ? '本分钟' : Number.isFinite(seconds) && seconds > 0 ? `当前 ${seconds} 秒` : '';
  const label = `${window}${m.perSecond && window ? '平均' : ''}${m.field === 'total' ? '总吞吐量（含缓存）' : '输出吞吐量'}`;
  const value = usageAvailable(history) ? throughputValues(history, id).at(-1) : null;
  const text = Number.isFinite(value) ? `${formatValue(value, m.unit)} ${m.unitLabel}` : '—';
  const title = Number.isFinite(value) ? `${label}：${text}；按 ${seconds} 秒平均，当前时段尚未结束` : '暂无吞吐量读数';
  return { text, label, title };
}

// throughputChart is the chart component's data for one metric.
export function throughputChart(history, id) {
  const m = throughputMetric(id);
  const x = buckets(history);
  return {
    title: `吞吐量 ${m.label}`,
    x,
    unit: m.unit,
    unitLabel: m.unitLabel,
    series: [{ key: 'throughput', label: m.unitLabel, color: 'var(--data-1)', values: throughputValues(history, id), area: true }],
    notes: lastNote(x),
  };
}

// ttftChart is the average native time to first token per minute, in seconds.
// Only Codex writes that time into its transcript; a minute without a Codex
// call stays null (a line break), never 0. null when no call reported one.
export function ttftChart(history) {
  if (!usageAvailable(history)) return null;
  const x = buckets(history);
  const counts = usageArray(history, 'ttftRequests', x.length);
  const values = Array.from({ length: x.length }, (_, i) => (counts[i] > 0 ? (history.usage.ttft?.[i] || 0) / 1000 : null));
  if (!values.some((v) => v !== null)) return null;
  return {
    title: '首 Token 延迟',
    x,
    unit: 'number',
    unitLabel: '秒',
    series: [{ key: 'ttft', label: '秒', color: 'var(--data-3)', values, area: true }],
    notes: lastNote(x),
  };
}

// ttftSamples counts the calls in the hour whose transcript recorded a first
// token time; the card's note names the coverage (Codex only).
export function ttftSamples(history) {
  if (!usageAvailable(history)) return 0;
  return usageArray(history, 'ttftRequests', history.usage.ttftRequests?.length || 0).reduce((a, b) => a + b, 0);
}

const RECORDED_METRICS = {
  tokens: { unit: 'tokens', unitLabel: 'tok', perMinute: 'tok/分', title: '已记录 Token' },
  requests: { unit: 'number', unitLabel: '次', perMinute: '次/分', title: '已记录请求' },
};

export function recordedMetric(id) {
  return RECORDED_METRICS[id] ? id : DEFAULT_RECORDED;
}

// recordedValues is the selected recorded figure per bucket, or its running
// sum over the hour when mode is 「累计」.
export function recordedValues(history, id = DEFAULT_RECORDED, mode = DEFAULT_MODE) {
  const n = history?.total?.length || 0;
  const base = id === 'requests'
    ? usageArray(history, 'requests', n)
    : Array.from({ length: n }, (_, i) => totalTokens(history, i));
  if (mode !== 'cum') return base;
  let sum = 0;
  return base.map((v) => (sum += v));
}

// recordedChart is the 「已记录用量」 chart. Cumulative starts at the first
// bucket of the hour; per-minute is that bucket's recorded figure.
export function recordedChart(history, id = DEFAULT_RECORDED, mode = DEFAULT_MODE) {
  const m = RECORDED_METRICS[recordedMetric(id)];
  const x = buckets(history);
  const cumulative = mode === 'cum';
  const label = cumulative ? m.unitLabel : m.perMinute;
  return {
    title: cumulative ? `${m.title}（近 1 小时累计）` : `${m.title}（每分钟）`,
    x,
    unit: m.unit,
    unitLabel: label,
    series: [{ key: 'recorded', label, color: 'var(--data-2)', values: recordedValues(history, id, mode), area: true }],
    notes: cumulative ? x.map(() => '') : lastNote(x),
  };
}

// liveSummary is the section's one-line figure: the hour's recorded tokens
// and requests, and the output tokens that are part of the total.
export function liveSummary(history) {
  const n = history?.total?.length || 0;
  if (!usageAvailable(history)) return null;
  const sum = (key) => usageArray(history, key, n).reduce((a, b) => a + b, 0);
  return { tokens: sum('input') + sum('output') + sum('cacheRead') + sum('cacheWrite'), output: sum('output'), requests: sum('requests') };
}

// speedSuffix is the status bar's short live figure (「 · 85 tok/s」), empty
// when nothing is being generated. A call still running has no completed
// output yet, so the estimate carries the number and gets a 「~」.
export function speedSuffix(sample) {
  const rate = sample?.rate || 0;
  const estimated = sample?.estimated || 0;
  const speed = rate + estimated;
  if (!(speed >= 0.5)) return '';
  const n = Math.round(speed);
  const text = n > 0 ? String(n) : '<1';
  return ` · ${rate > 0 ? '' : '~'}${text} tok/s`;
}

export function speedTitle(sample) {
  const rate = sample?.rate || 0;
  const estimated = sample?.estimated || 0;
  const n = Math.round(rate + estimated);
  if (!(rate + estimated >= 0.5)) return '';
  const part = estimated > 0 ? `${n} tok/s（进行中的调用按模型近期速度估算）` : `${n} tok/s`;
  return `最近 10 秒的输出速度：${part}`;
}

// liveStatusText names what the section shows and when it last read. An old
// server without the usage series says so; a failed read keeps the reason
// visible instead of showing an empty chart.
export function liveStatusText(history, error) {
  if (error) {
    return history
      ? `实时数据读取失败：${error}（显示的是上次读数）`
      : `实时数据读取失败：${error}`;
  }
  if (!history) return '正在读取本地 transcript…';
  if (!usageAvailable(history)) return '当前连接的 Argo 版本还不支持实时用量，升级后这里会显示曲线';
  const s = liveSummary(history);
  const at = Date.parse(history.now || '');
  const when = Number.isFinite(at) ? ' · 更新于 ' + clockText(at, { seconds: true }) : '';
  return `近 1 小时 · ${formatTokens(s?.tokens) || '0'} Token · ${s?.requests || 0} 次请求${when}`;
}

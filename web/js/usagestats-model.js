// Pure formatting/model helpers for the usage statistics UI. No DOM or
// browser globals, so the node tests can load this module directly.
import { formatTokens } from './usage.js';
import { taggedName } from './sidebar-model.js';

// totalOf is the four-counter token total, tolerant of an older server that
// omits `total`.
export function totalOf(bucket) {
  if (!bucket) return 0;
  if (Number.isFinite(bucket.total)) return bucket.total;
  return (bucket.input || 0) + (bucket.output || 0) + (bucket.cacheRead || 0) + (bucket.cacheWrite || 0);
}

// freshOf is the main figure (US-03): input + output + cache write, without
// cache reads. Cache reads are ~96% of the four-counter total on a busy day,
// so a total that includes them says little about what was actually spent.
export function freshOf(bucket) {
  if (!bucket) return 0;
  return (bucket.input || 0) + (bucket.output || 0) + (bucket.cacheWrite || 0);
}

// metricOf is the figure the panel shows: freshOf by default, the
// four-counter total when the user switched to 「含缓存读」.
export function metricOf(bucket, withCache = false) {
  return withCache ? totalOf(bucket) : freshOf(bucket);
}

// cacheHitPercent is cache reads over the whole prompt (input + cache read +
// cache write), the gateway's 「命中缓存 / 总 Prompt」. Claude's input excludes
// both cache counters, so input alone would make every kiro call 100%. null
// when there was no prompt at all.
export function cacheHitPercent(bucket) {
  const prompt = (bucket?.input || 0) + (bucket?.cacheRead || 0) + (bucket?.cacheWrite || 0);
  return prompt > 0 ? Math.round(((bucket.cacheRead || 0) * 100) / prompt) : null;
}

// usageIndicatorText is the compact status-bar label: 「今日 1.2亿 · 缓存 96%」.
// 默认主数字采用四项合计（含缓存读），与用户期望的总 token 口径一致；缓存命中率仍单独展示。
// Unknown (no response yet, or the first background scan still running) is an ellipsis,
// never a fabricated 0; a completed empty scan is a real 0.
export function usageIndicatorText(summary) {
  if (!summary || (summary.scanning && !summary?.totals?.requests)) return '今日 …';
  const bucket = summary.today || summary.daily?.[summary.daily.length - 1];
  const hit = cacheHitPercent(bucket);
  return '今日 ' + (formatTokens(totalOf(bucket)) || '0') + (hit === null ? '' : ` · 缓存 ${hit}%`);
}

export function usageIndicatorTitle(summary) {
  if (!summary) return '用量统计：正在读取';
  const b = summary.today || {};
  const hit = cacheHitPercent(b);
  const lines = [
    `今日 Token ${formatTokens(totalOf(b)) || '0'}（未缓存输入 + 输出 + 缓存读 + 缓存写，含缓存读）· ${b.requests || 0} 次请求`,
    `其中不含缓存读的实际新消耗 ${formatTokens(freshOf(b)) || '0'}（未缓存输入 + 输出 + 缓存写）`,
    `未缓存输入 ${formatTokens(b.input) || '0'} · 输出 ${formatTokens(b.output) || '0'} · 缓存读 ${formatTokens(b.cacheRead) || '0'} · 缓存写 ${formatTokens(b.cacheWrite) || '0'}`,
    `缓存命中 ${hit === null ? '—' : hit + '%'}（缓存读 ÷ 未缓存输入、缓存读、缓存写之和）`,
  ];
  if (b.cost !== undefined && b.cost !== null) lines.push(`估算花费 ${formatCost(b.cost, summary.pricing?.currency)}${b.costPartial ? '（部分模型未定价）' : ''}（按你填的单价估算）`);
  if (summary.scanning) lines.push('后台扫描中…');
  return lines.join('\n');
}

// formatCost renders the configured amount. No price is built in; the unit
// comes from the user's config. USD is the only conventional symbol we apply.
export function formatCost(value, currency = 'USD') {
  if (!Number.isFinite(value)) return '';
  const abs = Math.abs(value);
  // A tiny amount keeps enough significant digits to be a real figure, not
  // a false 0.0000 (the budget guard can have small thresholds).
  const digits = abs >= 1 ? 2 : abs >= 0.01 ? 3 : abs >= 0.0001 ? 4 : abs > 0 ? 6 : 2;
  const amount = value.toFixed(digits);
  const unit = currency || 'USD';
  return unit === 'USD' ? '$' + amount : unit + ' ' + amount;
}

export function todayOf(summary) {
  return summary?.today || summary?.daily?.[summary.daily.length - 1] || null;
}

// PANEL_DAYS are the panel's ranges (US-10): today, 7 and 30 days.
export const PANEL_DAYS = [[1, '今天'], [7, '7 天'], [30, '30 天']];
export function panelDays(v) {
  return PANEL_DAYS.some(([d]) => d === v) ? v : 7;
}

// dayBars prepares the CSS bar chart: the tallest day is 100%, zero days keep
// a minimal baseline so the axis stays readable. Past 7 days only every fifth
// day (counted back from today) keeps its date label.
export function dayBars(summary, withCache = false) {
  const days = summary?.daily || [];
  const max = Math.max(0, ...days.map((d) => metricOf(d, withCache)));
  return days.map((d, i) => {
    const total = metricOf(d, withCache);
    const labelled = days.length <= 7 || (days.length - 1 - i) % 5 === 0;
    return {
      date: d.date,
      label: labelled ? (d.date || '').slice(5) : '',
      total,
      tokens: formatTokens(total) || '0',
      height: max > 0 ? Math.max(2, Math.round((total / max) * 100)) : 0,
      requests: d.requests || 0,
      cost: d.cost,
      costPartial: !!d.costPartial,
    };
  });
}

// rankRows orders by the shown figure (the server orders by the four-counter
// total), adds a share for the horizontal bars and keeps the top n rows
// (Infinity: all). row is the server's row, for its other fields.
export function rankRows(rows, limit = 5, withCache = false) {
  const list = (rows || [])
    .map((r, i) => ({ r, i, v: metricOf(r, withCache) }))
    .sort((a, b) => b.v - a.v || a.i - b.i)
    .slice(0, limit);
  const max = Math.max(0, ...list.map((x) => x.v));
  return list.map(({ r, v }) => ({
    row: r,
    name: taggedName(r.name, r.nameTag), // FT143-03: same-titled runs read like the sidebar
    total: v,
    tokens: formatTokens(v) || '0',
    requests: r.requests || 0,
    share: max > 0 ? Math.round((v / max) * 100) : 0,
    cost: r.cost,
    costPartial: !!r.costPartial,
  }));
}

export function pricingNote(summary) {
  const pricing = summary?.pricing;
  const note = pricing?.configured ? '金额按你填的单价估算。' : '未配置价格表，仅显示 token。';
  return note + (pricing?.unpricedModels?.includes('')
    ? '未记录模型（原生模型 ID 为空）无法填写价格，请检查原生调用记录。' : '');
}

// pricingAction is the note's button: the models that have usage but no
// price are the page's entry point into the editor (feat/usage-by-repo).
export function pricingAction(summary) {
  const pricing = summary?.pricing;
  const missing = pricing?.unpricedModels || [];
  if (missing.length) return { label: `未定价模型 ${missing.length} 个`, title: `这些模型还没有价格：${missing.map((id) => id === '' ? '未记录模型（原生模型 ID 为空）' : id).join('、')}` };
  if (!pricing?.configured) return { label: '填写价格', title: '填写模型单价，金额会按你填的单价估算' };
  return { label: '编辑价格表', title: '修改已填的模型单价' };
}

// priceText is one configured price as the editor shows it. A deliberate 0
// stays "0" so it is not mistaken for an empty field.
export function priceText(value) {
  return value === undefined || value === null ? '' : String(value);
}

export function blankPricingRow(extra = {}) {
  return { model: '', input: '', output: '', cacheRead: '', cacheWrite: '', saved: false, ...extra };
}

// pricingRows builds the editor: every saved price first (so a typo can be
// fixed), then raw unpriced IDs. Empty IDs cannot be priced; display labels
// must never become editable IDs. An empty editor keeps one blank new row.
export function pricingRows(table, summary) {
  const saved = table?.pricing || {};
  const rows = Object.keys(saved).sort((a, b) => a.localeCompare(b)).map((model) => {
    const p = saved[model] || {};
    return {
      model,
      input: priceText(p.input),
      output: priceText(p.output),
      cacheRead: priceText(p.cache_read),
      cacheWrite: priceText(p.cache_write),
      saved: true,
    };
  });
  const seen = new Set(rows.map((r) => r.model));
  const candidates = summary?.pricing?.unpricedModels || [];
  for (const model of candidates) {
    if (!model || seen.has(model)) continue;
    seen.add(model);
    rows.push(blankPricingRow({ model }));
  }
  if (!rows.length) rows.push(blankPricingRow());
  return rows;
}

// pricingPayload validates the editor's rows and builds the PUT body. A blank
// new row is skipped (that model stays unpriced); a blank price on a saved row
// counts as 0, like an omitted field in config.json. Throws a readable error.
export function pricingPayload(rows, currency) {
  const pricing = Object.create(null);
  for (const row of rows || []) {
    const model = String(row.model || '').trim();
    const raw = [row.input, row.output, row.cacheRead, row.cacheWrite].map((v) => String(v ?? '').trim());
    const blank = raw.every((v) => v === '');
    if (!model) {
      if (!blank) throw new Error('有一行没填模型名');
      continue;
    }
    if (blank && !row.saved) continue;
    if (Object.prototype.hasOwnProperty.call(pricing, model)) throw new Error(`模型 ${model} 重复`);
    const [input, output, cacheRead, cacheWrite] = raw.map((v) => {
      if (v === '') return 0;
      const n = Number(v);
      if (!Number.isFinite(n) || n < 0) throw new Error(`模型 ${model} 的单价必须是 0 或正数`);
      return n;
    });
    pricing[model] = { input, output, cache_read: cacheRead, cache_write: cacheWrite };
  }
  return { currency: String(currency ?? '').trim(), pricing };
}

export function coverageText(summary) {
  const sources = summary?.coverage?.sources || [];
  const files = sources.reduce((n, s) => n + (s.files || 0), 0);
  if (!sources.length) return '没有可读取的原生 transcript 目录。';
  return `已读取 ${sources.length} 个原生目录中的 ${files} 个 transcript。`;
}

// emptyUsage (WOW-08): a finished scan that found no token in the loaded
// range. The panel then shows one block saying why — which directories were
// read and what they held — instead of zero figures, an empty chart and
// three empty rankings. null while scanning, with any usage, or for an
// answer without totals (the full layout stays).
export function emptyUsage(summary) {
  const t = summary?.totals;
  if (!t || summary.scanning || totalOf(t) > 0 || t.requests > 0) return null;
  const range = summary.days > 1 ? `近 ${summary.days} 天` : '今天';
  const sources = (summary.coverage?.sources || []).map((s) => ({ label: s.label || s.engine || '', home: s.home || '', files: s.files || 0 }));
  const files = sources.reduce((n, s) => n + s.files, 0);
  const reason = !sources.length
    ? '没有找到可读取的原生 transcript 目录（~/.claude、~/.codex 或 profile 声明的 native_home）。'
    : files
      ? `找过下面的目录，共 ${files} 个 transcript，${range}没有调用记录。`
      : '找过下面的目录，里面还没有 transcript。';
  return { title: `${range}还没有读到 Token 记录`, reason, sources, uncovered: summary.coverage?.uncovered || [] };
}

// v1.22 Agent usage and 卡住检测 formatting. Pure functions only: no DOM, no
// browser globals, so the web tests can load it under node.

import * as timeText from './time-text.js';
const whenText = (at, now) => timeText.whenText(at, now);

// StuckAfter is the backend threshold for 「疑似卡住」 (10 minutes).
export const STUCK_AFTER_SECONDS = 10 * 60;

// StuckGrace: a call may run this long past the time it declared (busy.expect:
// a Bash timeout, sleep N, a wait's --timeout) before 「疑似卡住」 (EX1-02).
export const STUCK_GRACE_SECONDS = 60;
export const stuckAt = (busy) => Math.max(STUCK_AFTER_SECONDS, (busy?.expect | 0) + STUCK_GRACE_SECONDS);

// formatTokens renders a token count compactly in Chinese magnitudes: 950,
// 1.2万, 28.5亿. Unknown values (0 or below) return null so the caller can
// show a placeholder. A count that rounds up across a unit boundary
// (9999.95万) is shown in the larger unit (1亿), never as 10000万.
export function formatTokens(n) {
  if (!Number.isFinite(n) || n <= 0) return null;
  const whole = Math.round(n);
  if (whole < 1e4) return String(whole);
  if (whole < 1e8) {
    const wan = trimZero((whole / 1e4).toFixed(1));
    return wan === '10000' ? trimZero((whole / 1e8).toFixed(1)) + '亿' : wan + '万';
  }
  return trimZero((whole / 1e8).toFixed(1)) + '亿';
}
const trimZero = (s) => s.replace(/\.0$/, '');

// usagePercent is the context share shown by the backend, or computed from
// context/window when an older server omits it. null when unknown.
//
// Codex: the TUI subtracts a fixed 12k-token baseline from the used tokens and
// the window, rounds the share that is left and shows the complement as used
// (BASELINE_TOKENS and TokenUsage::percent_of_context_window_remaining in
// openai/codex codex-rs/protocol/src/protocol.rs). Every other source keeps
// the raw ratio; for Claude the server already counts input tokens only, like
// Claude Code's used_percentage. internal/server/testdata/context-percent.json
// pins this and the Go side to the same cases.
export const CODEX_CONTEXT_BASELINE = 12000;
const CODEX_PERCENT_NOTE = '与 Codex 底栏一致，先扣掉每次都带的约 1.2 万固定内容（系统提示、工具说明）再按窗口算';
const CLAUDE_PERCENT_NOTE = '与 Claude Code 一致，只算输入侧（含缓存读写），不含本次输出';
// Unknown window (a Claude wrapper that did not merge Argo's statusLine, or
// an unmanaged transcript): the backend reports no share (percent -1) and
// applies fixed input-size thresholds (internal/server/agent_view.go). Name
// that source and those thresholds instead of inventing a percentage or
// calling an absolute token count "about to exhaust" a window we do not know.
// These thresholds also keep manual compaction available without a window.
export const UNKNOWN_WINDOW_WARN_TOKENS = 200_000;
export const UNKNOWN_WINDOW_BAD_TOKENS = 500_000;
export const UNKNOWN_WINDOW_SOURCE = '窗口未知，按上下文大小估算';
export const UNKNOWN_WINDOW_THRESHOLDS = '20万起提示、50万起警示';
export const UNKNOWN_WINDOW_LABEL = `${UNKNOWN_WINDOW_SOURCE}：${UNKNOWN_WINDOW_THRESHOLDS}`;
export const UNKNOWN_WINDOW_NOTE = `${UNKNOWN_WINDOW_LABEL}；固定阈值，不是实际窗口占比`;

export function usagePercent(u) {
  if (!u) return null;
  if (Number.isFinite(u.percent) && u.percent >= 0) return Math.min(100, u.percent);
  if (Number.isFinite(u.window) && u.window > 0 && Number.isFinite(u.context) && u.context > 0) {
    if (u.source !== 'codex') return Math.min(100, Math.round((u.context * 100) / u.window));
    if (u.window <= CODEX_CONTEXT_BASELINE) return 100; // nothing left in Codex's reckoning
    const effective = u.window - CODEX_CONTEXT_BASELINE;
    const left = Math.max(0, effective - Math.max(0, u.context - CODEX_CONTEXT_BASELINE));
    return 100 - Math.round((left / effective) * 100);
  }
  return null;
}

export function limitOf(u, kind = 'five_hour') {
  return (u?.limits || []).find((l) => l.kind === kind) || null;
}

const DAY_CLOCK_CACHE_MAX = 256;
let dayClockBucket = NaN;
let dayClockZone = '';
const dayClockCache = new Map();

// dayClock is whenText with a ms now (「14:05」, 「明天 00:05」, 「11 月 9 日 08:03」).
export function dayClock(at, now = Date.now()) {
  if (!Number.isFinite(now)) return whenText(at, new Date(now));
  const key = typeof at === 'string' ? 's:' + at : typeof at === 'number' && Number.isFinite(at) ? 'n:' + at : null;
  if (key === null) return whenText(at, new Date(now));
  const bucket = Math.floor(now / 60_000);
  const z = typeof timeText.userZone === 'function' ? timeText.userZone() : '';
  if (bucket !== dayClockBucket || z !== dayClockZone) {
    dayClockCache.clear();
    dayClockBucket = bucket;
    dayClockZone = z;
  }
  const cached = dayClockCache.get(key);
  if (cached !== undefined) return cached;
  const value = whenText(at, new Date(now));
  if (dayClockCache.size >= DAY_CLOCK_CACHE_MAX) dayClockCache.clear();
  dayClockCache.set(key, value);
  return value;
}

export function limitResetText(limit, now = Date.now()) {
  const at = limit?.resetsAt ? dayClock(limit.resetsAt, now) : '';
  return at ? `${at} 重置` : '';
}

// CACHE_COLD_FOR is how long 「缓存已过期」 stays after the prefix went cold.
export const CACHE_COLD_FOR = 10 * 60 * 1000;

const cacheExpiry = (a) => {
  const t = Date.parse(a?.usage?.cache?.expiresAt || '');
  return Number.isFinite(t) ? t : null;
};
const waitsForYou = (a) => a?.state === 'waiting' || a?.state === 'done';

// cacheChip is the pane-head hint for a waiting or finished Agent (FT7-01):
// how long its prompt cache (statusLine prompt_cache.expires_at) stays warm,
// in whole minutes rounded up, the last one warning; then 「缓存已过期」 for
// CACHE_COLD_FOR; null otherwise. It changes only at nextCacheChange.
export function cacheChip(a, now = Date.now()) {
  const t = waitsForYou(a) ? cacheExpiry(a) : null;
  if (t === null) return null;
  const left = t - now, at = dayClock(new Date(t).toISOString(), now);
  const inferred = a.usage.cache.inferredTTLSeconds;
  const note = inferred ? `；按最后一条 assistant usage 时间 + ${inferred === 3600 ? '1 小时（有 1h 写入）' : '5 分钟（无 1h 写入）'}估算，混合缓存档位、服务端提前清除及未落盘请求可能使实际过期时间不同` : '';
  if (left > 0) {
    return { text: `缓存 ${Math.ceil(left / 60_000)} 分`, warn: left <= 60_000, cold: false, title: `提示缓存 ${at} 过期，在那之前回复，这一问直接读缓存${note}` };
  }
  if (inferred) return { text: `缓存已过期${a.usage.context > 0 ? `，下一问会重读约 ${formatTokens(a.usage.context)}` : ''}`, warn: false, cold: true, title: `提示缓存估算已于 ${at} 过期；重读量按最近一次输入 token（含缓存读写，不含输出）估算${note}` };
  if (-left < CACHE_COLD_FOR) return { text: '缓存已过期', warn: false, cold: true, title: `提示缓存已于 ${at} 过期，下一问要重新读整个上下文` };
  return null;
}

// Warm caches come first, nearest expiry first. Expired/unknown entries keep
// their existing idle/attention order after those opportunities to reply.
export function compareCacheExpiry(a, b, now = Date.now()) {
  const rank = (iso) => { const t = Date.parse(iso || ''); return t > now ? t : Infinity; };
  const x = rank(a), y = rank(b);
  return x === y ? 0 : x < y ? -1 : 1;
}

// CACHE_SOON is when lists start naming the expiry (FT129-03): the sidebar's
// waiting rows here, the shell's 「等你回答」 panel (LoomKit CacheSoon).
export const CACHE_SOON = 5 * 60_000;

// cacheSoonText is that list hint: the pane head's 「缓存 N 分」 for a waiting
// Agent whose cache goes cold within CACHE_SOON, '' otherwise. The rule is
// pinned for both sides by mac/Tests/LoomKitTests/Fixtures/cache-soon.json.
export function cacheSoonText(state, expiresAt, now = Date.now()) {
  const t = Date.parse(expiresAt || '');
  const left = t - now;
  if (state !== 'waiting' || !Number.isFinite(t) || left <= 0 || left > CACHE_SOON) return '';
  return `缓存 ${Math.ceil(left / 60_000)} 分`;
}

// nextCacheChange is the next moment any card's cacheChip changes: a minute
// boundary, the expiry, or the end of the cold notice; null if none.
export function nextCacheChange(list, now = Date.now()) {
  let next = null;
  for (const a of list || []) {
    const t = waitsForYou(a) ? cacheExpiry(a) : null;
    if (t === null) continue;
    const left = t - now;
    if (left <= 0 && a.usage.cache.inferredTTLSeconds) continue;
    const at = left > 0 ? t - (Math.ceil(left / 60_000) - 1) * 60_000 : t + CACHE_COLD_FOR;
    if (at > now && (next === null || at < next)) next = at;
  }
  return next;
}

// FT44-03: a message into a long context whose prompt cache went cold
// re-reads all of it. The composer says so beside the send button when the
// context is over COLD_SEND_CONTEXT and the cache is known to have expired
// (the statusLine expiry, or a resume that said so with nothing since), or,
// without an expiry (Codex, an older Claude), the Agent sat idle over
// COLD_SEND_IDLE. A known future expiry means warm, whatever the idle time.
export const COLD_SEND_CONTEXT = 200_000;
export const COLD_SEND_IDLE = 60 * 60 * 1000;
const idleSince = (a) => {
  const t = Date.parse(a?.stateStartedAt || '');
  return a && a.state !== 'working' && t > 0 ? t : null;
};
const coldCandidate = (a) => idleSince(a) !== null && a.usage?.context > COLD_SEND_CONTEXT;

// coldSend(a, now) → {key, text, title} or null; key names the idle stint,
// so the composer shows it once per stint.
export function coldSend(a, now = Date.now()) {
  if (!coldCandidate(a)) return null;
  const since = idleSince(a), expiry = cacheExpiry(a), r = a.usage.recache;
  const size = `约 ${formatTokens(a.usage.context)} 上下文`;
  const key = `${a.run}@${since}`;
  if (expiry !== null ? expiry <= now : r?.expired === true && Date.parse(r.at) >= since) {
    return { key, text: `缓存已过期，这条消息会重读${size}`, title: '提示缓存已过期：这一问要把整个上下文重新读进缓存，首字更慢、更费额度。可以先「精简重开」，从最新状态继续，原会话记录按需读取' };
  }
  if (expiry === null && now - since > COLD_SEND_IDLE) {
    return { key, text: `闲置 ${elapsed(Math.floor((now - since) / 3_600_000) * 3600)}，缓存可能已过期，这条消息会重读${size}`, title: '这个 CLI 不报告缓存过期时间，按闲置超过 1 小时估计缓存已过期。可以先「精简重开」，从最新状态继续，原会话记录按需读取' };
  }
  return null;
}

// nextColdSend is the next moment an idle hour makes coldSend appear (the
// expiry moments are nextCacheChange's); null if none.
export function nextColdSend(list, now = Date.now()) {
  let next = null;
  for (const a of list || []) {
    if (!coldCandidate(a) || cacheExpiry(a) !== null) continue;
    const at = idleSince(a) + COLD_SEND_IDLE + 1;
    if (at > now && (next === null || at < next)) next = at;
  }
  return next;
}

// recacheNote is 会话信息's line for the latest resume (FT149-03, the
// SessionStart hook's numbers); '' without one.
export function recacheNote(r) {
  const tokens = formatTokens(r?.tokens);
  const idle = Number.isFinite(r?.idleSeconds) ? `闲置 ${elapsed(r.idleSeconds)}` : '';
  if (r?.expired === false) return `这次恢复时缓存仍有效${idle ? `（${idle}）` : ''}`;
  if (!tokens) return '';
  if (r.expired !== true) return `这次恢复带回约 ${tokens} token 上下文`;
  const more = [idle, Number.isFinite(r.usd) ? `约 $${r.usd.toFixed(2)}` : ''].filter(Boolean).join('，');
  return `这次恢复约需重新缓存 ${tokens} token${more ? `（${more}）` : ''}`;
}

// cacheExpiryNote is the expiry the usage details add to 「缓存命中」.
export function cacheExpiryNote(u, now = Date.now()) {
  const iso = u?.cache?.expiresAt, at = iso ? dayClock(iso, now) : '';
  if (!at) return '';
  return Date.parse(iso) > now ? ` · ${at} 过期` : ` · 已于 ${at} 过期`;
}

// quotaNote is what an exhausted-quota Agent says (AG-10): when the window
// that ran out resets, from the account usage the CLI reported (the five-hour
// window first, then the seven-day one), or that the time is not known.
export function quotaNote(u, now = Date.now()) {
  for (const kind of ['five_hour', 'seven_day']) {
    const limit = limitOf(u, kind);
    const reset = limit?.percent >= 100 ? limitResetText(limit, now) : '';
    if (reset) return `额度用尽，约 ${reset}`;
  }
  return '额度用尽，重置时间未知';
}

// quotaResetAt is when 「额度重置后」 may send (FT23-02): the reset of the
// window that ran out (five-hour first), else the five-hour window's next
// reset; null when unknown or already past.
export function quotaResetAt(u, now = Date.now()) {
  const exhausted = ['five_hour', 'seven_day'].map((k) => limitOf(u, k)).find((l) => l?.percent >= 100);
  const at = Date.parse((exhausted || limitOf(u, 'five_hour'))?.resetsAt || '');
  return Number.isFinite(at) && at > now ? at : null;
}

export function limitText(limit, { tooltip = false, now = Date.now() } = {}) {
  const percent = Number.isFinite(limit?.percent) ? `${Math.round(limit.percent)}%` : '—';
  if (!tooltip && !(limit?.percent >= 100)) return percent;
  const reset = limitResetText(limit, now);
  return reset ? `${percent} · ${reset}` : percent;
}

function limitPair(limit, now) {
  const percent = Number.isFinite(limit?.percent) ? `${Math.round(limit.percent)}%` : '—';
  const reset = limitResetText(limit, now);
  const title = reset ? `${percent} · ${reset}` : percent;
  return { text: reset && limit.percent >= 100 ? title : percent, title };
}

function contextState(u, percent) {
  const hasWindow = Number.isFinite(u?.window) && u.window > 0;
  if (percent !== null) {
    // The backend compares exactly (level 1 over 80%, 2 from 95%: compaction
    // is close); a rounded 80% may still be over 80 and a rounded 95% may
    // still be below 95. Prefer the backend's level; an older server without
    // one gets the same exact thresholds from context/window (Codex after its
    // 12k baseline), then the rounded share as a last resort.
    if (Number.isFinite(u?.level)) {
      return { level: u.level >= 2 ? 'bad' : u.level > 0 ? 'warn' : '', estimate: false };
    }
    const context = Number.isFinite(u?.context) && u.context > 0 ? u.context : null;
    const window = hasWindow ? u.window : null;
    if (context !== null && window !== null) {
      if (u?.source === 'codex') {
        if (window <= CODEX_CONTEXT_BASELINE) return { level: 'bad', estimate: false };
        const effective = window - CODEX_CONTEXT_BASELINE;
        const used = Math.max(0, context - CODEX_CONTEXT_BASELINE);
        return { level: used * 100 >= effective * 95 ? 'bad' : used * 100 > effective * 80 ? 'warn' : '', estimate: false };
      }
      return { level: context * 100 >= window * 95 ? 'bad' : context * 100 > window * 80 ? 'warn' : '', estimate: false };
    }
    return { level: percent >= 95 ? 'bad' : percent > 80 ? 'warn' : '', estimate: false };
  }
  if (hasWindow) return { level: '', estimate: false };
  // Window unknown: the fixed input-size thresholds, never an unknown percent.
  const context = Number.isFinite(u?.context) && u.context > 0 ? u.context : null;
  const level = (u?.level >= 2) || (context !== null && context >= UNKNOWN_WINDOW_BAD_TOKENS) ? 'bad'
    : (u?.level > 0) || (context !== null && context >= UNKNOWN_WINDOW_WARN_TOKENS) ? 'warn' : '';
  return { level, estimate: context !== null || level !== '' };
}

const knownCount = (n) => (Number.isFinite(n) && n >= 0 ? n : null);

// usageHead is the pane-head text. It stays empty until the daemon reports
// context or compaction data: 「上下文 — · 压缩 —」 looked like a read failure
// and squeezed the title (OR-020). Fields still unknown are omitted, not dashed.
export function usageHead(u) {
  const percent = usagePercent(u);
  const ctx = formatTokens(u?.context);
  const win = formatTokens(u?.window);
  const compactions = u ? knownCount(u.compactions) : null;
  const state = contextState(u, percent);
  const level = state.level;
  const context = ctx ? `${ctx}${win ? ' / ' + win : state.estimate ? '（估算）' : ''}` : '';
  const parts = [context ? `上下文 ${context}` : '', compactions === null ? '' : `压缩 ${compactions}`].filter(Boolean);
  return { text: parts.join(' · '), known: parts.length > 0, percent, warn: !!level, level };
}

// usageMetrics fills every field the card shows; null means "not reported",
// never a made-up zero. Context/window describe the current context
// occupancy; telemetry counters describe accumulated consumption since the
// session started and are kept separate.
export function usageMetrics(u) {
  const now = Date.now();
  const percent = usagePercent(u);
  const cache = u?.cache || null;
  const five = limitOf(u, 'five_hour');
  const seven = limitOf(u, 'seven_day');
  const fivePair = limitPair(five, now);
  const sevenPair = limitPair(seven, now);
  const tel = u?.telemetry && typeof u.telemetry === 'object' ? u.telemetry : null;
  // Codex fills both from its token_count totals and reports no cache expiry (FT48-01).
  const codex = u?.source === 'codex';
  const state = contextState(u, percent);
  const contextLevel = state.level;
  return {
    // The current native model as the CLI names it; null when not reported.
    model: typeof u?.model === 'string' && u.model ? u.model : null,
    context: formatTokens(u?.context),
    window: formatTokens(u?.window),
    percent,
    // Why the share can differ from context / window, for the hover; only
    // where the CLI's own figure is reproduced and a share is known.
    contextNote: percent === null ? '' : codex ? CODEX_PERCENT_NOTE : u?.source === 'statusline' ? CLAUDE_PERCENT_NOTE : '',
    // Unknown-window warnings come from fixed input thresholds, not a share.
    contextEstimate: state.estimate,
    contextEstimateLabel: state.estimate ? UNKNOWN_WINDOW_LABEL : '',
    contextEstimateNote: state.estimate ? UNKNOWN_WINDOW_NOTE : '',
    contextWarn: !!contextLevel,
    contextLevel,
    // Known 0 stays 0; missing/invalid is unknown, not a fabricated 0.
    compactions: u ? knownCount(u.compactions) : null,
    // Why a compaction count stays unknown (a bounded first scan), for the
    // popover's hover hint; '' when the count is known.
    compactionNote: typeof u?.compactionNote === 'string' ? u.compactionNote : '',
    cacheHit: cache && Number.isFinite(cache.hitRatio) && cache.hitRatio >= 0 ? Math.round(cache.hitRatio * 100) : null,
    // 「未预热」 only where the CLI reports cache warmth at all, and not when
    // an expiry (cacheExpiryNote) already says more (FT7-01).
    cacheCold: !!cache && !cache.warm && !cache.expiresAt && !codex,
    cacheNote: codex && cache ? 'Codex 不提供过期时间' : '',
    // The hover reason for a field shown as 「—」.
    missingWhy: codex ? 'Codex 的会话记录里没有这一项' : '还没有收到这一项的数据',
    fiveHour: five && Number.isFinite(five.percent) ? Math.round(five.percent) : null,
    fiveHourWarn: !!five && Number.isFinite(five.percent) && five.percent > 80,
    fiveHourText: fivePair.text,
    fiveHourTitle: fivePair.title,
    sevenDay: seven && Number.isFinite(seven.percent) ? Math.round(seven.percent) : null,
    sevenDayWarn: !!seven && Number.isFinite(seven.percent) && seven.percent > 80,
    sevenDayText: sevenPair.text,
    sevenDayTitle: sevenPair.title,
    consumption: tel ? {
      requests: knownCount(tel.requests),
      input: knownCount(tel.inputTokens),
      output: knownCount(tel.outputTokens),
      cacheRead: knownCount(tel.cacheReadTokens),
      cacheCreation: knownCount(tel.cacheCreationTokens),
    } : null,
  };
}

export const countText = (n) => (n === null || n === undefined ? '—' : n === 0 ? '0' : formatTokens(n) || '0');

// usageText is the one-line summary used in titles and labels. It names the
// context occupancy explicitly so it is not confused with cumulative spend.
export function usageText(u) {
  const percent = usagePercent(u);
  const context = formatTokens(u?.context);
  const window = formatTokens(u?.window);
  const compactions = u ? knownCount(u.compactions) : null;
  const cache = u?.cache || null;
  const cacheHit = cache && Number.isFinite(cache.hitRatio) && cache.hitRatio >= 0 ? Math.round(cache.hitRatio * 100) : null;
  const fiveHourText = limitText(limitOf(u, 'five_hour'));
  const state = contextState(u, percent);
  const occupancy = percent !== null
    ? `上下文占用 ${context || '—'}/${window || '—'}（${percent}%）`
    : context
      ? `上下文占用 ${context}${state.estimate ? `（${UNKNOWN_WINDOW_NOTE}）` : ''}`
      : '上下文占用 —';
  const parts = [
    occupancy,
    `压缩 ${compactions === null ? '—' : compactions} 次`,
    `缓存命中 ${cacheHit === null ? '—' : cacheHit + '%'}`,
    `5 小时额度 ${fiveHourText}`,
  ];
  return parts.join(' · ');
}

// consumptionRows are the session's cumulative counters, worded once for the
// popover and the tooltip: fresh input, output, cache reads (the context read
// again on every request, so a running total far above the other two and
// priced far below input) and cache writes. [] when the CLI reports none.
export function consumptionRows(m) {
  const c = m.consumption;
  if (!c) return [];
  const rows = [
    { label: '未缓存输入', value: countText(c.input), note: '新发给模型的内容，不含缓存读' },
    { label: '输出', value: countText(c.output), note: '模型写出的内容' },
  ];
  if (c.cacheRead !== null) {
    rows.push({ label: '缓存读', value: countText(c.cacheRead) + (c.requests === null ? '' : ` · ${c.requests} 次请求`), note: '每次请求都会重复读入已有上下文，这里是各次累计，不是新增内容；单价远低于输入' });
  }
  if (c.cacheCreation > 0) rows.push({ label: '缓存写', value: countText(c.cacheCreation), note: '首次写入缓存的内容，单价略高于输入' });
  return rows;
}

// usageTooltip is the detailed anchor tooltip/popover summary. Context
// occupancy (current prompt window) and accumulated consumption (telemetry
// counters over the whole session) are labelled separately.
export function usageTooltip(u, now = Date.now()) {
  const m = usageMetrics(u);
  const occupancy = m.percent !== null
    ? `${m.context || '—'} / ${m.window || '—'}（${m.percent}%）`
    : m.context || '—';
  const spend = consumptionRows(m);
  const [fresh, output, ...cached] = spend;
  const consumed = fresh
    ? `${fresh.label} ${fresh.value} · ${output.label} ${output.value}`
    : `—（${m.missingWhy}）`;
  const compaction = m.compactions === null
    ? `压缩：— 次${m.compactionNote ? `（${m.compactionNote}）` : ''}`
    : `压缩：${m.compactions} 次`;
  return [
    m.model === null ? null : `模型：${m.model}`,
    `上下文占用：${occupancy}`,
    m.contextNote ? `占比口径：${m.contextNote}` : null,
    m.contextEstimateNote ? `估算口径：${m.contextEstimateNote}` : null,
    compaction,
    `累计消耗（整个会话，不是当前上下文占用）：${consumed}`,
    ...cached.map((r) => `${r.label}：${r.value}（${r.note}）`),
    `缓存命中：${m.cacheHit === null ? `—（${m.missingWhy}）` : m.cacheHit + '%'}${m.cacheCold ? ' · 未预热' : ''}${cacheExpiryNote(u, now)}${m.cacheNote ? ' · ' + m.cacheNote : ''}`,
    `5 小时额度：${m.fiveHourTitle}`,
    m.sevenDay === null ? null : `7 天额度：${m.sevenDayTitle}`,
  ].filter(Boolean).join('\n');
}

// elapsed renders a duration in Chinese: 45 秒, 3 分 20 秒, 1 小时 5 分.
export function elapsed(seconds) {
  const s = Math.max(0, Math.round(seconds || 0));
  if (s < 60) return `${s} 秒`;
  if (s < 3600) {
    const m = Math.floor(s / 60), r = s % 60;
    return r ? `${m} 分 ${r} 秒` : `${m} 分`;
  }
  const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60);
  return m ? `${h} 小时 ${m} 分` : `${h} 小时`;
}

// secondsSince reads an ISO timestamp; the backend's seconds field is the
// fallback when the clock cannot be parsed.
export function secondsSince(since, now = Date.now()) {
  const t = Date.parse(since);
  if (!Number.isFinite(t)) return null;
  return Math.max(0, Math.round((now - t) / 1000));
}

export function busySeconds(busy, now = Date.now()) {
  const live = secondsSince(busy?.since, now);
  return live === null ? Math.max(0, busy?.seconds | 0) : Math.max(live, busy?.seconds | 0);
}

// busyOverdue tells whether an open call has run past stuckAt. A hand-off
// (busy.untimed: a member's assignment, a question to the user) lasts as long
// as the work it hands off and is never overdue.
export function busyOverdue(busy, now = Date.now()) {
  return !!busy && !busy.untimed && busySeconds(busy, now) >= stuckAt(busy);
}

// clock renders seconds as m:ss (h:mm:ss from an hour).
export function clock(seconds) {
  const s = Math.max(0, Math.ceil(seconds || 0)), two = (n) => String(n).padStart(2, '0');
  return s < 3600 ? `${Math.floor(s / 60)}:${two(s % 60)}` : `${Math.floor(s / 3600)}:${two(Math.floor(s / 60) % 60)}:${two(s % 60)}`;
}

// busyText is the tool that runs and how long; a sleep counts down
// (「等待 · 还剩 4:12」) and a declared limit longer than the sleep is shown
// (「· 最长 10 分」). Past stuckAt it says 「疑似卡住」 instead of 「正在」.
export function busyText(busy, now = Date.now()) {
  if (!busy) return '';
  const s = busySeconds(busy, now);
  if ((busy.sleep | 0) > s) return `等待 · 还剩 ${clock(busy.sleep - s)}`;
  const what = busy.activity || busy.tool || '工具';
  const overdue = busyOverdue(busy, now);
  const limit = !overdue && (busy.expect | 0) > (busy.sleep | 0) ? ` · 最长 ${elapsed(busy.expect)}` : '';
  return `${overdue ? '疑似卡住' : '正在'} ${what} · 已用 ${elapsed(s)}${limit}`;
}

// stuckText describes a suspected stuck run: an open tool, a loop (the same
// action keeps failing, FT7-03) or silence. For an open tool it names the
// tool/command when busy is that same agent's call.
export function stuckText(stuck, now = Date.now(), busy = null) {
  if (!stuck) return '';
  if (stuck.reason === 'loop') return `疑似原地打转 · ${stuck.action || '同一操作'} 失败 ${stuck.failures | 0} 次`;
  if (stuck.reason === 'tool' && busy && (busy.agent || '') === (stuck.agent || '')) return busyText(busy, now);
  const s = secondsSince(stuck.since, now) ?? (stuck.seconds | 0);
  if (stuck.reason === 'silent') return `疑似卡住 · ${elapsed(s)}没有 hook 也没有输出`;
  if (stuck.reason === 'wakeup') return `约好的时间已过 ${elapsed(s)}，还没有新的记录`; // FT99-02
  return `疑似卡住 · 已用 ${elapsed(s)}`;
}

// stuckLabel is the short tag of a suspected stuck run.
export const stuckLabel = (a) => (a?.stuck?.suspected && a.stuck.reason === 'loop' ? '疑似原地打转' : '疑似卡住');

// FT129-01: what the 「疑似原地打转」 block offers. loopRecent(stuck) → the
// last failures [{at (ms or null), error}]; loopNudge(stuck) → the sentence
// 「让它停下来想想…」 puts in the composer (the user edits and sends it).
export function loopRecent(stuck) {
  if (stuck?.reason !== 'loop' || !Array.isArray(stuck.recent)) return [];
  return stuck.recent.map((r) => { const t = Date.parse(r?.at || ''); return { at: Number.isNaN(t) ? null : t, error: r?.error || '（没有输出）' }; });
}
export function loopNudge(stuck) {
  if (stuck?.reason !== 'loop') return '';
  const what = stuck.action ? `跑「${stuck.action}」` : '同一个操作';
  return `你已经重复${what}失败 ${stuck.failures || 0} 次了，先停下来，说明你认为的根因和下一步打算，等我确认再改`;
}

// isStuck tells whether a card should show 「疑似卡住」 right now. The backend
// flag can lag by its 30-second view cache; the open call time is live.
export function isStuck(a, now = Date.now()) {
  if (a?.stuck?.suspected) return true;
  return busyOverdue(a?.busy, now);
}

// FT173-01 巡视: the lead keeps sleeping and looking at its workers (loomd's
// state.Patrolling). It is shown beside 「工作中」 only: never 「疑似卡住」, no
// attention change. 「停止巡视」 sends PATROL_STOP_TEXT, on a click only.
export const PATROL_STOP_TEXT = '停止轮询监控，等任务结束或我来找你再继续';

export function patrolOf(a, now = Date.now()) {
  return a?.state === 'working' && a.patrol && !isStuck(a, now) ? a.patrol : null;
}

const patrolSeconds = (p, now) => secondsSince(p.since, now) ?? Math.max(0, p.seconds | 0);

// patrolText: 「巡视中 · 第 N 次等待 · 已 X」, X in whole minutes from one
// minute on; p.more (older waits were dropped) makes both lower bounds.
export function patrolText(p, now = Date.now()) {
  const s = patrolSeconds(p, now);
  const more = !!p.more;
  return `巡视中 · 第 ${p.waits | 0} 次${more ? '以上' : ''}等待 · 已${more ? '超过' : ''} ${elapsed(s < 60 ? s : s - (s % 60))}`;
}

// nextPatrolChange is the next whole minute of any card's patrol, null if none.
export function nextPatrolChange(list, now = Date.now()) {
  let next = null;
  for (const a of list || []) {
    const p = patrolOf(a, now);
    if (!p) continue;
    const at = now + (60 - (patrolSeconds(p, now) % 60)) * 1000;
    if (next === null || at < next) next = at;
  }
  return next;
}

// 自动续跑 is off by default. loomd owns the switch and claims itself
// (FT154-01); the page only shows and sets it.
export const AUTO_RESUME_DEFAULT = false;

// resumeRefusal is what the page says when loomd did not send a 「续跑」 it
// was asked for (resume-claim.js): the same error was already continued (by
// loomd itself, another window or the heal card), the state moved on, …
export function resumeRefusal(r) {
  switch (r?.reason) {
    case 'duplicate': return '这个错误已经续跑过了';
    case 'cooldown': return '刚续跑过，请稍后再试';
    case 'exited': return 'Agent 终端已退出，不能续跑';
    case 'not-error': case 'stale': return '状态已变化，没有发送';
  }
  return '续跑失败' + (r?.message ? '：' + r.message : '');
}

// errorIdentity is the error the card shows. loomd reports errorAt from the
// latest failure even when a second failure arrives too fast for the UI to
// observe the working state in between; stateStartedAt is the fallback for an
// older server. loomd persists this as the claim key.
export function errorIdentity(a) {
  return a?.errorAt || a?.stateStartedAt || '';
}

// memberResumeCard is the card a member's detail may resume. Only the lead
// has the run's canonical state/errorAt/run/terminal; a child has no PTY of
// its own, so its failure must never resume the main Agent.
export function memberResumeCard(member, leadCard) {
  return member?.lead === true ? leadCard : null;
}

// FT150-01: the session-info line of a switch to a fallback model, from the
// CLI's own model_fallback record (trigger overloaded | server_error | …).
export function fallbackText(f) {
  if (!f?.to) return '';
  const why = f.trigger === 'overloaded' ? '过载' : '不可用';
  return `已改用备用模型 ${f.to}（${f.from || '主模型'} ${why}），下一轮开头会再试主模型`;
}

export function usageTokenTotal(usage) {
  if (!usage || typeof usage !== 'object') return 0;
  const t = usage.telemetry;
  if (t && typeof t === 'object') {
    const sum = Number(t.inputTokens || 0) + Number(t.outputTokens || 0)
      + Number(t.cacheReadTokens || 0) + Number(t.cacheCreationTokens || 0);
    if (Number.isFinite(sum) && sum > 0) return sum;
  }
  const explicit = Number(usage.total || 0);
  if (Number.isFinite(explicit) && explicit > 0) return explicit;
  const legacy = Number(usage.input || 0) + Number(usage.output || 0)
    + Number(usage.cacheRead || 0) + Number(usage.cacheWrite || 0);
  if (Number.isFinite(legacy) && legacy > 0) return legacy;
  const ctx = Number(usage.context || 0);
  return Number.isFinite(ctx) && ctx > 0 ? ctx : 0;
}

export function formatCompactTokens(usage) {
  const total = typeof usage === 'number' ? usage : usageTokenTotal(usage);
  if (!Number.isFinite(total) || total <= 0) return '';
  if (total >= 1_000_000) return `${(total / 1_000_000).toFixed(total >= 10_000_000 ? 1 : 2)}M`;
  if (total >= 1_000) return `${Math.round(total / 1_000)}k`;
  return String(Math.round(total));
}

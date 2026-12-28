// 跨 Agent 全局活动时间线的纯规则（feat/activity-timeline），不碰 DOM，
// node --test 可直接测。事件合约与 GET /api/activity 的 items 一致：
// {id, at(ISO), type, ws, run, terminal?, agent, text, path?, kind?,
//  failed?, target:{kind:'session'|'file'|'history', ws, run?, terminal?, path?, line?,
//  engine?, session?, source?, offset?}}。history 条目来自显式 history=1 的历史读取，
//  按本地自然日翻看、浏览器连接生命周期噪声折叠与只读历史打开也在这里。
// 排序、合并、过滤、分页和点回目标解析都在这里，面板与 e2e 只做装配。

export const EVENT_TYPES = Object.freeze([
  ['message', '用户消息'],
  ['tool', '工具调用'],
  ['change', '文件改动'],
  ['git', '提交/分支'],
  ['ask', '提问'],
  ['effect', '外部操作'],
  ['approval', '审批卡片'],
  ['browser', '浏览器'],
  ['notify', '通知外发'],
]);

export const TYPE_LABEL = new Map(EVENT_TYPES);
export const TYPE_KEYS = new Set(EVENT_TYPES.map(([k]) => k));

// 时间窗预设：默认最近 2 小时，可选今天、按本地自然日翻看或自定义。
export const PRESETS = Object.freeze([
  ['2h', '最近 2 小时'],
  ['today', '今天'],
  ['day', '按天'],
  ['custom', '自定义'],
]);

const ISO_RFC3339_RE = /^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[Zz]|[+-]\d{2}:\d{2})$/;
const LOCAL_DAY_RE = /^(\d{4})-(\d{2})-(\d{2})$/;

// localDateString 用本地年月日格式化为 YYYY-MM-DD（不能走 toISOString，
// 否则东八区凌晨会落到前一天）。
export function localDateString(date = new Date()) {
  const d = date instanceof Date ? date : new Date(date);
  if (!Number.isFinite(d.getTime())) return '';
  const y = d.getFullYear();
  const m = String(d.getMonth() + 1).padStart(2, '0');
  const day = String(d.getDate()).padStart(2, '0');
  return `${y}-${m}-${day}`;
}

// parseLocalDay 把 YYYY-MM-DD 解析成本地零点；非法或溢出（如 02-30）返回 null。
function parseLocalDay(raw) {
  const m = LOCAL_DAY_RE.exec(String(raw || '').trim());
  if (!m) return null;
  const y = Number(m[1]), mo = Number(m[2]), d = Number(m[3]);
  const date = new Date(y, mo - 1, d, 0, 0, 0, 0);
  if (date.getFullYear() !== y || date.getMonth() !== mo - 1 || date.getDate() !== d) return null;
  return date;
}

// dayWindow 返回本地日期所在自然日的 [本地 00:00, 次日本地 00:00)。用日历日
// 推进而不是固定 +24 小时，跨夏令时切换日（23 或 25 小时）也得到正确的本地边界。
export function dayWindow(day, now = new Date()) {
  const raw = typeof day === 'string' ? day.trim() : '';
  const start = raw ? parseLocalDay(raw) : parseLocalDay(localDateString(now));
  if (!start) return { from: '', to: now.toISOString() };
  const next = new Date(start.getFullYear(), start.getMonth(), start.getDate() + 1, 0, 0, 0, 0);
  return { from: start.toISOString(), to: next.toISOString() };
}

// dayStep 按本地日历日加减 delta 天，返回 YYYY-MM-DD（跨月、跨年和夏令时安全）。
export function dayStep(day, delta, now = new Date()) {
  const base = parseLocalDay(day) || parseLocalDay(localDateString(now));
  if (!base) return '';
  const next = new Date(base.getFullYear(), base.getMonth(), base.getDate() + Number(delta || 0), 0, 0, 0, 0);
  return localDateString(next);
}

function normalizeCustomTime(raw) {
  const s = typeof raw === 'string' ? raw.trim() : '';
  if (!s) return '';
  const ms = Date.parse(s);
  if (!Number.isFinite(ms)) return '';
  if (ISO_RFC3339_RE.test(s)) return s;
  return new Date(ms).toISOString();
}

// timeWindow 返回本地时区下预设对应的 RFC3339 区间；custom 保留有效 RFC3339
// 并将 datetime-local 等可解析时间转为 ISO RFC3339。今天从本地 00:00 到现在；
// day 取所选本地自然日（默认今天）的完整一天。
export function timeWindow(preset, now = new Date(), custom = {}) {
  const to = now.toISOString();
  if (preset === 'today') {
    const start = new Date(now);
    start.setHours(0, 0, 0, 0);
    return { from: start.toISOString(), to };
  }
  if (preset === 'day') return dayWindow(custom.day, now);
  if (preset === 'custom') {
    return { from: normalizeCustomTime(custom.from), to: normalizeCustomTime(custom.to) || to };
  }
  return { from: new Date(now.getTime() - 2 * 60 * 60 * 1000).toISOString(), to };
}

// cmpEvents 定义全局顺序：时间升序，同一毫秒用稳定 id 决胜，保证分页拼接
// 与多次渲染顺序完全确定。
export function cmpEvents(a, b) {
  const ta = Date.parse(a.at), tb = Date.parse(b.at);
  if (ta !== tb) return ta - tb;
  return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
}

export function sortEvents(items) {
  return [...(items || [])].sort(cmpEvents);
}

// mergeEvents 把若干分页响应拼成一条升序流，按 id 去重（翻页边界可能
// 重复送达同一事件）。
export function mergeEvents(pages) {
  const byId = new Map();
  for (const page of pages || []) {
    for (const ev of page?.items || []) byId.set(ev.id, ev);
  }
  return sortEvents([...byId.values()]);
}

// filterEvents 是客户端本地过滤（服务端已按同一语义过滤一遍，这里让输入
// 即时收窄而不必每次按键都请求）。f: {ws?, run?, types?:Set|array, q?}。
export function filterEvents(items, f = {}) {
  const types = f.types instanceof Set ? f.types : new Set(f.types || []);
  const q = String(f.q || '').trim().toLowerCase();
  return (items || []).filter((ev) => {
    if (f.ws && ev.ws !== f.ws) return false;
    if (f.run && ev.run !== f.run) return false;
    if (types.size && !types.has(ev.type)) return false;
    if (q) {
      const hay = `${ev.text || ''}\n${ev.path || ''}\n${ev.agent || ''}`.toLowerCase();
      if (!hay.includes(q)) return false;
    }
    return true;
  });
}

// pageOf 在已升序排列的事件上做大小为 limit 的窗口切片（offset 从 0
// 开始），用于本地分页展示；返回 {items, hasMore}。
export function pageOf(items, limit, offset = 0) {
  const n = Math.max(0, Number(offset) || 0);
  const l = Math.max(1, Number(limit) || 200);
  const slice = (items || []).slice(n, n + l);
  return { items: slice, hasMore: n + slice.length < (items || []).length };
}

// 会话历史只在未限制事件类型或包含 message 时可读取（服务端协议）。
export function historyAllowed(types) {
  const list = types instanceof Set ? [...types] : (Array.isArray(types) ? types : []);
  return list.length === 0 || list.includes('message');
}

// historyStatus 解释响应里的可选 history:{partial,reason}。请求了历史但服务端
// 没返回这个对象时标记 unsupported，UI 据此提示旧版服务端，不假装已含历史。
export function historyStatus(requested, info) {
  if (!requested) return { requested: false, supported: false, partial: false, reason: '', unsupported: false };
  if (!info || typeof info !== 'object' || typeof info.partial !== 'boolean') {
    return {
      requested: true, supported: false, partial: false, unsupported: true,
      reason: '服务端未返回历史查询状态，可能不支持「含历史会话」',
    };
  }
  return {
    requested: true, supported: true, partial: !!info.partial, unsupported: false,
    reason: typeof info.reason === 'string' ? info.reason : '',
  };
}

// historyNoticeText 写清实时窗口覆盖范围（当前卡片每会话最近 100 条）和本次
// 查询是否含历史、是否只有部分历史可读。
export function historyNoticeText({ enabled, allowed = true, loading = false, status } = {}) {
  const base = '实时仅显示每个在列会话最近 100 条提问';
  if (loading) return `${base} · 读取中…`;
  if (!allowed) return `${base} · 当前类型不含「用户消息」，不读取历史会话`;
  if (!enabled) return `${base} · 未读取历史会话`;
  if (status?.unsupported) return `${base} · ${status.reason || '当前服务端不支持含历史会话'}`;
  if (status?.partial) return `${base} · 历史会话部分可读${status.reason ? ' · ' + status.reason : ''}`;
  return `${base} · 已包含历史会话`;
}

// buildQuery 把面板过滤状态翻译成 /api/activity 的查询参数；空值不带，
// 类型数组用逗号连接。history=1 仅在协议允许的类型范围内显式传递。
export function buildQuery({ from, to, ws, run, types, q, limit, cursor, history } = {}) {
  const query = {};
  if (from) query.from = from;
  if (to) query.to = to;
  if (ws) query.ws = ws;
  if (run) query.run = run;
  if (Array.isArray(types) && types.length) query.type = types.join(',');
  if (q) query.q = q;
  if (limit) query.limit = String(limit);
  if (cursor) query.cursor = cursor;
  if (history && historyAllowed(types)) query.history = '1';
  return query;
}

// isLifecycleNoise 识别浏览器连接生命周期的授权/撤销审计：没有归属工作区
// （ws="*"）、run 或 tab。指定标签/会话的授权与其它浏览器操作不是噪声。
export function isLifecycleNoise(ev) {
  if (!ev || ev.type !== 'browser') return false;
  if (ev.ws !== '*' || ev.run || ev.tab) return false;
  return ev.kind === 'grant' || ev.kind === 'revoke';
}

export function noiseSummary(events) {
  let grant = 0, revoke = 0;
  for (const ev of events || []) {
    if (ev.kind === 'grant') grant++;
    else if (ev.kind === 'revoke') revoke++;
  }
  return { count: (events || []).length, grant, revoke };
}

// collapseNoise 把相邻的连接生命周期记录合并成可展开组，其余事件保持原顺序；
// 组 key 取首条事件 id，向后追加分页时展开状态保持稳定。
export function collapseNoise(items, { expanded = new Set(), searching = false } = {}) {
  const out = [];
  let run = null;
  const flush = () => {
    if (!run) return;
    const key = 'noise:' + run[0].id;
    out.push({ kind: 'noise', key, events: run, expanded: expanded.has(key) });
    run = null;
  };
  for (const ev of items || []) {
    if (!searching && isLifecycleNoise(ev)) {
      (run ||= []).push(ev);
    } else {
      flush();
      out.push({ kind: 'event', event: ev });
    }
  }
  flush();
  return out;
}

// resolveTarget 把一条事件解析成点击后的落点。会话事件回到原会话终端，
// 文件事件回到该工作区里的文件（ctx 由调用方按工作区根解析，解析不到
// 时仍给出 ws/path，由 UI 提示而不是静默丢弃）。
export function resolveTarget(ev, { contextOf } = {}) {
  const t = ev.target || {};
  if (t.kind === 'file') {
    const ws = t.ws || ev.ws;
    const ctx = typeof contextOf === 'function' ? contextOf(ws, t.path || ev.path) : null;
    return { kind: 'file', ws, path: t.path || ev.path, line: t.line || 0, ctx: ctx || null };
  }
  if (t.kind === 'history') {
    return {
      kind: 'history',
      ws: t.ws || ev.ws || '',
      engine: t.engine || '',
      session: t.session || '',
      source: t.source || '',
      offset: Number.isInteger(t.offset) && t.offset >= 0 ? t.offset : null,
    };
  }
  return {
    kind: 'session', ws: t.ws || ev.ws, run: t.run || ev.run,
    terminal: t.terminal || ev.terminal || '',
  };
}

// historyOpenSpec 把历史事件转成只读打开请求（复用 session-open → 只读会话页）。
// 缺 source（旧版服务端数据）或缺少会话标识时明确返回原因，绝不触发恢复/新建。
export function historyOpenSpec(ev, target) {
  const t = target || {};
  const ws = t.ws || ev?.ws || '';
  const engine = t.engine || '';
  const session = t.session || '';
  const source = t.source || '';
  if (!ws || !engine || !session) {
    return { ok: false, reason: 'incomplete', message: '这条历史记录缺少会话标识，无法打开' };
  }
  if (!source) {
    return {
      ok: false, reason: 'missing-source',
      message: '这条历史记录缺少会话来源，无法打开',
    };
  }
  const offset = Number.isInteger(t.offset) && t.offset >= 0 ? t.offset : null;
  const match = offset !== null ? { offset, ...(ev?.at ? { at: ev.at } : {}) } : null;
  return { ok: true, ws, session: { engine, id: session, source }, match };
}

// agentOptions 从事件流里提炼 Agent 过滤选项（去重、按名字排序），每项
// 带上 run 与 ws，便于面板显示「Agent（工作区）」。
export function agentOptions(items) {
  const seen = new Map();
  for (const ev of items || []) {
    if (!ev.run || seen.has(ev.run)) continue;
    seen.set(ev.run, { run: ev.run, ws: ev.ws, label: ev.agent || ev.run });
  }
  return [...seen.values()].sort((a, b) => a.label.localeCompare(b.label));
}

// workspaceOptions 提炼工作区过滤选项。
export function workspaceOptions(items) {
  const seen = new Map();
  for (const ev of items || []) {
    if (ev.ws && !seen.has(ev.ws)) seen.set(ev.ws, { ws: ev.ws, label: ev.ws });
  }
  return [...seen.values()].sort((a, b) => a.label.localeCompare(b.label));
}

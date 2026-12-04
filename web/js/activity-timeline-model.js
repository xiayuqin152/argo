// 跨 Agent 全局活动时间线的纯规则（feat/activity-timeline），不碰 DOM，
// node --test 可直接测。事件合约与 GET /api/activity 的 items 一致：
// {id, at(ISO), type, ws, run, terminal?, agent, text, path?, kind?,
//  failed?, target:{kind:'session'|'file', ws, run?, terminal?, path?, line?}}。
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

// 时间窗预设：默认最近 2 小时，可选今天或自定义。
export const PRESETS = Object.freeze([
  ['2h', '最近 2 小时'],
  ['today', '今天'],
  ['custom', '自定义'],
]);

const ISO_RFC3339_RE = /^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[Zz]|[+-]\d{2}:\d{2})$/;

function normalizeCustomTime(raw) {
  const s = typeof raw === 'string' ? raw.trim() : '';
  if (!s) return '';
  const ms = Date.parse(s);
  if (!Number.isFinite(ms)) return '';
  if (ISO_RFC3339_RE.test(s)) return s;
  return new Date(ms).toISOString();
}

// timeWindow 返回本地时区下预设对应的 RFC3339 区间；custom 保留有效 RFC3339
// 并将 datetime-local 等可解析时间转为 ISO RFC3339。今天从本地 00:00 到现在。
export function timeWindow(preset, now = new Date(), custom = {}) {
  const to = now.toISOString();
  if (preset === 'today') {
    const start = new Date(now);
    start.setHours(0, 0, 0, 0);
    return { from: start.toISOString(), to };
  }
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

// buildQuery 把面板过滤状态翻译成 /api/activity 的查询参数；空值不带，
// 类型数组用逗号连接。
export function buildQuery({ from, to, ws, run, types, q, limit, cursor } = {}) {
  const query = {};
  if (from) query.from = from;
  if (to) query.to = to;
  if (ws) query.ws = ws;
  if (run) query.run = run;
  if (Array.isArray(types) && types.length) query.type = types.join(',');
  if (q) query.q = q;
  if (limit) query.limit = String(limit);
  if (cursor) query.cursor = cursor;
  return query;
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
  return {
    kind: 'session', ws: t.ws || ev.ws, run: t.run || ev.run,
    terminal: t.terminal || ev.terminal || '',
  };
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

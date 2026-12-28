// Settings › 网络 › 网关 (UD-08): the Macs' recent drops, from GET
// /api/gateway/disconnects (internal/gateway/disconnects.go). The Mac says
// why and for how long in the hello it reconnects with; the gateway adds
// how it closed the old stream. Pure text model; network-settings.js
// renders it.
import { refusalTime } from './gateway-refusals.js';

// Same retention as internal/gateway/disconnects.go's MaxDisconnects.
export const MAX_DISCONNECTS = 20;

// The Mac's names (mac/Sources/LoomKit/DisconnectTracker.swift).
export const DROP_REASONS = {
  sleep: 'Mac 睡眠',
  network: '网络切换',
  heartbeat_timeout: '心跳超时',
  probe_timeout: '探活无响应',
  server_closed: '远程关闭了连接',
  network_error: '网络错误',
  protocol_error: '协议错误',
  manual: '手动重新连接',
  local_stop: 'Argo 断开',
  other: '其他',
};

// The gateway's close reasons (internal/gateway/session.go).
export const SERVER_REASONS = {
  client_close: 'Mac 关闭了连接',
  heartbeat_timeout: '心跳超时',
  read_error: '读取出错',
  write_error: '写入出错',
  server_close: '远程关闭',
};

const SERVER_ORDER = ['client_close', 'heartbeat_timeout', 'read_error', 'write_error', 'server_close'];

const label = (map, k) => map[k] || k;

// 42 秒 · 8 分 30 秒 · 2 小时 5 分 · 不到 1 秒
export function dropDuration(ms) {
  const s = Math.floor((Number(ms) || 0) / 1000);
  if (s < 1) return '不到 1 秒';
  if (s < 60) return `${s} 秒`;
  const m = Math.floor(s / 60);
  if (m < 60) return s % 60 ? `${m} 分 ${s % 60} 秒` : `${m} 分`;
  const h = Math.floor(m / 60);
  return m % 60 ? `${h} 小时 ${m % 60} 分` : `${h} 小时`;
}

const span = (ms) => (ms > 0 ? dropDuration(ms) : '0 秒');
const finite = (v) => typeof v === 'number' && Number.isFinite(v);
const msField = (v) => (finite(v) && v >= 0 ? v : null);
const text = (v) => (typeof v === 'string' ? v : '');
const stamp = (v) => {
  const t = Date.parse(v);
  return Number.isFinite(t) ? t : -Infinity;
};

// The same drop is identified by device + MacAt; a Mac repeats its record
// until the gateway answered the hello carrying it. Old or malformed
// entries without both fields stay as they are.
function dropKey(e) {
  return e.device != null && finite(e.macAt) ? `${e.device}\u0000${e.macAt}` : null;
}

function normalizeDrops(list) {
  const drops = [];
  const at = new Map();
  let duplicates = 0;
  for (const raw of list || []) {
    if (!raw || typeof raw !== 'object') continue;
    const key = dropKey(raw);
    if (key && at.has(key)) {
      duplicates++;
      const i = at.get(key);
      const prev = drops[i];
      const newer = stamp(raw.back) >= stamp(prev.back);
      drops[i] = newer
        ? { ...prev, ...raw, server: raw.server || prev.server }
        : { ...raw, ...prev, server: prev.server || raw.server };
      continue;
    }
    if (key) at.set(key, drops.length);
    drops.push({ ...raw });
  }
  return { drops, duplicates };
}

export function disconnectRows(list, now = new Date()) {
  return normalizeDrops(list).drops.map((e, i) => {
    const parts = [];
    const offline = msField(e.offlineMs);
    const slept = msField(e.sleptMs);
    const reason = text(e.reason);
    const cause = text(e.cause);
    const server = text(e.server);
    if (cause && cause !== reason) parts.push(`本地：${label(DROP_REASONS, cause)}`);
    if (slept >= 1000 && reason !== 'sleep') parts.push(`其中睡眠 ${dropDuration(slept)}`);
    if (server) parts.push(`远程：${label(SERVER_REASONS, server)}`);
    if (text(e.name)) parts.push(e.name);
    return {
      key: e.macAt != null ? `${e.device}-${e.macAt}` : `${e.device}-${e.at ?? i}`,
      time: e.at ? refusalTime(e.at, now) : '时间未知',
      reason: label(DROP_REASONS, reason || 'other'),
      duration: offline == null ? '断开时长未知' : `断开 ${dropDuration(offline)}`,
      detail: parts.join(' · '),
      error: text(e.detail),
    };
  });
}

// Each drop gets one attribution, from what the Mac concluded (reason) or,
// when reason is missing on an old record, what ended the stream (cause).
const CATEGORIES = [
  ['sleep', '睡眠'],
  ['network', '网络切换'],
  ['heartbeat', '心跳超时'],
  ['probe', '探活超时'],
  ['networkError', '网络错误'],
  ['serverClosed', '远程关闭'],
  ['protocolError', '协议错误'],
  ['user', '主动断开'],
  ['other', '其他'],
  ['missing', '原因缺失'],
];
const CATEGORY_OF = {
  sleep: 'sleep', network: 'network', heartbeat_timeout: 'heartbeat', probe_timeout: 'probe',
  network_error: 'networkError', server_closed: 'serverClosed', protocol_error: 'protocolError',
  manual: 'user', local_stop: 'user', other: 'other',
};
function dropCategory(e) {
  const key = text(e.reason) || text(e.cause);
  return key ? CATEGORY_OF[key] || 'other' : 'missing';
}

// A readable summary of the sampled drops: what is known and missing, the
// sleep-subtracted duration, attribution, and how the gateway's close
// reasons relate to what the Mac saw. Sleep and user-initiated drops are
// never counted as faults; background idle cannot be told apart from use.
export function disconnectSummary(list) {
  const { drops, duplicates } = normalizeDrops(list);
  if (!drops.length) return null;
  const counts = {};
  for (const [k] of CATEGORIES) counts[k] = 0;
  let offlineMs = 0, sleptMs = 0, awakeMs = 0, known = 0, unknown = 0;
  let rest = 0, restKnown = 0, restAwakeMs = 0;
  const serverCounts = new Map();
  const hbBy = { sleep: 0, network: 0, timeout: 0, user: 0, other: 0 };
  let serverMissing = 0;
  for (const e of drops) {
    const cat = dropCategory(e);
    counts[cat]++;
    const offline = msField(e.offlineMs);
    if (offline == null) {
      unknown++;
    } else {
      const slept = Math.min(offline, msField(e.sleptMs) ?? 0);
      const awake = offline - slept;
      known++;
      offlineMs += offline;
      sleptMs += slept;
      awakeMs += awake;
      if (cat !== 'sleep' && cat !== 'user') {
        rest++;
        restKnown++;
        restAwakeMs += awake;
      }
    }
    if (cat !== 'sleep' && cat !== 'user' && offline == null) rest++;
    const server = text(e.server);
    if (!server) {
      serverMissing++;
      continue;
    }
    serverCounts.set(server, (serverCounts.get(server) || 0) + 1);
    if (server === 'heartbeat_timeout') {
      if (cat === 'sleep') hbBy.sleep++;
      else if (cat === 'network') hbBy.network++;
      else if (cat === 'heartbeat' || cat === 'probe') hbBy.timeout++;
      else if (cat === 'user') hbBy.user++;
      else hbBy.other++;
    }
  }

  const n = drops.length;
  const capped = n >= MAX_DISCONNECTS;
  const scope = `最近 ${n} 条断线记录（最多保留 ${MAX_DISCONNECTS} 条${capped ? '，已达上限' : ''}）。旧版 Mac 不上报。` +
    (duplicates ? `已合并重复上报 ${duplicates} 条。` : '');
  const duration = known === 0
    ? `${unknown} 条记录都缺少有效时长。`
    : `${known} 条共断开 ${span(offlineMs)}，其中睡眠 ${span(sleptMs)}，扣除睡眠 ${span(awakeMs)}` +
      (unknown ? `（另 ${unknown} 条缺少有效时长，未计入）` : '');
  const parts = CATEGORIES.filter(([k]) => counts[k] > 0).map(([k, name]) => `${name} ${counts[k]}`);
  const attribution = `Mac 上报 · ${parts.join(' · ')}`;
  const impact = rest === 0
    ? '全部为睡眠或主动断开。'
    : `除睡眠和主动断开外还有 ${rest} 条` +
      (restKnown ? `，其中 ${restKnown} 条扣除睡眠共 ${span(restAwakeMs)}，含后台空闲时间。` : '，时长未知。');
  let serverLine;
  if (serverCounts.size === 0) {
    serverLine = `${serverMissing} 条均缺少服务端关闭原因。`;
  } else {
    const keys = [...SERVER_ORDER.filter((k) => serverCounts.has(k)), ...[...serverCounts.keys()].filter((k) => !SERVER_ORDER.includes(k)).sort()];
    serverLine = `服务端 · ${keys.map((k) => `${label(SERVER_REASONS, k)} ${serverCounts.get(k)}`).join(' · ')}`;
    const hb = serverCounts.get('heartbeat_timeout') || 0;
    if (hb > 0) {
      const hbParts = [
        hbBy.sleep && `睡眠 ${hbBy.sleep}`,
        hbBy.network && `网络切换 ${hbBy.network}`,
        hbBy.timeout && `心跳/探活超时 ${hbBy.timeout}`,
        hbBy.user && `主动断开 ${hbBy.user}`,
        hbBy.other && `其他 ${hbBy.other}`,
      ].filter(Boolean);
      serverLine += `。其中 ${hb} 次心跳超时对应 Mac 上报的${hbParts.join('、')}`;
    }
    if (serverMissing) serverLine += `。${serverMissing} 条没有服务端原因`;
    serverLine += '。';
  }

  return {
    count: n,
    duplicates,
    known,
    unknown,
    offlineMs,
    sleptMs,
    awakeMs,
    counts,
    server: { counts: Object.fromEntries(serverCounts), missing: serverMissing, heartbeatBy: hbBy },
    lines: [scope, duration, attribution, impact, serverLine],
  };
}

const EMPTY = '还没有断线记录。Mac 重连时上报原因和时长，远程保留最近 20 次；较旧的 Mac 版本不上报。';

// BG380-01 (D68): the log on disk could not be read. notSaved: the file was
// left alone and new drops stay in memory until loomd restarts; otherwise
// it was set aside and new drops start a new file.
export function disconnectNotes(d) {
  if (!d || !d.unreadable) return { notice: '', empty: EMPTY };
  return {
    notice: d.notSaved
      ? `断线记录读不了，新的断线不会保存（只留到 Argo 重启）：${d.unreadable}`
      : `之前的断线记录读不了，已移到一旁，新的断线照常保存：${d.unreadable}`,
    empty: '本次启动以来没有新的断线。',
  };
}

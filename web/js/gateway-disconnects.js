// Settings › 网络 › 网关 (UD-08): the Macs' recent drops, from GET
// /api/gateway/disconnects (internal/gateway/disconnects.go). The Mac says
// why and for how long in the hello it reconnects with; the gateway adds
// how it closed the old stream. Pure text model; network-settings.js
// renders it.
import { refusalTime } from './gateway-refusals.js';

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

export function disconnectRows(list, now = new Date()) {
  return (list || []).map((e) => {
    const parts = [];
    if (e.cause && e.cause !== e.reason) parts.push(`本地：${label(DROP_REASONS, e.cause)}`);
    if (e.sleptMs >= 1000 && e.reason !== 'sleep') parts.push(`其中睡眠 ${dropDuration(e.sleptMs)}`);
    if (e.server) parts.push(`远程：${label(SERVER_REASONS, e.server)}`);
    if (e.name) parts.push(e.name);
    return {
      key: `${e.device}-${e.macAt}`,
      time: refusalTime(e.at, now),
      reason: label(DROP_REASONS, e.reason),
      duration: `断开 ${dropDuration(e.offlineMs)}`,
      detail: parts.join(' · '),
      error: e.detail || '',
    };
  });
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

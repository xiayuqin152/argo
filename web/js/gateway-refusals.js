// Settings › 连接与网络 › 网关 (UD-11): the connections the TLS gateway refused
// before they authenticated, from GET /api/gateway/refusals. Pure text
// model; network-settings.js renders it. Inline only: no dialog, no toast,
// since an office network scanner would otherwise interrupt every day.

import { whenText } from './time-text.js';

export const GATEWAY_NOTE = '网关对内网开放，没有凭据的连接都会被拒绝。';

// Kinds as in internal/gateway/refusals.go, in its order.
export const REFUSAL_LABELS = {
  tls: 'TLS 握手失败',
  no_header: '没有请求头',
  malformed: '请求头格式错误',
  auth: '设备凭据无效',
  pair: '配对码错误',
  busy: '未认证连接过多',
  banned: '封禁中直接关闭',
};

export function refusalReasons(counts = {}) {
  const known = Object.keys(REFUSAL_LABELS).filter((k) => counts[k] > 0).map((k) => `${REFUSAL_LABELS[k]} ${counts[k]}`);
  const other = Object.keys(counts).filter((k) => !(k in REFUSAL_LABELS) && counts[k] > 0).map((k) => `${k} ${counts[k]}`);
  return [...known, ...other].join(' · ');
}

// Seconds tell a burst apart; whenText adds the day once it is not today.
export const refusalTime = (iso, now = new Date()) => whenText(iso, now, { seconds: true });

export function gatewaySummary(report) {
  const parts = [];
  if (report.listen) parts.push(`监听 ${report.listen}`);
  if (report.failLimit && report.failWindowSeconds && report.banSeconds) {
    const win = report.failWindowSeconds === 60 ? '每分钟' : `每 ${report.failWindowSeconds} 秒`;
    const tls = report.tlsFailLimit ? `（TLS 握手失败另计，超过 ${report.tlsFailLimit} 次；已配对设备用过的地址不计）` : '';
    parts.push(`同一地址${win}失败超过 ${report.failLimit} 次${tls}封禁 ${Math.round(report.banSeconds / 60)} 分钟`);
  }
  return parts.join('；') + (parts.length ? '。' : '');
}

export function refusalRows(report, now = new Date()) {
  return (report.sources || []).map((s) => ({
    address: s.address,
    reasons: refusalReasons(s.counts),
    total: s.total || 0,
    banned: !!s.banned,
    status: s.banned ? `已封禁，${refusalTime(s.bannedUntil, now)} 自动解除` : '未封禁',
    last: refusalTime(s.last, now),
    first: refusalTime(s.first, now),
  }));
}

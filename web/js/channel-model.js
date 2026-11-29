const states = { ready: '可用', disconnected: 'Mac 已断开', opening: '打开中', restoring: '恢复中', error: '失败', disabled: '未开启' };
export function channelRows(payload) {
  if (!payload || !Array.isArray(payload.channels) || !Array.isArray(payload.bridges)) throw new Error('通道状态返回格式错误');
  const names = new Set();
  const result = [];
  for (const c of payload.channels) {
    if (!c || typeof c.name !== 'string' || typeof c.state !== 'string' || !Number.isFinite(c.bytesIn) || !Number.isFinite(c.bytesOut)) throw new Error('通道状态字段缺失');
    if (names.has(c.name)) throw new Error('通道名称重复');
    names.add(c.name); result.push({ ...c, bridge: payload.bridges.some((b) => b.name === c.name) });
  }
  for (const b of payload.bridges) if (!names.has(b.name)) result.push({ name: b.name, target: b.target, state: 'disabled', bytesIn: 0, bytesOut: 0, conns: 0, bridge: true });
  return result.sort((a, b) => a.name.localeCompare(b.name));
}
// channelRefused is the line for the connections a channel turned away
// (BG90-02): kept by loomd even after the channel works again, '' if none.
export function channelRefused(c) {
  const r = c?.refused;
  if (!r || !Number.isInteger(r.count) || r.count < 1 || typeof r.reason !== 'string') return '';
  return `已拒绝 ${r.count} 个连接${r.peer ? `（最近来自 ${r.peer}）` : ''}，最近一次：${r.reason}`;
}
export function channelState(c) { return states[c.state] || '状态未知'; }
// A channel that lost its Mac link or failed to open is a fault the status bar
// must show; the dialog's rows and the merged port/channel entry read this one
// rule.
export function channelFault(c) { return c?.state === 'disconnected' || c?.state === 'error'; }
export function channelFaults(rows) {
  return (Array.isArray(rows) ? rows : []).filter(channelFault).map((c) => ({ name: c.name, state: c.state, text: channelState(c) }));
}
export function channelFaultText(faults) {
  if (!faults?.length) return '';
  const shown = faults.slice(0, 3).map((f) => `${f.name}（${f.text}）`).join('、');
  return `通道故障：${shown}${faults.length > 3 ? ` 等 ${faults.length} 个` : ''}`;
}
// One summary drives the merged status-bar entry and the dialog that explains
// it: counts, the query error, and the channels whose own state is a fault.
export function channelSummary({ rows = [], error = '', local = 0, native = false } = {}) {
  const active = rows.filter((c) => c.state !== 'disabled');
  const faults = channelFaults(rows);
  return {
    count: active.length,
    error: error || '',
    local,
    visible: !!native || !!error || active.length > 0 || local > 0,
    faults,
    fault: !!error || faults.length > 0,
    faultText: error ? `通道查询失败：${error}` : channelFaultText(faults),
  };
}
export function channelBytes(n) {
  if (!Number.isFinite(n) || n < 0) return '未知';
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KiB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MiB`;
}

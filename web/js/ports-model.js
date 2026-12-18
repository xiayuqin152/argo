// Port preview model: response validation, labels, indicator text and the
// refresh cadence. Kept DOM-free so node --test can cover it.

export const OPEN_REFRESH_MS = 4000;
export const IDLE_REFRESH_MS = 10000;

export function portUrl(port) {
  const n = Number(port);
  return Number.isInteger(n) && n > 0 && n <= 65535 ? `http://localhost:${n}/` : '';
}

// normalizePorts keeps only well-formed entries, drops the server's extra
// fields and sorts by port then terminal so the list is stable between polls.
export function normalizePorts(payload) {
  const list = Array.isArray(payload?.ports) ? payload.ports : [];
  return list
    .filter((p) => Number.isInteger(p?.port) && p.port > 0 && p.port <= 65535)
    .map((p) => ({
      port: p.port,
      address: typeof p.address === 'string' ? p.address : '',
      loopback: p.loopback === true,
      pid: Number.isInteger(p.pid) ? p.pid : 0,
      process: typeof p.process === 'string' ? p.process : '',
      terminal: typeof p.terminal === 'string' ? p.terminal : '',
      title: typeof p.title === 'string' ? p.title : '',
      // v1.43: set only when the port falls inside an Argo worktree's segment.
      worktree: typeof p.worktree === 'string' ? p.worktree : '',
      worktreeName: typeof p.worktreeName === 'string' ? p.worktreeName : '',
      portRange: typeof p.portRange === 'string' ? p.portRange : '',
    }))
    .sort((a, b) => a.port - b.port || a.terminal.localeCompare(b.terminal));
}

// FT57-03: listeners no terminal could be found for. The server sends them
// only where scopes cannot vouch (no systemd user, macOS): port and process
// name, one row per pair, sorted, the first rows of `total`.
export function normalizeUnowned(payload) {
  const rows = (Array.isArray(payload?.unowned) ? payload.unowned : [])
    .filter((u) => Number.isInteger(u?.port) && u.port > 0 && u.port <= 65535)
    .map((u) => ({ port: u.port, process: typeof u.process === 'string' ? u.process : '' }));
  const total = Number.isInteger(payload?.unownedTotal) ? Math.max(payload.unownedTotal, rows.length) : rows.length;
  return { rows, total };
}

export function unownedText(n) {
  return `另有 ${n} 个监听端口不属于任何终端（可能是后台化的进程）`;
}

export function portLabel(p) {
  const wt = p.worktreeName ? ` · 工作树 ${p.worktreeName}` : '';
  return `:${p.port}${p.process ? ' ' + p.process : ''}${p.title ? ' · ' + p.title : ''}${wt}`;
}

const sigPart = (v) => {
  const s = v == null ? '' : String(v);
  return `${s.length}:${s}`;
};

export function portSignature(ports, error, unowned = { rows: [], total: 0 }) {
  let out = `${sigPart(error || '')}|${ports.length}|`;
  for (let i = 0; i < ports.length; i++) {
    const p = ports[i];
    out += `${sigPart(p.port)},${sigPart(p.address)},${sigPart(p.process)},${sigPart(p.terminal)},${sigPart(p.title)},${sigPart(p.worktree)};`;
  }
  const rows = unowned?.rows || [];
  out += `${sigPart(unowned?.total ?? 0)}|${rows.length}|`;
  for (let i = 0; i < rows.length; i++) {
    const u = rows[i];
    out += `${sigPart(u.port)},${sigPart(u.process)};`;
  }
  return out;
}

export function indicatorText(ports, error) {
  return error ? '⇄ !' : `⇄ ${ports.length}`;
}

export function indicatorHidden(ports, error) {
  return ports.length === 0 && !error;
}

// The merged status-bar entry (workspace ports + the Mac's channels) in one
// place: the compact count segments for the button, the fault style
// (channel-fault), the full tooltip/aria text and the part of the popover
// signature that repaints it when a channel changes state.
// A zero side renders no segment at all; its full wording lives in `text`.
// `channels` is channels.js channelStatus().
export function portItemModel({ ports = [], lastError = null, channels = null } = {}) {
  const c = channels || { count: 0, error: '', local: 0, visible: false, faults: [], fault: false, faultText: '' };
  const faults = Array.isArray(c.faults) ? c.faults : [];
  const channelFaulted = !!c.error || faults.length > 0;
  const segments = [];
  if (lastError) segments.push({ kind: 'ports', value: '!', fault: true });
  else if (ports.length > 0) segments.push({ kind: 'ports', value: ports.length, fault: false });
  if (channelFaulted) segments.push({ kind: 'channels', value: c.count > 0 ? c.count : '!', fault: true });
  else if (c.count > 0) segments.push({ kind: 'channels', value: c.count, fault: false });
  const channelLine = c.error ? `通道查询失败：${c.error}` : c.faultText || `Mac ${c.local} 个本地监听 · ${c.count} 个设备通道`;
  const text = [
    lastError ? `端口扫描失败：${lastError}` : `当前工作区 ${ports.length} 个监听端口`,
    channelLine,
    '点击查看端口与通道',
  ].join('\n');
  let chSig = `${sigPart(c.count)},${sigPart(c.local)},${sigPart(c.error)},${c.visible ? '1' : '0'}|${faults.length}|`;
  for (let i = 0; i < faults.length; i++) {
    const f = faults[i];
    chSig += `${sigPart(f.name)},${sigPart(f.state)};`;
  }
  return {
    segments,
    text,
    fault: !!lastError || channelFaulted,
    signature: chSig,
  };
}

// 0 means "do not schedule": a hidden page stops asking entirely.
export function refreshDelay(open, visibility) {
  if (visibility === 'hidden') return 0;
  return open ? OPEN_REFRESH_MS : IDLE_REFRESH_MS;
}

export const NOTICE_GAP_MS = 60000;

// normalizeEphemeral reads the server's kernel ephemeral port range
// ({ephemeral:{low,high}}); anything malformed means "unknown", not a filter.
export function normalizeEphemeral(payload) {
  const e = payload?.ephemeral;
  const ok = (n) => Number.isInteger(n) && n >= 1024 && n <= 65535;
  return e && ok(e.low) && ok(e.high) && e.low <= e.high ? { low: e.low, high: e.high } : null;
}

// FT57-02 / BG228-01: which ports of a scan deserve a 「起了服务」 toast.
// - The first successful scan of a workspace in this page is the baseline.
// - A terminal + port pair qualifies once it is in two scans in a row, so a
//   test server that lives for one poll never shows up.
// - A port inside the kernel ephemeral range (`eph`, from the server) is a
//   random :0 listener (httptest, an e2e loomd) and stays quiet, unless it
//   falls in an Argo worktree segment.
// - One notice per terminal per NOTICE_GAP_MS; the others wait their turn.
// - A pair is told once while it stays; it is forgotten when it goes away, so
//   a restarted server is told again. A port whose terminal the user is
//   looking at (`looking(terminal)`) counts as told.
export function createPortNotices({ looking = () => false, now = Date.now } = {}) {
  const states = new Map(); // host + ws -> { prev, seen } (keys of the last scan / told)
  const lastAt = new Map(); // host + terminal -> time of its last notice
  return function observe(ws, ports, eph = null, hostID = '') {
    const scope = String(hostID || '').toLowerCase();
    const wsKey = `${scope}\u0000${ws}`;
    const t = now();
    for (const [term, at] of lastAt) if (t - at >= NOTICE_GAP_MS) lastAt.delete(term);
    let st = states.get(wsKey);
    const first = !st;
    if (first) states.set(wsKey, st = { prev: new Set(), seen: new Set() });
    const present = new Set();
    const out = [];
    for (const p of ports) {
      const key = `${p.terminal}\u0000${p.port}`;
      const termKey = `${scope}\u0000${p.terminal}`;
      present.add(key);
      if (first) { st.seen.add(key); continue; }
      if (st.seen.has(key) || !st.prev.has(key)) continue;
      if (eph && !p.worktree && p.port >= eph.low && p.port <= eph.high) continue;
      if (looking(p.terminal)) { st.seen.add(key); continue; }
      if (lastAt.has(termKey)) continue;
      st.seen.add(key);
      lastAt.set(termKey, t);
      out.push(p);
    }
    for (const key of st.seen) if (!present.has(key)) st.seen.delete(key);
    st.prev = present;
    return out;
  };
}

// 〈名〉在 :5174 起了服务（node）. who names the terminal's Agent
// (「名」) or the plain terminal (终端「名」), as the page formats it.
export function portNoticeText(p, who) {
  return `${who || '一个终端'}在 :${p.port} 起了服务${p.process ? `（${p.process}）` : ''}`;
}

// Pure parts of 「导出诊断包…」 (diagbundle.js, FT27-01).

// The time ranges offered; loomd reads them as Go durations (?since=30m).
export const RANGES = Object.freeze([
  ['15m', '最近 15 分钟'], ['30m', '最近 30 分钟'], ['1h', '最近 1 小时'], ['3h', '最近 3 小时'], ['24h', '最近 24 小时'],
]);
export const DEFAULT_RANGE = '30m';

// Inside the Mac shell the shell builds the bundle (every host, its own logs);
// a shell without the capability is asked to upgrade, never bypassed. A plain
// browser downloads this host's part straight from loomd.
export function route({ inShell, shellHas }) {
  if (!inShell) return 'download';
  return shellHas ? 'shell' : 'upgrade';
}

export const bundlePath = (since) => `/api/diag/bundle?since=${encodeURIComponent(since)}`;

// The name loomd puts in Content-Disposition, else a dated fallback. Only a
// plain file name is taken: no path separators reach the download attribute.
export function fileName(disposition, now = new Date()) {
  const m = /filename="([^"/\\]+)"/.exec(disposition || '');
  if (m) return m[1];
  const p = (n) => String(n).padStart(2, '0');
  return `argo-diag-${now.getFullYear()}${p(now.getMonth() + 1)}${p(now.getDate())}-${p(now.getHours())}${p(now.getMinutes())}${p(now.getSeconds())}.zip`;
}

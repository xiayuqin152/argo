// Pure view-model helpers for Argo's herdr-core runtime settings section.

const SEMVER_RE = /^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/;

export function validateHerdrCoreVersion(raw) {
  const trimmed = String(raw ?? '').trim();
  if (!trimmed) return { ok: true, version: '' };
  const stripped = trimmed.replace(/^[vV]/, '');
  if (stripped.includes('..') || !SEMVER_RE.test(stripped)) {
    return {
      ok: false,
      version: '',
      error: '版本号格式不正确，请输入如 0.1.22，或留空更新到最新稳定版',
    };
  }
  return { ok: true, version: stripped };
}

export function formatHerdrCoreUptime(ms) {
  const n = Number(ms);
  if (!Number.isFinite(n) || n <= 0) return '';
  const totalSec = Math.floor(n / 1000);
  if (totalSec < 60) return `${totalSec} 秒`;
  const totalMin = Math.floor(totalSec / 60);
  if (totalMin < 60) return `${totalMin} 分钟`;
  const totalHours = Math.floor(totalMin / 60);
  const remMin = totalMin % 60;
  if (totalHours < 24) return remMin ? `${totalHours} 小时 ${remMin} 分` : `${totalHours} 小时`;
  const days = Math.floor(totalHours / 24);
  const remHours = totalHours % 24;
  return remHours ? `${days} 天 ${remHours} 小时` : `${days} 天`;
}

export function herdrCoreStatusView(raw) {
  const data = raw && typeof raw === 'object' ? raw : {};
  const running = Boolean(data.running);
  const busy = Boolean(data.busy);
  const error = typeof data.error === 'string' ? data.error.trim() : '';
  const version = typeof data.version === 'string' ? data.version.trim() : '';
  const binaryVersion = typeof data.binaryVersion === 'string' ? data.binaryVersion.trim() : '';
  const seedVersion = typeof data.seedVersion === 'string' ? data.seedVersion.trim() : '';
  const socket = typeof data.socket === 'string' ? data.socket.trim() : '';
  const binaryPath = typeof data.binaryPath === 'string' ? data.binaryPath.trim() : '';
  const owned = Boolean(data.owned);
  const bundledSeed = Boolean(data.bundledSeed);
  const pid = Number.isFinite(Number(data.pid)) && Number(data.pid) > 0 ? Number(data.pid) : 0;
  const live = Number.isFinite(Number(data.live)) && Number(data.live) >= 0 ? Number(data.live) : 0;
  const finished = Number.isFinite(Number(data.finished)) && Number(data.finished) >= 0 ? Number(data.finished) : 0;
  const holders = Array.isArray(data.holders) ? data.holders : [];

  let state = 'unknown';
  let stateLabel = '未启动';
  if (busy) {
    state = 'warn';
    stateLabel = '繁忙';
  } else if (running) {
    state = 'ok';
    stateLabel = '运行中';
  } else if (error) {
    state = 'bad';
    stateLabel = '异常';
  }

  const displayVersion = version || binaryVersion || seedVersion || '未知';
  const modeLabel = owned ? 'Argo 隔离实例' : '共享实例（与 Persona / Herdr App 互通）';
  const parts = [];
  if (running) {
    parts.push(`v${displayVersion}`);
    if (pid) parts.push(`PID ${pid}`);
    const up = formatHerdrCoreUptime(data.uptimeMs);
    if (up) parts.push(`已运行 ${up}`);
    parts.push(`${live} 个活跃终端`);
    if (finished > 0) parts.push(`${finished} 个已结束`);
    if (holders.length > 0) parts.push(`${holders.length} 个 holder`);
  } else if (busy) {
    parts.push('服务正忙，请稍后刷新');
  } else {
    parts.push(binaryVersion ? `已就绪 v${binaryVersion}` : seedVersion ? `内置基准 v${seedVersion}` : '尚未启动');
    parts.push('打开终端时自动拉起');
  }

  const metaRows = [];
  if (socket) metaRows.push({ label: 'Socket', value: socket, mono: true });
  if (binaryPath) {
    const suffix = bundledSeed ? '（内置种子）' : '';
    metaRows.push({ label: '可执行文件', value: binaryPath + suffix, mono: true });
  }
  if (binaryVersion && version && binaryVersion !== version) {
    metaRows.push({ label: '磁盘版本', value: `v${binaryVersion}（下次热重启后生效）`, mono: false });
  }
  if (seedVersion) {
    metaRows.push({ label: '内置基准版本', value: `v${seedVersion}`, mono: true });
  }
  metaRows.push({ label: '运行模式', value: modeLabel, mono: false });

  return {
    state,
    stateLabel,
    running,
    busy,
    version: displayVersion,
    modeLabel,
    summaryLine: parts.join(' · '),
    metaRows,
    canUpdate: !busy,
    error,
  };
}

export function herdrCoreUpdateSummary(res) {
  const data = res && typeof res === 'object' ? res : {};
  const ver = typeof data.version === 'string' && data.version.trim() ? `v${data.version.trim()}` : '最新版本';
  const prev = typeof data.previousVersion === 'string' && data.previousVersion.trim() ? `v${data.previousVersion.trim()}` : '';
  const live = Number.isFinite(Number(data.live)) && Number(data.live) >= 0 ? Number(data.live) : 0;
  const from = prev && prev !== ver ? `（原 ${prev}）` : '';
  if (data.restarted) {
    return `herdr-core 已更新至 ${ver}${from}，已完成热重启，${live} 个活跃终端保持运行。`;
  }
  return `herdr-core 已安装 ${ver}${from}，将在下次启动终端时生效。`;
}

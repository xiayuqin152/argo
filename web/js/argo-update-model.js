// Pure model and per-host state machine for Argo Linux server self-update
// (GET /api/runtime/argo, POST /api/runtime/argo/update). Zero DOM dependencies
// so `node --test` drives every state transition deterministically.
import { errorLine } from './error-model.js';

export function formatArgoVersion(ver, { withBuild = false } = {}) {
  if (!ver || typeof ver !== 'object') return '';
  const raw = typeof ver.version === 'string' ? ver.version.trim() : '';
  const v = raw ? (/^\d/.test(raw) ? `v${raw}` : raw) : '';
  const hasBuild = Number.isInteger(ver.build) && ver.build > 0;
  if (v && withBuild && hasBuild) return `${v}（build ${ver.build}）`;
  if (v) return v;
  if (hasBuild) return `build ${ver.build}`;
  return '';
}

// Handover and supervisor restarts briefly drop the HTTP/gateway link (502/503/504,
// HostError('host_offline'), LINK_WRITE_REFUSED, or fetch TypeError). Application
// refusals (400/401/403/404/409/500/507) are real errors and must surface immediately.
export function isTransientDisconnectError(err) {
  if (!err) return false;
  const code = String(err.code || '');
  if (code === 'host_offline' || code === 'LINK_WRITE_REFUSED' || code === 'host_timeout') return true;
  const status = Number(err.status || 0);
  if (status === 502 || status === 503 || status === 504) return true;
  if (status >= 400) return false;
  if (err instanceof TypeError) return true;
  const msg = String(err.message || err || '');
  return /failed to fetch|load failed|networkerror|network request failed|socket hang up|econnrefused|connection reset|离线|连接中断|尚未确认连接/i.test(msg);
}

export function argoRuntimeCardView(entry = {}) {
  const status = entry?.status || null;
  const phase = entry?.phase || 'idle';
  const target = entry?.target || status?.latest || null;
  const currentTag = formatArgoVersion(status?.current);
  const currentDetail = formatArgoVersion(status?.current, { withBuild: true });
  const targetTag = formatArgoVersion(target);
  const targetDetail = formatArgoVersion(target, { withBuild: true });

  if (phase === 'updating') {
    return {
      versionTag: currentTag,
      versionDetail: currentDetail,
      badge: { state: 'warn', label: '升级中' },
      checkButton: { label: '检查更新', disabled: true },
      updateButton: { label: '正在升级…', primary: true, disabled: true },
      note: {
        text: `正在下载并校验 ${targetDetail || '最新服务端版本'}，随后原地重启服务（终端与运行中会话不会中断）…`,
        tone: 'muted',
      },
    };
  }

  if (phase === 'reconnecting') {
    return {
      versionTag: currentTag,
      versionDetail: currentDetail,
      badge: { state: 'warn', label: '正在重启' },
      checkButton: { label: '检查更新', disabled: true },
      updateButton: { label: '等待重连…', primary: true, disabled: true },
      note: {
        text: `服务端正在切换到 ${targetTag || '新版本'}，连接将在几秒内自动恢复…`,
        tone: 'muted',
      },
    };
  }

  if (status?.updating) {
    return {
      versionTag: currentTag,
      versionDetail: currentDetail,
      badge: { state: 'warn', label: '升级中' },
      checkButton: { label: '检查更新', disabled: true },
      updateButton: { label: '升级进行中…', primary: false, disabled: true },
      note: { text: '这台服务端正在执行升级交接，请稍候…', tone: 'muted' },
    };
  }

  const checking = phase === 'checking';
  const canUpdate = Boolean(status?.canUpdate);
  const hasAvailable = Boolean(status?.available && status?.latest && canUpdate);

  if (entry?.error) {
    return {
      versionTag: currentTag,
      versionDetail: currentDetail,
      badge: { state: 'bad', label: '操作失败' },
      checkButton: { label: checking ? '检查中…' : '检查更新', disabled: checking },
      updateButton: hasAvailable ? { label: `升级到 ${formatArgoVersion(status.latest)}`, primary: true, disabled: checking } : null,
      note: { text: entry.error, tone: 'bad' },
    };
  }

  if (status && status.supported === false) {
    return {
      versionTag: currentTag,
      versionDetail: currentDetail,
      badge: { state: 'unknown', label: '不支持' },
      checkButton: null,
      updateButton: null,
      note: null,
    };
  }

  if (status?.blockedByRollback) {
    const blockedVer = formatArgoVersion(status.latest, { withBuild: true }) || '目标版本';
    const why = status.rollbackReason || '启动后健康检查未通过';
    return {
      versionTag: currentTag,
      versionDetail: currentDetail,
      badge: { state: 'warn', label: '已拦截回滚版本' },
      checkButton: { label: checking ? '检查中…' : '检查更新', disabled: checking },
      updateButton: null,
      note: {
        text: `${blockedVer} 上次升级未通过健康检查已自动回滚（${why}）；排查后可在远程执行 argo rollbacks clear 再试。`,
        tone: 'warn',
      },
    };
  }

  if (status && !canUpdate) {
    return {
      versionTag: currentTag,
      versionDetail: currentDetail,
      badge: { state: 'warn', label: status.supervised === false ? '未受看护' : '不可原地升级' },
      checkButton: { label: checking ? '检查中…' : '检查更新', disabled: checking },
      updateButton: null,
      note: {
        text: status.reason || '当前服务端未受看护，不支持界面原地升级；请在远程命令行执行 argo update。',
        tone: 'warn',
      },
    };
  }

  if (status?.checkError) {
    return {
      versionTag: currentTag,
      versionDetail: currentDetail,
      badge: { state: 'bad', label: '检查失败' },
      checkButton: { label: checking ? '检查中…' : '重试检查', disabled: checking },
      updateButton: null,
      note: { text: `检查更新失败：${status.checkError}`, tone: 'bad' },
    };
  }

  if (hasAvailable) {
    const nextShort = formatArgoVersion(status.latest);
    const nextFull = formatArgoVersion(status.latest, { withBuild: true });
    return {
      versionTag: currentTag,
      versionDetail: currentDetail,
      badge: { state: 'warn', label: '有新版本' },
      checkButton: { label: checking ? '检查中…' : '重新检查', disabled: checking },
      updateButton: { label: `升级到 ${nextShort || '最新版'}`, primary: true, disabled: checking },
      note: {
        text: `发现新版本 ${nextFull || nextShort}：点击原地升级 Argo 服务，连接短暂重连约 2 秒，终端与运行中会话不会中断。`,
        tone: 'ok',
      },
    };
  }

  if (entry?.summary?.text) {
    return {
      versionTag: currentTag,
      versionDetail: currentDetail,
      badge: { state: 'ok', label: '已是最新' },
      checkButton: { label: checking ? '检查中…' : '检查更新', disabled: checking },
      updateButton: null,
      note: { text: entry.summary.text, tone: entry.summary.tone || 'ok' },
    };
  }

  return {
    versionTag: currentTag,
    versionDetail: currentDetail,
    badge: { state: status ? 'ok' : 'unknown', label: status ? '运行中' : '读取中…' },
    checkButton: { label: checking ? '检查中…' : '检查更新', disabled: checking },
    updateButton: null,
    note: null,
  };
}

function didReachTarget(current, target, prevBuild) {
  if (!current || typeof current !== 'object') return false;
  if (Number.isInteger(target?.build) && target.build > 0 && current.build === target.build) return true;
  if (Number.isInteger(prevBuild) && Number.isInteger(current.build) && current.build > prevBuild) return true;
  if (target?.commit && current.commit) {
    const a = String(current.commit).toLowerCase();
    const b = String(target.commit).toLowerCase();
    if (a.length >= 7 && b.length >= 7 && (b.startsWith(a) || a.startsWith(b))) return true;
  }
  return false;
}

export function createArgoUpdater({
  getApi,
  onChange = () => {},
  onToast = () => {},
  setTimer = (fn, ms) => setTimeout(fn, ms),
  clearTimer = (id) => clearTimeout(id),
  pollMs = 1000,
  settleWaitMs = 800,
  maxAttempts = 45,
} = {}) {
  const entries = new Map();
  let disposed = false;

  const ensureEntry = (hostID) => {
    let e = entries.get(hostID);
    if (!e) {
      e = {
        status: null,
        loaded: false,
        loading: false,
        phase: 'idle',
        target: null,
        targetSha: '',
        prevBuild: null,
        error: '',
        summary: null,
        seq: 0,
        timer: 0,
      };
      entries.set(hostID, e);
    }
    return e;
  };

  const stopTimer = (e) => {
    if (e.timer) {
      clearTimer(e.timer);
      e.timer = 0;
    }
  };

  const notify = (hostID) => {
    if (!disposed) onChange(hostID);
  };

  const load = async (hostID) => {
    if (disposed || !hostID) return null;
    const e = ensureEntry(hostID);
    if (e.phase === 'updating' || e.phase === 'reconnecting') return e.status;
    e.loading = true;
    const seq = ++e.seq;
    try {
      const status = await getApi(hostID).argoRuntime({ quiet: true });
      if (disposed || seq !== e.seq) return null;
      e.status = status || null;
      e.loaded = true;
      e.loading = false;
      notify(hostID);
      return e.status;
    } catch {
      if (disposed || seq !== e.seq) return null;
      e.loading = false;
      return null;
    }
  };

  const ensureLoaded = (hostID) => {
    if (disposed || !hostID) return;
    const e = ensureEntry(hostID);
    if (!e.loaded && !e.loading && e.phase === 'idle') void load(hostID);
  };

  const check = async (hostID) => {
    if (disposed || !hostID) return null;
    const e = ensureEntry(hostID);
    if (e.phase === 'checking' || e.phase === 'updating' || e.phase === 'reconnecting') return null;
    stopTimer(e);
    e.phase = 'checking';
    e.error = '';
    e.summary = null;
    const seq = ++e.seq;
    notify(hostID);
    try {
      const next = await getApi(hostID).argoRuntime({ check: true, quiet: true });
      if (disposed || seq !== e.seq) return null;
      e.status = next || null;
      e.loaded = true;
      e.phase = 'idle';
      if (next && next.status === 'current' && !next.checkError && !next.blockedByRollback && next.canUpdate !== false) {
        const label = formatArgoVersion(next.current, { withBuild: true }) || '当前版本';
        e.summary = { text: `服务端已是最新版本（${label}）。`, tone: 'ok' };
      }
      notify(hostID);
      return next;
    } catch (err) {
      if (disposed || seq !== e.seq) return null;
      e.phase = 'idle';
      e.error = `检查更新失败：${errorLine(err)}`;
      notify(hostID);
      return null;
    }
  };

  const pollReconnect = (hostID, hostName, seq, attempt) => {
    if (disposed) return;
    const e = entries.get(hostID);
    if (!e || e.seq !== seq) return;
    e.timer = 0;
    getApi(hostID).argoRuntime({ quiet: true }).then((next) => {
      if (disposed || e.seq !== seq) return;
      if (next?.updating) {
        if (attempt < maxAttempts) {
          e.timer = setTimer(() => pollReconnect(hostID, hostName, seq, attempt + 1), pollMs);
          return;
        }
      }
      if (didReachTarget(next?.current, e.target, e.prevBuild)) {
        e.status = next;
        e.loaded = true;
        e.phase = 'idle';
        e.target = null;
        e.targetSha = '';
        e.error = '';
        const full = formatArgoVersion(next.current, { withBuild: true });
        const short = formatArgoVersion(next.current);
        e.summary = { text: `已升级到 ${full || short || '最新版本'}，终端与运行中会话保持不断连。`, tone: 'ok' };
        onToast(`${hostName ? `${hostName}：` : ''}Argo 服务端已升级到 ${short || full || '最新版本'}`, 'ok');
        notify(hostID);
        return;
      }
      const sha = String(e.targetSha || '').toLowerCase();
      const rb = sha && Array.isArray(next?.rolledBack)
        ? next.rolledBack.find((r) => String(r?.sha256 || '').toLowerCase() === sha)
        : null;
      if (rb) {
        e.status = next;
        e.loaded = true;
        e.phase = 'idle';
        e.target = null;
        const curVer = formatArgoVersion(next?.current) || '原版本';
        e.error = `新版本未通过健康检查，看护进程已自动回滚到 ${curVer}：${rb.reason || '启动异常'}`;
        notify(hostID);
        return;
      }
      // During the 500ms settle + 2s drain window, old serve can still answer once or twice.
      if (attempt < 8) {
        e.timer = setTimer(() => pollReconnect(hostID, hostName, seq, attempt + 1), pollMs);
        return;
      }
      e.status = next || e.status;
      e.loaded = true;
      e.phase = 'idle';
      e.target = null;
      const curVer = formatArgoVersion(next?.current, { withBuild: true }) || '原版本';
      e.error = `重连后服务端仍为 ${curVer}，升级未生效。`;
      notify(hostID);
    }).catch((err) => {
      if (disposed || e.seq !== seq) return;
      if (attempt < maxAttempts) {
        e.timer = setTimer(() => pollReconnect(hostID, hostName, seq, attempt + 1), pollMs);
        return;
      }
      e.phase = 'idle';
      e.target = null;
      e.error = `等待服务端重连超时：${errorLine(err)}`;
      notify(hostID);
    });
  };

  const update = async (hostID, hostName = '') => {
    if (disposed || !hostID) return null;
    const e = ensureEntry(hostID);
    if (e.phase === 'updating' || e.phase === 'reconnecting') return null;
    stopTimer(e);
    const bound = getApi(hostID);
    e.prevBuild = e.status?.current?.build ?? null;
    e.target = e.status?.latest || null;
    e.targetSha = e.status?.latestSha256 || '';
    e.phase = 'updating';
    e.error = '';
    e.summary = null;
    const seq = ++e.seq;
    notify(hostID);
    try {
      const res = await bound.updateArgoRuntime();
      if (disposed || seq !== e.seq) return null;
      if (res && (res.restarted === false || res.status === 'current')) {
        const cur = res.current || e.status?.current || null;
        if (e.status && cur) e.status = { ...e.status, current: cur, available: false, status: 'current' };
        e.phase = 'idle';
        e.target = null;
        const label = formatArgoVersion(cur, { withBuild: true }) || '最新版本';
        e.summary = { text: `服务端已是最新版本（${label}）。`, tone: 'ok' };
        notify(hostID);
        void load(hostID);
        return res;
      }
      e.prevBuild = res?.current?.build ?? e.prevBuild;
      e.target = res?.target || e.target;
      e.targetSha = res?.sha256 || e.targetSha;
      e.phase = 'reconnecting';
      notify(hostID);
      e.timer = setTimer(() => pollReconnect(hostID, hostName, seq, 0), settleWaitMs);
      return res;
    } catch (err) {
      if (disposed || seq !== e.seq) return null;
      if (isTransientDisconnectError(err)) {
        e.phase = 'reconnecting';
        notify(hostID);
        e.timer = setTimer(() => pollReconnect(hostID, hostName, seq, 0), settleWaitMs);
        return null;
      }
      e.phase = 'idle';
      e.target = null;
      e.error = `升级失败：${errorLine(err)}`;
      notify(hostID);
      void bound.argoRuntime({ quiet: true }).then((next) => {
        if (!disposed && e.seq === seq && next) {
          e.status = next;
          e.loaded = true;
          notify(hostID);
        }
      }).catch(() => {});
      return null;
    }
  };

  const get = (hostID) => entries.get(hostID) || null;

  const prune = (keepIDs) => {
    const keep = new Set(keepIDs);
    for (const [id, e] of entries) {
      if (!keep.has(id) && e.phase !== 'updating' && e.phase !== 'reconnecting') {
        stopTimer(e);
        entries.delete(id);
      }
    }
  };

  const dispose = () => {
    disposed = true;
    for (const e of entries.values()) stopTimer(e);
    entries.clear();
  };

  return { get, ensureLoaded, load, check, update, prune, dispose };
}

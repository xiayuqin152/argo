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

// Handover and supervisor restarts briefly drop the HTTP/gateway link:
// - HostClient throws HostError('host_offline' | 'host_timeout' | 'host_unreachable', status 502/503/504)
// - api.js wraps fetch TypeErrors and ReadStalls into ApiError(0, '无法连接 Argo' | '请求超时…' | '响应中断…')
// - api.js writesPaused throws ApiError(0, LINK_WRITE_REFUSED) with notSent=true
// Application HTTP errors (400/401/403/404/409/500/507) are real refusals and return false.
// Callers dispatching a POST must also check `!err?.notSent` so a pre-dial offline/paused
// write that was never sent fails immediately instead of entering a reconnect loop.
export function isTransientDisconnectError(err) {
  if (!err) return false;
  const code = String(err.code || '');
  if (code === 'host_offline' || code === 'host_timeout' || code === 'host_unreachable') return true;
  const status = Number(err.status ?? -1);
  if (status === 502 || status === 503 || status === 504) return true;
  if (status >= 400) return false;
  if (err instanceof TypeError) return true;
  const msg = String(err.message || err || '');
  if (status === 0 && !err.body && /无法连接 Argo|请求超时|响应中断|与远程的连接正在恢复/.test(msg)) return true;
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

  const checking = phase === 'checking';
  const canUpdate = Boolean(status?.canUpdate);
  const hasAvailable = Boolean(status?.available && status?.latest && canUpdate);

  // Surface explicit errors BEFORE status?.updating so an exhausted poll timeout
  // is never masked behind permanently disabled '升级中' controls.
  if (entry?.error) {
    return {
      versionTag: currentTag,
      versionDetail: currentDetail,
      badge: { state: 'bad', label: '操作失败' },
      checkButton: { label: checking ? '检查中…' : '检查更新', disabled: checking },
      updateButton: hasAvailable ? { label: `升级到 ${formatArgoVersion(status.latest) || '最新版'}`, primary: true, disabled: checking } : null,
      note: { text: entry.error, tone: 'bad' },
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
      checkButton: null,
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
        e.status = next;
        e.loaded = true;
        e.phase = 'idle';
        e.target = null;
        e.error = '服务端升级耗时超过预期，请稍后点「检查更新」刷新状态。';
        notify(hostID);
        return;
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
      // If we entered pollReconnect because load() saw updating:true (external CLI upgrade)
      // without a targetSha and updating is now false, accept the settled state cleanly.
      if (!e.target && !e.targetSha && e.watchedExternalUpdate) {
        e.watchedExternalUpdate = false;
        e.status = next || e.status;
        e.loaded = true;
        e.phase = 'idle';
        e.error = '';
        const full = formatArgoVersion(next?.current, { withBuild: true });
        if (full) e.summary = { text: `服务端当前运行 ${full}。`, tone: 'ok' };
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
      if (attempt < maxAttempts && isTransientDisconnectError(err)) {
        e.timer = setTimer(() => pollReconnect(hostID, hostName, seq, attempt + 1), pollMs);
        return;
      }
      e.watchedExternalUpdate = false;
      e.phase = 'idle';
      e.target = null;
      e.error = `等待服务端重连超时：${errorLine(err)}`;
      notify(hostID);
    });
  };

  const load = async (hostID, hostName = '') => {
    if (disposed || !hostID) return null;
    const e = ensureEntry(hostID);
    if (e.phase === 'checking' || e.phase === 'updating' || e.phase === 'reconnecting') return e.status;
    e.loading = true;
    const seq = ++e.seq;
    try {
      const status = await getApi(hostID).argoRuntime({ quiet: true });
      if (disposed || seq !== e.seq) return null;
      e.status = status || null;
      e.loaded = true;
      e.loading = false;
      e.error = '';
      if (status?.updating) {
        stopTimer(e);
        e.prevBuild = status.current?.build ?? null;
        e.watchedExternalUpdate = true;
        e.phase = 'reconnecting';
        e.timer = setTimer(() => pollReconnect(hostID, hostName, seq, 0), pollMs);
      }
      notify(hostID);
      return e.status;
    } catch (err) {
      if (disposed || seq !== e.seq) return null;
      e.loaded = true;
      e.loading = false;
      e.error = `读取服务端状态失败：${errorLine(err)}`;
      notify(hostID);
      return null;
    }
  };

  const ensureLoaded = (hostID, hostName = '') => {
    if (disposed || !hostID) return;
    const e = ensureEntry(hostID);
    if (!e.loaded && !e.loading && e.phase === 'idle') void load(hostID, hostName);
  };

  const check = async (hostID, hostName = '') => {
    if (disposed || !hostID) return null;
    const e = ensureEntry(hostID);
    if (e.phase === 'checking' || e.phase === 'updating' || e.phase === 'reconnecting') return null;
    stopTimer(e);
    e.loading = false;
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
      if (next?.updating) {
        e.prevBuild = next.current?.build ?? null;
        e.watchedExternalUpdate = true;
        e.phase = 'reconnecting';
        e.timer = setTimer(() => pollReconnect(hostID, hostName, seq, 0), pollMs);
        notify(hostID);
        return next;
      }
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

  const update = async (hostID, hostName = '') => {
    if (disposed || !hostID) return null;
    const e = ensureEntry(hostID);
    if (e.phase === 'updating' || e.phase === 'reconnecting') return null;
    stopTimer(e);
    const bound = getApi(hostID);
    e.loading = false;
    e.watchedExternalUpdate = false;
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
        void load(hostID, hostName);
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
      if (!err?.notSent && isTransientDisconnectError(err)) {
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

  const refreshAll = () => {
    for (const e of entries.values()) {
      if (e.phase === 'idle' && !e.loading) e.loaded = false;
    }
  };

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

  return { get, ensureLoaded, load, check, update, refreshAll, prune, dispose };
}

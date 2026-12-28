// 设置 › 关于 (UD-03): what each running component's row says. Pure, so the
// wording is tested without a page.

function formatFailure(err) {
  const s = String(err || '').trim();
  if (!s) return '重启失败';
  return s.startsWith('重启失败') ? s : `重启失败：${s}`;
}

// aboutRows turns GET /api/components into rows: stale components first
// (loomd sorts them), each with its state line and whether it offers
// 「空闲时重启」/「无损重启」.
export function aboutRows(components) {
  const list = Array.isArray(components) ? components : [];
  const supStale = list.some((c) => c.name === 'supervise' && !c.current);
  return list.map((c) => {
    const n = c.pids?.length || 0;
    const name = n > 1 ? `${c.label}（${n} 个）` : c.label;
    if (c.current) {
      return {
        name: c.name, title: name, build: c.build, state: '当前版本', stale: false,
        action: null, gaveUp: false, blockedBy: '', blockedReason: '',
      };
    }
    let state = '仍在旧版本' + (c.deleted ? '（二进制已被删除）' : '');
    let action = null;
    const gaveUp = Boolean(c.gaveUp);
    const restartMode = c.restart === 'hot' || c.restart === 'idle' ? c.restart : '';
    // The server sends blockedBy; fall back to the same supervisor-first rule
    // so an older server's hot ptyd button is never offered while supervise is stale.
    const inferredBlock = !c.blockedBy && c.name === 'ptyd' && restartMode === 'hot' && supStale;
    const blockedBy = typeof c.blockedBy === 'string' && c.blockedBy
      ? c.blockedBy
      : (inferredBlock ? 'supervise' : '');
    const blockedReason = typeof c.blockedReason === 'string' && c.blockedReason
      ? c.blockedReason
      : (inferredBlock ? '旧版看护进程不识别无损交接标记，会误报终端已结束；请先重启看护进程并确认已是当前版本，再无损重启终端守护进程' : '');
    if (blockedBy) {
      state = blockedBy === 'supervise' ? '等待先重启看护进程' : '等待先完成依赖组件';
      if (c.pending && !gaveUp) action = 'cancel';
    } else if (restartMode) {
      if (gaveUp) {
        action = 'restart';
        state = formatFailure(c.error);
      } else {
        action = c.pending ? 'cancel' : 'restart';
        if (c.pending) {
          if (c.error) state = formatFailure(c.error);
          else if (c.waiting) state = `${restartMode === 'hot' ? '等待就绪后重启' : '等空闲后重启'}：${c.waiting}`;
          else state = restartMode === 'hot' ? '正在无损重启' : '即将重启';
        }
      }
    }
    return {
      name: c.name, title: name, build: c.build || '未知', state,
      why: blockedBy ? (blockedReason || c.why || '') : (c.why || ''),
      stale: true, action, gaveUp, restartMode, waiting: Boolean(c.waiting),
      hasError: Boolean(c.error), blockedBy, blockedReason,
    };
  });
}

// aboutSummary is the line above the list.
export function aboutSummary(rows) {
  const stale = rows.filter((r) => r.stale).length;
  return stale ? `${stale} 个组件仍在运行旧版本：升级只替换 Argo 服务，下面这些要重启后才会用上新版本里的修复。` : '所有组件都在运行当前版本。';
}

// aboutCoordination is the ordered plan shown while the supervisor still runs
// an old build: the supervisor must be current before ptyd may restart, so an
// old supervisor cannot misreport the lossless handoff. Null when no ordered
// steps are needed.
export function aboutCoordination(rows) {
  const sup = rows.find((r) => r.name === 'supervise');
  const ptyd = rows.find((r) => r.name === 'ptyd');
  if (!ptyd || !ptyd.stale) return null;
  const blocked = ptyd.blockedBy === 'supervise';
  const supStale = Boolean(sup && sup.stale);
  const supDone = Boolean(sup && !sup.stale);
  if (!blocked && !(ptyd.restartMode === 'hot' && (supStale || supDone))) return null;
  const step3 = ptyd.restartMode === 'hot'
    ? '再无损重启终端守护进程；交接前后按同主机真实终端 ID 与 Agent 运行比对保留数量。'
    : '再重启终端守护进程（没有终端时才会执行）。';
  return {
    title: '协调升级顺序：先看护进程，再终端守护进程',
    steps: [
      { n: 1, state: supDone ? 'done' : 'current', text: '先重启看护进程：只在空闲时执行，有 Agent 在工作时会等待，不会强制关闭工作中的 Agent。' },
      { n: 2, state: supDone ? 'done' : 'pending', text: '确认看护进程已是当前版本（重启后页面会自动重连并刷新）。' },
      { n: 3, state: supDone ? 'current' : 'blocked', text: step3 },
    ],
  };
}

// aboutHandoff turns GET /api/components handoff into one accurate status
// line. Unknown/partial/canceled are never worded as success or as all
// terminals ended.
export function aboutHandoff(handoff) {
  if (!handoff || typeof handoff !== 'object') return null;
  const num = (v) => (Number.isFinite(Number(v)) ? Number(v) : 0);
  const before = num(handoff.beforeTerminals);
  const kept = num(handoff.keptTerminals);
  const beforeAgents = num(handoff.beforeAgents);
  const keptAgents = num(handoff.keptAgents);
  const reason = typeof handoff.reason === 'string' ? handoff.reason.trim() : '';
  switch (handoff.status) {
    case 'queued':
      return { tone: 'info', text: '已请求无损重启终端守护进程，等待执行…' };
    case 'running':
      return { tone: 'info', text: '正在无损重启终端守护进程，交接后核对同主机终端与 Agent 保留情况…' };
    case 'preserved':
      if (before === 0 && beforeAgents === 0) {
        return { tone: 'ok', text: '无损交接完成：交接前没有终端或 Agent。' };
      }
      return { tone: 'ok', text: `无损交接完成：保留 ${kept}/${before} 个终端、${keptAgents}/${beforeAgents} 个 Agent。` };
    case 'partial': {
      const missing = [
        before > kept ? `${before - kept} 个终端` : '',
        beforeAgents > keptAgents ? `${beforeAgents - keptAgents} 个 Agent` : '',
      ].filter(Boolean).join('、');
      const extra = reason ? `（${reason}）` : '';
      return {
        tone: 'warn',
        text: `无损交接完成，但仅保留 ${kept}/${before} 个终端、${keptAgents}/${beforeAgents} 个 Agent${missing ? `；${missing} 未确认保留` : ''}${extra}。`,
      };
    }
    case 'unknown': {
      const scope = before > 0 || beforeAgents > 0 ? `（交接前 ${before} 个终端、${beforeAgents} 个 Agent）` : '';
      return { tone: 'warn', text: `无法确认无损交接的保留情况${reason ? `：${reason}` : ''}${scope}。` };
    }
    case 'canceled':
      return { tone: 'info', text: '已取消无损重启，终端守护进程未重启。' };
    case 'failed':
      return { tone: 'bad', text: `无损重启未完成${reason ? `：${reason}` : ''}。` };
    default:
      return null;
  }
}

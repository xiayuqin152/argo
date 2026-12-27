// 设置 › 关于 (UD-03): what each running component's row says. Pure, so the
// wording is tested without a page.

function formatFailure(err) {
  const s = String(err || '').trim();
  if (!s) return '重启失败';
  return s.startsWith('重启失败') ? s : `重启失败：${s}`;
}

// aboutRows turns GET /api/components into rows: stale components first
// (loomd sorts them), each with its state line and whether it offers
// 「空闲时重启」.
export function aboutRows(components) {
  return (Array.isArray(components) ? components : []).map((c) => {
    const n = c.pids?.length || 0;
    const name = n > 1 ? `${c.label}（${n} 个）` : c.label;
    if (c.current) return { name: c.name, title: name, build: c.build, state: '当前版本', stale: false, action: null, gaveUp: false };
    let state = '仍在旧版本' + (c.deleted ? '（二进制已被删除）' : '');
    let action = null;
    const gaveUp = Boolean(c.gaveUp);
    const restartMode = c.restart === 'hot' || c.restart === 'idle' ? c.restart : '';
    if (restartMode) {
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
    return { name: c.name, title: name, build: c.build || '未知', state, why: c.why || '', stale: true, action, gaveUp, restartMode, waiting: Boolean(c.waiting), hasError: Boolean(c.error) };
  });
}

// aboutSummary is the line above the list.
export function aboutSummary(rows) {
  const stale = rows.filter((r) => r.stale).length;
  return stale ? `${stale} 个组件仍在运行旧版本：升级只替换 Argo 服务，下面这些要重启后才会用上新版本里的修复。` : '所有组件都在运行当前版本。';
}

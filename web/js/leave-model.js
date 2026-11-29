// FT23-01 「我先走了」, pure. One confirm with three remembered choices:
// notify as away now, keep this Mac awake while local Agents work, queue one
// note for the chosen Agents (delivered after their turn by the existing
// queue, never into a question or permission prompt). leave.js does the rest.

export const LEAVE_NOTE = '我不在，按你的建议继续；遇到对外写操作或权限确认就停下等我。';
export const NOTE_MAX = 2000;
// The confirming click or Enter is not the user coming back.
export const BACK_GRACE = 1500;
// A departure older than this is not restored after a reload.
export const RESTORE_FOR = 7 * 24 * 3600 * 1000;

export function leavePrefs(saved) {
  const s = saved && typeof saved === 'object' ? saved : {};
  const flag = (v) => (typeof v === 'boolean' ? v : true);
  const text = typeof s.text === 'string' ? s.text.trim() : '';
  return { notify: flag(s.notify), awake: flag(s.awake), note: flag(s.note), text: text && text.length <= NOTE_MAX ? text : LEAVE_NOTE };
}

export const defaultTargets = (cards) => (cards || []).filter((a) => a?.run && a.state === 'working').map((a) => a.run);

// results: [{ok, error?}] per chosen Agent.
export function noteResult(results) {
  const list = results || [];
  if (!list.length) return '';
  const unknown = list.filter(r => r.unknown).length;
  if (unknown) return [list.some(r => !r.unknown) ? noteResult(list.filter(r => !r.unknown)) : '', `${unknown} 个接收结果未知，请查看原会话`].filter(Boolean).join('；');
  const ok = list.filter((r) => r.ok).length;
  const failed = list.filter((r) => !r.ok);
  if (!failed.length) return `已给 ${ok} 个 Agent 排好交代，这一轮结束后发送`;
  const why = failed[0].error || '排队失败';
  return ok ? `已给 ${ok} 个 Agent 排好交代；${failed.length} 个没排上：${why}` : `交代没排上：${why}`;
}

// A key or a click, not focus or scrolling, once the grace has passed.
export const isReturn = (leftAt, now, type) => !!leftAt && (type === 'keydown' || type === 'pointerdown') && now - leftAt >= BACK_GRACE;

// BG41-01: one key per host. The Mac shell can serve another host from a
// reused tunnel port, i.e. the same origin and localStorage; a departure or
// choice written for one host must not reach another. The host is the shell's
// host id, else the dev machine's name from /api/health (the same rule as the
// sent history); with neither, nothing is read or written.
const validHost = (h) => typeof h === 'string' && h.length > 0 && h.length <= 200 && !/[\u0000-\u001f\u007f]/.test(h);
export function leaveHost({ shell, server } = {}) {
  if (validHost(shell)) return shell;
  return validHost(server) ? server : null;
}
export const leaveKey = (base, host) => (validHost(host) ? `${base}:${encodeURIComponent(host)}` : null);

export function restoreLeave(saved, now) {
  const at = saved && typeof saved === 'object' ? saved.at : null;
  return Number.isFinite(at) && at > 0 && at <= now && now - at < RESTORE_FOR ? { at } : null;
}

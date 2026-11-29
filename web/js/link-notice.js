// The compact link marker in a terminal pane's header. A lost link used to be
// a floating banner that covered terminal output; the header marker never
// overlaps the viewport (OR-021 round 2). Short text only; the full sentence is
// the hover title. Transient retry/waiting states stay hidden for 2 s so a
// one-second jitter does not flash a marker; exhausted needs the user and is
// immediate.
export const LINK_NOTICE_DELAY_MS = 2000;

const pct = (info) => (info?.attempt ? `（${info.attempt}/${info.max || 3}）` : '');

// linkNotice turns the current native + terminal-socket link state into one
// compact marker, or null when the link is fine.
export function linkNotice({ socket = 'idle', everOpened = false, info = {}, unknown = false, exhausted = false, nativeMessage = '' } = {}) {
  if (exhausted || socket === 'exhausted') {
    return {
      kind: 'exhausted', short: '已停止重连', immediate: true,
      title: nativeMessage || (unknown
        ? '状态未知：自动重连已停止（3/3）；终端仍在远程上运行，点状态栏「重连」'
        : '连接中断，自动重连已停止（3/3）；终端仍在远程上运行，点状态栏「重连」'),
    };
  }
  if (socket === 'retry' || (socket === 'connecting' && everOpened)) {
    const secs = Number.isFinite(info.delay) && info.delay > 0 ? Math.ceil(info.delay / 1000) : 0;
    const short = secs ? `${secs} 秒后重连` : '正在重连';
    const tail = secs ? `，${secs} 秒后重连${pct(info)}` : '，正在重连';
    return {
      kind: 'retry', short, immediate: false,
      title: unknown
        ? `状态未知：与远程断开${tail}…`
        : `连接中断，终端仍在远程上运行${tail}…`,
    };
  }
  if (socket === 'waiting-host') {
    return {
      kind: 'waiting-host', short: '等待远程恢复', immediate: false,
      title: info.message || '状态未知：等待远程连接恢复，终端仍在远程上运行',
    };
  }
  if (unknown) {
    return {
      kind: 'unknown', short: '状态未知', immediate: false,
      title: '状态未知：与远程的连接中断，终端仍在远程上运行',
    };
  }
  return null;
}

// LinkNoticeGate decides when a notice becomes visible. `since` survives
// transitions between the transient kinds (retry → waiting-host), so a
// persistent outage is measured from its first symptom, not from the latest
// retry step. Clearing the notice resets the clock.
// FT60-03: a page that fell behind its terminal's 1 MiB replay buffer gets
// {type:"gap", dropped} and a fresh snapshot: the screen is redrawn from new
// output only. The marker says so for RESYNC_NOTICE_MS after the replay, in
// the same place as the link marker (a link problem takes precedence).
export const RESYNC_NOTICE_MS = 10000;
export function resyncNotice(dropped) {
  const n = Number.isFinite(dropped) && dropped > 0 ? dropped : 0;
  const size = !n ? '' : n >= 1048576 ? `${(n / 1048576).toFixed(1)} MB` : `${Math.ceil(n / 1024)} KB`;
  return { kind: 'resync', short: '已重新同步', immediate: true, title: `终端没跟上，跳过了${size ? ` ${size} ` : '一部分'}输出，已重新同步` };
}

export class LinkNoticeGate {
  constructor(delay = LINK_NOTICE_DELAY_MS) { this.delay = delay; this.since = -1; }
  update(notice, now = Date.now()) {
    if (!notice) { this.since = -1; return { show: false, notice: null, dueAt: 0 }; }
    // A shown immediate notice starts a visible outage: a transient step
    // after it (「重新连接」 → 正在重连) keeps showing instead of hiding for
    // the delay as if a new outage had begun (BG1-17).
    if (notice.immediate) {
      const visibleSince = now - this.delay;
      if (this.since < 0 || this.since > visibleSince) this.since = visibleSince;
      return { show: true, notice, dueAt: 0 };
    }
    if (this.since < 0) this.since = now;
    const dueAt = this.since + this.delay;
    return { show: now >= dueAt, notice, dueAt };
  }
}

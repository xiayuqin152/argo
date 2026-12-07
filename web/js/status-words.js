// OR-004 / FT112-01: the one table of state words. Sidebar, tabs, status
// bar, overview, background sessions, team members and the digest all name a
// state through statusText; nothing else spells them.
export const STATUS_TEXT = Object.freeze({
  working: '运行中', active: '运行中', running: '运行中',
  waiting: '等你回答', error: '出错',
  done: '已完成', complete: '已完成', 'unread-done': '已完成（未查看）', seen: '已完成（已查看）',
  interrupted: '已中断', idle: '空闲',
  stopped: '已停止', exited: '已退出', pending: '排队中', queued: '排队中', unknown: '状态未知',
});
export const statusText = (s) => STATUS_TEXT[s] || '空闲';

// FT112-02: the glyph inside a status dot, by status class. Idle, working
// and unknown have none (CSS draws a dot or a ring). Done is Orca's circled
// check (`unread-done` is a filled emerald circle-check, `seen` a soft circled
// check) and waiting its speech-bubble question mark; 「已中断」 is a pause
// mark, so at 10 px it never reads as 「已完成」's check; error is a warning
// triangle, not a red twin of the idle dot (a11y_more R-04).
const STATUS_SHAPE = Object.freeze({ waiting: 'messageQuestion', complete: 'circleCheck', seen: 'circleCheckSoft', interrupted: 'pause', error: 'warn' });
export const statusShape = (cls, s = '') => (
  s === 'background' ? 'clock'
    : s === 'unread-done' ? 'circleCheckFilled'
      : STATUS_SHAPE[cls] || ''
);

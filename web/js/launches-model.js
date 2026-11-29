// Pure rules for pending Agent launches (FT72-01/02): what a placeholder
// shows and what one read of GET /api/launches changes in a layout.

export const LAUNCH_LOG_LINES = 8;

// The last n lines of a log tail, without the trailing blank line(s).
export function logLines(tail, n = LAUNCH_LOG_LINES) {
  const lines = String(tail || '').replace(/\s+$/, '').split('\n');
  if (lines.length === 1 && lines[0] === '') return '';
  return lines.slice(-n).join('\n');
}

// waiting | launching | setup-failed | setup-unknown | launch-failed | started
export function launchPhase(v) {
  if (v?.state === 'started') return 'started';
  if (v?.state === 'launching') return 'launching';
  if (v?.state === 'blocked') {
    if (v.error) return 'launch-failed';
    // BG88-01: loomd could not read the initialisation state; it may still
    // be running, so this is neither a failure nor "ready".
    return v.setup?.state === 'unknown' ? 'setup-unknown' : 'setup-failed';
  }
  return 'waiting';
}

// When the wait began: the running initialisation's own start, else the
// moment the user asked for the Agent.
export function waitStart(v) {
  const st = v?.setup;
  const running = st && (st.state === 'running' || st.state === 'pending');
  return Date.parse((running && st.started) || v?.created || '') || null;
}

// "0:07", "3:05", "1:02:09": a clock that ticks every second.
export function clockText(ms) {
  const s = Math.max(0, Math.floor((ms || 0) / 1000));
  const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), r = s % 60;
  const two = (x) => String(x).padStart(2, '0');
  return h ? `${h}:${two(m)}:${two(r)}` : `${m}:${two(r)}`;
}

// What one successful list read of a workspace changes. shown: the launch
// ids that have a placeholder leaf in this page's layout.
//   add:   records without a placeholder (another window, a reload that lost
//          the layout, another client) — every page shows them;
//   start: started launches whose placeholder is still here;
//   drop:  placeholders whose record is gone (cancelled, or started so long
//          ago that loomd forgot it).
export function planLaunches(list, shown) {
  const ids = new Set(list.map((v) => v.id));
  return {
    add: list.filter((v) => v.state !== 'started' && !shown.has(v.id)),
    start: list.filter((v) => v.state === 'started' && v.terminal && shown.has(v.id)),
    drop: [...shown].filter((id) => !ids.has(id)),
  };
}

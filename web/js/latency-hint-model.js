// FT37-02: when the link is slow, typing straight into an Agent's terminal
// waits one round trip per key. The page then points once at the composer
// (local editing, one send). Pure: no DOM, clock passed in.
export const HINT_RTT_MS = 200;      // the median must be above this
export const HINT_WINDOW_MS = 30000; // over the last 30 s of RTT reports
export const HINT_CHARS = 10;        // visible characters typed in one burst
export const BURST_GAP_MS = 5000;    // a pause this long starts a new burst

// Median of the RTT over the window ending at `now`. The shell reports a
// value only when it changes, so the last report before the window still
// holds at its start. null without any report.
export function rttMedian(samples, now, windowMs = HINT_WINDOW_MS) {
  const from = now - windowMs;
  const inside = samples.filter((s) => s.at >= from).map((s) => s.ms);
  const before = samples.filter((s) => s.at < from).at(-1);
  const values = before ? [before.ms, ...inside] : inside;
  if (!values.length) return null;
  values.sort((a, b) => a - b);
  const m = values.length >> 1;
  return values.length % 2 ? values[m] : (values[m - 1] + values[m]) / 2;
}

// Keeps the reports a median over the window can still need.
export function pruneSamples(samples, now, windowMs = HINT_WINDOW_MS) {
  const from = now - windowMs;
  const first = samples.findIndex((s) => s.at >= from);
  return first < 0 ? samples.slice(-1) : samples.slice(Math.max(0, first - 1));
}

// Visible characters in one onData chunk: an escape sequence (arrows,
// function keys) and control bytes (Enter, Backspace, Tab) count none; an IME
// commit counts each character.
export function visibleChars(data) {
  if (typeof data !== 'string' || data.startsWith('\x1b')) return 0;
  let n = 0;
  for (const ch of data) if (ch >= ' ' && ch !== '\x7f') n++;
  return n;
}

// The typing burst after one onData chunk in pane `key` at `now`.
export function nextBurst(burst, key, data, now) {
  const same = burst && burst.key === key && now - burst.at < BURST_GAP_MS;
  return { key, at: now, chars: (same ? burst.chars : 0) + visibleChars(data) };
}

export function shouldHint({ median, chars, shown, off }) {
  return !off && !shown && median !== null && median > HINT_RTT_MS && chars >= HINT_CHARS;
}

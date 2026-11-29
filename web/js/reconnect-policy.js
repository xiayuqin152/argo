// One automatic-recovery cycle for a connection (browser WebSocket, native
// tunnel, browser directory, or a workspace/terminal list read). U049: a
// disconnect gets three automatic attempts. Failure 1 waits 1 s, failure 2
// waits 2 s; failure 3 stops automatic recovery and leaves a manual retry.
// A socket must stay open for STABLE_CONNECTION_MS before the cycle resets, so
// a short open + immediate error cannot reset the budget forever.
// online / visible / focus may skip the current wait while the cycle is still
// running, but they never refill an exhausted budget. The Mac link recovering
// (unknown → live) is different: api.js refills the page budget then, because
// the page measured the same tunnel outage the Mac counts as a new round.
export const MAX_RECONNECT_FAILURES = 3;
export const RECONNECT_MAX_DELAY_MS = 30000;
export const STABLE_CONNECTION_MS = 5000;

export const reconnectDelay = (failures) => Math.min(RECONNECT_MAX_DELAY_MS, 1000 * 2 ** Math.max(0, failures - 1));

// EventSource streams that never stop on their own (the hidden Mac consumer)
// back off exponentially after an HTTP error: 1 s, 2 s, 4 s … capped at 60 s.
export const SSE_BACKOFF_MAX_MS = 60000;
export const sseBackoff = (failures) => Math.min(SSE_BACKOFF_MAX_MS, 1000 * 2 ** Math.max(0, failures - 1));

// The page's loomd connection from its core sockets. Each socket is
// {state, recovering, failures, maxFailures, message, nextDelay}. A socket on
// its first attempt (page start, workspace switch) is not a disconnect (FS-1);
// `connecting` counts as reconnecting only for a socket that is recovering:
// an earlier attempt failed or the host link was lost.
// Until loomd has answered this page once, by an HTTP response (`answered`)
// or an opened socket (`opened`), the page is `connecting` (正在连接…,
// BG102-01), not 已连接. After that a socket's first attempt changes nothing:
// going back to 正在连接 when the workspace's sockets start would flash.
export function connectionSummary(sockets, { fetchDown = false, answered = true, opened = true } = {}) {
  let state = 'ok', failures = 0, max = MAX_RECONNECT_FAILURES, delay = 0, message = '';
  for (const s of sockets) {
    failures = Math.max(failures, s.failures || 0);
    max = Math.max(max, s.maxFailures || 0);
    if (s.state === 'exhausted' || s.state === 'gone' || s.state === 'unavailable') { state = 'stopped'; message = s.message || ''; break; }
    if (s.state === 'waiting-host') { if (state === 'ok') state = 'waiting'; if (!message) message = s.message || ''; }
    else if (s.state === 'retry' || (s.state === 'connecting' && s.recovering)) {
      if (state === 'ok' || state === 'waiting') state = 'retry';
      if (!message) message = s.message || '';
      if (s.nextDelay > 0 && (delay === 0 || s.nextDelay < delay)) delay = s.nextDelay;
    }
  }
  if (fetchDown && state === 'ok') state = 'down';
  else if (state === 'ok' && !answered && !opened) state = 'connecting';
  return { state, failures, max, delay, message };
}

export class ReconnectCycle {
  constructor(maxFailures = MAX_RECONNECT_FAILURES) {
    this.maxFailures = maxFailures;
    this.failures = 0;
    this.exhausted = false;
  }

  get isExhausted() { return this.exhausted; }
  get failureCount() { return this.failures; }

  // Returns {failures, max, exhausted, delay?}. The third consecutive failure
  // is terminal for this cycle; a fourth call stays exhausted.
  recordFailure() {
    if (this.exhausted) return { failures: this.failures, max: this.maxFailures, exhausted: true, delay: null };
    this.failures += 1;
    if (this.failures >= this.maxFailures) {
      this.exhausted = true;
      return { failures: this.failures, max: this.maxFailures, exhausted: true, delay: null };
    }
    return { failures: this.failures, max: this.maxFailures, exhausted: false, delay: reconnectDelay(this.failures) };
  }

  // The host layer (Mac tunnel) was already down; this page-side failure is
  // not evidence about loomd and must not consume the page's own budget.
  refundFailure() {
    if (this.failures > 0) this.failures -= 1;
  }

  reset() { this.failures = 0; this.exhausted = false; }
}

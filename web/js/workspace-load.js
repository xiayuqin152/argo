// Reading the terminal list without ever turning a failed read into an empty
// workspace. Unreachable/5xx responses get up to three automatic attempts
// (U049); after the third the caller shows a manual 「重试」. Permission errors
// stop immediately, and malformed success bodies are rejected. `isCurrent()`
// is checked after every await so a delayed response for workspace A cannot
// replace workspace B.
import { validTerminalList } from './layout-model.js';
import { MAX_RECONNECT_FAILURES, ReconnectCycle } from './reconnect-policy.js';

export function classifyListError(error) {
  const status = Number(error?.status);
  if (!Number.isInteger(status) || status === 0 || status >= 500) {
    return { transient: true, status: Number.isInteger(status) ? status : 0, message: error?.message || '无法连接 Argo' };
  }
  return { transient: false, status, message: error?.message || `请求失败（HTTP ${status}）` };
}

export const MAX_AUTO_FAILURES = MAX_RECONNECT_FAILURES;

// fetchList: () => Promise<unknown> (the raw GET /api/terminals body)
// isCurrent: () => boolean
// onRetry: ({failures, max, wait, error}) => void (optional, visible notice)
// cycle: the caller's durable ReconnectCycle. Keeping it outside this call
//   keeps the budget across passive link events; three failures exhaust it.
// hostPaused/waitForHost: a native tunnel outage pauses the cycle without
//   spending its budget; a live link continues the same cycle, not a new one.
export async function loadTerminalList({
  wsId, fetchList, isCurrent, onRetry, cycle = new ReconnectCycle(),
  hostPaused = () => false, waitForHost = async () => {},
  sleep = (ms) => new Promise((r) => setTimeout(r, ms)),
  // Boot must not be held by an unreachable daemon: one attempt is returned as
  // {state:'retry', delay} and the caller schedules the next one. The third
  // failure returns {state:'failed', exhausted:true} so the caller stops.
  stopAfterFailure = false,
}) {
  for (;;) {
    if (!isCurrent()) return { state: 'stale' };
    if (hostPaused()) {
      await waitForHost();
      if (!isCurrent()) return { state: 'stale' };
      continue;
    }
    let raw;
    try {
      raw = await fetchList();
    } catch (error) {
      if (!isCurrent()) return { state: 'stale' };
      // The native host went away: this page-side failure says nothing about
      // loomd and must not consume this cycle's budget.
      if (hostPaused()) {
        await waitForHost();
        if (!isCurrent()) return { state: 'stale' };
        continue;
      }
      const info = classifyListError(error);
      if (!info.transient) {
        return { state: 'failed', error, ...info, failures: cycle.failureCount, attempts: cycle.failureCount, max: cycle.maxFailures, exhausted: false, permanent: true };
      }
      const result = cycle.recordFailure();
      onRetry?.({ failures: result.failures, max: result.max, wait: result.delay, error, ...info });
      if (result.exhausted) {
        return { state: 'failed', error, ...info, transient: true, failures: result.failures, attempts: result.failures, max: result.max, exhausted: true, permanent: false };
      }
      if (stopAfterFailure) return { state: 'retry', error, failures: result.failures, delay: result.delay, ...info };
      await sleep(result.delay);
      continue;
    }
    if (!isCurrent()) return { state: 'stale' };
    const list = validTerminalList(raw, wsId);
    if (!list) return { state: 'invalid', raw, failures: cycle.failureCount, max: cycle.maxFailures };
    const attempts = cycle.failureCount + 1;
    cycle.reset();
    return { state: 'ready', list, failures: 0, attempts };
  }
}

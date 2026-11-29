// Shared visible-only polling. A hidden page keeps at most the request already
// in flight; its answer may update the view but never starts another cycle.
// onData/onError return the next delay in ms, or null to leave the timer off.
export function createVisiblePoller({
  load, onData, onError,
  isVisible = () => typeof document === 'undefined' || (!document.hidden && document.visibilityState !== 'hidden'),
  setTimer = (fn, ms) => setTimeout(fn, ms),
  clearTimer = (id) => clearTimeout(id),
} = {}) {
  if (typeof load !== 'function' || typeof onData !== 'function' || typeof onError !== 'function') {
    throw new TypeError('createVisiblePoller 需要 load、onData、onError 函数');
  }
  let live = false, timer = null, inflight = null, again = false, generation = 0;

  function cancel() {
    if (timer !== null) { clearTimer(timer); timer = null; }
  }
  function schedule(delay) {
    if (delay === null || !live || !isVisible() || again || timer !== null) return;
    timer = setTimer(() => { timer = null; void run(); }, delay);
  }
  function run() {
    if (!live || !isVisible()) return Promise.resolve();
    if (inflight) { again = true; return inflight; }
    cancel();
    const mine = generation;
    let request;
    try { request = load(); } catch (e) { request = Promise.reject(e); }
    const promise = Promise.resolve(request).then(
      async (data) => {
        if (!live || mine !== generation) return null;
        try { return await onData(data); }
        catch (e) {
          if (!live || mine !== generation) return null;
          return onError(e);
        }
      },
      (e) => {
        if (!live || mine !== generation) return null;
        return onError(e);
      },
    ).then((delay) => {
      if (inflight === promise) inflight = null;
      if (!live) return;
      if (!isVisible()) { again = false; return; }
      // resume()/refresh() during a read asks for one fresh answer, not a
      // second overlapping request and not a full polling delay. This also
      // covers stop→start while the invalidated request is still settling.
      if (again) { again = false; return run(); }
      if (mine === generation) schedule(delay);
    }, (e) => {
      if (inflight === promise) inflight = null;
      throw e;
    });
    inflight = promise;
    return promise;
  }
  function refresh() {
    if (!live || !isVisible()) return Promise.resolve();
    if (inflight) { again = true; return inflight; }
    return run();
  }
  return {
    start() { if (live) return inflight || Promise.resolve(); live = true; return refresh(); },
    stop() { live = false; generation++; again = false; cancel(); },
    pause() { again = false; cancel(); },
    resume: refresh,
    refresh,
    // Change cadence without an extra read. An in-flight answer chooses its
    // own next delay when it lands; an idle timer can be replaced directly.
    reschedule(delay) { if (!inflight) { cancel(); schedule(delay); } },
    get pending() { return inflight !== null; },
    get scheduled() { return timer !== null; },
    get live() { return live; },
  };
}

// The returned cleanup owns the poller lifetime as well as the listener.
export function bindPageVisibility(poller, doc = typeof document === 'undefined' ? null : document) {
  if (!doc) return () => poller.stop();
  const onVisibility = () => {
    const hidden = doc.visibilityState ? doc.visibilityState === 'hidden' : doc.hidden;
    if (hidden) poller.pause(); else poller.resume();
  };
  doc.addEventListener('visibilitychange', onVisibility);
  return () => { doc.removeEventListener('visibilitychange', onVisibility); poller.stop(); };
}

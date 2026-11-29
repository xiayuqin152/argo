// N6 collector: times pointerdown / pointerup / click while a measurement
// runs (性能诊断's sample, the perf bench with --click-timing). Nothing is
// registered until start() and stop() removes all of it, so normal use pays
// nothing. The arithmetic and the report shape are clicktiming-model.js.
import { CLICK_TYPES, DURATION_THRESHOLD, KEEP, eventTimingSupported, partsFromEntry, partsFromMarks, clickReport } from './clicktiming-model.js';

export function start() {
  const records = [];
  const push = (r) => { records.push(r); if (records.length > KEEP) records.shift(); };
  const open = new Map(); // event -> marks, between the capture and the bubble listener
  const supported = eventTimingSupported();
  let observer = null;
  if (supported) {
    observer = new PerformanceObserver((list) => {
      for (const e of list.getEntries()) if (CLICK_TYPES.includes(e.name)) push(partsFromEntry(e));
    });
    observer.observe({ type: 'event', durationThreshold: DURATION_THRESHOLD });
  }
  const first = (e) => {
    const m = { type: e.type, timeStamp: e.timeStamp, start: performance.now(), end: null, painted: null };
    open.set(e, m);
    // The next frame starts (its rAF callbacks run, then style, layout and
    // paint). A task posted from here would mark the paint, but WebKit runs
    // it behind every queued WebSocket message: 0.8 s late under Agent output.
    requestAnimationFrame(() => {
      m.painted = performance.now();
      open.delete(e);
      push(partsFromMarks(m));
    });
  };
  const last = (e) => { const m = open.get(e); if (m) m.end = performance.now(); };
  for (const t of CLICK_TYPES) { addEventListener(t, first, true); addEventListener(t, last); }
  return {
    // Records since the previous take (the perf bench reads them per click).
    take: () => records.splice(0),
    pending: () => open.size, // events still waiting for their next frame
    stop() {
      for (const t of CLICK_TYPES) { removeEventListener(t, first, true); removeEventListener(t, last); }
      if (observer) { for (const e of observer.takeRecords()) if (CLICK_TYPES.includes(e.name)) push(partsFromEntry(e)); observer.disconnect(); }
      return clickReport({ supported, records });
    },
  };
}

// N6: a click split into input delay (the event waited for the main thread),
// processing (the page's handlers ran) and presentation (until the next frame
// was painted). Two sources, both reported as they are:
// - 'event-timing': PerformanceEventTiming entries (Chromium; WebKit only from
//   Safari 26.2 per MDN browser-compat-data). The engine reports only events
//   of 16 ms and longer, and `duration` is rounded to 8 ms.
// - 'marks': every event, timed by the page itself: event.timeStamp → the
//   first window capture listener → the last window bubble listener → the
//   next animation frame's callback (the frame's start; its paint follows,
//   so presentation is a lower bound). A handler that stops
//   propagation hides the end: processing and presentation are then null and
//   only the total is known.
// Pure: the listeners live in clicktiming.js; node tests cover this file.
import { summarize } from './perfdiag-model.js';

export const CLICK_TYPES = ['pointerdown', 'pointerup', 'click'];
export const DURATION_THRESHOLD = 16; // the smallest threshold Event Timing accepts
export const KEEP = 300; // records a collector keeps (newest); a 20 s sample has far fewer

const round = (x) => (Number.isFinite(x) ? Math.round(x * 10) / 10 : null);

// `observe({type:'event'})` on an engine without the entry type is ignored
// silently, so support is read from supportedEntryTypes, never from a try.
export const eventTimingSupported = (PO = globalThis.PerformanceObserver) => !!PO?.supportedEntryTypes?.includes('event');

export function partsFromEntry(e) {
  return {
    type: e.name, source: 'event-timing', at: round(e.startTime), interactionId: e.interactionId || 0,
    inputDelay: round(e.processingStart - e.startTime),
    processing: round(e.processingEnd - e.processingStart),
    // duration ends at the paint, rounded to 8 ms: it can fall before processingEnd.
    presentation: round(Math.max(0, e.startTime + e.duration - e.processingEnd)),
    total: round(e.duration),
  };
}

export function partsFromMarks({ type, timeStamp, start, end, painted }) {
  const ended = Number.isFinite(end);
  return {
    type, source: 'marks', at: round(timeStamp),
    inputDelay: round(start - timeStamp),
    processing: ended ? round(end - start) : null,
    presentation: ended ? round(painted - end) : null,
    total: round(painted - timeStamp),
  };
}

// {[source]: {[type]: {n, inputDelay, processing, presentation, total}}}, each part a summarize().
export function clickSummary(records) {
  const out = {};
  for (const r of records) ((out[r.source] ||= {})[r.type] ||= []).push(r);
  for (const byType of Object.values(out)) {
    for (const [type, rs] of Object.entries(byType)) {
      const part = (k) => summarize(rs.map((r) => r[k])); // summarize skips the nulls
      byType[type] = { n: rs.length, inputDelay: part('inputDelay'), processing: part('processing'), presentation: part('presentation'), total: part('total') };
    }
  }
  return out;
}

export function clickReport({ supported, records }) {
  return {
    eventTiming: { supported, durationThreshold: DURATION_THRESHOLD },
    summary: clickSummary(records),
    records: records.slice(-KEEP),
  };
}

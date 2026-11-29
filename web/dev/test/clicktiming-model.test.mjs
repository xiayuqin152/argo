import test from 'node:test';
import assert from 'node:assert/strict';
import { eventTimingSupported, partsFromEntry, partsFromMarks, clickSummary, clickReport, KEEP } from '../../js/clicktiming-model.js';

test('eventTimingSupported reads supportedEntryTypes (WebKit before 26.2 ignores an unknown type silently)', () => {
  for (const [PO, want] of [[{ supportedEntryTypes: ['event', 'longtask'] }, true], [{ supportedEntryTypes: ['mark', 'paint'] }, false], [{}, false], [undefined, false]]) {
    assert.equal(eventTimingSupported(PO), want, JSON.stringify(PO));
  }
});

test('partsFromEntry: delay, handlers, paint; a paint rounded before processingEnd is 0, not negative', () => {
  assert.deepEqual(partsFromEntry({ name: 'click', startTime: 100, processingStart: 130, processingEnd: 150, duration: 64, interactionId: 7 }),
    { type: 'click', source: 'event-timing', at: 100, interactionId: 7, inputDelay: 30, processing: 20, presentation: 14, total: 64 });
  assert.equal(partsFromEntry({ name: 'pointerup', startTime: 0, processingStart: 1, processingEnd: 20, duration: 16 }).presentation, 0);
});

test('partsFromMarks: a stopped event keeps only delay and total', () => {
  const m = { type: 'pointerdown', timeStamp: 10, start: 25, end: 31.24, painted: 48 };
  assert.deepEqual(partsFromMarks(m), { type: 'pointerdown', source: 'marks', at: 10, inputDelay: 15, processing: 6.2, presentation: 16.8, total: 38 });
  assert.deepEqual(partsFromMarks({ ...m, end: null }), { type: 'pointerdown', source: 'marks', at: 10, inputDelay: 15, processing: null, presentation: null, total: 38 });
});

test('clickReport: summary per source and type, nulls left out of a part, newest records kept', () => {
  const recs = [
    partsFromMarks({ type: 'click', timeStamp: 0, start: 10, end: 12, painted: 30 }),
    partsFromMarks({ type: 'click', timeStamp: 0, start: 20, end: null, painted: 40 }),
    partsFromEntry({ name: 'click', startTime: 0, processingStart: 5, processingEnd: 25, duration: 32 }),
  ];
  const s = clickSummary(recs);
  assert.deepEqual(Object.keys(s).sort(), ['event-timing', 'marks']);
  assert.equal(s.marks.click.n, 2);
  assert.equal(s.marks.click.inputDelay.n, 2);
  assert.equal(s.marks.click.processing.n, 1);
  assert.equal(s.marks.click.total.max, 40);
  assert.equal(s['event-timing'].click.processing.p50, 20);
  const many = Array.from({ length: KEEP + 5 }, (_, i) => ({ ...recs[0], at: i }));
  const r = clickReport({ supported: false, records: many });
  assert.equal(r.eventTiming.supported, false);
  assert.equal(r.records.length, KEEP);
  assert.equal(r.records[0].at, 5);
  assert.equal(r.summary.marks.click.n, KEEP + 5);
});

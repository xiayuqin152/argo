import test from 'node:test';
import assert from 'node:assert/strict';
import { BusyMeter, topGrowth, buildBusyReport, buildHangReport, BUSY_TICK_MS } from '../../js/freezewatch-model.js';

// Feeds the meter the ticks of a page whose 250 ms timer fires `late` ms late every time: the next
// tick is armed when the last one runs, so they arrive 250 + late ms apart.
function drive(meter, { from = 0, seconds, late, visible = true }) {
  let fired = null;
  for (let t = from; t < from + seconds * 1000; t += BUSY_TICK_MS + late) fired = meter.tick(t, late, visible) || fired;
  return fired;
}

test('BusyMeter: a calm page never fires; a page blocked 80% of 30 s does', () => {
  const calm = new BusyMeter();
  assert.equal(drive(calm, { seconds: 120, late: 5 }), null);
  const busy = new BusyMeter();
  // a tick 400 ms late every 500 ms of wall time is 80% blocked
  let t = 0, fired = null;
  while (t < 40000) { fired = busy.tick(t, 400) || fired; t += 500; }
  assert.ok(fired, 'fires once the whole window was observed');
  assert.ok(fired.ratio >= 0.8 && fired.ratio <= 1);
  assert.equal(fired.windowMs, 30000);
});

test('BusyMeter: nothing fires before the whole window has been observed', () => {
  const m = new BusyMeter();
  assert.equal(drive(m, { seconds: 29, late: 1500 }), null, 'only 29 s observed');
  assert.ok(drive(m, { from: 29750, seconds: 2, late: 1500 }), 'the 30 s mark fires');
});

test('BusyMeter: a hidden page or a suspension restarts the observation', () => {
  const m = new BusyMeter();
  drive(m, { seconds: 25, late: 1500 });
  assert.equal(m.tick(25000, 1500, false), null, 'hidden: timers are throttled on purpose');
  assert.equal(drive(m, { from: 25100, seconds: 29, late: 1500 }), null, 'a fresh 30 s window is needed');
  const s = new BusyMeter();
  drive(s, { seconds: 25, late: 1500 });
  assert.equal(s.tick(25000, 600000, true), null, 'ten minutes late: the Mac slept');
  assert.equal(drive(s, { from: 25100, seconds: 29, late: 1500 }), null);
});

test('BusyMeter: one report per cooldown while the page stays busy', () => {
  const m = new BusyMeter({ cooldownMs: 600000 });
  let fires = 0;
  for (let t = 0; t < 5 * 60000; t += 500) if (m.tick(t, 450)) fires++;
  assert.equal(fires, 1);
  for (let t = 5 * 60000; t < 11 * 60000; t += 500) if (m.tick(t, 450)) fires++;
  assert.equal(fires, 2, 'and again after the cooldown');
});

test('BusyMeter: lateness never counts more than the window', () => {
  const m = new BusyMeter();
  let fired = null;
  for (let t = 0; t < 40000; t += 100) fired = m.tick(t, 9000) || fired;
  assert.ok(fired.ratio <= 1);
});

test('topGrowth: the counters that grew most, with their rate', () => {
  const rows = topGrowth({ a: 10, b: 0, c: 5 }, { a: 10, b: 600, c: 305, d: 2 }, 30, 2);
  assert.deepEqual(rows, [{ name: 'b', delta: 600, perSec: 20 }, { name: 'c', delta: 300, perSec: 10 }]);
  assert.deepEqual(topGrowth({}, {}, 30), []);
  // grown counters only, fastest first even when they were registered the other way round; a
  // counter that did not move or went down (a reset) is not growth; equal growth is ordered by name
  assert.deepEqual(
    topGrowth({ slow: 0, flat: 7, reset: 90, z: 0, y: 0 }, { slow: 3, flat: 7, reset: 4, fast: 90, z: 5, y: 5 }, 1),
    [{ name: 'fast', delta: 90, perSec: 90 }, { name: 'y', delta: 5, perSec: 5 }, { name: 'z', delta: 5, perSec: 5 }, { name: 'slow', delta: 3, perSec: 3 }],
  );
  assert.equal(topGrowth({}, Object.fromEntries(Array.from({ length: 25 }, (_, i) => [`k${i}`, i + 1])), 1).length, 10);
});

test('buildBusyReport: names the busy share and the fastest counters', () => {
  const r = buildBusyReport({
    now: Date.UTC(2026, 10, 3, 12, 0, 30), busy: { ratio: 0.93, busyMs: 27900, windowMs: 30000 }, seconds: 30,
    counters: { before: { 'browser.flushFrames': 10 }, after: { 'browser.flushFrames': 1900, 'render.sidebar': 12 } },
    state: { editor: { shown: true, frames: 1 }, browserPanes: 1, terminals: 4 },
  });
  assert.equal(r.kind, 'page-busy');
  assert.equal(r.schema, 1);
  assert.equal(r.startedAt, '2026-11-03T12:00:00.000Z');
  assert.equal(r.busyPct, 93);
  assert.equal(r.topCounters[0].name, 'browser.flushFrames');
  assert.equal(r.topCounters[0].perSec, 63);
  assert.match(r.findings[0], /连续 30 s 里有 93% 的时间被占住/);
  assert.match(r.findings[1], /browser\.flushFrames 63\/s/);
  assert.match(r.findings[2], /编辑器显示中（1 个窗口）.*浏览器面板 1 个.*终端窗格 4 个/);
});

test('buildHangReport: recovered, abandoned and never-ended incidents say which', () => {
  const base = { id: 'i1', startedAtMs: Date.UTC(2026, 10, 3, 12, 0, 0), lastAliveAtMs: Date.UTC(2026, 10, 3, 11, 59, 59), prompted: true, reloadedByUser: false,
    window: { visible: true, key: true, occluded: false, webView: { w: 1512, h: 916 }, nativeBrowserViews: 1, scale: 2 },
    pageState: { editor: { shown: false, frames: 1 }, browserPanes: 2 }, appVersion: '0.1.0 build 1131' };
  const recovered = buildHangReport({ ...base, recovered: true, endedAtMs: base.startedAtMs + 14500, durationMs: 14500 }, { counters: { 'browser.flushFrames': 18000 }, uptimeMs: 300000, state: { browserPanes: 2 } });
  assert.equal(recovered.kind, 'page-hang');
  assert.match(recovered.findings[0], /14\.5 s 没有收到页面的回复，之后页面恢复了/);
  assert.match(recovered.findings.join('\n'), /编辑器已隐藏（1 个窗口还在）.*浏览器面板 2 个/);
  assert.match(recovered.findings.join('\n'), /1512×916.*1 个原生浏览器视图/);
  assert.deepEqual(recovered.reportingPage.hotCountersSinceLoad, [{ name: 'browser.flushFrames', delta: 18000, perSec: 60 }]);
  assert.equal(recovered.durationMs, 14500);
  const abandoned = buildHangReport({ ...base, recovered: false, endedAtMs: base.startedAtMs + 20000, durationMs: 20000, reloadedByUser: true });
  assert.match(abandoned.findings[0], /没有恢复就被换掉或窗口关闭/);
  assert.match(abandoned.findings[1], /重新载入/);
  const open = buildHangReport({ ...base, recovered: false });
  assert.match(open.findings[0], /一直没有收到页面的回复，之后 Argo 退出或窗口被重建/);
  assert.equal(open.endedAt, null);
  assert.equal(open.durationMs, null);
});

// Usage popover's live section (U162): minute buckets, the four throughput
// switches, the Codex-only first-token series, the recorded usage toggles,
// the status bar's speed suffix and the section's status line. No DOM.
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  THROUGHPUT_METRICS, throughputMetric, throughputValues, throughputChart, throughputHeadline,
  ttftChart, ttftSamples, recordedValues, recordedChart, recordedMetric,
  usageAvailable, liveSummary, liveStatusText, speedSuffix, speedTitle, buckets,
} from '../../js/tps-live-model.js';

const START = Date.parse('2026-11-11T06:30:00Z');

// Three minute buckets: 1115, 2226 and 3337 recorded tokens; one Codex call
// with a 2.5 s first-token time in the middle minute.
function history(over = {}) {
  return {
    now: new Date(START + 120_000).toISOString(),
    start: new Date(START).toISOString(),
    step: 60,
    total: [10, 20, 30],
    usage: {
      input: [100, 200, 300],
      output: [10, 20, 30],
      cacheRead: [1000, 2000, 3000],
      cacheWrite: [5, 6, 7],
      requests: [1, 2, 3],
      ttft: [0, 2500, 0],
      ttftRequests: [0, 2, 0],
    },
    rate: { rate: 80, estimated: 5, inFlight: 1, stalled: 0 },
    ...over,
  };
}

test('minute buckets come from start and step', () => {
  const xs = buckets(history());
  assert.equal(xs.length, 3);
  assert.equal(xs[0], START);
  assert.equal(xs[2] - xs[1], 60_000);
  assert.deepEqual(buckets({ total: [], start: '', step: 60 }), []);
});

test('the four throughput switches read the recorded counters', () => {
  assert.deepEqual(THROUGHPUT_METRICS.map((m) => m.label), ['TPM', 'TPS', '输出 TPM', '输出 TPS']);
  assert.deepEqual(throughputValues(history(), 'tpm'), [1115, 2226, 3337]);
  assert.deepEqual(throughputValues(history(), 'tps'), [1115 / 60, 2226 / 60, 3337 / 60]);
  assert.deepEqual(throughputValues(history(), 'outTpm'), [10, 20, 30]);
  assert.deepEqual(throughputValues(history(), 'outTps'), [10 / 60, 20 / 60, 30 / 60]);
  // An unknown id falls back to TPM instead of an empty chart.
  assert.equal(throughputMetric('nope').id, 'tpm');
});

test('the throughput chart is one area series with the metric unit', () => {
  const tpm = throughputChart(history(), 'tpm');
  assert.equal(tpm.title, '吞吐量 TPM');
  assert.equal(tpm.unit, 'tokens');
  assert.equal(tpm.unitLabel, 'tok/分');
  assert.equal(tpm.series.length, 1);
  assert.equal(tpm.series[0].area, true);
  assert.deepEqual(tpm.series[0].values, [1115, 2226, 3337]);
  // The unfinished current minute says so in the readout.
  assert.deepEqual(tpm.notes, ['', '', '这一分钟还没结束，数值还会增长']);
  const tps = throughputChart(history(), 'outTps');
  assert.equal(tps.unit, 'number');
  assert.equal(tps.unitLabel, 'tok/s');
  assert.equal(tps.series[0].label, 'tok/s');
});

test('headline and chart use the selected accounting field and API bucket window', () => {
  // A partial current bucket still uses the chart's full sampling window,
  // never elapsed wall time or the separate 10 s output-only rate.
  const h = history({ now: new Date(START + 65_000).toISOString(), step: 30 });
  const values = { tpm: 6674, tps: 3337 / 30, outTpm: 60, outTps: 1 };
  for (const [id, value] of Object.entries(values)) {
    assert.equal(throughputValues(h, id).at(-1), value);
    const headline = throughputHeadline(h, id);
    assert.match(headline.label, /当前 30 秒/);
    assert.match(headline.title, /按 30 秒平均/);
    assert.equal(headline.text.endsWith(throughputMetric(id).unitLabel), true);
    assert.match(headline.label, id.startsWith('out') ? /输出/ : /总.*含缓存/);
  }
  assert.equal(throughputHeadline(history(), 'tpm').text, '3337 tok/分');
  assert.equal(throughputHeadline(history(), 'outTps').text, '0.5 tok/s');
});

test('headline keeps zero, missing history and invalid windows distinct', () => {
  assert.equal(throughputHeadline(history({ usage: { output: [0, 0, 0] } }), 'outTps').text, '0 tok/s');
  for (const h of [null, history({ usage: undefined }), history({ total: [], usage: { output: [] } }), history({ step: 0 }), history({ step: undefined })]) {
    assert.equal(throughputHeadline(h, 'tpm').text, '—');
  }
});

test('first-token latency is in seconds and only where a call reported it', () => {
  const t = ttftChart(history());
  assert.ok(t);
  assert.equal(t.title, '首 Token 延迟');
  assert.equal(t.unitLabel, '秒');
  assert.deepEqual(t.series[0].values, [null, 2.5, null], 'a minute without a sample is a gap, not 0');
  assert.equal(ttftSamples(history()), 2);
  const none = history();
  none.usage.ttftRequests = [0, 0, 0];
  assert.equal(ttftChart(none), null, 'no Codex call, no card');
});

test('recorded usage switches between tokens and requests, cumulative and per minute', () => {
  assert.equal(recordedMetric('requests'), 'requests');
  assert.equal(recordedMetric('nope'), 'tokens');
  assert.deepEqual(recordedValues(history(), 'tokens', 'min'), [1115, 2226, 3337]);
  assert.deepEqual(recordedValues(history(), 'tokens', 'cum'), [1115, 3341, 6678]);
  assert.deepEqual(recordedValues(history(), 'requests', 'min'), [1, 2, 3]);
  assert.deepEqual(recordedValues(history(), 'requests', 'cum'), [1, 3, 6]);
  const cum = recordedChart(history(), 'tokens', 'cum');
  assert.equal(cum.unit, 'tokens');
  assert.equal(cum.unitLabel, 'tok');
  assert.match(cum.title, /累计/);
  const min = recordedChart(history(), 'requests', 'min');
  assert.equal(min.unit, 'number');
  assert.equal(min.unitLabel, '次/分');
});

test('an older server without the usage series is named, never drawn as zeros', () => {
  const old = { now: '', start: new Date(START).toISOString(), step: 60, total: [1, 2, 3], rate: { rate: 0, estimated: 0 } };
  assert.equal(usageAvailable(old), false);
  assert.equal(ttftChart(old), null);
  assert.equal(liveSummary(old), null);
  assert.match(liveStatusText(old), /升级/);
});

test('the status line sums the hour and says when it read', () => {
  const text = liveStatusText(history());
  assert.match(text, /近 1 小时/);
  assert.match(text, /6678 Token/);
  assert.match(text, /6 次请求/);
  assert.match(text, /更新于/);
  assert.match(liveStatusText(null), /正在读取/);
  assert.match(liveStatusText(history(), '连接失败'), /读取失败.*连接失败/);
  assert.match(liveStatusText(history(), '连接失败'), /上次读数/, 'stale charts are named as stale');
});

test('the status-bar suffix is short, hidden when idle, and marks estimates', () => {
  assert.equal(speedSuffix({ rate: 85.4, estimated: 0 }), ' · 85 tok/s');
  assert.equal(speedSuffix({ rate: 0, estimated: 84.6 }), ' · ~85 tok/s');
  assert.equal(speedSuffix({ rate: 40, estimated: 20 }), ' · 60 tok/s');
  assert.equal(speedSuffix({ rate: 0.4, estimated: 0 }), '');
  assert.equal(speedSuffix(null), '');
  assert.match(speedTitle({ rate: 0, estimated: 84.6 }), /85 tok\/s.*估算/);
  assert.equal(speedTitle({ rate: 0, estimated: 0 }), '');
});

test('liveSummary is the hour total and its output share', () => {
  assert.deepEqual(liveSummary(history()), { tokens: 6678, output: 60, requests: 6 });
});

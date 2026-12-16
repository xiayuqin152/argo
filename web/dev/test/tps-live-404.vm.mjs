import assert from 'node:assert/strict';
import vm from 'node:vm';
import fs from 'node:fs/promises';

const flush = () => new Promise((resolve) => setImmediate(resolve));

// A host whose Argo predates the live meter answers GET /api/tps/history with
// 404: tps-live.js says so once and stops polling instead of retrying every
// 15 s for as long as the page is open.
async function checkOldHostStopsPolling() {
  const file = new URL('../../js/tps-live.js', import.meta.url).pathname;
  const pollingFile = new URL('../../js/polling.js', import.meta.url).pathname;
  const document = { hidden: false, visibilityState: 'visible', addEventListener() {}, removeEventListener() {} };
  const settings = {};
  const timers = new Map();
  let nextTimer = 1;
  let requests = 0;
  const queries = [];
  let status = 404;
  const context = vm.createContext({
    console, document, Date,
    setInterval() { return 1; },
    setTimeout(fn, ms) { const id = nextTimer++; timers.set(id, { fn, ms }); return id; },
    clearTimeout(id) { timers.delete(id); },
  });
  const noop = () => {};
  const handlers = new Map();
  const bus = { on: (name, fn) => handlers.set(name, fn), emit: noop };
  function stub(identifier, values) {
    return new vm.SyntheticModule(Object.keys(values), function () {
      for (const [key, value] of Object.entries(values)) this.setExport(key, value);
    }, { context, identifier });
  }
  const module = new vm.SourceTextModule(await fs.readFile(file, 'utf8'), { context, identifier: file });
  await module.link(async (specifier) => {
    if (specifier === './polling.js') return new vm.SourceTextModule(await fs.readFile(pollingFile, 'utf8'), { context, identifier: pollingFile });
    switch (specifier) {
      case './util.js': return stub(specifier, { h: noop, store: { get: (_k, fallback) => fallback, set: noop }, bus });
      case './state.js': return stub(specifier, { app: { settings }, hostFocused: () => true });
      case './api.js': return stub(specifier, {
        apiFor: () => ({ tpsHistory: (query) => { queries.push(query); requests++; return status === 200 ? Promise.resolve({ total: [], rate: { rate: 3 } }) : Promise.reject(Object.assign(new Error('not found'), { status })); } }),
      });
      case './host-client.js': return stub(specifier, { activeHostID: () => 'host-a' });
      case './chart.js': return stub(specifier, { createChart: noop });
      case './error-model.js': return stub(specifier, { errorLine: (e) => String(e?.message || e) });
      case './tps-live-model.js': return stub(specifier, {
        THROUGHPUT_METRICS: [], throughputChart: noop, throughputHeadline: noop, ttftChart: noop, ttftSamples: noop, recordedChart: noop, recordedMetric: noop,
        usageAvailable: noop, liveStatusText: noop, speedSuffix: noop, speedTitle: noop, DEFAULT_THROUGHPUT: 'tpm', DEFAULT_MODE: 'total',
      });
      default: throw new Error(`unexpected import ${specifier}`);
    }
  });
  await module.evaluate();
  await flush(); await flush();
  assert.equal(requests, 1, 'the indicator reads once on load');
  assert.equal(queries.at(-1).models, false, 'closed-panel polling does not aggregate model buckets');
  let seen = null;
  module.namespace.subscribe((history, error) => { seen = { history, error }; });
  assert.match(seen.error, /版本较旧/, 'the 404 is explained as an old host');
  assert.equal(timers.size, 0, 'a 404 schedules no retry');

  // Any other failure keeps retrying, and a host change asks again.
  status = 500;
  handlers.get('host')();
  await flush(); await flush();
  assert.equal(requests, 2, 'a host change reads again');
  assert.equal([...timers.values()].filter((t) => t.ms === 15000).length, 1, 'a 500 retries in 15 s');

  // The open panel polls at 5 s; closing it puts the existing timer straight
  // back into the status bar's 10 s budget without an extra transcript read.
  status = 200;
  handlers.get('host')();
  await flush(); await flush();
  assert.equal(requests, 3);
  assert.deepEqual([...timers.values()].map((t) => t.ms), [10000], 'closed panel uses the low-frequency budget');
  module.namespace.setLivePanelOpen(true);
  await flush(); await flush();
  assert.equal(requests, 4, 'opening the panel refreshes immediately');
  assert.equal(queries.at(-1).models, true, 'the open panel opts into model accounting');
  assert.deepEqual([...timers.values()].map((t) => t.ms), [5000], 'open panel keeps the live cadence');
  module.namespace.setLivePanelOpen(false);
  assert.equal(requests, 4, 'closing the panel does not read again');
  assert.deepEqual([...timers.values()].map((t) => t.ms), [10000], 'closing replaces the 5 s timer');
  const [id, timer] = timers.entries().next().value;
  timers.delete(id); timer.fn(); await flush(); await flush();
  assert.equal(requests, 5);
  assert.equal(queries.at(-1).models, false, 'the next status-only read returns to the original payload');

  settings.workspaceMode = 'session';
  handlers.get('settings')();
  assert.equal(timers.size, 0, 'no host-wide scan runs behind per-session telemetry');
  assert.equal(module.namespace.liveRate(), null);
  handlers.get('host')();
  await flush();
  assert.equal(requests, 5, 'switching hosts does not wake a hidden indicator');
  module.namespace.setLivePanelOpen(true);
  await flush(); await flush();
  assert.equal(requests, 6, 'opening the chart starts exactly one read');
  assert.equal(queries.at(-1).models, true);
  module.namespace.setLivePanelOpen(false);
  assert.equal(timers.size, 0);
  settings.workspaceMode = 'terminal';
  handlers.get('settings')();
  await flush(); await flush();
  assert.equal(requests, 7, 'returning to the terminal refreshes its status');
  assert.equal(queries.at(-1).models, false);
}

await checkOldHostStopsPolling();

import assert from 'node:assert/strict';
import vm from 'node:vm';
import fs from 'node:fs/promises';

const flush = () => new Promise((resolve) => setImmediate(resolve));

function fakeDocument(hidden) {
  const listeners = new Set();
  return {
    hidden,
    get visibilityState() { return this.hidden ? 'hidden' : 'visible'; },
    addEventListener(name, fn) { if (name === 'visibilitychange') listeners.add(fn); },
    removeEventListener(name, fn) { listeners.delete(fn); },
    emit() { for (const fn of listeners) fn(); },
  };
}

async function checkUsageHidden() {
  const file = new URL('../../js/usagestats.js', import.meta.url).pathname;
  const pollingFile = new URL('../../js/polling.js', import.meta.url).pathname;
  const document = fakeDocument(true);
  const timers = new Map();
  let nextTimer = 1;
  const requests = [];
  const context = vm.createContext({
    console, document, Date,
    setInterval() { return 1; },
    setTimeout(fn, ms) { const id = nextTimer++; timers.set(id, { fn, ms }); return id; },
    clearTimeout(id) { timers.delete(id); },
  });
  const source = await fs.readFile(file, 'utf8');
  const module = new vm.SourceTextModule(source, { context, identifier: file });
  const noop = () => {};
  const bus = { on: noop, emit: noop };
  const modelNames = ['usageIndicatorText', 'usageIndicatorTitle', 'formatCost', 'todayOf', 'dayBars', 'rankRows', 'pricingNote', 'pricingAction', 'pricingRows', 'pricingPayload', 'blankPricingRow', 'coverageText', 'metricOf', 'cacheHitPercent', 'panelDays', 'emptyUsage'];
  const model = Object.fromEntries(modelNames.map((name) => [name, () => null]));
  model.PANEL_DAYS = [1, 7, 30];
  model.panelDays = (value) => value;
  function stub(identifier, values) {
    return new vm.SyntheticModule(Object.keys(values), function () {
      for (const [key, value] of Object.entries(values)) this.setExport(key, value);
    }, { context, identifier });
  }
  await module.link(async (specifier) => {
    if (specifier === './polling.js') {
      return new vm.SourceTextModule(await fs.readFile(pollingFile, 'utf8'), { context, identifier: pollingFile });
    }
    switch (specifier) {
      case './util.js': return stub(specifier, { h: noop, put: noop, morph: noop, icon: noop, bus, store: { get: (_key, fallback) => fallback, set: noop } });
      case './state.js': return stub(specifier, { app: { settings: {} }, hostFocused: () => true });
      case './api.js': return stub(specifier, {
        apiFor: () => ({
          usageSummary: (days, force) => new Promise((resolve, reject) => requests.push({ days, force, resolve, reject })),
          upstreamStatus: (days) => Promise.resolve({ days, scanning: false, errors: 0, errorRate: 0, hourly: [] }),
        }),
        api: {},
      });
      case './host-client.js': return stub(specifier, { activeHostID: () => 'host-a' });
      case './commands.js': return stub(specifier, { register: noop });
      case './ui.js': return stub(specifier, { toast: noop, toastError: noop, registerDialog: () => ({ isTop: () => true, remove: noop }), menuOpen: () => false });
      case './ime.js': return stub(specifier, { createImeGuard: () => ({ ownsKeyDown: () => false }), bindImeGuard: () => noop });
      case './usage.js': return stub(specifier, { formatTokens: String });
      case './focus.js': return stub(specifier, { focusableElements: () => [], captureFocusTarget: noop, restoreFocus: noop });
      case './usagestats-model.js': return stub(specifier, model);
      case './tps-live.js': return stub(specifier, {
        setLivePanelOpen: noop,
        createLiveView: () => ({ el: {}, update: noop, destroy: noop }),
        speedSuffixText: () => '',
        speedSuffixTitle: () => '',
      });
      default: throw new Error(`unexpected import ${specifier}`);
    }
  });
  await module.evaluate();
  await flush();
  assert.equal(requests.length, 0, 'a hidden page does not start the initial scan');

  document.hidden = false; document.emit();
  await flush();
  assert.equal(requests.length, 1, 'becoming visible reads immediately');
  assert.equal(requests[0].days, 1, 'closed-panel background polling requests 1-day summary');
  module.namespace.load(true);
  module.namespace.load(true);
  await flush();
  assert.equal(requests.length, 1, 'manual refreshes share the active request');

  requests[0].resolve({ days: 7, scanning: true });
  await flush();
  assert.equal(requests.length, 2, 'the queued refresh follows without another 1.2 s wait');
  assert.equal(requests[1].days, 1, 'closed-panel queued refresh still requests 1-day summary');
  assert.equal(requests[1].force, true);

  document.hidden = true; document.emit();
  requests[1].resolve({ days: 7, scanning: true });
  await flush();
  assert.equal(timers.size, 0, 'a scanning answer that landed hidden starts no timer');
  for (const timer of [...timers.values()]) timer.fn();
  await flush();
  assert.equal(requests.length, 2, 'hidden timers issue no requests');

  document.hidden = false; document.emit();
  await flush();
  assert.equal(requests.length, 3);
  requests[2].resolve({ days: 7, scanning: true });
  await flush();
  assert.deepEqual([...timers.values()].map((timer) => timer.ms), [1200]);
  const due = [...timers.values()]; timers.clear();
  for (const timer of due) timer.fn();
  await flush();
  assert.equal(requests.length, 4);
  assert.equal(requests[3].force, false, 'the 1.2 s scan polls progress without forcing another rescan');
  requests[3].resolve({ days: 7, scanning: true });
  await flush();
  assert.equal(timers.size, 1);

  document.hidden = true; document.emit();
  assert.equal(timers.size, 0, 'hiding clears the scheduled scan');
  document.hidden = false; document.emit();
  await flush();
  assert.equal(requests.length, 5, 'visible again performs one fresh read');
  assert.equal(requests[4].force, false);
  requests[4].resolve({ days: 7, scanning: false });
  await flush();
  assert.equal(timers.size, 0, 'a finished scan stays stopped');

  // An older host without /api/usage/upstream must not hide a successful
  // summary; 404/405 names the upgrade, every other failure shows its error.
  const summaryData = { days: 7, marker: 'summary' };
  const notFound = Object.assign(new Error('not found'), { status: 404 });
  const pair = await module.namespace.usageLoadPair({
    usageSummary: () => Promise.resolve(summaryData),
    upstreamStatus: () => Promise.reject(notFound),
  }, 7, false);
  assert.equal(pair.data, summaryData, 'a 404 upstream does not hide the summary');
  assert.equal(pair.health, null);
  assert.equal(pair.healthError, notFound);
  const upgradeNotice = module.namespace.upstreamNotice(null, pair.healthError);
  assert.equal(upgradeNotice.kind, 'upgrade');
  assert.equal(upgradeNotice.text, '上游统计需要升级该主机后才能查看');
  const serverError = Object.assign(new Error('boom'), { status: 500 });
  const errorNotice = module.namespace.upstreamNotice(null, serverError);
  assert.equal(errorNotice.kind, 'error');
  assert.equal(errorNotice.text, '上游统计读取失败：boom');
  await assert.rejects(module.namespace.usageLoadPair({
    usageSummary: () => Promise.reject(new Error('summary down')),
    upstreamStatus: () => Promise.resolve({}),
  }, 7, false), /summary down/);

  // The selected day can be zero just after midnight while the last 24 hours
  // still have yesterday's errors; the chart/legend use the 24-hour series.
  const hourly = module.namespace.upstreamHourly({ errors: 0, hourly: [{ errors: 2, byKind: { rate_limit: 2 } }] });
  assert.equal(hourly.hasErrors, true, 'a zero selected-day total keeps the 24-hour view');
  assert.equal(hourly.errors, 2);
  assert.equal(hourly.kinds.length, 1);
  assert.equal(hourly.kinds[0].name, 'rate_limit');
  assert.equal(hourly.kinds[0].errors, 2);
  assert.equal(module.namespace.upstreamHourly({ errors: 0, hourly: [] }).hasErrors, false);
}

await checkUsageHidden();
console.log('usage hidden polling checks passed');

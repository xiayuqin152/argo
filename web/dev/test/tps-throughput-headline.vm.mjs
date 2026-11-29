// Drive the production renderer, metric model and poller with recorded API
// fixtures. No browser, native transcript, real request or real preference.
import assert from 'node:assert/strict';
import vm from 'node:vm';
import fs from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const reproduce = process.argv[2] === '--reproduce';
const root = reproduce ? path.resolve(process.argv[3]) : fileURLToPath(new URL('../../js/', import.meta.url));
const sourceRoot = reproduce ? path.join(root, 'web/js') : root;
const flush = async () => { await new Promise((resolve) => setImmediate(resolve)); };
const START = Date.parse('2026-11-16T00:00:00Z');

function fixture(multiplier = 1, step = 60) {
  return {
    start: new Date(START).toISOString(), now: new Date(START + step * 1000 + 15_000).toISOString(), step,
    total: [999, 999], // duration-spread OUTPUT TPS: never total token accounting
    rate: { rate: 743, estimated: 0, inFlight: 0 }, // independent 10 s output sample
    usage: {
      input: [77, 1000 * multiplier], output: [88, 600 * multiplier],
      cacheRead: [99, 4000 * multiplier], cacheWrite: [66, 400 * multiplier],
      requests: [1, 2], ttft: [0, 0], ttftRequests: [0, 0],
    },
  };
}

// A small DOM boundary records elements and click handlers; all selection,
// rendering, rate conversion and saved-state decisions run production code.
function h(selector, attrs, ...children) {
  if (attrs == null || typeof attrs !== 'object' || Array.isArray(attrs) || attrs.children) {
    children.unshift(attrs); attrs = {};
  }
  const classes = new Set(selector.split('.').slice(1));
  const attributes = { ...attrs };
  return {
    classes, children: children.flat(Infinity).filter((v) => v != null),
    dataset: attrs.dataset || {}, textContent: '', title: '', hidden: false,
    onclick: attrs.onclick, onchange: attrs.onchange, value: attrs.value || '',
    replaceChildren(...next) { this.children = next.flat(Infinity).filter((v) => v != null); },
    classList: { toggle(name, on) { if (on) classes.add(name); else classes.delete(name); } },
    setAttribute(key, value) { attributes[key] = value; },
    getAttribute(key) { return attributes[key]; },
  };
}
function find(node, predicate) {
  if (!node || typeof node !== 'object') return null;
  if (predicate(node)) return node;
  for (const child of node.children || []) { const found = find(child, predicate); if (found) return found; }
  return null;
}
const byClass = (view, cls) => find(view.el, (node) => node.classes?.has(cls));
const button = (view, id) => find(view.el, (node) => node.dataset?.id === id);

async function harness(preference = '', indicator = false) {
  const saved = new Map([['loom.tps.throughput', preference]]);
  const handlers = new Map();
  const timers = new Map();
  const requests = [];
  const charts = [];
  const settings = { usageIndicator: indicator };
  let host = 'a', timerID = 0, onVisibility;
  const document = {
    hidden: false, visibilityState: 'visible',
    addEventListener(name, fn) { if (name === 'visibilitychange') onVisibility = fn; }, removeEventListener() {},
  };
  const context = vm.createContext({
    console, document, Date, Intl,
    setTimeout(fn, ms) { const id = ++timerID; timers.set(id, { fn, ms }); return id; },
    clearTimeout(id) { timers.delete(id); },
  });
  function stub(identifier, values) {
    return new vm.SyntheticModule(Object.keys(values), function () {
      for (const [key, value] of Object.entries(values)) this.setExport(key, value);
    }, { context, identifier });
  }
  const boundaries = {
    'util.js': {
      h, store: { get: (key, fallback) => saved.get(key) ?? fallback, set: (key, value) => saved.set(key, value) },
      bus: { on: (key, fn) => handlers.set(key, fn), emit() {} },
    },
    'state.js': { app: { settings }, hostFocused: (id) => host === id },
    'host-client.js': { activeHostID: () => host },
    'api.js': { apiFor: (hostID) => ({ tpsHistory: (options) => new Promise((resolve, reject) => requests.push({ hostID, options, resolve, reject })) }) },
    'chart.js': { createChart: () => {
      const chart = { el: h('div.chart'), update(data) { this.data = data; }, destroy() {} };
      charts.push(chart); return chart;
    } },
    'error-model.js': { errorLine: (e) => String(e.message) },
  };
  const cache = new Map();
  async function load(filename) {
    if (cache.has(filename)) return cache.get(filename);
    const name = path.basename(filename);
    const module = boundaries[name] ? stub(filename, boundaries[name])
      : new vm.SourceTextModule(await fs.readFile(filename, 'utf8'), { context, identifier: filename });
    cache.set(filename, module);
    return module;
  }
  const module = await load(path.join(sourceRoot, 'tps-live.js'));
  await module.link((specifier, importer) => load(path.resolve(path.dirname(importer.identifier), specifier)));
  await module.evaluate();
  async function answer(data, models = true) {
    const request = requests.shift(); assert.ok(request, 'a live read is pending');
    if (!reproduce) assert.equal(request.options?.models, models, 'only panel reads explicitly request native per-model buckets');
    request.resolve(data); await flush();
  }
  return {
    live: module.namespace, saved, timers, charts, requests, answer,
    async open() {
      const view = module.namespace.createLiveView();
      document.hidden = true; document.visibilityState = 'hidden';
      module.namespace.setLivePanelOpen(true);
      document.hidden = false; document.visibilityState = 'visible'; onVisibility();
      await flush(); return view;
    },
    close(view) { module.namespace.setLivePanelOpen(false); view.destroy(); },
    stopStatus() { settings.usageIndicator = false; handlers.get('settings')(); },
    async tick() { const [id, timer] = timers.entries().next().value || []; assert.ok(timer); timers.delete(id); timer.fn(); await flush(); },
    async switchHost(id) { host = id; handlers.get('host')(); await flush(); },
  };
}

if (reproduce) {
  const env = await harness();
  const view = await env.open(); await env.answer(fixture());
  assert.equal(button(view, 'tpm').getAttribute('aria-pressed'), 'true');
  assert.equal(env.charts[0].data.unitLabel, 'tok/分');
  assert.equal(env.charts[0].data.series[0].values.at(-1), 6000);
  assert.equal(byClass(view, 'us-speed-value').textContent, '743 tok/s');
  assert.equal(byClass(view, 'us-speed-label').textContent, '最近 10 秒输出');
  console.log('REPRODUCED: active TPM chart = 6000 tok/分; production headline = 743 tok/s · 最近 10 秒输出');
  env.close(view); assert.equal(env.timers.size, 0); assert.equal(env.requests.length, 0);
} else {
  const env = await harness();
  let view = await env.open(); await env.answer(fixture());
  const cases = [
    ['tpm', '6000 tok/分', '本分钟总吞吐量（含缓存）', 6000, 'tok/分'],
    ['tps', '100 tok/s', '本分钟平均总吞吐量（含缓存）', 100, 'tok/s'],
    ['outTpm', '600 tok/分', '本分钟输出吞吐量', 600, 'tok/分'],
    ['outTps', '10 tok/s', '本分钟平均输出吞吐量', 10, 'tok/s'],
  ];
  function check(id, text, label, value, unit) {
    assert.equal(button(view, id).getAttribute('aria-pressed'), 'true');
    assert.equal(byClass(view, 'us-speed-value').textContent, text, id);
    assert.equal(byClass(view, 'us-speed-label').textContent, label, id);
    assert.equal(env.charts.at(-3).data.unitLabel, unit);
    assert.equal(env.charts.at(-3).data.series[0].values.at(-1), value);
    assert.doesNotMatch(byClass(view, 'us-speed-value').title, /10 秒|估算/);
  }
  for (const item of cases) { button(view, item[0]).onclick(); check(...item); }
  assert.equal(env.live.speedSuffixText(), ' · 743 tok/s', 'status bar keeps its existing live-output contract');
  await env.tick(); await env.answer(fixture(2));
  check('outTps', '20 tok/s', '本分钟平均输出吞吐量', 20, 'tok/s');
  env.live.setLivePanelOpen(true); await flush(); await env.answer(fixture(3));
  check('outTps', '30 tok/s', '本分钟平均输出吞吐量', 30, 'tok/s');
  env.close(view); view = await env.open(); await env.answer(fixture());
  check(...cases[3]);
  assert.equal(env.saved.get('loom.tps.throughput'), 'outTps');

  await env.switchHost('b');
  assert.equal(byClass(view, 'us-speed-value').textContent, '—', 'switching host drops the prior number');
  assert.equal(button(view, 'outTps').getAttribute('aria-pressed'), 'true', 'selection stays saved across hosts');
  await env.answer(fixture(4)); check('outTps', '40 tok/s', '本分钟平均输出吞吐量', 40, 'tok/s');
  await env.switchHost('c'); await env.switchHost('d');
  await env.answer(fixture(9));
  assert.equal(byClass(view, 'us-speed-value').textContent, '—', 'an old-host response is ignored');
  await env.answer(fixture(5)); check('outTps', '50 tok/s', '本分钟平均输出吞吐量', 50, 'tok/s');

  await env.tick(); env.requests.shift().reject(new Error('offline')); await flush();
  check('outTps', '50 tok/s', '上次读数 · 本分钟平均输出吞吐量', 50, 'tok/s');
  button(view, 'tpm').onclick(); check('tpm', '3万 tok/分', '上次读数 · 本分钟总吞吐量（含缓存）', 30000, 'tok/分');
  await env.tick(); await env.answer(fixture(0));
  for (const [id, , label, , unit] of cases) {
    button(view, id).onclick(); check(id, `0 ${unit}`, label, 0, unit);
  }
  view.update({ ...fixture(), usage: undefined }, '');
  assert.equal(byClass(view, 'us-speed-value').textContent, '—', 'old hosts do not substitute output TPS for total usage');
  view.update(null, ''); assert.equal(byClass(view, 'us-speed-value').textContent, '—');
  env.close(view); assert.equal(env.timers.size, 0); assert.equal(env.requests.length, 0);

  const invalid = await harness('unknown'); const fallback = await invalid.open();
  await invalid.answer(fixture());
  assert.equal(button(fallback, 'tpm').getAttribute('aria-pressed'), 'true', 'invalid preference retains the default contract');
  invalid.close(fallback); assert.equal(invalid.timers.size, 0); assert.equal(invalid.requests.length, 0);

  // The existing production view consumes per-model buckets from the same
  // poll response. Changing the selector neither fetches nor saves a profile.
  function withModels(multiplier = 1, step = 60) {
    const data = fixture(multiplier, step);
    for (const key of Object.keys(data.usage)) data.usage[key][0] = 0;
    data.usage.requests[1] = 4;
    data.usage.ttft[1] = 2666.7; data.usage.ttftRequests[1] = 3;
    data.byModel = [['provider/model-a', .5, 2, 2000, 2], ['vendor/model-b', .25, 1, 4000, 1], ['unknown', .125, 2, 1000, 1], ['', .25, 1, 0, 0]].map(([model, weight, requests, ttft, samples]) => ({
      model,
      usage: {
        ...Object.fromEntries(['input', 'output', 'cacheRead', 'cacheWrite'].map((key) => [key, data.usage[key].map((n) => n * weight)])),
        requests: [0, requests], ttft: [0, ttft], ttftRequests: [0, samples],
      },
    }));
    return data;
  }
  const filtered = await harness(); let filteredView = await filtered.open();
  await filtered.answer(withModels());
  const selector = () => byClass(filteredView, 'us-live-model-select');
  const choose = (value) => { selector().value = value; selector().onchange(); };
  const headline = () => byClass(filteredView, 'us-speed-value').textContent;
  const values = () => filtered.charts.at(-3).data.series[0].values;
  assert.equal(selector().value, '', 'every opening defaults to all models');
  assert.equal(selector().disabled, false);
  assert.equal(selector().getAttribute('aria-label'), '实时统计模型');
  assert.deepEqual(selector().children.map((option) => option.children[0]), ['所有模型', 'provider/model-a', 'vendor/model-b', 'unknown', '未记录模型']);
  const allValues = [...values()];
  choose('model:provider/model-a');
  assert.equal(headline(), '3000 tok/分');
  assert.equal(filtered.charts.at(-2).data.series[0].values.at(-1), 3000, 'recorded tokens use the same model');
  assert.equal(filtered.charts.at(-1).data.series[0].values.at(-1), 2, 'TTFT uses that model’s native samples');
  assert.match(byClass(filteredView, 'us-live-status').textContent, /provider\/model-a.*2 次请求/);
  for (const [id, text, number] of [['tps', '50 tok/s', 50], ['outTpm', '300 tok/分', 300], ['outTps', '5 tok/s', 5]]) {
    button(filteredView, id).onclick();
    assert.equal(headline(), text);
    assert.equal(values().at(-1), number);
    assert.equal(selector().value, 'model:provider/model-a');
  }
  assert.equal(filtered.live.speedSuffixText(), ' · 743 tok/s', 'the independent all-model status-bar rate is unchanged');
  choose('model:vendor/model-b'); assert.equal(headline(), '2.5 tok/s');
  assert.equal(filtered.charts.at(-1).data.series[0].values.at(-1), 4);
  choose('model:'); assert.equal(headline(), '2.5 tok/s');
  assert.match(byClass(filteredView, 'us-live-status').textContent, /未记录模型.*1 次请求/);
  choose('model:unknown'); assert.equal(headline(), '1.25 tok/s');
  assert.match(byClass(filteredView, 'us-live-status').textContent, /unknown.*2 次请求/);
  choose('model:'); assert.equal(headline(), '2.5 tok/s', '未记录模型不与名为 unknown 的模型合并');
  assert.equal(filtered.requests.length, 0, 'selection does not add reads');
  assert.equal([...filtered.saved.keys()].some((key) => /model/.test(key)), false, 'the selector never saves a profile or model setting');
  choose(''); button(filteredView, 'tpm').onclick();
  assert.deepEqual([...values()], allValues, 'All restores the exact original curve on the same time grid');
  assert.equal(headline(), '6000 tok/分');
  choose('model:provider/model-a');
  await filtered.tick(); await filtered.answer(withModels(2, 30));
  assert.equal(selector().value, 'model:provider/model-a');
  assert.equal(headline(), '1.2万 tok/分', 'model selection keeps the new API bucket duration');
  button(filteredView, 'tps').onclick(); assert.equal(headline(), '200 tok/s');
  const empty = withModels(0); empty.byModel = []; empty.usage.requests = [0, 0];
  await filtered.tick(); await filtered.answer(empty);
  assert.equal(selector().value, 'model:provider/model-a', 'a model aging out is not silently replaced with All');
  assert.equal(headline(), '0 tok/s');
  assert.match(byClass(filteredView, 'us-live-status').textContent, /当前时间窗暂无该模型调用/);
  assert.equal(selector().children.length, 2, 'the empty view keeps All and the explicit choice');
  await filtered.tick(); await filtered.answer(withModels());
  assert.equal(headline(), '50 tok/s', 'new samples repopulate the selected model');
  await filtered.tick(); await filtered.answer(fixture());
  assert.equal(selector().value, 'model:provider/model-a', '短暂缺少 byModel 时保留已选模型');
  assert.equal(headline(), '0 tok/s', '缺少模型桶时不得回退到全部模型');
  assert.equal(filtered.charts.at(-3).data.unitLabel, 'tok/s', '短暂缺失模型桶不改变单位');
  assert.match(byClass(filteredView, 'us-live-status').textContent, /provider\/model-a.*当前时间窗暂无该模型调用/);
  await filtered.tick(); await filtered.answer(withModels());
  assert.equal(selector().value, 'model:provider/model-a');
  assert.equal(headline(), '50 tok/s', '模型桶恢复后继续使用原选择');
  await filtered.tick();
  await filtered.switchHost('model-host');
  await filtered.answer(withModels(8));
  assert.equal(selector().value, '', 'a host change clears the previous host’s model selection');
  assert.equal(headline(), '—');
  await filtered.answer(withModels()); assert.equal(headline(), '100 tok/s');
  choose('model:provider/model-a');
  filtered.close(filteredView); filteredView = await filtered.open(); await filtered.answer(withModels());
  assert.equal(selector().value, '', 'reopening starts with All');
  filteredView.update(fixture(), '');
  assert.equal(selector().disabled, true, 'older hosts retain their all-model history without claiming filter support');
  assert.match(selector().title, /尚不支持按模型筛选/);
  assert.equal(headline(), '100 tok/s');
  filtered.close(filteredView);
  assert.equal(filtered.timers.size, 0); assert.equal(filtered.requests.length, 0);

  // A status-only read can still be in flight when the panel opens. Its
  // model-less answer must not erase an explicit choice from the last cache.
  const mixed = await harness('', true); let mixedView = await mixed.open();
  await mixed.answer(fixture(90), false);
  assert.equal(byClass(mixedView, 'us-speed-value').textContent, '—');
  await mixed.answer(withModels()); mixed.close(mixedView);
  await mixed.tick(); mixedView = await mixed.open();
  const mixedSelect = byClass(mixedView, 'us-live-model-select');
  mixedSelect.value = 'model:provider/model-a'; mixedSelect.onchange();
  await mixed.answer(fixture(90), false);
  assert.equal(mixedSelect.value, 'model:provider/model-a');
  assert.equal(byClass(mixedView, 'us-speed-value').textContent, '3000 tok/分', 'the late status-only read never replaces the selected model with global data');
  await mixed.answer(withModels(2));
  assert.equal(byClass(mixedView, 'us-speed-value').textContent, '6000 tok/分');
  mixed.close(mixedView); mixed.stopStatus();
  assert.equal(mixed.timers.size, 0); assert.equal(mixed.requests.length, 0);
  console.log('PASS: four metrics, polling/manual refresh, reopen, host reset/stale response, stale read, zero and unavailable data; no timers or requests remain.');
  console.log('PASS: native model selection, unknown models, cross-model totals, all four units, TTFT/recorded scopes, refresh, aging out, host switch, reopen and older hosts.');
}

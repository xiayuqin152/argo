// The usage popover's 「实时」 section and the status bar's live speed suffix
// (U162). Data comes from GET /api/tps/history: the on-demand TPS meter reads
// what was appended to the native transcripts when a page asks, and nothing
// runs in the daemon between reads. The page polls only while it is visible
// and only while something shows the number (the status-bar indicator, or the
// open panel); a hidden page and a page with the indicator turned off read
// nothing.
import { h, store, bus } from './util.js';
import { app, hostFocused } from './state.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { createVisiblePoller, bindPageVisibility } from './polling.js';
import { createChart } from './chart.js';
import { errorLine } from './error-model.js';
import {
  THROUGHPUT_METRICS, throughputChart, throughputHeadline, ttftChart, ttftSamples,
  recordedChart, recordedMetric, usageAvailable, liveStatusText,
  speedSuffix, speedTitle, DEFAULT_THROUGHPUT, DEFAULT_MODE,
} from './tps-live-model.js';

// The open panel benefits from a fast chart. The always-visible status-bar
// suffix uses the documented low-frequency budget while the panel is closed.
const LIVE_POLL = 5000;
const STATUS_POLL = 10000;
const LIVE_RETRY = 15000;
const LIVE_KEY = 'loom.tps.throughput';
const RECORDED_KEY = 'loom.tps.recorded';
const MODE_KEY = 'loom.tps.mode';

let history = null;
let error = '';
let seq = 0;
let activeRead = null;
let panelOpen = false;
const listeners = new Set();
let lastSpeedText = '';
let lastSpeedTitle = '';

export function liveRate() {
  return history?.rate || null;
}

export function speedSuffixText() {
  return speedSuffix(liveRate());
}

export function speedSuffixTitle() {
  return speedTitle(liveRate());
}

function notify() {
  for (const fn of listeners) fn(history, error);
  // Charts need every answer (including its timestamp). The status bar
  // consumes only the speed text/title; an unchanged idle read must not
  // rebuild the whole bar on each polling tick.
  const text = speedSuffixText(), title = speedSuffixTitle();
  if (text !== lastSpeedText || title !== lastSpeedTitle) {
    lastSpeedText = text;
    lastSpeedTitle = title;
    if (showSpeedInBar()) bus.emit('tps');
  }
}

// subscribe calls fn with the current answer now and after every read until
// the returned function is called.
export function subscribe(fn) {
  listeners.add(fn);
  fn(history, error);
  return () => listeners.delete(fn);
}

const poller = createVisiblePoller({
  load: () => {
    const read = { my: ++seq, hostID: activeHostID(), models: panelOpen };
    activeRead = read;
    return apiFor(read.hostID).tpsHistory({ models: read.models }).then((data) => ({ data, read }));
  },
  onData: ({ data, read }) => {
    if (read !== activeRead || read.my !== seq || !hostFocused(read.hostID)) return null;
    // Opening queues a fresh model-aware read. A status-only answer already
    // in flight must not erase the model choice or briefly show global data.
    if (panelOpen && !read.models) return LIVE_POLL;
    history = data;
    error = '';
    notify();
    return panelOpen ? LIVE_POLL : STATUS_POLL;
  },
  onError: (e) => {
    const read = activeRead;
    if (!read || read.my !== seq || !hostFocused(read.hostID)) return null;
    // A host whose Argo predates the live meter answers 404: say so once and
    // stop polling it; a host change or reopening the panel asks again.
    if (e?.status === 404) {
      history = null;
      error = '这台主机的 Argo 版本较旧，没有实时速度；升级后可用';
      notify();
      return null;
    }
    error = errorLine(e);
    notify();
    return LIVE_RETRY;
  },
});

// Chat shows a per-session rate returned with its transcript. It never
// needs the separate host-wide scan unless the user opens the charts.
function showSpeedInBar() {
  return app.settings.workspaceMode !== 'session' && app.settings.usageIndicator !== false;
}

function sync() {
  if (panelOpen || showSpeedInBar()) poller.start();
  else if (poller.live) {
    poller.stop();
    history = null;
    error = lastSpeedText = lastSpeedTitle = '';
  }
}

// The panel opens and closes the live section; an open panel also asks for a
// fresh read so its charts do not wait for the next tick.
export function setLivePanelOpen(on) {
  const wasLive = poller.live, wasOpen = panelOpen;
  panelOpen = !!on;
  sync();
  if (panelOpen && wasLive) poller.refresh();
  else if (!panelOpen && wasOpen && poller.live) poller.reschedule(STATUS_POLL);
}

bindPageVisibility(poller);
bus.on('settings', sync);
// The totals belong to the focused host: drop the old host's answer and read
// the new one's.
bus.on('host', () => {
  seq++;
  history = null;
  error = '';
  activeRead = null;
  notify();
  poller.refresh();
});
bus.on('conn', (state) => { if (state === 'ok' && error) poller.refresh(); });
sync();

function segButton(id, label, on, onclick) {
  return h('button.us-range-btn' + (on ? '.on' : ''), {
    type: 'button', 'aria-pressed': on ? 'true' : 'false', dataset: { id }, onclick,
  }, label);
}

// pick updates one group's pressed state without rebuilding it, so keyboard
// focus stays on the button the user just pressed.
function pick(buttons, id) {
  for (const b of buttons) {
    const on = b.dataset.id === id;
    b.classList.toggle('on', on);
    b.setAttribute('aria-pressed', String(on));
  }
}

function chartCard(title, controls, chart, hint = '') {
  return h('div.us-live-card', h('div.us-live-head', h('h4', hint ? { title: hint } : {}, title), controls), chart.el);
}

// createLiveView builds the section once per open panel; update() rewrites
// the charts in place, so the usage statistics' own re-renders do not reset
// the hover or the chosen switches.
export function createLiveView() {
  // This is a view choice, not a profile/model setting. Each opening starts
  // with the original all-model history; refreshes and unit switches keep it.
  let model = null;
  let modelOptions = '';
  const savedMetric = store.get(LIVE_KEY, '');
  let metric = THROUGHPUT_METRICS.some((m) => m.id === savedMetric) ? savedMetric : DEFAULT_THROUGHPUT;
  let recMetric = recordedMetric(store.get(RECORDED_KEY, ''));
  let recMode = store.get(MODE_KEY, '') === 'min' ? 'min' : DEFAULT_MODE;
  const throughput = createChart();
  const recorded = createChart();
  const ttft = createChart();

  const modelLabel = (id) => id || '未记录模型';
  const modelValue = (id) => id === null ? '' : 'model:' + id;
  const modelSelect = h('select.us-live-model-select', {
    'aria-label': '实时统计模型',
    onchange: () => {
      model = modelSelect.value === '' ? null : modelSelect.value.slice('model:'.length);
      update(history, error);
    },
  });
  const modelControl = h('label.us-live-model', h('span', '模型'), modelSelect);

  function syncModels(next) {
    const supported = Array.isArray(next?.byModel);
    if (!next) model = null;
    const ids = supported ? next.byModel.map((row) => row.model) : [];
    // A selected model can leave the moving hour. Keep the explicit choice
    // visible with zero samples rather than silently showing all models.
    if (model !== null && !ids.includes(model)) ids.push(model);
    const key = JSON.stringify(ids);
    if (key !== modelOptions) {
      modelOptions = key;
      modelSelect.replaceChildren(h('option', { value: '' }, '所有模型'),
        ...ids.map((id) => h('option', { value: modelValue(id), title: modelLabel(id) }, modelLabel(id))));
    }
    modelSelect.value = modelValue(model);
    modelSelect.disabled = !supported || ids.length === 0;
    modelSelect.title = !next ? '正在读取模型' : !supported ? '当前主机尚不支持按模型筛选' : model === null ? '所有模型' : modelLabel(model);
  }

  function viewHistory() {
    if (model === null || !history) return history;
    const row = history.byModel?.find((row) => row.model === model);
    return { ...history, usage: row ? row.usage : { output: new Array(history.total.length).fill(0) } };
  }

  const throughputButtons = THROUGHPUT_METRICS.map((m) => segButton(m.id, m.label, m.id === metric, () => {
    metric = m.id;
    store.set(LIVE_KEY, metric);
    pick(throughputButtons, metric);
    drawThroughput();
  }));
  const throughputControls = h('div.us-live-group', { role: 'group', 'aria-label': '吞吐量口径' }, throughputButtons);
  const throughputCard = chartCard('吞吐量', throughputControls, throughput,
    '每分钟完成的模型调用记录的 Token（输入+输出+缓存读+缓存写）；TPS 是同一数字按 60 秒折算的平均速度');

  const recordedButtons = [['tokens', 'Token'], ['requests', '请求']].map(([id, label]) => segButton(id, label, id === recMetric, () => {
    recMetric = id;
    store.set(RECORDED_KEY, recMetric);
    pick(recordedButtons, recMetric);
    drawRecorded();
  }));
  const modeButtons = [['cum', '累计'], ['min', '每分钟']].map(([id, label]) => segButton(id, label, id === recMode, () => {
    recMode = id;
    store.set(MODE_KEY, recMode);
    pick(modeButtons, recMode);
    drawRecorded();
  }));
  const recordedControls = h('div.us-live-group', { role: 'group', 'aria-label': '已记录用量' },
    recordedButtons, h('span.us-live-gap'), modeButtons);
  const recordedCard = chartCard('已记录用量', recordedControls, recorded,
    '按调用完成时间记账；「累计」从一小时前开始累加');

  const ttftCard = chartCard('首 Token 延迟', null, ttft, 'Codex 的 transcript 记录了每次调用的 time_to_first_token_ms；Claude 没有这个字段');
  const grid = h('div.us-live-grid.us-live-primary', throughputCard);
  const note = h('p.us-live-note');
  const details = h('details.us-details.us-live-details',
    h('summary', { tabindex: '0' }, '首 Token 延迟 · 已记录用量'),
    h('div.us-live-grid', ttftCard, recordedCard), note);
  const speed = h('strong.us-speed-value');
  const speedLabel = h('span.us-speed-label');
  const status = h('p.us-live-status');
  const el = h('section.us-section.us-live',
    modelControl,
    h('div.us-live-speed', speed, speedLabel), status,
    grid, details);

  function drawThroughput() {
    const data = viewHistory();
    const headline = throughputHeadline(data, metric);
    speed.textContent = headline.text;
    speed.title = headline.title;
    speedLabel.textContent = error && history ? `上次读数 · ${headline.label}` : headline.label;
    if (data && usageAvailable(data)) throughput.update(throughputChart(data, metric));
  }
  function drawRecorded() {
    const data = viewHistory();
    if (data && usageAvailable(data)) recorded.update(recordedChart(data, recMetric, recMode));
  }
  function drawTTFT() {
    const selected = viewHistory();
    const data = selected && usageAvailable(selected) ? ttftChart(selected) : null;
    ttftCard.hidden = !data;
    recordedCard.classList.toggle('wide', !data);
    if (!data) {
      note.textContent = '首 Token 延迟只统计 Codex：它的 transcript 记录了这个时间；Claude 没有这个字段，未做推算。';
      return;
    }
    ttft.update(data);
    note.textContent = `首 Token 延迟只统计 Codex：最近一小时 ${ttftSamples(selected)} 次调用记录了这个时间；Claude 没有这个字段，未做推算。`;
  }

  function update(next, err) {
    history = next;
    error = err;
    syncModels(next);
    drawThroughput();
    const selected = viewHistory();
    const scope = model === null ? '' : modelLabel(model) + ' · ';
    const empty = model !== null && !selected?.usage?.requests?.some((n) => n > 0) && !err ? '当前时间窗暂无该模型调用 · ' : '';
    status.textContent = scope + empty + liveStatusText(selected, err);
    const show = !!next && usageAvailable(next);
    grid.hidden = !show;
    details.hidden = !show;
    if (!show) {
      drawTTFT();
      return;
    }
    drawRecorded();
    drawTTFT();
  }

  const unsubscribe = subscribe(update);
  return {
    el,
    update,
    destroy() { unsubscribe(); throughput.destroy(); recorded.destroy(); ttft.destroy(); },
  };
}

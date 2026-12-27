// 「监控」 popover (D71): opened from the status bar's one machine reading,
// not a resident panel. Tabs: 「机器」 (U164) now; 「Token 速度」 joins when
// the TPS line registers it (registerMonitorTab). With one tab there is no
// tab bar.
//
// Cost (U154): the frame (KPI cards, chart cards) is built synchronously on
// open, filled from the status bar's last reading when there is one; the
// first GET answers in one round trip. The 5 s refresh lives only as long as
// the popover: closing it unsubscribes and drops every node and chart.
import { h, icon, bus, asset, ensureStylesheet } from './util.js';
import { app } from './state.js';
import { activeHostID, pageHostID, hostDirectory, sameHostID } from './host-client.js';
import { register } from './commands.js';
import { registerDialog, menuOpen } from './ui.js';
import { isImeOwned } from './ime.js';
import { FOCUSABLE, focusableElements, captureFocusTarget, restoreFocus } from './focus.js';
import { createChart } from './chart.js';
import { subscribeHostMetrics } from './hostmetrics.js';
import { hostResources } from './hostres.js';
import { kpis, charts, processDetails, localDetails, hostChoicesForPage, hostChoiceFor, levelsNote, RANGES } from './hostmon-model.js';
import { clockText } from './chart-model.js';
import { mountResources } from './hostprocs.js';
import { rttPoints } from './link.js';
import { rttStats, rttSummary } from './rtt-model.js';

// Tabs sort by `order`: 机器 0, 「Token 速度」 is expected at 20, 资源 30.
const tabs = [
  { id: 'machine', label: '机器', order: 0, mount: mountMachine },
  { id: 'resources', label: '资源', order: 30, mount: mountResources },
];

// registerMonitorTab adds a tab: mount(container, host, { close }) returns
// { destroy(), setHost?(host) }. host is the selected entry of hostChoices
// (U165: a tab shows that host's numbers, never all hosts added together).
export function registerMonitorTab(tab) {
  if (!tabs.some((t) => t.id === tab.id)) tabs.push({ order: 50, ...tab });
  tabs.sort((a, b) => a.order - b.order);
}

let panel = null;

function resourcesFor(host) {
  const hr = hostResources();
  if (!hr) return null;
  // 选中「本地 Mac」时只展示 Mac 壳的瞬时采样（localDetails），不能回落到远程
  // current 主机的磁盘/网络/负载时序，否则本地监控会张冠李戴显示远程数据。
  if (host && host.kind === 'local') return null;
  if (!Array.isArray(hr.hosts)) return host.source.kind === 'api' ? hr : null;
  const row = hr.hosts.find((x) => x?.id === host.id);
  return row?.resources || null;
}

// Before the first metrics answer, the KPI cards show what the status bar
// already knows about this host instead of dashes.
function seedFromResources(s) {
  if (!s) return null;
  return {
    host: s.host, cpus: s.load?.cpus, diskPath: s.disk?.path, unsupported: [],
    current: {
      cpu: s.cpu?.percent ?? null, iowait: s.cpu?.iowait ?? null, load: s.load,
      memUsed: s.memory?.usedBytes, memTotal: s.memory?.totalBytes, memPercent: s.memory?.usedPercent,
      diskUsed: s.disk?.usedBytes, diskTotal: s.disk?.totalBytes, diskPercent: s.disk?.usedPercent,
    },
  };
}

function mountMachine(container, initialHost) {
  const kpiEls = new Map();
  const kpiGrid = h('div.hm-kpis');
  const chartGrid = h('div.hm-charts');
  const status = h('div.hm-status', { role: 'status' });
  const details = h('div.hm-details');
  let detailsSig = ''; // R14: skip detail-row rebuild when values are unchanged
  // FT25-01: 1 / 6 / 24 hours; the longer ones are 5-minute buckets.
  let range = RANGES[0];
  const rangeBar = h('div.hm-ranges', { role: 'group', 'aria-label': '曲线范围' }, RANGES.map((r) => h('button.hm-range', {
    type: 'button', 'aria-pressed': String(r === range), dataset: { hours: String(r.hours) },
    onclick: () => {
      if (r === range) return;
      range = r;
      for (const b of rangeBar.children) b.setAttribute('aria-pressed', String(b.dataset.hours === String(r.hours)));
      subscribe();
    },
  }, r.label)));
  // FT37-03: the link's round trip, only inside the Mac shell (it measures).
  const isHidden = () => typeof document !== 'undefined' && (document.hidden || document.visibilityState === 'hidden');
  let host = initialHost;
  const rttChart = createChart();
  const rttNote = h('div.hm-rtt-note');
  const rttCard = h('section.hm-rtt', { hidden: true, dataset: { key: 'rtt' } }, h('h3', '链路往返（Mac 壳测量，近 10 分钟，毫秒）'), rttChart.el, rttNote);
  function renderRtt(e) {
    if (isHidden()) return;
    if (!host || host.kind === 'local') { rttCard.hidden = true; return; }
    if (e?.hostID && !sameHostID(e.hostID, host.id)) return;
    const pts = rttPoints(host.id);
    rttCard.hidden = !pts.length;
    if (!pts.length) return;
    const vals = pts.map((p) => p[1]);
    const st = rttStats(vals);
    rttChart.update({
      title: '链路往返', unit: 'number', x: pts.map((p) => p[0]), gap: 10_000,
      series: [{ key: 'rtt', label: '往返', color: 'var(--data-1)', area: true, values: vals }],
      refs: [{ value: st.median, label: `中位 ${st.median} ms` }],
    });
    rttNote.textContent = `${rttSummary(st)}${st.jitter ? ' · 常见原因：Wi-Fi 信号、代理软件的 TUN 模式' : ''}`;
    rttNote.classList.toggle('warn', st.jitter);
  }
  const offRtt = bus.on('rtt', renderRtt);
  const offHostRtt = bus.on('host', () => renderRtt());
  const onVisibility = () => { if (!isHidden()) renderRtt(); };
  document.addEventListener('visibilitychange', onVisibility);
  container.append(h('div.hm-statusbar', status, rangeBar), kpiGrid, chartGrid, rttCard, details);
  renderRtt();
  const chartObjs = new Map();
  const sparkObjs = new Map();
  let lastSparkHistory = null, lastSparkKey = '';
  let lastChartHistory = null, lastChartKey = '';
  let off = null;

  // `draw` is false until the first metrics answer: the frame then paints
  // with the cards and empty chart boxes only, and the curves come with the
  // data one round trip later.
  function renderKpis(metrics, history, draw) {
    const unsupportedKey = (metrics?.unsupported || []).join(',');
    const sparkKey = `${draw ? 1 : 0}|${metrics?.current?.memTotal || 0}|${metrics?.current?.diskTotal || 0}|${unsupportedKey}`;
    const updateSparks = !kpiEls.size || history !== lastSparkHistory || sparkKey !== lastSparkKey;
    if (updateSparks) {
      lastSparkHistory = history;
      lastSparkKey = sparkKey;
    }
    for (const k of kpis(metrics, history, { spark: updateSparks })) {
      let card = kpiEls.get(k.key);
      const created = !card;
      if (!card) {
        const spark = createChart({ mini: true });
        sparkObjs.set(k.key, spark);
        card = {
          root: h('div.hm-kpi', { dataset: { key: k.key } }),
          label: h('div.hm-kpi-label'), value: h('div.hm-kpi-value'), sub: h('div.hm-kpi-sub'), extra: h('div.hm-kpi-extra'), spark,
        };
        card.root.append(card.label, card.value, card.sub, card.extra, h('div.hm-spark', spark.el));
        kpiGrid.append(card.root);
        kpiEls.set(k.key, card);
      }
      card.label.textContent = k.label;
      card.value.textContent = k.value;
      card.value.dataset.level = k.level || '';
      card.sub.textContent = k.sub;
      card.extra.textContent = k.extra || '';
      card.root.title = k.title || '';
      card.root.classList.toggle('unsupported', !!k.unsupported);
      card.root.setAttribute('aria-label', `${k.label} ${k.value}，${k.sub}${k.extra ? `，${k.extra}` : ''}${k.title ? `；${k.title.replace(/\n/g, '；')}` : ''}${k.level === 'bad' ? '，过高' : k.level === 'warn' ? '，偏高' : ''}`);
      // A host change starts without metrics; discard the previous host's
      // curve immediately, including when the new request fails.
      if (updateSparks || created) {
        if (draw && k.spark) card.spark.update(k.spark);
        else card.spark.update({ x: [], unit: 'number', series: [] });
      }
    }
  }

  function renderCharts(metrics, history, draw) {
    const lv = metrics?.levels;
    const unsupportedKey = (metrics?.unsupported || []).join(',');
    const emptyAt = history.length ? '' : (metrics?.current?.at || '');
    const chartKey = `${range.hours}|${draw ? 1 : 0}|${metrics?.cpus || 0}|${metrics?.current?.memTotal || 0}|${metrics?.intervalSec || 0}|${metrics?.stepSec || 0}|${unsupportedKey}|${lv?.cpu?.warn ?? ''}|${lv?.maxLoad ?? ''}|${lv?.mem?.warn ?? ''}|${emptyAt}`;
    if (chartObjs.size && history === lastChartHistory && chartKey === lastChartKey) return;
    lastChartHistory = history;
    lastChartKey = chartKey;
    const list = charts(metrics, history, range);
    const keep = new Set(list.map((c) => c.key));
    for (const [key, c] of chartObjs) if (!keep.has(key)) { c.chart.destroy(); c.card.remove(); chartObjs.delete(key); }
    for (const data of list) {
      let c = chartObjs.get(data.key);
      if (!c) {
        const chart = createChart();
        const empty = h('div.hm-empty');
        const card = h('section.hm-chart', { dataset: { key: data.key } }, h('h3', data.title), chart.el, empty);
        chartGrid.append(card);
        c = { chart, card, empty };
        chartObjs.set(data.key, c);
      }
      if (!draw) continue;
      c.chart.update(data);
      const none = !data.x.length;
      c.empty.hidden = !none;
      c.empty.textContent = none ? `正在积累历史：每 ${metrics?.intervalSec || 60} 秒记录一点，采样后自动显示` : '';
    }
  }

  function renderDetails() {
    const hr = hostResources();
    const local = hr && Object.prototype.hasOwnProperty.call(hr, 'local') ? hr.local : undefined;
    const rows = [...processDetails(resourcesFor(host)), ...(host.kind === 'local' ? localDetails(local) : [])];
    // R14: only rebuild the detail rows when their text actually changed.
    const sig = JSON.stringify(rows.map((r) => [r.label, r.value, r.title]));
    if (sig !== detailsSig) {
      detailsSig = sig;
      details.replaceChildren(...rows.map((r) => h('span.hm-detail', { title: r.title }, h('span', r.label), h('b', r.value))));
    }
    details.hidden = !rows.length;
  }

  function render(state) {
    const metrics = state.metrics || seedFromResources(resourcesFor(host));
    const draw = !!state.metrics;
    renderKpis(metrics, state.history, draw);
    renderCharts(metrics, state.history, draw);
    renderDetails();
    const at = state.metrics?.current?.at;
    status.textContent = state.loading
        ? '读取中…'
        : state.error
          ? `读取失败：${state.error}${at ? `（显示的是 ${clockText(Date.parse(at))} 的数据）` : ''}`
          : `${range.hours === 1 ? `当前值每 ${state.metrics?.refreshSec || 5} 秒更新 · 曲线每 ${state.metrics?.intervalSec || 60} 秒一点，近 1 小时` : `每分钟更新 · 曲线每 ${range.stepSec / 60} 分钟一点（均值与最高），近 ${range.hours} 小时`}${state.metrics?.unsupported?.length ? ' · 灰色项本平台不支持' : ''}${levelsNote(state.metrics?.levels) ? ` · ${levelsNote(state.metrics.levels)}` : ''}${state.metrics?.diskProblems?.length ? ` · 读不到磁盘：${state.metrics.diskProblems.join('；')}` : ''}`;
    status.classList.toggle('err', !!state.error);
  }

  function subscribe() {
    off?.();
    // Every choice carries its own endpoint. The local Mac is read through
    // its app-owned loomd, relayed by the shell when this is a remote page.
    off = subscribeHostMetrics(host.source, render, range);
  }
  subscribe();
  const offRes = bus.on('hostres', () => renderDetails());

  return {
    setHost(next) {
      host = next;
      lastChartHistory = null; lastChartKey = '';
      lastSparkHistory = null; lastSparkKey = '';
      for (const c of chartObjs.values()) { c.chart.destroy(); c.card.remove(); }
      chartObjs.clear();
      renderRtt();
      subscribe();
    },
    destroy() {
      off?.(); off = null;
      offRes();
      offRtt();
      offHostRtt();
      document.removeEventListener('visibilitychange', onVisibility);
      rttChart.destroy();
      for (const c of chartObjs.values()) c.chart.destroy();
      for (const s of sparkObjs.values()) s.destroy();
      chartObjs.clear(); sparkObjs.clear();
    },
  };
}

export function closeMonitor(restore = true) {
  if (!panel) return;
  const p = panel;
  panel = null;
  p.dialog.remove();
  p.mounted?.destroy();
  p.offWs();
  p.root.remove();
  document.removeEventListener('keydown', p.onKey, true);
  if (restore) restoreFocus(p.prev, p.prevTarget);
}

export function monitorOpen() { return !!panel; }

export function openMonitor(tabId = 'machine') {
  if (panel) { closeMonitor(); return true; }
  ensureStylesheet('monitor', asset('/css/monitor.css'));
  const choicesForPage = () => hostChoicesForPage(hostResources(), {
    directory: hostDirectory().list(),
    pageHost: pageHostID(),
    pageHostName: app.pageHostName || '',
    activeHost: activeHostID(),
  });
  let choices = choicesForPage();
  let host = hostChoiceFor(choices, activeHostID());
  let tab = tabs.find((t) => t.id === tabId) || tabs[0];
  const body = h('div.monitor-body');
  const closeBtn = h('button.icon-btn', { type: 'button', title: '关闭 (Esc)', 'aria-label': '关闭监控', onclick: () => closeMonitor() }, icon('x'));
  // U165: the title names the machine; it follows this window's project
  // (choices[0]) and can be switched by hand.
  const hostTitle = h('span.monitor-hosttitle');
  const setHost = (next) => {
    host = next;
    hostTitle.textContent = next.label === '本窗口主机' ? '' : next.label;
    hostSel.value = next.id;
    panel?.mounted?.setHost?.(next);
  };
  const hostSel = h('select.monitor-host', {
      'aria-label': '切换主机',
      hidden: choices.length <= 1,
      onchange: (e) => setHost(choices[e.target.selectedIndex]),
    }, choices.map((c) => h('option', { value: c.id }, c.label)));
  hostSel.value = host.id;
  let choiceSignature = JSON.stringify(choices);
  const refreshChoices = () => {
    const next = choicesForPage(), signature = JSON.stringify(next);
    if (signature === choiceSignature) return;
    choiceSignature = signature; choices = next;
    hostSel.replaceChildren(...choices.map((c) => h('option', { value: c.id }, c.label)));
    hostSel.hidden = choices.length <= 1;
    const selected = choices.find((c) => sameHostID(c.id, host.id)) || hostChoiceFor(choices, activeHostID());
    if (selected.id !== host.id || JSON.stringify(selected.source) !== JSON.stringify(host.source)) setHost(selected);
    else { host = selected; hostTitle.textContent = host.label === '本窗口主机' ? '' : host.label; hostSel.value = host.id; }
  };
  hostTitle.textContent = host.label === '本窗口主机' ? '' : host.label;
  const tabBar = tabs.length > 1
    ? h('div.monitor-tabs', { role: 'tablist' }, tabs.map((t) => h('button.monitor-tab', {
      type: 'button', role: 'tab', 'aria-selected': String(t === tab),
      onclick: () => {
        if (t === tab || !panel) return;
        panel.mounted?.destroy(); body.replaceChildren();
        tab = t; panel.mounted = t.mount(body, host, { close: closeMonitor });
        for (const b of tabBar.children) b.setAttribute('aria-selected', String(b.textContent === t.label));
      },
    }, t.label)))
    : null;
  const box = h('section.monitor-panel', { role: 'dialog', 'aria-modal': 'true', 'aria-label': '监控', tabindex: '-1' },
    h('header.monitor-head', h('h2', '监控'), hostTitle, tabBar, h('span.monitor-fill'), hostSel, closeBtn),
    body);
  const dialog = registerDialog({
    close: () => closeMonitor(false),
    onShortcut: (id) => { if (id === 'closeTab' || id === 'hostMonitor' || id === 'hostResources') closeMonitor(); },
  });
  const root = h('div.monitor-backdrop', { 'data-native-overlay': true, onmousedown: (e) => { if (e.target === root && dialog.isTop() && !menuOpen()) closeMonitor(); } }, box);
  // A Mac page can show a remote workspace. Follow that workspace's host,
  // while each mounted feed remains bound to its explicit selected host.
  const offWs = bus.on('workspace', () => {
    // A browser without the native host list has one choice: the current
    // workspace's host. Rebind it explicitly when that workspace changes.
    refreshChoices();
    const next = hostChoiceFor(choices, activeHostID());
    if (panel && (host.id !== next.id || JSON.stringify(host.source) !== JSON.stringify(next.source))) setHost(next);
  });
  const offHosts = bus.on('hosts', refreshChoices);
  const offResources = bus.on('hostres', refreshChoices);
  const onKey = (e) => {
    if (!dialog.isTop() || menuOpen() || isImeOwned(e)) return;
    if (e.key === 'Escape' && !e.defaultPrevented) { e.preventDefault(); e.stopPropagation(); closeMonitor(); return; }
    if (e.key === 'Tab' && !e.defaultPrevented && !e.metaKey && !e.ctrlKey && !e.altKey) {
      const items = focusableElements(root);
      if (!items.length) { e.preventDefault(); e.stopPropagation(); box.focus(); return; }
      const i = items.indexOf(document.activeElement);
      if (e.shiftKey && i <= 0) { e.preventDefault(); e.stopPropagation(); items[items.length - 1].focus(); }
      else if (!e.shiftKey && (i < 0 || i >= items.length - 1)) { e.preventDefault(); e.stopPropagation(); items[0].focus(); }
    }
  };
  const prev = document.activeElement;
  document.addEventListener('keydown', onKey, true);
  document.getElementById('overlays').append(root);
  panel = { root, dialog, onKey, offWs: () => { offWs(); offHosts(); offResources(); }, prev, prevTarget: captureFocusTarget(prev), mounted: null };
  panel.mounted = tab.mount(body, host, { close: closeMonitor });
  // WOW-02: start on the open tab (or the tab's first control), not on ×.
  (tabBar?.querySelector('[aria-selected="true"]') || body.querySelector(FOCUSABLE) || box).focus();
  return true;
}

register('hostMonitor', {
  title: '机器监控…', run: () => openMonitor('machine'), icon: 'chart', category: '视图',
});
register('hostResources', {
  title: '资源占用（按工作区）…', run: () => openMonitor('resources'), icon: 'chart', category: '视图',
});

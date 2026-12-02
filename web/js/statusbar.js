// Status bar: workspace, the current context's branch, connection to loomd,
// code index progress (/api/index/status), and the adjacent Agent live region.
import { h, icon, bus, soon, patchChildren, stamp } from './util.js';
import { app } from './state.js';
import { activeHostID, hostDirectory, pageHostID } from './host-client.js';
import { hostViews, hostView, hostAction, readRouter, routerProblem } from './hosts.js';
import { authFailed } from './host-auth.js';
import { stateText, summarize, statusLine } from './hosts-model.js';
import { connection, connectionDetail, api } from './api.js';
import { post } from './bridge.js';
import { linkRtt, linkUnknown, linkExhausted, linkDetail, linkMismatch, linkMismatchDowngrade, linkMismatchReplace, rttValues } from './link.js';
import { rttStats, rttSummary } from './rtt-model.js';
import { broadcastSummary } from './terminals.js';
import { hostAgentCards, agentSummary } from './statusbar-agents-model.js';
import { openOverview, overviewOpen, closeOverview } from './overview.js';
import { run } from './commands.js';
import { contextLabel, contextRoots, parseKey } from './contexts.js';
import { indexWarning, indexReady } from './index-warning.js';
import { hostResources, ownLevels } from './hostres.js';
import { barReading, hostChoicesForPage, hostChoiceFor } from './hostmon-model.js';
import { openMonitor } from './monitor.js';
import { portsItem } from './ports.js';
import { deferRender } from './press.js';
import { count } from './perf.js';
import { usageIndicator } from './usagestats.js';
import { profileSwitchItem } from './profile-switch.js';
import { healthWarnings, warningMenuItems, retryWarning, retriesInFlight } from './health-warnings.js';
import { digestHintItem } from './digest.js';
import { contextMenu, toast, backgroundJobs } from './ui.js';
import { gitOpBadge } from './git-op.js';
import { manualReconnect } from './reconnect.js';
import { bgTasks, openBgTask, bgCapacity } from './bgtasks.js';
import { waitingItem, capacityText } from './bgtasks-model.js';
import { leaveItem } from './leave.js';
import { createAnnouncer } from './announce-model.js';
import { presenting, setPresenting } from './presentation.js';
import { agentTerminals } from './sidebar.js';
import { setKeepAwakeMode } from './keep-awake.js';
import { keepAwakeState, keepAwakeStatusText } from './keep-awake-model.js';

let el;
let index = [];
let watchIssue = null; // {text, title} while this context's file watcher is down
// R-01/R-02: the bar itself is not live (RTT and host numbers change every few
// seconds); this hidden region next to it speaks connection changes and an
// Agent starting to wait, failing or finishing a turn (announce-model.js).
let live;
const announce = createAnnouncer();
let summaryDirty = true, cachedCards = null, announceDirty = true;
// Per-slot cached DOM nodes and event-scoped dirty tracking keep high-frequency
// ticks (rtt, hostres, tps, index) to updating only their own slot and hitting
// patchChildren's O(N) identity fast-path without bucket collisions.
const SLOT_ORDER = [
  'presentation', 'keepAwake', 'context', 'branch', 'gitOp', 'conn', 'leave',
  'rtt', 'mismatch', 'downgrade', 'replace', 'cap', 'hostmon', 'broadcast',
  'health', 'digest', 'background', 'fill', 'profileSwitch', 'usage',
  'watchIssue', 'indexWarning', 'index', 'hosts', 'ports', 'bgtasks',
];
const EVENT_SLOTS = {
  conn: ['conn'],
  hosts: ['conn', 'hostmon', 'hosts'],
  'hosts-auth': ['hosts'],
  'hosts-catalog': ['hostmon', 'hosts'],
  host: 'all',
  leave: ['leave'],
  git: ['branch', 'gitOp'],
  workspace: ['context', 'branch', 'gitOp', 'cap', 'broadcast', 'ports', 'bgtasks'],
  context: ['context', 'branch', 'gitOp', 'broadcast', 'ports'],
  link: ['conn', 'rtt', 'mismatch', 'downgrade', 'replace'],
  rtt: ['rtt'],
  hostres: ['hostmon'],
  'terminals-changed': ['broadcast'],
  'broadcast-changed': ['broadcast'],
  usage: ['usage'],
  tps: ['usage'],
  profiles: ['profileSwitch'],
  'recent-clis': ['profileSwitch'],
  settings: 'all',
  'health-warnings': ['health'],
  'digest-hint': ['digest'],
  background: ['background'],
  presentation: ['presentation'],
  'keep-awake': ['keepAwake'],
  bgtasks: ['cap', 'bgtasks'],
};
const slotCache = new Map(); // slotKey -> { sig, node }
const dirtySlots = new Set();
let dirtyAll = true;
let fillNode = null, rttBtn = null, hostmonBtn = null, capBtn = null;
const setAttrIfDiff = (node, name, value) => {
  if (node.getAttribute(name) !== value) node.setAttribute(name, value);
};
export function initStatusbar(node) {
  el = node;
  el.setAttribute('aria-label', '状态栏');
  live = h('div.sr-only', { id: 'sb-live', role: 'status', 'aria-live': 'polite' });
  el.after(live);
  slotCache.clear();
  dirtySlots.clear();
  dirtyAll = true;
  summaryDirty = true;
  cachedCards = null;
  announceDirty = true;
  fillNode = stamp(h('span.sb-fill'), 'sb:fill');
  rttBtn = null;
  hostmonBtn = null;
  capBtn = null;
  // Batch visual bar updates separately from Agent live-region announcements so
  // 200 ms `agents` and 1 s `agent-terminals` ticks never rebuild visual items.
  const renderSoon = soon(() => renderVisual());
  const announceSoon = soon(() => flushAnnounce());
  const summaryEvents = new Set(['agents', 'agent-terminals', 'terminals-changed', 'host', 'settings']);
  const announceEvents = new Set(['conn', 'link', 'agents', 'agent-terminals', 'terminals-changed', 'host', 'hosts']);
  for (const ev of ['conn', 'hosts', 'hosts-auth', 'hosts-catalog', 'host', 'leave', 'agents', 'git', 'workspace', 'context', 'link', 'rtt', 'hostres', 'terminals-changed', 'agent-terminals', 'broadcast-changed', 'usage', 'tps', 'profiles', 'recent-clis', 'settings', 'health-warnings', 'digest-hint', 'background', 'presentation', 'keep-awake', 'bgtasks']) {
    bus.on(ev, () => {
      if (summaryEvents.has(ev)) summaryDirty = true;
      if (announceEvents.has(ev)) { announceDirty = true; announceSoon(); }
      const target = EVENT_SLOTS[ev];
      if (!target) return;
      if (target === 'all') dirtyAll = true;
      else for (const slot of target) dirtySlots.add(slot);
      renderSoon();
    });
  }
  bus.on('index', (list) => {
    index = list || [];
    dirtySlots.add('indexWarning');
    dirtySlots.add('index');
    renderSoon();
  });
  bus.on('watch-issue', (v) => {
    watchIssue = v;
    dirtySlots.add('watchIssue');
    renderSoon();
  });
  render();
}
// FT134-02: dialogs sent on with 「后台继续」 and not finished yet. Only while
// there are some; clicking lists them with how long each has been waiting.
function backgroundItem() {
  const jobs = backgroundJobs();
  if (!jobs.length) return null;
  const text = jobs.length === 1 ? `后台 1 项：${jobs[0].title}…` : `后台 ${jobs.length} 项…`;
  const waited = (j) => { const s = Math.round((Date.now() - j.since) / 1000); return s < 60 ? `${s} 秒` : `${Math.floor(s / 60)} 分钟`; };
  return h('button.sb-item', { type: 'button', dataset: { key: 'background' }, title: '还在后台进行，完成或失败时会提示你', 'aria-label': text,
    onclick: (e) => { const r = e.currentTarget.getBoundingClientRect(); contextMenu(r.left, r.bottom + 4, backgroundJobs().map((j) => ({ header: `${j.title} · 已等 ${waited(j)}` })), { label: '后台进行中' }); } }, text);
}
function branchOf(ctx) {
  const ws = app.ws;
  const roots = contextRoots(ws, ctx);
  const bs = [...new Set(roots.map((p) => app.git.get(p)?.branch || ws.roots.find((r) => r.path === p)?.git?.branch).filter(Boolean))];
  const dirty = roots.some((p) => app.git.get(p)?.dirty);
  return { branch: bs.length === 1 ? bs[0] : bs.length > 1 ? `${bs.length} 个分支` : '', dirty };
}
// The focused host is a remote machine that is not up: the status bar says so
// and offers the one action that helps, instead of the generic loomd link text.
function hostConnectionItem(view) {
  const text = `${view.name} · ${stateText(view)}`;
  const title = view.message || text;
  if (view.action) {
    return h('button.sb-item.' + (view.state === 'offline' ? 'unknown' : 'stopped'), {
      type: 'button', dataset: { key: 'reconnect' }, title, 'aria-label': `${text}，${view.action.label}`,
      onclick: () => hostAction(view.action.op, view.id),
    }, h('span.conn-dot'), `${text} · ${view.action.label}`);
  }
  return h('span.sb-item.unknown', { title }, h('span.conn-dot'), text);
}

// Every remote host in one place: how many are up, and a menu with each one's
// state and what to do about it. Hidden while there is no remote host.
function hostsItem() {
  const sum = summarize(hostViews());
  if (!sum) return null;
  const problem = routerProblem();
  return h('button.sb-item.hosts-item.' + sum.tone, {
    type: 'button', dataset: { key: 'hosts' }, title: problem ? `远程连接状态；${problem}（沿用上次的宿主列表）` : '远程连接状态', 'aria-label': `远程连接状态：${sum.label}`, 'aria-haspopup': 'menu',
    onclick: (e) => { const b = e.currentTarget.getBoundingClientRect(); openHostsMenu(b.left, b.top - 8, e.currentTarget); },
  }, h('span.conn-dot'), sum.label);
}
export function openHostsMenu(x, y, anchor = null) {
  const items = [{ header: '远程' }];
  const problem = routerProblem();
  // A failed host-directory read is a fact about this page, not about one host:
  // say it here (the button title alone needs a hover) and offer the retry (N7).
  if (problem) items.push({ label: `宿主目录读取失败：${problem}`, sub: '点此重试', title: problem, onClick: () => { void readRouter(); } });
  for (const v of hostViews()) {
    const mine = v.id === activeHostID();
    const denied = authFailed(v.id);
    items.push({
      label: denied ? `${v.name} · 这台远程拒绝了 Argo 的凭据，请重新配对` : statusLine(v),
      sub: denied ? '重新配对' : v.action ? v.action.label : v.online ? (mine ? '当前' : '') : '', title: v.message || undefined,
      onClick: () => {
        if (denied) hostAction('pair', v.id);
        else if (v.action) hostAction(v.action.op, v.id);
        else if (v.online) bus.emit('focus-host', { hostID: v.id, wsID: null });
      },
    });
  }
  items.push('-', { label: '管理远程…', icon: 'settings', onClick: () => bus.emit('open-settings', 'hosts') });
  // The menu opens above the bar: place its bottom edge at the anchor.
  const el = contextMenu(x, 0, items, { label: '远程', anchor });
  const r = el.getBoundingClientRect();
  el.style.top = Math.max(4, y - r.height) + 'px';
}

// R-08: an item whose detail was only a tooltip is a button; it opens the
// detail as menu text, so keyboard and screen-reader users can read it too.
function detailItem(key, cls, text, detail) {
  if (!detail) return h('span.sb-item' + cls, text);
  return h('button.sb-item' + cls, { type: 'button', dataset: { key }, title: detail, 'aria-label': `${text}：${detail}`,
    onclick: (e) => { const r = e.currentTarget.getBoundingClientRect(); contextMenu(r.left, r.bottom + 4, detail.split('\n').filter(Boolean).map((line) => ({ header: line })), { label: text }); } }, text);
}
function updateSlot(key, sig, build) {
  const prev = slotCache.get(key);
  if (prev && prev.sig === sig) return prev.node;
  const node = build();
  if (node) stamp(node, 'sb:' + key);
  slotCache.set(key, { sig, node: node || null });
  return node || null;
}

function renderSlot(key, shared) {
  switch (key) {
    case 'presentation': {
      const on = !!presenting();
      return updateSlot(key, on ? '1' : '', () => on ? h('button.sb-item.presenting', {
        type: 'button', dataset: { key: 'presentation' },
        title: '演示中；电脑操作只在后台执行。点击结束演示', 'aria-label': '演示中，点击结束演示',
        onclick: () => setPresenting(false),
      }, icon('eye'), '演示中') : null);
    }
    case 'keepAwake': {
      const ks = keepAwakeState();
      const on = !!ks?.active;
      const title = on ? `${keepAwakeStatusText(ks)}；点击关闭防休眠` : '';
      return updateSlot(key, title, () => on ? h('button.sb-item', {
        type: 'button', dataset: { key: 'keepAwake' },
        title, 'aria-label': '保持唤醒中，点击关闭防休眠',
        onclick: () => setKeepAwakeMode('off'),
      }, icon('clock'), '保持唤醒中') : null);
    }
    case 'context': {
      const ws = app.ws, ctx = app.ui.ctx;
      const ctxInfo = ws && ctx ? contextLabel(ws, ctx) : null;
      const isTask = !!(ws && ctx && parseKey(ctx)?.type === 'task');
      const sig = ws ? `1\0${ws.name}\0${ctxInfo ? ctxInfo.name : ''}\0${isTask ? 1 : 0}` : '0';
      return updateSlot(key, sig, () => (ws
        ? h('button.sb-item.ctx', { type: 'button', dataset: { key: 'context' }, title: `切换上下文\n${ws.name}${ctxInfo ? ' / ' + ctxInfo.name : ''}`, onclick: () => run('switchContext') }, ws.name,
          ctxInfo ? h('span', { style: { color: 'var(--foreground)' } }, '/ ' + ctxInfo.name + (isTask ? '（任务）' : '')) : null)
        : h('span.sb-item', '没有工作区')));
    }
    case 'branch': {
      const ctx = app.ui.ctx;
      const b = ctx ? branchOf(ctx) : null;
      const sig = b?.branch ? `${b.branch}\0${b.dirty ? 1 : 0}` : '';
      return updateSlot(key, sig, () => (b?.branch
        ? h('span.sb-item.branch', { title: `分支 ${b.branch}${b.dirty ? '（有未提交改动）' : ''}` }, icon('branch'), b.branch + (b.dirty ? ' *' : ''))
        : null));
    }
    case 'gitOp': {
      const ws = app.ws, ctx = app.ui.ctx;
      const node = ctx ? gitOpBadge(contextRoots(ws, ctx), { cls: 'sb-item' }) : null;
      if (node) stamp(node, 'sb:' + key);
      slotCache.set(key, { sig: null, node: node || null });
      return node || null;
    }
    case 'conn': {
      const conn = shared.conn ?? (shared.conn = connection());
      const detail = shared.detail ?? (shared.detail = connectionDetail());
      const native = shared.native ?? (shared.native = linkDetail());
      const focusedView = hostView(activeHostID());
      const hostIsDown = !!focusedView && focusedView.kind === 'remote' && !focusedView.online;
      const exhausted = linkExhausted(), unknown = linkUnknown();
      const sig = hostIsDown
        ? `down\0${focusedView.id}\0${focusedView.name}\0${focusedView.state}\0${focusedView.message || ''}\0${focusedView.action?.op || ''}\0${focusedView.action?.label || ''}`
        : exhausted
          ? `exh\0${native.attempt || 3}\0${native.max || 3}\0${native.message || ''}`
          : unknown
            ? `unk\0${native.attempt || 0}\0${native.max || 3}\0${native.message || ''}`
            : `conn\0${conn}\0${detail.state}\0${detail.failures || 0}\0${detail.max || 3}\0${detail.delay ? Math.ceil(detail.delay / 1000) : 0}\0${detail.message || ''}`;
      return updateSlot(key, sig, () => (hostIsDown
        ? hostConnectionItem(focusedView)
        : exhausted
          ? h('button.sb-item.stopped', { type: 'button', dataset: { key: 'reconnect' }, title: native.message || '自动重连已停止，远程上的终端和 Agent 不受影响', onclick: manualReconnect }, h('span.conn-dot'), `自动重连已停止（${native.attempt || 3}/${native.max || 3}） · 重连`)
          : unknown
            ? h('span.sb-item.' + (native.attempt ? 'retry' : 'unknown'), { title: native.message || '与远程断开，自动重连中；终端和 Agent 不受影响' }, h('span.conn-dot'), native.attempt ? `重新连接中（${native.attempt}/${native.max || 3}）` : '状态未知')
            : detail.state === 'stopped'
              ? h('button.sb-item.stopped', { type: 'button', dataset: { key: 'reconnect' }, title: detail.message || '自动重连已停止，远程上的终端和 Agent 不受影响', onclick: manualReconnect }, h('span.conn-dot'), `自动重连已停止（${detail.failures || 3}/${detail.max || 3}） · 重连`)
              : detail.state === 'waiting'
                ? h('span.sb-item.unknown', { title: detail.message || '等待远程连接恢复' }, h('span.conn-dot'), '等待远程恢复')
                : conn === 'retry' || conn === 'down'
                  // U049: three automatic attempts, then the stopped button above.
                  ? h('button.sb-item.retry', {
                    type: 'button', dataset: { key: 'reconnect' }, title: detail.message || '与 Argo 的连接已断开，正在自动重连；点击立即重试',
                    onclick: manualReconnect,
                  }, h('span.conn-dot'), detail.delay ? `已断开 · ${Math.ceil(detail.delay / 1000)} 秒后重连` : '已断开 · 正在重连')
                  : conn === 'ok'
                    // FT23-01: the connection item's menu holds 「我先走了…」.
                    ? h('button.sb-item.ok', { type: 'button', dataset: { key: 'conn' }, title: '与 Argo 的连接', 'aria-haspopup': 'menu',
                      onclick: (e) => { const r = e.currentTarget.getBoundingClientRect(); contextMenu(r.left, r.top - 4, [{ label: '我先走了…', icon: 'clock', onClick: () => run('leaveNow') }], { label: '连接' }); } },
                    h('span.conn-dot'), '已连接')
                    // BG102-01: before loomd first answered this page, 正在连接….
                    : h('span.sb-item.' + conn, { title: '与 Argo 的连接' }, h('span.conn-dot'), conn === 'connecting' ? '正在连接…' : '状态未知')));
    }
    case 'leave': {
      const node = leaveItem();
      if (node) stamp(node, 'sb:' + key);
      slotCache.set(key, { sig: null, node: node || null });
      return node || null;
    }
    case 'rtt': {
      const rtt = linkRtt();
      if (rtt === null) {
        slotCache.set(key, { sig: '', node: null });
        return null;
      }
      const st = rttStats(rttValues());
      const cls = 'sb-item rtt' + (st?.jitter ? ' warn' : '');
      const text = `${rtt} ms${st?.jitter ? ' 抖' : ''}`;
      const title = `与远程的往返时间（Mac 壳测量）${st ? `\n${rttSummary(st)}` : ''}${st?.jitter ? '\n常见原因：Wi-Fi 信号、代理软件的 TUN 模式' : ''}\n点击打开监控`;
      const aria = `往返时间 ${rtt} 毫秒${st ? `，${rttSummary(st)}` : ''}`;
      if (!rttBtn) {
        rttBtn = stamp(h('button.sb-item.rtt', {
          type: 'button', dataset: { key: 'rtt' }, title, 'aria-label': aria,
          onclick: () => openMonitor('machine'),
        }, text), 'sb:rtt');
      }
      if (rttBtn.className !== cls) rttBtn.className = cls;
      if (rttBtn.title !== title) rttBtn.title = title;
      setAttrIfDiff(rttBtn, 'aria-label', aria);
      if (rttBtn.textContent !== text) rttBtn.textContent = text;
      slotCache.set(key, { sig: `${cls}\0${text}\0${title}`, node: rttBtn });
      return rttBtn;
    }
    case 'mismatch': {
      const mm = linkMismatch();
      const sig = mm ? `${mm.short}\0${mm.title}` : '';
      return updateSlot(key, sig, () => (mm
        ? h('span.sb-item.warn', { title: mm.title, 'aria-label': mm.title }, mm.short)
        : null));
    }
    case 'downgrade': {
      const on = !!linkMismatchDowngrade();
      return updateSlot(key, on ? '1' : '', () => (on ? h('button.sb-item', {
        type: 'button', dataset: { key: 'downgrade' },
        title: '重新打开降级确认（会先重新连接远程）',
        onclick: () => post({ type: 'allowDowngrade', hostID: activeHostID() }),
      }, '降级…') : null));
    }
    case 'replace': {
      const on = !!linkMismatchReplace();
      return updateSlot(key, on ? '1' : '', () => (on ? h('button.sb-item', {
        type: 'button', dataset: { key: 'replace' },
        title: '重新打开替换确认（会先重新连接远程）',
        onclick: () => post({ type: 'allowDowngrade' }),
      }, '替换…') : null));
    }
    case 'cap': {
      const cap = capacityText(bgCapacity());
      if (!cap) {
        slotCache.set(key, { sig: '', node: null });
        return null;
      }
      const title = '后台任务名额（全机）：' + cap;
      if (!capBtn) {
        capBtn = stamp(h('button.sb-item.sb-cap', { type: 'button', title, onclick: openAgentsOverview }, cap), 'sb:cap');
      }
      if (capBtn.title !== title) capBtn.title = title;
      if (capBtn.textContent !== cap) capBtn.textContent = cap;
      slotCache.set(key, { sig: cap, node: capBtn });
      return capBtn;
    }
    case 'hostmon': {
      // D71: the machine reading follows the host whose workspace the page shows,
      // chosen exactly as the 「监控」 popover chooses it (U133 separates that host
      // from the one serving the page; a Mac window shows both).
      const hr = hostResources();
      const machine = barReading(hr, ownLevels(), hostChoiceFor(hostChoicesForPage(hr, {
        directory: hostDirectory().list(),
        pageHost: pageHostID(),
        pageHostName: app.pageHostName || '',
        activeHost: activeHostID(),
      }), activeHostID()));
      const cls = 'sb-item hostmon' + (machine.level ? ' ' + machine.level : '');
      const aria = `${machine.text}${machine.level === 'bad' ? '，过高' : machine.level === 'warn' ? '，偏高' : ''}。${machine.title}`;
      if (!hostmonBtn) {
        hostmonBtn = stamp(h('button.sb-item.hostmon', {
          type: 'button', dataset: { key: 'hostmon' }, title: machine.title, 'aria-label': aria,
          onclick: () => openMonitor('machine'),
        }, machine.text), 'sb:hostmon');
      }
      if (hostmonBtn.className !== cls) hostmonBtn.className = cls;
      if (hostmonBtn.title !== machine.title) hostmonBtn.title = machine.title;
      setAttrIfDiff(hostmonBtn, 'aria-label', aria);
      if (hostmonBtn.textContent !== machine.text) hostmonBtn.textContent = machine.text;
      slotCache.set(key, { sig: `${cls}\0${machine.text}\0${machine.title}`, node: hostmonBtn });
      return hostmonBtn;
    }
    case 'broadcast': {
      const bcast = broadcastSummary();
      const sig = bcast ? `${bcast.count}/${bcast.total}\0${bcast.note || ''}` : '';
      return updateSlot(key, sig, () => (bcast ? h('button.sb-item.bcast', {
        type: 'button', dataset: { key: 'broadcast' },
        title: `广播输入已开启：键盘输入和粘贴会发送到本标签参与广播的终端（${bcast.count}/${bcast.total}）；点击停止`,
        'aria-label': `广播 ${bcast.count}/${bcast.total} 个终端${bcast.note ? '，' + bcast.note : ''}，点击停止`,
        onclick: () => run('stopBroadcast'),
      }, icon('send'), `广播 ${bcast.count}/${bcast.total} 个终端`,
        bcast.note ? h('span.sb-bcast-note', ' · ' + bcast.note) : null) : null));
    }
    case 'health': {
      const health = healthWarnings();
      const sig = health.length ? health.map((w) => w.message).join('\0') : '';
      return updateSlot(key, sig, () => (health.length ? h('button.sb-item.warn', {
        type: 'button', dataset: { key: 'health-warnings' },
        title: health.map((w) => w.message).join('\n'),
        'aria-label': `健康警告 ${health.length} 条：${health.map((w) => w.message).join('；')}`,
        'aria-haspopup': 'menu', onclick: openHealthMenu,
      }, `⚠ ${health.length}`) : null));
    }
    case 'digest': {
      const node = digestHintItem();
      if (node) stamp(node, 'sb:' + key);
      slotCache.set(key, { sig: null, node: node || null });
      return node || null;
    }
    case 'background': {
      const jobs = backgroundJobs();
      const sig = jobs.length ? `${jobs.length}\0${jobs[0]?.title || ''}` : '';
      return updateSlot(key, sig, () => backgroundItem());
    }
    case 'fill': {
      if (!fillNode) fillNode = stamp(h('span.sb-fill'), 'sb:fill');
      slotCache.set(key, { sig: '1', node: fillNode });
      return fillNode;
    }
    case 'profileSwitch': {
      const node = profileSwitchItem();
      if (node) stamp(node, 'sb:' + key);
      slotCache.set(key, { sig: null, node: node || null });
      return node || null;
    }
    case 'usage': {
      const node = usageIndicator();
      if (node) stamp(node, 'sb:' + key);
      slotCache.set(key, { sig: null, node: node || null });
      return node || null;
    }
    case 'watchIssue': {
      const sig = watchIssue ? `${watchIssue.text}\0${watchIssue.title || ''}` : '';
      return updateSlot(key, sig, () => (watchIssue ? detailItem('watch-issue', '.warn', watchIssue.text, watchIssue.title) : null));
    }
    case 'indexWarning': {
      const warning = indexWarning(index);
      const sig = warning ? `${warning.text}\0${warning.title}` : '';
      return updateSlot(key, sig, () => (warning
        ? h('span.sb-item', { title: warning.title, 'aria-label': warning.text + '。' + warning.title }, warning.text)
        : null));
    }
    case 'index': {
      const idx = index.filter((x) => x.state === 'indexing');
      if (idx.length) {
        const total = idx.reduce((n, x) => n + (x.total || 0), 0);
        const done = idx.reduce((n, x) => n + (x.done || 0), 0);
        const pct = total ? Math.round((done / total) * 100) : 0;
        const title = idx.map((x) => `${x.root}：${x.done}/${x.total}`).join('\n');
        const sig = `idx\0${pct}\0${total ? 1 : 0}\0${title}`;
        return updateSlot(key, sig, () => h('span.sb-item', { title }, '索引中',
          h('span.progress', h('i', { style: { width: `${pct}%` } })), total ? `${pct}%` : ''));
      }
      const err = index.find((x) => x.state === 'error');
      if (err) {
        const sig = `err\0${err.error || ''}`;
        return updateSlot(key, sig, () => detailItem('index-error', '', '索引出错', err.error || ''));
      }
      if (index.length) {
        const r = indexReady(index);
        const sig = `ready\0${r.text}\0${r.title}`;
        return updateSlot(key, sig, () => h('span.sb-item', { title: r.title }, r.text));
      }
      return updateSlot(key, '', () => null);
    }
    case 'hosts': {
      const sum = summarize(hostViews());
      const problem = routerProblem();
      const sig = sum ? `${sum.tone}\0${sum.label}\0${problem || ''}` : '';
      return updateSlot(key, sig, () => hostsItem());
    }
    case 'ports': {
      const node = portsItem();
      if (node) stamp(node, 'sb:' + key);
      slotCache.set(key, { sig: null, node: node || null });
      return node || null;
    }
    case 'bgtasks': {
      const w = waitingItem(bgTasks(app.wsId));
      const sig = w?.text ? `${w.text}\0${w.title || ''}\0${w.first?.id || ''}` : '';
      return updateSlot(key, sig, () => (w?.text ? h('button.sb-item', {
        type: 'button', dataset: { key: 'bgtasks-waiting' }, title: w.title, 'aria-label': w.text,
        onclick: () => openBgTask(w.first),
      }, h('span.wait', w.text)) : null));
    }
    default: return null;
  }
}

function renderVisual() {
  if (!el) return;
  // Connection/telemetry events keep pressed buttons alive until click settles.
  if (deferRender(renderVisual)) return;
  count('render.statusbar');
  const full = dirtyAll;
  dirtyAll = false;
  const active = document.activeElement;
  const focusKey = active && el.contains(active) ? active.closest('[data-key]')?.dataset.key || null : null;
  const shared = {};
  const items = [];
  for (let i = 0; i < SLOT_ORDER.length; i++) {
    const key = SLOT_ORDER[i];
    const node = (full || dirtySlots.has(key) || !slotCache.has(key))
      ? renderSlot(key, shared)
      : slotCache.get(key).node;
    if (node) items.push(node);
  }
  dirtySlots.clear();
  patchChildren(el, items);
  if (focusKey && (!active.isConnected || document.activeElement !== active)) {
    el.querySelector(`[data-key="${CSS.escape(focusKey)}"]`)?.focus({ preventScroll: true });
  }
}

function flushAnnounce() {
  if (!el || !live || !announceDirty) return;
  announceDirty = false;
  const conn = connection();
  const detail = connectionDetail();
  const native = linkDetail();
  const sum = currentAgentCards();
  speak(announce({ conn: connPhase(conn, detail, native), agents: [
    ...sum.cards.map((a) => ({ key: activeHostID() + '/run:' + a.run, name: a.title || a.label || a.profile, state: a.state, text: a.reply, ask: a.state === 'waiting' ? a.ask?.text : '', approve: a.ask?.kind === 'permission' })),
    ...sum.manual.map((a) => ({ key: activeHostID() + '/term:' + a.terminal, name: a.title || a.name || a.engine, state: a.state })),
  ] }, Date.now()));
}

export function render() {
  if (!el) return;
  dirtyAll = true;
  renderVisual();
  flushAnnounce();
}
// Read at click time: patchChildren keeps an equal-looking node, and with it
// an older render's handler.
// The capacity item toggles the overview and focuses the Agent needing attention most.
const currentAgentCards = () => {
  if (summaryDirty || !cachedCards) {
    cachedCards = hostAgentCards(app.agentsByWs, agentTerminals());
    summaryDirty = false;
  }
  return cachedCards;
};
const openAgentsOverview = () => {
  if (overviewOpen()) return closeOverview();
  const { cards, manual } = currentAgentCards();
  return openOverview({ focus: agentSummary(cards, manual).top, allProjects: true });
};
function openHealthMenu(e) {
  const anchor = e.currentTarget;
  const r = anchor.getBoundingClientRect();
  contextMenu(r.left, r.bottom + 4, warningMenuItems(healthWarnings(), {
    busy: retriesInFlight(),
    retry: (w) => retryWarning(w, { request: api.healthRetry, report: (msg) => toast(msg, 'err') }),
    settings: (cat) => { void import('./settings.js').then((m) => m.openSettings(cat)); },
  }), { label: '健康警告', wide: true, anchor });
}
// The same branches as the connection item above, reduced to CONN_TEXT keys.
function connPhase(conn, detail, native) {
  if (linkExhausted()) return 'stopped';
  if (linkUnknown()) return native.attempt ? 'down' : '';
  if (detail.state === 'stopped') return 'stopped';
  if (detail.state === 'waiting') return 'waiting';
  // A manual retry or a host recovery resets the count: 'retry' with no
  // failure yet is that new attempt, not a new disconnect.
  if (conn === 'retry') return detail.failures ? 'down' : '';
  if (conn === 'down') return 'down';
  // 'connecting' (loomd has not answered this page yet) is silent (BG102-01).
  return conn === 'ok' ? 'ok' : '';
}
// A new text node is an addition, so a sentence equal to the previous one is
// still spoken once its repeat window has passed.
// One sentence in the status bar's live region (FT58-03: 「已切换到 …」).
export const sayStatus = (line) => { if (live && line) speak([line]); };
function speak(lines) {
  if (lines.length) live.replaceChildren(document.createTextNode(lines.join('；')));
}

// Status bar: workspace, the current context's branch, connection to loomd,
// code index progress (/api/index/status), and the adjacent Agent live region.
import { h, icon, bus, soon, patchChildren, inert } from './util.js';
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
import { hostAgentSummary } from './statusbar-agents-model.js';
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
let summaryDirty = true, cachedSummary = null, announceDirty = true;
export function initStatusbar(node) {
  el = node;
  el.setAttribute('aria-label', '状态栏');
  live = h('div.sr-only', { id: 'sb-live', role: 'status', 'aria-live': 'polite' });
  el.after(live);
  // Every change event rebuilds the whole bar; a burst of them does it once.
  const renderSoon = soon(() => render());
  const summaryEvents = new Set(['agents', 'agent-terminals', 'terminals-changed', 'host', 'settings', 'workspace']);
  const announceEvents = new Set(['conn', 'link', 'agents', 'agent-terminals', 'terminals-changed', 'host', 'hosts']);
  for (const ev of ['conn', 'hosts', 'hosts-auth', 'hosts-catalog', 'host', 'leave', 'agents', 'git', 'workspace', 'context', 'link', 'rtt', 'hostres', 'terminals-changed', 'agent-terminals', 'broadcast-changed', 'usage', 'tps', 'profiles', 'recent-clis', 'settings', 'health-warnings', 'digest-hint', 'background', 'presentation', 'keep-awake', 'bgtasks']) {
    bus.on(ev, () => {
      if (summaryEvents.has(ev)) summaryDirty = true;
      if (announceEvents.has(ev)) announceDirty = true;
      renderSoon();
    });
  }
  bus.on('index', (list) => { index = list || []; renderSoon(); });
  bus.on('watch-issue', (v) => { watchIssue = v; renderSoon(); });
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
export function render() {
  if (!el) return;
  // Agents/connection events rebuild the whole bar, including its buttons.
  if (deferRender(render)) return;
  count('render.statusbar');
  const ws = app.ws;
  const ctx = app.ui.ctx;
  const conn = connection();
  const detail = connectionDetail();
  const native = linkDetail();
  const focusedView = hostView(activeHostID());
  const hostIsDown = !!focusedView && focusedView.kind === 'remote' && !focusedView.online;
  const sum = currentAgentSummary();
  const cap = capacityText(bgCapacity());
  const b = ctx ? branchOf(ctx) : null;
  const idx = index.filter((x) => x.state === 'indexing');
  const total = idx.reduce((n, x) => n + (x.total || 0), 0), done = idx.reduce((n, x) => n + (x.done || 0), 0);
  const err = index.find((x) => x.state === 'error');
  const warning = indexWarning(index);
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
  const bcast = broadcastSummary();
  const health = healthWarnings();
  // Live events rebuild the whole bar. Keep the keyboard on the same item by
  // its data-key instead of on the node that is about to be replaced.
  const active = document.activeElement;
  const focusKey = active && el.contains(active) ? active.closest('[data-key]')?.dataset.key || null : null;
  const items = [
    // FT124-02: visible the whole time it is on; one click ends it.
    presenting() ? h('button.sb-item.presenting', { type: 'button', dataset: { key: 'presentation' },
      title: '演示中；电脑操作只在后台执行。点击结束演示', 'aria-label': '演示中，点击结束演示',
      onclick: () => setPresenting(false) }, icon('eye'), '演示中') : null,
    keepAwakeState()?.active ? h('button.sb-item', { type: 'button', dataset: { key: 'keepAwake' },
      title: `${keepAwakeStatusText(keepAwakeState())}；点击关闭防休眠`, 'aria-label': '保持唤醒中，点击关闭防休眠',
      onclick: () => setKeepAwakeMode('off') }, icon('clock'), '保持唤醒中') : null,
    // Long workspace/context or branch names give way with an ellipsis;
    // the tooltip keeps the full name.
    ws ? h('button.sb-item.ctx', { type: 'button', dataset: { key: 'context' }, title: `切换上下文\n${ws.name}${ctx ? ' / ' + contextLabel(ws, ctx).name : ''}`, onclick: () => run('switchContext') }, ws.name,
      ctx ? h('span', { style: { color: 'var(--foreground)' } }, '/ ' + contextLabel(ws, ctx).name + (parseKey(ctx)?.type === 'task' ? '（任务）' : '')) : null) : h('span.sb-item', '没有工作区'),
    b?.branch ? h('span.sb-item.branch', { title: `分支 ${b.branch}${b.dirty ? '（有未提交改动）' : ''}` }, icon('branch'), b.branch + (b.dirty ? ' *' : '')) : null,
    ctx ? gitOpBadge(contextRoots(ws, ctx), { cls: 'sb-item' }) : null,
    // v1.10: the Mac shell's view of the link wins. The manual action is a
    // single button; rapid clicks are throttled by the sockets/native tunnel.
    hostIsDown
      ? hostConnectionItem(focusedView)
      : linkExhausted()
      ? h('button.sb-item.stopped', { type: 'button', dataset: { key: 'reconnect' }, title: native.message || '自动重连已停止，远程上的终端和 Agent 不受影响', onclick: manualReconnect }, h('span.conn-dot'), `自动重连已停止（${native.attempt || 3}/${native.max || 3}） · 重连`)
      : linkUnknown()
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
                : h('span.sb-item.' + conn, { title: '与 Argo 的连接' }, h('span.conn-dot'), conn === 'connecting' ? '正在连接…' : '状态未知'),
    leaveItem(),
    // FT37-03: the hover says how the last 10 minutes looked; a jittery link
    // gets 「抖」 in --status-warn. Click: the monitor's link chart.
    linkRtt() !== null ? (() => {
      const st = rttStats(rttValues());
      const title = `与远程的往返时间（Mac 壳测量）${st ? `\n${rttSummary(st)}` : ''}${st?.jitter ? '\n常见原因：Wi-Fi 信号、代理软件的 TUN 模式' : ''}\n点击打开监控`;
      return h('button.sb-item.rtt' + (st?.jitter ? '.warn' : ''), {
        type: 'button', dataset: { key: 'rtt' }, title,
        'aria-label': `往返时间 ${linkRtt()} 毫秒${st ? `，${rttSummary(st)}` : ''}`,
        onclick: () => openMonitor('machine'),
      }, `${linkRtt()} ms${st?.jitter ? ' 抖' : ''}`);
    })() : null,
    // S-3/K-10: the bar holds the short direction; the full sentence and the
    // action live in the tooltip. K-3 adds one compact 「降级…」 entry when the
    // Mac is the side that is behind and the user may have declined before.
    linkMismatch() ? h('span.sb-item.warn', {
      title: linkMismatch().title, 'aria-label': linkMismatch().title,
    }, linkMismatch().short) : null,
    linkMismatchDowngrade() ? h('button.sb-item', {
      type: 'button', dataset: { key: 'downgrade' },
      title: '重新打开降级确认（会先重新连接远程）',
      onclick: () => post({ type: 'allowDowngrade', hostID: activeHostID() }),
    }, '降级…') : null,
    // IN-05: the same build from another commit is not pushed on its own; the
    // shell's allowDowngrade handler asks this replacement question too.
    linkMismatchReplace() ? h('button.sb-item', {
      type: 'button', dataset: { key: 'replace' },
      title: '重新打开替换确认（会先重新连接远程）',
      onclick: () => post({ type: 'allowDowngrade' }),
    }, '替换…') : null,
    cap ? h('button.sb-item.sb-cap', { type: 'button', title: '后台任务名额（全机）：' + cap, onclick: openAgentsOverview }, cap) : null,
    // D71: one machine reading (CPU%, or memory/disk when they are worse);
    // everything else is in the 「监控」 popover it opens.
    h('button.sb-item.hostmon' + (machine.level ? '.' + machine.level : ''), {
      type: 'button', dataset: { key: 'hostmon' }, title: machine.title,
      'aria-label': `${machine.text}${machine.level === 'bad' ? '，过高' : machine.level === 'warn' ? '，偏高' : ''}。${machine.title}`,
      onclick: () => openMonitor('machine'),
    }, machine.text),
    // Kept left of the fill so a narrow (900 px) window never clips the only
    // indicator that typed input is going to several terminals.
    // FT160-01: members of the tab's plain shells; FT160-02: a short note after a broadcast Enter.
    bcast ? h('button.sb-item.bcast', { type: 'button', dataset: { key: 'broadcast' }, title: `广播输入已开启：键盘输入和粘贴会发送到本标签参与广播的终端（${bcast.count}/${bcast.total}）；点击停止`,
      'aria-label': `广播 ${bcast.count}/${bcast.total} 个终端${bcast.note ? '，' + bcast.note : ''}，点击停止`, onclick: () => run('stopBroadcast') }, icon('send'), `广播 ${bcast.count}/${bcast.total} 个终端`,
      bcast.note ? h('span.sb-bcast-note', ' · ' + bcast.note) : null) : null,
    // Startup/health warnings stay visible, one compact count instead of a
    // repeating toast; clicking opens their exact text with 「重试」 and
    // 「去设置」 (OR-012, FT16-01).
    health.length ? h('button.sb-item.warn', { type: 'button', dataset: { key: 'health-warnings' },
      title: health.map((w) => w.message).join('\n'), 'aria-label': `健康警告 ${health.length} 条：${health.map((w) => w.message).join('；')}`,
      'aria-haspopup': 'menu', onclick: openHealthMenu }, `⚠ ${health.length}`) : null,
    digestHintItem(),
    backgroundItem(),
    h('span.sb-fill'),
    profileSwitchItem(),
    usageIndicator(),
    watchIssue ? detailItem('watch-issue', '.warn', watchIssue.text, watchIssue.title) : null,
    warning ? h('span.sb-item', { title: warning.title, 'aria-label': warning.text + '。' + warning.title }, warning.text) : null,
    idx.length ? h('span.sb-item', { title: idx.map((x) => `${x.root}：${x.done}/${x.total}`).join('\n') }, '索引中', h('span.progress', h('i', { style: { width: `${total ? Math.round((done / total) * 100) : 0}%` } })), total ? `${Math.round((done / total) * 100)}%` : '')
      : err ? detailItem('index-error', '', '索引出错', err.error || '') : index.length ? (() => { const r = indexReady(index); return h('span.sb-item', { title: r.title }, r.text); })() : null,
    hostsItem(),
    portsItem(),
    (({ text, title, first } = {}) => text ? h('button.sb-item', { type: 'button', dataset: { key: 'bgtasks-waiting' }, title, 'aria-label': text,
      onclick: () => openBgTask(first) }, h('span.wait', text)) : null)(waitingItem(bgTasks(app.wsId)) || undefined),
  ].filter(Boolean);
  // Every handler here is a module function or a fixed command: unchanged items keep their element.
  patchChildren(el, inert(items));
  if (focusKey) el.querySelector(`[data-key="${CSS.escape(focusKey)}"]`)?.focus({ preventScroll: true });
  if (announceDirty) {
    announceDirty = false;
    speak(announce({ conn: connPhase(conn, detail, native), agents: [
      ...sum.cards.map((a) => ({ key: activeHostID() + '/run:' + a.run, name: a.title || a.label || a.profile, state: a.state, text: a.reply, ask: a.state === 'waiting' ? a.ask?.text : '', approve: a.ask?.kind === 'permission' })),
      ...sum.manual.map((a) => ({ key: activeHostID() + '/term:' + a.terminal, name: a.title || a.name || a.engine, state: a.state })),
    ] }, Date.now()));
  }
}
// Read at click time: patchChildren keeps an equal-looking node, and with it
// an older render's handler.
// The capacity item toggles the overview and focuses the Agent needing attention most.
const currentAgentSummary = () => {
  if (summaryDirty || !cachedSummary) {
    cachedSummary = hostAgentSummary(app.agentsByWs, agentTerminals());
    summaryDirty = false;
  }
  return cachedSummary;
};
const openAgentsOverview = () => overviewOpen() ? closeOverview() : openOverview({ focus: currentAgentSummary().top, allProjects: true });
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

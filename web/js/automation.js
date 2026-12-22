import { onCapsReady } from './caps.js';
import { h, bus, store } from './util.js';
import { app, stillFocused } from './state.js';
import { contextOf } from './contexts.js';
import { apiFor, LiveSocket } from './api.js';
import { activeClient, activeHostID } from './host-client.js';
import { storageSlot } from './host-storage.js';
import { notify } from './bridge.js';
import { toast, toastError } from './ui.js';
import { addSettingsSection } from './settings.js';
import { AutomationSettings, AutomationNotices, handoffCache, canHandOff, isError, recordRow } from './automation-model.js';
import { setBlockHandoff } from './terminals.js';

const feedbackByHost = new Map();
const feedbackGen = new Map();
const hostEpoch = new Map();
const feedbackOnFor = (hostID = activeHostID()) => !!feedbackByHost.get(hostID || activeHostID());

export function automationSettings() {
  const hostID = activeHostID(), hostApi = apiFor(hostID);
  const epoch = hostEpoch.get(hostID) || 0;
  const group = h('div.set-group');
  const labels = { crossReview: '写完自动交叉审阅', failureFeedback: '失败自动回传', reviewHandoff: '审阅意见自动交给 coder' };
  const descriptions = {
    crossReview: '以 coder 角色外派的后台任务（argo task start --role coder）完成改动后，由另一个 CLI 只读审阅，意见保存为行评论；最多两轮，并要求对新增测试做变异验证。你在页面里开的 Agent 不在这个范围内。',
    failureFeedback: '把失败的 MR check、SCM 编译和 Agent 自己终端里的失败命令交给分支负责 Agent；你自己终端里的命令，要在命令块菜单里选「失败时交给 Agent」或「这个终端的失败都交给 Agent」才回传。同一失败最多回传三次，之后通知你。',
    reviewHandoff: '每轮交叉审阅有意见时直接放进 coder 的输入队列（可在队列里编辑或撤回）；关闭时在通知或下面的记录里点「交给 coder」才发。后台任务的 coder 由派它的 Agent 用 task send 转交。',
  };
  const model = new AutomationSettings({
    get: hostApi.automationSettings,
    put: hostApi.updateAutomationSettings,
    changed: () => {
      if ((hostEpoch.get(hostID) || 0) !== epoch) return;
      if (model.loaded) {
        feedbackGen.set(hostID, (feedbackGen.get(hostID) || 0) + 1);
        feedbackByHost.set(hostID, !!model.values.failureFeedback);
      }
      render();
    },
  });
  let mountedOnce = false;
  function render() {
    if (group.isConnected) mountedOnce = true;
    else if (mountedOnce) {
      if (repaint === render) { repaint = null; repaintHost = null; }
      return;
    }
    const focus = group.contains(document.activeElement) ? document.activeElement?.dataset?.key : null;
    group.replaceChildren(h('h3', 'Agent 自动化'));
    for (const key of Object.keys(labels)) {
      const unavailable = model.unavailable[key];
      const disabled = !model.loaded || model.busy || (!model.values[key] && !!unavailable);
      group.append(h('div.set-row', h('div.lbl', labels[key],
        h('small', descriptions[key]), unavailable ? h('small', '暂不可用：' + unavailable) : null),
      h('button.switch', { type: 'button', role: 'switch', 'aria-label': labels[key], 'aria-checked': String(model.values[key]), 'aria-disabled': String(disabled),
        dataset: { key }, onclick: () => model.toggle(key) }, h('span.knob'))));
    }
    group.append(h('div.set-row', h('div.lbl', '单条命令内存上限',
      h('small', '仅 Linux、仅 Claude 系 Agent：Argo 启动的 Agent 和任务里，每条 Bash 命令最多用这么多内存（例如 8G），超出的命令会被结束，Claude 会告诉模型。留空不限制。对之后启动的 Agent 生效；远程不允许建内存 cgroup 时 Claude 会忽略它。')),
    h('input.num', { type: 'text', value: model.toolMemoryLimit, placeholder: '不限', spellcheck: 'false', autocomplete: 'off', 'aria-label': '单条命令内存上限',
      disabled: !model.loaded || model.busy ? true : undefined, dataset: { key: 'toolMemoryLimit' },
      onchange: (e) => model.setToolMemoryLimit(e.target.value) })));
    if (model.error) group.append(h('p.hint', { role: 'alert' }, '读取或保存自动化设置失败：' + model.error));
    group.append(records(hostID));
    if (focus) group.querySelector(`[data-key="${focus}"]`)?.focus();
  }
  repaint = render;
  repaintHost = hostID;
  model.load();
  return group;
}

// FT126-03 ③: the daemon's last 50 notices, newest first. Errors are red;
// a review round opens its line notes, its reviewer task, or hands off.
function records(hostID) {
  const list = noticesFor(hostID).list;
  const box = h('div.auto-records', h('h3', '最近的自动化记录'));
  if (!list.length) {
    box.append(h('p.toast-log-empty', '还没有记录。交叉审阅每轮结束、自动化出错时各记一条，保留最近 50 条。'));
    return box;
  }
  box.append(h('ul.toast-log', list.map((n) => {
    const row = recordRow(n), r = n.kind === 'review' ? n.review : null;
    const acts = r ? h('span.tl-acts',
      h('button.btn.sm', { type: 'button', onclick: () => openRound(n, hostID) }, r.note ? '看意见' : '看改动'),
      r.taskId ? h('button.btn.sm', { type: 'button', onclick: () => bus.emit('digest-open', { id: r.taskId, kind: 'task', ws: r.ws, hostID }) }, 'reviewer 任务') : null,
      canHandOff(n) ? h('button.btn.sm', { type: 'button', onclick: () => handOff(n, hostID) }, '交给 coder') : null) : null;
    return h('li' + (row.error ? '.err' : ''), h('div.tl-head', h('span.tl-kind', row.type), h('span.tl-time', row.time),
      row.object ? h('span.tl-where', row.object) : null, acts), h('div.tl-text', row.result + '\n' + row.body));
  })));
  return box;
}

// The comparison the reviewer saw (the coder's Agent changes), opened on the
// most severe line note, in the round's own host and workspace.
function openRound(n, hostID = activeHostID()) {
  const r = n?.review;
  if (!r) return;
  const ws = r.ws || (hostID === activeHostID() ? app.wsId : '');
  bus.emit('open-in-workspace', { hostID, ws, then: async () => {
    const targetWs = ws || app.wsId;
    if (typeof stillFocused === 'function' && !stillFocused({ hostID, wsID: targetWs })) return;
    const ctx = contextOf(app.ws, r.repo);
    if (!ctx) { toast('这次审阅的仓库不在当前工作区里，先在左侧把它加入项目', 'warn'); return; }
    const { openReview } = await import('./review.js');
    if (typeof stillFocused === 'function' && !stillFocused({ hostID, wsID: targetWs })) return;
    if (!await openReview(ctx, { mode: 'agent', run: r.run, repo: r.repo, note: r.note })) toast('未打开这次审阅的对比视图', 'warn');
  } });
}

async function handOff(n, hostID = activeHostID()) {
  const epoch = hostEpoch.get(hostID) || 0;
  const hostApi = apiFor(hostID);
  try {
    const done = await hostApi.handOffAutomationNotice(n.id);
    if (done?.id && (hostEpoch.get(hostID) || 0) === epoch) {
      noticesByHost.get(hostID)?.receive({ type: 'notice', notice: done });
    }
    toast('审阅意见已放进 coder 的输入队列');
  } catch (e) { toastError('交给 coder 失败：', e); }
}

addSettingsSection('automation', () => automationSettings());

// FT126-01 / D80: the block menu's handoff entries, shown while 「失败自动回传」
// is on for the pane's own host.
const handoffs = new Map();
function hostHandoff(hostID) {
  if (!handoffs.has(hostID)) {
    const hostApi = apiFor(hostID);
    handoffs.set(hostID, handoffCache({ on: () => feedbackOnFor(hostID), get: hostApi.automationHandoff, put: hostApi.setAutomationHandoff }));
  }
  return handoffs.get(hostID);
}
setBlockHandoff({
  on: (pane) => feedbackOnFor(pane?.hostID || activeHostID()),
  cached: (pane) => hostHandoff(pane.hostID).cached(pane),
  load: (pane) => hostHandoff(pane.hostID).load(pane),
  set: (pane, seq, on) => hostHandoff(pane.hostID).set(pane, seq, on),
});
const readFeedback = (hostID = activeHostID()) => {
  const id = typeof hostID === 'string' && hostID ? hostID : activeHostID();
  const gen = (feedbackGen.get(id) || 0) + 1;
  const epoch = hostEpoch.get(id) || 0;
  feedbackGen.set(id, gen);
  apiFor(id).automationSettings().then((s) => {
    if (feedbackGen.get(id) === gen && (hostEpoch.get(id) || 0) === epoch) {
      feedbackByHost.set(id, !!s?.failureFeedback);
    }
  }, () => {});
};
bus.on('host', () => readFeedback(activeHostID()));
queueMicrotask(() => readFeedback(activeHostID()));

// The notice stream belongs to the focused host; its seen-ids are that host's.
let socket = null, socketHost = null;
const noticesByHost = new Map();
let repaint = null, repaintHost = null;
function noticesFor(hostID) {
  let notices = noticesByHost.get(hostID);
  if (!notices) {
    const key = storageSlot('loom.automation.notices', hostID);
    notices = new AutomationNotices({
      seen: store.get(key, []),
      notify: (n) => {
        if (isError(n)) toast(n.title + '：' + n.body, 'err');
        else toast(n.title, '', { action: { label: '交给 coder', run: () => handOff(n, hostID) }, open: () => openRound(n, hostID) });
        notify(n.title, n.body, n.id, hostID);
      },
      changed: () => { if (repaintHost === hostID) repaint?.(); },
      save: (ids) => store.set(key, ids),
      warn: () => toast('浏览器拒绝保存通知去重记录（存储空间不足或被禁用），刷新前仍会去重', 'err'),
    });
    noticesByHost.set(hostID, notices);
  }
  return notices;
}
bus.on('terminal-disposed', ({ hostID, id, closed = false } = {}) => {
  if (closed && hostID && id) handoffs.get(hostID)?.delete?.(id);
});
bus.on('hosts-removed', (ids) => {
  for (const id of ids || []) {
    hostEpoch.set(id, (hostEpoch.get(id) || 0) + 1);
    feedbackGen.delete(id);
    feedbackByHost.delete(id);
    handoffs.delete(id);
    noticesByHost.delete(id);
    if (socket && socketHost === id) { socket.close(); socket = null; socketHost = null; }
    if (repaintHost === id) { repaint = null; repaintHost = null; }
  }
});
function connectNotices() {
  if (socket && socketHost !== activeHostID()) { socket.close(); socket = null; }
  if (!socket) {
    const notices = noticesFor(socketHost = activeHostID());
    socket = new LiveSocket('/api/automation/events', { client: activeClient(), onText: (m) => notices.receive(m) });
  }
}
onCapsReady(connectNotices);
bus.on('host', connectNotices);
window.addEventListener('pagehide', () => { socket?.close(); socket = null; });
window.addEventListener('pageshow', (e) => { if (e.persisted) connectNotices(); });

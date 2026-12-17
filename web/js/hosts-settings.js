// Settings → 远程: the hosts this window shows, what state each is in,
// one-click supervised server update for Linux hosts, and pairing/removal
// actions (U133/D41 P2).
import { h, put, icon, bus } from './util.js';
import { inNativeShell } from './bridge.js';
import { apiFor } from './api.js';
import { CAP, hasCap } from './caps.js';
import { pageHostID } from './host-client.js';
import { hostViews, hostAction } from './hosts.js';
import { stateText } from './hosts-model.js';
import { authFailed } from './host-auth.js';
import { argoRuntimeCardView, createArgoUpdater } from './argo-update-model.js';
import { toast } from './ui.js';
import { settingsCategories, settingsOpen, closeSettings } from './settings.js';

let mounted = null; // the box of the open settings page, refilled when hosts change

function viewSupportsArgoUpdate(view) {
  if (!view?.online) return false;
  if (Array.isArray(view.capabilities) && view.capabilities.length) {
    return view.capabilities.includes(CAP.argoUpdate);
  }
  return view.id === pageHostID() && hasCap(CAP.argoUpdate);
}

const defaultUpdater = createArgoUpdater({
  getApi: (hostID) => apiFor(hostID),
  onChange: () => {
    if (settingsOpen() && mounted?.isConnected) fill(mounted);
  },
  onToast: (msg, kind) => toast(msg, kind),
});

export function renderHostsSettings(box, opts = {}) {
  const getViews = opts.getViews || hostViews;
  const nativeShell = opts.inNativeShell ?? inNativeShell();
  const isDenied = opts.authFailed || authFailed;
  const doHostAction = opts.hostAction || hostAction;
  const updater = opts.updater || defaultUpdater;

  const views = getViews();
  updater.prune(views.map((v) => v.id));

  const card = (view) => {
    const kind = view.kind === 'remote' ? '远程' : '本地';
    const denied = isDenied(view.id);
    const entry = updater.get(view.id);
    const activeUpgrade = Boolean(entry && (entry.phase === 'updating' || entry.phase === 'reconnecting'));
    const canManageUpdate = !denied && (activeUpgrade || viewSupportsArgoUpdate(view));
    if (canManageUpdate && view.online) updater.ensureLoaded(view.id, view.name);
    const rt = canManageUpdate ? argoRuntimeCardView(entry) : null;

    const sub = [
      kind,
      denied ? '这台远程拒绝了 Argo 的凭据，请重新配对' : stateText(view),
      rt?.versionDetail || '',
      view.address,
    ].filter(Boolean).join(' · ');

    const buttons = [];
    if (denied) {
      buttons.push(h('button.btn.sm.primary', {
        type: 'button',
        'aria-label': `${view.name}：重新配对`,
        onclick: () => doHostAction('pair', view.id),
      }, '重新配对'));
    } else if (view.action && !activeUpgrade) {
      buttons.push(h('button.btn.sm' + (view.action.interactive ? '.primary' : ''), {
        type: 'button',
        'aria-label': `${view.name}：${view.action.label}`,
        onclick: () => doHostAction(view.action.op, view.id),
      }, view.action.label));
    }
    if (rt?.updateButton) {
      buttons.push(h('button.btn.sm' + (rt.updateButton.primary ? '.primary' : ''), {
        type: 'button',
        disabled: rt.updateButton.disabled,
        'aria-label': `${view.name}：${rt.updateButton.label}`,
        onclick: () => updater.update(view.id, view.name),
      }, rt.updateButton.label));
    }
    if (rt?.checkButton) {
      buttons.push(h('button.btn.sm', {
        type: 'button',
        disabled: rt.checkButton.disabled,
        'aria-label': `${view.name}：${rt.checkButton.label}`,
        onclick: () => updater.check(view.id, view.name),
      }, rt.checkButton.label));
    }
    if (view.online && !denied) {
      buttons.push(h('button.btn.sm', {
        type: 'button',
        'aria-label': `${view.name}：在侧栏打开`,
        onclick: () => { closeSettings({ focus: false }); bus.emit('focus-host', { hostID: view.id, wsID: null }); },
      }, '打开'));
    }
    if (view.kind === 'remote' && nativeShell) {
      buttons.push(h('button.btn.sm', {
        type: 'button',
        'aria-label': `${view.name}：编辑`,
        onclick: () => doHostAction('edit', view.id),
      }, '编辑…'));
      buttons.push(h('button.btn.sm', {
        type: 'button',
        'aria-label': `${view.name}：移除`,
        onclick: () => doHostAction('remove', view.id),
      }, '移除'));
    }

    const oldAttention = view.kind === 'remote' && view.online && !denied && !view.capabilities.includes('agents.attention');
    const legacyNoSelfUpdate = view.kind === 'remote' && view.online && !denied && !canManageUpdate;

    return h('div.host-card', { dataset: { host: view.id } },
      icon('server', 'ic'),
      h('div.host-info',
        h('div.host-name', view.name),
        h('div.host-sub' + ((view.online || activeUpgrade) && !denied ? '' : '.down'),
          { title: view.message || undefined },
          sub,
          view.message && !view.online && !activeUpgrade ? ` — ${view.message}` : ''),
        rt?.note
          ? h('div.host-note', {
            dataset: { tone: rt.note.tone },
            role: rt.note.tone === 'bad' ? 'alert' : 'status',
          }, rt.note.text)
          : null,
        legacyNoSelfUpdate
          ? h('div.host-note', '这台远程当前版本暂不支持界面一键升级；在远程终端执行一次 argo update 升级后，即可在此在线检查并升级服务端。')
          : null,
        oldAttention
          ? h('div.host-note', '后台 Agent 提醒需要升级这台远程的 Argo；升级前只统计当前打开的宿主。')
          : null),
      h('div.host-btns', ...buttons));
  };

  put(
    box,
    h('h2.settings-h', '远程'),
    h('p.settings-desc', '本地和已配对的远程在同一个窗口里一起使用。新建项目时选择放在哪台机器上；打开某台远程的项目后，终端、Agent、代码浏览和浏览器都在这台远程上运行。支持在线检查并原地升级受看护的远程 Argo 服务端，升级期间终端与运行中会话不会中断。'),
    h('div.set-group', ...views.map(card)),
    nativeShell
      ? h('div.row', h('button.btn', { type: 'button', onclick: () => doHostAction('add') }, icon('plus'), '配对新远程…'))
      : h('p.settings-desc', '配对和移除远程在 Mac 版 Argo 里进行。'),
  );
}

function fill(box) {
  renderHostsSettings(box);
}

settingsCategories.push({
  id: 'hosts', label: '远程', icon: 'server',
  enabled: () => inNativeShell() || hostViews().length > 1,
  render: (box) => { mounted = box; defaultUpdater.refreshAll(); fill(box); },
});
bus.on('hosts', () => { if (settingsOpen() && mounted?.isConnected) fill(mounted); });
// A dev machine's 401 changes its card (pairing action) without a connection
// state change, so the page must not wait for the next 'hosts' push (N8).
bus.on('hosts-auth', () => { if (settingsOpen() && mounted?.isConnected) fill(mounted); });

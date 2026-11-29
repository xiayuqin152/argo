// Settings → 远程: the hosts this window shows, what state each is in, and
// where they are added and removed (U133/D41 P2). Adding opens the shell's
// pairing sheet, removal asks the shell (it confirms and revokes the route); a
// plain browser can only look, it has no way to pair a machine.
import { h, icon, bus } from './util.js';
import { inNativeShell } from './bridge.js';
import { hostViews, hostAction } from './hosts.js';
import { stateText } from './hosts-model.js';
import { authFailed } from './host-auth.js';
import { settingsCategories, settingsOpen, closeSettings } from './settings.js';

let mounted = null; // the box of the open settings page, refilled when hosts change

function card(view) {
  const kind = view.kind === 'remote' ? '远程' : '本地';
  const denied = authFailed(view.id);
  const sub = [kind, denied ? '这台远程拒绝了 Argo 的凭据，请重新配对' : stateText(view), view.address].filter(Boolean).join(' · ');
  const buttons = [];
  if (denied) {
    buttons.push(h('button.btn.sm.primary', { type: 'button', 'aria-label': `${view.name}：重新配对`, onclick: () => hostAction('pair', view.id) }, '重新配对'));
  } else if (view.action) {
    buttons.push(h('button.btn.sm' + (view.action.interactive ? '.primary' : ''), { type: 'button', 'aria-label': `${view.name}：${view.action.label}`, onclick: () => hostAction(view.action.op, view.id) }, view.action.label));
  }
  if (view.online && !denied) {
    buttons.push(h('button.btn.sm', { type: 'button', 'aria-label': `${view.name}：在侧栏打开`, onclick: () => { closeSettings({ focus: false }); bus.emit('focus-host', { hostID: view.id, wsID: null }); } }, '打开'));
  }
  if (view.kind === 'remote' && inNativeShell()) {
    buttons.push(h('button.btn.sm', { type: 'button', 'aria-label': `${view.name}：编辑`, onclick: () => hostAction('edit', view.id) }, '编辑…'));
    buttons.push(h('button.btn.sm', { type: 'button', 'aria-label': `${view.name}：移除`, onclick: () => hostAction('remove', view.id) }, '移除'));
  }
  // L11: without this capability the dev machine only reports Agent counts
  // while the page is on it; background notifications need a newer loomd.
  const oldAttention = view.kind === 'remote' && view.online && !view.capabilities.includes('agents.attention');
  return h('div.host-card', { dataset: { host: view.id } },
    icon('server', 'ic'),
    h('div.host-info',
      h('div.host-name', view.name),
      h('div.host-sub' + (view.online && !denied ? '' : '.down'), { title: view.message || undefined }, sub, view.message && !view.online ? ` — ${view.message}` : ''),
      oldAttention ? h('div.host-note', '后台 Agent 提醒需要升级这台远程的 Argo；升级前只统计当前打开的宿主。') : null),
    h('div.host-btns', ...buttons));
}

function fill(box) {
  box.replaceChildren(
    h('h2.settings-h', '远程'),
    h('p.settings-desc', '本地和已配对的远程在同一个窗口里一起使用。新建项目时选择放在哪台机器上；打开某台远程的项目后，终端、Agent 和浏览器都在这台远程上运行，编辑器也由这台远程提供、显示在右侧。本地 Mac 不提供内嵌编辑器。'),
    h('div.set-group', ...hostViews().map(card)),
    inNativeShell()
      ? h('div.row', h('button.btn', { type: 'button', onclick: () => hostAction('add') }, icon('plus'), '配对新远程…'))
      : h('p.settings-desc', '配对和移除远程在 Mac 版 Argo 里进行。'));
}

settingsCategories.push({
  id: 'hosts', label: '远程', icon: 'server',
  enabled: () => inNativeShell() || hostViews().length > 1,
  render: (box) => { mounted = box; fill(box); },
});
bus.on('hosts', () => { if (settingsOpen() && mounted?.isConnected) fill(mounted); });
// A dev machine's 401 changes its card (pairing action) without a connection
// state change, so the page must not wait for the next 'hosts' push (N8).
bus.on('hosts-auth', () => { if (settingsOpen() && mounted?.isConnected) fill(mounted); });

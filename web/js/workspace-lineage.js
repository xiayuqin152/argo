// User actions for stacked-work lineage. Navigation is injected by the sidebar
// so this module can also serve the workspace-details popover without a cycle.
import { h, icon, bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app } from './state.js';
import { modal, toast, toastError } from './ui.js';
import { lineageChildren, parentCandidates } from './workspace-lineage-model.js';

let navigation = { reveal: null, pick: null };

export function initWorkspaceLineage({ reveal, pick } = {}) {
  navigation = { reveal, pick };
}

async function openRelated(id, hostID) {
  if (!id || !navigation.pick) return false;
  try {
    navigation.reveal?.(id);
    await navigation.pick(id, null, hostID, { focus: true });
    return true;
  } catch (e) {
    toastError('打开工作区失败：', e);
    return false;
  }
}

async function saveParent(ws, parentID, hostID) {
  const saved = await apiFor(hostID).setWorkspaceParent(ws.id, parentID);
  if (activeHostID() === hostID) {
    const updated = { ...saved, hostID };
    const i = app.workspaces.findIndex((w) => w.id === ws.id);
    if (i >= 0) app.workspaces[i] = updated;
    bus.emit('workspace-updated', { ws: updated });
    navigation.reveal?.(updated.id);
    toast(parentID ? `已设置「${ws.name}」的父工作区` : `已清除「${ws.name}」的父工作区`);
  }
  return saved;
}

function chooseParent(ws) {
  const hostID = ws.hostID || activeHostID();
  const candidates = parentCandidates(app.workspaces, ws.id);
  const label = (w) => {
    const project = app.projects.find((p) => p.id === w.projectId);
    return `${w.name} — ${project?.name || '未命名项目'}`;
  };
  const select = h('select.text', { id: 'ws-parent-select', 'aria-label': '父工作区' },
    h('option', { value: '' }, '（无父工作区）'),
    ...candidates.map((w) => h('option', { value: w.id }, label(w))));
  select.value = candidates.some((w) => w.id === ws.parentId) ? ws.parentId : '';
  const err = h('p.error-text', { role: 'alert' });
  void modal({
    title: `设置「${ws.name}」的父工作区`,
    body: h('div',
      h('div.form-row', h('label', { for: 'ws-parent-select' }, '父工作区'), select),
      h('p.hint', '只记录同一主机上的 stacked 工作层级；不会自动 rebase、创建 stacked MR 或改变 Task 分组。'), err),
    buttons: [
      { label: '取消', value: null },
      { label: '保存', primary: true, onClick: async () => {
        err.textContent = '';
        try { await saveParent(ws, select.value, hostID); return true; }
        catch (e) { err.textContent = e.message || '保存失败'; return false; }
      } },
    ],
  });
}

function listChildren(ws) {
  const hostID = ws.hostID || activeHostID();
  const children = lineageChildren(app.workspaces, ws.id);
  let ctl = null;
  const rows = h('div.session-list', { role: 'list', 'aria-label': `${ws.name} 的子工作区` },
    ...children.map((child) => {
      const project = app.projects.find((p) => p.id === child.projectId);
      return h('button.list-row.session-row', { type: 'button', role: 'listitem', onclick: () => {
        ctl?.close(null, { restoreFocus: false });
        void openRelated(child.id, hostID);
      } }, h('span.session-main', h('span.nm', child.name), h('span.sub', project?.name || '')));
    }));
  void modal({ title: `「${ws.name}」的子工作区`, body: rows, buttons: [{ label: '关闭', value: null }], init: (c) => { ctl = c; } });
}

export function workspaceLineageItems(ws) {
  const parent = app.workspaces.find((w) => w.id === ws.parentId);
  const children = lineageChildren(app.workspaces, ws.id);
  const candidates = parentCandidates(app.workspaces, ws.id);
  return [
    { label: '设为…的子工作区', icon: 'restore', disabled: !candidates.length && !ws.parentId, title: !candidates.length && !ws.parentId ? '没有其他工作区可设为父级' : undefined, onClick: () => chooseParent(ws) },
    { label: '打开父工作区', icon: 'chevron', disabled: !parent, title: parent ? undefined : (ws.parentId ? '父工作区不存在' : '尚未设置父工作区'), onClick: () => { void openRelated(parent.id, ws.hostID || activeHostID()); } },
    { label: '列出子工作区', icon: 'agents', disabled: !children.length, title: children.length ? undefined : '没有直接子工作区', onClick: () => listChildren(ws) },
  ];
}

// A compact parent/direct-children section inside 工作区详情. Every relation is
// a keyboard-focusable button; no pointer-only tree gesture is required.
export function workspaceLineageDetails(ws, { onNavigate } = {}) {
  const hostID = ws.hostID || activeHostID();
  const parent = app.workspaces.find((w) => w.id === ws.parentId);
  const children = lineageChildren(app.workspaces, ws.id);
  const open = (id) => () => { onNavigate?.(); void openRelated(id, hostID); };
  return h('section.ws-details-section.ws-lineage-details',
    h('div.ws-details-head', h('h3', '父子工作区')),
    h('div.ws-lineage-row', h('span.ws-lineage-label', '父工作区'),
      parent ? h('button.btn.sm.ws-lineage-open-parent', { type: 'button', 'aria-label': `打开父工作区 ${parent.name}`, onclick: open(parent.id) }, icon('chevron'), parent.name)
        : h('span.ws-details-hint', ws.parentId ? '不存在（恢复时已置空）' : '未设置')),
    h('div.ws-lineage-row', h('span.ws-lineage-label', '子工作区'),
      children.length ? h('span.ws-lineage-children', ...children.map((child) => h('button.btn.sm.ws-lineage-open-child', { type: 'button', 'aria-label': `打开子工作区 ${child.name}`, onclick: open(child.id) }, child.name)))
        : h('span.ws-details-hint', '无')),
    h('p.ws-details-hint', '层级只描述 stacked 工作归属，不改变 Task、分支或 MR。'));
}

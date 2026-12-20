// 会话信息: what the Agent carries (FT68-02, FT77-01). One 工具与权限 group —
// Argo tools of its launch (已连上 / 未连上 / 未注册) and where its permission
// level came from — and the 规则文件 it read, marked when the file changed on
// disk after it was read. Read-only; 「让它重读」 goes through the ordinary
// message queue (delivered when the Agent is idle, never mid-turn).
// Data: kit of GET /api/agents/{run}?kit=1, loaded with the session view.
import { h, bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app, focusRef, stillFocused } from './state.js';
import { toast, toastError } from './ui.js';
import { viewText } from './data-viewer.js';
import { drawerSections, contextOfRun } from './agents.js';
import * as agentsMod from './agents.js';
import { openSettings } from './settings.js';
import { deliver } from './delivery.js';
import { shortPath } from './terminals.js';
import { kitLeadText } from './lead-prompt-model.js';
import { restartAgent } from './restart.js';
import { restartReason } from './tool-drift-model.js';
import { toolState, permissionText, ruleLine, ruleMark, rereadMessage, inWorkspace, TOOL_SETTINGS } from './agent-kit-model.js';

function toolsGroup(kit, a) {
  let restartLink = null;
  const row = (label, value) => h('div.ur', h('span.k', label), h('span.v', value));
  const rows = [];
  if (kit.tools?.length) {
    const parts = [];
    kit.tools.forEach((t, i) => {
      const s = toolState(t);
      if (i) parts.push(h('span.kit-sep', ' · '));
      parts.push(h('span.kit-tool', { dataset: { tool: t.name, state: t.state }, title: s.note || undefined },
        `${s.label} ${s.text}${s.extra}`));
      if (s.off && !s.settingOn) {
        parts.push(h('button.btn.sm.kit-enable', { type: 'button', title: `打开设置 › ${s.label}`, onclick: () => { if (typeof agentsMod.closeDrawer === 'function') agentsMod.closeDrawer(false); openSettings(TOOL_SETTINGS[t.name]); } }, '在设置中开启'));
      }
      // FT52-02: started before the switch went on; the same restart as 「重启（接着当前会话）」.
      if (s.off && s.settingOn && a && !restartLink) {
        const why = restartReason(a, a);
        restartLink = why ? h('span.kit-why', why)
          : h('button.btn.sm.kit-restart', { type: 'button', title: '结束它的进程，用同一个会话重新启动，换上现在的工具设置', onclick: () => restartAgent(a) }, '重启并接原会话');
        parts.push(restartLink);
      }
    });
    rows.push(row('工具', h('span.kit-tools', ...parts)));
  }
  const perm = permissionText(kit.permission);
  if (perm) rows.push(row('权限', h('span.kit-perm', { title: perm.title }, perm.text)));
  if (kit.lead) {
    rows.push(row('提示词', h('span.kit-tools', h('span.kit-lead', { title: '启动时 Argo 加给主 Agent 的提示词；之后改设置不影响这个 Agent' }, kitLeadText(kit.lead)),
      h('button.btn.sm.kit-lead-open', { type: 'button', title: '打开 设置 › Agent › 主 Agent 提示词', onclick: () => { if (typeof agentsMod.closeDrawer === 'function') agentsMod.closeDrawer(false); openSettings('agent'); } }, '查看/编辑'))));
  }
  if (kit.error) rows.push(row('记录', h('span.err-text', { role: 'status' }, '读取失败：' + kit.error)));
  if (!rows.length) return null;
  return h('div.dr-usage.kit-group', { role: 'group', 'aria-label': '工具与权限' }, h('div.sec', '工具与权限'), h('div.ug', ...rows));
}

function rulesGroup(a, kit) {
  if (!kit.rules?.length) return null;
  const hostID = a?.hostID || activeHostID();
  const box = h('div.kit-rules', h('div.sec', '规则文件', h('span.count-pill', String(kit.rules.length))));
  const list = h('div.kit-rule-list', { role: 'list', 'aria-label': '规则文件' });
  for (const r of kit.rules) {
    const mark = ruleMark(r);
    const name = shortPath(r.path);
    const inside = inWorkspace(app.ws?.roots, r.path);
    const open = inside ? () => { if (typeof agentsMod.closeDrawer === 'function') agentsMod.closeDrawer(false); bus.emit('open-path', { ctx: contextOfRun(a.run), path: r.path }); } : () => previewRule(a.run, r.path, name, hostID, box);
    list.append(h('div.list-row.kit-rule', {
      role: 'listitem', tabindex: '0', title: `${r.path}\n${inside ? '在代码区打开' : '不在工作区内：点击只读预览'}`,
      'aria-label': `${inside ? '打开' : '预览'}规则文件 ${name}${mark ? '，' + mark.text : ''}`,
      dataset: { path: r.path, changed: r.changed ? '1' : '', missing: r.missing ? '1' : '' },
      onclick: open,
      onkeydown: (e) => { if (e.target === e.currentTarget && (e.key === 'Enter' || e.key === ' ')) { e.preventDefault(); open(); } },
    }, h('span.nm', name), h('span.sub', { title: ruleLine(r) }, ruleLine(r)),
      mark ? h('span.kit-stale', { title: mark.title }, mark.text) : null,
      r.changed ? h('button.btn.sm.kit-reread', {
        type: 'button', title: '把「已更新，请重新读取」排进它的消息队列：空闲时发出，不打断正在做的事',
        onclick: (e) => { e.stopPropagation(); void deliver({ run: a.run, hostID, text: rereadMessage(r.path), submit: true, source: 'rules', focus: false }); },
      }, '让它重读') : null));
  }
  box.append(list);
  return box;
}

// A rule file outside the workspace: the editor cannot open it, so its text
// is shown read-only (loomd serves only files of this run's rule list).
async function previewRule(run, path, name, hostID = activeHostID(), anchor = null) {
  const scope = focusRef();
  let f;
  try { f = await apiFor(hostID).agentRuleFile(run, path); } catch (e) { if (stillFocused(scope) && anchor?.isConnected !== false) toastError('读取规则文件失败：', e); return; }
  if (!stillFocused(scope) || anchor?.isConnected === false) return;
  viewText(f.text, { title: name, sub: ['只读 · 不在工作区内', f.truncated ? '文件较大，只显示前 1 MB' : ''].filter(Boolean).join(' · ') });
}

drawerSections.push((a, d) => {
  const kit = d?.kit;
  if (!kit) return null;
  const tools = toolsGroup(kit, a), rules = rulesGroup(a, kit);
  if (!tools && !rules) return null;
  return h('div.kit-sec', tools, rules);
});

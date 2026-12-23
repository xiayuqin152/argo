// 设置 › Agent › 主 Agent 提示词 (FT77-02): the prompt Argo adds to an
// Agent started as the team Leader. Shows what a Leader started now gets and
// where it comes from; 编辑… edits lead.md in place (lead.md lives in Argo's
// config directory, outside every workspace, so the editor cannot open it);
// 恢复内置 backs lead.md up, then removes it. A save or reset carries the
// revision it was shown: lead.md changed meanwhile is a 409, nothing written.
import { h, put, bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { addSettingsSection } from './settings.js';
import { modal, toast, toastError, confirmDialog } from './ui.js';
import { viewText } from './data-viewer.js';
import { leadStatus } from './lead-prompt-model.js';

const NOTE = '以「主 Agent」模式启动的 Agent 会带上这段提示词（Claude 用 --append-system-prompt，Codex 用 developer_instructions）。改动只影响之后新建的主 Agent，正在运行的不变。';

function leadSection() {
  const hostID = activeHostID();
  const hostApi = apiFor(hostID);
  const status = h('span.lead-status', { role: 'status' }, '正在读取…');
  const acts = h('div.lead-acts');
  const box = h('div.set-group', { role: 'group', 'aria-labelledby': 'lead-prompt-h' }, h('h3#lead-prompt-h', '主 Agent 提示词'),
    h('p.team-note', NOTE), h('div.lead-line', status, acts));
  const alive = () => box.isConnected && activeHostID() === hostID;
  let cur = null;
  const render = (p) => {
    cur = p;
    status.className = 'lead-status';
    status.textContent = leadStatus(p);
    status.title = p.path;
    put(acts,
      p.source !== 'off' ? h('button.btn.sm', { type: 'button', onclick: () => viewText(p.text, { title: '主 Agent 提示词', sub: leadStatus(p) }) }, '查看全文') : null,
      h('button.btn.sm', { type: 'button', onclick: () => edit() }, '编辑…'),
      p.source !== 'builtin' ? h('button.btn.sm', { type: 'button', onclick: () => reset() }, '恢复内置') : null);
  };
  const load = () => hostApi.leadPrompt().then(
    (p) => { if (alive()) render(p); },
    (e) => { if (!alive()) return; status.textContent = '读取失败：' + e.message; status.className = 'lead-status err-text'; },
  );
  const edit = () => {
    const shown = cur;
    if (!shown) return;
    const text = h('textarea.text.lead-text', { rows: 18, spellcheck: 'false', 'aria-label': '主 Agent 提示词' }, shown.raw);
    const err = h('div.error-text', { role: 'alert' });
    let dialogCtl = null;
    const offHost = bus.on('host', () => dialogCtl?.close(null));
    modal({
      title: '编辑主 Agent 提示词', draftKey: `lead-prompt:${hostID}`,
      body: h('div.lead-edit', h('p.team-note', `保存到 ${shown.path}。可写 {{loom}}（Argo 命令路径）、{{roles}}（团队角色表）和 {{model_tiers}}（模型档位表）；留空保存＝不给主 Agent 加提示词。只影响之后新建的主 Agent。`), text, err),
      init: (c) => { dialogCtl = c; c.box.classList.add('lead-dialog'); },
      onDispose: () => offHost(),
      buttons: [{ label: '取消', value: null }, { label: '保存', primary: true, onClick: async () => {
        try {
          const saved = await hostApi.saveLeadPrompt(text.value, shown.revision);
          if (alive()) render(saved);
          toast('已保存主 Agent 提示词');
          return true;
        } catch (e) {
          err.textContent = e.status === 409 ? 'lead.md 在你打开之后被改过：关闭后重新打开「编辑…」看最新内容' : '保存失败：' + e.message;
          if (e.status === 409 && alive()) load();
          return false;
        }
      } }],
    });
  };
  const reset = async () => {
    const shown = cur;
    if (!shown) return;
    if (!await confirmDialog('恢复内置提示词？', `当前的 lead.md 会先备份到 Argo 状态目录的 lead-backups，再删除。只影响之后新建的主 Agent。`, { ok: '恢复内置', danger: true })) return;
    try {
      const r = await hostApi.resetLeadPrompt(shown.revision);
      if (alive()) render(r);
      toast(r.backup ? `已恢复内置提示词，原文件备份在 ${r.backup}` : '已恢复内置提示词');
    } catch (e) {
      if (alive()) {
        if (e.status === 409) toast('lead.md 在你确认之前又被改过，没有删除；已重新读取', 'err');
        else toastError('恢复失败：', e);
        load();
      }
    }
  };
  load();
  return box;
}
addSettingsSection('agent', leadSection);

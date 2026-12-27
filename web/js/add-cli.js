// 「手动添加 Agent CLI」: the one form for a CLI that detection did not
// recognise, opened from 设置 › Agent CLI and
// from the ＋ menu's 「没找到？添加 CLI…」 (CLI-9). It writes the same config
// profile through POST /api/agents/profiles and remembers the new catalog, so
// the next ＋ menu already lists the CLI.
import { h } from './util.js';
import { activeHostID } from './host-client.js';
import { modal, toast, toastError } from './ui.js';
import { editProfile } from './profiles-cache.js';

// addCliDialog resolves to the new profile list, or null when cancelled or
// refused (the failure is a toast).
export async function addCliDialog(hostID = activeHostID()) {
  const command = h('input.text', { placeholder: '命令，例如 opencode', 'aria-label': '命令' });
  const name = h('input.text', { placeholder: '显示名，例如 My Agent', 'aria-label': '显示名' });
  const engine = h('select', { 'aria-label': '引擎' },
    h('option', { value: 'other' }, '其他（基础状态）'),
    h('option', { value: 'claude' }, 'Claude 系'),
    h('option', { value: 'codex' }, 'Codex 系'));
  const err = h('div.error-text', { role: 'alert' });
  const v = await modal({
    title: '手动添加 Agent CLI', center: true,
    body: h('div', h('div.form-row', h('label', '命令'), command), h('div.form-row', h('label', '显示名'), name), h('div.form-row', h('label', '引擎'), engine), err),
    buttons: [{ label: '取消', value: null }, { label: '添加', primary: true, onClick: () => {
      const c = command.value.trim(), n = name.value.trim();
      if (!c) { err.textContent = '请填写命令'; command.focus(); return false; }
      if (!n) { err.textContent = '请填写显示名'; name.focus(); return false; }
      return { command: c, name: n, engine: engine.value };
    } }],
  });
  if (!v) return null;
  try {
    const list = await editProfile(hostID, { action: 'add', ...v });
    if (hostID !== activeHostID()) return null;
    const added = list.find((p) => p.name === v.name);
    // Detection did not know this command; say whether the dev machine has it.
    if (added && added.available === false) toast(`已添加 ${v.name}，但这台主机的 PATH 里找不到 ${v.command}`, 'warn');
    else toast(`已添加 Agent CLI ${v.name}`);
    return list;
  } catch (e) {
    toastError('添加失败：', e);
    return null;
  }
}

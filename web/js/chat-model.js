import { h, bus } from './util.js';
import { app } from './state.js';
import { activeHostID } from './host-client.js';
import { modal } from './ui.js';
import { allPanes, adoptTerminal, swapTerminal, defaultSize } from './terminals.js';
import { chatModelOptions, chatModelBlock, chatModelNameOK } from './chat-model-model.js';

// Called only by the Chat button. The API is pinned to this pane's host; late
// dialog/network results never replace a different workspace or session.
export async function switchChatModel(chat, context, retry = null) {
  const current = () => activeHostID() === context.hostID && app.wsId === context.ws && chat.sameSession(context);
  if (!current()) return;
  const block = chatModelBlock(chat, app.agents.bound(context.hostID).get(context.run));
  if (block) { chat.notice.textContent = block; return; }
  const failed = chat.failedModelSwitch;
  let retrying = false;
  const detail = chat.api.agent(context.run).catch(error => {
    // A failed relaunch can leave this run without a terminal/detail endpoint.
    // Retain only the explicit attempt on this exact identity. The server
    // still requires the persisted same-session user_restart verdict.
    if (error.status !== 404 || !failed || !chat.sameSession(failed.context) || failed.context.identity !== context.identity) throw error;
    retrying = true;
    return failed.agent;
  });
  const [agent, table] = await Promise.all([detail, chat.api.modelTiers()]);
  if (!current()) return;
  const why = chatModelBlock(chat, agent);
  if (why) { chat.notice.textContent = why; return; }
  const launch = agent.run === context.run && agent.engine === context.identity.engine && agent.terminal === chat.p.id;
  const observed = launch && agent.id === context.identity.session ? agent.usage?.model : '';
  const selected = launch ? agent.modelSelection : '';
  const options = launch ? chatModelOptions(table.tiers, agent) : [];
  // An explicit retry keeps its choice even when the old CLI still has detail.
  // Opening the model button afresh starts from the current launch selection.
  const sameAttempt = retry && retry === chat.failedModelSwitch && chat.sameSession(retry.context) && retry.context.identity === context.identity;
  const initial = retrying ? failed.model : launch && sameAttempt ? retry.model : selected || '';
  const input = h('input.text', { type: 'text', spellcheck: 'false', value: initial, 'aria-label': '后续请求的模型', placeholder: '输入完整模型 ID',
    oninput: () => { if (input.value !== select.value) select.value = ''; } });
  const error = h('p.error-text', { role: 'alert' });
  const select = h('select.text', { 'aria-label': '已配置的模型', onchange: (e) => { input.value = e.target.value; } },
    h('option', { value: '' }, '选择已配置模型，或在下方输入…'), ...options.map(model => h('option', { value: model }, model)));
  // Keep one focus owner through loading, this dialog (including its discard
  // confirmation), and restart. Decide before modal restores its opener.
  context.dialog = true;
  chat.modelBtn.disabled = false;
  const picked = await modal({ title: '切换此会话的模型', center: true,
    init: (ctl) => ctl.box.classList.add('chat-model-dialog'),
    focusScope: context.focusDialogs,
    canRestoreFocus: prev => prev !== document.body && current() && chat.active && !document.hidden && !!context.restoreFocus?.ownsFocus?.(),
    body: h('div', h('p', `CLI：${launch ? agent.profile : context.identity.engine} · 最近报告模型：${observed || '尚未报告'}${selected ? ` · 启动选择：${selected}` : ''}`),
      retrying ? h('p', `上次按 ${failed.model} 恢复失败，原 CLI 已结束。本次将重试恢复同一个原生会话；服务端会重新核验会话和结束原因。`) : null,
      h('p', '空闲时重启 CLI，并恢复同一个会话。保留历史和未发送草稿，继续在当前主机运行；后续请求使用所选模型。'),
      h('p', '候选来自此 CLI 的模型档位配置；也可明确输入模型 ID。CLI 与账户会在后续请求中校验可用性。待发消息需先处理完或撤回。'),
      options.length ? select : null, h('label', '后续请求的模型', input), error),
    buttons: [{ label: '取消', value: null }, { label: '按所选模型重启并恢复', primary: true, onClick: () => {
      const name = input.value.trim();
      if (!chatModelNameOK(name)) { error.textContent = '请输入完整模型 ID，不含空白、控制字符或通配符，不以 - 开头（最多 200 字符）'; input.focus(); return false; }
      return name;
    } }],
  });
  context.dialog = false;
  if (!picked || !current()) return;
  chat.modelBtn.disabled = true;
  const owner = chat.modelDraftOwner(context);
  chat.notice.textContent = `正在按 ${picked} 重启 CLI 并恢复原会话…`;
  let result;
  try {
    result = await chat.api.restartAgent(context.run, { model: picked, target: context.identity, force: false, ...defaultSize() });
  } catch (error) {
    if (chat.sameSession(context)) chat.failedModelSwitch = { context, agent, model: picked };
    throw error;
  }
  if (chat.failedModelSwitch?.context.identity === context.identity) chat.failedModelSwitch = null;
  // Storage follows the original host/workspace/run/native session, even if
  // the user left that view. Only pane replacement/focus needs current().
  const draft = chat.handoffModelDraft(owner, result.terminal.id);
  if (!current()) return;
  // Capture after the await: typing while the server restarts stays a draft.
  chat.saveDraft();
  const pending = chat.pending;
  // A terminal-list refresh can detach the old pane while its pooled Chat owns
  // the retry. Preserve swap's pre-existing-pane guard only while it is visible.
  const oldVisible = allPanes().some(p => p.hostID === context.hostID && p.id === chat.p.id);
  const replaced = oldVisible ? swapTerminal(chat.p.id, result.terminal)
    : adoptTerminal(result.terminal, { placement: 'tab', focus: true });
  if (!replaced) throw Error('CLI 已恢复，请重新打开此 Agent 的聊天；草稿已保存在原窗格');
  const replacement = allPanes().find(p => p.hostID === context.hostID && p.id === result.terminal.id)?.chat;
  if (replacement) {
    replacement.resumedDraft = draft;
    replacement.pending = pending;
    replacement.notice.textContent = `已按 ${picked} 恢复原会话；等待 CLI 报告当前模型。${context.attachmentNotice || ''}`;
    replacement.setActive(true, true);
  }
  bus.emit('agents-changed');
}

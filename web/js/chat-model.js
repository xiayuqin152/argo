import { h, bus } from './util.js';
import { app } from './state.js';
import { activeHostID } from './host-client.js';
import { modal } from './ui.js';
import { allPanes, adoptTerminal, swapTerminal, defaultSize } from './terminals.js';
import { chatModelOptions, chatModelBlock, chatModelNameOK, mergeChatModelCandidates, modelSourceLabel } from './chat-model-model.js';

function mergeCandidatesFallback(catalog, tiers, agent, allowCatalog) {
  if (typeof mergeChatModelCandidates === 'function') {
    return mergeChatModelCandidates({ catalog, tiers, agent, allowCatalog });
  }
  if (!allowCatalog) return [];
  const out = [];
  const seen = new Set();
  for (const c of catalog?.candidates || []) {
    const id = typeof c === 'string' ? c : c?.id;
    if (!chatModelNameOK(id) || seen.has(id)) continue;
    seen.add(id);
    const label = typeof c === 'object' && typeof c?.label === 'string' ? c.label.trim() : '';
    out.push(typeof c === 'string'
      ? { id, sources: [] }
      : { id, ...(label && label !== id ? { label } : {}), sources: Array.isArray(c.sources) ? c.sources : [] });
  }
  if (agent) {
    for (const id of chatModelOptions(tiers, agent)) {
      if (seen.has(id)) continue;
      seen.add(id);
      out.push({ id, sources: ['tier'] });
    }
  }
  return out;
}

function sourceBadgeText(src) {
  if (typeof modelSourceLabel === 'function') return modelSourceLabel(src);
  const map = { observed: '当前', launch: '启动选择', tier: '档位', profile: '配置', settings: '设置', project_settings: '项目设置', codex_config: '配置', wrapper: '脚本', recent_local: '本地常用' };
  return map[src] || '';
}

function sameManualOwner(card, identity, source) {
  const owner = card?.session?.identity;
  return !!(identity?.session && !identity.run && identity.pid > 0 && identity.start && identity.started
    && owner && !owner.run && card.engine === identity.engine && card.session.engine === identity.engine
    && card.session.id === identity.session && source && card.session.source === source
    && ['engine', 'session', 'pid', 'start', 'started'].every(key => owner[key] === identity[key]));
}

// Fresh managed-run state for the model picker and idle wait. New hosts serve
// the tiny model-state projection so long sessions never download process and
// its embedded images; an unknown route (404/405/501 on older hosts) falls
// back to the full detail. Other failures are real and propagate.
async function readManagedState(chat, run) {
  const api = chat.api || {};
  if (typeof api.agentModelState === 'function') {
    try {
      return await api.agentModelState(run);
    } catch (err) {
      if (![404, 405, 501].includes(err?.status) || typeof api.agent !== 'function') throw err;
    }
  }
  if (typeof api.agent === 'function') return api.agent(run);
  return null;
}

async function waitForIdle(chat, current, managedRun, maxMs = 5000) {
  const deadline = Date.now() + maxMs;
  while (Date.now() < deadline) {
    if (!current()) return false;
    let cur = null, gone = false;
    if (managedRun) {
      if (typeof chat.api.agentModelState === 'function' || typeof chat.api.agent === 'function') {
        try { cur = await readManagedState(chat, managedRun); }
        catch (err) { if (err?.status === 404) gone = true; }
      } else {
        cur = app.agents.bound(chat.p.hostID).get(managedRun);
      }
    } else {
      cur = chat.p?.info?.unmanaged || null;
      if (!cur) gone = true;
    }
    if (gone || (cur && cur.state !== 'working')) return true;
    await new Promise(resolve => setTimeout(resolve, 250));
  }
  return false;
}

// Called by the Chat model button or /model. The API is pinned to this pane's
// host; late dialog/network results never replace a different workspace or session.
export async function switchChatModel(chat, context, retry = null, opts = null) {
  const current = () => activeHostID() === context.hostID && app.wsId === context.ws && chat.sameSession(context);
  if (!current()) return;
  const managedRun = context.run || '';
  const cardNow = managedRun
    ? app.agents.bound(context.hostID).get(managedRun)
    : (chat.p?.info?.unmanaged || null);
  const block = chatModelBlock(chat, cardNow);
  if (block) { chat.notice.textContent = block; return; }
  const failed = chat.failedModelSwitch;
  let retrying = false;
  const hasStateAPI = typeof chat.api.agentModelState === 'function' || typeof chat.api.agent === 'function';
  const detailPromise = managedRun && hasStateAPI
    ? readManagedState(chat, managedRun).catch(error => {
      // A failed relaunch can leave this run without a terminal/detail endpoint.
      // Retain only the explicit attempt on this exact identity. The server
      // still requires the persisted same-session user_restart verdict.
      if (error.status !== 404 || !failed || !chat.sameSession(failed.context) || failed.context.identity !== context.identity) throw error;
      retrying = true;
      return failed.agent;
    })
    : Promise.resolve(cardNow);
  const hasModelsAPI = typeof chat.api.terminalChatModels === 'function';
  const catalogPromise = hasModelsAPI
    ? chat.api.terminalChatModels(chat.p.id).catch(err => {
      if (err?.status === 404 || err?.status === 405 || err?.status === 501) return null;
      throw err;
    })
    : Promise.resolve(null);
  const tiersPromise = hasModelsAPI
    ? Promise.resolve(null)
    : (typeof chat.api.modelTiers === 'function' ? chat.api.modelTiers() : Promise.resolve({ tiers: [] }));
  let [agent, catalog, table] = await Promise.all([detailPromise, catalogPromise, tiersPromise]);
  if (!current()) return;
  if (!catalog && !table && typeof chat.api.modelTiers === 'function') {
    table = await chat.api.modelTiers();
    if (!current()) return;
  }
  const why = chatModelBlock(chat, agent || cardNow);
  if (why) { chat.notice.textContent = why; return; }

  const managed = !!managedRun;
  const launch = managed && !!agent && !!context.identity
    && agent.run === managedRun && agent.engine === context.identity.engine && agent.terminal === chat.p.id;
  const launchUnbound = managed && !!agent && !context.identity
    && agent.run === managedRun && agent.terminal === chat.p.id;
  const launchProven = launch || launchUnbound;
  const engine = context.identity?.engine
    || chat.unboundWritable?.engine
    || (launchProven ? agent.engine : '')
    || (!managed ? (catalog?.engine || cardNow?.engine || '') : '')
    || chat.p?.agent?.engine
    || '';
  const manualProven = !managed && (
    (cardNow && sameManualOwner(cardNow, context.identity, chat.source))
    || (!cardNow?.session && !!catalog?.current?.observed)
  );
  const observed = managed
    ? (launch && agent.id === context.identity.session ? (agent.usage?.model || catalog?.current?.observed || '') : '')
    : (manualProven ? (cardNow?.usage?.model || catalog?.current?.observed || '') : '');
  const selected = launchProven ? (agent?.modelSelection || catalog?.current?.selection || '') : '';
  const defaultCandidate = launchProven
    ? (catalog?.current?.default || agent?.defaultModel || '')
    : (!managed && (manualProven || !cardNow?.session)
      ? (catalog?.current?.default || cardNow?.defaultModel || '')
      : '');
  const defaultModel = defaultCandidate && chatModelNameOK(defaultCandidate) ? defaultCandidate : '';
  const showDefault = !!defaultModel && !observed && !selected;
  const effort = (launchProven || !managed) ? (agent?.effort || catalog?.current?.effort || cardNow?.effort || '') : '';
  const state = (managed ? (launchProven ? agent?.state : cardNow?.state) : cardNow?.state) || '';
  const canSwitchInPlace = (catalog?.canSwitchInPlace !== undefined ? !!catalog.canSwitchInPlace : engine === 'claude')
    && (managed || !!context.identity);
  const canRestartFresh = catalog?.canRestartFresh !== undefined ? !!catalog.canRestartFresh : (managed && engine === 'codex' && !context.identity);
  const allowCatalog = !managed || launchProven;
  const candidates = mergeCandidatesFallback(catalog, table?.tiers, launchProven ? agent : null, allowCatalog);
  const options = candidates.map(c => c.id);
  const profiles = managed && launchProven && Array.isArray(catalog?.profiles)
    ? catalog.profiles.filter(p => p && p.name && !p.current)
    : [];

  // An explicit retry keeps its choice even when the old CLI still has detail.
  // Opening the model button afresh starts from the current launch selection.
  const sameAttempt = retry && retry === chat.failedModelSwitch && chat.sameSession(retry.context) && retry.context.identity === context.identity;
  const prefill = typeof opts?.prefill === 'string' && opts.prefill.trim() ? opts.prefill.trim() : '';
  const initial = prefill || (retrying ? failed.model : (launchProven || !managed) && sameAttempt ? retry.model : selected || (!managed && engine === 'claude' ? observed : '') || (showDefault ? defaultModel : '') || '');

  const isClaude = engine === 'claude';
  const isCodex = engine === 'codex';
  const readOnlyPicker = (isCodex && !managed) || (isCodex && managed && state === 'waiting') || (isClaude && !managed && (!canSwitchInPlace || state === 'waiting'));

  const input = h('input.text', {
    type: 'text', spellcheck: 'false', value: initial, 'aria-label': '后续请求的模型', placeholder: '输入完整模型 ID',
    oninput: () => { if (select && input.value !== select.value) select.value = ''; },
  });
  const error = h('p.error-text', { role: 'alert' });
  const candidateLabel = (c) => (typeof c?.label === 'string' && c.label.trim() && c.label.trim() !== c.id ? c.label.trim() : '');
  const select = candidates.length
    ? h('select.text', { 'aria-label': '已配置的模型', onchange: (e) => { input.value = e.target.value; } },
      h('option', { value: '' }, '选择已配置模型，或在下方输入…'),
      ...candidates.map(c => {
        const lbl = candidateLabel(c);
        return h('option', { value: c.id }, lbl ? `${lbl} (${c.id})` : c.id);
      }))
    : null;
  if (select && initial && candidates.some((c) => c.id === initial)) select.value = initial;

  const validate = (action) => {
    const name = input.value.trim();
    if (!chatModelNameOK(name)) {
      error.textContent = '请输入完整模型 ID，不含空白、控制字符或通配符，不以 - 开头（最多 200 字符）';
      input.focus();
      return false;
    }
    return { action, model: name };
  };

  let defaultAction = 'restart';
  let descText = '';
  let buttons = [{ label: '取消', value: null }];
  if (isClaude && canSwitchInPlace) {
    if (state === 'working') {
      defaultAction = managed ? 'queue-slash' : 'interrupt-in-place';
      descText = managed
        ? '当前正在运行中。可排到本轮结束后通过 /model 原地切换，或先打断当前回合再原地切换（不重启进程、保留上下文与草稿）。'
        : '当前正在运行中。可先打断当前回合，再通过 /model 原地切换模型（不重启进程）。';
      buttons = managed
        ? [
          { label: '取消', value: null },
          { label: '打断并切换', onClick: () => validate('interrupt-in-place') },
          { label: '本轮结束后切换', primary: true, onClick: () => validate('queue-slash') },
        ]
        : [
          { label: '取消', value: null },
          { label: '打断并切换', primary: true, onClick: () => validate('interrupt-in-place') },
        ];
    } else if (state === 'waiting') {
      defaultAction = managed ? 'queue-slash' : 'open-terminal';
      descText = managed
        ? 'Agent 正在等你回答，可排到回答完成后通过 /model 原地切换模型（不重启进程）。'
        : 'Agent 正在等你回答；请先在终端完成回答，再切换模型。';
      buttons = managed
        ? [
          { label: '取消', value: null },
          { label: '回答后切换', primary: true, onClick: () => validate('queue-slash') },
        ]
        : [
          { label: '取消', value: null },
          { label: '切到终端操作', primary: true, onClick: () => ({ action: 'open-terminal' }) },
        ];
    } else {
      defaultAction = 'in-place';
      descText = '通过 /model 原地切换模型，不重启 CLI、保留历史和未发送草稿；后续请求使用所选模型。';
      buttons = [
        { label: '取消', value: null },
        { label: '切换模型', primary: true, onClick: () => validate('in-place') },
      ];
    }
  } else if (isCodex && managed) {
    if (state === 'working') {
      defaultAction = 'interrupt-restart';
      descText = 'Codex 正在运行中。切换模型将先打断当前回合，等待空闲后按所选模型重启并恢复同一个会话（保留历史与草稿）。';
      buttons = [
        { label: '取消', value: null },
        { label: '在终端打开 /model', onClick: () => ({ action: 'open-terminal-model' }) },
        { label: '打断并重启切换', primary: true, onClick: () => validate('interrupt-restart') },
      ];
    } else if (state === 'waiting') {
      defaultAction = 'open-terminal';
      descText = 'Codex 正在等你回答或审批。请先完成当前交互后再切换模型，或切到终端操作。';
      buttons = [
        { label: '取消', value: null },
        { label: '切到终端操作', primary: true, onClick: () => ({ action: 'open-terminal' }) },
      ];
    } else {
      defaultAction = canRestartFresh ? 'restart-fresh' : 'restart';
      descText = canRestartFresh
        ? '当前尚未开始首轮对话，将按所选模型直接重启 Codex（保留未发送草稿）。'
        : '空闲时重启 CLI，并恢复同一个会话。保留历史和未发送草稿，继续在当前主机运行；后续请求使用所选模型。';
      buttons = [
        { label: '取消', value: null },
        { label: '在终端打开 /model', onClick: () => ({ action: 'open-terminal-model' }) },
        { label: '按所选模型重启并恢复', primary: true, onClick: () => validate(defaultAction) },
      ];
    }
  } else {
    defaultAction = 'open-terminal-model';
    descText = isClaude
      ? '尚未绑定此手动启动 Claude 会话的原生身份，暂无法从 Chat 原地切换；可在终端内执行 /model 切换，下方列出本地检测到的候选模型供参考。'
      : '手动启动的 Codex 需在终端内执行 /model 切换；下方列出本地检测到的候选模型供参考。';
    buttons = [
      { label: '取消', value: null },
      { label: '在终端打开 /model', primary: true, onClick: () => ({ action: 'open-terminal-model' }) },
    ];
  }

  let modalCtl = null;
  const candidateChips = candidates.length
    ? h('div.chat-model-candidates', { role: 'group', 'aria-label': '本地候选模型' },
      ...candidates.map(c => {
        const badges = (c.sources || []).map(sourceBadgeText).filter(Boolean);
        const uniqueBadges = [...new Set(badges)];
        const lbl = candidateLabel(c);
        const labelNodes = [
          ...(lbl ? [h('span.chat-model-chip-label', lbl)] : []),
          h('span.chat-model-chip-id', c.id),
          ...uniqueBadges.map(b => h('span.chat-model-chip-src', b)),
        ];
        const title = lbl ? `${lbl} (${c.id})` : c.id;
        const current = !!initial && c.id === initial;
        if (readOnlyPicker) {
          return h('span.chat-model-chip', { dataset: { model: c.id, ...(current ? { current: 'true' } : {}) }, title }, ...labelNodes);
        }
        return h('button.btn.sm.chat-model-chip', {
          type: 'button',
          dataset: { model: c.id, ...(current ? { current: 'true' } : {}) },
          title,
          onclick: () => {
            input.value = c.id;
            if (select) select.value = options.includes(c.id) ? c.id : '';
            input.focus();
          },
        }, ...labelNodes);
      }))
    : null;

  const profileBusy = state === 'working' || state === 'waiting';
  const profileSection = profiles.length
    ? h('div.chat-model-profiles',
      h('small.chat-model-section-label', profileBusy ? '同目录兼容配置（空闲时可切换并保留会话）' : '同目录兼容配置（重启并保留会话）'),
      h('div.chat-model-profile-list',
        ...profiles.map(prof => h('button.btn.sm.chat-model-profile-btn', {
          type: 'button',
          disabled: profileBusy,
          title: profileBusy ? '请等当前回合结束或完成回答后再切换配置' : '',
          onclick: () => modalCtl?.close({ action: 'profile', profile: prof.name }),
        }, prof.name))))
    : null;

  const cliName = launchProven && agent?.profile
    ? agent.profile
    : (!managed && catalog?.profile ? catalog.profile : (context.identity?.engine || engine));
  const summaryLine = `CLI：${cliName} · 最近报告模型：${observed || '尚未报告'}${selected ? ` · 启动选择：${selected}` : ''}${showDefault ? ` · 默认配置模型：${defaultModel}` : ''}${effort ? ` · 推理强度：${effort}` : ''}`;

  // Keep one focus owner through loading, this dialog (including its discard
  // confirmation), and switch/restart. Decide before modal restores its opener.
  context.dialog = true;
  chat.modelBtn.disabled = false;
  const rawChoice = await modal({
    title: '切换此会话的模型',
    center: true,
    init: (ctl) => { modalCtl = ctl; ctl.box.classList.add('chat-model-dialog'); },
    focusScope: context.focusDialogs,
    canRestoreFocus: prev => prev !== document.body && current() && chat.active && !document.hidden && !!context.restoreFocus?.ownsFocus?.(),
    body: h('div',
      h('p', summaryLine),
      retrying ? h('p', `上次按 ${failed.model} 恢复失败，原 CLI 已结束。本次将重试恢复同一个原生会话；服务端会重新核验会话和结束原因。`) : null,
      h('p', descText),
      h('p', '候选来自本地配置与模型档位；也可明确输入模型 ID。CLI 与账户会在后续请求中校验可用性。'),
      !readOnlyPicker && select ? select : null,
      candidateChips,
      !readOnlyPicker ? h('label', '后续请求的模型', input) : null,
      !readOnlyPicker ? error : null,
      profileSection),
    buttons,
  });
  context.dialog = false;
  if (!rawChoice || !current()) return;

  const choice = typeof rawChoice === 'string' ? { action: defaultAction, model: rawChoice } : rawChoice;
  const picked = choice.model || '';

  if (choice.action === 'open-terminal') {
    chat.setActive?.(false, true);
    return;
  }

  if (choice.action === 'open-terminal-model') {
    chat.setActive?.(false, true);
    if (managed && typeof chat.api.enqueue === 'function') {
      chat.api.enqueue(managedRun, { text: '/model', submit: true, source: 'model', when: 'auto', ...(context.identity ? { target: context.identity } : {}) }).catch(() => {});
    } else {
      import('./delivery.js')
        .then(({ deliver }) => deliver({ terminal: chat.p.id, hostID: context.hostID, target: context.identity || null, text: '/model', submit: true, source: 'model', when: 'auto', focus: false, notify: false }))
        .catch(() => {});
    }
    return;
  }

  if (choice.action === 'queue-slash') {
    chat.modelBtn.disabled = true;
    const when = state === 'waiting' ? 'queue' : 'auto';
    chat.notice.textContent = state === 'waiting'
      ? `正在将 /model ${picked} 排到回答后执行…`
      : `正在将 /model ${picked} 排到本轮结束后执行…`;
    const res = await chat.api.enqueue(managedRun, {
      text: `/model ${picked}`,
      submit: true,
      source: 'model',
      when,
      ...(context.identity ? { target: context.identity } : {}),
    });
    if (!current()) return;
    if (res?.queue && typeof chat.applyQueueView === 'function') chat.applyQueueView(res.queue, { syncBadge: true });
    chat.notice.textContent = res?.unknown
      ? '切换指令接收状态未知，请查看队列或终端'
      : (state === 'waiting' ? `已排入队列：回答完成后将切换为 ${picked}` : `已排入队列：本轮结束后将切换为 ${picked}`);
    bus.emit('agents-changed');
    chat.poll?.();
    return;
  }

  const runInPlaceSwitch = async () => {
    chat.modelBtn.disabled = true;
    chat.notice.textContent = `正在将模型原地切换为 ${picked}…`;
    let res;
    try {
      if (managed) {
        res = await chat.api.switchModel(managedRun, picked, {
          resume: false,
          ...(context.identity ? { target: context.identity } : {}),
        });
      } else {
        res = await chat.api.terminalModel(chat.p.id, {
          model: picked,
          ...(context.identity ? { target: context.identity } : {}),
        });
      }
    } catch (err) {
      if (chat.sameSession(context)) chat.failedModelSwitch = { context, agent: agent || cardNow, model: picked };
      throw err;
    }
    if (!current()) return;
    if (res?.switched === false) {
      chat.notice.textContent = res.message
        ? `模型未切换：${res.message}`
        : `未能确认切换到 ${picked}，请检查终端输出`;
      if (isClaude) chat.showTerminalDialogCard?.({ message: res.message || `请在下方确认或取消切换到 ${picked}` });
      return;
    }
    if (chat.failedModelSwitch?.context.identity === context.identity) chat.failedModelSwitch = null;
    chat.notice.textContent = `已将模型切换为 ${res?.model || picked}${res?.message ? `（${res.message}）` : ''}；后续请求生效。${context.attachmentNotice || ''}`;
    bus.emit('agents-changed');
    chat.poll?.();
  };

  if (choice.action === 'interrupt-in-place') {
    chat.modelBtn.disabled = true;
    chat.notice.textContent = `正在打断当前回合以切换为 ${picked}…`;
    if (managed) await chat.api.interruptAgent(managedRun);
    else await chat.api.interruptTerminal(chat.p.id, context.identity);
    const idle = await waitForIdle(chat, current, managedRun, 5000);
    if (!current()) return;
    if (!idle) throw Error('CLI 仍在停止中，请稍后重试切换模型');
    await runInPlaceSwitch();
    return;
  }

  if (choice.action === 'in-place') {
    await runInPlaceSwitch();
    return;
  }

  const runRestart = async (restartBody, labelText, doneNotice) => {
    chat.modelBtn.disabled = true;
    const owner = chat.modelDraftOwner(context);
    chat.notice.textContent = labelText;
    let result;
    try {
      result = await chat.api.restartAgent(managedRun, restartBody);
    } catch (err) {
      if (chat.sameSession(context) && picked) chat.failedModelSwitch = { context, agent, model: picked };
      throw err;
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
      replacement.notice.textContent = `${doneNotice}${context.attachmentNotice || ''}`;
      replacement.setActive(true, true);
    }
    bus.emit('agents-changed');
  };

  if (choice.action === 'profile') {
    await runRestart(
      { profile: choice.profile, force: false, ...defaultSize() },
      `正在切换到配置「${choice.profile}」并恢复原会话…`,
      `已切换到配置「${choice.profile}」并恢复原会话；等待 CLI 报告当前模型。`,
    );
    return;
  }

  if (choice.action === 'interrupt-restart') {
    chat.modelBtn.disabled = true;
    chat.notice.textContent = `正在打断 Codex 当前回合以重启切换为 ${picked}…`;
    await chat.api.interruptAgent(managedRun);
    const idle = await waitForIdle(chat, current, managedRun, 5000);
    if (!current()) return;
    if (!idle) throw Error('Codex 仍在停止中，请稍后重试切换模型');
  }

  const isFresh = choice.action === 'restart-fresh' || (canRestartFresh && !context.identity);
  await runRestart(
    {
      model: picked,
      ...(isFresh ? { fresh: true } : { target: context.identity }),
      force: false,
      ...defaultSize(),
    },
    isFresh ? `正在按 ${picked} 重启 CLI…` : `正在按 ${picked} 重启 CLI 并恢复原会话…`,
    isFresh ? `已按 ${picked} 重启 CLI；等待 CLI 报告当前模型。` : `已按 ${picked} 恢复原会话；等待 CLI 报告当前模型。`,
  );
}

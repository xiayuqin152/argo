import { activeHostID } from './host-client.js';
import { beginNavigation } from './navigation.js';
// Fork a working agent into another one with its context (docs/api.md
// v1.20). Entries: the 「分叉」 button in an agent pane's title bar, the command
// palette (command forkAgent) and the agent team drawer. No default shortcut:
// ⌃⌘F belongs to the Mac menu's 「进入全屏幕」 (BH2-05). The dialog takes an
// instruction (may be empty), the CLI (default:
// the source's), where the new terminal goes and a read-only switch; loomd
// does the fork and types the instruction in once the new CLI is ready. Forks
// show under their source in the sidebar and the drawer; forks an agent
// started itself (`loomd agent fork`) are put next to their source here.
import { h, icon, bus, store, cliLogo, cliLabel, isMac, modKey, asset, ensureStylesheet, debounce } from './util.js';
import { apiFor } from './api.js';
import { app, focusRef, stillFocused } from './state.js';
import { HostScopedSet } from './host-client.js';
import { storageSlot } from './host-storage.js';
import { formatTokens } from './usage.js';
import { webSearchHint } from './websearch-model.js';
// FT34-01: a source whose CLI exited forks too, and a history session's
// 「换 CLI 接着做…」 opens the same dialog. FT36-02: on the same engine the
// dialog chooses the whole context or a new session with the summary; the
// drawer's 「精简重开…」 opens it on the summary for a long session.
import { register } from './commands.js';
import { modal, toast, toastError } from './ui.js';
import { showError } from './error-detail.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import * as term from './terminals.js';
import { openDrawer, drawerExtras, drawerSections, drawerRelated } from './agents.js';
import { groupProfiles, defaultTarget, otherTarget, contextChoices, slimWorthy, previewQuery, previewSummary, handOffOffered, modeLabel, forkBody, pushRecent, forkLabel, forksOf, pushAsked, retryBody, PLACEMENTS, CONTEXT_NOTE, HANDOFF_CONTEXTS } from './fork-model.js';

const searchSuffix = (p) => { const hint = webSearchHint(p, app.settings.webSearchHint); return hint ? ' · ' + hint : ''; };

// The CLIs forked to last, under the dialog's host even when the fork returns
// after a host switch.
const RECENT_KEY = (hostID) => storageSlot('loom.fork.recent', hostID);
// UD-09: each fork's request, for 「用同样的上下文重试」 (fork-model.js
// pushAsked). Local to this browser: a fork made elsewhere retries without
// its instruction. Filed under the host the fork began on, not the one
// focused when the reply lands (a host switch while the request runs).
const ASKED_KEY = (hostID) => storageSlot('loom.fork.asked', hostID);
const remember = (hostID, run, body) => store.set(ASKED_KEY(hostID), pushAsked(store.get(ASKED_KEY(hostID), []), run, body));
const MODE_HINT = {
  native: '同引擎原生分叉：新会话带着源会话的全部上下文，源 Agent 继续运行，不受影响。',
  handoff: '换 CLI 接着做：交接文本包含最新指令、最后一次回复和原会话记录路径，由接手 Agent 按需读取，以当前工作区为准。',
  slim: '开新会话接着做：从最新指令和进展开始，原会话记录按需读取，以当前工作区为准。',
};

// The agent to fork: the most recently focused agent terminal of the current
// context, its CLI exited or not (FT34-01).
function currentRun() {
  for (const t of term.contextTerminals(app.ui.ctx)) {
    if (!t.agent) continue;
    const run = term.paneOf(t.id)?.agent?.run;
    if (run) return run;
  }
  return null;
}

// openForkDialog forks a run; mode 'handoff' preselects the summary (精简重开).
export async function openForkDialog(run = currentRun(), { mode = '', target = null, source = null, waitClose = true, valid = () => true, intent = beginNavigation() } = {}) {
  ensureStylesheet('fork', asset('/css/fork.css'));
  const focus = focusRef();
  if (!intent() || !valid()) return false;
  if (target && (!stillFocused({ hostID: target.hostID, wsID: target.ws }) || target.run !== run)) return false;
  const sourceHostID = target ? target.hostID : (source?.hostID || focus.hostID);
  const readSource = () => {
    if (target) return app.agentsByWs.bound(target.hostID).get(target.ws)?.find((a) => a.run === run);
    if (!run) return null;
    if (source) {
      const targetWs = source.ws || focus.wsID;
      const inFocus = sourceHostID === focus.hostID && targetWs === focus.wsID ? app.agents.get(run) : null;
      if (inFocus) return inFocus;
      const listed = app.agentsByWs.bound(sourceHostID).get(targetWs)?.find((a) => a.run === run);
      if (listed) return listed;
      const pane = source.terminal ? term.paneOf(source.terminal, sourceHostID) : null;
      if (pane && !pane.released && pane.agent?.run === run && (!source.ws || pane.ws === source.ws)) {
        return {
          run,
          ws: pane.ws,
          terminal: pane.id,
          hostID: sourceHostID,
          title: pane.label?.() || '',
          engine: pane.agent.engine,
          profile: pane.agent.profile,
        };
      }
      return null;
    }
    return app.agents.get(run);
  };
  const a = readSource();
  if (!a) { toast(run ? '这个 Agent 已经不在了' : '当前上下文没有可分叉的 Agent', 'warn'); return false; }
  if (target && (a.hostID !== target.hostID || a.ws !== target.ws || a.terminal !== target.terminal)) {
    toast('Agent 的工作区或终端已改变，请重新打开提示', 'warn'); return false;
  }
  const sourceWs = a.ws, sourceTerminal = a.terminal;
  const validSource = () => {
    if (!intent() || !valid() || !stillFocused(focus)) return false;
    const fresh = readSource();
    if (!fresh) { toast('这个 Agent 已经不在了', 'warn'); return false; }
    if (fresh.run !== run || fresh.ws !== sourceWs || fresh.terminal !== sourceTerminal || (fresh.hostID && fresh.hostID !== sourceHostID)) {
      toast('Agent 的工作区或终端已改变，请重新打开提示', 'warn'); return false;
    }
    return true;
  };
  const hostApi = apiFor(sourceHostID);
  const placed = placedAll.bound(sourceHostID);
  const exited = term.paneOf(a.terminal, sourceHostID)?.info?.alive === false;
  return forkDialog({
    hostID: sourceHostID,
    validSource, intent, waitClose,
    title: a.title || cliLabel(a.profile), engine: a.engine, profile: a.profile, mode, placement: true, draftId: a.run,
    context: a.usage?.context,
    note: exited ? '源 Agent 的 CLI 已退出，已保存的原会话记录仍可只读参考。' : '',
    preview: (q, signal) => hostApi.agentHandoff(a.run, q, signal), handOff: true,
    send: async (body) => {
      // Record the workspace before the request. A reply that returns after a
      // switch belongs to the old workspace: it is dropped there and that
      // workspace's next list read shows the fork. The same workspace (A→B→A)
      // keeps it; adoptTerminal focuses a fork already shown instead of adding
      // a second pane.
      const res = await hostApi.forkAgent(a.run, body);
      remember(sourceHostID, res.agent?.run, body); // UD-09: what 「重试」 sends again
      const onSourceWs = stillFocused({ hostID: sourceHostID, wsID: sourceWs });
      if (!onSourceWs && !stillFocused(focus)) return;
      if (onSourceWs) {
        placed.add(res.id);
        term.adoptTerminal(res, { nextTo: res.fork?.sourceTerminal || a.terminal, placement: res.fork?.placement || body.placement, focus: false });
      }
      if (focusRef().hostID === sourceHostID) bus.emit('agents-changed');
      toast(`已分叉到 ${cliLabel(res.agent?.profile || body.cli)}（${modeLabel(res.fork?.mode)}）${res.fork?.message ? '，就绪后自动发送指令' : ''}${res.fork?.handedOff ? '；原 Agent 已标为已交接' : ''}`);
      if (res.fork?.handOffError) retryHandOff(a.run, res.agent?.run, res.fork.handOffError, sourceHostID);
    },
  });
}

// The fork runs; only the mark on its source failed (FT34-04).
async function retryHandOff(run, to, error, hostID = activeHostID()) {
  const hostApi = apiFor(hostID);
  const originHost = activeHostID();
  let hostSwitched = false;
  const offHost = typeof bus?.on === 'function' ? bus.on('host', () => { hostSwitched = true; }) : null;
  try {
    for (let msg = error; ;) {
      if (hostSwitched || activeHostID() !== originHost) return;
      const again = await modal({ title: '原 Agent 未能标为已交接', center: true, body: h('p', msg), buttons: [{ label: '不用了', value: false }, { label: '重试', primary: true, value: true }] });
      if (!again || !to || hostSwitched || activeHostID() !== originHost) return;
      try {
        await hostApi.markHanded(run, to);
        if (activeHostID() === hostID) bus.emit('agents-changed');
        toast('原 Agent 已标为已交接');
        return;
      } catch (e) {
        msg = '未能标为已交接：' + e.message;
        if (hostSwitched || activeHostID() !== originHost) { toast(msg, 'err'); return; }
      }
    }
  } finally {
    offHost?.();
  }
}

// openSessionFork is 「换 CLI 接着做…」 on a history session (FT34-01): the
// same dialog; another CLI gets a handoff text made from the transcript.
// launch(body) starts it (sessions.js owns the history request and panes).
export function openSessionFork(s, launch, ws = app.wsId) {
  ensureStylesheet('fork', asset('/css/fork.css'));
  const hostApi = apiFor(activeHostID());
  return forkDialog({ title: s.title || s.id, engine: s.engine, profile: '', other: true, launch, draftId: `session:${s.engine}:${s.id}${s.source ? ':' + s.source : ''}`,
    preview: (q, signal) => hostApi.sessionHandoff(s.id, { ws, engine: s.engine, source: s.source }, q, signal) });
}

let open = false;
async function forkDialog(src) {
  const focus = focusRef();
  const hostID = src.hostID || focus.hostID;
  const intent = src.intent || beginNavigation();
  const current = () => intent() && stillFocused(focus);
  const hostApi = apiFor(hostID);
  if (open) return true;
  let profiles = hostID === focus.hostID ? app.profiles : [];
  if (!profiles.length) {
    try {
      profiles = await hostApi.profiles();
      if (!current()) return false;
      if (hostID === focus.hostID) app.profiles = profiles;
    } catch (e) { if (current()) toastError('读取 Agent 配置失败：', e); return false; }
  }
  if (!current() || src.validSource && !src.validSource()) return false;
  const recent = store.get(RECENT_KEY(hostID), []);
  const groups = groupProfiles(profiles, { sourceEngine: src.engine, recent });
  const prompt = h('textarea.text.fork-prompt', { id: 'fork-prompt', rows: '3', spellcheck: 'false', placeholder: `输入分叉任务（可空；Enter 换行，${modKey}Enter 提交）` });
  const cli = h('select.text.fork-cli', { id: 'fork-cli' });
  for (const g of groups) {
    cli.append(h('optgroup', { label: g.label }, ...g.items.map((i) => h('option', { value: i.profile.name, disabled: !i.available || undefined, dataset: { mode: i.mode } },
      `${cliLabel(i.profile.name)} · ${modeLabel(i.mode)}${i.profile.name === src.profile ? '（同源）' : ''}${i.available ? searchSuffix(i.profile) : '（不可用）'}`))));
  }
  cli.value = src.other ? otherTarget(groups) : defaultTarget(groups, src.profile);
  // FT36-02: the same engine chooses between the whole context and a summary.
  let ctxMode = src.mode === 'handoff' ? 'handoff' : 'native';
  const ctxGroup = h('div.fork-ctx', { role: 'radiogroup', 'aria-label': '上下文' });
  const ctxNote = h('span.hint.fork-ctx-note', src.context ? `原会话上下文约 ${formatTokens(src.context)} token；聚焦交接只携带最新状态，缺少细节时再读原记录。` : '');
  const mode = h('p.hint.fork-mode', { id: 'fork-mode', 'aria-live': 'polite' });
  const target = () => profiles.find((x) => x.name === cli.value);
  const chosenMode = () => (contextChoices(src.engine, target()).length ? ctxMode : 'handoff');
  const showMode = () => {
    const choices = contextChoices(src.engine, target());
    ctxGroup.replaceChildren(...choices.map((c) => h('label.fork-ctx-opt',
      h('input', { type: 'radio', name: 'fork-ctx', value: c.value, checked: c.value === ctxMode || undefined, onchange: () => { ctxMode = c.value; refresh(); } }), c.label)));
    ctxGroup.hidden = !choices.length;
    ctxNote.hidden = !choices.length || ctxMode !== 'handoff' || !ctxNote.textContent;
    const m = chosenMode();
    mode.dataset.mode = m;
    mode.textContent = m === 'handoff' && choices.length ? MODE_HINT.slim : MODE_HINT[m];
  };
  // The same context choice drives both preview and the first message.
  // The saved provider session stays read-only in either mode.
  let handoffContext = 'focused';
  const contextHint = h('p.hint.fork-context-hint', { 'aria-live': 'polite' }, '正在读取原会话记录…');
  const contextInputs = HANDOFF_CONTEXTS.map((c) => h('input', {
    type: 'radio', name: 'fork-handoff-context', value: c.value, checked: c.value === handoffContext || undefined,
    disabled: c.value === 'full' || undefined,
    onchange: () => { handoffContext = c.value; loadPreview(); },
  }));
  const handoffContexts = h('div.fork-handoff-context',
    h('div.fork-handoff-choices', { role: 'radiogroup', 'aria-label': '交接方式' }, ...HANDOFF_CONTEXTS.map((c, i) => h('label.fork-ctx-opt', contextInputs[i], c.label))),
    contextHint);
  const pvSummary = h('summary', previewSummary(null));
  const pvText = h('pre.fork-pv-text', { tabindex: '0', 'aria-label': '交接内容' });
  const preview = h('details.fork-preview', { hidden: true }, pvSummary, pvText);
  let pvCtl = null;
  const loadPreview = debounce(async () => {
    if (!src.preview || chosenMode() !== 'handoff') return;
    pvCtl?.abort();
    const c = pvCtl = new AbortController();
    try {
      const v = await src.preview(previewQuery({ context: handoffContext }), c.signal);
      if (c !== pvCtl) return;
      pvSummary.textContent = previewSummary(v.chars);
      contextInputs[1].disabled = !v.hasTranscript;
      contextHint.textContent = v.hasTranscript ? '默认从最新状态继续，缺少细节再读原 session；也可先读完整记录。原会话保持只读。' : '未找到已保存的会话记录，聚焦交接会提供最新状态和有限的近期终端片段。';
      pvText.textContent = v.text;
    } catch (e) { if (e?.name !== 'AbortError' && c === pvCtl) { pvSummary.textContent = '交接内容 · 预览读取失败：' + e.message; contextHint.textContent = '原会话记录读取失败：' + e.message; } }
  }, 150);
  // FT34-04: after a writable handoff, the source can be marked as handed.
  let handOff = false;
  const handGroup = h('div.fork-hand', { role: 'radiogroup', 'aria-label': '交接后，原 Agent' }, h('span.fork-hand-label', '交接后，原 Agent：'),
    ...[['keep', '保持不动'], ['handed', '标为已交接']].map(([v, label]) => h('label.fork-ctx-opt',
      h('input', { type: 'radio', name: 'fork-hand', value: v, checked: (v === 'handed') === handOff || undefined, onchange: () => { handOff = v === 'handed'; } }), label)));
  const refresh = () => {
    showMode();
    const m = chosenMode();
    preview.hidden = !src.preview || m !== 'handoff';
    handoffContexts.hidden = preview.hidden;
    handGroup.hidden = !src.handOff || !handOffOffered(m, roBox.checked);
    if (!preview.hidden) loadPreview();
  };
  cli.addEventListener('change', refresh);
  const placement = h('select.text.fork-place', { id: 'fork-place' }, ...PLACEMENTS.map((p) => h('option', { value: p.value }, p.label)));
  placement.value = 'right';
  // A native check box (role=switch): the dialog's draft keeps and restores it
  // with the instruction (BG171-01). Enter toggles too, as before.
  const roBox = h('input.sr-only', { type: 'checkbox', role: 'switch', id: 'fork-ro', 'aria-label': '只读调查，不修改文件' });
  const ro = h('label.switch.fork-ro', { for: 'fork-ro', title: '在指令前加「只读调查，不修改文件」' }, roBox, h('span.knob'), '只读（只调查，不修改文件）');
  roBox.addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); e.stopPropagation(); roBox.click(); } });
  // The hand-off choice follows the read-only switch (FT34-04).
  roBox.addEventListener('change', refresh);
  refresh();
  const err = h('div.error-text', { role: 'alert' });
  // Multi-line instruction: plain Enter inserts a newline; Mod+Enter or the
  // explicit 「分叉」 button submits. An IME candidate Enter never submits.
  const promptIme = createImeGuard();
  bindImeGuard(prompt, promptIme);
  prompt.addEventListener('keydown', (e) => {
    if (promptIme.ownsKeyDown(e)) return;
    if (e.key !== 'Enter') return;
    const mod = isMac ? e.metaKey : e.ctrlKey;
    if (mod && !e.shiftKey) { e.preventDefault(); prompt.closest('.dialog')?.querySelector('footer .btn.primary')?.click(); }
  });
  let busy = false;
  const submit = async () => {
    if (busy) return false;
    let body;
    try { body = forkBody({ prompt: prompt.value, cli: cli.value, placement: placement.value, readonly: roBox.checked, mode: chosenMode(), handoff: { context: handoffContext }, handOff: src.handOff && handOff }); } catch (e) { showError(err, e); return false; }
    if (!body.cli) { err.textContent = '没有可用的 CLI'; return false; }
    busy = true; err.textContent = '正在分叉…';
    try {
      await (src.send || src.launch)(body);
      store.set(RECENT_KEY(hostID), pushRecent(recent, body.cli));
      return true;
    } catch (e) { showError(err, e, '分叉失败：'); busy = false; return false; }
  };
  open = true;
  const modalDone = modal({
    title: `${src.other ? '换 CLI 接着做' : '分叉'}「${src.title}」`, center: true, draftKey: 'fork:' + src.draftId, // a draft belongs to its source
    body: h('div.fork-dialog',
      h('div.form-row', h('label', { for: 'fork-prompt' }, '新指令'), prompt,
        h('p.hint.fork-submit-hint', `Enter 换行；${modKey}Enter 或「分叉」提交；Esc 取消。`)),
      h('div.fork-cols' + (src.placement ? '' : '.one'),
        h('div.form-row', h('label', { for: 'fork-cli' }, '用什么 Agent'), cli),
        src.placement ? h('div.form-row', h('label', { for: 'fork-place' }, '位置'), placement) : null),
      ctxGroup, ctxNote,
      mode,
      handoffContexts,
      preview,
      h('div.form-row', ro),
      handGroup,
      src.note ? h('p.hint.fork-exited', src.note) : null,
      h('p.hint.fork-note', CONTEXT_NOTE, '；源 Agent 正在执行的那一步不会带过去。'),
      err),
    buttons: [{ label: '取消', value: null }, { label: '分叉', primary: true, onClick: submit }],
    init: () => setTimeout(() => prompt.focus(), 0),
  }).finally(() => { open = false; loadPreview.cancel?.(); pvCtl?.abort(); });
  if (src.waitClose === false) return true;
  await modalDone;
  return true;
}

// FT21-02: main.js routes stopped-continuation actions through attention
// navigation before opening this dialog with its validated source identity.

// UD-09 「用同样的上下文重试」 for a fork that ended before its first reply
// (card.earlyEnd): fork the same source again with the same request, put the
// new terminal next to the failed one and close the failed one. No automatic
// retry; a source that is gone fails with loomd's own message. button, the
// row's 「重试」, says it is under way (the handoff text takes a moment).
let retrying = false;
export async function retryFork(card, button = null) {
  const focus = focusRef();
  const hostApi = apiFor(focus.hostID);
  const src = card?.fork?.run;
  if (!src || retrying) return;
  const failed = { run: card.run, ws: card.ws, terminal: card.terminal };
  retrying = true;
  if (button) { button.disabled = true; button.textContent = '重试中…'; }
  const { body, saved } = retryBody(store.get(ASKED_KEY(focus.hostID), []), card);
  try {
    const res = await hostApi.forkAgent(src, body);
    // UD-09: persist the resent instruction unconditionally, exactly like the
    // main fork path (remember before the stillFocused check). A host/ws
    // switch while the request ran must not drop it: the fork was already
    // created on the source host, and remember writes only that host's
    // localStorage slot (focus.hostID) — it touches no page node.
    remember(focus.hostID, res.agent?.run, body);
    // A host/ws switch while the request ran must not place the fork or close
    // the old terminal on the page the user moved to (N5/host isolation).
    if (!stillFocused(focus)) return;
    if (app.wsId === failed.ws) {
      // placed is per host (the dialog and the auto-place loop bind it the
      // same way); the old module-level Set was removed in the host split.
      placedAll.bound(focus.hostID).add(res.id);
      const here = term.paneOf(failed.terminal, focus.hostID);
      term.adoptTerminal(res, { nextTo: here ? failed.terminal : res.fork?.sourceTerminal, placement: here ? 'right' : res.fork?.placement || body.placement, focus: false });
    }
    // The old card can outlive its CLI: its terminal may now be a shell with
    // new user work. Recheck that exact run and terminal on the source host
    // before closing it, and wait for the close instead of a pane-found bool.
    let closed = false, closeError = null;
    try { closed = await term.endTerminal(failed.terminal, { hostID: focus.hostID, failedFork: failed }); }
    catch (e) { closeError = e; }
    if (!stillFocused(focus)) return;
    bus.emit('agents-changed');
    const message = `已重新分叉到 ${cliLabel(res.agent?.profile || body.cli)}${saved ? '' : '（原指令不在这台浏览器上，没有带上）'}`;
    if (closeError) toastError(message + '；关闭旧终端失败：', closeError);
    else toast(message + (closed ? '' : '；旧终端未自动关闭'), !closed || !saved ? 'warn' : '');
  } catch (e) {
    toastError('重试分叉失败：', e);
  } finally {
    retrying = false;
    if (button) { button.disabled = false; button.textContent = '重试'; }
  }
}
bus.on('fork-retry', ({ card, button } = {}) => retryFork(card, button));
// FT44-03: the composer's 「精简重开…」 (delivery.js does not import this module).
bus.on('fork-open', ({ run, mode, source } = {}) => openForkDialog(run, { mode, source }));

register('forkAgent', { title: '分叉 Agent…', run: () => openForkDialog(), icon: 'branch', category: 'Agent', enabled: () => !!app.ui.ctx });

// title-bar button of agent panes
const forkBtns = new WeakMap(); // pane -> button
function paintForkBtn(pane) {
  const btn = forkBtns.get(pane);
  if (btn) btn.hidden = !pane.agent;
}
term.paneActions.push((pane) => {
  if (!pane.agent) return null;
  const btn = h('button.icon-btn.fork-btn', {
    type: 'button', title: '分叉：带上下文开另一个 Agent', 'aria-label': '分叉 Agent',
    onclick: () => {
      const run = pane.agent?.run;
      if (run) openForkDialog(run, { source: { hostID: pane.hostID, ws: pane.ws, terminal: pane.id } });
    },
  }, icon('branch'));
  forkBtns.set(pane, btn);
  pane.onHeadUpdate?.(() => paintForkBtn(pane));
  paintForkBtn(pane);
  return btn;
});
bus.on('terminals-changed', () => { for (const p of term.allPanes()) if (forkBtns.has(p)) paintForkBtn(p); });

// drawer: the button, where this agent came from, and its forks
drawerExtras.push((a) => {
  ensureStylesheet('fork', asset('/css/fork.css'));
  return h('button.btn.sm.fork-drawer-btn', { type: 'button', title: '带上下文开另一个 Agent', onclick: () => openForkDialog(a.run) }, icon('branch'), '分叉…');
});
// FT36-02: a long session restarts on the same CLI with only the summary.
drawerExtras.push((a) => (slimWorthy(a.usage) ? h('button.btn.sm.fork-slim-btn', {
  type: 'button', title: '上下文已很长：用同一个 CLI 开新会话，原记录按需读取', onclick: () => openForkDialog(a.run, { mode: 'handoff' }),
}, '精简重开…') : null));
drawerRelated.push((a) => [a.fork?.run, ...forksOf(app.agents.values(), a.run).map((k) => k.run)]);
drawerSections.push((a) => {
  const kids = forksOf(app.agents.values(), a.run);
  if (!a.fork && !kids.length) return null;
  ensureStylesheet('fork', asset('/css/fork.css'));
  const box = h('div.fork-sec');
  if (a.fork) {
    const src = app.agents.get(a.fork.run);
    box.append(h('div.list-row.fork-src', {
      tabindex: '0', role: 'button', dataset: { key: 'fork-src' }, title: src ? '查看源 Agent' : '源 Agent 已结束',
      onclick: () => { if (src) openDrawer(src.run); }, onkeydown: (e) => { if ((e.key === 'Enter' || e.key === ' ') && src) { e.preventDefault(); openDrawer(src.run); } },
    }, icon('branch'), h('span.nm', forkLabel(a.fork.title))));
  }
  if (kids.length) {
    box.append(h('div.sec', '分叉', h('span.count-pill', String(kids.length))));
    const list = h('div.agent-list', { role: 'list', 'aria-label': '分叉出的 Agent' });
    for (const k of kids) {
      list.append(h('div.list-row', {
        role: 'listitem', tabindex: '0', dataset: { key: 'fork:' + k.run }, title: '查看这个分叉', onclick: () => openDrawer(k.run),
        onkeydown: (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); openDrawer(k.run); } },
      }, cliLogo(k.profile), h('span.nm', k.title || cliLabel(k.profile)), h('span.sub', forkLabel(k.fork.title))));
    }
    box.append(list);
  }
  return box;
});

// A fork made elsewhere (`loomd agent fork`) shows up in the agent list
// before the page knows its terminal: put it right of its source. The page's
// own forks are placed by the dialog (placed); a short delay lets that win.
const placedAll = new HostScopedSet();
const waitingAll = new HostScopedSet();
bus.on('agents', (d) => {
  if (d?.wsID && d.wsID !== app.wsId) return;
  const focus = focusRef();
  const placed = placedAll.bound(focus.hostID), waiting = waitingAll.bound(focus.hostID);
  for (const a of app.agents.values()) {
    if (!a.fork || placed.has(a.terminal) || waiting.has(a.terminal) || term.paneOf(a.terminal)) continue;
    waiting.add(a.terminal);
    setTimeout(async () => {
      waiting.delete(a.terminal);
      if (!stillFocused(focus)) return; // the page moved to another host during the delay
      if (placed.has(a.terminal) || term.paneOf(a.terminal) || !app.agents.has(a.run)) return;
      placed.add(a.terminal);
      try {
        // A switch while the request runs: the fork belongs to the place it
        // was found in; that workspace reads it from the list next time.
        const info = await apiFor(focus.hostID).terminal(a.terminal);
        if (!stillFocused(focus)) { placed.delete(a.terminal); return; }
        term.adoptTerminal(info, { nextTo: app.agents.get(a.fork.run)?.terminal, placement: 'right', focus: false });
      } catch { placed.delete(a.terminal); }
    }, 1500);
  }
});

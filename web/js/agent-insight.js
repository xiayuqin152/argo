// Agent insight in the session pane (decisions in agent-insight-model.js):
//   FT68-01 「状态钩子失败，状态可能不准」 when the run's own Argo hook keeps
//           failing, with 「重启这个 Agent（保留会话）」: its terminal is closed
//           and the same run/session restarted (POST /api/agents/{run}/
//           restart) in the old pane's place, so the new process gets the
//           current hooks. The user's own failing hooks are only counted.
//   FT70-03 「交回的结果」 of an ended member (D77): its last reply, folded to
//           20 lines, with 「复制」 and 「引用到输入框」 (the lead's draft).
import { h, icon, bus } from './util.js';
import { apiFor } from './api.js';
import { app, focusRef, stillFocused } from './state.js';
import { toast, confirmDialog, toastError } from './ui.js';
import { copyText } from './clipboard.js';
import { sessionNotices, memberResults, memberExtras, memberOrder, memberGroups, saidNode, foldText } from './agents.js';
import { paneOf, focusTerminal, swapTerminal, adoptTerminal, defaultSize } from './terminals.js';
import { draftInsert } from './delivery.js';
import { whenText } from './time-text.js';
import { restartAgent } from './restart.js';
import { renderMarkdown } from './session-markdown.js';
import { HOOK_FAILURE_TEXT, RESTART_LABEL, hookFailureTitle, restartBlock, foldResult, resultQuote, workflowLine, runningWorkflows, orderWorkflowMembers, workflowGroup } from './agent-insight-model.js';

const cardOf = (run) => {
  for (const list of app.agentsByWs.values()) { const a = list.find((x) => x.run === run); if (a) return a; }
  return null;
};
const titleOf = (a) => a?.title || a?.profile || 'Agent';
const restarting = new Set(); // `${hostID}\0${run}` with a restart in flight on this page

export async function restartKeepSession(run) {
  const focus = focusRef();
  const a = cardOf(run);
  if (!a || (a.hostID && a.hostID !== focus.hostID)) return false;
  const key = `${focus.hostID}\0${run}`;
  if (restarting.has(key)) return false;
  restarting.add(key);
  let pane = null;
  try {
    const hostApi = apiFor(focus.hostID);
    const [d, profiles] = await Promise.all([hostApi.agent(run), hostApi.profiles()]);
    if (!stillFocused(focus)) return false;
    const block = restartBlock(a, d, profiles);
    if (block) { toast(`「${titleOf(a)}」${block}`, 'warn'); return false; }
    if (!(await confirmDialog(RESTART_LABEL, '结束它的进程，用同一个会话重新启动，状态钩子换成当前版本。这一轮还没写进会话的内容会丢。', { ok: '重启' }))) return false;
    if (!stillFocused(focus)) return false;
    const old = a.terminal;
    const candidate = old ? paneOf(old, focus.hostID) : null;
    pane = !a.released && candidate?.agent?.run === run ? candidate : null;
    pane?.showBanner?.('正在重启，接着原会话…');
    // Use the existing server restart transaction: capability checks run
    // before the old CLI is ended, and a failed launch is retried in place.
    let result;
    try { result = await hostApi.restartAgent(run, { force: true, ...defaultSize() }); }
    catch (e) {
      pane?.showBanner?.(null);
      if (stillFocused(focus)) {
        const card = a.hostID ? a : { ...a, hostID: focus.hostID };
        toast(e.message, 'err', { action: { label: '再次重启', run: () => restartAgent(card) } });
      }
      return false;
    }
    if (!stillFocused(focus)) {
      pane?.showBanner?.(null);
      return true;
    }
    const info = result.terminal && !result.terminal.hostID ? { ...result.terminal, hostID: focus.hostID } : result.terminal;
    const swapped = !!(result.old && info && swapTerminal(result.old, info));
    if (!swapped) {
      pane?.showBanner?.(null);
      if (info && a.ws === app.wsId) adoptTerminal(info, { placement: 'tab', focus: true });
    }
    bus.emit('agents-changed');
    toast(`已重启「${titleOf(a)}」，接着原会话`);
    return true;
  } catch (e) {
    pane?.showBanner?.(null);
    if (stillFocused(focus)) toastError(`重启「${titleOf(a)}」失败：`, e);
    return false;
  } finally {
    restarting.delete(key);
  }
}
bus.on('agent-restart-keep', (run) => restartKeepSession(run));

// The session pane's notice. The snapshot (d) is fresher than the summary card.
sessionNotices.push((a, d) => {
  const hook = d ? d.hookFailure : a.hookFailure;
  const user = d?.userHookFailures || 0;
  const nodes = [];
  if (hook) {
    nodes.push(h('div.dr-hookfail', { role: 'status' },
      h('div.dr-hookfail-text', icon('warn'), h('b', HOOK_FAILURE_TEXT)),
      h('div.dr-hookfail-detail', hookFailureTitle(hook, whenText)),
      h('div.dr-hookfail-hint', '状态、权限提示和完成通知都靠这个钩子；重启后换成当前版本的钩子。'),
      h('button.btn.sm', { type: 'button', disabled: !a.terminal, title: a.terminal ? '结束这个 Agent 的进程，用同一个会话重新启动' : '终端已关闭，请用「重新打开」',
        onclick: () => restartKeepSession(a.run) }, icon('refresh'), RESTART_LABEL)));
  }
  if (user) nodes.push(h('div.dr-hookfail-user', { title: '你自己配置的 Claude Code 钩子（不是 Argo 的），本次启动以来失败的次数；不影响 Argo 的状态' }, `你的钩子失败 ${user} 次`));
  return nodes.length ? h('div', ...nodes) : null;
});

// 「交回的结果」: folded per member inside its pane, kept across re-renders.
memberResults.push((rec, a, p) => {
  const r = rec?.result;
  if (!r?.text) return null;
  p.resultOpen ||= new Set();
  const key = String(rec.id);
  const open = p.resultOpen.has(key);
  const fold = foldResult(r.text, false);
  const more = fold.hidden; // lines past the fold
  const name = rec.name || rec.id;
  const toggle = () => { if (open) p.resultOpen.delete(key); else p.resultOpen.add(key); p.render(); };
  const quote = () => {
    if (!a.terminal || !focusTerminal(a.terminal)) { toast('主 Agent 的终端已经关闭', 'warn'); return; }
    p.close?.(false);
    if (draftInsert(a.terminal, resultQuote(name, r), a.hostID || p.hostID)) toast('已放进主 Agent 的输入框；补充说明后发送');
  };
  const copy = async () => {
    if (typeof copyText === 'function') { await copyText(r.text, '已复制交回的结果'); return; }
    try { await navigator.clipboard.writeText(r.text); toast('已复制交回的结果'); }
    catch { toast('复制失败：浏览器不允许访问剪贴板', 'err'); }
  };
  const sliceText = open ? String(r.text || '').replace(/\s+$/, '') : fold.text;
  const mdNodes = typeof renderMarkdown === 'function' ? renderMarkdown(sliceText) : null;
  const resultNode = Array.isArray(mdNodes)
    ? h('div.dr-result-text.sv-text', { tabindex: '0' }, ...mdNodes)
    : h('pre.dr-result-text', { tabindex: '0' }, sliceText);
  return h('div.dr-result', { role: 'region', 'aria-label': '交回的结果' },
    h('div.sec', '交回的结果', r.partial ? h('span.dr-result-partial', { title: '它没有正常完成，这是它最后写下的内容' }, `未完成 · ${r.reason || '未完成'}`) : null,
      h('span.dr-result-acts',
        h('button.btn.sm', { type: 'button', onclick: copy }, icon('copy'), '复制'),
        a.terminal ? h('button.btn.sm', { type: 'button', title: '把这段结果作为引用放进主 Agent 的输入框', onclick: quote }, icon('send'), '引用到输入框') : null)),
    resultNode,
    more ? h('button.btn.sm.dr-result-more', { type: 'button', 'aria-expanded': String(open), onclick: toggle },
      open ? '收起' : `展开其余 ${more} 行`) : null);
});

// FT97-01: the 「说：…」 line under a working member's row and in its detail.
memberExtras.push((m, a, ctx) => saidNode(m?.said, m?.status === 'active', ctx.pane, 'member:' + m.id));

// FT99-01: the session's running Workflow runs under its state line, and the
// runs' agents grouped by run and phase, a finished phase folded.
sessionNotices.push((a, d) => {
  const runs = runningWorkflows(d ? d.workflows : a.workflows);
  if (!runs.length) return null;
  return h('div.dr-workflows', ...runs.map((w) => {
    const line = workflowLine(w);
    return h('div.dr-workflow', { title: line.title }, icon('agents'), h('span.dr-workflow-text', line.text), h('span.dr-workflow-count', line.counts));
  }));
});
memberOrder.push((records, p) => orderWorkflowMembers(records, p?.detail?.workflows));
memberGroups.push((m, records, a, p) => {
  const g = workflowGroup(m, records, p?.detail?.workflows);
  if (!g) return null;
  p.wfFold ||= new Map();
  const folded = p.wfFold.has(g.key) ? p.wfFold.get(g.key) : g.folded;
  const header = h('button.wf-group-head', { type: 'button', 'aria-expanded': String(!folded), title: folded ? '展开这个阶段的 Agent' : '收起这个阶段的 Agent',
    onclick: () => { p.wfFold.set(g.key, !folded); p.render(); } },
  icon('chevron'), h('span.wf-group-label', g.label), h('span.count-pill', g.count));
  return { key: g.key, label: g.label, header };
});

// FT70-02: the workspace owns its full-goal disclosure; the ordinary member
// detail keeps the existing assigned-text view.
memberExtras.push((rec, a, ctx) => (ctx?.detail && !ctx.workspace && ctx.pane && rec?.assigned ? h('div.dr-assigned', { role: 'region', 'aria-label': '交代的任务' },
  h('div.sec', '交代的任务', rec.assignedTask ? h('span.count-pill', rec.assignedTask) : null),
  foldText(ctx.pane, 'assigned:' + rec.id, rec.assigned, { label: '交代的任务' })) : null));

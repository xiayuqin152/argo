// Read-only multi-Agent consultation: one question/evidence payload to the
// picked live Agents, then a regular main-area tab of their native answers.
// The workspace record is written before delivery; reopening resumes reads,
// never resends. No worktree, winner, automatic adoption or semantic comparison.
import { h, icon, bus, cliLabel, morph, memoChildren } from './util.js';
import { apiFor } from './api.js';
import { app, focusRef, stillFocused } from './state.js';
import { registerPaneType, addPane, allPanes, revealPane, notePaneFocus, addPaneMenuItem, focusTerminal, closePane } from './terminals.js';
import { createPaneCloseButton } from './pane-close.js';
import { deliver, composerAddons, openQueue } from './delivery.js';
import { deliverableAgents } from './manual-agents.js';
import { deliverEach, sendTargets, sendSummary } from './multisend-model.js';
import { displayName } from './agent-name.js';
import { autonomyLabel } from './autonomy.js';
import { renderFileMarkdown } from './file-markdown.js';
import { openSystem } from './link-actions.js';
import { copyText } from './clipboard.js';
import { whenText } from './time-text.js';
import { errorLine } from './error-model.js';
import { textSize, TEXT_MAX, UNKNOWN_DELIVERY_MESSAGE } from './delivery-model.js';
import { preparePins, prepareCodeContext, pinnedCodeContexts, codeContextFor, finishCodeContext } from './code-context.js';
import { joinCodeContexts } from './code-context-model.js';
import * as M from './consult-model.js';

const REPLY_LABEL = { sending: '正在投递', queued: '已排队', waiting: '等待回答', answered: '已回答', error: '出错', timeout: '超时' };
const replyKey = (t, r) => `${t.run}/${r?.id || ''}`;

export function openConsults({ draft = null, record = '' } = {}) {
  if (!app.wsId || !app.ui.ctx) return false;
  const key = `consult:${app.wsId}`;
  const pane = allPanes().find((p) => p.key === key) || addPane({ k: 'consult', id: app.wsId }, { ctx: app.ui.ctx });
  if (pane) {
    revealPane(key, { focus: true });
    if (draft) pane.prefill(draft);
    if (record) pane.selectRecord(record);
  }
  return !!pane;
}

const paneInFocusedWs = (pane) => stillFocused({ hostID: pane.hostID ?? focusRef().hostID, wsID: pane.ws ?? app.wsId });

// The Agent pane's menu opens the same tab, not a centered dialog.
addPaneMenuItem((pane) => (pane.agent && paneInFocusedWs(pane)) ? {
  label: '发起只读会诊…', icon: 'agents', title: '把一个问题发给选定的多个 Agent；不建 worktree，不改权限档',
  onClick: () => openConsults({ draft: { question: '', evidence: '' } }),
} : null);

// Carry the composer's current draft and its actual selected/pinned evidence.
// Preparing a reference only stages it here; nothing is delivered or cleared.
composerAddons.push(({ pane, ta, notice, place }) => {
  const btn = h('button.btn.sm.consult-from-composer', { type: 'button', 'aria-label': '发起只读会诊', title: '把当前草稿和引用带到只读会诊；选择至少两个 Agent 后再发送', onclick: stage }, icon('agents'), '会诊');
  place(btn);
  async function stage() {
    if (btn.disabled) return;
    if (!paneInFocusedWs(pane)) {
      notice.textContent = '请切到这个 Agent 所属工作区再发起会诊';
      notice.dataset.kind = 'warn';
      return;
    }
    btn.disabled = true;
    let prepared = null;
    try {
      const pins = pinnedCodeContexts(pane.id);
      const pinTexts = await preparePins(pins);
      prepared = await prepareCodeContext(pane.id, codeContextFor(pane.id));
      if (!paneInFocusedWs(pane)) return;
      openConsults({ draft: { question: ta.value, evidence: joinCodeContexts([...pinTexts, prepared?.text]) } });
    } catch (e) {
      notice.textContent = '带入会诊失败：' + errorLine(e);
      notice.dataset.kind = 'warn';
    } finally {
      finishCodeContext(prepared, false);
      btn.disabled = false;
    }
  }
});

function createConsultPane(leaf, ctx) {
  const at = { ...focusRef(), wsID: leaf.id }, hostApi = apiFor(at.hostID), key = `consult:${leaf.id}`;
  let disposed = false, records = [], selectedId = '', showForm = false, loading = true, loadError = '', status = '', statusKind = '';
  let busy = false, confirm = null, followRun = '', generation = 0, pollTimer = null, polling = false, formSeq = 0;
  let needsRender = false, agentsChanged = false;
  let writes = Promise.resolve(), writeCount = 0;
  const draft = { question: '', evidence: '', picked: new Set() };
  const followDrafts = new Map(), readFailures = new Map();
  const toolbar = h('div.consult-toolbar', h('strong', '只读会诊'),
    h('button.btn.sm.consult-new', { type: 'button', onclick: () => newForm() }, icon('plus'), '新建会诊'),
    h('button.btn.sm.consult-refresh', { type: 'button', onclick: () => load(true) }, '刷新'),
    h('span.consult-toolbar-note', '不建 worktree · 不改权限档 · 不选胜者'),
    createPaneCloseButton(() => closePane(key)));
  const statusEl = h('p.consult-status', { role: 'status', 'aria-live': 'polite' });
  const historyEl = h('aside.consult-history', { 'aria-label': '会诊记录' });
  const mainEl = h('section.consult-main', { 'aria-label': '会诊问题与回答' });
  const el = h('div.pane.consult-pane', { dataset: { pane: key } }, toolbar, statusEl, h('div.consult-layout', historyEl, mainEl));
  el.addEventListener('focusin', () => notePaneFocus(key));
  const safe = () => !disposed && stillFocused(at);
  const visible = () => safe() && !document.hidden && el.isConnected && el.offsetParent !== null;
  const current = () => records.find((c) => c.id === selectedId) || null;
  const agentOf = (run) => (stillFocused(at) ? app.agents.get(run) || null : null);

  function say(text, kind = '') {
    status = text;
    statusKind = kind;
    if (visible()) {
      statusEl.textContent = text;
      statusEl.dataset.kind = kind;
    } else needsRender = true;
  }

  // All record writes and their full-record responses are serialized in this
  // pane. Parallel deliveries still run in parallel; no stale response can put
  // an older snapshot of another column back into the page.
  function write(fn) {
    writeCount++;
    const run = writes.then(fn, fn);
    writes = run.catch(() => {});
    return run.finally(() => { writeCount--; });
  }

  function apply(record) {
    records = M.mergeConsult(records, record);
    return record;
  }

  // localReply is the newest revision this pane knows for one reply. A write
  // this pane already made moved it; a write from another window stays
  // unknown here, which is exactly what the 409 tells us.
  function localReply(record, run, reply) {
    const rec = records.find((c) => c.id === record.id);
    return rec?.targets.find((t) => t.run === run)?.replies.find((r) => r.id === reply.id) || reply;
  }

  async function patchReply(record, target, reply, patch) {
    return write(async () => {
      try {
        const res = await hostApi.updateConsultReply(at.wsID, record.id, target.run, reply.id,
          M.replyPatchBody(localReply(record, target.run, reply), patch));
        apply(res.item);
        readFailures.delete(replyKey(target, reply));
        if (safe()) render();
        return res.item;
      } catch (e) {
        if (e?.status === 409) {
          // Someone else wrote this reply first: never retry this stale
          // snapshot over it; read the record again (after the pane's queued
          // writes land, so load() is not skipped) and show the winner.
          say('这个会诊已在其他窗口更新，正在重新读取…', 'warn');
          setTimeout(() => {
            if (!safe()) return;
            writes.then(() => { if (safe()) load(true); });
          }, 0);
          throw e;
        }
        say('会诊记录保存失败：' + errorLine(e), 'err');
        throw e;
      }
    });
  }

  function paintToolbar() {
    toolbar.querySelector('.consult-refresh').disabled = loading || writeCount > 0;
    toolbar.querySelector('.consult-new').disabled = busy;
  }

  function renderHistory() {
    const rows = [...records].reverse();
    morph(historyEl, [
      h('div.consult-history-head', { key: 'head' }, h('strong', '会诊记录'), h('span.count-pill', String(records.length))),
      h('p.consult-history-hint', { key: 'hint' }, '随工作区保存最近 20 次；重新打开即可查看。'),
      rows.length ? h('div.consult-history-list', { key: 'list', role: 'list' }, rows.map((c) => {
        const p = M.consultProgress(c);
        return h('button.consult-history-row', {
          key: c.id, type: 'button', role: 'listitem', dataset: { consult: c.id }, class: c.id === selectedId && !showForm ? 'selected' : '',
          onclick: () => { selectedId = c.id; showForm = false; confirm = null; followRun = ''; render(); schedulePoll(0); },
        }, h('span.consult-history-question', c.question), h('span.consult-history-meta', `${whenText(c.created)} · ${p.answered}/${p.total} 已回答${p.failed ? ` · ${p.failed} 失败` : p.pending ? ` · ${p.pending} 等待` : ''}`));
      })) : h('p.consult-empty', { key: 'empty' }, '还没有会诊记录。'),
    ]);
  }

  function candidateList() {
    return M.consultCandidates({ ws: app.ws, agents: deliverableAgents(app.terms, app.agents.values(), app.wsId), terms: app.terms });
  }

  function confirmNode(kind, agents, run = '') {
    if (!confirm || confirm.kind !== kind || confirm.run !== run) return null;
    return h('div.consult-confirm', { key: `confirm-${kind}-${run}`, role: 'alert' },
      h('strong', '这些 Agent 当前不是只读档'),
      h('p', `${agents.map((a) => `${a.title || displayName(a.run)}（${autonomyLabel(a.autonomy || '')}）`).join('、')}。消息会明确要求只读分析，但权限档保持不变，Agent 仍有执行写操作的能力。确认继续发送？`),
      h('div.consult-actions',
        h('button.btn.sm.primary', { type: 'button', disabled: busy, onclick: () => { const c = confirm; confirm = null; kind === 'create' ? startCreate(c.agents) : startFollowup(run, true); } }, '确认只读会诊并发送'),
        h('button.btn.sm', { type: 'button', disabled: busy, onclick: () => { confirm = null; render(); } }, '取消')));
  }

  function formNode() {
    const list = candidateList();
    const question = h('textarea.text.consult-question', {
      key: 'question', rows: '5', 'aria-label': '会诊问题', placeholder: '例如：这个报错最可能的根因是什么？请只读分析，比较各实现的依据。',
      oninput: (e) => { draft.question = e.target.value; },
    });
    question.value = draft.question;
    const evidence = h('textarea.text.consult-evidence', {
      key: 'evidence', rows: '5', 'aria-label': '会诊引用或证据（可选）', placeholder: '可粘贴选区、日志或证据。也可以从 Agent 输入框的「会诊」按钮带入当前引用。',
      oninput: (e) => { draft.evidence = e.target.value; },
    });
    evidence.value = draft.evidence;
    const rows = list.map((a) => {
      const checked = draft.picked.has(a.run);
      return h('label.consult-target', { key: a.run, dataset: { run: a.run } },
        h('input', { type: 'checkbox', 'aria-label': `选择 ${a.title || displayName(a.run)}`, checked, disabled: busy, onchange: (e) => { if (e.target.checked) draft.picked.add(a.run); else draft.picked.delete(a.run); render(); } }),
        h('span.consult-target-main', h('strong', a.title || displayName(a.run)), h('span.sub', `${cliLabel(a.profile)} · ${a.cwd || ''}`)),
        h('span.consult-level', { dataset: { readonly: String(M.readonlyAgent(a)) }, title: a.autonomy ? `启动权限：${autonomyLabel(a.autonomy)}` : '由 profile 参数判定' }, M.readonlyAgent(a) ? '只读' : autonomyLabel(a.autonomy || '')));
    });
    const selected = list.filter((a) => draft.picked.has(a.run));
    return h('div.consult-form', { key: `new-form-${formSeq}` },
      h('div.consult-form-head', h('h2', '发起只读会诊'), h('span.sub', '选择 2–8 个正在运行的 Claude / Codex Agent')),
      h('label.consult-field', h('span', '同一个问题'), question),
      h('label.consult-field', h('span', '引用 / 证据（可选）'), evidence),
      h('fieldset.consult-targets', h('legend', '发送对象'), rows.length ? rows : h('p.consult-empty', '当前工作区没有可收集原生回答的运行中 Agent。')),
      h('div.consult-form-actions',
        h('button.btn.sm.primary.consult-send', { type: 'button', disabled: busy || !list.length, onclick: () => startCreate() }, busy ? '正在投递…' : `发送只读会诊${selected.length ? `（${selected.length} 个）` : ''}`),
        current() ? h('button.btn.sm', { type: 'button', disabled: busy, onclick: () => { showForm = false; confirm = null; render(); schedulePoll(0); } }, '取消') : null),
      confirmNode('create', confirm?.agents || selected),
      h('p.consult-boundary', 'Argo 会在每条消息前加「只读调查，不修改文件。只回答，不执行修改或会改变外部状态的命令。」非只读档必须再确认；不会偷偷切换权限。'));
  }

  function answerNodes(text) {
    return renderFileMarkdown(text, { linkTarget: () => null, onExternal: (href) => openSystem(href, at.hostID) });
  }

  function existingAnswers() {
    const map = new Map();
    for (const recEl of mainEl.children) {
      if (!recEl.classList?.contains('consult-record')) continue;
      for (const part of recEl.children) {
        if (!part.classList?.contains('consult-columns')) continue;
        for (const col of part.children) {
          for (const child of col.children || []) {
            if (child.dataset?.answerKey) map.set(child.dataset.answerKey, child);
            else if (child.classList?.contains('consult-previous')) {
              for (const prev of child.children) {
                if (prev.dataset?.answerKey) map.set(prev.dataset.answerKey, prev);
              }
            }
          }
        }
      }
    }
    return map;
  }

  function replyAnswer(record, target, reply, heading = '', previousAnswers = null) {
    const answerKey = JSON.stringify([record.id, target.run, reply.id]);
    const waiting = !reply.answer && !reply.error ? (REPLY_LABEL[reply.status] || '等待回答') : '';
    const signature = JSON.stringify([heading, reply.answer || '', reply.error || '', waiting]);
    return memoChildren(h('div.consult-answer', { key: reply.id, dataset: { answerKey } }), previousAnswers?.get(answerKey), signature, () => [
      heading ? h('h4', heading) : null,
      reply.answer ? h('div.consult-markdown.md', ...answerNodes(reply.answer)) : null,
      reply.error ? h('p.consult-error', { role: 'alert' }, reply.error) : null,
      waiting ? h('p.consult-waiting', waiting) : null,
    ]);
  }

  function followupNode(target) {
    if (followRun !== target.run) return null;
    const text = followDrafts.get(target.run) || '';
    const ta = h('textarea.text.consult-follow-input', {
      key: `follow-${target.run}`, rows: '3', 'aria-label': `追问 ${target.name}`, placeholder: '只追问这一列；其他 Agent 不会收到。',
      oninput: (e) => followDrafts.set(target.run, e.target.value),
    });
    ta.value = text;
    return h('div.consult-follow-form', { key: `follow-form-${target.run}` }, ta,
      h('div.consult-actions',
        h('button.btn.sm.primary', { type: 'button', disabled: busy, onclick: () => startFollowup(target.run, false) }, busy ? '正在投递…' : '发送追问'),
        h('button.btn.sm', { type: 'button', disabled: busy, onclick: () => { followRun = ''; confirm = null; render(); } }, '取消')),
      confirmNode('followup', confirm?.agents || [], target.run));
  }

  function columnNode(record, target, previousAnswers = null) {
    const latest = M.latestReply(target), previous = target.replies.slice(0, -1);
    const terminal = M.replyTerminal(latest.status);
    const card = agentOf(target.run);
    return h('article.consult-column', { key: target.run, dataset: { run: target.run, status: latest.status }, 'aria-label': `${target.name} 的会诊回答` },
      h('header.consult-column-head', h('div.consult-agent', h('strong', target.name), h('span.sub', `${cliLabel(card?.profile || target.engine)} · ${autonomyLabel(target.autonomy || '')}`)),
        h('span.consult-agent-reply-state', { dataset: { status: latest.status }, role: 'status' }, REPLY_LABEL[latest.status] || latest.status)),
      previous.length ? h('details.consult-previous', { key: `previous-${target.run}` }, h('summary', `此前的回答与追问（${previous.length}）`), previous.map((r, i) => replyAnswer(record, target, r, r.question ? `追问：${r.question}` : `第 ${i + 1} 次回答`, previousAnswers))) : null,
      latest.question ? h('div.consult-follow-question', `本次追问：${latest.question}`) : null,
      replyAnswer(record, target, latest, previous.length ? '最新回答' : '', previousAnswers),
      latest.status === 'queued' && card ? h('button.btn.sm', { type: 'button', onclick: () => openQueue(target.run, { hostID: at.hostID }) }, '查看排队') : null,
      (latest.status === 'timeout' || (latest.status === 'error' && !latest.answer)) ? h('button.btn.sm.consult-retry-read', { type: 'button', disabled: busy, onclick: () => retryRead(record, target, latest) }, '重试收集') : null,
      h('div.consult-column-actions',
        h('button.btn.sm.consult-follow', { type: 'button', disabled: busy || !terminal || !card, title: card ? '只追问这位 Agent，其他列不受影响' : '这个 Agent 已不在当前工作区', onclick: () => { followRun = followRun === target.run ? '' : target.run; confirm = null; render(); if (followRun) mainEl.querySelector(`[data-run="${CSS.escape(target.run)}"] .consult-follow-input`)?.focus(); } }, '追问这位 Agent'),
        card?.terminal ? h('button.btn.sm', { type: 'button', onclick: () => { if (safe()) focusTerminal(card.terminal); } }, '打开 Agent') : null),
      followupNode(target));
  }

  function recordNode(record) {
    const p = M.consultProgress(record);
    const previousAnswers = existingAnswers();
    return h('div.consult-record', { key: record.id, dataset: { consult: record.id } },
      h('div.consult-record-head', h('div', h('h2', record.question), h('p.sub', `${whenText(record.created)} · ${record.targets.length} 位 Agent`)),
        h('button.btn.sm.consult-copy', { type: 'button', onclick: () => copyText(M.consultMarkdown(record), '已复制会诊结论') }, icon('copy'), '复制结论')),
      record.evidence ? h('details.consult-evidence-view', h('summary', '查看随问题发送的引用 / 证据'), h('pre', record.evidence)) : null,
      h('div.consult-progress', `已回答 ${p.answered}/${p.total}${p.pending ? ` · 等待 ${p.pending}` : ''}${p.failed ? ` · 失败/超时 ${p.failed}` : ''}`),
      h('p.consult-judgement', '结论原文并排展示；共识与分歧由你判断。首版不做自动语义比对，不选“胜者”，不自动采纳。'),
      h('div.consult-columns', record.targets.map((t) => columnNode(record, t, previousAnswers))));
  }

  function render() {
    if (!visible()) { needsRender = true; return; }
    needsRender = false; agentsChanged = false;
    paintToolbar();
    statusEl.textContent = loadError || status;
    statusEl.dataset.kind = loadError ? 'err' : statusKind;
    renderHistory();
    morph(mainEl, [loading ? h('p.consult-empty', { key: 'loading' }, '正在读取会诊记录…')
      : showForm ? formNode()
        : current() ? recordNode(current())
          : h('p.consult-empty', { key: 'none' }, '选择左侧记录，或新建一次只读会诊。')]);
  }

  async function load(manual = false) {
    const mine = ++generation;
    loading = true; loadError = '';
    if (manual) say('正在读取会诊记录…');
    render();
    try {
      const res = await hostApi.consults(at.wsID);
      if (!safe() || mine !== generation) return;
      if (writeCount) { loading = false; render(); return; }
      records = Array.isArray(res.items) ? res.items : [];
      if (!showForm) selectedId = selectedId && records.some((c) => c.id === selectedId) ? selectedId : records.at(-1)?.id || '';
      if (!selectedId && !records.length) showForm = true;
      loading = false;
      say(manual ? `已读取 ${records.length} 次会诊` : '');
      render();
      schedulePoll(0);
    } catch (e) {
      if (!safe() || mine !== generation) return;
      loading = false; loadError = '读取会诊记录失败：' + errorLine(e);
      render();
    }
  }

  function newForm() {
    formSeq++;
    showForm = true; confirm = null; followRun = '';
    const list = candidateList();
    // A brand-new form starts with all eligible Agents checked; every later
    // selection remains exactly the user's checkbox state.
    draft.picked = new Set(list.map((a) => a.run));
    render();
    mainEl.querySelector('.consult-question')?.focus();
  }

  function prefill(next) {
    formSeq++;
    draft.question = String(next.question || '');
    draft.evidence = String(next.evidence || '');
    const list = candidateList(), liveRuns = new Set(list.map((a) => a.run));
    for (const r of [...draft.picked]) if (!liveRuns.has(r)) draft.picked.delete(r);
    if (!draft.picked.size) draft.picked = new Set(liveRuns);
    showForm = true; confirm = null; followRun = '';
    render();
    mainEl.querySelector('.consult-question')?.focus();
  }

  function selectRecord(id) {
    selectedId = id; showForm = false; confirm = null; followRun = '';
    render(); schedulePoll(0);
  }

  async function startCreate(confirmedAgents = null) {
    if (busy) return;
    const list = candidateList(), liveRuns = new Set(list.map((a) => a.run));
    for (const r of [...draft.picked]) if (!liveRuns.has(r)) draft.picked.delete(r);
    const selected = list.filter((a) => draft.picked.has(a.run));
    if (!draft.question.trim()) { say('先填写会诊问题', 'warn'); return; }
    if (selected.length < M.CONSULT_MIN_AGENTS || selected.length > M.CONSULT_MAX_AGENTS) { say('一次会诊请选择 2–8 个仍在运行的 Agent', 'warn'); return; }
    const risky = M.nonReadonly(selected);
    const sameConfirmation = confirmedAgents && risky.length === confirmedAgents.length && risky.every((a, i) => a.run === confirmedAgents[i]?.run);
    if (risky.length && !sameConfirmation) { confirm = { kind: 'create', run: '', agents: risky }; render(); return; }
    const size = textSize(M.consultMessage({ question: draft.question, evidence: draft.evidence, consult: '0000000000000000', reply: '0000000000000000' }));
    if (size.bytes + 80 > TEXT_MAX) { say(`问题和证据合计 ${size.bytes} 字节，超过单条消息上限；请缩短后再发送`, 'warn'); return; }
    busy = true; confirm = null; say('正在保存会诊记录…');
    render();
    try {
      const res = await hostApi.createConsult(at.wsID, {
        question: draft.question, evidence: draft.evidence,
        targets: selected.map((a) => ({ run: a.run, name: a.title || displayName(a.run), engine: a.engine, autonomy: a.autonomy || (a.permission === 'readonly' ? 'readonly' : '') })),
      });
      const record = apply(res.item);
      selectedId = record.id; showForm = false;
      if (safe()) { say('记录已保存，正在逐个投递…'); render(); }
      const targets = sendTargets(record.targets.map((t) => t.run), { run: '', terminal: '' });
      const all = await deliverEach(new Map(), targets, async (t) => {
        const target = record.targets.find((x) => x.run === t.run);
        const reply = M.latestReply(target);
        return deliverOne(record, target, reply, M.consultMessage({ question: record.question, evidence: record.evidence, consult: record.id, reply: reply.id }));
      });
      if (safe()) {
        say(`${sendSummary(all, displayName).state}；各列独立收集${all.some(x => x.r.recordError) ? '；部分投递结果保存失败，请查看原会话' : ''}`);
      }
    } catch (e) {
      if (safe()) say('发起会诊失败：' + errorLine(e), 'err');
    } finally {
      busy = false;
      if (safe()) { render(); schedulePoll(0); }
    }
  }

  // Snapshot the native turn count before delivery, then use the shared queue
  // with its read-only instruction. The record is already durable at this point.
  async function deliverOne(record, target, reply, text) {
    const isSafe = () => (typeof safe === 'function' ? safe() : true);
    const targetHost = typeof at !== 'undefined' ? at.hostID : undefined;
    if (!isSafe()) {
      await patchReply(record, target, reply, { status: 'error', error: '已取消发送：已离开原工作区或主机，消息未发送' }).catch(() => {});
      return { ok: false, notSent: true, cancelled: true, error: '已取消' };
    }
    try {
      const before = await hostApi.agentAnswer(target.run);
      if (!isSafe()) {
        await patchReply(record, target, reply, { status: 'error', error: '已取消发送：已离开原工作区或主机，消息未发送' }).catch(() => {});
        return { ok: false, notSent: true, cancelled: true, error: '已取消' };
      }
      await patchReply(record, target, reply, { status: 'sending', fromTurn: before.turns || 0, error: '' });
    } catch (e) {
      const error = errorLine(e);
      await patchReply(record, target, reply, { status: 'error', error: `发送前准备失败：${error}` }).catch(() => {});
      return { ok: false, notSent: true, error };
    }
    if (!isSafe()) {
      await patchReply(record, target, reply, { status: 'error', error: '已取消发送：已离开原工作区或主机，消息未发送' }).catch(() => {});
      return { ok: false, notSent: true, cancelled: true, error: '已取消' };
    }
    let r;
    try {
      r = await deliver({ run: target.run, ...(targetHost ? { hostID: targetHost } : {}), valid: isSafe, text, submit: true, source: 'consult', when: 'auto', readonly: true, focus: false, notify: false });
    } catch (e) {
      const error = errorLine(e);
      await patchReply(record, target, reply, { status: e.notSent ? 'error' : 'waiting', error: e.notSent ? `发送失败：${error}` : UNKNOWN_DELIVERY_MESSAGE }).catch(() => {});
      return e.notSent ? { ok: false, notSent: true, error } : { ok: true, unknown: true, note: error };
    }
    if (r?.cancelled) {
      const reason = (!isSafe() || r.scopeChanged)
        ? '已取消发送：已离开原工作区或主机，消息未发送'
        : '已取消发送：消息未发送';
      await patchReply(record, target, reply, { status: 'error', error: reason }).catch(() => {});
      return { ok: false, notSent: true, cancelled: true, error: '已取消' };
    }
    const status = !r.ok ? 'error' : r.pasted ? 'error' : r.queued ? 'queued' : 'waiting';
    const error = r.unknown || r.native && r.native.state !== 'accepted' ? UNKNOWN_DELIVERY_MESSAGE : !r.ok ? `发送失败：${r.error || '未知原因'}` : r.pasted ? `消息只粘贴、没有提交：${r.note || '请先到终端处理当前问题'}` : '';
    try {
      await patchReply(record, target, reply, { status, error });
    } catch (e) {
      if (isSafe()) say(`投递结果保存失败：${errorLine(e)}；请查看原会话`, 'warn');
      return { ...r, recordError: errorLine(e) };
    }
    return r;
  }

  async function startFollowup(run, confirmed) {
    const isSafe = () => (typeof safe === 'function' ? safe() : true);
    const record = current(), target = record?.targets.find((t) => t.run === run);
    if (!record || !target || busy) return;
    const question = (followDrafts.get(run) || '').trim();
    if (!question) { say('先填写追问内容', 'warn'); return; }
    const card = agentOf(run);
    if (!card) { say('这个 Agent 已不在当前工作区，不能追问', 'warn'); return; }
    if (!confirmed && !M.readonlyAgent(card)) { confirm = { kind: 'followup', run, agents: [card] }; render(); return; }
    if (textSize(question).bytes + 160 > TEXT_MAX) { say('追问超过单条消息上限', 'warn'); return; }
    busy = true; confirm = null; say(`正在保存对 ${target.name} 的追问…`); render();
    try {
      const res = await hostApi.addConsultReply(at.wsID, record.id, run, question);
      apply(res.item);
      const freshRecord = res.item, freshTarget = freshRecord.targets.find((t) => t.run === run);
      const latest = M.latestReply(freshTarget);
      const result = await deliverOne(freshRecord, freshTarget, latest, M.followupMessage({ question, consult: freshRecord.id, reply: latest.id }));
      if (!isSafe()) return;
      if (result.ok) {
        followDrafts.delete(run); followRun = '';
        const state = result.delivered ? `已追问 ${target.name}` : sendSummary([{ key: run, run, r: result }], () => target.name).rows[0].text;
        say(`${state}，其他列没有收到这条消息${result.recordError ? `；投递结果保存失败：${result.recordError}，请查看原会话` : ''}`, result.recordError ? 'warn' : '');
      } else {
        say(`追问 ${target.name} 失败：${result.error || '未知原因'}`, 'err');
      }
    } catch (e) {
      if (isSafe()) say('追问失败：' + errorLine(e), 'err');
    } finally {
      busy = false;
      if (isSafe()) { render(); schedulePoll(0); }
    }
  }

  async function retryRead(record, target, reply) {
    try {
      await patchReply(record, target, reply, { status: 'waiting', error: '' });
      say(`正在重新读取 ${target.name} 的回答`);
      schedulePoll(0);
    } catch { /* patchReply names the persistence failure */ }
  }

  async function cardFor(run) {
    const live = agentOf(run);
    if (live) return live;
    try { return await hostApi.agent(run); } catch { return null; }
  }

  async function pollTarget(record, target, reply) {
    if (!reply || M.replyTerminal(reply.status)) return;
    const timed = M.replyWithTimeout(reply);
    const timeout = () => patchReply(record, target, reply, { status: 'timeout', error: '等待回答超时；其他列不受影响。可重试收集，或打开 Agent 查看。' }).catch(() => {});
    let ready = false;
    try {
      const found = await M.locateReply(hostApi, target.run, reply, M.consultMarker(record.id, reply.id));
      readFailures.delete(replyKey(target, reply));
      const card = await cardFor(target.run);
      ready = M.answerReady(found.view, card);
      // A pane may return after the timeout elapsed while collection was
      // paused. Preserve a finished answer before timing out its saved reply.
      if (timed === 'timeout' && !ready) return timeout();
      if (found.missing) {
        await patchReply(record, target, reply, { status: 'error', error: '原生会话已变化，找不到这次会诊提问；请打开 Agent 核对。' });
        return;
      }
      if (!found.view) {
        if (card?.state === 'error' || card?.status === 'error' || card?.status === 'stopped') {
          await patchReply(record, target, reply, { status: 'error', error: card.stateText || card.resumeText || 'Agent 在回答前出错' });
        }
        return;
      }
      readFailures.delete(replyKey(target, reply));
      const failed = !ready && (card?.state === 'error' || card?.status === 'error' || card?.status === 'stopped');
      const status = ready ? 'answered' : failed ? 'error' : 'waiting';
      const patch = { status, prompt: found.prompt, error: failed ? card.stateText || card.resumeText || 'Agent 回答出错' : '' };
      if (ready || failed) patch.answer = found.view.text || '';
      // Avoid a disk write on every poll while nothing changed.
      if (reply.status === status && reply.prompt === found.prompt && (!('answer' in patch) || reply.answer === patch.answer) && (reply.error || '') === patch.error) return;
      await patchReply(record, target, reply, patch);
    } catch (e) {
      if (e?.status === 409) return; // patchReply reloads the record instead
      if (timed === 'timeout' && !ready) return timeout();
      const key = replyKey(target, reply), count = (readFailures.get(key) || 0) + 1;
      readFailures.set(key, count);
      if (count >= 3) await patchReply(record, target, reply, { status: 'error', error: '读取回答失败：' + errorLine(e) }).catch(() => {});
    }
  }

  function schedulePoll(delay = 1000) {
    if (pollTimer) clearTimeout(pollTimer);
    pollTimer = null;
    if (!visible() || polling || busy || loading || showForm || !current()) return;
    const pending = current().targets.some((t) => !M.replyTerminal(M.latestReply(t)?.status));
    if (!pending) return;
    pollTimer = setTimeout(runPoll, delay);
  }

  async function runPoll() {
    pollTimer = null;
    if (polling || !visible() || busy || loading || showForm || !current()) return;
    polling = true;
    const record = current();
    try {
      await Promise.all(record.targets.map((t) => pollTarget(record, t, M.latestReply(t))));
    } finally {
      polling = false;
      if (safe()) {
        // Reply writes render their changes; unchanged reads only finish the
        // toolbar's write state. Agent-summary changes still need projection.
        if (needsRender || agentsChanged) render();
        else if (visible()) paintToolbar();
        schedulePoll(1000);
      }
    }
  }

  function syncVisibility() {
    // Retained tabs keep their records and in-flight collection, while their
    // Markdown and recurring reads wait until the pane can be shown again.
    if (!visible()) { clearTimeout(pollTimer); pollTimer = null; return; }
    if (needsRender || (agentsChanged && !polling)) render();
    if (pollTimer === null) schedulePoll(0);
  }
  const observer = new IntersectionObserver(syncVisibility);
  observer.observe(el);
  document.addEventListener('visibilitychange', syncVisibility);
  const offAgents = bus.on('agents', () => { if (!showForm && current()) { agentsChanged = true; schedulePoll(0); } });
  queueMicrotask(() => load());
  render();
  return {
    kind: 'consult', id: leaf.id, key, ctx, el,
    label: () => '只读会诊', logo: () => icon('agents'), status: () => null,
    update() {}, refit: syncVisibility, ensureOpen: syncVisibility, prefill, selectRecord,
    focus() { (showForm ? mainEl.querySelector('.consult-question') : toolbar.querySelector('.consult-new'))?.focus({ preventScroll: true }); notePaneFocus(key); },
    dispose() {
      disposed = true; generation++; clearTimeout(pollTimer); pollTimer = null; offAgents();
      observer.disconnect(); document.removeEventListener('visibilitychange', syncVisibility);
    },
  };
}

registerPaneType('consult', { create: (leaf, ctx) => leaf.id === app.wsId ? createConsultPane(leaf, ctx) : null });

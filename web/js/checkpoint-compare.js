// An on-demand comparison tab in the existing pane registry. No restore,
// background scanner or terminal delivery: 「交给 Agent」 only edits a draft.
import { h, icon, bus } from './util.js';
import { apiFor } from './api.js';
import { app, focusRef, stillFocused, isFocusedWs } from './state.js';
import { toast, toastError } from './ui.js';
import { showError } from './error-detail.js';
import { registerPaneType, addPane, allPanes, revealPane, notePaneFocus, closePane } from './terminals.js';
import { createPaneCloseButton } from './pane-close.js';
import { openReview, reviewTargets, draftTextToAgent } from './review.js';
import { contextRoots, rootKey } from './contexts.js';
import { hasCap, CAP } from './caps.js';
import { snapshotLabel, snapshotTurn, comparisonLimit, regressionMessage } from './checkpoint-compare-model.js';

export function openCheckpointComparison(ws, base, head) {
  if (!isFocusedWs(ws)) { toast('先切换到这个工作区，再打开对比', 'warn'); return false; }
  const key = `checkpoint-compare:${ws.id}`;
  const pane = allPanes().find((p) => p.key === key) || addPane({ k: 'checkpoint-compare', id: ws.id }, { ctx: app.ui.ctx });
  if (!pane) return false;
  revealPane(key, { focus: true });
  pane.select(base, head);
  return true;
}

// Shared A/B controls for the checkpoint list and the comparison tab.
export function snapshotPicker(onCompare) {
  const a = h('select.text', { 'aria-label': '快照 A' });
  const b = h('select.text', { 'aria-label': '快照 B' });
  const update = () => { go.disabled = !a.value || !b.value || a.value === b.value; };
  a.onchange = b.onchange = update;
  const go = h('button.btn.sm.primary', { type: 'button', disabled: true, onclick: () => onCompare(a.value, b.value) }, icon('diff'), '对比快照');
  const el = h('div.ck-snapshot-picker', h('label', 'A', a), h('span', { 'aria-hidden': 'true' }, '→'), h('label', 'B', b), go);
  return { el, a, b, go, set(list, base = a.value, head = b.value) {
    for (const [sel, id, fallback] of [[a, base, list[1]?.id], [b, head, list[0]?.id]]) {
      sel.replaceChildren(h('option', { value: '' }, '选择快照'), ...list.map((cp) => h('option', { value: cp.id }, snapshotLabel(cp))));
      sel.value = list.some((cp) => cp.id === id) ? id : id ? '' : fallback || '';
    }
    update();
  } };
}

function createComparisonPane(leaf, ctx) {
  const key = `checkpoint-compare:${leaf.id}`, at = focusRef(), hostApi = apiFor(at.hostID);
  let disposed = false, generation = 0, result = null;
  const safe = () => !disposed && stillFocused(at);
  const status = h('div.ck-compare-status', { role: 'status', 'aria-live': 'polite' });
  const error = h('div.error-text', { role: 'alert' });
  const endpoints = h('div.ck-compare-endpoints');
  const repos = h('div.ck-compare-repos');
  const symptom = h('textarea.text', { 'aria-label': '回归现象', rows: '3', placeholder: '例如：A 时可以保存，B 时点击保存报错。补充复现步骤或错误信息。', oninput: () => updateDraft() });
  const target = h('select.text', { 'aria-label': '定位回归的 Agent', onchange: () => updateDraft() });
  const draft = h('button.btn.sm.primary', { type: 'button', disabled: true, onclick: () => {
    if (!safe() || !result) return;
    try {
      draftTextToAgent({ run: target.value }, regressionMessage(result, symptom.value));
      toast('已放入 Agent 输入框，检查后发送');
    } catch (e) { toastError('放入输入框失败：', e); }
  } }, '交给 Agent 定位');
  const updateDraft = () => { draft.disabled = !safe() || !result || !target.value || !symptom.value.trim(); };
  const paintTargets = () => {
    const prev = target.value;
    const agents = reviewTargets().filter((a) => a.run && app.terms.get(a.terminal)?.agent?.run === a.run && app.terms.get(a.terminal).alive !== false);
    target.replaceChildren(h('option', { value: '' }, agents.length ? '选择 Agent' : '先在此工作区启动 Agent'), ...agents.map((a) => h('option', { value: a.run }, a.title || a.profile || a.run)));
    target.value = agents.some((a) => a.run === prev) ? prev : '';
    updateDraft();
  };
  const picker = snapshotPicker((a, b) => compare(a, b));
  const invalidate = () => {
    generation++; result = null; endpoints.replaceChildren(); repos.replaceChildren(); status.textContent = ''; status.classList.remove('ck-warning'); error.replaceChildren(); updateDraft();
  };
  for (const sel of [picker.a, picker.b]) sel.addEventListener('change', invalidate);
  const refresh = h('button.btn.sm', { type: 'button', onclick: () => load() }, '刷新列表');
  const load = async (a = picker.a.value, b = picker.b.value) => {
    invalidate();
    const mine = generation;
    try {
      const list = await hostApi.checkpoints(leaf.id);
      if (!safe() || mine !== generation) return;
      picker.set(list, a, b);
      if (a && b && (picker.a.value !== a || picker.b.value !== b)) throw new Error('选中的检查点已被清理，请重新选择 A / B');
      status.textContent = list.length < 2 ? '至少需要两个检查点。' : '选择 A / B，查看从 A 到 B 的变化。';
      paintTargets();
      if (a && b) await compare(a, b);
    } catch (e) { if (safe() && mine === generation) showError(error, e, '读取检查点失败：'); }
  };
  const review = (r, d) => {
    if (!safe()) return;
    const context = contextRoots(app.ws, ctx).includes(r.repo) ? ctx : rootKey(r.repo);
    openReview(context, { mode: 'refs', repo: r.repo, base: d.spec.base, head: d.spec.head });
  };
  const diff = (r, d, name) => d && h('section.ck-compare-diff', { dataset: { scope: name } },
    h('div.ck-compare-diff-head', h('b', name), hasCap(CAP.editor) ? h('button.btn.sm', { type: 'button', onclick: () => review(r, d) }, '打开 refs 审阅') : null),
    h('div.hint.ck-compare-refs', `${d.spec.base} → ${d.spec.head}`),
    h('pre', d.text || (d.truncated ? '差异未附：已达到摘要上限。' : '无差异')),
    d.truncated ? h('p.ck-warning', '此段已截断；打开 refs 审阅可查看完整差异。') : null);
  const compare = async (a, b) => {
    invalidate();
    const mine = generation;
    status.textContent = '正在读取快照差异…';
    try {
      const cmp = await hostApi.compareCheckpoint(leaf.id, a, { target: b });
      if (!safe() || mine !== generation) return;
      result = cmp;
      status.textContent = cmp.truncated ? comparisonLimit(cmp) : `${cmp.repos.length} 个仓库 · 工作树与暂存区 · A → B`;
      status.classList.toggle('ck-warning', !!cmp.truncated);
      endpoints.replaceChildren(...[['A', cmp.base], ['B', cmp.head]].map(([label, cp]) => h('div.ck-compare-endpoint',
        h('b', `快照 ${label} · ${snapshotLabel(cp)}`), h('div', cp.created), h('div.ck-compare-turn', snapshotTurn(cp)))));
      repos.replaceChildren(...cmp.repos.map((r) => h('details.ck-compare-repo', { open: true }, h('summary', r.name), h('div.hint', r.path),
        r.reason ? h('p.ck-warning', r.reason) : null, diff(r, r.worktree, '工作树'), diff(r, r.staged, '暂存区'), r.stagedReason ? h('p.ck-warning', r.stagedReason) : null)));
      paintTargets();
    } catch (e) {
      if (safe() && mine === generation) { status.textContent = ''; showError(error, e, '对比失败：'); }
    }
  };
  const el = h('div.pane.ck-compare-pane', { dataset: { pane: key } },
    h('div.ck-compare-toolbar', h('strong', '检查点时间旅行'), picker.el, refresh, createPaneCloseButton(() => closePane(key))),
    h('p.hint', 'A → B 按快照内容直接比较。交给 Agent 后可在输入框编辑，再手动发送。'), status, error,
    h('div.ck-compare-scroll', endpoints, repos),
    h('div.ck-compare-handoff', h('label', '回归现象', symptom), h('div.ck-compare-target', target, draft), h('span.hint', '仅填写输入框；保留已有草稿。')));
  el.addEventListener('focusin', () => notePaneFocus(key));
  el.addEventListener('mousedown', () => notePaneFocus(key));
  const offAgents = bus.on('agents', () => { if (safe()) paintTargets(); });
  return {
    kind: 'checkpoint-compare', id: leaf.id, key, ctx, el,
    label: () => '检查点对比', logo: () => icon('diff'), status: () => null, update() {}, refit() {},
    focus() { picker.a.focus({ preventScroll: true }); notePaneFocus(key); },
    select(a, b) { void load(a, b); },
    ensureOpen() { if (!result && !generation) void load(); },
    dispose() { disposed = true; generation++; offAgents?.(); },
  };
}
registerPaneType('checkpoint-compare', { create: (leaf, ctx) => leaf.id === app.wsId ? createComparisonPane(leaf, ctx) : null });

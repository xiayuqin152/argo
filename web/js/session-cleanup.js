import { h } from './util.js';
import { apiFor } from './api.js';
import { modal, toast, toastError } from './ui.js';
import { engineLabel } from './sessions-model.js';
import { sizeText } from './checkpoints-model.js';
import { vaultKey, vaultCleanupQuery, cleanupBatches } from './session-vault-model.js';

const CLEANUP_PAGE = 100;

function createSessionCleanupView(hostApi, plan, { onDone, onOpenTrash, isCurrent = () => true } = {}) {
  const entries = plan.entries || [];
  const selected = new Set(entries.map(vaultKey));
  const results = new Map();
  let page = 0, executing = false, stopped = false, deleted = 0, showTrash = false, dialog = null, executionError = '';
  const valid = () => !stopped && isCurrent();
  const succeeded = (entry) => !!results.get(vaultKey(entry))?.trash;
  const summary = h('div.vault-status', { role: 'status', 'aria-live': 'polite' });
  const all = h('input', { type: 'checkbox', 'aria-label': '全选过滤结果', onchange: (e) => {
    if (!valid()) return;
    selected.clear();
    if (e.target.checked) for (const entry of entries) if (!succeeded(entry)) selected.add(vaultKey(entry));
    paint();
  } });
  const list = h('div.session-cleanup-list', { role: 'list', 'aria-label': '清理计划精确清单' });
  const previous = h('button.btn.sm', { type: 'button', 'aria-label': '计划上一页', onclick: () => { page = Math.max(0, page - 1); paint(); } }, '上一页');
  const next = h('button.btn.sm', { type: 'button', 'aria-label': '计划下一页', onclick: () => { page++; paint(); } }, '下一页');
  const execute = h('button.btn.danger', { type: 'button', 'aria-label': '确认批量清理', onclick: run }, '确认移入回收站');
  const openTrash = h('button.btn.sm', { type: 'button', hidden: true, onclick: () => {
    if (!valid()) return;
    dialog?.close(null); onOpenTrash?.();
  } }, '在回收站查看/撤销');
  const node = h('section.session-cleanup', { 'aria-label': '批量清理计划', dataset: { draft: 'off' } },
    h('p.hint', `快照 ${plan.generation}：按当前过滤条件生成。执行只使用下面精确列出的会话，并再次检查日志指纹和活跃占用。`),
    summary, h('label.session-cleanup-all', all, '全选过滤结果'), list,
    h('div.vault-pagination', previous, next),
    h('div.session-cleanup-actions', execute, openTrash));

  function paint() {
    const current = valid(), pending = entries.filter((entry) => !succeeded(entry));
    const pages = Math.max(1, Math.ceil(entries.length / CLEANUP_PAGE));
    page = Math.min(page, pages - 1);
    const rows = entries.slice(page * CLEANUP_PAGE, (page + 1) * CLEANUP_PAGE);
    list.replaceChildren(...rows.map((entry) => {
      const key = vaultKey(entry), result = results.get(key);
      const checkbox = h('input', { type: 'checkbox', checked: selected.has(key), disabled: executing || !current || !!result?.trash, 'aria-label': `选择 ${entry.engine} ${entry.id}`, onchange: (e) => {
        if (!valid() || succeeded(entry)) return;
        if (e.target.checked) selected.add(key); else selected.delete(key);
        paint();
      } });
      return h('article.session-cleanup-row', { role: 'listitem', dataset: { session: entry.id, engine: entry.engine } },
        checkbox,
        h('div.session-cleanup-main',
          h('strong', `${engineLabel(entry.engine)} · ${entry.id}`),
          h('code.session-cleanup-path', entry.path),
          h('div.sub', `${sizeText(entry.size)}${entry.error ? ` · ${entry.error}` : ''}`)),
        result?.trash ? h('span.session-cleanup-done', '已移入回收站') : '',
        result?.error ? h('p.error-text', { role: 'alert' }, result.error) : '');
    }));
    const bytes = entries.reduce((sum, entry) => sum + (selected.has(vaultKey(entry)) ? entry.size : 0), 0);
    summary.textContent = `已选择 ${selected.size} / ${entries.length} 个会话，共 ${sizeText(bytes)}；第 ${page + 1} / ${pages} 页${deleted ? `；已移入 ${deleted} 个` : ''}${executionError ? `；${executionError}` : ''}`;
    summary.setAttribute('role', executionError ? 'alert' : 'status');
    all.checked = pending.length > 0 && selected.size === pending.length;
    all.indeterminate = selected.size > 0 && selected.size < pending.length;
    all.disabled = executing || !current || pending.length === 0;
    previous.disabled = executing || !current || page === 0;
    next.disabled = executing || !current || page >= pages - 1;
    execute.disabled = executing || !current || selected.size === 0;
    execute.textContent = executing ? '正在移入回收站…' : deleted === entries.length ? '已全部移入回收站' : deleted && selected.size === 0 ? `已移入 ${deleted} 个，剩余 ${entries.length - deleted} 个` : deleted ? `重试选中的 ${selected.size} 个会话` : `确认将 ${selected.size} 个会话移入回收站`;
    openTrash.hidden = !showTrash;
  }

  async function run() {
    if (executing || !selected.size || !valid()) return;
    executing = true; showTrash = true; executionError = ''; paint();
    const batches = cleanupBatches(entries.filter((entry) => !succeeded(entry)), selected);
    try {
      for (const items of batches) {
        if (!valid()) break;
        const response = await hostApi.executeSessionCleanupPlan(plan.plan, { generation: plan.generation, confirm: true, items });
        if (!valid()) break;
        for (const result of response.results || []) {
          const key = vaultKey(result);
          if (results.get(key)?.trash) continue;
          results.set(key, result);
          if (result.trash) { deleted++; selected.delete(key); }
        }
        paint();
      }
    } catch (e) {
      if (valid()) executionError = `批量清理中断：${e.message}。已确认移入 ${deleted} 个；其余结果请先查看回收站`;
    }
    executing = false;
    if (valid()) paint();
    try {
      if (isCurrent()) await onDone?.();
    } catch (e) { if (isCurrent()) toastError('历史列表刷新失败：', e); }
  }

  paint();
  return { node, run, setDialog(ctl) { dialog = ctl; }, dispose() { stopped = true; } };
}

export async function openSessionCleanup(hostID, filters, options = {}) {
  const { signal, isCurrent = () => true } = options;
  const current = () => !signal?.aborted && isCurrent();
  const hostApi = apiFor(hostID);
  let plan;
  try { plan = await hostApi.createSessionCleanupPlan(vaultCleanupQuery(filters), signal); }
  catch (e) { if (!current()) return; throw e; }
  if (!current()) return;
  if (!plan.entries?.length) { toast('当前过滤条件没有可清理的会话'); return; }
  const view = createSessionCleanupView(hostApi, plan, { ...options, isCurrent: current });
  let dialog = null;
  const cancel = () => { view.dispose(); dialog?.close(null); };
  signal?.addEventListener('abort', cancel, { once: true });
  try {
    await modal({ title: '批量清理计划', body: view.node, buttons: [{ label: '关闭', value: null }], init: (ctl) => {
      dialog = ctl; view.setDialog(ctl); ctl.box.classList.add('session-cleanup-dialog');
    } });
  } finally {
    signal?.removeEventListener('abort', cancel);
    view.dispose();
  }
}

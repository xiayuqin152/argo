import { h } from './util.js';
import { apiFor } from './api.js';
import { modal, toast, toastError } from './ui.js';
import { fullText } from './time-text.js';
import { engineLabel } from './sessions-model.js';

const TRASH_PAGE = 100;

function createSessionTrashView(hostApi, { onRestored } = {}) {
  let offset = 0, nextOffset = 0, generation = 0, request = null, stopped = false, restoring = false;
  const status = h('div.vault-status', { role: 'status', 'aria-live': 'polite' });
  const warnings = h('div.session-trash-warnings', { role: 'status', 'aria-live': 'polite' });
  const list = h('div.session-trash-list', { role: 'list', 'aria-label': '已删除的会话' });
  const previous = h('button.btn.sm', { type: 'button', onclick: () => load(Math.max(0, offset - TRASH_PAGE)) }, '上一页');
  const next = h('button.btn.sm', { type: 'button', onclick: () => load(nextOffset) }, '下一页');
  const refresh = h('button.btn.sm', { type: 'button', onclick: () => load(offset) }, '刷新');
  const pager = h('div.vault-pagination', previous, next);
  const node = h('section.session-trash', { 'aria-label': '会话回收站' },
    h('p.hint', '删除的会话保留 7 天。恢复到原日志路径，不会覆盖已有文件。'),
    h('div.session-trash-toolbar', refresh), status, warnings, list, pager);

  function paint(entries) {
    list.replaceChildren();
    if (!entries.length) {
      list.append(h('p.hint', '回收站为空'));
      return;
    }
    for (const entry of entries) {
      const error = h('p.error-text', { role: 'alert', hidden: true });
      const restore = h('button.btn.sm.primary', { type: 'button', 'aria-label': `恢复 ${entry.id}`, onclick: async () => {
        if (stopped || restoring) return;
        restoring = true;
        restore.disabled = true; refresh.disabled = true; previous.disabled = true; next.disabled = true;
        error.hidden = true; error.textContent = '';
        try {
          await hostApi.restoreSession(entry.token);
        } catch (e) {
          if (stopped) return;
          restoring = false;
          restore.disabled = false; refresh.disabled = false;
          previous.disabled = offset === 0; next.disabled = !nextOffset;
          error.textContent = `恢复失败：${e.message}`;
          error.hidden = false;
          return;
        }
        restoring = false;
        toast('已恢复会话');
        const target = entries.length === 1 && offset > 0 ? Math.max(0, offset - TRASH_PAGE) : offset;
        if (!stopped) await load(target);
        try { await onRestored?.(entry); }
        catch (e) { toastError('会话已恢复，但历史列表刷新失败：', e); }
      } }, '恢复');
      list.append(h('article.session-trash-row', { role: 'listitem', dataset: { session: entry.id, engine: entry.engine } },
        h('div.session-trash-main',
          h('strong', `${engineLabel(entry.engine)} · ${entry.id}`),
          h('code.session-trash-path', entry.originalPath),
          h('div.sub', ['删除时间 ', h('time', { datetime: entry.deletedAt }, fullText(entry.deletedAt))]),
          h('div.sub', ['过期时间 ', h('time', { datetime: entry.expiresAt }, fullText(entry.expiresAt))])),
        restore, error));
    }
  }

  async function load(target = offset) {
    if (stopped) return;
    const mine = ++generation;
    request?.abort(); const ctl = request = new AbortController();
    refresh.disabled = true; previous.disabled = true; next.disabled = true;
    status.setAttribute('role', 'status'); status.textContent = '读取回收站…';
    try {
      const page = await hostApi.sessionTrash({ offset: target, limit: TRASH_PAGE }, ctl.signal);
      if (stopped || mine !== generation) return;
      offset = page.offset ?? target; nextOffset = page.nextOffset || 0;
      paint(page.entries || []);
      status.textContent = `共 ${page.total || 0} 个可恢复会话`;
      warnings.textContent = (page.warnings || []).join('；');
      refresh.disabled = false; previous.disabled = offset === 0; next.disabled = !nextOffset;
    } catch (e) {
      if (e.name === 'AbortError' || stopped || mine !== generation) return;
      status.setAttribute('role', 'alert'); status.textContent = `读取回收站失败：${e.message}`;
      list.replaceChildren(); warnings.textContent = '';
      refresh.disabled = false;
    } finally {
      if (request === ctl) request = null;
    }
  }

  return { node, load, dispose() { stopped = true; generation++; request?.abort(); } };
}

// The dialog and every restore stay bound to the host that owned the Vault.
// The shared modal closes on a host switch and restores keyboard focus.
export async function openSessionTrash(hostID, options = {}) {
  const view = createSessionTrashView(apiFor(hostID), options);
  view.load();
  try {
    await modal({ title: '会话回收站', body: view.node, buttons: [{ label: '关闭', value: null }], init: (ctl) => ctl.box.classList.add('session-trash-dialog') });
  } finally {
    view.dispose();
  }
}

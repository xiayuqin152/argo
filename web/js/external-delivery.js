import { h } from './util.js';
import { app } from './state.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { modal, toast } from './ui.js';
import { externalCompactCommand } from './external-sessions-model.js';
import { fullText } from './time-text.js';

// Keep asynchronous actions on the host/workspace that opened the editor.
export async function openExternalDelivery(row) {
  const ws = app.wsId, hostID = row.hostID;
  const expected = row.expected && structuredClone(row.expected);
  const client = apiFor(hostID), query = { ws, engine: row.engine, ...(row.source ? { source: row.source } : {}) };
  const input = h('textarea.text', { rows: 5, 'aria-label': '发给会话', placeholder: '输入回答或下一步要做的事' });
  const error = h('p.error-text', { role: 'alert', hidden: true });
  const history = h('ol.external-delivery-history', { 'aria-label': '发送记录' });
  let sending = false;
  const checkScope = () => {
    if (activeHostID() !== hostID || app.wsId !== ws) throw new Error('主机或工作区已切换，请重新打开这个会话');
  };
  const showError = (e) => { error.textContent = e.message; error.hidden = false; };
  async function refresh() {
    try {
      checkScope();
      const v = await client.sessionWakes(row.id, query);
      history.replaceChildren(...(v.items || []).slice(-10).reverse().map((it) => h('li',
        h('span', `${fullText(it.finishedAt || it.notBefore || it.createdAt)} · ${{ pending: '等待发送', delivered: '已发送', discarded: '已停止发送', cancelled: '已取消' }[it.status] || it.status}`),
        it.reason ? h('p', it.reason) : null,
        it.status === 'pending' ? h('button.btn.sm', { type: 'button', onclick: async () => {
          try { checkScope(); await client.cancelSessionWake(row.id, it.id, query); await refresh(); } catch (e) { showError(e); }
        } }, '取消') : null)));
      if (!history.children.length) history.append(h('li', '还没有发送记录'));
    } catch (e) { showError(e); }
  }
  async function send(text = input.value, source = '') {
    if (sending) return false;
    if (!text.trim()) { showError(new Error('先写点要发的内容')); input.focus(); return false; }
    sending = true;
    try {
      checkScope();
      if (!expected) throw new Error('缺少会话身份，请重新打开这个会话');
      await client.sendSession(row.id, query, { text, source, expected });
      toast('已在 tmux 里发送');
      return true;
    } catch (e) { showError(e); await refresh(); return false; }
    finally { sending = false; }
  }
  const buttons = [{ label: '关闭', value: null }];
  if (externalCompactCommand(row)) buttons.push({ label: '现在压缩', onClick: () => send('/compact', 'compact') });
  buttons.push({ label: '继续', onClick: () => { input.value = '继续'; return send(); } }, { label: '发送', primary: true, onClick: () => send() });
  const body = h('div.external-delivery', h('p', row.host || 'tmux'), h('p.hint', '直接发到原会话。输入框有内容、正在运行或弹出对话框时会停止发送，原因会留在记录里。'), input, error, h('h3', '最近的发送记录'), history);
  void refresh();
  await modal({ title: '在 tmux 里发送', body, buttons, init: () => input.focus() });
}

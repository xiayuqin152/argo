// Linux installs rg in the background. Other hosts only need a manual recheck.
import { h } from './util.js';
import { api } from './api.js';
import { dependencyError, localSearchHint } from './dependency-error.js';
import { errorDetails } from './error-detail.js';
import { errorLine } from './error-model.js';

export function searchInstallView({ health = null, onReady, client = api, visible = () => !document.hidden } = {}) {
  const title = '搜索工具 rg';
  const node = h('div.dependency-install', { role: 'status', 'aria-live': 'polite' });
  let running = false, timer = null, request = null, generation = 0, retrying = false, rendered = '';
  const mb = n => (Math.max(0, Number(n) || 0) / 1048576).toFixed(1);
  const managed = () => health?.installations?.rg?.managed !== false;
  function render(error = '') {
    const status = health?.installations?.rg || { state: 'idle' };
    let text = `正在准备${title}…`;
    if (status.state === 'downloading') {
      const size = status.total > 0 ? `${mb(status.done)} / ${mb(status.total)} MB` : `已下载 ${mb(status.done)} MB`;
      text = `正在安装 ${title}（${size}）…`;
    } else if (status.state === 'installing') text = `正在校验并安装 ${title}…`;
    const automatic = managed();
    const failure = automatic && status.state === 'failed' ? dependencyError(status.error || '') : null;
    if (!automatic) text = localSearchHint;
    if (failure) text = `${title} 安装失败：${failure.summary}`;
    // Polls that do not change the view must preserve keyboard focus.
    const key = JSON.stringify([text, error, status.state, retrying, failure?.detail, failure?.network]);
    if (key === rendered) return;
    rendered = key;
    const kids = [];
    if (failure) {
      // One readable line; the raw Go error is available but does not fill the
      // panel, and its repeated proxy advice is gone (OR-011).
      kids.push(h('p.dependency-summary', { title: failure.detail || failure.summary }, text));
      const raw = failure.detail !== failure.summary && errorDetails(failure.detail, { label: '原始错误' });
      if (raw) kids.push(raw);
    } else {
      kids.push(h('p', text));
    }
    if (error) kids.push(h('p', `读取安装状态失败：${error}`));
    if (!automatic || failure || error) {
      kids.push(h('div.dependency-actions',
        h('button.btn.sm', {
          type: 'button', disabled: retrying,
          onclick: failure ? retry : refresh,
        }, !automatic ? '重新检测' : retrying ? '重试中…' : '重试'),
        failure?.network ? h('button.btn.sm', {
          type: 'button',
          onclick: () => { void import('./settings.js').then((m) => m.openSettings('network')); },
        }, '去设置 › 连接与网络') : null));
    }
    node.replaceChildren(...kids);
  }
  async function refresh() {
    if (!running || request || !visible()) return;
    if (!node.isConnected) { stop(); return; }
    clearTimeout(timer);
    const mine = generation, controller = new AbortController();
    request = controller;
    try {
      health = await client.health({ quiet: true, signal: controller.signal });
      if (!running || mine !== generation) return;
      if (health?.rg === true) { stop(); await onReady?.(); return; }
      render();
    } catch (e) {
      if (running && mine === generation && e.name !== 'AbortError') render(errorLine(e));
    } finally {
      if (request === controller) request = null;
      if (running && mine === generation && managed()) timer = setTimeout(refresh, 1000);
    }
  }
  async function retry() {
    if (retrying || !running) return;
    retrying = true; render();
    const mine = generation;
    try {
      await client.retryDependency('rg');
      if (running && mine === generation) { health = null; render(); }
    } catch (e) {
      if (running && mine === generation) render(errorLine(e));
    } finally {
      retrying = false;
      if (running && mine === generation) { render(); await refresh(); }
    }
  }
  function start() {
    if (running) return;
    running = true; generation++;
    document.addEventListener('visibilitychange', refresh);
    if (managed()) refresh();
  }
  function stop() {
    running = false; generation++;
    clearTimeout(timer); timer = null;
    request?.abort(); request = null;
    document.removeEventListener('visibilitychange', refresh);
  }
  render();
  return { node, start, stop };
}

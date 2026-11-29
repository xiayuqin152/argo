import { activeHostID } from './host-client.js';
// Settings › 数据与隐私 (FT14-02): a read-only inventory of what Argo keeps
// on this window's host (GET /api/storage, stat only) and on this Mac, and of
// what leaves the machine (notification targets, the daily digest). Every
// cleanup button calls the owning module's existing flow: the uploads and
// Agent downloads expiry sweep, the checkpoint list with its confirmed
// 「清理旧检查点」, worktree management, the shell's browsing-history clear.
// Nothing here deletes on its own. The checkpoint and worktree dialogs are
// imported on click: settings.js loads this file, and their import chains
// (review, editor) do not belong in the settings page's.
import { h, asset, morph } from './util.js';
import { api } from './api.js';
import { app } from './state.js';
import { toast, toastError } from './ui.js';
import { register } from './commands.js';
import { inNativeShell, post, shellHas, shellUpgradeToast, SHELL_CAP } from './bridge.js';
import { openSettings } from './settings.js';
import { rows, outbound, cleanedText } from './data-privacy-model.js';

if (!document.querySelector('link[data-loom="data-privacy"]')) {
  document.head.append(h('link', { rel: 'stylesheet', href: asset('/css/data-privacy.css'), dataset: { loom: 'data-privacy' } }));
}

register('dataPrivacy', { title: '数据与隐私…', category: '视图', icon: 'folder', run: () => openSettings('privacy') });

const CLI_NOTE = 'Agent 自己的会话记录在各 CLI 的目录里（~/.claude/projects、~/.codex/sessions 等），不归 Argo 管理，这里不统计也不清理。';

// The page's category body; rendered once per settings page (keep: true).
// The summary is read when the panel first shows, not on every settings open.
export function dataPrivacySettings(box) {
  const status = h('p.hint', { role: 'status' }, '正在统计…');
  const local = h('div.dp-local');
  const away = h('div.dp-list');
  const mac = inNativeShell() ? macGroup() : null;
  const refresh = h('button.btn.sm', { type: 'button', dataset: { key: 'dp-refresh' }, onclick: () => { if (refresh.getAttribute('aria-busy') !== 'true') load(); } }, '重新统计');
  box.append(...[
    h('h2.settings-h', '数据与隐私'),
    h('p.settings-desc', '这台远程和这台 Mac 上 Argo 存了什么、存多久、占多大，以及哪些内容会发出这台机器。清理按钮只执行各功能自己的清理，删除前会按原来的方式确认。'),
    h('div.set-group', h('div.dp-head', h('h3', '这台远程上'), refresh), status, local),
    mac,
    h('div.set-group', h('div.dp-head', h('h3', '会离开这台机器的'),
      h('button.btn.sm', { type: 'button', onclick: () => openSettings('notify') }, '通知设置…')), away),
    h('p.hint.dp-note', CLI_NOTE)].filter(Boolean));

  let view = null;
  let seq = 0;
  const load = async () => {
    const my = ++seq;
    refresh.setAttribute('aria-busy', 'true');
    const [st, nt, dg] = await Promise.allSettled([
      api.storage(), api.notifyTargets(), api.digestSettings()]);
    if (my !== seq) return;
    refresh.removeAttribute('aria-busy');
    if (st.status === 'fulfilled') { view = st.value; status.hidden = true; }
    else { status.hidden = false; status.textContent = '统计失败：' + (st.reason?.message || st.reason); }
    paintLocal();
    morph(away, nt.status === 'fulfilled'
      ? outbound(nt.value, dg).map(outRow)
      : [h('p.error-text', { key: 'err', role: 'alert' }, '读取通知目标失败：' + (nt.reason?.message || nt.reason))]);
  };

  const paintLocal = () => {
    if (!view) return;
    morph(local, rows(view).map((g) => h('div.dp-group', { key: g.title },
      h('h4.dp-group-title', g.title), ...g.items.map(itemRow))));
  };

  const clean = async (id, btn) => {
    // aria-busy, not disabled: disabling the focused button drops focus.
    if (btn.getAttribute('aria-busy') === 'true') return;
    const before = view?.items.find((x) => x.id === id);
    btn.setAttribute('aria-busy', 'true');
    try {
      const after = await api.cleanStorage(id);
      view = { ...view, items: view.items.map((x) => (x.id === id ? after : x)) };
      toast(cleanedText(before, after, after.keep));
      paintLocal();
    } catch (e) {
      toastError('清理失败：', e);
      load(); // part of it may be gone: show what is left
    }
    finally { btn.removeAttribute('aria-busy'); }
  };

  const action = (r) => {
    if (r.clean === 'expired') {
      // currentTarget: morph keeps the old button and runs this closure on it.
      return h('button.btn.sm', { type: 'button', dataset: { key: 'dp-clean-' + r.id }, title: '删除已超过保留期的文件（和自动清理相同）', onclick: (e) => clean(r.id, e.currentTarget) }, '清理过期');
    }
    if (r.id === 'checkpoints') {
      return h('button.btn.sm', { type: 'button', dataset: { key: 'dp-ck' }, title: '当前工作区的检查点、占用和「清理旧检查点」', onclick: () => import('./checkpoints.js').then((m) => m.openCheckpoints(app.ws)) }, '检查点…');
    }
    if (r.id === 'worktrees') {
      return h('button.btn.sm', { type: 'button', dataset: { key: 'dp-wt' }, onclick: () => import('./worktrees.js').then((m) => m.openWorktrees()) }, '工作树管理…');
    }
    return null;
  };

  const itemRow = (r) => h('div.set-row.dp-row', { key: r.id, dataset: { item: r.id } },
    h('div.lbl', r.label,
      h('small', [r.what, r.keep].filter(Boolean).join(' · ')),
      h('small.dp-path', { title: r.path }, r.path),
      ...r.also.map((p) => h('small.dp-path', { title: p }, p)),
      r.error ? h('small.dp-error', '部分内容读不到：' + r.error) : null),
    r.size ? h('span.dp-size', { title: r.files }, r.size) : null,
    action(r));

  const outRow = (r) => h('div.set-row.dp-row', { key: r.id, dataset: { out: r.id } },
    h('div.lbl', r.label, h('small', r.detail)),
    h('span.dp-state', { dataset: { state: r.state } }, r.state));

  // First paint when the panel becomes visible (it is hidden until chosen).
  const seen = new IntersectionObserver((entries) => {
    if (!entries.some((e) => e.isIntersecting)) return;
    seen.disconnect();
    load();
  });
  seen.observe(box);
}

// The Mac shell's own stores: nothing is measured on the dev machine side.
function macGroup() {
  const canClear = shellHas(SHELL_CAP.browserHistory);
  return h('div.set-group',
    h('div.dp-head', h('h3', '这台 Mac 上')),
    h('div.set-row.dp-row', { dataset: { item: 'macHistory' } },
      h('div.lbl', 'Argo 浏览器的浏览历史', h('small', '地址栏补全用；按远程分开保存，每台最多 1000 条，超出时删掉最久没访问的，不上传远程')),
      h('button.btn.sm', { type: 'button', 'aria-disabled': canClear ? 'false' : 'true', title: canClear ? '' : shellUpgradeToast('清除浏览历史'),
        onclick: () => {
          if (!canClear) { toast(shellUpgradeToast('清除浏览历史'), 'warn'); return; }
          // The shell asks for a native confirmation before removing anything.
          post({ type: 'browser', hostID: activeHostID(), op: 'browserHistory', ws: app.wsId, action: 'clear' });
        } }, '清除浏览历史…')),
    h('div.set-row.dp-row', { dataset: { item: 'macWebData' } },
      h('div.lbl', 'Argo 浏览器的 Cookie 与网站数据', h('small', '登录状态、缓存等，按远程分开保存在这台 Mac 的 WebKit 数据里，一直保留；第三方 Cookie 的开关在「浏览器」里'))),
    h('div.set-row.dp-row', { dataset: { item: 'macPageState' } },
      h('div.lbl', '页面状态副本', h('small', '布局、最近使用等页面状态的备份，换端口或升级后用它恢复；每台远程最多 1000 项、1 MiB'))));
}

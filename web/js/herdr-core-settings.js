// Settings › 终端与显示 › 终端运行时（herdr-core）.
// Reads status read-only via GET /api/runtime/herdr-core and performs
// zero-drop hot-restart updates via POST /api/runtime/herdr-core/update.
import { h, put } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { toast, toastError } from './ui.js';
import { errorLine } from './error-model.js';
import { herdrCoreStatusView, herdrCoreUpdateSummary, validateHerdrCoreVersion } from './herdr-core-model.js';

export function herdrCoreSettings(opts = {}) {
  const hostApi = opts.api || apiFor(activeHostID());
  let loadSeq = 0;
  let updating = false;
  let canUpdateNow = true;

  const badgeDot = h('span.hc-dot', { 'aria-hidden': 'true' });
  const badgeText = h('span', '读取中…');
  const badge = h('span.hc-badge', { dataset: { state: 'unknown' } }, badgeDot, badgeText);
  const summary = h('small.hc-summary', '正在读取终端运行时状态…');
  const metaList = h('dl.hc-meta');
  const feedback = h('p.hc-feedback', { role: 'status', 'aria-live': 'polite', hidden: true });

  const versionInput = h('input.text.hc-version-input', {
    type: 'text',
    spellcheck: 'false',
    autocomplete: 'off',
    placeholder: '最新稳定版（如 0.1.22）',
    'aria-label': '指定 herdr-core 版本',
  });
  const forceBox = h('input', { type: 'checkbox', 'aria-label': '强制覆盖或降级 herdr-core 版本' });

  const refreshBtn = h('button.btn.sm', { type: 'button', onclick: () => load() }, '刷新');
  const updateLatestBtn = h('button.btn.sm', { type: 'button', onclick: () => runUpdate({ latest: true }) }, '更新到最新');
  const applyVersionBtn = h('button.btn.sm', { type: 'button', onclick: () => runUpdate({ latest: false }) }, '安装 / 切换');

  const syncButtons = () => {
    const disabled = updating || !canUpdateNow;
    refreshBtn.disabled = updating;
    updateLatestBtn.disabled = disabled;
    applyVersionBtn.disabled = disabled;
    versionInput.disabled = disabled;
    forceBox.disabled = disabled;
  };

  const setFeedback = (text, kind = 'info') => {
    const msg = String(text ?? '').trim();
    feedback.hidden = !msg;
    feedback.dataset.kind = kind;
    feedback.setAttribute('role', kind === 'error' ? 'alert' : 'status');
    put(feedback, msg || null);
  };

  const paint = (raw) => {
    const view = herdrCoreStatusView(raw);
    canUpdateNow = view.canUpdate;
    badge.dataset.state = view.state;
    put(badgeText, view.stateLabel);
    put(summary, view.summaryLine);
    put(metaList, ...view.metaRows.map((row) => h('div.hc-meta-row',
      h('dt', row.label),
      h('dd', row.mono ? h('code', row.value) : row.value))));
    if (view.error) {
      setFeedback(view.error, 'error');
    } else if (!updating) {
      setFeedback('');
    }
    syncButtons();
  };

  const load = async () => {
    const seq = ++loadSeq;
    refreshBtn.disabled = true;
    try {
      const data = await hostApi.herdrCoreRuntime();
      if (seq !== loadSeq) return;
      paint(data);
    } catch (e) {
      if (seq !== loadSeq) return;
      canUpdateNow = true;
      badge.dataset.state = 'bad';
      put(badgeText, '读取失败');
      put(summary, '无法读取 herdr-core 运行时状态');
      put(metaList);
      setFeedback(`读取失败：${errorLine(e)}`, 'error');
      syncButtons();
    }
  };

  const runUpdate = async ({ latest }) => {
    if (updating) return;
    let body = {};
    if (!latest) {
      const check = validateHerdrCoreVersion(versionInput.value);
      if (!check.ok) {
        setFeedback(check.error, 'error');
        return;
      }
      body = {
        ...(check.version ? { version: check.version } : {}),
        ...(forceBox.checked ? { force: true } : {}),
      };
    }
    updating = true;
    syncButtons();
    setFeedback(body.version ? `正在更新 herdr-core 至 v${body.version} 并热重启…` : '正在检查并更新 herdr-core 至最新稳定版…', 'info');
    try {
      const res = await hostApi.updateHerdrCoreRuntime(body);
      const msg = herdrCoreUpdateSummary(res);
      toast(msg);
      if (!latest && res?.version) {
        versionInput.value = '';
        forceBox.checked = false;
      }
      updating = false;
      await load();
      setFeedback(msg, 'ok');
    } catch (e) {
      updating = false;
      syncButtons();
      const msg = `更新失败：${errorLine(e)}`;
      setFeedback(msg, 'error');
      toastError('更新 herdr-core 失败：', e);
    }
  };

  const root = h('div.set-group.hc-settings', { dataset: { key: 'herdrCore' } },
    h('h3', { id: 'herdr-core-h' }, '终端运行时（herdr-core）'),
    h('p.settings-desc', 'Argo 通过 herdr-core 托管持久终端，并与 Persona / Herdr App 共享终端与布局。更新采用零中断热重启，不关闭现有终端。'),
    h('div.set-row', { dataset: { key: 'herdrCoreRuntime' } },
      h('div.lbl',
        h('span.hc-title-line', '运行状态', badge),
        summary),
      h('div.hc-actions', refreshBtn, updateLatestBtn)),
    metaList,
    h('div.set-row', { dataset: { key: 'herdrCoreVersion' } },
      h('div.lbl', '指定版本更新',
        h('small', '留空更新到官方最新稳定版；填具体版本号（如 0.1.22）可切换版本。勾选强制允许降级或覆盖同版本')),
      h('div.hc-update-controls',
        versionInput,
        h('label.hc-force', forceBox, '强制'),
        applyVersionBtn)),
    feedback);

  load();
  return root;
}

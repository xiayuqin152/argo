// 设置 › Agent › 「CLI 设置里的环境变量」. Claude Code copies the strings of a
// settings file's `env` into its process as they are, and Codex does the same
// with `shell_environment_policy.set` of config.toml, so `"PATH": "/a:$PATH"`
// replaces the whole PATH (internal/clienv). The group shows only when the
// host's scan finds such a value: the files and key names, what the PATH loses,
// and for the user's own settings.json or config.toml 「修复预览」 — the
// one-line diff of PATH — and only 「确认修改」 writes it (the old file is kept
// as .bak).
//
// Every host checks its own files: the group reads and fixes the host the
// settings page was opened for (apiFor), never the page's own machine.
import { h } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { modal, toast, toastError } from './ui.js';
import { errorView, showError } from './error-detail.js';
import { SCOPE_TEXT, hasFindings, introText, keysText, lossText, fixNoteText, manualText, unreadText, omittedText } from './cli-env-model.js';

// Whether the last scan found something, per host, for the settings search.
const foundByHost = new Map();
export const cliEnvFound = () => !!foundByHost.get(activeHostID());

export function cliEnvSettings() {
  const hostID = activeHostID();
  const hostApi = apiFor(hostID);
  let previewing = false;
  const body = h('div.cli-env-body', { role: 'status', 'aria-live': 'polite' });
  const box = h('div.set-group.cli-env', { role: 'group', 'aria-labelledby': 'cli-env-h', hidden: true },
    h('h3#cli-env-h', 'CLI 设置里的环境变量'), body);
  const visibleBox = () => {
    if (activeHostID() !== hostID || !box.isConnected) return false;
    for (let p = box; p; p = p.parentElement) if (p.hidden) return false;
    return true;
  };

  const load = async () => {
    try {
      const report = await hostApi.cliEnv();
      const has = hasFindings(report);
      foundByHost.set(hostID, has);
      if (activeHostID() !== hostID || !box.isConnected) return;
      box.hidden = !has;
      body.replaceChildren(...render(report));
    } catch (e) {
      foundByHost.set(hostID, false);
      if (activeHostID() !== hostID || !box.isConnected) return;
      // A host on an older Argo has no such check: nothing to show there.
      if (e?.status === 404) { box.hidden = true; return; }
      box.hidden = false;
      body.replaceChildren(h('p.error-text', { role: 'alert' }, errorView(e, '检查 CLI 设置失败：')));
    }
  };

  const render = (report) => [
    h('p.settings-desc', introText(report)),
    ...(report.files || []).map((f) => h('div.cli-env-file', { dataset: { scope: f.scope, tool: f.tool } },
      h('div.cli-env-path', h('code', f.path), h('span.cli-env-scope', SCOPE_TEXT[f.scope] || f.scope)),
      h('div.cli-env-note', keysText(f)),
      lossText(f) ? h('div.cli-env-loss', lossText(f)) : null,
      f.fixable
        ? h('button.btn.sm.cli-env-preview', { type: 'button', onclick: () => previewDialog(f.path) }, '修复预览')
        : h('div.cli-env-manual', manualText(f)))),
    omittedText(report) ? h('p.hint', omittedText(report)) : null,
    ...(report.unread || []).map((u) => h('p.cli-env-unread', unreadText(u))),
  ].filter(Boolean);

  async function previewDialog(file) {
    if (previewing) return;
    previewing = true;
    try {
      let plan;
      try { plan = await hostApi.cliEnvPreview(file); } catch (e) {
        if (visibleBox()) toastError('生成修复预览失败：', e);
        return;
      }
      if (!visibleBox()) return;
      const diff = h('pre.cli-env-diff', { tabindex: 0, 'aria-label': '修复预览：要改的一行' });
      const fill = () => diff.replaceChildren(...diffLines(plan.diff));
      fill();
      const note = h('p.hint', fixNoteText(plan));
      const err = h('div.error-text', { role: 'alert' });
      await modal({
        title: '修复 CLI 设置里的 PATH',
        body: [h('p', h('code', plan.file)), diff, note, err],
        buttons: [
          { label: '取消', value: null },
          { label: '确认修改', primary: true, onClick: async () => {
            err.replaceChildren();
            try {
              const res = await hostApi.cliEnvFix(plan.file, plan.revision);
              toast(`已修改 ${res.file}，旧文件备份在 ${res.backup}`);
              await load();
              return true;
            } catch (e) {
              if (e.status === 409) {
                // The file or the login shell's PATH changed since the preview: show the new diff.
                try {
                  plan = await hostApi.cliEnvPreview(file);
                  fill();
                  err.replaceChildren('设置文件或登录 shell 的 PATH 在预览后变了，上面已按最新内容重新生成：请再核对一遍，再点「确认修改」');
                } catch (e2) { showError(err, e2, '重新生成预览失败：'); }
                return false;
              }
              showError(err, e, '修改失败：');
              return false;
            }
          } },
        ],
      });
    } finally { previewing = false; }
  }

  load();
  return box;
}

// diffLines splits the preview into lines marked as removed or added.
export function diffLines(text) {
  return String(text || '').split('\n').filter((l) => l !== '').map((l) => {
    const kind = l.startsWith('---') || l.startsWith('+++') ? 'head' : l.startsWith('-') ? 'del' : l.startsWith('+') ? 'add' : '';
    return h('div.cli-env-line' + (kind ? '.' + kind : ''), l);
  });
}

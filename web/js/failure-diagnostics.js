// 「复制失败诊断…」: use the existing health/redact endpoints and show the
// redacted failure first, then fill optional versions. No doctor run, log
// collection, backend service or clipboard write until the user presses 复制.
import { apiFor } from './api.js';
import * as bridge from './bridge.js';
import { h, modKey } from './util.js';
import { bus } from './util.js';
import { modal, toast } from './ui.js';
import { writeClipboard } from './clipboard.js';
import { errorLine } from './error-model.js';
import { failureDiagnosticText } from './failure-diagnostics-model.js';

let opening = null;
for (const event of ['host', 'workspace', 'context']) bus.on(event, () => opening?.cancel());

function preview(text, masked, versionError, onClose) {
  const area = h('textarea.text.failure-diagnostics-text', { 'aria-label': '失败诊断（可编辑）', spellcheck: 'false', rows: '18' });
  area.value = text;
  let lastText = text;
  const versionNote = h('p.hint.failure-diagnostics-version', { role: 'note' });
  const fallback = h('p.hint.failure-diagnostics-fallback', { role: 'note' });
  const promise = modal({
    title: '复制失败诊断',
    body: h('div', area,
      masked ? h('p.hint', { role: 'note' }, '已隐去疑似凭据（token、密钥、Authorization 等），显示为 ***。') : null,
      versionError ? h('p.hint', { role: 'note' }, '版本信息读取失败，其余已知的错误与身份信息已保留。') : null,
      versionNote,
      h('p.hint', '只在本地生成，不上传。复制前可以检查和修改。'), fallback),
    buttons: [
      { label: '取消', value: null },
      { label: '复制', primary: true, onClick: () => {
        // Keep the write inside the click, as in the existing work summary.
        const write = typeof writeClipboard === 'function' ? writeClipboard(area.value) : (navigator.clipboard?.writeText ? navigator.clipboard.writeText(area.value) : Promise.reject(new Error('clipboard unavailable')));
        return write.then(() => { toast('已复制失败诊断'); return true; }, () => {
          area.focus();
          area.select();
          fallback.textContent = `复制失败，已选中文本，请按 ${modKey}C 手动复制`;
          return false;
        });
      } },
    ],
    init: (ctl) => {
      const close = ctl.close;
      ctl.close = (...args) => { onClose(); return close(...args); };
      setTimeout(() => { area.setSelectionRange(0, 0); area.scrollTop = 0; }, 0);
    },
  });
  return { promise, update(text, masked, versionError) {
    // Never replace a user's edit with a late response. Unedited text receives
    // the newly known version; the copy button always uses the visible value.
    if (area.value === lastText) { area.value = text; lastText = text; }
    versionNote.textContent = versionError ? '版本信息读取失败，其余已知的错误与身份信息已保留。' : '';
  } };
}

async function refusal(title, message) {
  await modal({ title, body: h('div', h('p.error-text', { role: 'alert' }, message), h('p.hint', '未生成可复制文本。')), buttons: [{ label: '关闭', value: null }] });
  return false;
}

export async function openFailureDiagnostics({ error, prefix = '', context = {}, at = '' } = {}) {
  if (opening) return false;
  const versionCtl = new AbortController();
  const owner = { cancelled: false, cancel() { this.cancelled = true; versionCtl.abort(); } };
  opening = owner;
  const alive = () => opening === owner && !owner.cancelled;
  try {
    // hostID is required for a bound health/redact call. Never replace it with
    // the currently focused host after a host/workspace switch.
    if (!context.hostID) return await refusal('复制失败诊断', '缺少失败来源主机，未生成诊断。');
    const client = apiFor(context.hostID);
    const clientBuild = bridge.shellInfo?.()?.build || '未知';
    const initialAt = at || new Date().toISOString();
    const makeText = (version, versionError) => failureDiagnosticText({ error, prefix, context, version, versionError, at: initialAt });
    const redact = async (raw) => {
      const result = await client.redact(raw);
      return { text: String(result?.text ?? ''), masked: !!result?.masked };
    };
    const initialVersion = { version: '未知', commit: '未知', build: '未知', clientBuild };
    let initial;
    try { initial = await redact(makeText(initialVersion, false)); } catch (e) {
      if (alive()) return await refusal('复制失败诊断', '脱敏失败：' + errorLine(e));
      return false;
    }
    if (!alive()) return false;
    const view = preview(initial.text, initial.masked, false, () => owner.cancel());
    void (async () => {
      let current = null, versionError = false;
      if (typeof client.health === 'function') {
        try { current = await client.health({ quiet: true, signal: versionCtl.signal }); } catch { versionError = true; }
      }
      if (!alive()) return;
      const version = {
        version: current?.version || '未知', commit: current?.commit || '未知', build: current?.build || '未知', clientBuild,
      };
      try {
        const next = await redact(makeText(version, versionError));
        if (alive()) view.update(next.text, next.masked, versionError);
      } catch {
        if (alive()) view.update(initial.text, initial.masked, true);
      }
    })();
    return await view.promise;
  } finally {
    if (opening === owner) opening = null;
    versionCtl.abort();
  }
}

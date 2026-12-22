// 「导出会话…」 (FT17-02): the Agent's session pane and the history library
// export one native conversation as Markdown for a colleague. loomd reads the
// whole transcript and masks it (D79) before the page sees any of it; the
// page picks the range, puts the FT17-01 summary first, shows the file in an
// editable preview with the internal-information notice, and saves what the
// preview holds: on the Mac through 「下载到 Mac」 (loomd writes the file,
// the shell asks and fetches it, loomd deletes it), in a browser as a
// download. No sharing link.
import { h } from './util.js';
import { apiFor } from './api.js';
import { app, focusRef, stillFocused } from './state.js';
import { modal, toast, toastError } from './ui.js';
import { inNativeShell, shellHas, shellUpgradeToast, SHELL_CAP } from './bridge.js';
import { downloadToMac } from './xfer.js';
import { summaryMarkdown } from './worksummary-model.js';
import { RANGES, DEFAULT_LAST, exportMarkdown, exportFilename, turnChoices } from './session-export-model.js';

let opening = false;

// src: { ws, run } for an Agent (its current transcript), or { ws, session:
// {id, engine} } for a history row; title names the file and the export.
export async function openSessionExport({ ws = app.wsId, run = '', session = null, title = '' } = {}) {
  if (opening) return;
  opening = true;
  // 所有续传都归属于打开导出时的 host/workspace。
  const scope = focusRef(), hostApi = apiFor(scope.hostID);
  let view, summary = '', summaryNote = '', redactedTitle = '';
  try {
    view = session ? await hostApi.sessionExport(session.id, { ws, engine: session.engine, source: session.source }) : await hostApi.agentExport(run);
    if (!view.title && title) {
      try { redactedTitle = (await hostApi.redact(title)).text || ''; } catch { redactedTitle = ''; }
    }
    const safeTitle = view.title || redactedTitle || '';
    const owner = view.run || run;
    if (owner) {
      // FT17-01's summary, masked by the same rule before it is shown.
      try {
        const detail = await hostApi.agent(owner);
        summary = (await hostApi.redact(summaryMarkdown({ title: safeTitle || detail?.title, detail, plan: detail?.plan }))).text;
      } catch (e) { summaryNote = '工作摘要没有生成：' + (e?.message || e); }
    }
  } catch (e) {
    if (stillFocused(scope)) toast('读取会话失败：' + (e?.message || e), 'err');
    return;
  } finally {
    opening = false;
  }
  if (!stillFocused(scope)) return;
  const name = view.title || redactedTitle || '会话';
  if (!view.turns.length) { toast('这个会话还没有消息', 'warn'); return; }

  const range = { id: 'all', n: DEFAULT_LAST, offset: null };
  const choices = turnChoices(view);
  range.offset = choices[0]?.offset ?? null;
  const text = h('textarea.text.export-preview', { 'aria-label': '导出的 Markdown（可编辑）', spellcheck: 'false', rows: '18' });
  const count = h('input.text.export-n', { type: 'number', min: '1', value: String(DEFAULT_LAST), 'aria-label': '最近几轮', hidden: true });
  const from = h('select.text.export-start', { 'aria-label': '从哪一条开始', hidden: true },
    ...choices.map((c) => h('option', { value: String(c.offset) }, c.label)));
  const seg = h('div.seg', { role: 'group', 'aria-label': '导出范围' });
  const size = h('span.hint.export-size');
  const regenerate = () => {
    text.value = exportMarkdown({ title: name, view, range, summary });
    size.textContent = `约 ${[...text.value].length} 字`;
  };
  const paintRange = () => {
    seg.replaceChildren(...RANGES.map((r) => h('button', { type: 'button', 'aria-pressed': String(range.id === r.id), disabled: r.id !== 'all' && !choices.length,
      onclick: () => { range.id = r.id; paintRange(); regenerate(); } }, r.label)));
    count.hidden = range.id !== 'last';
    from.hidden = range.id !== 'since';
  };
  count.addEventListener('input', () => { range.n = count.value; regenerate(); });
  from.addEventListener('change', () => { range.offset = Number(from.value); regenerate(); });
  paintRange();
  regenerate();

  const mac = inNativeShell();
  const file = exportFilename(name);
  const save = async () => {
    if (!text.value.trim()) { toast('没有可导出的内容', 'warn'); return false; }
    if (!mac) { browserDownload(file, text.value); toast(`已下载 ${file}`); return true; }
    if (!shellHas(SHELL_CAP.fileDownload)) { toast(shellUpgradeToast('「下载到 Mac」'), 'warn'); return false; }
    let path;
    try { ({ path } = await hostApi.writeExport({ ws, name: file, text: text.value })); } catch (e) {
      if (stillFocused(scope)) toastError('导出失败：', e);
      return false;
    }
    // Mac 先询问；无论结果如何，都清理由来源 host 写出的副本。
    void downloadToMac({ hostID: scope.hostID, ws, path }).finally(() => hostApi.deleteExport(ws, path).catch(() => {}));
    return true;
  };
  await modal({
    title: '导出会话',
    body: h('div.export-dialog',
      h('div.export-range', { dataset: { draft: 'off' } }, seg, count, from, size),
      text,
      h('p.hint.export-risk', { role: 'note' }, '会话可能含内部信息（代码、路径、内部链接、日志），导出后由你负责分发。已按脱敏规则隐去疑似凭据（token、密钥、Authorization 等，显示为 ***），保存前可以直接删改。'),
      view.masked ? h('p.hint.export-masked', '这份会话里有内容被隐去。') : null,
      summaryNote ? h('p.hint', summaryNote) : null),
    buttons: [
      { label: '取消', value: null },
      { label: mac ? '下载到 Mac' : '下载', primary: true, onClick: save },
    ],
    init: () => { setTimeout(() => { text.setSelectionRange(0, 0); text.scrollTop = 0; }, 0); },
  });
}

// A browser saves the preview as its own download; nothing goes to loomd.
function browserDownload(name, text) {
  const url = URL.createObjectURL(new Blob([text], { type: 'text/markdown;charset=utf-8' }));
  const a = h('a', { href: url, download: name, rel: 'noopener', hidden: true });
  // native-overlay-exempt: empty download link, clicked and removed synchronously.
  document.body.append(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 30000);
}

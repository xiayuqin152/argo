// 复制摘要 (FT17-01): the session pane's header button. It builds the
// Markdown locally (worksummary-model.js), masks credentials with loomd's
// redact.Text (POST /api/redact, the rules every outbound text uses, D79),
// shows it in an editable preview and copies what the user left there.
// The text only goes to loomd, which sent its data; no model is asked.
import { h } from './util.js';
import { apiFor } from './api.js';
import { focusRef, stillFocused } from './state.js';
import { modal, toast } from './ui.js';
import { writeClipboard } from './clipboard.js';
import { summaryMarkdown } from './worksummary-model.js';

let opening = false;
// p is the session pane; its agent card names the run.
export async function openWorkSummary(p) {
  const a = p?.agent;
  if (!a || opening) return;
  const focus = focusRef();
  const hostID = p.hostID || a.hostID || focus.hostID;
  const hostApi = apiFor(hostID);
  const valid = () => !p.disposed && stillFocused(focus);
  opening = true;
  let markdown, masked;
  try {
    // A fresh read: the pane's copy may be a refresh behind the last turn.
    const detail = await hostApi.agent(a.run);
    if (!valid()) return;
    // The whole text in one piece, before anything shortens it. Without
    // redaction there is no preview: the raw text is never shown.
    ({ text: markdown, masked } = await hostApi.redact(summaryMarkdown({ title: a.title || detail?.title, detail, plan: detail?.plan || a.plan })));
    if (!valid()) return;
  } catch (e) {
    if (valid()) toast('生成摘要失败：' + (e?.message || e), 'err');
    return;
  } finally {
    opening = false;
  }
  const text = h('textarea.text.ws-summary', { 'aria-label': '摘要 Markdown（可编辑）', spellcheck: 'false', rows: '18' });
  text.value = markdown;
  await modal({
    title: '复制摘要',
    body: h('div', text,
      masked ? h('p.hint.ws-summary-masked', { role: 'note' }, '已隐去疑似凭据（token、密钥、Authorization 等），显示为 ***。') : null,
      h('p.hint', '只在本地生成，不调模型，不会发出去。复制前可以直接改。')),
    buttons: [
      { label: '取消', value: null },
      // writeText runs in the click itself: WebKit refuses it after an await.
      { label: '复制', primary: true, onClick: () => (typeof writeClipboard === 'function' ? writeClipboard(text.value) : navigator.clipboard.writeText(text.value))
        .then(() => { toast('已复制摘要'); return true; }, (e) => { toast('复制失败：' + (e?.message || e), 'err'); return false; }) },
    ],
    init: () => { setTimeout(() => { text.setSelectionRange(0, 0); text.scrollTop = 0; }, 0); },
  });
}

// The parts of an error the page shows (err_proto). loomd answers every
// failure as {error: 中文摘要, detail: 原文（可选）, code: 机器码（可选）};
// api.js puts them on ApiError as message, detail and code. Any other thrown
// value (a TypeError, a DOMException, a string) has a summary only. No DOM
// here, so node tests import it directly.

// errorParts returns {summary, detail, code}; detail is '' when it would only
// repeat the summary. A plain object never becomes "[object Object]".
export function errorParts(e) {
  if (e === null || e === undefined || e === '') return { summary: '未知错误', detail: '', code: '' };
  if (typeof e !== 'object') return { summary: String(e), detail: '', code: '' };
  const text = (v) => (typeof v === 'string' ? v.trim() : '');
  let summary = text(e.message) || text(e.error);
  if (!summary) {
    const s = String(e);
    summary = s && !s.startsWith('[object ') ? s : '未知错误';
  }
  const detail = text(e.detail);
  return { summary, detail: detail === summary ? '' : detail, code: text(e.code) };
}

// copyText is what 「复制」 puts on the clipboard: the line the user saw and
// the original text below it.
export function copyText(summary, detail) {
  return detail ? `${summary}\n\n${detail}` : summary;
}

// errorLine is the one-string form for places that store an error as text
// (a model field, a title): the summary, then the original text, so nothing
// the former single message carried is lost there.
export function errorLine(e) {
  const { summary, detail } = errorParts(e);
  return detail ? `${summary}（${detail}）` : summary;
}

// The shared error view (err_proto, from OR-011's dependency error): one line
// of summary, the original text behind a collapsed 「详情」 with 「复制」.
// Toasts (ui.js toastError), dialog error areas (showError) and pane banners
// use it; the original text is always kept, never dropped.
import { h } from './util.js';
import { errorParts, copyText } from './error-model.js';

export { errorParts };

const SOURCE_FIELDS = ['hostID', 'workspace', 'run', 'task', 'terminal'];

// errorDetails is the collapsed original text with its copy button, or null
// when there is none. copy is the clipboard text (default: the detail).
// diagnostics is an optional, already-bound {error,prefix,context} input for
// 「复制失败诊断…」; it never changes the existing raw-copy behavior.
// compact keeps the same copy control but leaves the original text inline.
// copySource supplies source identity without adding a diagnostics control.
export function errorDetails(detail, { label = '详情', copy = detail, diagnostics = null, compact = false, copySource = diagnostics?.context } = {}) {
  if (!detail && !diagnostics) return null;
  const source = JSON.stringify(SOURCE_FIELDS.map(key => copySource?.[key] ?? ''));
  // h-owned handlers follow morph: a retained button uses the current execution.
  const button = h('button.btn.sm.err-copy', { type: 'button', onclick: async (ev) => {
    ev.stopPropagation();
    // morph replaces the handler, so feedback and its timer belong to the
    // clicked node, not the freshly built button captured by this render.
    const target = ev.currentTarget;
    const intent = target._copyIntent = {};
    clearTimeout(target._copyReset);
    target._copyReset = null;
    const currentSource = () => target._x?.source === source && target._x?.copy === copy;
    let feedback = '已复制';
    try {
      if (navigator.clipboard?.writeText) await navigator.clipboard.writeText(copy);
      else throw new Error('no clipboard');
    } catch {
      const hasDocFocus = typeof document === 'undefined' || typeof document.hasFocus !== 'function' || document.hasFocus();
      const canShellCopy = typeof copy === 'string' && copy.length > 0 && hasDocFocus
        && typeof window !== 'undefined' && window.loom?.shell?.caps?.includes?.('clipboard.write')
        && typeof window.webkit?.messageHandlers?.loom?.postMessage === 'function'
        && (typeof TextEncoder === 'function' ? new TextEncoder().encode(copy).length : copy.length * 3) <= (1 << 20);
      if (canShellCopy) {
        try { window.webkit.messageHandlers.loom.postMessage({ type: 'clipboardWrite', text: copy }); }
        catch { feedback = '复制失败，请手动选中'; }
      } else {
        feedback = '复制失败，请手动选中';
      }
    }
    // A retained node can change source without receiving another click.
    if (target._copyIntent !== intent || !currentSource()) return;
    target.textContent = feedback;
    target._copyReset = setTimeout(() => {
      if (target._copyIntent !== intent) return;
      target._copyReset = null;
      if (currentSource()) target.textContent = '复制';
    }, 1500);
  } }, '复制');
  // morph already replaces _x with the latest render's fields. Equal source
  // values survive ordinary redraws; source/content changes invalidate results.
  button._x = { source, copy };
  // Restore this source after a rerender, never the same button index in a
  // different task's replacement card. opening in the lazy module deduplicates
  // clicks while keeping this button focusable when the modal closes.
  const diagnostic = diagnostics ? h('button.btn.sm.failure-diagnostics-open', {
    type: 'button', title: '整理这次失败的脱敏诊断文本',
    'data-key': JSON.stringify(['failure-diagnostics', diagnostics.prefix || '',
      ...SOURCE_FIELDS.map((key) => diagnostics.context?.[key] ?? '')]),
    onclick: async (ev) => {
      ev.stopPropagation();
      try { await import('./failure-diagnostics.js').then((m) => m.openFailureDiagnostics(diagnostics)); }
      catch { diagnostic.textContent = '打开失败'; }
    },
  }, '复制诊断…') : null;
  if (compact) return h('span.err-detail.err-compact', h('span.err-raw', detail), h('span.err-actions', button, diagnostic));
  return h('details.err-detail', h('summary', label), h('pre.err-raw', detail), h('span.err-actions', button, diagnostic));
}

// errorView is summary + details for any thrown value; prefix is the action
// that failed (「新建终端失败：」), unchanged from the old one-line text.
// context is captured by the failing card, never inferred from current focus.
// compact is opt-in; existing callers retain the summary + collapsed details.
// copyDetail can preserve the caller's original input while display uses detail.
export function errorView(e, prefix = '', context = null, { compact = false, copyDetail = null, copySource = context } = {}) {
  const { summary, detail } = errorParts(e);
  const line = prefix + summary;
  return h('span.err-view', h('span.err-summary', line), errorDetails(detail, {
    copy: copyText(line, copyDetail ?? detail), diagnostics: context ? { error: e, prefix, context } : null, compact, copySource,
  }));
}

// showError puts the view into a dialog's error area (.error-text).
export function showError(el, e, prefix = '', context = null) {
  el.replaceChildren(errorView(e, prefix, context));
}

import { DRAFT_BYTES } from './delivery-model.js';

// Code toolbars live inside the rendered body, but are not message text.
export function messageSelection(body) {
  const selection = body.ownerDocument.getSelection();
  if (!selection || selection.rangeCount !== 1 || selection.isCollapsed) return '';
  const range = selection.getRangeAt(0);
  if (!body.contains(range.startContainer) || !body.contains(range.endContainer)) return '';
  for (const control of body.querySelectorAll('button, input, textarea, select, [role="button"], [contenteditable="true"], .sv-code-head')) {
    if (range.intersectsNode(control)) return '';
  }
  const text = selection.toString();
  return text.trim() ? text : '';
}

export function bindMessageQuote(button, body, quote) {
  let pointerSelection;
  button.addEventListener('pointerdown', (e) => {
    pointerSelection = undefined;
    if (e.button !== 0 || e.isPrimary === false) return;
    pointerSelection = messageSelection(body);
    if (e.pointerType === 'mouse') e.preventDefault();
  });
  button.addEventListener('pointercancel', () => { pointerSelection = undefined; });
  button.addEventListener('keydown', (e) => {
    pointerSelection = undefined;
    if (e.isComposing || e.keyCode === 229) e.preventDefault();
  });
  button.addEventListener('click', (e) => {
    const selected = e.detail > 0 && pointerSelection !== undefined ? pointerSelection : messageSelection(body);
    pointerSelection = undefined;
    quote(selected);
  });
}

const utf8 = new TextEncoder();

// Match setDraft's complete entry, including UTF-8 metadata and references.
// The general draft store drops oversized refs; Chat keeps quotes intact.
export function quoteDraftFits(draft, now = Date.now()) {
  const entry = { at: now, text: draft.text, caret: draft.caret || 0, refs: draft.refs || [], ...(draft.ws ? { ws: draft.ws } : {}) };
  return utf8.encode(JSON.stringify(entry)).length <= DRAFT_BYTES;
}

import { DRAFT_BYTES } from './delivery-model.js';

export const EXCLUDED_SELECTION_CONTROLS = 'button, input, textarea, select, [role="button"], [contenteditable="true"], .sv-code-head';

function elementOf(node) {
  if (!node) return null;
  return node.nodeType === 1 ? node : (node.parentElement || node.parentNode || null);
}

const QUOTE_BLOCK_TAGS = new Set(['p', 'li', 'div', 'blockquote', 'pre', 'ul', 'ol', 'table', 'thead', 'tbody', 'tr', 'hr', 'h1', 'h2', 'h3', 'h4', 'h5', 'h6']);

function serializeClonedSelection(root) {
  let out = '';
  const walk = (node) => {
    if (!node) return;
    if (node.nodeType === 3) {
      out += node.nodeValue || '';
      return;
    }
    const kids = node.childNodes;
    if (!kids) return;
    const tag = node.nodeType === 1 ? String(node.tagName || node.localName || '').toLowerCase() : '';
    if (tag === 'br') {
      out += '\n';
      return;
    }
    const isCell = tag === 'td' || tag === 'th';
    const isBlock = QUOTE_BLOCK_TAGS.has(tag);
    if (isBlock && out && !out.endsWith('\n')) out += '\n';
    for (let i = 0; i < kids.length; i++) {
      walk(kids[i]);
    }
    if (isCell && node.nextSibling) out += '\t';
    else if (isBlock && !out.endsWith('\n')) out += '\n';
  };
  walk(root);
  return out;
}

function extractSelectionTextWithMath(range, selection, container) {
  if (!range || typeof range.cloneContents !== 'function' || !container?.querySelector?.('[data-tex]')) {
    return selection.toString();
  }
  const startMath = elementOf(range.startContainer)?.closest?.('[data-tex]');
  const endMath = elementOf(range.endContainer)?.closest?.('[data-tex]');
  if (startMath && startMath === endMath && container.contains?.(startMath)) {
    const rawSel = selection.toString().replace(/[​\s]/g, '');
    if (!rawSel) return selection.toString();
    const tex = startMath.dataset?.tex || '';
    const isDisplay = startMath.classList?.contains?.('sv-math-block') || startMath.classList?.contains?.('sv-math-inline-display');
    return isDisplay ? `$$${tex}$$` : `$${tex}$`;
  }
  try {
    const frag = range.cloneContents();
    const mathNodes = frag.querySelectorAll?.('[data-tex]');
    if (!mathNodes || !mathNodes.length) return selection.toString();
    const doc = container.ownerDocument;
    let replacedAny = false;
    for (const m of mathNodes) {
      // Ignore empty boundary shells produced by Range.cloneContents() at block boundaries.
      const visible = String(m.textContent || '').replace(/[​\s]/g, '');
      if (!visible) {
        m.remove?.();
        continue;
      }
      const tex = m.dataset?.tex || '';
      const isDisplay = m.classList?.contains?.('sv-math-block') || m.classList?.contains?.('sv-math-inline-display');
      m.replaceWith(doc.createTextNode(isDisplay ? `\n$$${tex}$$\n` : `$${tex}$`));
      replacedAny = true;
    }
    if (!replacedAny) return selection.toString();
    return serializeClonedSelection(frag).replace(/\n{3,}/g, '\n\n').trim() || selection.toString();
  } catch {
    return selection.toString();
  }
}

// Code toolbars live inside the rendered body, but are not message text.
export function messageSelection(body) {
  const selection = body.ownerDocument.getSelection();
  if (!selection || selection.rangeCount !== 1 || selection.isCollapsed) return '';
  const range = selection.getRangeAt(0);
  if (!body.contains(range.startContainer) || !body.contains(range.endContainer)) return '';
  for (const control of body.querySelectorAll(EXCLUDED_SELECTION_CONTROLS)) {
    if (range.intersectsNode(control)) return '';
  }
  const text = extractSelectionTextWithMath(range, selection, body);
  return text.trim() ? text : '';
}

// Inspect the current document selection inside a Chat `.chat-list`.
// Only accepts non-collapsed single-message selections inside `.sv-text`
// that do not intersect embedded controls or `.sv-code-head`.
export function selectionInChat(listEl) {
  const sel = listEl?.ownerDocument?.getSelection?.();
  if (!sel || sel.rangeCount !== 1 || sel.isCollapsed) return null;
  const range = sel.getRangeAt(0);
  if (!range) return null;
  const startEl = elementOf(range.startContainer);
  const endEl = elementOf(range.endContainer);
  const startBody = startEl?.closest?.('.sv-text');
  const endBody = endEl?.closest?.('.sv-text');
  if (!startBody || startBody !== endBody || !startBody.isConnected) return null;
  const article = startBody.closest?.('.chat-message');
  if (!article || !listEl.contains?.(article)) return null;
  const startControl = startEl?.closest?.(EXCLUDED_SELECTION_CONTROLS);
  if (startControl && startBody.contains?.(startControl)) return null;
  const endControl = endEl?.closest?.(EXCLUDED_SELECTION_CONTROLS);
  if (endControl && startBody.contains?.(endControl)) return null;
  for (const control of startBody.querySelectorAll?.(EXCLUDED_SELECTION_CONTROLS) || []) {
    if (typeof range.intersectsNode === 'function' && range.intersectsNode(control)) return null;
  }
  const text = extractSelectionTextWithMath(range, sel, startBody);
  if (!text || !text.trim()) return null;
  const rawOffset = article.dataset?.offset;
  const parsedOffset = rawOffset !== undefined && rawOffset !== '' ? Number(rawOffset) : NaN;
  const offset = Number.isInteger(parsedOffset) && parsedOffset >= 0 ? parsedOffset : null;
  return {
    text,
    range,
    body: startBody,
    article,
    messageId: article.dataset?.id || '',
    offset,
    role: article.dataset?.role || 'assistant',
  };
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

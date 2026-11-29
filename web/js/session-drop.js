// One HTML5 drop layer for the right-sidebar history and the full-page Vault.
// Rows register their full session and existing resume callback; this module
// owns the shared target preview and drop lifetime. The MIME payload stays
// bounded to engine/id, exactly as the original Vault drag.
import { sessionDropTarget, showSessionDrop } from './terminals.js';
import { SESSION_DRAG_TYPE, sessionDragEnabled, sessionDragPayload } from './session-drop-model.js';
import { toastError } from './ui.js';

let dragged = null;

function clearDrag() {
  dragged?.row?.classList.remove('row-dragging');
  document.body.classList.remove('tab-drag');
  dragged = null;
  showSessionDrop(null);
}

const hasSession = (dt) => !!dt && [...(dt.types || [])].includes(SESSION_DRAG_TYPE);

document.addEventListener('dragover', (e) => {
  if (!dragged || !hasSession(e.dataTransfer)) return;
  const target = sessionDropTarget(dragged.hostID, e.clientX, e.clientY);
  showSessionDrop(target);
  if (!target) { e.dataTransfer.dropEffect = 'none'; return; }
  e.preventDefault();
  e.stopPropagation();
  e.dataTransfer.dropEffect = 'copy';
}, true);

document.addEventListener('drop', (e) => {
  if (!dragged || !hasSession(e.dataTransfer)) return;
  const current = dragged;
  const target = sessionDropTarget(current.hostID, e.clientX, e.clientY);
  clearDrag();
  if (!target) return;
  e.preventDefault();
  e.stopPropagation();
  Promise.resolve(current.onDrop(current.session, target)).catch((err) => toastError('续接失败：', err));
}, true);

document.addEventListener('dragend', clearDrag, true);
window.addEventListener('blur', clearDrag);

// h() owns these handlers so morph() updates a retained row's session, host
// and callback on every read. The actual source is the retained DOM element.
export function sessionDragAttrs(session, { hostID, onDrop }) {
  return {
    draggable: String(sessionDragEnabled(session, globalThis.matchMedia?.('(hover: none)').matches)),
    ondragstart: (e) => {
      const row = e.currentTarget;
      if (!row.draggable || e.target.closest('button, input, select, a')) { e.preventDefault(); return; }
      dragged = { row, session, hostID, onDrop };
      row.classList.add('row-dragging');
      document.body.classList.add('tab-drag');
      e.dataTransfer.setData('text/plain', session.id);
      e.dataTransfer.setData(SESSION_DRAG_TYPE, sessionDragPayload(session));
      e.dataTransfer.effectAllowed = 'copy';
    },
    ondragend: clearDrag,
  };
}

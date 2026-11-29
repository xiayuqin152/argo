// Click preservation for live-rendered surfaces.
//
// A browser dispatches `click` only when the pointerdown and pointerup targets
// share an ancestor. Several surfaces here rebuild their DOM from live events
// (agents, terminals-changed, browser state), so a rebuild that lands between
// pointerdown and pointerup removes the node the click would have targeted and
// the browser then dispatches no click at all: the row gets focus, no action
// runs. A press therefore opens a short guard window; renderers that would
// rebuild the pressed node queue themselves and replay after the click has
// been delivered (or the press ends without a click).
//
// The queued callback is the renderer itself, not a cached snapshot, so the
// replay paints the latest state. Nothing is dropped: every deferred render
// requested during the press runs on flush.
const PRESS_LIMIT = 600; // ms a press may defer renders before it is treated as a hold
const DRAG_LIMIT = 5000; // a drag outlives a click; keep its source node until it ends

let press = null; // { pending: Set<() => void>, timer }

export const pressActive = () => !!press;
// The node the pointer went down on. A render must not detach it before the
// click; tests and diagnostics read this instead of guessing the target.
export const pressTarget = () => press?.target || null;

// A renderer calls this first: true means "stop, I will be re-run after the
// press" and the caller must not touch the DOM now.
export function deferRender(render) {
  if (!press) return false;
  press.pending.add(render);
  return true;
}

function flush() {
  const p = press;
  if (!p) return;
  press = null;
  clearTimeout(p.timer);
  for (const render of p.pending) {
    try { render(); } catch (e) { console.error('deferred render failed', e); }
  }
}

function begin(e) {
  // Only the primary button can produce a click; middle/right clicks and a
  // second pointer during an existing press must not extend the window.
  if (e.button !== 0 || press) return;
  press = { target: e.target, pending: new Set(), timer: setTimeout(flush, PRESS_LIMIT) };
}

// A drag (HTML5 dragstart, or a pointer drag such as a tab being moved)
// keeps its source node for DRAG_LIMIT instead of PRESS_LIMIT.
export function dragStarted() {
  if (!press) return;
  clearTimeout(press.timer);
  press.timer = setTimeout(flush, DRAG_LIMIT);
}

if (typeof document !== 'undefined') {
  document.addEventListener('pointerdown', begin, true);
  document.addEventListener('pointercancel', flush, true);
  document.addEventListener('dragstart', dragStarted, true);
  document.addEventListener('dragend', flush, true);
  document.addEventListener('drop', flush, true);
  // `click` is dispatched after `pointerup`. A microtask queued from the
  // capture listener runs after the whole click dispatch, so the clicked
  // action has already run before queued renders rebuild its node.
  document.addEventListener('click', () => { if (press) queueMicrotask(flush); }, true);
  // A window that loses focus mid-press will not deliver the click.
  window.addEventListener('blur', flush);
}

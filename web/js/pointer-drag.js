// One pointer drag, from pointerdown to whatever ends it.
//
// A drag does not always end with pointerup: a system gesture sends
// pointercancel, ⌘Tab or a window switch takes the capture back
// (lostpointercapture) or blurs the window, and then no pointerup ever
// arrives. A drag that waits only for pointerup stays "dragging" forever; for
// the column sashes that leaves `body.dragging`, which turns off pointer
// events on every iframe (VS Code, browser panes) — the page looks frozen
// (ST-01). Every one of these endings runs `end` exactly once.
export function trackPointer(el, e, { move, end }) {
  el.setPointerCapture(e.pointerId);
  const endings = ['pointerup', 'pointercancel', 'lostpointercapture'];
  let done = false;
  const finish = (ev) => {
    if (done) return;
    done = true;
    if (move) el.removeEventListener('pointermove', move);
    for (const t of endings) el.removeEventListener(t, finish);
    window.removeEventListener('blur', finish);
    end?.(ev);
  };
  if (move) el.addEventListener('pointermove', move);
  for (const t of endings) el.addEventListener(t, finish);
  window.addEventListener('blur', finish);
  return finish;
}

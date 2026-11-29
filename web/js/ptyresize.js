// When a local refit may resize the PTY (TM-04). Dragging a divider or a
// window edge measures the pane every frame; sending each grid made the child get
// SIGWINCH per frame, and Ink/ratatui CLIs redrew the whole screen each time
// (late redraws interleaved with the next resize left duplicate frames in the
// scrollback, and ptyd recorded every size for replay).
//
// Hold the PTY resize request; xterm keeps the stream's grid until the server
// reports its ordered resize boundary:
// - while body.dragging (any divider/column drag): the held panes refit once
//   when the drag ends, so the PTY gets the final grid;
// - during a window resize: a trailing debounce (`delay` ms after the last
//   window resize event).
// Input bypasses this gesture delay: claimOnActivity sends the held resize
// after queued output is parsed and before the key bytes (terminals.js).
//
// No DOM access here, so the rules run under `node --test`.
export const WINDOW_RESIZE_DELAY = 150;

export function createResizeGate({ isDragging, delay = WINDOW_RESIZE_DELAY, setTimer = setTimeout, clearTimer = clearTimeout }) {
  const held = new Set(); // panes ({refit()}) whose PTY resize is waiting
  let timer = null;
  const flush = () => {
    const list = [...held];
    held.clear();
    for (const p of list) p.refit();
  };
  return {
    // true: send this pane's resize now; false: held until the gesture ends.
    allow(p) {
      if (timer === null && !isDragging()) return true;
      held.add(p);
      return false;
    },
    // Drop a held resize because the caller sends it now; true if one was held.
    take(p) { return held.delete(p); },
    windowResized() {
      if (timer !== null) clearTimer(timer);
      timer = setTimer(() => { timer = null; if (!isDragging()) flush(); }, delay);
    },
    dragEnded() { if (timer === null && !isDragging()) flush(); },
    get held() { return held.size; },
  };
}

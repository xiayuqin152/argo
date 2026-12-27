// IME ownership for text inputs and modal key handling. CJK IMEs send the
// Enter that confirms a candidate before the user's real Enter; on WebKit the
// final `compositionend` can arrive before the redispatched unmarked Enter,
// so a plain `isComposing` check is not enough. This mirrors the measured key
// cycle in Orca's renderer (src/renderer/src/lib/ime-composition-keyboard-event.ts):
// the confirming Enter arms a carry that the next bare Enter spends, and a
// keyup only expires the carry on the next animation frame (never on an
// arbitrary timer). The caller ignores the marked confirm keydown but does
// not cancel it (the native IME still owns the candidate); only the later
// unmarked redispatch is prevented. Shift+Enter is a newline and is never
// owned.
//
// No DOM access here, so the rules run under `node --test`.

export function isImeOwned(event) {
  return !!event && (event.isComposing === true || event.keyCode === 229);
}

const isPlainEnter = (e) => e.key === 'Enter' && e.keyCode !== 229 && !e.shiftKey;
const isEnterCode = (e) => !e.code || e.code === 'Enter' || e.code === 'NumpadEnter';
const isMarkedEnter = (e) => isPlainEnter(e) || (!e.shiftKey && e.keyCode === 229 && (e.key === 'Enter' || (e.key === 'Process' && isEnterCode(e))));
const isChord = (e) => !!(e.altKey || e.ctrlKey || e.metaKey);
const frame = (fn) => (typeof requestAnimationFrame === 'function' ? requestAnimationFrame(fn) : setTimeout(fn, 0));

// One guard per input (or per dialog, for its shared key handler).
// schedule lets tests run the frame callback synchronously.
export function createImeGuard({ schedule = frame } = {}) {
  let composing = false;
  let pending = null;
  return {
    get composing() { return composing; },
    start() { composing = true; pending = null; },
    end() { composing = false; },
    reset() { composing = false; pending = null; },
    pending() { return pending !== null; },
    // Call before acting on a keydown. true means the IME owns the event and
    // the caller must do nothing (no submit, no close, no completion pick).
    // The marked confirm keydown itself is left alone so the native IME can
    // finish the candidate; only the later unmarked redispatch is prevented.
    ownsKeyDown(e) {
      if (composing || isImeOwned(e)) {
        if (isMarkedEnter(e) && (composing || e.isComposing || e.key === 'Enter')) pending = {};
        // Tab during composition is navigation, not candidate selection: it
        // must not move focus away and end the composition mid-word.
        if (e.key === 'Tab') e.preventDefault?.();
        return true;
      }
      if (pending && isPlainEnter(e)) {
        pending = null;
        // The redispatch of a composition confirm carries no modifiers; a
        // chorded Enter is the user's own submit aimed past the IME.
        if (isChord(e)) return false;
        e.preventDefault?.();
        return true;
      }
      return false;
    },
    onKeyUp(e) {
      if (e?.key === 'Process' && e.keyCode === 229 && (e.shiftKey || (e.code !== 'Enter' && e.code !== 'NumpadEnter'))) { pending = null; return; }
      const token = pending;
      if (!token) return;
      schedule(() => { if (pending === token) pending = null; });
    },
  };
}

// compositionstart/end and keyup listeners for an element that owns a guard.
export function bindImeGuard(el, guard) {
  const start = () => guard.start();
  const end = () => guard.end();
  const up = (e) => guard.onKeyUp(e);
  // Leaving the field (or, for a dialog container, any descendant) cancels the
  // gesture; a carry from the old field must never eat the next Enter when the
  // user comes back. focusout bubbles, so one listener also covers container
  // guards.
  const blur = () => guard.reset();
  el.addEventListener('compositionstart', start);
  el.addEventListener('compositionend', end);
  el.addEventListener('keyup', up, true);
  el.addEventListener('focusout', blur);
  return () => {
    el.removeEventListener('compositionstart', start);
    el.removeEventListener('compositionend', end);
    el.removeEventListener('keyup', up, true);
    el.removeEventListener('focusout', blur);
  };
}

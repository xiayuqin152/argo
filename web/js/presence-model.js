// Page presence for v1.39 "only when I'm away" notifications. Pure so the
// throttle can be tested without a DOM: the page reports `present` only while
// it is visible and focused, the user pressed/clicked/scrolled within the last
// 60 s, and at most once every 30 s.
export const PRESENT_ACTIVE_FOR = 60 * 1000;
export const PRESENT_EVERY = 30 * 1000;

// visible/focused: document.visibilityState and document.hasFocus().
// lastActivity/lastSent: epoch ms; 0 means never.
export function shouldReportPresent({ visible, focused, lastActivity, lastSent, now }) {
  if (!visible || !focused) return false;
  if (!lastActivity || now - lastActivity > PRESENT_ACTIVE_FOR) return false;
  if (lastSent && now - lastSent < PRESENT_EVERY) return false;
  return true;
}

// When the next report could be due, given no further input; null when the
// active window already expired or reporting is impossible.
export function nextPresentAt({ visible, focused, lastActivity, lastSent }) {
  if (!visible || !focused || !lastActivity) return null;
  const activeUntil = lastActivity + PRESENT_ACTIVE_FOR;
  const throttleUntil = lastSent ? lastSent + PRESENT_EVERY : 0;
  const at = Math.max(throttleUntil, lastActivity);
  return at <= activeUntil ? at : null;
}

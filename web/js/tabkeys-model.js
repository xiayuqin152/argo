// ⌘1…⌘9 pick a tab of the current context (FT58-04): ⌘1–⌘8 the Nth tab,
// ⌘9 the last one, as in Chrome, Orca and iTerm.

// The tab index digit `n` selects among `count` tabs, -1 for none.
export function tabIndexForDigit(n, count) {
  if (!count) return -1;
  if (n === 9) return count - 1;
  return n >= 1 && n <= count ? n - 1 : -1;
}

// The digit tab `i` of `count` shows in its hint, null for none.
export function digitForTab(i, count) {
  if (i < 8) return i + 1;
  return i === count - 1 ? 9 : null;
}

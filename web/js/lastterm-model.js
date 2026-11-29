// 「回到上一个终端」 (UX-C03): the terminals focused most recently, newest
// first, across workspaces and contexts. Entries are {ws, ctx, id}. The page
// keeps a few more than two so closing the previous terminal falls back to the
// one before it instead of saying there is none.
export const RECENT_MAX = 8;

// The list after `entry` was focused.
export function noteFocus(list, entry, max = RECENT_MAX) {
  if (!entry?.id || !entry.ws) return list;
  return [entry, ...list.filter((x) => x.id !== entry.id)].slice(0, max);
}

export const forget = (list, id) => list.filter((x) => x.id !== id);

// The jump target from `current` (the terminal on screen, may be null): the
// most recent other terminal for which `alive(entry)` holds. Entries that fail
// it are dropped from the returned list.
export function previousOf(list, current, alive = () => true) {
  let rest = list;
  for (const x of list) {
    if (x.id === current) continue;
    if (alive(x)) return { target: x, list: rest };
    rest = forget(rest, x.id);
  }
  return { target: null, list: rest };
}

// The list once the jump from `from` (may be null) to `target` has landed:
// target first, the terminal the jump left second, so the same key returns.
// Terminals focused on the way (a workspace switch focusing its own active tab)
// do not take the second slot.
export function landed(list, from, target) {
  return noteFocus(from ? noteFocus(list, from) : list, target);
}

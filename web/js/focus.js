// Logical focus identity for surfaces that rebuild their DOM from live events.
//
// A render replaces the node under the keyboard with a fresh copy carrying the
// same data-id / data-tab / data-key. Comparing node identity across that
// boundary treats the copy as a different control and either drops the focus
// or refuses to give it back. These helpers name the target by its data
// attribute instead, so a renderer can find its current node again.
//
// This is the same rule terminals.js uses for a deferred terminal focus and
// sidebar.js for its row focus: the logical target survives the node.

// Focusable descendants of a keyed holder (a row, a tab, a status-bar item).
// A focused descendant is restored by its position inside the holder.
export const FOCUSABLE = 'button:not([disabled]), [href], input:not([disabled]), select, textarea, [tabindex]:not([tabindex="-1"])';
const ATTRS = ['data-id', 'data-tab', 'data-key'];

// Available keyboard targets in a shown overlay. Logical focus identities
// still use FOCUSABLE directly so hiding a row does not change saved indexes.
export function focusableElements(root) {
  return [...root.querySelectorAll(FOCUSABLE)].filter((el) => {
    // Native controls still match FOCUSABLE when their explicit tabindex opts
    // out of Tab navigation (e.g. a roving tree row's pointer-only action).
    if (el.getAttribute('tabindex') !== null && el.tabIndex < 0) return false;
    if (el.matches(':disabled') || el.offsetParent === null) return false;
    const { visibility } = getComputedStyle(el);
    return visibility !== 'hidden' && visibility !== 'collapse';
  });
}

// The logical target of `el`: the nearest keyed holder plus, when focus is on
// one of its descendants, that descendant's position. null for a node with no
// logical key (an input that a renderer never replaces).
export function captureFocusTarget(el) {
  if (!el?.closest) return null;
  for (const attr of ATTRS) {
    const holder = el.closest(`[${attr}]`);
    if (!holder) continue;
    const inner = holder === el ? -1 : [...holder.querySelectorAll(FOCUSABLE)].indexOf(el);
    return { attr, value: holder.getAttribute(attr), inner };
  }
  return null;
}

// The current node for a captured target, or null when it is gone.
export function findFocusTarget(target, root = document) {
  if (!target) return null;
  for (const holder of root.querySelectorAll(`[${target.attr}]`)) {
    if (holder.getAttribute(target.attr) !== target.value) continue;
    return target.inner < 0 ? holder : ([...holder.querySelectorAll(FOCUSABLE)][target.inner] || null);
  }
  return null;
}

// Give focus back to `prev`, or to the node that replaced it logically.
// Returns true when some node took the focus.
export function restoreFocus(prev, target, root = document) {
  if (prev?.isConnected) { prev.focus(); return true; }
  const next = findFocusTarget(target, root);
  if (!next) return false;
  next.focus();
  return true;
}

// True when both nodes are the same logical target even if their node objects
// differ: the same pane (focus inside it) or the same row id. Tabs compare
// their own data-tab directly where they restore focus; do not widen this
// guard: terminal focus runs in the same frame as a click and a wider match
// changes double-click behavior on the tab strip.
export function sameLogicalFocusTarget(a, b) {
  const pa = a?.closest?.('[data-pane]'), pb = b?.closest?.('[data-pane]');
  if (pa || pb) return !!pa && !!pb && pa.dataset.pane === pb.dataset.pane;
  const ia = a?.dataset?.id, ib = b?.dataset?.id;
  return !!ia && ia === ib;
}

// PS-2: the editor's iframe took the focus by itself (VS Code's workbench
// focuses itself while it boots; an Agent's IDE open does too), without the
// pointer over the code panel or a Tab into it. It may keep the keyboard only
// when the user is not working somewhere else: the user's last key or click
// on the page (any key, a chord like ⌘V included, BG1-10) was within
// EDITOR_QUIET_MS and the user has not asked for the editor since (a file
// link, 「聚焦编辑器」). Same quiet window as the editor bridge's
// FOLLOW_QUIET_MS (vscode-ext/loom-bridge/extension.js).
export const EDITOR_QUIET_MS = 2000;
export function editorMustGiveBack({ now, inputAt, askedAt }) {
  return inputAt > askedAt && now - inputAt < EDITOR_QUIET_MS;
}

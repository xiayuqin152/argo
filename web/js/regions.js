// A-01: keyboard regions of the window. F6 / Shift+F6 move between the
// sidebar, the terminal tab strip, the current pane and the status bar
// (VS Code's focusNextPart); hidden or empty regions are skipped. The focus
// commands (focusSidebar, focusTabs, focusStatusbar, focusTerminal) reach one
// region directly. The terminal eats Tab, so without these the keyboard could
// not leave a terminal except through an overlay.
//
// F6 is handled here, not by commands.js: commands only take keys with a
// modifier. A full-screen terminal program (alternate screen: vim, htop, mc)
// keeps F6; the focus commands still work there. Keys inside the VS Code
// iframe or the Mac shell's native browser view never reach the page.

export const REGIONS = ['sidebar', 'tabs', 'pane', 'statusbar'];

// The region after (dir 1) or before (dir -1) `from`, skipping regions for
// which `available(name)` is false. `from` null starts outside every region.
export function nextRegion(from, dir, available) {
  const n = REGIONS.length;
  let i = REGIONS.indexOf(from);
  if (i < 0) i = dir > 0 ? -1 : n;
  for (let step = 1; step <= n; step++) {
    const name = REGIONS[(((i + dir * step) % n) + n) % n];
    if (name === from) return null;
    if (available(name)) return name;
  }
  return null;
}

// The region holding `el`, or null (an overlay, the page body).
export function regionOf(el) {
  if (!el?.closest || el.closest('#overlays')) return null;
  if (el.closest('#sidebar')) return 'sidebar';
  if (el.closest('#statusbar')) return 'statusbar';
  if (el.closest('#center .tabbar') && !el.closest('#overview')) return 'tabs';
  if (el.closest('#center, #settings, #code')) return 'pane';
  return null;
}

// hooks: { available(name) → bool, focus(name) → bool, programOwnsKeys() → bool,
// blocked(e) → bool (a dialog or menu is open, an IME owns the key) }
export function installRegionKeys(hooks) {
  window.addEventListener('keydown', (e) => {
    if (e.key !== 'F6' || e.metaKey || e.ctrlKey || e.altKey) return;
    if (hooks.blocked(e)) return;
    const from = regionOf(document.activeElement);
    if (document.activeElement?.closest?.('#overlays')) return; // palette, popovers keep their keys
    if (document.activeElement?.closest?.('.xterm') && hooks.programOwnsKeys()) return;
    const to = nextRegion(from, e.shiftKey ? -1 : 1, hooks.available);
    if (!to) return;
    e.preventDefault();
    e.stopPropagation();
    hooks.focus(to);
  }, true);
}

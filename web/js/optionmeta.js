// Option as Meta in the Mac terminal (TM-09). xterm's macOptionIsMeta makes
// Option+key send ESC + key (readline ⌥B/⌥F/⌥D/⌥.) instead of the special
// character (∫ƒ∂≥), but it cannot tell the two Option keys apart. Setting
// `termOptionMeta`: 'off' (default, unchanged), 'both' (xterm's own switch),
// 'left' (iTerm2's split: left Option is Meta, right Option still types ™ £).
//
// A key's own event does not say which Option is held (e.location is the
// location of that key, not of the modifier), so 'left' follows the keydown
// of the Option key itself: AltLeft turns Meta on, AltRight off, before the
// key it modifies arrives.
//
// No DOM access here, so the rules run under `node --test`.

// macOptionIsMeta for a new terminal (and after the setting changes).
export const optionIsMetaFor = (setting) => setting === 'both';

// The macOptionIsMeta value an Option keydown sets under 'left', or null when
// the event changes nothing.
export function optionMetaOnKey(setting, e) {
  if (setting !== 'left' || !e || e.type !== 'keydown' || e.key !== 'Alt') return null;
  return e.code === 'AltLeft';
}

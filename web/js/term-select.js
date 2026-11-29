// FT69-03: Option+drag on the Mac does two jobs in xterm. With
// macOptionClickForcesSelection on, it forces a local selection over a
// mouse-reporting program (TM-03) but is never a column selection
// (shouldColumnSelect); with it off, it is the column selection. The pane turns
// the option on only while the program tracks the mouse, so a plain shell or
// log keeps the iTerm-style rectangle selection. Off the Mac, Alt+drag is the
// column selection and Shift forces it over a mouse-mode program.

export const optionForcesSelection = (mac, mouse) => !!(mac && mouse);

// Hover text while the selection modifier is held, for the current mode.
export function selectDragHint(mac, mouse) {
  if (mac) return mouse ? '⌥ 拖动：强制选中文字（程序开启了鼠标，此时不能按列选）' : '⌥ 拖动：按列（矩形）选择';
  return mouse ? 'Shift+Alt 拖动：按列（矩形）选择；Shift 拖动：强制选中文字' : 'Alt 拖动：按列（矩形）选择';
}

// Settings › 终端 note covering both modes.
export function columnSelectNote(mac) {
  return mac
    ? '按列（矩形）选择：按住 ⌥ 拖动。终端里的程序开启了鼠标（tmux、vim mouse=a）时，⌥ 拖动改为强制选中文字，不按列。'
    : '按列（矩形）选择：按住 Alt 拖动。终端里的程序开启了鼠标（tmux、vim mouse=a）时，改用 Shift+Alt 拖动；Shift 拖动强制选中文字。';
}

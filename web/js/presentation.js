// 「演示中」 (FT124-02): the Mac shell owns the switch (menu bar or here); while
// it is on, an Agent's request to work in the foreground gets no card and no
// 「等我空闲」 takeover. The page only asks for it and shows it in the status bar.
import { bus } from './util.js';
import { post, inNativeShell, shellHas, SHELL_CAP } from './bridge.js';
import { register } from './commands.js';

export const presenting = () => typeof window !== 'undefined' && window.loomNative?.presentation === true;
const available = () => inNativeShell() && shellHas(SHELL_CAP.presentation);

export function setPresenting(on) {
  if (!available()) return false;
  return post({ type: 'presentation', on: !!on });
}

register('togglePresentation', {
  title: '开始或结束演示（演示中）',
  icon: 'eye',
  category: 'Mac',
  keywords: ['演示', '共享屏幕', '会议', 'presentation'],
  enabled: available,
  run: () => setPresenting(!presenting()),
});

if (typeof window !== 'undefined') {
  window.addEventListener('loom:native', (e) => { if (e.detail?.type === 'presentation') bus.emit('presentation'); });
}

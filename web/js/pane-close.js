// 拆分窗格头部的小 ×。一个标签里有两个及以上窗格时，每个窗格头右侧都有
// 它；点击与命令「关闭窗格」(⌘W) 走同一个关闭函数，确认规则、剩余窗格占满
// 和焦点落点都由那一处负责，这里不另写关闭逻辑。纯显隐规则在
// panehead-model.js 的 paneCloseVisible，node 测试直接覆盖。
import { h, icon } from './util.js';
import { shortcutOf } from './commands.js';
import { paneCloseVisible } from './panehead-model.js';

export const PANE_CLOSE_SEL = '.pane-close-x';

export function paneCloseTitle() {
  const key = shortcutOf('closeTab');
  return key ? `关闭窗格（${key}）` : '关闭窗格';
}

// onClose 必须是该窗格自己的关闭入口（终端/浏览器等统一为 closePane(pane.key)）。
export function createPaneCloseButton(onClose) {
  const btn = h('button.icon-btn.pane-close-x', {
    type: 'button',
    title: paneCloseTitle(),
    'aria-label': '关闭窗格',
    onclick: () => onClose(),
  }, icon('x'));
  btn.hidden = true; // syncPaneCloseButtons() reveals it only inside a split tab
  return btn;
}

export { paneCloseVisible };

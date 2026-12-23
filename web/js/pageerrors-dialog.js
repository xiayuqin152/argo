// 「页面脚本错误」 (command palette, 诊断): this page's recorded script errors
// of the last hour as copyable text (pageerrors.js). In the Mac shell the same
// records, across reloads and hosts, are in Argo 体检.
import { h } from './util.js';
import { modal, toast } from './ui.js';
import { copyText } from './clipboard.js';
import { pageErrors } from './pageerrors.js';
import { headline, reportText } from './pageerrors-model.js';

export function openPageErrors() {
  const now = Date.now();
  const records = pageErrors();
  const text = reportText(records, now);
  const lines = text.split('\n').slice(1).join('\n');
  return modal({
    title: '页面脚本错误',
    body: h('div',
      h('p.page-errors-head', `${headline(records, now)}。只记在这个页面里，不含输入内容和凭据；刷新后清空。`),
      lines ? h('pre.page-errors-log', { tabindex: '0', 'aria-label': '最近 1 小时的页面脚本错误' }, lines) : null),
    buttons: [
      ...(lines ? [{
        label: '复制', primary: true, onClick: async () => {
          if (typeof copyText === 'function') await copyText(text, '已复制');
          else { try { await navigator.clipboard.writeText(text); toast('已复制'); } catch { toast('复制失败：浏览器不允许访问剪贴板', 'err'); } }
          return false;
        },
      }] : []),
      { label: '关闭', value: null },
    ],
  });
}

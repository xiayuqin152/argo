// 使用说明 (FT8-05): one bundled page in a dialog, opened from the palette or
// the Mac shell's help menu (command id `userGuide`). It renders synchronously
// from guide-content.js: no request, no loading state. Shortcuts and command
// names come from the command table at open time.
import { h, isMac } from './util.js';
import { modal } from './ui.js';
import { register, get as getCommand, displayKeyOf } from './commands.js';
import { SECTIONS, tokens } from './guide-content.js';

function inline(text) {
  return tokens(text).map((t) => {
    if (t.text !== undefined) return t.text;
    if (t.code !== undefined) return h('code', t.code);
    if (t.menu) return `「${t.menu.join(' › ')}」`;
    const c = getCommand(t.key || t.cmd);
    if (t.cmd) return `「${c.title}」`;
    return h('kbd', displayKeyOf(c));
  });
}

function section(s) {
  const id = 'guide-' + s.id;
  const parts = [h('h3', { id }, inline(s.title))];
  if (s.figure) parts.push(h('pre.guide-figure', { 'aria-hidden': 'true' }, s.figure.join('\n')));
  if (s.terms) parts.push(h('dl.guide-terms', ...s.terms.flatMap(([term, text]) => [h('dt', term), h('dd', inline(text))])));
  if (s.keys) {
    parts.push(h('table.guide-keys', { 'aria-label': s.title }, h('tbody', ...s.keys.map((cid) => {
      const c = getCommand(cid);
      return h('tr', h('td', c.title), h('td', h('kbd', displayKeyOf(c))));
    }))));
  }
  const items = [...(s.items || []), ...(!isMac && s.otherPlatforms ? [s.otherPlatforms] : [])];
  if (items.length) parts.push(h('ul.guide-list', ...items.map((t) => h('li', inline(t)))));
  return h('section', { 'aria-labelledby': id }, ...parts);
}

// A second open cannot stack: commands do nothing while a dialog is open (runShortcut).
function openGuide() {
  const body = h('div.guide', ...SECTIONS.map(section));
  return modal({ title: '使用说明', body, buttons: [{ label: '关闭', value: true, primary: true }], init: (c) => c.box.classList.add('guide-dialog') });
}

register('userGuide', { title: '使用说明', icon: 'question', category: '帮助', run: () => { void openGuide(); return true; } });

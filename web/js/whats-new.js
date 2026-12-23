// IA-06: a small 「新」 next to a new feature where the user already looks —
// a `>` command row, a settings category tab, a right-click menu item — until
// they use it once (or 14 days pass; whats-new-model.js). No panel, no toast.
// FT45-02 ②: the Mac shell hands the installed build's update notes to
// `window.loom.whatsNew(notes)`; their `[cmd:<id>]` tags become marks too.
import { h, store } from './util.js';
import { get as getCommand, onCommandRun } from './commands.js';
import { createNewMarks } from './whats-new-model.js';

export const marks = createNewMarks({
  store,
  // A command that is gone, hidden or not registered on this page never shows.
  known: (id) => {
    if (!id.startsWith('cmd:')) return true;
    const c = getCommand(id.slice(4));
    return !!c && !(typeof c.hidden === 'function' ? c.hidden() : c.hidden);
  },
});

onCommandRun((id) => marks.used('cmd:' + id));

export const newDot = (id) => (marks.isNew(id) ? h('span.new-dot', { title: '新功能：用过一次后不再显示' }, '新') : null);

// A context-menu item that leads to the feature `id`: the mark beside its
// label, cleared when the item is chosen (it may open the dialog directly,
// without the command).
export function withNew(id, item) {
  if (!item) return item;
  return { ...item, mark: newDot(id), onClick: (...a) => { marks.used(id); return item.onClick?.(...a); } };
}

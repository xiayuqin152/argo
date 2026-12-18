// One reader per context. Only file identities are written to the layout.
// A restored document has no view or open request until it is selected.
import { h, basename, icon, bus } from './util.js';
import { closePane, savePaneLeaf } from './terminals.js';
import { toast, modal } from './ui.js';

const same = (a, b) => a?.path === b.path && a.line === b.line && a.column === b.column;
function remember(stack, location) {
  if (!location || same(stack.at(-1), location)) return;
  stack.push(location);
  if (stack.length > 80) stack.shift();
}

export class FileGroup {
  constructor(leaf, ctx, create) {
    this.kind = 'file';
    this.disposed = false;
    this.id = leaf.id;
    this.ctx = ctx;
    this.key = 'file:' + leaf.id;
    this.create = create;
    this.files = new Map(leaf.files.map(f => [f.path, { ...f }]));
    this.current = this.files.has(leaf.current) ? leaf.current : this.files.keys().next().value;
    this.preview = leaf.preview;
    this.past = [];
    this.future = [];
    this.buttons = new Map();
    this.strip = h('div.file-documents', { role: 'group', 'aria-label': '打开的文件', hidden: true });
    this.el = h('div.pane.file-group', { dataset: { pane: this.key } });
  }
  get activeDocument() { return this.files.get(this.current)?.doc; }
  get dirty() { return [...this.files.values()].some(f => f.doc?.edit?.dirty); }
  label() { return this.dirty ? '代码 · 未保存' : '代码'; }
  logo() { return icon('code'); }
  status() { return null; }
  ensureOpen() {
    if (!this.activeDocument) this.show(this.current);
    else this.activeDocument.checkChanged();
  }
  refit() {
    this.activeDocument?.refit();
    this.revealButton();
  }
  revealButton() {
    if (!this.strip.hidden) this.buttons.get(this.current)?.scrollIntoView({ block: 'nearest', inline: 'nearest' });
  }
  focus() { this.ensureOpen(); this.activeDocument.focus(); }
  deactivate() {
    this.activeDocument?.code?.deactivate();
    this.activeDocument?.richEditor?.closeMenu();
  }
  dispose(options) {
    this.disposed = true;
    clearInterval(this.watchTimer);
    for (const f of this.files.values()) f.doc?.dispose(options);
    this.files.clear();
  }
  saveLayout() {
    const files = Array.from(this.files.values(), ({ doc, ...file }) => file);
    savePaneLeaf(this.key, { files, current: this.current, preview: this.preview });
  }
  open(file, { pin, travel, line, column }) {
    const before = this.activeDocument;
    const from = before?.code?.location() || (before && { ...before.file, line: before.targetLine, column: before.targetColumn });
    const moving = from && (file.path !== from.path || line && !same(from, { path: file.path, line, column: column || 1 }));
    if (travel) {
      const back = travel === 'back';
      (back ? this.past : this.future).pop();
      remember(back ? this.future : this.past, from);
    } else if (moving) {
      remember(this.past, from);
      this.future.length = 0;
    }
    if (!this.files.has(file.path)) {
      if (!pin && this.preview) this.remove(this.preview);
      this.files.set(file.path, file);
      if (!pin) this.preview = file.path;
    }
    if (!this.activeDocument || this.current !== file.path) {
      if (pin && this.preview === file.path) this.preview = undefined;
      this.show(file.path);
      this.saveLayout();
    } else if (pin) this.pin(file.path);
    const doc = this.activeDocument;
    if (line) doc.jump(line, column);
    doc.code?.refreshNavigation();
    return doc;
  }
  follow(file) {
    if (file.path === this.current) return;
    this.files.delete(this.current);
    this.files.set(file.path, file);
    this.preview = this.current = file.path;
    this.saveLayout();
  }
  show(path) {
    this.following = false;
    const prev = this.activeDocument;
    if (prev && prev.file.path !== path) {
      prev.code?.deactivate();
      prev.richEditor?.closeMenu();
      prev.el.hidden = true;
    }
    this.current = path;
    const file = this.files.get(path);
    if (!file.doc) {
      file.doc = this.create(file, this);
      this.el.append(file.doc.el);
    }
    file.doc.el.hidden = false;
    this.paint();
    file.doc.refit();
  }
  pin(path) {
    if (this.preview !== path) return;
    this.preview = undefined;
    this.saveLayout();
    this.paint();
  }
  changed(doc) {
    const path = doc.file.path;
    if (doc.edit.dirty && this.preview === path) this.pin(path);
    else this.paint();
    bus.emit('file-dirty');
  }
  select(path) {
    const doc = this.open(this.files.get(path), {});
    doc.focus();
    bus.emit('file-selected', doc.file);
  }
  paint() {
    const bar = this.activeDocument?.el.querySelector('.file-bar');
    if (bar && this.strip.parentNode !== bar) bar.insertBefore(this.strip, bar.querySelector('.file-location'));
    this.strip.hidden = this.files.size < 2;
    if (this.strip.hidden) return;
    const names = new Set(), repeated = new Set();
    for (const path of this.files.keys()) {
      const name = basename(path);
      if (names.has(name)) repeated.add(name);
      names.add(name);
    }
    for (const [path, f] of this.files) {
      const name = basename(path);
      const preview = this.preview === path;
      const dirty = f.doc?.edit?.dirty;
      const selected = path === this.current;
      const parent = repeated.has(name) ? basename(path.slice(0, -name.length - 1)) + '/' : '';
      const title = path + (preview ? ' · 双击保留' : '') + (dirty ? ' · 未保存' : '');
      // Keep the button itself across focus changes. Replacing it on the
      // first click would lose the second click on a background preview.
      let item = this.buttons.get(path);
      if (!item) {
        const button = h('button.file-doc-name', { type: 'button',
          onclick: () => path === this.current ? this.activeDocument.focus() : this.select(path),
          ondblclick: () => this.pin(path) });
        const close = h('button.file-doc-close', { type: 'button', title: '关闭文件', 'aria-label': '关闭 ' + name, onclick: () => this.close(path) }, icon('x'));
        item = h('div.file-doc', {
          onauxclick: e => { if (e.button === 1) { e.preventDefault(); this.close(path); } },
        }, button, close);
        this.buttons.set(path, item);
        this.strip.append(item);
      }
      const button = item.firstElementChild;
      if (button.textContent !== parent + name) button.textContent = parent + name;
      button.title = title;
      button.setAttribute('aria-label', title);
      button.setAttribute('aria-pressed', String(selected));
      item.classList.toggle('preview', preview);
      item.classList.toggle('dirty', !!dirty);
    }
    this.revealButton();
  }
  remove(path) {
    const doc = this.files.get(path).doc;
    this.files.delete(path);
    this.buttons.get(path)?.remove();
    this.buttons.delete(path);
    if (this.preview === path) this.preview = undefined;
    if (doc) {
      doc.dispose({ closed: true });
      doc.el.remove();
    }
  }
  async close(path) {
    const file = this.files.get(path);
    if (this.closing || !file) return;
    if (this.files.size === 1) return closePane(this.key);
    if (file.doc && !await this.beforeClose(file.doc)) return;
    if (this.files.get(path) !== file) return;
    const paths = [...this.files.keys()], index = paths.indexOf(path);
    const current = path === this.current;
    this.remove(path);
    if (current) this.select(paths[index + 1] || paths[index - 1]);
    else { this.paint(); this.saveLayout(); }
    bus.emit('file-dirty');
  }
  beforeClose(one) {
    if (this.closing) return this.closing.one === one ? this.closing.decision : false;
    const decision = this.confirmClose(one).finally(() => { this.closing = null; });
    this.closing = { one, decision };
    return decision;
  }
  async confirmClose(one) {
    const closingDocs = () => (one ? [one] : Array.from(this.files.values(), f => f.doc).filter(Boolean))
      .filter(doc => !doc.hasLiveSibling?.());
    if (closingDocs().some(doc => doc.edit?.saving)) { toast('正在保存，请等待保存结果'); return false; }
    const dirty = closingDocs().filter(doc => doc.edit?.dirty);
    if (!dirty.length) return true;
    const drafts = new Map(dirty.map(doc => [doc, doc.edit.draft]));
    const multi = dirty.length > 1;
    const choice = await modal({
      title: multi ? `保存 ${dirty.length} 个文件的修改？` : `保存 ${basename(dirty[0].file.path)} 的修改？`,
      body: h('div', multi ? h('ul.file-close-list', ...dirty.map(d => h('li', d.file.path))) : null,
        h('p', '关闭后未保存的修改将丢弃。')),
      buttons: [
        { label: '继续编辑', value: 'cancel' }, { label: '放弃修改', value: 'discard', danger: true },
        { label: multi ? '全部保存' : '保存', value: 'save', primary: true },
      ],
    });
    if (this.disposed || closingDocs().some(d => d.edit?.saving || d.edit?.dirty && drafts.get(d) !== d.edit.draft)) return false;
    if (choice === 'discard') return true;
    if (choice !== 'save') return false;
    for (const doc of dirty) {
      if (this.disposed || doc.edit.draft !== drafts.get(doc)) return false;
      if (!await doc.save()) {
        if (!this.disposed) this.select(doc.file.path);
        return false;
      }
    }
    return !closingDocs().some(d => d.edit?.dirty || d.edit?.saving);
  }
}
